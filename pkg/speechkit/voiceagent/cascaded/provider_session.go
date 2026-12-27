package cascaded

import (
	"context"
	"errors"
	"fmt"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/logutil"
	"runtime/debug"
	"strings"
	"time"
)

// Connect validates that the required dependencies are satisfied and
// starts the processor loop. Unlike a native realtime adapter, no external handshake
// happens.
func (p *Provider) Connect(ctx context.Context, cfg SessionConfig) error {
	if p.stt == nil {
		return fmt.Errorf("cascaded: %w: STT router", ErrNotConfigured)
	}
	if p.agent == nil {
		return fmt.Errorf("cascaded: %w: Agent flow (no LLM models available)", ErrNotConfigured)
	}
	if p.tts == nil {
		// TTS is optional - without it we still return OutputTranscript
		// text frames so the client can render subtitles or speak via
		// its own TTS stack.
		logutil.Resolve(p.logger).Info("cascaded: TTS not configured; sessions will be text-only")
	}

	p.mu.Lock()
	select {
	case <-p.closedCh:
		p.mu.Unlock()
		return ErrClosed
	default:
	}
	if p.sessionCtx != nil {
		p.mu.Unlock()
		return errors.New("cascaded: session already connected")
	}
	ctx, sessionCancel := context.WithCancel(ctx)
	p.sessionCancel = sessionCancel
	p.sessionCtx = ctx
	p.locale = firstNonEmpty(cfg.Locale, "en")
	p.voice = cfg.Voice
	p.systemPrompt = firstNonEmpty(cfg.SystemPrompt, "")
	p.refinement = cfg.RefinementPrompt
	p.speaker = cfg.Speaker.Normalized()
	p.keyterms = append([]string(nil), cfg.Keyterms...)
	p.prompt = strings.TrimSpace(cfg.Prompt)
	p.normalizeTranscript = cfg.NormalizeTranscript
	p.mu.Unlock()

	if err := p.ensureSpeakerStream(ctx); err != nil {
		logutil.Resolve(p.logger).Warn("cascaded: speaker stream unavailable", "code", turnFailureCode(err))
	}

	go func() {
		defer sessionCancel()
		defer p.recoverGoroutine("processorLoop")
		p.processorLoop(ctx)
	}()
	return nil
}

// recoverGoroutine converts a panic in a spawned provider goroutine into a
// logged error plus a client-visible error message, instead of crashing the
// whole process. These goroutines run outside any HTTP handler, so the
// server's Recover middleware cannot protect them.
func (p *Provider) recoverGoroutine(name string) {
	rec := recover()
	if rec == nil {
		return
	}
	logutil.Resolve(p.logger).Error("cascaded: goroutine panic recovered",
		"goroutine", name,
		"stack", string(debug.Stack()),
	)
	p.emitError("internal_panic")
}

// UpdateInstructions changes future-turn host instructions without
// creating a synthetic user turn.
func (p *Provider) UpdateInstructions(ctx context.Context, cfg SessionConfig) error {
	p.mu.Lock()
	if cfg.Locale != "" {
		p.locale = cfg.Locale
	}
	if cfg.Voice != "" {
		p.voice = cfg.Voice
	}
	if cfg.SystemPrompt != "" {
		p.systemPrompt = cfg.SystemPrompt
	}
	if cfg.RefinementPrompt != "" {
		p.refinement = cfg.RefinementPrompt
	}
	if len(cfg.Keyterms) > 0 {
		p.keyterms = append([]string(nil), cfg.Keyterms...)
	}
	if strings.TrimSpace(cfg.Prompt) != "" {
		p.prompt = strings.TrimSpace(cfg.Prompt)
	}
	if cfg.NormalizeTranscript != nil {
		p.normalizeTranscript = cfg.NormalizeTranscript
	}
	if cfg.Speaker.WantsDiarization() || cfg.Speaker.Enabled {
		p.speaker = cfg.Speaker.Normalized()
	}
	p.mu.Unlock()

	speakerErr := p.ensureSpeakerStream(ctx)
	if speakerErr != nil {
		logutil.Resolve(p.logger).Warn("cascaded: speaker stream unavailable after config update", "err", speakerErr)
	}
	return nil
}

const (
	cascadedBargeInMs     = 200
	cascadedBargeInMinRMS = 900.0 / 32768.0
	// voiceWindowMs is the fixed 10 ms analysis window used to judge whether audio
	// during trailing silence is sustained speech or a short noise peak, independent
	// of transport chunk borders and odd byte counts.
	voiceWindowMs         = 10
	voiceWindowBytes      = voiceWindowMs * 32 // 16 kHz mono signed 16-bit: 320 bytes per 10 ms
	voiceTrailingGap      = 150 * time.Millisecond
	voiceTrailingGapBytes = 150 * 32 // quiet gap before a new burst must confirm for voiceConfirmWindows
	// voiceConfirmWindows is how many consecutive 10 ms windows (40 ms) above level
	// are required during trailing silence before resetting the silence timer. A
	// 20 ms peak spans at most three 10 ms windows even across window edges, so four
	// windows reject every 20 ms peak regardless of chunk size.
	voiceConfirmWindows = 4
	// endingOverRoom adds 1.6 dB for the end of a word after a clear voice.
	endingOverRoom = 1.2
	// voiceConfirmHold bounds how long an unconfirmed trailing sound can delay an
	// automatic turn close if the client stops sending audio mid-onset.
	voiceConfirmHold = 150 * time.Millisecond
	// quietLeadMs is the audio kept while nothing is heard in the room: all that is still judged again when the room
	// turns out quieter than it was taken for (roomLevel.standsOut).
	quietLeadMs = roomWindowBlocks * roomBlockMs
)

// SendAudio appends PCM to the current turn buffer and triggers
// processing when a silence boundary is reached. Sustained speech over a
// reply cancels the active turn so full-duplex barge-in works on cascaded
// and registered-agent sessions as well as realtime providers. A reply that
// has not begun is given up only for words: nobody can speak over what they
// do not hear yet, and a device that records through its answers hears its
// own chime right after the question.
func (p *Provider) SendAudio(chunk []byte) error {
	ctx, err := p.activeContext()
	if err != nil {
		return err
	}
	if len(chunk) == 0 {
		return nil
	}
	p.mu.Lock()
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return err
	}
	p.buffer = append(p.buffer, chunk...)
	// The device's pre-roll of a wake turn joins the turn but not the room (WakeStart.PrerollBytes).
	if p.wakePreroll > 0 {
		skip := min(p.wakePreroll, (len(p.buffer)-p.roomScanned)&^1)
		p.wakePreroll -= skip
		p.roomScanned += skip
	}
	if p.turnFirstChunkAt.IsZero() {
		p.turnFirstChunkAt = time.Now()
	}
	p.turnChunks++
	bargeTriggered := false
	var bargeCancel context.CancelFunc
	rms := ChunkRMS(chunk)
	now, voicedBefore := time.Now(), p.lastVoiceAt
	p.lastChunkAt = now
	voiced := p.startVoiceLocked(chunk, now)
	if p.scanVoiceLocked(now) {
		voiced = true
	}
	speechStarted := voiced && p.onSpeechStart != nil && now.Sub(voicedBefore) >= speechStartSilence
	wasKnown := p.room.known()
	var roomChunk []byte
	if p.wakePreroll == 0 {
		if avail := (len(p.buffer) - p.roomScanned) &^ 1; avail > 0 {
			roomChunk = p.buffer[p.roomScanned : p.roomScanned+avail]
			p.roomScanned += avail
		}
	}
	if p.room.hear(roomChunk) && p.room.known() {
		blocksAgo := p.room.standsOut(int(PCMDurationMs(p.buffer) / roomBlockMs))
		first := max(0, len(p.buffer)-blocksAgo*roomBlockMs*32) // 16 kHz mono signed 16-bit: 32 bytes per millisecond
		switch {
		case !wasKnown && blocksAgo == 0:
			// Everything counted as heard while the room was unknown, and it was only the room.
			p.lastVoiceAt, p.lastSoundAt, voiced = time.Time{}, time.Time{}, false
			p.voicedUntil, p.soundedUntil = len(p.buffer), len(p.buffer)
			p.resetVoiceConfirmLocked()
			if turn := p.takeLiveTurnLocked(); turn != nil {
				turn.abandon()
			}
		case blocksAgo > 0 && p.lastSoundAt.IsZero():
			// The room is quieter than it was taken for: somebody has been speaking.
			p.lastSoundAt = time.Now()
			p.heardFrom = first
			p.soundedUntil = len(p.buffer) &^ 1
			p.soundRun = voiceConfirmWindows
		case blocksAgo > 0 && first < p.heardFrom:
			// The same, but the louder part of it was heard already: the turn began before that.
			p.heardFrom = first
			if p.liveTurn != nil && first < p.liveFrom {
				// Its recognition misses the beginning. The next voiced chunk starts one that has it.
				p.takeLiveTurnLocked().abandon()
			}
		}
	}
	p.trimRoomLocked()
	replying := (p.turnOutputting && p.replyBegan) || (p.pendingAudioChunks > 0 && p.activeTurnSeq > p.cancelledThrough)
	if replying {
		bargeRMS := max(p.cfg.SilenceRMSThreshold*1.8, cascadedBargeInMinRMS, p.room.interruption())
		if rms >= bargeRMS && p.room.known() {
			p.bargeVoicedMs += PCMDurationMs(chunk)
			if p.bargeVoicedMs >= cascadedBargeInMs {
				bargeTriggered = true
				bargeCancel = p.interruptLocked()
			}
		} else {
			// Consonants and the gaps between syllables fall below the level: they take back half of what they last,
			// they do not start the count over.
			p.bargeVoicedMs = max(0, p.bargeVoicedMs-PCMDurationMs(chunk)/2)
		}
	}
	p.feedLiveTurnLocked(ctx, chunk, voiced)
	if p.turnOutputting && !replying && !p.lastVoiceAt.IsZero() && p.liveTurnEndedLocked(p.silentForLocked()) {
		// The person said more while the agent was still working: the recogniser has their words.
		bargeTriggered = true
		bargeCancel = p.interruptLocked()
	}
	p.maybeTriggerLocked()
	p.mu.Unlock()
	if bargeTriggered {
		if bargeCancel != nil {
			bargeCancel()
		}
		select {
		case p.messages <- &Message{Interrupted: true}:
		case <-p.closedCh:
		case <-ctx.Done():
		}
	}
	if speechStarted {
		go p.onSpeechStart()
	}

	if stream := p.currentSpeakerStream(); stream != nil {
		if err := stream.SendAudio(ctx, chunk); err != nil {
			logutil.Resolve(p.logger).Warn("cascaded: speaker stream audio send failed", "code", turnFailureCode(err))
		}
	}
	return nil
}

// startVoiceLocked begins a turn on the level of the whole chunk: a single short window of a longer chunk is no
// reason to begin one. It judges whole samples when a chunk splits one. Called with p.mu held, before
// scanVoiceLocked.
func (p *Provider) startVoiceLocked(chunk []byte, now time.Time) (voiced bool) {
	start, end := (len(p.buffer)-len(chunk))&^1, len(p.buffer)&^1
	rms := ChunkRMS(p.buffer[start:end])
	if p.lastVoiceAt.IsZero() && rms > p.room.voice(p.cfg.SilenceRMSThreshold) {
		p.lastVoiceAt, p.voicedUntil = now, end
		voiced = true
	}
	if p.lastSoundAt.IsZero() && rms > p.room.sound() {
		p.lastSoundAt, p.heardFrom, p.soundedUntil = now, start, end
	}
	return voiced
}

// A quiet syllable can finish a voice but cannot start one. Keep the
// caller's short endpoint or stricter silence gate unchanged.
func (p *Provider) trackEndingLocked() bool {
	return p.cfg.SilenceTurnMs >= wakeCommitSilenceMs && p.cfg.SilenceRMSThreshold <= defaultSilenceRMS &&
		!p.lastVoiceAt.IsZero() && p.room.known()
}

// Leave at least a quarter of the pause to measure its own background.
func (p *Provider) endingLimitBytes() int {
	return min(600, p.cfg.SilenceTurnMs*3/4) * 32
}

func (p *Provider) endingSettledLocked() bool {
	return p.quietUntil == 0 || len(p.buffer)-p.quietUntil >= roomBlockMs*32
}

// A small rise above the room can be a fan starting. Once the voice is
// a block behind us, quiet syllables must also rise above the recent pause.
func (p *Provider) abovePauseLocked(start int, rms float64) bool {
	const block = roomBlockMs * 32
	// Compare with a block before the four candidate windows.
	start -= (voiceConfirmWindows - 1) * voiceWindowBytes
	return start-p.voicedUntil < block || rms > p.room.level*quietOverRoom*endingOverRoom ||
		rms > endingOverRoom*ChunkRMS(p.buffer[start-block:start])
}

// scanVoiceLocked judges whether what was heard in the turn goes on, in complete windows of voiceWindowMs from
// p.voiceScanned on, whatever chunks the audio came in. After voiceTrailingGap of quiet only voiceConfirmWindows
// windows in a row count, so that a click does not hold the turn open. Called with p.mu held.
func (p *Provider) scanVoiceLocked(now time.Time) (voiced bool) {
	voiceThresh := p.room.voice(p.cfg.SilenceRMSThreshold)
	soundThresh := p.room.sound()
	trackEnding := p.trackEndingLocked()
	quietThresh := max(faintestVoice, p.room.level*endingOverRoom)
	for p.voiceScanned+voiceWindowBytes <= len(p.buffer) {
		winStart := p.voiceScanned
		winEnd := winStart + voiceWindowBytes
		p.voiceScanned = winEnd
		rms := ChunkRMS(p.buffer[winStart:winEnd])
		if goesOn(rms > voiceThresh, winStart, winEnd, now, &p.lastVoiceAt, &p.voicedUntil, &p.voiceRun) {
			voiced = true
			p.quietRun, p.quietUntil = 0, 0
			p.stopConfirmTimerLocked()
		} else if trackEnding && rms > quietThresh && winStart >= p.voicedUntil &&
			winEnd-p.voicedUntil <= p.endingLimitBytes() && p.abovePauseLocked(winStart, rms) {
			p.quietRun++
			if p.quietRun >= voiceConfirmWindows {
				p.quietUntil = winEnd
				// Neither a wake snapshot nor an early live transcript taken
				// before this syllable can describe the whole command.
				p.pendingUntil = winEnd
			}
		} else {
			p.quietRun = 0
		}
		goesOn(rms > soundThresh, winStart, winEnd, now, &p.lastSoundAt, &p.soundedUntil, &p.soundRun)
		if p.voicePendingLocked() {
			if p.pendingSince.IsZero() {
				p.pendingSince = now
			}
			p.pendingUntil = winEnd
		} else if !p.pendingSince.IsZero() {
			p.pendingSince = time.Time{}
			p.stopConfirmTimerLocked()
		}
	}
	return voiced
}

// goesOn counts one window of a sound that already began (lastAt is set) and reports whether it belongs to it.
func goesOn(above bool, winStart, winEnd int, now time.Time, lastAt *time.Time, until, run *int) bool {
	if !above || lastAt.IsZero() {
		*run = 0
		return false
	}
	if winStart-*until < voiceTrailingGapBytes && now.Sub(*lastAt) < voiceTrailingGap {
		*run = voiceConfirmWindows
	} else {
		*run++
	}
	if *run < voiceConfirmWindows {
		return false
	}
	*lastAt, *until = now, max(*until, winEnd)
	return true
}

// voicePendingLocked reports whether a possible continuation during trailing
// silence is currently awaiting voiceConfirmWindows consecutive 10 ms windows.
func (p *Provider) voicePendingLocked() bool {
	return (p.voiceRun > 0 && p.voiceRun < voiceConfirmWindows) ||
		(p.soundRun > 0 && p.soundRun < voiceConfirmWindows)
}

// awaitingVoiceConfirmLocked reports whether automatic turn closing should hold
// briefly while a possible continuation awaits confirmation, bounded by voiceConfirmHold.
func (p *Provider) awaitingVoiceConfirmLocked() bool {
	return p.voicePendingLocked() && !p.pendingSince.IsZero() && time.Since(p.pendingSince) < voiceConfirmHold
}

// Re-evaluate the silence deadline even if the device stops sending mid-onset or during a quiet ending.
func (p *Provider) armTurnCheckLocked(at time.Time) {
	if p.confirmTimer != nil && !at.Before(p.confirmAt) {
		return
	}
	p.confirmAt = at
	wait := max(time.Millisecond, time.Until(at))
	if p.confirmTimer != nil && p.confirmTimer.Stop() {
		// The same callback can move earlier during a backlog burst.
		p.confirmTimer.Reset(wait)
		return
	}
	p.confirmGen++
	gen := p.confirmGen
	p.confirmTimer = time.AfterFunc(wait, func() {
		defer p.recoverGoroutine("turnCheck")
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.confirmGen != gen || p.sessionCtx == nil || p.sessionCtx.Err() != nil {
			return
		}
		p.confirmTimer = nil
		p.maybeTriggerLocked()
	})
}

func (p *Provider) stopConfirmTimerLocked() {
	if p.confirmTimer != nil {
		p.confirmGen++
		p.confirmTimer.Stop()
		p.confirmTimer = nil
	}
}

func (p *Provider) resetVoiceConfirmLocked() {
	p.voiceRun, p.soundRun = 0, 0
	p.quietRun, p.quietUntil = 0, 0
	p.pendingSince = time.Time{}
	p.pendingUntil = 0
	p.stopConfirmTimerLocked()
}

// interruptLocked gives the active turn up for what the person says now and returns its cancel function, to be called
// without the lock.
func (p *Provider) interruptLocked() context.CancelFunc {
	cancel := p.activeTurnCancel
	p.activeTurnCancel = nil
	p.turnOutputting = false
	p.bargeVoicedMs = 0
	p.cancelledThrough = max(p.cancelledThrough, p.activeTurnSeq)
	return cancel
}

// CancelResponse aborts any in-flight STT/agent/TTS turn, discards queued
// SendText submissions, and marks queued downlink audio for discard in Receive.
func (p *Provider) CancelResponse() error {
	p.mu.Lock()
	cancel := p.activeTurnCancel
	p.activeTurnCancel = nil
	p.turnOutputting = false
	p.bargeVoicedMs = 0
	p.pendingTexts = nil
	p.cancelledThrough = max(p.cancelledThrough, max(p.activeTurnSeq, p.latestSubmittedSeq))
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// ResponsePending reports whether a cascaded turn is currently executing.
func (p *Provider) ResponsePending() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.turnActive
}

func (p *Provider) isCancelledAudio(msg *Message) bool {
	if msg == nil || msg.turnSeq == 0 {
		return false
	}
	if len(msg.Audio) == 0 || msg.InputTranscript != "" || msg.OutputTranscript != "" || msg.Done || msg.Interrupted || msg.ErrorCode != "" {
		return false
	}
	p.mu.Lock()
	if p.pendingAudioChunks > 0 {
		p.pendingAudioChunks--
	}
	cancelled := msg.turnSeq <= p.cancelledThrough
	p.mu.Unlock()
	return cancelled
}

func (p *Provider) enqueueAudio(ctx context.Context, msg *Message) error {
	p.mu.Lock()
	cancelled := msg.turnSeq > 0 && msg.turnSeq <= p.cancelledThrough
	if !cancelled {
		p.pendingAudioChunks++
		p.beginReplyLocked(msg.turnSeq)
	}
	p.mu.Unlock()
	if cancelled {
		return nil
	}
	select {
	case p.messages <- msg:
		return nil
	case <-p.closedCh:
		p.mu.Lock()
		if p.pendingAudioChunks > 0 {
			p.pendingAudioChunks--
		}
		p.mu.Unlock()
		return ErrClosed
	case <-ctx.Done():
		p.mu.Lock()
		if p.pendingAudioChunks > 0 {
			p.pendingAudioChunks--
		}
		p.mu.Unlock()
		return ctx.Err()
	}
}

// SendAudioStreamEnd forces the current buffer to be treated as a
// complete turn, even if silence has not yet been detected.
func (p *Provider) SendAudioStreamEnd() error {
	ctx, err := p.activeContext()
	if err != nil {
		return err
	}
	p.mu.Lock()
	if len(p.buffer) == 0 {
		p.mu.Unlock()
		return nil
	}
	p.endRequested = true
	p.fire()
	p.mu.Unlock()
	if stream := p.currentSpeakerStream(); stream != nil {
		if err := stream.EndAudio(ctx); err != nil {
			logutil.Resolve(p.logger).Warn("cascaded: speaker stream end failed", "code", turnFailureCode(err))
		}
	}
	return nil
}

// SendText injects a text turn (skipping STT). Submissions are ordered on the
// single processorLoop so consecutive text calls never overtake each other,
// older audio buffers never discard a newer text turn, and CancelResponse
// invalidates queued submissions cleanly.
func (p *Provider) SendText(text string) error {
	ctx, err := p.activeContext()
	if err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}
	p.mu.Lock()
	if ctx.Err() != nil {
		p.mu.Unlock()
		return ctx.Err()
	}
	p.latestSubmittedSeq++
	submittedSeq := p.latestSubmittedSeq
	prevCancel := p.activeTurnCancel
	p.activeTurnCancel = nil
	p.turnOutputting = false
	p.bargeVoicedMs = 0
	if p.activeTurnSeq > p.cancelledThrough {
		p.cancelledThrough = p.activeTurnSeq
	}
	p.pendingTexts = append(p.pendingTexts, pendingTextTurn{seq: submittedSeq, text: text})
	p.fire()
	p.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	return nil
}

// Receive blocks until the next message is ready or the provider closes.
// Audio chunks belonging to a cancelled turn sequence are discarded here by
// the single consumer while all control and terminal messages stay ordered.
func (p *Provider) Receive(ctx context.Context) (*Message, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.closedCh:
			return nil, ErrClosed
		case msg, ok := <-p.messages:
			if !ok {
				return nil, ErrClosed
			}
			if p.isCancelledAudio(msg) {
				continue
			}
			return msg, nil
		}
	}
}

// Close stops the processor loop and drains any pending buffer.
func (p *Provider) Close() error {
	p.closeOnce.Do(func() {
		close(p.closedCh)
		p.mu.Lock()
		if p.sessionCancel != nil {
			p.sessionCancel()
		}
		p.buffer = nil
		p.history = nil
		p.wake = nil
		p.voiceScanned, p.roomScanned = 0, 0
		p.resetVoiceConfirmLocked()
		if p.liveTurn != nil {
			p.takeLiveTurnLocked().abandon()
		}
		p.mu.Unlock()
		p.closeSpeakerStream()
	})
	return nil
}

func (p *Provider) activeContext() (context.Context, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.closedCh:
		return nil, ErrClosed
	default:
	}
	if p.sessionCtx == nil {
		return nil, ErrNotConfigured
	}
	if err := p.sessionCtx.Err(); err != nil {
		return nil, err
	}
	return p.sessionCtx, nil
}

// Name returns the provider identifier used in logs and observability.
func (p *Provider) Name() string { return "cascaded" }
