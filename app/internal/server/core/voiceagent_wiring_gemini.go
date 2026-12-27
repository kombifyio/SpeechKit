//go:build linux

package core

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/SpeechKit/app/internal/config"
	vsserver "github.com/kombifyio/SpeechKit/app/internal/server/voiceagent"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/live/deepgram"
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
	cfg    *config.Config
	region string
	vertex *gemini.Vertex // nil: Gemini API with the Google AI API key
	plan   *geminiPlanKey // nil: no prepaid key before Vertex
}

// geminiPlanKey is the prepaid Gemini API key sessions use before Vertex. A
// key that just failed is skipped for a while, so no session start pays for a
// second attempt that is known to fail.
type geminiPlanKey struct {
	key string

	mu    sync.Mutex
	until time.Time
}

const (
	// geminiPlanConnectTimeout bounds the attempt on the prepaid key: the
	// person is waiting, and Vertex answers the same session.
	geminiPlanConnectTimeout = 2500 * time.Millisecond
	// geminiPlanRefusedPause follows a key without credits or rights, which no
	// retry changes; geminiPlanFailedPause follows everything else.
	geminiPlanRefusedPause = 15 * time.Minute
	geminiPlanFailedPause  = time.Minute
)

func (p *geminiPlanKey) usable(now time.Time) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return !now.Before(p.until)
}

func (p *geminiPlanKey) failed(now time.Time, err error) time.Duration {
	pause := geminiPlanFailedPause
	if geminiKeyRefused(err) {
		pause = geminiPlanRefusedPause
	}
	p.mu.Lock()
	// Sessions fail side by side; the shorter pause never cuts the longer one.
	if until := now.Add(pause); until.After(p.until) {
		p.until = until
	}
	p.mu.Unlock()
	return pause
}

// geminiKeyRefused reports whether Google refused the key itself: no credits,
// an exhausted quota, or no right to the model. The Live endpoint says so only
// in the text of the close frame.
func geminiKeyRefused(err error) bool {
	text := strings.ToLower(err.Error())
	for _, mark := range []string{"credits are depleted", "prepayment", "quota", "resource_exhausted", "api key not valid", "api_key_invalid", "permission_denied"} {
		if strings.Contains(text, mark) {
			return true
		}
	}
	return false
}

// newGeminiProviderFactory builds the Gemini Live factory and its status line.
// On Vertex it uses the process-wide Application Default Credentials
// (googleVertexCredentials), so every session, Gemini TTS and Gemini
// Transcribe share their cached token.
func newGeminiProviderFactory(cfg *config.Config) (*geminiProviderFactory, string) {
	google := cfg.Providers.Google
	factory := &geminiProviderFactory{cfg: cfg, region: google.Region}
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
	if name := strings.TrimSpace(google.PlanAPIKeyEnv); name != "" {
		if key := strings.TrimSpace(os.Getenv(name)); key != "" {
			factory.plan = &geminiPlanKey{key: key}
			return factory, "ready (gemini on the prepaid API key, then Vertex AI " + where + ")"
		}
	}
	return factory, "ready (gemini on Vertex AI " + where + ")"
}

// EUQualified reports whether Gemini Live sessions stay inside the EU: on
// Vertex AI in an EU location with credentials (vsserver.EUQualifier). The
// prepaid key runs on the Gemini API, so an EU session never uses it.
func (f *geminiProviderFactory) EUQualified() bool {
	return f.vertex != nil && f.vertex.Credentials != nil && gemini.VertexLocationInEU(f.vertex.Location)
}

// AdaptConfig gives a Gemini Live session the config it must receive when it
// takes over from a failed provider (vsserver.ProviderConfigAdapter): this
// deployment's Google key (none on Vertex AI), its own default Live model and a
// voice of the same gender. No credential or model id of the failed provider
// reaches Google.
func (f *geminiProviderFactory) AdaptConfig(cfg vsserver.LiveConfigFrame) vsserver.LiveConfigFrame {
	cfg.APIKey = ""
	if f.vertex == nil && f.cfg != nil {
		cfg.APIKey = resolveRealtimeAPIKey(f.cfg, ProviderGemini)
	}
	cfg.Model = ""
	cfg.FallbackModel = ""
	if deepgram.VoiceMasculine(cfg.Voice) {
		cfg.Voice = "Puck"
	} else {
		cfg.Voice = "Kore"
	}
	return cfg
}

func (f *geminiProviderFactory) NewProvider() vsserver.LiveProviderAdapter {
	if f.vertex != nil {
		return &geminiLiveBridge{inner: gemini.NewVertex(*f.vertex), region: f.region, vertex: true, plan: f.plan}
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
	plan    *geminiPlanKey
	lastCfg live.LiveConfig
	closed  bool
}

// provider is the connection that serves the session: Connect may replace the
// Vertex provider with one on the prepaid key.
func (b *geminiLiveBridge) provider() *gemini.Provider {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.inner
}

// connectPlan opens the session on the prepaid key and reports whether it
// serves it. Every failure leaves the session to Vertex.
func (b *geminiLiveBridge) connectPlan(ctx context.Context, cfg live.LiveConfig) bool {
	if !b.plan.usable(time.Now()) {
		return false
	}
	planCtx, cancel := context.WithTimeout(ctx, geminiPlanConnectTimeout)
	defer cancel()
	cfg.APIKey = b.plan.key
	provider := gemini.New()
	if err := provider.Connect(planCtx, cfg); err != nil {
		if ctx.Err() != nil {
			return false
		}
		slog.Warn("voiceagent: Gemini Live prepaid key did not open the session; Vertex AI serves it",
			"refused", geminiKeyRefused(err), "paused", b.plan.failed(time.Now(), err).String())
		return false
	}
	b.mu.Lock()
	ended := b.closed || ctx.Err() != nil
	if !ended {
		b.inner = provider
	}
	b.mu.Unlock()
	if ended {
		// The session ended while its connection opened: nobody closes it later.
		_ = provider.Close()
	}
	return !ended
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
				SilenceDurationMs: live.ResolveSilenceDurationMs(ProviderGemini, cfg.SilenceDurationMs),
				ActivityHandling:  live.ActivityHandling(strings.ToLower(cfg.ActivityHandling)),
				TurnCoverage:      live.TurnCoverage(strings.ToLower(cfg.TurnCoverage)),
			},
		},
	}
	b.mu.Lock()
	b.lastCfg = liveCfg
	b.mu.Unlock()
	// The prepaid key runs on the Gemini API, which has no EU guarantee: an EU
	// session goes to Vertex AI directly.
	if !netsec.DataProfileEU(ctx) && b.connectPlan(ctx, liveCfg) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.provider().Connect(ctx, liveCfg); err != nil {
		slog.Warn("voiceagent: Gemini Live connect failed", "err", err)
		return err
	}
	return nil
}

func (b *geminiLiveBridge) SendAudio(chunk []byte) error { return b.provider().SendAudio(chunk) }
func (b *geminiLiveBridge) SendAudioStreamEnd() error    { return b.provider().SendAudioStreamEnd() }
func (b *geminiLiveBridge) SendText(text string) error   { return b.provider().SendText(text) }
func (b *geminiLiveBridge) Name() string                 { return b.provider().Name() }
func (b *geminiLiveBridge) SupportsLiveKitTransport() bool {
	return true
}

func (b *geminiLiveBridge) Close() error {
	b.mu.Lock()
	b.closed = true
	inner := b.inner
	b.mu.Unlock()
	return inner.Close()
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
	return b.provider().UpdateInstructions(ctx, updateCfg)
}

func (b *geminiLiveBridge) SendToolResponse(frame vsserver.ToolResponseFrame) error {
	return b.provider().SendToolResponse(live.ToolResponse{
		ID:       frame.ID,
		Name:     frame.Name,
		Response: frame.Response,

		Scheduling:           live.ToolResponseScheduling(frame.Scheduling),
		FollowUpInstructions: frame.FollowUpInstructions,
	})
}

func (b *geminiLiveBridge) Receive(ctx context.Context) (*vsserver.LiveMessage, error) {
	msg, err := b.provider().Receive(ctx)
	if err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, nil
	}
	return mapKernelLiveMessage(msg), nil
}
