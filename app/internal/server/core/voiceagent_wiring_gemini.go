//go:build linux

package core

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/kombifyio/SpeechKit/app/internal/config"
	vsserver "github.com/kombifyio/SpeechKit/app/internal/server/voiceagent"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/live/gemini"
)

// ── Gemini Live provider factory + bridge ───────────────────────────────────
//
// Gemini Live is an opt-in BYOK provider: buildProviderFactory registers it
// only when [providers.google] is enabled or the deployment explicitly selects
// it as the Voice Agent provider. It is never an implicit default. With
// [providers.google] vertex_project and vertex_location set, every session runs
// on Vertex AI with the host's Application Default Credentials and no API key.

type geminiProviderFactory struct {
	region string
	vertex *gemini.Vertex // nil: Gemini API with the Google AI API key
}

// newGeminiProviderFactory builds the Gemini Live factory and its status line.
// On Vertex it uses the process-wide Application Default Credentials
// (googleVertexCredentials), so every session, Gemini TTS and Gemini
// Transcribe share their cached token.
func newGeminiProviderFactory(cfg *config.Config) (*geminiProviderFactory, string) {
	google := cfg.Providers.Google
	factory := &geminiProviderFactory{region: google.Region}
	if !config.GeminiVertex(cfg) {
		if resolveRealtimeAPIKey(cfg, ProviderGemini) == "" {
			return factory, "degraded: no Google API key; Gemini Live sessions will fail at upgrade"
		}
		return factory, "ready (gemini)"
	}
	factory.vertex = &gemini.Vertex{
		Project:  strings.TrimSpace(google.VertexProject),
		Location: strings.TrimSpace(google.VertexLocation),
		Model:    strings.TrimSpace(google.VertexLiveModel),
	}
	where := googleVertexWhere(cfg)
	creds, err := googleVertexCredentials()
	if err != nil {
		slog.Warn("voiceagent: Gemini Live on Vertex AI has no Google Cloud credentials", "vertex", where, "err", err)
		return factory, "degraded: Gemini Live on Vertex AI (" + where + ") found no Google Cloud credentials; sessions will fail at upgrade"
	}
	factory.vertex.Credentials = creds
	return factory, "ready (gemini on Vertex AI " + where + ")"
}

func (f *geminiProviderFactory) NewProvider() vsserver.LiveProviderAdapter {
	if f.vertex != nil {
		return &geminiLiveBridge{inner: gemini.NewVertex(*f.vertex), region: f.region, vertex: true}
	}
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
	vertex  bool // Vertex AI: OAuth credentials, the frame's API key is not used
	lastCfg live.LiveConfig
}

func (b *geminiLiveBridge) Connect(ctx context.Context, cfg vsserver.LiveConfigFrame) error {
	apiKey := cfg.APIKey
	if b.vertex {
		apiKey = ""
	} else if apiKey == "" {
		return errors.New("voiceagent: no Google API key configured for this deployment")
	}
	liveCfg := live.LiveConfig{
		Provider:         "google",
		Model:            cfg.Model,
		FallbackModel:    cfg.FallbackModel,
		APIKey:           apiKey,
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
