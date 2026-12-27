package cascaded

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/logutil"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/tts"
)

// -- internals --------------------------------------------------------

func (p *Provider) maybeTriggerLocked() {
	if PCMDurationMs(p.buffer) < int64(p.cfg.MinTurnMs) {
		return
	}
	if p.awaitingVoiceConfirmLocked() {
		p.armTurnCheckLocked(p.pendingSince.Add(voiceConfirmHold))
	}
	if !p.lastVoiceAt.IsZero() && p.endingSettledLocked() {
		silentFor := p.silentForLocked()
		p.flushLiveTurnLocked(silentFor)
		p.recognizeEarlyLocked(silentFor)
	}
	if p.turnEndedLocked() {
		p.fire()
	}
}

// silentForLocked is how long the turn being buffered has been silent. It is
// measured over the buffer's own audio — how much of it after the last voiced
// resp. audible chunk is silence — and over the wall time since that chunk
// arrived, whichever is longer. A device streaming in real time counts the
// same under both, so the 800 ms of silence stays 800 ms of audio and a
// person pausing mid-question is never cut off early. A device draining a
// buffer it held while the session opened arrives faster than it spoke, and
// its trailing silence counts when it arrives instead of seconds late. A
// device that stopped streaming mid-turn keeps the wall clock it always had.
// Called with p.mu held.
func (p *Provider) silentForLocked() int64 {
	last, from := p.lastVoiceAt, p.voicedUntil
	if last.IsZero() {
		last, from = p.lastSoundAt, p.soundedUntil
		if last.IsZero() {
			return 0
		}
	}
	audioMs := PCMDurationMs(p.buffer[min(from, len(p.buffer)):])
	return max(audioMs, time.Since(last).Milliseconds())
}

// Recheck the ending against the room we learned during the pause. The
// previous level can be too high when a device connects mid-sentence.
// Require a sustained sound contiguous with the voice and a quieter pause
// after it. A change in the fan or microphone gain raises the pause too.
func (p *Provider) quietEndingMsLocked() int64 {
	if !p.trackEndingLocked() {
		return 0
	}
	const pause = roomBlockMs * 32
	end := len(p.buffer) &^ 1
	from := p.voicedUntil
	if end-from < pause {
		return 0
	}
	floor := max(p.room.level, ChunkRMS(p.buffer[end-pause:end]))
	// If the live detector still heard speech at its bounded horizon,
	// the reference block may itself contain the last syllable. Never
	// use that syllable as evidence of a louder room.
	if p.quietUntil-from >= p.endingLimitBytes()-voiceWindowBytes {
		floor = p.room.level
	}
	threshold := max(faintestVoice, floor*endingOverRoom)
	until := min(end-pause, from+p.endingLimitBytes())
	run, burst, last := 0, 0, from
	for start := from; start+voiceWindowBytes <= until; start += voiceWindowBytes {
		finish := start + voiceWindowBytes
		rms := ChunkRMS(p.buffer[start:finish])
		if rms <= threshold {
			run, burst = 0, 0
			continue
		}
		run++
		if rms > p.room.sound() {
			burst++
		} else {
			burst = 0
		}
		// After a gap, require a new syllable well above the room for
		// 60 ms. A late click or breath cannot extend this pause.
		if run >= voiceConfirmWindows && start-last < voiceTrailingGapBytes ||
			burst*voiceWindowMs >= 60 {
			last = finish
		}
	}
	// The confirmation windows are already part of the ordinary pause.
	return max(0, int64((last-from)/32)-voiceConfirmWindows*voiceWindowMs)
}

// turnEndedLocked reports whether the buffer holds a finished turn. A buffer in which nothing stood out of the room
// is not a turn: the room alone is never sent to recognition.
func (p *Provider) turnEndedLocked() bool {
	if p.endRequested {
		return true
	}
	if p.lastVoiceAt.IsZero() && p.lastSoundAt.IsZero() {
		return false
	}
	if p.awaitingVoiceConfirmLocked() {
		return false
	}
	// The turn is as long as what was heard, without the room kept before it.
	turnMs := PCMDurationMs(p.buffer[min(p.heardFrom, len(p.buffer)):])
	if turnMs < int64(p.cfg.MinTurnMs) {
		return false
	}
	silentFor := p.silentForLocked()
	if turnMs >= int64(p.cfg.MaxTurnMs) || p.liveTurnEndedLocked(silentFor) {
		return true
	}
	// A wake command must leave the same pause for a qualifier after
	// a soft last syllable as it would after a loud one.
	if p.wake != nil && silentFor >= wakeCommitSilenceMs && p.wakeCompleteLocked(silentFor-p.quietEndingMsLocked()) {
		return true
	}
	if silentFor < int64(p.cfg.SilenceTurnMs) {
		return false
	}
	deadline := int64(p.cfg.SilenceTurnMs) + p.quietEndingMsLocked()
	if silentFor < deadline {
		// If a device drains its backlog and stops, only the silence still
		// missing from that audio needs to elapse on the wall clock.
		audioMs := PCMDurationMs(p.buffer[min(p.voicedUntil, len(p.buffer)):])
		at := p.lastChunkAt.Add(time.Duration(deadline-audioMs) * time.Millisecond)
		if wall := p.lastVoiceAt.Add(time.Duration(deadline) * time.Millisecond); wall.Before(at) {
			at = wall
		}
		if time.Now().Before(at) {
			p.armTurnCheckLocked(at)
			return false
		}
	}
	return true
}

// logTurnCommitLocked writes one line per committed turn with how its audio arrived: the buffered audio against the
// wall time since its first chunk (a burst arrives faster than it was spoken, a late uplink slower), the silence that
// ended it and the level that counted as voice. It carries durations and levels only, never audio or words. Called
// with p.mu held, before the buffer is taken.
func (p *Provider) logTurnCommitLocked(pcm []byte) {
	wallMs := int64(-1)
	if !p.turnFirstChunkAt.IsZero() {
		wallMs = time.Since(p.turnFirstChunkAt).Milliseconds()
	}
	voicedAgoMs := int64(-1)
	if !p.lastVoiceAt.IsZero() {
		voicedAgoMs = time.Since(p.lastVoiceAt).Milliseconds()
	}
	logutil.Resolve(p.logger).Info("cascaded: turn committed",
		"audio_ms", PCMDurationMs(pcm),
		"heard_ms", PCMDurationMs(pcm[min(p.heardFrom, len(pcm)):]),
		"wall_ms", wallMs,
		"chunks", p.turnChunks,
		"silent_ms", p.silentForLocked(),
		"voiced_ago_ms", voicedAgoMs,
		"end_requested", p.endRequested,
		"voice_level", p.room.voice(p.cfg.SilenceRMSThreshold),
		"room_level", p.room.level)
	p.turnFirstChunkAt, p.turnChunks = time.Time{}, 0
}

// transcribeOptsLocked is what the session asks of a batch recogniser. Called with p.mu held.
func (p *Provider) transcribeOptsLocked() stt.TranscribeOpts {
	return stt.TranscribeOpts{
		Language:        p.locale,
		Keyterms:        p.keyterms,
		VocabularyHints: customize.RecognitionHints{Prompt: p.prompt, Keyterms: p.keyterms},
		Speaker:         p.speaker,
	}
}

// trimRoomLocked keeps the last quietLeadMs of a buffer in which nothing has been heard yet.
func (p *Provider) trimRoomLocked() {
	const lead = quietLeadMs * 32 // 16 kHz mono signed 16-bit: 32 bytes per millisecond
	if !p.lastVoiceAt.IsZero() || !p.lastSoundAt.IsZero() || len(p.buffer) < lead+lead/3 {
		return
	}
	trimmed := (len(p.buffer) - lead) &^ 1
	p.buffer = append([]byte(nil), p.buffer[trimmed:]...)
	p.voiceScanned = max(0, p.voiceScanned-trimmed)
	p.roomScanned = max(0, p.roomScanned-trimmed)
	p.wake = nil // seconds of silence lie between the phrase and whatever comes now: it is a turn like any other
}

func (p *Provider) fire() {
	select {
	case p.triggers <- struct{}{}:
	default:
	}
}

func (p *Provider) processorLoop(parent context.Context) {
	for {
		select {
		case <-parent.Done():
			return
		case <-p.closedCh:
			return
		case <-p.triggers:
			p.processOneTurn(parent)
		}
	}
}

type pendingTextTurn struct {
	seq  uint64
	text string
}

func (p *Provider) beginTurnLocked(parent context.Context) (context.Context, uint64, context.CancelFunc) {
	turnCtx, cancel := context.WithCancel(parent)
	p.latestSubmittedSeq++
	seq := p.latestSubmittedSeq
	if p.activeTurnCancel != nil {
		p.activeTurnCancel()
	}
	p.activeTurnSeq = seq
	p.activeTurnCancel = cancel
	p.turnActive = true
	p.turnOutputting, p.replyBegan = false, false
	p.bargeVoicedMs = 0
	return turnCtx, seq, cancel
}

func (p *Provider) beginSubmittedTurnLocked(parent context.Context, seq uint64) (context.Context, uint64, context.CancelFunc, bool) {
	if seq <= p.cancelledThrough {
		return nil, 0, nil, false
	}
	turnCtx, cancel := context.WithCancel(parent)
	if p.activeTurnCancel != nil {
		p.activeTurnCancel()
	}
	p.activeTurnSeq = seq
	p.activeTurnCancel = cancel
	p.turnActive = true
	p.turnOutputting, p.replyBegan = false, false
	p.bargeVoicedMs = 0
	return turnCtx, seq, cancel, true
}

func (p *Provider) endTurn(seq uint64, cancel context.CancelFunc) {
	cancel()
	p.mu.Lock()
	if p.activeTurnSeq == seq {
		p.activeTurnCancel = nil
		p.turnActive = false
		p.turnOutputting = false
		if p.pendingAudioChunks == 0 {
			p.bargeVoicedMs = 0
		}
	}
	p.mu.Unlock()
}

func (p *Provider) setTurnOutputting(seq uint64, active bool) {
	p.mu.Lock()
	if p.activeTurnSeq == seq {
		p.turnOutputting = active
		if !active && p.pendingAudioChunks == 0 {
			p.bargeVoicedMs = 0
		}
	}
	p.mu.Unlock()
}

// beginReplyLocked notes that the reply of the active turn can be heard from now on, so a voice may stop it.
func (p *Provider) beginReplyLocked(seq uint64) {
	if p.activeTurnSeq == seq && !p.replyBegan {
		p.replyBegan, p.bargeVoicedMs = true, 0
	}
}

func (p *Provider) processOneTurn(parent context.Context) {
	if parent.Err() != nil {
		return
	}
	// Drain queued SendText turns in submission order before buffered audio,
	// checking pendingTexts and claiming buffered audio + turnCtx atomically
	// under p.mu so a concurrent SendText cannot be overtaken by older audio.
	var (
		pcm        []byte
		heard      heardTurn
		live       *liveTurn
		wake       *wakeTurn
		early      *earlyRecognition
		ended      bool
		opts       stt.TranscribeOpts
		turnCtx    context.Context
		turnSeq    uint64
		turnCancel context.CancelFunc
	)
	for {
		if parent.Err() != nil {
			return
		}
		p.mu.Lock()
		if len(p.pendingTexts) > 0 {
			nextText := p.pendingTexts[0]
			p.pendingTexts = p.pendingTexts[1:]
			tCtx, tSeq, tCancel, ok := p.beginSubmittedTurnLocked(parent, nextText.seq)
			p.mu.Unlock()
			if !ok {
				continue
			}
			p.notUnderstood = 0
			err := p.runTurn(parent, tCtx, tSeq, p.agent, nextText.text, false)
			wasCanceled := tCtx.Err() != nil
			p.endTurn(tSeq, tCancel)
			if err != nil && !wasCanceled && parent.Err() == nil {
				p.emitError(turnFailureCode(err))
			}
			continue
		}
		// A trigger can outlive the turn it was sent for, and a text turn sends one too: what the buffer holds
		// now is taken only when it is a finished turn, never in the middle of a sentence.
		if len(p.buffer) == 0 || !p.turnEndedLocked() {
			p.mu.Unlock()
			return
		}
		take := len(p.buffer) &^ 1
		if take == 0 {
			p.buffer = nil
			p.endRequested = false
			p.voiceScanned, p.roomScanned = 0, 0
			p.resetVoiceConfirmLocked()
			p.mu.Unlock()
			return
		}
		pcm = p.buffer[:take]
		heard = heardTurn{pcm: pcm[min(p.heardFrom, len(pcm)):], room: p.room.reference(p.cfg.SilenceRMSThreshold)}
		wake, early = p.takeWakeLocked()
		ended, opts = p.endRequested, p.transcribeOptsLocked()
		p.logTurnCommitLocked(pcm)
		if take < len(p.buffer) && !ended {
			// Carry any split 16-bit sample's leading byte into the next turn so
			// odd-byte transport chunks never shift sample framing across turns.
			p.buffer = append([]byte(nil), p.buffer[take:]...)
		} else {
			p.buffer = nil
		}
		p.lastVoiceAt, p.lastSoundAt, p.endRequested, p.heardFrom = time.Time{}, time.Time{}, false, 0
		p.voicedUntil, p.soundedUntil = 0, 0
		p.voiceScanned, p.roomScanned = 0, 0
		live = p.takeLiveTurnLocked()
		p.resetVoiceConfirmLocked()
		turnCtx, turnSeq, turnCancel = p.beginTurnLocked(parent)
		p.mu.Unlock()
		break
	}
	defer p.endTurn(turnSeq, turnCancel)

	duration := float64(PCMDurationMs(pcm)) / 1000.0
	emit := func(m *Message) {
		select {
		case p.messages <- m:
		case <-p.closedCh:
		case <-turnCtx.Done():
		}
	}

	sttStarted := time.Now()
	var sttResult *stt.Result
	var err error
	streamed := false
	if live != nil {
		// The recogniser has heard the turn while it was spoken: its transcript is ready or
		// nearly so. Any turn it cannot serve is recognised from the buffered audio below.
		text, reason := live.recognized(turnCtx)
		if reason == "" {
			sttResult = &stt.Result{Text: text}
			streamed = true
		} else {
			logutil.Resolve(p.logger).Info("cascaded: live recognition did not serve the turn; using batch recognition", "reason", reason)
		}
	}
	if wake != nil {
		var words wakeWords
		words, err = p.wakeWords(turnCtx, wake, early, pcm, opts)
		if words.phraseOnly && !ended {
			return // the phrase alone is not a turn: the request is still to come
		}
		sttResult = words.result
	} else if sttResult == nil {
		sttResult, err = p.stt.Route(turnCtx, pcm, duration, opts)
	}
	p.noteSTT(time.Since(sttStarted), streamed)
	if err != nil {
		if turnCtx.Err() == nil && parent.Err() == nil {
			p.emitError("stt_failed")
		}
		return
	}
	if turnCtx.Err() != nil || parent.Err() != nil {
		return
	}
	if sttResult == nil || strings.TrimSpace(sttResult.Text) == "" {
		audio := pcm
		if wake != nil {
			audio = wake.withLead(pcm)
		}
		sttResult = p.answerWithoutWords(parent, turnCtx, turnSeq, audio, heard, opts, sttResult)
		if sttResult == nil {
			return
		}
		if wake != nil {
			words := wake.request(sttResult)
			if words.phraseOnly && !ended {
				return
			}
			sttResult = words.result
		}
		p.noteSTT(time.Since(sttStarted), false)
	}
	p.notUnderstood = 0
	sttResult.Text = normalizedWords(p.normalizeTranscript, sttResult.Text)
	emit(inputTranscriptMessage(sttResult))

	if err := p.runTurn(parent, turnCtx, turnSeq, p.agent, sttResult.Text, true); err != nil && turnCtx.Err() == nil && parent.Err() == nil {
		p.emitError(turnFailureCode(err))
	}
}

func inputTranscriptMessage(result *stt.Result) *Message {
	if result == nil {
		return &Message{InputTranscriptDone: true}
	}
	msg := &Message{
		InputTranscript:     strings.TrimSpace(result.Text),
		InputTranscriptDone: true,
	}
	if result.Speakers == nil || len(result.Speakers.Segments) == 0 {
		return msg
	}
	segment := result.Speakers.Segments[0]
	msg.InputSpeakerLabel = segment.SpeakerLabel
	msg.InputPersonID = segment.PersonID
	msg.InputDisplayName = segment.DisplayName
	msg.InputSpeakerConfidence = segment.SpeakerConfidence
	return msg
}

func inputTranscriptMessageFromSpeakerFrame(frame *speaker.SpeakerFrame) *Message {
	if frame == nil || strings.TrimSpace(frame.Text) == "" {
		return nil
	}
	msg := &Message{
		InputTranscript:     strings.TrimSpace(frame.Text),
		InputTranscriptDone: frame.IsFinal,
	}
	if frame.Segment != nil {
		msg.InputSpeakerLabel = frame.Segment.SpeakerLabel
		msg.InputPersonID = frame.Segment.PersonID
		msg.InputDisplayName = frame.Segment.DisplayName
		msg.InputSpeakerConfidence = frame.Segment.SpeakerConfidence
		return msg
	}
	if len(frame.Speakers) > 0 {
		msg.InputSpeakerLabel = frame.Speakers[0].Label
		msg.InputPersonID = frame.Speakers[0].PersonID
		msg.InputDisplayName = frame.Speakers[0].DisplayName
		msg.InputSpeakerConfidence = frame.Speakers[0].Confidence
	}
	return msg
}

func (p *Provider) runTurn(parent, ctx context.Context, turnSeq uint64, agent Agent, userText string, skipInputTranscript bool) (turnErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	timing := newTurnTiming()
	if sttMs, streamed, ok := p.takeSTT(); ok {
		timing.set("stt_ms", sttMs)
		if streamed {
			timing.set("stt_streamed", 1) // the live recogniser heard the turn while it was spoken
		} else {
			timing.set("stt_streamed", 0)
		}
	}
	p.setTurnOutputting(turnSeq, true)
	defer func() {
		p.setTurnOutputting(turnSeq, false)
		if parent.Err() != nil {
			return
		}
		_, notUnderstood := agent.(notUnderstoodReply)
		if ctx.Err() != nil {
			// Turn was cancelled (CancelResponse / barge-in): emit Done on the
			// session context so the adapter clears replyActive and advances
			// its receive epoch for the next utterance.
			select {
			case p.messages <- &Message{Done: true, NotUnderstood: notUnderstood}:
			case <-p.closedCh:
			case <-parent.Done():
			}
			return
		}
		if turnErr != nil {
			return
		}
		select {
		case p.messages <- &Message{Done: true, NotUnderstood: notUnderstood, Metadata: timing.snapshot(agent)}:
		case <-p.closedCh:
		case <-parent.Done():
		}
	}()
	if !skipInputTranscript {
		select {
		case p.messages <- &Message{InputTranscript: userText, InputTranscriptDone: true}:
		case <-p.closedCh:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	locale, voice, systemPrompt := p.currentInstructionSnapshot()
	historyBlurb := p.renderHistorySnapshot()
	agentInput := AgentInput{
		Utterance:         userText,
		Locale:            locale,
		Selection:         "",
		LastTranscription: historyBlurb,
		SystemPrompt:      systemPrompt,
	}
	if streamer, ok := agent.(StreamingAgent); ok && p.tts != nil {
		return p.runStreamedTurn(ctx, turnSeq, streamer, userText, agentInput, locale, voice, timing)
	}
	out, err := agent.Run(ctx, agentInput)
	if err != nil {
		return fmt.Errorf("agent: %w", err)
	}
	timing.mark("agent_ms")
	if err := ctx.Err(); err != nil {
		return err
	}
	responseText := strings.TrimSpace(out.Text)
	if responseText == "" {
		return nil
	}
	p.appendHistory(userText, responseText)

	select {
	case p.messages <- &Message{OutputTranscript: responseText, OutputTranscriptDone: true}:
	case <-p.closedCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}

	if p.tts == nil {
		return nil
	}
	ttsResult, err := p.tts.Synthesize(ctx, responseText, tts.SynthesizeOpts{
		Locale: locale,
		Voice:  voice,
		Speed:  p.cfg.TTSSpeed,
		Format: p.cfg.TTSFormat,
	})
	if err != nil {
		return fmt.Errorf("tts: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if ttsResult != nil && len(ttsResult.Audio) > 0 {
		timing.mark("first_audio_ms")
		for _, frag := range ChunkAudio(ttsResult.Audio, 8192) {
			if err := p.enqueueAudio(ctx, &Message{Audio: frag, turnSeq: turnSeq}); err != nil {
				if errors.Is(err, ErrClosed) {
					return nil
				}
				return err
			}
		}
	}
	return nil
}

func (p *Provider) currentInstructionSnapshot() (locale, voice, systemPrompt string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.locale, p.voice, renderSystemPrompt(p.systemPrompt, p.refinement)
}

func (p *Provider) appendHistory(user, assistant string) {
	if user == "" {
		return // a turn without words (answerWithoutWords) is nothing to refer back to
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessionCtx != nil && p.sessionCtx.Err() != nil {
		return
	}
	p.history = append(p.history, conversationTurn{User: user, Assistant: assistant})
	if len(p.history) > p.cfg.HistoryTurns {
		p.history = p.history[len(p.history)-p.cfg.HistoryTurns:]
	}
}

func (p *Provider) renderHistorySnapshot() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return renderHistory(p.history)
}

// emitError reports a failed turn as an error message, never as transcript
// text: "[turn_failed] ..." used to reach clients as the agent's reply.
func (p *Provider) emitError(code string) {
	code = SafeFailureCode(code)
	logutil.Resolve(p.logger).Warn("cascaded: emit error", "code", code)
	select {
	case p.messages <- &Message{ErrorCode: code, ErrorMessage: FailureMessage(code)}:
	case <-p.closedCh:
	}
}

// turnFailureCode is the agent's typed reason for a failed turn, or
// "turn_failed" when it names none.
func turnFailureCode(err error) string {
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return "turn_timeout"
	}
	var coded CodedError
	if errors.As(err, &coded) {
		if code := strings.TrimSpace(coded.Code()); code != "" {
			return SafeFailureCode(code)
		}
	}
	return "turn_failed"
}
