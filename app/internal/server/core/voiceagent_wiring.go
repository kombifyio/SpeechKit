//go:build linux

package core

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/app/internal/config"
	internalcustomize "github.com/kombifyio/SpeechKit/app/internal/customize"
	vsserver "github.com/kombifyio/SpeechKit/app/internal/server/voiceagent"
	"github.com/kombifyio/SpeechKit/app/internal/store"
	speechcustomize "github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
	dgstt "github.com/kombifyio/SpeechKit/pkg/speechkit/x/stt/deepgram"
	localstt "github.com/kombifyio/SpeechKit/pkg/speechkit/x/stt/local"
)

var optionalVoiceAgentWiring []func(context.Context, *config.Config, *App, *vsserver.Handler, *vsserver.SessionManager)

// Supported provider strings for cfg.VoiceAgent.Provider.
const (
	ProviderGemini       = "gemini"
	ProviderOpenAI       = "openai"
	ProviderGPTLive      = "gpt-live"
	ProviderXAI          = "xai"
	ProviderDeepgram     = "deepgram"
	ProviderAssemblyAI   = "assemblyai"
	ProviderCascaded     = "cascaded"
	ProviderKombifyAgent = "kombify-agent"
	ProviderMoshi        = "moshi"
)

// buildVoiceAgentHandler wires the server-target Voice Agent handler,
// dispatching between Gemini Live, Deepgram, AssemblyAI, OpenAI, Cascaded, and
// Moshi providers based on cfg.VoiceAgent.Provider.
//
// /readyz surfaces the selected provider's state; the handler is always
// mounted so POST /v1/voiceagent/sessions works even when the provider
// itself is degraded (clients get a `provider_connect_failed` error at WS
// upgrade rather than a 404 at session creation — operators can then read
// /readyz to see why).
func buildVoiceAgentHandler(ctx context.Context, cfg *config.Config, app *App) (*vsserver.Handler, string, error) {
	// Single source of truth with the catalog readiness surface: GET
	// /v1/catalog/readiness marks the voice_agent profile Active from the
	// same derivation, so the profile shown active is the provider that
	// actually serves a default session.
	defaultProvider := config.EffectiveVoiceAgentProvider(cfg)
	usageReporter, err := buildVoiceUsageReporter()
	if err != nil {
		return nil, "voice usage reporting unavailable", err
	}

	// Register a factory for every Voice-Agent-capable provider that builds on
	// this deployment so a client can switch backend per session via the WS
	// start frame ("laufend wechseln" without a redeploy). The switchable set
	// is the configured default plus Deepgram (native), OpenAI gpt-realtime
	// (native), AssemblyAI Voice Agent (native), Cascaded (STT router -> LLM
	// -> TTS), and — only when the operator opted into [providers.google] or
	// [providers.xai] — Gemini Live and xAI Grok Voice (native). Providers whose keys/deps are missing are skipped
	// and surfaced in the status line rather than failing the handler.
	candidates := dedupeProviders(defaultProvider, ProviderDeepgram, ProviderGemini, ProviderOpenAI, ProviderGPTLive, ProviderXAI, ProviderAssemblyAI, ProviderCascaded, ProviderKombifyAgent, "anonymous-guide")
	factories := make(map[string]vsserver.ProviderFactory, len(candidates))
	statusByProvider := make(map[string]string, len(candidates))
	for _, p := range candidates {
		f, st, err := buildProviderFactory(ctx, cfg, app, p)
		if err != nil {
			statusByProvider[p] = "unavailable: " + err.Error()
			slog.Info("voiceagent: provider not registered (per-session switch disabled for it)", "provider", p, "reason", err)
			continue
		}
		factories[p] = f
		statusByProvider[p] = st
	}
	if factories[defaultProvider] == nil {
		return nil, "no usable default voice agent provider", errors.New("voiceagent: default provider " + defaultProvider + " is unavailable: " + statusByProvider[defaultProvider])
	}
	// Status line leads with the default provider's status (bootstrap prefix-
	// matches "ready"/"degraded"/"partial" on it), then lists the switchable
	// alternates that registered successfully.
	alts := make([]string, 0, len(factories))
	for p := range factories {
		if p != defaultProvider {
			alts = append(alts, p)
		}
	}
	sort.Strings(alts)
	status := statusByProvider[defaultProvider]
	if len(alts) > 0 {
		status += "; switchable: " + strings.Join(alts, ", ")
	}

	ticketTTL := time.Duration(cfg.Server.TicketTTLSec) * time.Second
	if cfg.Server.TicketTTLSec <= 0 {
		ticketTTL = 0
	}
	limits := cfg.VoiceAgentSessionLimits()
	manager, err := vsserver.NewSessionManager(vsserver.Options{
		TicketTTL:                      ticketTTL,
		MaxGlobalSessions:              limits.MaxGlobalSessions,
		MaxPerIdentitySessions:         limits.MaxPerIdentitySessions,
		MaxPreparedPerIdentitySessions: limits.MaxPreparedPerIdentitySessions,
		MaxAnonymousSessions:           limits.MaxAnonymousSessions,
	})
	if err != nil {
		return nil, status, err
	}

	resolver := &personaResolver{
		cfg:      cfg,
		registry: app.PersonaRegistry,
	}

	idleTimeout := time.Duration(cfg.Server.VoiceAgentIdleTimeoutSec) * time.Second
	if cfg.Server.VoiceAgentIdleTimeoutSec < 0 {
		// Negative value disables the watchdog explicitly. Pass through
		// untouched; vsserver.New treats negatives as "disabled".
		idleTimeout = -1
	}
	// 0 keeps the adapter default (15 s); a negative value disables it.
	heartbeat := time.Duration(cfg.Server.VoiceAgentHeartbeatSec) * time.Second
	if cfg.Server.VoiceAgentHeartbeatSec < 0 {
		heartbeat = -1
	}
	maxSessionDuration := time.Duration(cfg.Server.VoiceAgentMaxSessionSec) * time.Second
	if cfg.Server.VoiceAgentMaxSessionSec <= 0 {
		maxSessionDuration = 0
	}

	if cfg.Server.RequireVoiceBudget {
		// A deployment that admits sessions through the Gateway runs their think turns in the owner's mode
		// with a narrow Ed25519 service token: it does not start without the key.
		if err := vsserver.ModeTurnSignerPreflight(); err != nil {
			return nil, "unavailable: " + err.Error(), err
		}
	}
	h, err := vsserver.New(vsserver.HandlerOptions{
		Manager:            manager,
		Providers:          factories,
		DefaultProvider:    defaultProvider,
		FailoverProvider:   ProviderDeepgram,
		SecondFailover:     ProviderOpenAI,
		Persona:            resolver,
		PublicURL:          cfg.Server.PublicURL,
		AllowedOrigins:     cfg.Server.CORSAllowedOrigins,
		TrustedProxyCIDRs:  cfg.Server.TrustedProxyCIDRs,
		IdleTimeout:        idleTimeout,
		Heartbeat:          heartbeat,
		MaxSessionDuration: maxSessionDuration,
		RequireVoiceBudget: cfg.Server.RequireVoiceBudget,
		Store:              app.Store,
		LiveKit:            buildLiveKitIssuer(cfg, app),
		ReadLimit:          cfg.Server.WSReadLimitBytes,
		Usage:              usageReporter,
		AssemblyAIKey:      resolveRealtimeAPIKey(cfg, ProviderAssemblyAI),

		RegisteredAgentSigningSecret: func() string { return os.Getenv("KOMBIFY_A2A_DELEGATION_SIGNING_SECRET") },
		NativeConsentReader:          buildNativeVoiceConsentReader(),
		WakeVerifier:                 buildWakeVerifier(ctx, cfg),
		PersonalWake:                 personalWakeLookup(app),
		Vocabulary:                   buildVoiceAgentVocabulary(cfg, app),
		NoticeTTS:                    buildVoiceNoticeTTS(app),
	})
	if err != nil {
		return nil, status, err
	}
	for _, wire := range optionalVoiceAgentWiring {
		wire(ctx, cfg, app, h, manager)
	}
	// The cleanup loop walks the provider-resource journal of every tenant
	// once a minute.
	h.StartNativeCleanup(ctx)
	return h, status, nil
}

// buildVoiceNoticeTTS is the server's speech output, which says in one short line that a conversation's
// provider failed instead of leaving the person in silence. Without TTS no notice is spoken.
func buildVoiceNoticeTTS(app *App) vsserver.CascadedTTS {
	if app == nil || !app.TTSEnabled || app.TTSRouter == nil {
		return nil
	}
	return vsserver.NewDownlinkTTS(app.TTSRouter)
}

// buildVoiceAgentVocabulary resolves a session's recognition vocabulary with
// the same customization resolver Dictation and Assist use: the configured
// templates, the operator vocabulary ([[customization.terms]]) and the
// owner's own words, narrowed by the signed vocabulary preference.
func buildVoiceAgentVocabulary(cfg *config.Config, app *App) vsserver.VocabularyResolver {
	active := append([]string(nil), cfg.Customization.ActiveTemplateIDs...)
	return func(ctx context.Context, userID, orgID string, prefs vsserver.VoicePrefs, locale string) (vsserver.SessionVocabulary, error) {
		scope := speechstorage.ScopeFromContext(ctx)
		scope.UserID, scope.TenantID = userID, orgID
		ctx = speechstorage.WithScope(ctx, scope)
		ctx = internalcustomize.WithVocabularyRef(ctx, prefs.Vocabulary)
		service := internalcustomize.NewService(internalcustomize.ServiceOptions{
			Store:             app.Store,
			ScopeOrder:        speechcustomize.DefaultServerScopeOrder(),
			ActiveTemplateIDs: active,
		})
		resolved, err := service.Resolve(ctx, speechcustomize.Context{
			Mode:              speechcustomize.ModeVoiceAgent,
			Language:          locale,
			Stage:             speechcustomize.StagePostSTT,
			ActiveTemplateIDs: active,
		})
		if err != nil {
			if store.IsDBContextError(err) {
				slog.Warn("voiceagent: resolve vocabulary rejected by database context", "db_context_error", true, "err", err)
				return vsserver.SessionVocabulary{}, err
			}
			slog.Warn("voiceagent: resolve vocabulary failed", "err", err)
			return vsserver.SessionVocabulary{}, nil
		}
		var normalize func(string) string
		if resolved.Applier != nil && len(resolved.Replacements) > 0 {
			applier := resolved.Applier
			normalize = func(text string) string {
				return applier.Apply(text).Text
			}
		}
		// Canonical terms only for native keyterms: native voice agents have no
		// post-STT replacement, so a boosted mishearing would reach the
		// conversation as written. Cascaded pipelines additionally apply
		// post-STT replacements via Normalize.
		return vsserver.SessionVocabulary{
			Keyterms:  internalcustomize.CanonicalTerms(resolved.Words),
			Prompt:    resolved.Prompt,
			Hint:      resolved.VoiceAgentHint,
			Normalize: normalize,
		}, nil
	}
}

// vocabularyOptions carries session keyterms and prompt hints as the provider
// option layer of a LiveConfig; providers whose manifest maps keyterms or
// prompt_hint send them on their listen/transcription leg.
func vocabularyOptions(keyterms []string, prompt string) provideropts.Values {
	opts := provideropts.Values{}
	if len(keyterms) > 0 {
		opts[provideropts.OptionKeyterms] = append([]string(nil), keyterms...)
	}
	if trimmed := strings.TrimSpace(prompt); trimmed != "" {
		opts[provideropts.OptionPromptHint] = trimmed
	}
	if len(opts) == 0 {
		return nil
	}
	return opts
}

// buildWakeVerifier backs the two-stage wake word check. With a Parakeet
// model configured ([voice_agent.wake] local_stt_model or
// SPEECHKIT_WAKE_STT_MODEL) the on-box sidecar transcribes the first 1.7 s and
// the Deepgram batch transcription answers only while the sidecar is not
// ready or fails. Without a model, Deepgram decides alone; every Deepgram
// request carries the training opt-out. Without either, the
// stage is off and wake candidates run unverified.
func buildWakeVerifier(ctx context.Context, cfg *config.Config) vsserver.WakeVerifier {
	cloud := buildCloudWakeVerifier(cfg)
	model := strings.TrimSpace(cfg.VoiceAgent.Wake.LocalSTTModel)
	if model == "" {
		model = strings.TrimSpace(os.Getenv("SPEECHKIT_WAKE_STT_MODEL"))
	}
	if model == "" {
		return cloud
	}
	provider := localstt.New(localstt.Options{ModelPath: model})
	provider.WordTimestamps = true
	go superviseLocalWakeSTT(ctx, provider, model)
	phrases := vsserver.DefaultLocalWakePhrases()
	// The product phrases and the deployment's spellings, patterns, codes and
	// weak words add to the built-in ones.
	for id, ph := range productWakePhrases() {
		merged := phrases[id]
		merged.Cores = append(merged.Cores, ph.Cores...)
		merged.Weak = append(merged.Weak, ph.Weak...)
		merged.Codes = append(merged.Codes, ph.Codes...)
		phrases[id] = merged
	}
	for id, ph := range cfg.VoiceAgent.Wake.Phrases {
		id = strings.ToLower(strings.TrimSpace(id))
		merged := phrases[id]
		merged.Cores = append(merged.Cores, ph.Cores...)
		merged.Weak = append(merged.Weak, ph.Weak...)
		merged.Codes = append(merged.Codes, ph.Codes...)
		merged.Heard = vsserver.CompileWakeHeard(id, ph.HeardAs)
		phrases[id] = merged
	}
	return vsserver.NewLocalWakeVerifier(provider, phrases, cloud)
}

// productWakePhrases are the kombify wake phrases as the unbiased Parakeet
// recognition writes them (measured 2026-10-25 on ten TTS voices).
func productWakePhrases() map[string]vsserver.WakePhrase {
	kombify := []string{"kombify", "combify", "kombifi", "combifi", "kombifai", "combifai", "kompify", "compify"}
	return map[string]vsserver.WakePhrase{
		"kombify":     {Cores: kombify, Codes: []string{"4613"}, Weak: []string{"kombi", "combi", "combie"}},
		"hey_kombify": {Cores: kombify, Codes: []string{"4613"}, Weak: []string{"kombi", "combi", "combie"}},
	}
}

// superviseLocalWakeSTT keeps the wake check's sidecar running (see
// superviseLocalSTT). While it is down the wake check uses the cloud verifier
// at once (Provider.Ready is false).
func superviseLocalWakeSTT(ctx context.Context, provider *localstt.Provider, model string) {
	superviseLocalSTT(ctx, provider, model, "voiceagent: local wake STT", "the cloud verifier decides", nil)
}

// superviseLocalSTT keeps a local STT sidecar running: it starts it, waits for
// it to exit and starts it again with a growing pause (5 s up to 5 min, reset
// after a run of 10 minutes). name prefixes the log lines ("<name> ready",
// "<name> exited; <fallback>"). onState, when set, hears every transition:
// starting before each start, ready, and down with the error after a failed
// start or an exit, so a readiness component follows the live sidecar.
func superviseLocalSTT(ctx context.Context, provider *localstt.Provider, model, name, fallback string, onState func(state localSTTState, err error)) {
	defer provider.StopServer()
	report := func(state localSTTState, err error) {
		if onState != nil {
			onState(state, err)
		}
	}
	const (
		minPause = 5 * time.Second
		maxPause = 5 * time.Minute
	)
	pause := minPause
	for ctx.Err() == nil {
		started := time.Now()
		report(localSTTStarting, nil)
		if err := provider.StartServer(ctx); err != nil {
			slog.Warn(name+" did not start; "+fallback, "model", model, "retry_in", pause.String(), "err", err)
			report(localSTTDown, err)
		} else {
			slog.Info(name+" ready", "model", model, "start_ms", time.Since(started).Milliseconds())
			report(localSTTReady, nil)
			select {
			case <-provider.RuntimeDone():
				exitErr := provider.RuntimeError()
				slog.Warn(name+" exited; "+fallback, "model", model, "retry_in", pause.String(), "err", exitErr)
				if exitErr == nil {
					exitErr = errLocalSTTExited
				}
				report(localSTTDown, exitErr)
			case <-ctx.Done():
				return
			}
			if time.Since(started) > 10*time.Minute {
				pause = minPause
			}
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return
		}
		pause = min(pause*2, maxPause)
	}
}

// localSTTState is a transition superviseLocalSTT reports.
type localSTTState int

const (
	localSTTStarting localSTTState = iota
	localSTTReady
	localSTTDown
)

var errLocalSTTExited = errors.New("local STT sidecar exited")

func buildCloudWakeVerifier(cfg *config.Config) vsserver.WakeVerifier {
	key := resolveRealtimeAPIKey(cfg, ProviderDeepgram)
	if key == "" {
		return nil
	}
	p := dgstt.New(dgstt.Options{APIKey: key, Model: "nova-3"})
	phrases := make(map[string]vsserver.WakePhrase, len(cfg.VoiceAgent.Wake.Phrases))
	for id, ph := range cfg.VoiceAgent.Wake.Phrases {
		phrases[id] = vsserver.WakePhrase{Cores: ph.Cores, Heard: vsserver.CompileWakeHeard(id, ph.HeardAs)}
	}
	return vsserver.NewSTTWakeVerifier(p, phrases, cfg.VoiceAgent.Wake.Keyterms)
}

func buildLiveKitIssuer(cfg *config.Config, app *App) *vsserver.LiveKitTokenIssuer {
	if netsec.FullLocal() {
		if app != nil && app.Health != nil {
			app.Health.SetReady("livekit.token_mint", StatusOK, "disabled (data_profile_full_local)")
		}
		return nil
	}
	lk := cfg.Server.LiveKit
	if !lk.Enabled {
		if app != nil && app.Health != nil {
			app.Health.SetReady("livekit.token_mint", StatusOK, "disabled")
		}
		return nil
	}
	apiKey := strings.TrimSpace(config.ResolveSecret(lk.APIKeyEnv))
	apiSecret := strings.TrimSpace(config.ResolveSecret(lk.APISecretEnv))
	baseURL := strings.TrimRight(strings.TrimSpace(lk.URL), "/")
	if baseURL == "" || apiKey == "" || apiSecret == "" {
		if app != nil && app.Health != nil {
			app.Health.SetReady("livekit.token_mint", StatusDegraded, "enabled but URL/API key/API secret is missing")
		}
		return &vsserver.LiveKitTokenIssuer{
			URL:        baseURL,
			APIKey:     apiKey,
			APISecret:  apiSecret,
			TokenTTL:   time.Duration(lk.TokenTTLSec) * time.Second,
			RoomPrefix: lk.RoomPrefix,
		}
	}
	if app != nil && app.Health != nil {
		app.Health.SetReady("livekit.token_mint", StatusOK, baseURL)
	}
	return &vsserver.LiveKitTokenIssuer{
		URL:        baseURL,
		APIKey:     apiKey,
		APISecret:  apiSecret,
		TokenTTL:   time.Duration(lk.TokenTTLSec) * time.Second,
		RoomPrefix: lk.RoomPrefix,
	}
}

// buildProviderFactory constructs the ProviderFactory matching the configured
// provider string. Returns a human-readable status for /readyz.
func buildProviderFactory(ctx context.Context, cfg *config.Config, app *App, provider string) (vsserver.ProviderFactory, string, error) {
	provider = normalizeVoiceAgentProvider(provider)
	switch provider {
	case "anonymous-guide":
		if app.STTRouter == nil || app.TTSRouter == nil {
			return nil, "unavailable: public voice needs STT and TTS", errors.New("public voice requires configured speech routers")
		}
		central := strings.TrimSpace(cfg.Server.AnonymousAIOrigin)
		if err := netsec.ValidateProviderURL(central, netsec.ValidationOptions{AllowLoopback: true}); err != nil {
			return nil, "unavailable: public AI Gateway URL invalid", err
		}
		origin, _ := url.Parse(central)
		if (origin.Path != "" && origin.Path != "/") || origin.RawQuery != "" || origin.Fragment != "" {
			return nil, "unavailable: public AI Gateway origin invalid", errors.New("public AI Gateway configuration must contain only an origin")
		}
		origin.Path, origin.RawPath, origin.RawQuery, origin.Fragment = "/v1/ai/anonymous/responses", "", "", ""
		return &vsserver.AnonymousProviderFactory{STT: app.STTRouter, TTS: app.TTSRouter, Endpoint: origin.String()}, "ready (public guide)", nil
	case ProviderGemini:
		// Opt-in BYOK: Gemini Live is switchable only when the operator
		// enabled [providers.google] or selected it as the Voice Agent
		// provider; it is never registered implicitly.
		if !cfg.Providers.Google.Enabled && config.EffectiveVoiceAgentProvider(cfg) != ProviderGemini {
			return nil, "unavailable: Google is an opt-in provider and [providers.google] is not enabled", errors.New("voiceagent: gemini live requires [providers.google] enabled = true")
		}
		factory, status := newGeminiProviderFactory(cfg)
		return factory, status, nil

	case ProviderOpenAI:
		apiKey := resolveRealtimeAPIKey(cfg, provider)
		status := "ready (openai)"
		if apiKey == "" {
			status = "degraded: no OpenAI API key; gpt-realtime-2 sessions will fail at upgrade"
		}
		return &openaiProviderFactory{cfg: cfg}, status, nil

	case ProviderGPTLive:
		apiKey := resolveRealtimeAPIKey(cfg, provider)
		status := "ready (gpt-live)"
		if apiKey == "" {
			status = "degraded: no OpenAI API key; GPT-Live sessions will fail at upgrade"
		}
		return &gptLiveProviderFactory{backendModel: strings.TrimSpace(cfg.Providers.OpenAI.AgentModel)}, status, nil

	case ProviderXAI:
		// Opt-in BYOK, like Gemini Live: registered only when the operator
		// enabled [providers.xai] or selected it as the Voice Agent provider.
		if !cfg.Providers.XAI.Enabled && config.EffectiveVoiceAgentProvider(cfg) != ProviderXAI {
			return nil, "unavailable: xAI is an opt-in provider and [providers.xai] is not enabled", errors.New("voiceagent: xai grok voice requires [providers.xai] enabled = true")
		}
		status := "ready (xai)"
		if resolveRealtimeAPIKey(cfg, provider) == "" {
			status = "degraded: no xAI API key; Grok Voice sessions will fail at upgrade"
		}
		return &xaiProviderFactory{}, status, nil

	case ProviderDeepgram:
		key := resolveRealtimeAPIKey(cfg, provider)
		status := "ready (deepgram)"
		if strings.TrimSpace(key) == "" {
			status = "degraded: no Deepgram API key; Deepgram Voice Agent sessions will fail at upgrade"
		} else if think := cfg.DeepgramThinkConfig(); think.Model == "" && think.EndpointURL == "" && !cfg.Server.RequireVoiceBudget {
			// No model is compiled in: a standalone server names its think route, a Gateway-admitted one
			// reasons per turn in the owner's mode. A standalone server that has its own configured reasoner
			// (the agent flow of the cascaded pipeline) keeps serving its Deepgram sessions with it.
			ensureSharedAIDeps(ctx, app)
			if app.STTRouter != nil && app.AgentFlow != nil {
				if factory, cascadedStatus, err := buildProviderFactory(ctx, cfg, app, ProviderCascaded); err == nil {
					return factory, "ready (deepgram: no think route configured, so its sessions run the configured local cascaded reasoner; " + cascadedStatus + ")", nil
				}
			}
			status = "degraded: no deepgram_think_model or deepgram_think_endpoint_url and no configured local reasoner; Deepgram Voice Agent sessions refuse to start (think_not_configured)"
		}
		return &deepgramProviderFactory{cfg: cfg}, status, nil

	case ProviderAssemblyAI:
		key := resolveRealtimeAPIKey(cfg, provider)
		status := "ready (assemblyai)"
		if strings.TrimSpace(key) == "" {
			status = "degraded: no AssemblyAI API key; AssemblyAI Voice Agent sessions will fail at upgrade"
		}
		return &assemblyAIProviderFactory{}, status, nil

	case ProviderCascaded:
		ensureSharedAIDeps(ctx, app)
		if app.STTRouter == nil {
			return nil, "degraded: cascaded provider needs STT router", errors.New("voiceagent: cascaded provider requires STT router (check provider keys)")
		}
		if app.AgentFlow == nil {
			return nil, "degraded: no Genkit agent models configured", errors.New("voiceagent: cascaded provider requires at least one Genkit agent model")
		}
		status := "ready (cascaded)"
		if !app.TTSEnabled {
			status = "partial: cascaded provider running without TTS (transcript-only)"
		}
		var ttsImpl vsserver.CascadedTTS
		if app.TTSRouter != nil {
			ttsImpl = app.TTSRouter
		}
		factory := &cascadedProviderFactory{
			stt:             app.STTRouter,
			speakerStreamer: app.STTRouter,
			agent:           vsserver.NewAgentFlowAdapter(app.AgentFlow),
			tts:             ttsImpl,
			cfg:             cfg,
		}
		return factory, status, nil

	case ProviderKombifyAgent:
		ensureSharedAIDeps(ctx, app)
		if app.STTRouter == nil {
			return nil, "degraded: kombify-agent provider needs STT router", errors.New("voiceagent: kombify-agent provider requires STT router")
		}
		var ttsImpl vsserver.CascadedTTS
		if app.TTSRouter != nil {
			ttsImpl = app.TTSRouter
		}
		status := "ready (kombify-agent)"
		if strings.TrimSpace(os.Getenv("KOMBIFY_A2A_DELEGATION_SIGNING_SECRET")) == "" {
			status = "degraded: kombify-agent A2A delegation signer is not configured"
		}
		deps := vsserver.CascadedDeps{
			STT: app.STTRouter, SpeakerStreamer: app.STTRouter, TTS: vsserver.NewDownlinkTTS(ttsImpl),
			Config: vsserver.CascadedConfig{TTSFormat: "wav", TTSSpeed: nonZeroFloat(cfg.TTS.Speed, 1.0)},
		}
		// A turn the Companion cannot serve (unavailable or failed) is answered, after a spoken notice, by the
		// session's own mode reasoner (its owner's default mode, per the Gateway-signed mode binding).
		// Speech is recognised while the user speaks (the router's live recognition, by the same
		// provider and endpoint configuration as streaming Dictation) whenever the router has a
		// provider that streams; every turn it cannot serve is recognised from the buffered audio.
		// SPEECHKIT_VOICE_STREAMING_STT=off keeps the batch recognition alone.
		if strings.ToLower(strings.TrimSpace(os.Getenv("SPEECHKIT_VOICE_STREAMING_STT"))) != "off" {
			if recognizer := vsserver.NewRouterRecognizer(app.STTRouter, cfg.ModelSelection.Dictate.PrimaryProfileID); recognizer != nil {
				deps.Recognizer = recognizer
				status += " + streaming recognition"
			}
		}
		return &registeredAgentProviderFactory{deps: deps}, status, nil

	case ProviderMoshi:
		// M9b implements this; ship a stub factory that produces helpful
		// errors so operators discover the misconfiguration at session
		// creation rather than silently succeeding and failing at upgrade.
		return &moshiStubFactory{}, "experimental_unavailable: moshi provider is not yet implemented (pending M9b)", nil

	default:
		return nil, "unknown provider", errors.New("voiceagent: unsupported provider " + provider)
	}
}

// dedupeProviders normalises and de-duplicates a provider list while preserving
// first-seen order, dropping empties. Used to assemble the switchable Voice
// Agent provider set without registering the same backend twice.
func dedupeProviders(providers ...string) []string {
	seen := make(map[string]struct{}, len(providers))
	out := make([]string, 0, len(providers))
	for _, p := range providers {
		n := normalizeVoiceAgentProvider(p)
		if n == "" {
			continue
		}
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	return out
}
