//go:build linux

package dictation

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	internalcustomize "github.com/kombifyio/SpeechKit/app/internal/customize"
	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
	"github.com/kombifyio/SpeechKit/pkg/speechkit"
	speechcustomize "github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
)

// segmentFlushTimeout bounds how long a finalize waits for the provider to
// flush its buffered tail before the segment is force-closed. Deepgram's
// Finalize keeps the connection open, so the drain needs a deadline.
const segmentFlushTimeout = 3 * time.Second

// Full-recording recognition may outlive a live socket's short flush window.
const completeCaptureTimeout = 10 * time.Minute

// providerFinalizeTimeout bounds the Finalize control write itself.
const providerFinalizeTimeout = 5 * time.Second

// startWaitTimeout is how long a `start` frame waits for the previous
// segment's receive loop to wind down before the server reports
// segment_active. Covers the benign race where a client sends the next start
// the instant segment_done arrives.
const startWaitTimeout = 2 * time.Second

// StreamAdapter bridges one streaming-Dictation WebSocket to the STT
// router's provider-native dictation streams. One adapter handles exactly
// one session; a session carries any number of sequential segments (one
// provider stream per `start`), which is how a keyboard reuses a warm
// socket across mic presses.
type StreamAdapter struct {
	Session       *wssession.ManagedSession
	Conn          *websocket.Conn
	Router        StreamRouter
	Customization *Handler
	// IdleTimeout terminates a session without any client- or provider-side
	// activity. Zero disables the watchdog.
	IdleTimeout time.Duration
	// MaxDuration terminates a session after this wall-clock duration. Zero
	// disables the hard cap.
	MaxDuration time.Duration
	// MaxStreamAudio caps cumulative uploaded audio (decoded duration)
	// across all segments of this session. Zero disables the budget.
	MaxStreamAudio time.Duration
	// OnClose runs after the read pump has returned. Typically removes the
	// session from the manager.
	OnClose func()
	// SetVoiceBudgetRenewer publishes the live renewer of this recording's
	// budget. The edge calls it when a fresh Voice reservation replaces the
	// one the recording started with, so a long recording can continue under
	// a later window. It mirrors the Voice Agent adapter's seam.
	SetVoiceBudgetRenewer func(func(wssession.VoiceBudget) error)
	// budgetMu guards the reserved Voice window below. The renewer runs on the
	// HTTP request goroutine that answers POST .../renew, while the recording
	// reads the deadline on its own goroutine, so the window is handed over
	// under this lock rather than shared.
	budgetMu sync.Mutex
	// budgetTimer ends the current reserved window. A renewal replaces it.
	budgetTimer *time.Timer

	writeMu sync.Mutex
	closed  bool
	idle    *wssession.IdleWatchdog

	// audioBudget is the remaining PCM-byte budget derived from
	// MaxStreamAudio and the active segment's format. Guarded by the read
	// pump (single goroutine).
	audioBytesSent int64
}

// streamSegment tracks one active provider stream.
type streamSegment struct {
	id            uint64
	stream        speechkit.DictationStream
	cancel        context.CancelFunc
	done          chan struct{} // closed when the receive loop exits
	finalizing    atomic.Bool
	audioBytes    atomic.Int64
	maxAudioBytes int64
	outputMu      sync.Mutex
	terminal      bool // outputMu owns every transcript and terminal frame.
	// bytesPerSecond of the negotiated PCM format, for the audio budget.
	bytesPerSecond int64
	replacements   []speechcustomize.Replacement
	// applier is replacements compiled once, on the segment's first final
	// transcript, instead of once per final; applierErr keeps a compile
	// failure so every later final skips customization the same way. Only
	// the receive goroutine reads or writes either field.
	applier    *internalcustomize.CompiledApplier
	applierErr error
	compiled   bool

	// flushTimer is armed by the read pump (finalize) and stopped by the
	// receive goroutine's teardown — two goroutines, hence the mutex. Once
	// timerStopped latches, arming becomes a no-op so a finalize racing the
	// segment teardown cannot leave a stray timer behind.
	timerMu      sync.Mutex
	flushTimer   *time.Timer
	timerStopped bool
}

// armFlushTimer bounds the post-finalize drain: after d, the segment context
// is cancelled so Receive unblocks even when the provider has nothing
// buffered. No-op when the segment already tore down.
func (s *streamSegment) armFlushTimer(d time.Duration) {
	s.timerMu.Lock()
	defer s.timerMu.Unlock()
	if s.timerStopped || s.flushTimer != nil {
		return
	}
	s.flushTimer = time.AfterFunc(d, s.cancel)
}

// stopFlushTimer permanently disarms the drain deadline.
func (s *streamSegment) stopFlushTimer() {
	s.timerMu.Lock()
	defer s.timerMu.Unlock()
	s.timerStopped = true
	if s.flushTimer != nil {
		s.flushTimer.Stop()
	}
}

// Run blocks until the session ends. The first frame from the client MUST be
// a `start` frame (enforced inside the read pump).
func (a *StreamAdapter) Run(parent context.Context) {
	defer a.closeSocket(websocket.StatusNormalClosure, "done")
	if a.OnClose != nil {
		defer a.OnClose()
	}

	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	a.idle = wssession.NewIdleWatchdog(a.IdleTimeout)
	defer a.idle.Stop()
	var maxDuration <-chan time.Time
	if a.MaxDuration > 0 {
		maxTimer := time.NewTimer(a.MaxDuration)
		defer maxTimer.Stop()
		maxDuration = maxTimer.C
	}

	// The reserved Voice window bounds this recording. The renewer lets the
	// edge move the deadline forward when a fresh reservation replaces it;
	// without a renewal the recording ends when the window closes, so a
	// recording never runs outside the quota the edge granted.
	//
	// The window is shared under budgetMu: the renewer runs on the HTTP
	// request goroutine that answers POST .../renew, while the recording
	// watches the deadline on its own goroutine. The recording watches a
	// channel that only the timer closes, so a renewal can replace the
	// deadline without the recording ever seeing a half-written state.
	var budgetExpired <-chan struct{}
	if a.Session != nil && a.Session.VoiceBudget.ReservationID != "" {
		deadline := time.Unix(a.Session.VoiceBudget.ExpiresAt, 0)
		if !deadline.After(time.Now()) {
			// The window is already closed. End the recording before it
			// admits any media.
			a.sendJSON(ctx, StreamSessionEndFrame{Type: StreamMsgSessionEnd, Reason: StreamEndReasonVoiceBudget})
			return
		}
		// expiry is closed by the timer that owns the current deadline.
		expiry := make(chan struct{})
		budgetExpired = expiry
		// arm re-arms the timer for the current deadline. It runs on the
		// renewer's goroutine, so it takes the same lock as the teardown.
		// A timer that already fired cannot be stopped, so the channel is
		// closed exactly once and never twice.
		var expireOnce sync.Once
		arm := func(until time.Duration) {
			a.budgetMu.Lock()
			defer a.budgetMu.Unlock()
			if a.budgetTimer != nil {
				a.budgetTimer.Stop()
			}
			a.budgetTimer = time.AfterFunc(until, func() { expireOnce.Do(func() { close(expiry) }) })
		}
		arm(time.Until(deadline))
		defer func() {
			a.budgetMu.Lock()
			defer a.budgetMu.Unlock()
			if a.budgetTimer != nil {
				a.budgetTimer.Stop()
				a.budgetTimer = nil
			}
		}()
		if a.SetVoiceBudgetRenewer != nil {
			a.SetVoiceBudgetRenewer(func(next wssession.VoiceBudget) error {
				if next.ReservationID == "" {
					return wssession.ErrVoiceBudgetNotRenewable
				}
				deadline := time.Unix(next.ExpiresAt, 0)
				if !deadline.After(time.Now()) {
					return wssession.ErrVoiceBudgetUnavailable
				}
				// The same expiry channel stays: the recording keeps waiting
				// on it, and the new deadline simply re-arms the timer.
				arm(time.Until(deadline))
				return nil
			})
			defer a.SetVoiceBudgetRenewer(nil)
		}
	}

	done := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); defer a.guardPump(done); a.readPump(ctx, done) }()

	select {
	case <-done:
		// Read pump returned: client disconnect, stop frame, or audio-budget
		// exhaustion. Segment teardown already happened inside the pump.
	case <-a.idle.Fired():
		slog.Info("dictation stream: session idle timeout reached; closing",
			"session_id", a.Session.ID,
			"timeout", a.IdleTimeout,
		)
		a.sendJSON(ctx, StreamSessionEndFrame{Type: StreamMsgSessionEnd, Reason: StreamEndReasonIdle})
	case <-maxDuration:
		slog.Info("dictation stream: session max duration reached; closing",
			"session_id", a.Session.ID,
			"max_duration", a.MaxDuration,
		)
		a.sendJSON(ctx, StreamSessionEndFrame{Type: StreamMsgSessionEnd, Reason: StreamEndReasonMaxDuration})
	case <-budgetExpired:
		slog.Info("dictation stream: reserved Voice window closed; ending the recording",
			"session_id", a.Session.ID,
		)
		a.sendJSON(ctx, StreamSessionEndFrame{Type: StreamMsgSessionEnd, Reason: StreamEndReasonVoiceBudget})
	}
	cancel()
	wg.Wait()
}

// guardPump converts a panic in the read pump into a clean session teardown
// (mirrors the Voice Agent adapter's rationale: these goroutines are outside
// the HTTP Recover middleware).
func (a *StreamAdapter) guardPump(done chan<- struct{}) {
	rec := recover()
	if rec == nil {
		return
	}
	slog.Error("dictation stream: session pump panic recovered",
		"session_id", a.Session.ID,
		"err", rec,
		"stack", string(debug.Stack()),
	)
	select {
	case done <- struct{}{}:
	default:
	}
}

func (a *StreamAdapter) readPump(ctx context.Context, done chan<- struct{}) {
	defer func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}()

	var (
		cur       *streamSegment
		segmentID uint64
	)
	defer func() {
		if cur != nil {
			cur.endNow()
		}
	}()

	for {
		typ, data, err := a.Conn.Read(ctx)
		if err != nil {
			return
		}
		a.idle.Reset()
		// Opportunistically clear a segment whose receive loop has finished.
		if cur != nil {
			select {
			case <-cur.done:
				cur = nil
			default:
			}
		}
		switch typ {
		case websocket.MessageBinary:
			if cur == nil {
				a.sendError(ctx, StreamErrNoActiveSegment, "send a 'start' frame before audio")
				continue
			}
			if cur.finalizing.Load() {
				// Trailing PCM racing the finalize is expected; drop quietly.
				continue
			}
			if a.exceedsAudioBudget(int64(len(data)), cur.bytesPerSecond) {
				a.sendJSON(ctx, StreamSessionEndFrame{Type: StreamMsgSessionEnd, Reason: StreamEndReasonMaxAudio})
				return
			}
			if cur.maxAudioBytes > 0 && cur.audioBytes.Load()+int64(len(data)) > cur.maxAudioBytes {
				a.finishSegment(ctx, cur, StreamErrAudioTooLong, "Complete recording exceeds the decoded audio duration limit.")
				cur.endNow()
				cur = nil
				continue
			}
			if err := cur.stream.SendPCM(ctx, data); err != nil {
				if ctx.Err() != nil {
					return
				}
				code, message := captureFailureDetails(err, StreamErrProviderStreamFailed, "Audio upload failed.")
				slog.Warn("dictation stream: send audio failed", "code", code)
				a.finishSegment(ctx, cur, code, message)
				cur.endNow()
				cur = nil
			} else {
				cur.audioBytes.Add(int64(len(data)))
			}
		case websocket.MessageText:
			var env streamEnvelope
			if err := json.Unmarshal(data, &env); err != nil {
				a.sendError(ctx, StreamErrInvalidFrame, err.Error())
				continue
			}
			switch env.Type {
			case StreamMsgStart:
				if cur != nil {
					if !waitSegmentDone(cur.done, startWaitTimeout) {
						a.sendError(ctx, StreamErrSegmentActive, "finalize the active segment before starting a new one")
						continue
					}
					cur = nil
				}
				var start StreamStartFrame
				if err := json.Unmarshal(data, &start); err != nil {
					a.sendError(ctx, StreamErrInvalidFrame, err.Error())
					continue
				}
				segmentID++
				next, err := a.startSegment(ctx, segmentID, start)
				if err != nil {
					continue // error frame already sent
				}
				cur = next
			case StreamMsgFinalize:
				if cur == nil {
					a.sendError(ctx, StreamErrNoActiveSegment, "no segment to finalize")
					continue
				}
				if cur.audioBytes.Load() == 0 {
					a.finishSegment(ctx, cur, StreamErrEmptyTranscript, "No audio was recorded.")
					cur.endNow()
					cur = nil
					continue
				}
				a.finalizeSegment(ctx, cur)
			case StreamMsgPing:
				a.sendJSON(ctx, StreamPongFrame{Type: StreamMsgPong})
			case StreamMsgStop:
				a.sendJSON(ctx, StreamSessionEndFrame{Type: StreamMsgSessionEnd, Reason: StreamEndReasonClient})
				return
			default:
				// Unknown frames are tolerated (forward-compat); log and
				// ignore so a newer client doesn't break older servers.
				slog.Debug("dictation stream: unknown client frame", "type", env.Type)
			}
		}
	}
}

// startSegment validates the start frame, opens a provider stream, and spawns
// its receive loop. Protocol errors are reported to the client here; the
// returned error only signals "stay in awaiting-start".
func (a *StreamAdapter) startSegment(ctx context.Context, id uint64, start StreamStartFrame) (*streamSegment, error) {
	if ok, reason := start.ValidFormat(); !ok {
		a.sendError(ctx, StreamErrFormatUnsupported, reason)
		return nil, errors.New(reason)
	}
	// Provider precedence per the voice-preferences contract: an explicit
	// provider_profile_id in the start frame wins; otherwise default from the
	// edge-resolved user preference captured at session mint. The router's
	// candidate prioritization treats an unknown/unconfigured preference as a
	// no-op, so an unsatisfiable preference falls back instead of erroring.
	if strings.TrimSpace(start.ProviderProfileID) == "" {
		start.ProviderProfileID = a.sessionPreferredProfile(ctx)
	}
	format := start.AudioFormat()
	segCtx, segCancel := context.WithCancel(ctx)
	streamOpts := start.Options()
	var replacements []speechcustomize.Replacement
	if a.Customization != nil && (a.Session == nil || !a.Session.Owner.VoiceInDoubt) {
		if a.Session != nil {
			// Upgrade authentication is the verified ticket owner, not client headers.
			scope := speechstorage.ScopeFromContext(segCtx)
			scope.UserID = a.Session.Owner.UserID
			scope.TenantID = a.Session.Owner.OrgID
			segCtx = speechstorage.WithScope(segCtx, scope)
			// The signed vocabulary preference captured at session mint.
			segCtx = internalcustomize.WithVocabularyRef(segCtx, a.Session.VoicePrefs.Vocabulary)
		}
		segOpts := stt.TranscribeOptionsFromStream(streamOpts)
		if a.Session != nil {
			segOpts.VocabularyHints.Keyterms = mergeKeyterms(a.Session.VoiceAgentBinding.KnowledgeKeyterms, segOpts.VocabularyHints.Keyterms)
		}
		request, rules := a.Customization.applyCustomizationHints(segCtx, segOpts)
		replacements = rules
		streamOpts = request.DictationStreamOptions(streamOpts)
	}
	var stream speechkit.DictationStream
	if !streamOpts.InterimResults {
		if resolver, ok := a.Router.(interface {
			DictationBatchProvider(context.Context, speechkit.DictationStreamOptions) (stt.STTProvider, bool)
		}); ok {
			if provider, batchOnly := resolver.DictationBatchProvider(segCtx, streamOpts); batchOnly {
				stream = a.completeCapture(segCtx, nil, providerCaptureTranscriber{provider}, streamOpts, format)
			}
		}
	}
	var err error
	if stream == nil {
		if !a.Router.HasDictationStreaming() {
			segCancel()
			a.sendError(ctx, StreamErrStreamingUnavailable, "No streaming-capable STT provider is configured; use POST /v1/dictation/transcribe.")
			return nil, errors.New("streaming unavailable")
		}
		stream, err = a.Router.StartDictationStream(segCtx, streamOpts, format)
	}
	if err != nil {
		segCancel()
		// No provider could serve this format (the router already tried them
		// all). That is the same class as the ValidFormat rejection above and
		// the client's remedy is the same — downmix to mono and re-start, or
		// fall back to the batch POST. Reporting provider_stream_failed here
		// would wrongly invite a blind retry of the same doomed format.
		code := StreamErrProviderStreamFailed
		if errors.Is(err, speechkit.ErrUnsupportedAudioFormat) {
			code = StreamErrFormatUnsupported
		}
		slog.Warn("dictation stream: provider stream start failed", "code", code)
		a.sendError(ctx, code, "The selected speech provider could not start this recording.")
		return nil, err
	}
	if !speechkit.IsCompleteCaptureStream(stream) {
		batch, ok := a.Router.(Transcriber)
		if !ok {
			segCancel()
			_ = stream.Close()
			a.sendError(ctx, StreamErrStreamingUnavailable, "complete-recording transcription is unavailable; use POST /v1/dictation/transcribe")
			return nil, errors.New("complete-recording transcription unavailable")
		}
		stream = a.completeCapture(segCtx, stream, batch, streamOpts, format)
	}
	seg := &streamSegment{
		id:             id,
		replacements:   replacements,
		stream:         stream,
		cancel:         segCancel,
		done:           make(chan struct{}),
		bytesPerSecond: int64(format.SampleRateHz) * int64(format.Channels) * 2, // S16 = 2 bytes/sample
	}
	if a.Customization != nil && a.Customization.decodeLimits.MaxDecodedAudioSeconds > 0 {
		seg.maxAudioBytes = int64(a.Customization.decodeLimits.MaxDecodedAudioSeconds) * seg.bytesPerSecond
	}
	a.publishSegment(ctx, seg, StreamReadyFrame{Type: StreamMsgReady, SegmentID: id})
	go a.receiveSegment(segCtx, seg)
	return seg, nil
}

func (a *StreamAdapter) completeCapture(ctx context.Context, drafts speechkit.DictationStream, batch Transcriber, opts speechkit.DictationStreamOptions, format speaker.AudioFormat) *completeRecordingStream {
	maxBytes := int64(25) << 20
	if a.Customization != nil {
		maxBytes = a.Customization.maxBytes
	}
	capture := newCompleteRecordingStream(ctx, drafts, batch, opts, format, maxBytes)
	if a.Customization != nil {
		capture.maxAudioSeconds = a.Customization.decodeLimits.MaxDecodedAudioSeconds
	}
	return capture
}

// finalizeSegment flushes the provider stream and arms the drain deadline.
// The receive loop emits segment_done when the flushed final arrives (or the
// deadline cancels the segment context).
func (a *StreamAdapter) finalizeSegment(ctx context.Context, seg *streamSegment) {
	if !seg.finalizing.CompareAndSwap(false, true) {
		return // already finalizing
	}
	// Recognition has its own bounded deadline. Waiting for it is active
	// work, rather than an idle microphone session.
	a.idle.Pause()
	finalizeCtx, cancel := context.WithTimeout(ctx, providerFinalizeTimeout)
	defer cancel()
	if err := seg.stream.Finalize(finalizeCtx); err != nil {
		code, _ := captureFailureDetails(err, StreamErrProviderStreamFailed, "")
		slog.Warn("dictation stream: provider finalize failed", "code", code)
		seg.cancel()
		return
	}
	// Full-recording STT needs its own recognition budget, rather than the
	// short drain window of an ordinary provider socket.
	seg.armFlushTimer(completeCaptureTimeout)
}

// receiveSegment pumps provider events to the client until the segment ends.
func (a *StreamAdapter) receiveSegment(ctx context.Context, seg *streamSegment) {
	defer func() {
		seg.stopFlushTimer()
		seg.cancel()
		if err := seg.stream.Close(); err != nil {
			slog.Debug("dictation stream: provider stream close", "code", "provider_close_failed")
		}
		a.idle.Resume()
		close(seg.done)
	}()

	for {
		event, err := seg.stream.Receive(ctx)
		if err != nil {
			finalizing := seg.finalizing.Load()
			switch {
			case finalizing:
				// An absent complete transcript is a failure, never a successful
				// empty segment that discards the user's recording.
				code, message := captureFailureDetails(err, StreamErrProviderStreamFailed, "Complete-recording transcription did not finish.")
				a.finishSegment(ctx, seg, code, message)
			case ctx.Err() != nil, errors.Is(err, context.Canceled):
				// Session shutdown; terminal frames are the read pump's job.
			case errors.Is(err, io.EOF):
				// Provider ended the stream without a client finalize (e.g.
				// provider-side inactivity timeout). Tell the client so it
				// can restart or fall back to batch.
				a.finishSegment(ctx, seg, StreamErrProviderStreamClosed, "The speech provider closed this recording.")
			default:
				slog.Warn("dictation stream: provider receive failed", "code", StreamErrProviderStreamFailed)
				a.finishSegment(ctx, seg, StreamErrProviderStreamFailed, "The speech provider could not transcribe this recording.")
			}
			return
		}
		a.idle.Reset()
		if event.IsFinal && strings.TrimSpace(event.Text) == "" {
			a.finishSegment(ctx, seg, StreamErrEmptyTranscript, "No speech was recognized in the complete recording.")
			return
		}
		if event.Text != "" && len(seg.replacements) > 0 {
			if !seg.compiled {
				seg.applier, seg.applierErr = internalcustomize.CompileApplier(seg.replacements, speechcustomize.Context{Stage: speechcustomize.StagePostSTT})
				seg.compiled = true
			}
			if seg.applierErr != nil {
				if event.IsFinal {
					slog.Debug("dictation stream: customization skipped", "err", seg.applierErr)
				}
			} else {
				applied := seg.applier.Apply(event.Text)
				event.Text = applied.Text
				if event.IsFinal {
					a.Customization.recordCustomizationUsage(ctx, seg.replacements, applied.Matches, event.Language)
				}
			}
		}
		if event.Text != "" || len(event.Words) > 0 {
			a.publishSegment(ctx, seg, streamTranscriptFromEvent(seg.id, event))
		}
		if event.IsFinal && seg.finalizing.Load() {
			// The flushed tail arrived — the segment is complete.
			a.finishSegment(ctx, seg, "", "")
			return
		}
	}
}

func (a *StreamAdapter) publishSegment(ctx context.Context, seg *streamSegment, frame any) {
	seg.outputMu.Lock()
	defer seg.outputMu.Unlock()
	if !seg.terminal {
		a.sendJSON(ctx, frame)
	}
}

// streamWordsFromKernel converts kernel word confidences to wire words.
func streamWordsFromKernel(words []speechkit.WordConfidence) []StreamWord {
	if len(words) == 0 {
		return nil
	}
	out := make([]StreamWord, 0, len(words))
	for _, w := range words {
		out = append(out, StreamWord{
			Text:       w.Text,
			Confidence: w.Confidence,
			StartMs:    w.StartMs,
			EndMs:      w.EndMs,
		})
	}
	return out
}

// streamTranscriptFromEvent maps a kernel DictationStreamEvent onto the wire
// frame for the given segment.
func streamTranscriptFromEvent(segmentID uint64, event speechkit.DictationStreamEvent) StreamTranscriptFrame {
	return StreamTranscriptFrame{
		Type:       StreamMsgTranscript,
		SegmentID:  segmentID,
		Sequence:   event.Sequence,
		Text:       event.Text,
		Done:       event.IsFinal,
		Language:   event.Language,
		Confidence: event.Confidence,
		Provider:   event.Provider,
		Model:      event.Model,
		Words:      streamWordsFromKernel(event.Words),
		Speakers:   event.Speakers,
	}
}

// Send and receive failures can race. The segment output fence chooses one
// terminal owner and rejects every later transcript or duplicate completion.
func (a *StreamAdapter) finishSegment(ctx context.Context, seg *streamSegment, code, message string) {
	seg.outputMu.Lock()
	defer seg.outputMu.Unlock()
	if seg.terminal {
		return
	}
	seg.terminal = true
	if code != "" {
		a.sendError(ctx, code, message)
	}
	a.sendJSON(ctx, StreamSegmentDoneFrame{Type: StreamMsgSegmentDone, SegmentID: seg.id})
}

// sessionPreferredProfile returns the STT preference captured on this
// session at mint time: the account's dictation model (a dictation catalog
// profile id), or "" for the server's own selection. The router's profile
// prioritization keeps every other configured provider as fallback.
func (a *StreamAdapter) sessionPreferredProfile(ctx context.Context) string {
	if a.Session == nil {
		return ""
	}
	return preferredSTTModel(ctx, a.Session.VoicePrefs.STTModel)
}

// exceedsAudioBudget accumulates uploaded PCM bytes and reports whether the
// session's cumulative audio budget is exhausted.
func (a *StreamAdapter) exceedsAudioBudget(frameBytes, bytesPerSecond int64) bool {
	if a.MaxStreamAudio <= 0 || bytesPerSecond <= 0 {
		return false
	}
	a.audioBytesSent += frameBytes
	budgetBytes := int64(a.MaxStreamAudio/time.Second) * bytesPerSecond
	return a.audioBytesSent > budgetBytes
}

// endNow tears a segment down without the finalize/drain dance (session
// shutdown or mid-segment provider failure).
func (s *streamSegment) endNow() {
	s.cancel()
	select {
	case <-s.done:
	case <-time.After(segmentFlushTimeout):
	}
}

func waitSegmentDone(done <-chan struct{}, timeout time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// ── write helpers (mirroring the Voice Agent adapter) ───────────────────────

func (a *StreamAdapter) sendJSON(ctx context.Context, v any) {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	if a.closed {
		return
	}
	data, err := json.Marshal(v)
	if err != nil {
		slog.Warn("dictation stream: marshal frame", "err", err)
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := a.Conn.Write(writeCtx, websocket.MessageText, data); err != nil {
		slog.Debug("dictation stream: write text failed", "err", err)
	}
}

func (a *StreamAdapter) sendError(ctx context.Context, code, message string) {
	a.sendJSON(ctx, StreamErrorFrame{Type: StreamMsgError, Code: code, Message: message})
}

func (a *StreamAdapter) closeSocket(status websocket.StatusCode, reason string) {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	if a.closed {
		return
	}
	a.closed = true
	_ = a.Conn.Close(status, reason)
}

// streamEnvelope peeks at the type of an incoming frame before full decode.
type streamEnvelope struct {
	Type string `json:"type"`
}
