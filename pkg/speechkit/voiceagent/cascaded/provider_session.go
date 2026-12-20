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
)

// SendAudio appends PCM to the current turn buffer and triggers
// processing when a silence boundary is reached. Sustained speech while a
// reply is outputting cancels the active turn so full-duplex barge-in works
// on cascaded and registered-agent sessions as well as realtime providers.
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
	voiced := false
	speechStarted := false
	bargeTriggered := false
	var bargeCancel context.CancelFunc
	rms := ChunkRMS(chunk)
	if rms > p.cfg.SilenceRMSThreshold {
		now := time.Now()
		speechStarted = p.onSpeechStart != nil && now.Sub(p.lastVoiceAt) >= speechStartSilence
		p.lastVoiceAt = now
		voiced = true
	}
	if p.turnOutputting || (p.pendingAudioChunks > 0 && p.activeTurnSeq > p.cancelledThrough) {
		bargeRMS := max(p.cfg.SilenceRMSThreshold*1.8, cascadedBargeInMinRMS)
		if rms >= bargeRMS {
			p.bargeVoicedMs += PCMDurationMs(chunk)
			if p.bargeVoicedMs >= cascadedBargeInMs {
				bargeTriggered = true
				p.turnOutputting = false
				p.bargeVoicedMs = 0
				p.cancelledThrough = max(p.cancelledThrough, p.activeTurnSeq)
				bargeCancel = p.activeTurnCancel
				p.activeTurnCancel = nil
			}
		} else {
			p.bargeVoicedMs = 0
		}
	}
	p.feedLiveTurnLocked(ctx, chunk, voiced)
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
