//go:build linux

package voiceagent

import (
	"context"

	"github.com/kombifyio/SpeechKit/app/internal/ai/flowadapt"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/cascaded"
)

// The cascaded provider implementation lives in the public
// pkg/speechkit/voiceagent/cascaded package (cross-platform). This file is
// the Linux-only adapter that translates between the server's local
// LiveConfigFrame / LiveMessage types and the cross-platform
// cascaded.SessionConfig / cascaded.Message types so the existing call
// sites in app/internal/server/core/voiceagent_wiring.go keep compiling
// against the same public names.

// Re-export the cascaded types under their historical server-package
// names. These aliases are intentionally type aliases (not new types)
// so existing code that passes app.STTRouter / app.TTSRouter etc.
// continues to type-check without conversions.
type (
	CascadedConfig = cascaded.Config
	CascadedSTT    = cascaded.STT
	CascadedAgent  = cascaded.Agent
	CascadedTTS    = cascaded.TTS
	CascadedDeps   = cascaded.Deps
)

// CascadedProvider wraps cascaded.Provider and adapts its
// SessionConfig/Message types to the server's LiveConfigFrame/
// LiveMessage types so the result satisfies LiveProviderAdapter.
type CascadedProvider struct {
	inner *cascaded.Provider
	// slot is the pipeline's agent slot when the host wired one: a hosted session binds its
	// mode reasoner to it (mode_chat.go).
	slot *ModeAgentSlot
}

// NewCascadedProvider preserves the historical constructor name.
func NewCascadedProvider(deps CascadedDeps) *CascadedProvider {
	slot, _ := deps.Agent.(*ModeAgentSlot)
	return &CascadedProvider{inner: cascaded.NewProvider(deps), slot: slot}
}

// NewAgentFlowAdapter bridges the server's agent flow to cascaded.Agent for
// app/internal/server/core/voiceagent_wiring.go.
var NewAgentFlowAdapter = flowadapt.NewCascadedAgent

// Connect translates the rich server LiveConfigFrame into a minimal
// cascaded.SessionConfig and forwards.
func (p *CascadedProvider) Connect(ctx context.Context, cfg LiveConfigFrame) error {
	return p.inner.Connect(ctx, cascaded.SessionConfig{
		Locale:              cfg.Locale,
		Voice:               cfg.Voice,
		SystemPrompt:        cfg.SystemPrompt,
		RefinementPrompt:    cfg.RefinementPrompt,
		Speaker:             cfg.Speaker,
		Keyterms:            cfg.Keyterms,
		Prompt:              cfg.VocabularyPrompt,
		NormalizeTranscript: cfg.NormalizeTranscript,
	})
}

// UpdateInstructions translates rich LiveConfigFrame to SessionConfig.
func (p *CascadedProvider) UpdateInstructions(ctx context.Context, cfg LiveConfigFrame) error {
	return p.inner.UpdateInstructions(ctx, cascaded.SessionConfig{
		Locale:              cfg.Locale,
		Voice:               cfg.Voice,
		SystemPrompt:        cfg.SystemPrompt,
		RefinementPrompt:    cfg.RefinementPrompt,
		Speaker:             cfg.Speaker,
		Keyterms:            cfg.Keyterms,
		Prompt:              cfg.VocabularyPrompt,
		NormalizeTranscript: cfg.NormalizeTranscript,
	})
}

// SendAudio delegates.
func (p *CascadedProvider) SendAudio(chunk []byte) error { return p.inner.SendAudio(chunk) }

// StartWake delegates (wakeStarter).
func (p *CascadedProvider) StartWake(start cascaded.WakeStart) bool { return p.inner.StartWake(start) }

// SendAudioStreamEnd delegates.
func (p *CascadedProvider) SendAudioStreamEnd() error { return p.inner.SendAudioStreamEnd() }

// SendText delegates.
func (p *CascadedProvider) SendText(text string) error { return p.inner.SendText(text) }

// CancelResponse aborts the current cascaded turn (agent + TTS) and clears queued audio.
func (p *CascadedProvider) CancelResponse() error { return p.inner.CancelResponse() }

// ResponsePending reports whether a cascaded turn is currently executing.
func (p *CascadedProvider) ResponsePending() bool { return p.inner.ResponsePending() }

// Receive blocks for the next cascaded.Message and translates it into
// the server's LiveMessage type.
func (p *CascadedProvider) Receive(ctx context.Context) (*LiveMessage, error) {
	msg, err := p.inner.Receive(ctx)
	if err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, nil
	}
	if msg.ErrorCode != "" {
		return &LiveMessage{ErrorCode: msg.ErrorCode, ErrorMessage: msg.ErrorMessage}, nil
	}
	out := &LiveMessage{
		Interrupted:            msg.Interrupted,
		Done:                   msg.Done,
		NotUnderstood:          msg.NotUnderstood,
		Audio:                  msg.Audio,
		InputTranscript:        msg.InputTranscript,
		InputTranscriptDone:    msg.InputTranscriptDone,
		InputSpeakerLabel:      msg.InputSpeakerLabel,
		InputPersonID:          msg.InputPersonID,
		InputDisplayName:       msg.InputDisplayName,
		InputSpeakerConfidence: msg.InputSpeakerConfidence,
		OutputTranscript:       msg.OutputTranscript,
		OutputTranscriptDone:   msg.OutputTranscriptDone,
		ProviderMetadata:       map[string]any{"provider_event": "cascaded.message"},
	}
	if len(msg.Metadata) > 0 {
		out.ProviderMetadata["turn_timing"] = msg.Metadata
	}
	out.EventTypes = inferServerEventTypes(out)
	if len(out.EventTypes) > 0 {
		out.EventType = out.EventTypes[0]
	}
	return out, nil
}

// Close delegates.
func (p *CascadedProvider) Close() error { return p.inner.Close() }

// Name returns the provider identifier.
func (p *CascadedProvider) Name() string { return p.inner.Name() }
