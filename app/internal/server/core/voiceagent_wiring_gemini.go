//go:build linux

package core

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	vsserver "github.com/kombifyio/SpeechKit/app/internal/server/voiceagent"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/live/gemini"
)

// ── Gemini Live provider factory + bridge ───────────────────────────────────
//
// Gemini Live is an opt-in BYOK provider: buildProviderFactory registers it
// only when [providers.google] is enabled or the deployment explicitly selects
// it as the Voice Agent provider. It is never an implicit default.

type geminiProviderFactory struct {
	region string
}

func (f *geminiProviderFactory) NewProvider() vsserver.LiveProviderAdapter {
	return &geminiLiveBridge{inner: gemini.New(), region: f.region}
}

// geminiLiveBridge adapts the public gemini.Provider to the narrow interface
// the WebSocket handler consumes. The translation is mostly field-for-field;
// live enum types are rebuilt from the string fields on
// vsserver.LiveConfigFrame.
type geminiLiveBridge struct {
	mu      sync.Mutex
	inner   *gemini.Provider
	region  string
	lastCfg live.LiveConfig
}

func (b *geminiLiveBridge) Connect(ctx context.Context, cfg vsserver.LiveConfigFrame) error {
	if cfg.APIKey == "" {
		return errors.New("voiceagent: no Google API key configured for this deployment")
	}
	liveCfg := live.LiveConfig{
		Provider:         "google",
		Model:            cfg.Model,
		FallbackModel:    cfg.FallbackModel,
		APIKey:           cfg.APIKey,
		Voice:            cfg.Voice,
		FrameworkPrompt:  cfg.SystemPrompt,
		RefinementPrompt: cfg.RefinementPrompt,
		VocabularyHint:   cfg.VocabularyHint,
		Locale:           cfg.Locale,
		Region:           b.region,
		Speaker:          cfg.Speaker,
		Options:          vocabularyOptions(cfg.Keyterms, cfg.VocabularyPrompt),
		Tools:            kernelToolDefinitions(cfg.Tools),
		Policies: live.LivePolicies{
			EnableInputAudioTranscription:  true,
			EnableOutputAudioTranscription: true,
			EnableAffectiveDialog:          cfg.EnableAffectiveDialog,
			Proactivity: live.ProactivityPolicy{
				ProactiveAudio: cfg.ProactiveAudio,
				ProactiveVideo: cfg.ProactiveVideo,
			},
			Thinking: live.ThinkingPolicy{
				Enabled:         cfg.ThinkingEnabled,
				IncludeThoughts: cfg.IncludeThoughts,
				ThinkingBudget:  cfg.ThinkingBudget,
				ThinkingLevel:   live.ThinkingLevel(strings.ToLower(strings.TrimSpace(cfg.ThinkingLevel))),
			},
			ContextCompression: live.ContextCompressionPolicy{
				Enabled:       cfg.ContextCompressionEnabled,
				TriggerTokens: cfg.ContextCompressionTriggerTokens,
				TargetTokens:  cfg.ContextCompressionTargetTokens,
			},
			ActivityDetection: live.ActivityDetectionPolicy{
				Automatic:         cfg.Automatic,
				StartSensitivity:  live.StartSensitivity(strings.ToLower(cfg.StartSensitivity)),
				EndSensitivity:    live.EndSensitivity(strings.ToLower(cfg.EndSensitivity)),
				PrefixPaddingMs:   cfg.PrefixPaddingMs,
				SilenceDurationMs: cfg.SilenceDurationMs,
				ActivityHandling:  live.ActivityHandling(strings.ToLower(cfg.ActivityHandling)),
				TurnCoverage:      live.TurnCoverage(strings.ToLower(cfg.TurnCoverage)),
			},
		},
	}
	b.mu.Lock()
	b.lastCfg = liveCfg
	b.mu.Unlock()
	if err := b.inner.Connect(ctx, liveCfg); err != nil {
		slog.Warn("voiceagent: Gemini Live connect failed", "err", err)
		return err
	}
	return nil
}

func (b *geminiLiveBridge) SendAudio(chunk []byte) error { return b.inner.SendAudio(chunk) }
func (b *geminiLiveBridge) SendAudioStreamEnd() error    { return b.inner.SendAudioStreamEnd() }
func (b *geminiLiveBridge) SendText(text string) error   { return b.inner.SendText(text) }
func (b *geminiLiveBridge) Close() error                 { return b.inner.Close() }
func (b *geminiLiveBridge) Name() string                 { return b.inner.Name() }
func (b *geminiLiveBridge) SupportsLiveKitTransport() bool {
	return true
}

func (b *geminiLiveBridge) UpdateInstructions(ctx context.Context, cfg vsserver.LiveConfigFrame) error {
	b.mu.Lock()
	liveCfg := b.lastCfg
	if cfg.Model != "" {
		liveCfg.Model = cfg.Model
	}
	if cfg.Voice != "" {
		liveCfg.Voice = cfg.Voice
	}
	liveCfg.FrameworkPrompt = cfg.SystemPrompt
	liveCfg.RefinementPrompt = cfg.RefinementPrompt
	if cfg.VocabularyHint != "" {
		liveCfg.VocabularyHint = cfg.VocabularyHint
	}
	if cfg.Locale != "" {
		liveCfg.Locale = cfg.Locale
	}
	updateCfg := liveCfg
	if len(cfg.Tools) > 0 {
		tools := kernelToolDefinitions(cfg.Tools)
		liveCfg.Tools = tools
		updateCfg.Tools = tools
	} else {
		updateCfg.Tools = nil
	}
	b.lastCfg = liveCfg
	b.mu.Unlock()
	return b.inner.UpdateInstructions(ctx, updateCfg)
}

func (b *geminiLiveBridge) SendToolResponse(frame vsserver.ToolResponseFrame) error {
	return b.inner.SendToolResponse(live.ToolResponse{
		ID:       frame.ID,
		Name:     frame.Name,
		Response: frame.Response,

		Scheduling:           live.ToolResponseScheduling(frame.Scheduling),
		FollowUpInstructions: frame.FollowUpInstructions,
	})
}

func (b *geminiLiveBridge) Receive(ctx context.Context) (*vsserver.LiveMessage, error) {
	msg, err := b.inner.Receive(ctx)
	if err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, nil
	}
	return mapKernelLiveMessage(msg), nil
}
