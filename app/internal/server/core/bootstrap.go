//go:build linux

// Package core is the SpeechKit server bootstrap layer. It owns process-level
// state (config, routers, registries, lifecycle) and wires the HTTP mux that
// each mode package hangs its handlers off.
//
// M1 scope: HTTP listener, /healthz, /readyz, signal handling, middleware
// chain. STT/TTS/Voice-Agent wiring comes in M2–M4 as those modes come online.
package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync/atomic"

	"github.com/kombifyio/SpeechKit/app/internal/ai"
	"github.com/kombifyio/SpeechKit/app/internal/ai/flows"
	"github.com/kombifyio/SpeechKit/app/internal/config"
	"github.com/kombifyio/SpeechKit/app/internal/server/assist"
	"github.com/kombifyio/SpeechKit/app/internal/server/catalog"
	"github.com/kombifyio/SpeechKit/app/internal/server/cloudlink"
	"github.com/kombifyio/SpeechKit/app/internal/server/configapi"
	"github.com/kombifyio/SpeechKit/app/internal/server/customization"
	deviceagentserver "github.com/kombifyio/SpeechKit/app/internal/server/deviceagent"
	"github.com/kombifyio/SpeechKit/app/internal/server/dictation"
	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/server/persona"
	"github.com/kombifyio/SpeechKit/app/internal/server/transcripts"
	"github.com/kombifyio/SpeechKit/app/internal/server/ttsapi"
	"github.com/kombifyio/SpeechKit/app/internal/server/vocabulary"
	"github.com/kombifyio/SpeechKit/app/internal/server/wakewordtraining"
	"github.com/kombifyio/SpeechKit/app/internal/store"
	edgeauth "github.com/kombifyio/SpeechKit/internal/edgeauthv1"
	assistpkg "github.com/kombifyio/SpeechKit/pkg/speechkit/assist"
	speechcustomize "github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/lifecycle"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/tts"
)

// Mode identifies a server mode toggle.
type Mode string

const (
	ModeDictation  Mode = "dictation"
	ModeAssist     Mode = "assist"
	ModeVoiceAgent Mode = "voiceagent"
)

// RunOptions exposes bootstrap-time knobs that don't belong in config.toml.
type RunOptions struct {
	Version string
	// SourceRevision is the exact source commit of the build (empty when
	// unknown); trace export reports it as the release.
	SourceRevision string
	// HandlerHooks lets tests inject extra routes onto the mux before the
	// server starts listening. Production leaves this nil.
	HandlerHooks func(mux *http.ServeMux, app *App)
}

// App is the process-wide dependency bundle. Mode packages receive it and
// register their handlers against app.Mux.
//
// Shared AI dependencies (Genkit runtime, TTS router, Agent flow) are built
// lazily via ensureSharedAIDeps so Assist and Cascaded-VoiceAgent share one
// Genkit instance instead of paying init cost twice.
// optionalWiring holds route wiring that other files in this package register
// from init. The list stays empty when no such file is built into the binary.
var optionalWiring []func(ctx context.Context, cfg *config.Config, app *App)

type App struct {
	Cfg        *config.Config
	Mux        *http.ServeMux
	Health     *HealthRegistry
	Modes      map[Mode]bool
	Lifecycle  *lifecycle.Registry
	SharedDeps *lifecycle.SharedDepRegistry
	Version    string
	// SourceRevision is the exact source commit of the build, or empty.
	SourceRevision string
	AuthState      *middleware.AuthState
	edgeReplay     edgeauth.ReplayGuard
	// Exact routes that verify their own machine identity in their handler.
	SelfAuthenticatedRoutes []middleware.PublicRoute
	STTRouter               *stt.Router
	AssistService           *assistpkg.Service
	// WakeProfiles holds the owners' personal wake calibration
	// (wireWakewordTraining); nil when its directory is unusable.
	WakeProfiles *wakewordtraining.ProfileStore

	// Shared AI deps — populated by ensureSharedAIDeps on demand.
	GenkitRuntime *ai.Runtime
	AssistFlow    *flows.Flow[flows.AssistInput, flows.AssistOutput]
	AgentFlow     *flows.Flow[flows.AgentInput, flows.AgentOutput]
	TTSRouter     *tts.Router
	TTSEnabled    bool

	// VoiceAgentShutdown settles the Voice reservations of this process
	// before it exits (set when the voiceagent mode is mounted).
	VoiceAgentShutdown func(context.Context) error

	// DeviceAgentBridgeMounted is set only after every bridge dependency has
	// been constructed and the four credential-bearing local handlers have
	// been mounted. The global auth carve-out is conditional on this runtime
	// fact, never on configuration intent alone.
	DeviceAgentBridgeMounted bool
	DeviceAgentBridge        *deviceagentserver.Bridge

	// DevicePairing is LAN device pairing (speechkit.pairing.v2): pending
	// requests, the paired-device registry and the device-token verifier.
	// Nil when its registry could not be opened (no device token accepted).
	DevicePairing *devicePairing

	// BoxMediaRuntime owns the separate TLS 1.3 listener and any concrete local
	// STT subprocess that Box wiring started. It never mounts on Mux or extends
	// the four G0 routes.
	BoxMediaRuntime *boxMediaServerRuntime

	// CloudLink is the account link of this server ([server.cloud_link]);
	// always set, it reports itself disabled when the section is off.
	CloudLink *cloudlink.Manager

	// PersonaRegistry holds the in-memory persona / role / sequence catalog.
	// Populated by ensurePersonaRegistry — loaded from TOML seeds at boot;
	// admin CRUD writes land here too (M5a). Durable persistence is
	// attached via a Persister when the store supports it (M5b).
	PersonaRegistry *persona.Registry

	// Store is the durable backend for transcriptions, quick notes, voice
	// agent session summaries, and — since M5b — the persona catalog.
	// Nil when the server is configured without a store.
	Store store.Store

	// bootstrapSealed latches once a process has observed a final
	// post-onboarding state (settings file marks complete with matching
	// version, or a bearer token is already set). After the latch flips,
	// serverSettingsBootstrapWriteAllowed returns false for the rest of
	// the process lifetime even if the on-disk settings file is mutated
	// or deleted out-of-band. The bootstrap window stays closed until a
	// fresh process starts on a host whose disk truly reflects an
	// unbootstrapped state.
	bootstrapSealed atomic.Bool

	aiDepsOnce bool

	// telemetryShutdown flushes and stops the OpenTelemetry trace pipeline
	// installed by initServerTelemetry. Nil when trace export is disabled.
	telemetryShutdown func(context.Context) error
}

func dictationHintsFromDictionary(dictionary string) speechcustomize.RecognitionHints {
	return speechcustomize.BuildRecognitionHints(speechcustomize.WordsFromDictionary(speechcustomize.ParseDictionary(dictionary)))
}

// Run boots the server, blocks until ctx is cancelled or the listener fails,
// and performs graceful shutdown. The caller is responsible for cancelling ctx
// on SIGTERM/SIGINT (see NotifySignals).
func Run(ctx context.Context, cfg *config.Config, opts RunOptions) error {
	if cfg == nil {
		return errors.New("core.Run: nil config")
	}
	if err := store.CheckServingPostgresEnvironment(); err != nil {
		return err
	}
	if err := config.BindRuntimePrivacy(cfg); err != nil {
		return err
	}
	// One release path: a process started with the retired Early Access channel
	// value refuses to start instead of serving as production.
	if _, err := resolveReleaseChannel(); err != nil {
		return err
	}

	app := newServerApp(cfg, opts)
	registerCoreEndpoints(app)
	initServerTelemetry(ctx, app) //nolint:contextcheck // the trace provider is process-scoped startup state, not request-scoped work.

	// Build the STT router and register dictation/assist/voiceagent handlers
	// for whichever modes are enabled. The router is shared across all three
	// mode packages (dictation uses it directly; assist and voiceagent pull
	// the STT stage from it in M3/M4).
	if needsSTT(app.Modes) || wyomingNeedsSTT(cfg) || cfg.Server.DeviceAgent.BoxMedia.Enabled {
		sttRouter, providers, notes := buildSTTRouter(cfg)
		app.STTRouter = sttRouter
		for _, note := range notes {
			// codeql[go/clear-text-logging] wiring note names the env var, not the key value
			slog.Info("STT wiring", "msg", note)
		}
		if local := supervisedLocalSTT(cfg, sttRouter); local != nil {
			for i := range providers {
				if providers[i].provider == stt.STTProvider(local) {
					providers[i].supervised = true
				}
			}
		}
		registerProviderHealth(app, providers, app.ModeEnabled(ModeDictation)) //nolint:contextcheck // health probes own their short-lived contexts and are not request-scoped.
		startLocalSTT(ctx, app, cfg, sttRouter)
	}
	initServerLifecycle(app) //nolint:contextcheck // lifecycle hooks are process-scoped startup state, not request-scoped work.

	postgres := strings.EqualFold(strings.TrimSpace(cfg.Store.Backend), "postgres")
	if postgres || cfg.Server.Features.StorageReads || cfg.Server.Features.Vocabulary {
		if err := ensureStore(cfg, app); err != nil { //nolint:contextcheck // store.Open has no context-aware API; startup migration is bounded by CI/runtime gates.
			return fmt.Errorf("core.Run: %w", err)
		}
	}
	if pg, ok := app.Store.(*store.PostgresStore); ok {
		guard, err := middleware.PostgresEdgeReplay(pg.DB())
		if err != nil {
			return fmt.Errorf("core.Run: edge replay guard: %w", err)
		}
		app.edgeReplay = guard
	} else if !postgres && !cfg.Store.PostgresRuntimeRole && strings.TrimSpace(cfg.Store.PostgresDSN) == "" {
		switch strings.ToLower(strings.TrimSpace(os.Getenv("KOMBIFY_ENV"))) {
		case "local", "development", "test":
			app.edgeReplay = middleware.LocalEdgeReplay()
		}
	}
	if app.edgeReplay == nil && (cfg.Server.AuthMode == "edge_hmac" || cfg.Server.AuthMode == "bearer_or_edge") {
		return errors.New("core.Run: edge authentication requires a PostgreSQL nonce store or explicit local development mode")
	}
	if (cfg.Server.Features.TTSDirect || wyomingNeedsTTS(cfg) || cfg.Server.DeviceAgent.Enabled) && app.TTSRouter == nil {
		ttsRouter, ttsEnabled, ttsNotes := buildTTSRouter(cfg)
		for _, note := range ttsNotes {
			slog.Info("TTS wiring", "msg", note)
		}
		app.TTSRouter = ttsRouter
		app.TTSEnabled = ttsEnabled
		switch {
		case ttsEnabled:
			app.Health.SetReady("tts", StatusOK, "enabled")
		case !cfg.TTS.Enabled:
			app.Health.SetReady("tts", StatusOK, "disabled")
		default:
			app.Health.SetReady("tts", StatusDegraded, "enabled but no providers configured")
		}
	}

	deviceAgentClaims, err := wireDeviceAgentBridge(ctx, cfg, app)
	if err != nil {
		return fmt.Errorf("core.Run: wire local device-agent bridge: %w", err)
	}
	if deviceAgentClaims != nil {
		defer func() {
			if err := deviceAgentClaims.Close(); err != nil {
				slog.Warn("close device-agent claim ledger", "err", err)
			}
		}()
	}
	if app.ModeEnabled(ModeDictation) {
		if app.STTRouter == nil {
			app.Health.SetReady("mode.dictation", StatusUnavailable, "STT router not initialized")
		} else {
			h, err := dictation.New(dictation.Options{
				Router:                    app.STTRouter,
				MaxUploadMB:               cfg.Server.MaxUploadMB,
				MaxDecodedAudioSeconds:    cfg.Server.MaxDecodedAudioSeconds,
				VocabularyHints:           dictationHintsFromDictionary(cfg.Vocabulary.Dictionary),
				RecognitionOptions:        config.SpeechDefaultsValues(cfg),
				ProviderOptionsByProvider: config.ProviderOptionOverridesByProvider(cfg, provideropts.ModalitySTT),
				Store:                     app.Store,
				ActiveTemplateIDs:         cfg.Customization.ActiveTemplateIDs,
				// Lowest-precedence provider preference (voice-prefs
				// contract): explicit request override → edge-injected user
				// preference → this ModelSelection primary → router order.
				DefaultProviderProfileID: cfg.ModelSelection.Dictate.PrimaryProfileID,
			})
			if err != nil {
				return fmt.Errorf("core.Run: build dictation handler: %w", err)
			}
			h.Mount(app.Mux)
			h.MountOpenAICompat(app.Mux)
			if err := h.MountAnonymous(app.Mux); err != nil {
				return fmt.Errorf("core.Run: build public dictation handler: %w", err)
			}
			app.Health.SetReady("mode.dictation", StatusOK, "listening")
			slog.Info("mode enabled", "mode", "dictation", "path", "/v1/dictation/transcribe", "openai_compat_path", dictation.OpenAITranscriptionsPath)
			// Streaming dictation rides on the same mode + STT router:
			// session create + ticket-authenticated WS with live partials.
			wireDictationStream(cfg, app)
		}
	} else {
		mountModeDisabled(app.Mux, ModeDictation, "/v1/dictation/transcribe", dictation.OpenAITranscriptionsPath)
		app.Health.SetReady("mode.dictation", StatusDisabled, "configured off")
	}

	if cfg.Server.Features.Catalog {
		catalog.New(cfg, func(component string) string {
			_, components, _ := app.Health.Snapshot()
			entry, ok := components[component]
			if !ok {
				return ""
			}
			return string(entry.Status)
		}, app.Version).Mount(app.Mux)
		app.Health.SetReady("api.catalog", StatusOK, "listening")
	}
	configapi.New(cfg, app.Version, func() string {
		overall, _, _ := app.Health.Snapshot()
		return string(overall)
	}).Mount(app.Mux)
	if cfg.Server.Features.Vocabulary {
		dictStore, _ := app.Store.(store.UserDictionaryStore)
		vocabulary.New(dictStore).Mount(app.Mux)
		customizationStore, _ := app.Store.(store.CustomizationStore)
		customization.New(customizationStore, cfg.Customization.ActiveTemplateIDs).Mount(app.Mux)
		switch {
		case app.Store == nil:
			app.Health.SetReady("api.vocabulary", StatusUnavailable, "store unavailable")
		case dictStore == nil:
			app.Health.SetReady("api.vocabulary", StatusUnavailable, "store does not support user dictionary")
		case customizationStore == nil:
			app.Health.SetReady("api.vocabulary", StatusDegraded, "dictionary listening; customization store unavailable")
		default:
			app.Health.SetReady("api.vocabulary", StatusOK, "listening")
		}
	}
	if cfg.Server.Features.StorageReads {
		transcriptHandler := transcripts.New(app.Store)
		transcriptHandler.Mount(app.Mux)
		if !app.ModeEnabled(ModeVoiceAgent) {
			transcriptHandler.MountVoiceAgentReads(app.Mux)
		}
		if app.Store == nil {
			app.Health.SetReady("api.storage_reads", StatusUnavailable, "store unavailable")
		} else {
			app.Health.SetReady("api.storage_reads", StatusOK, "listening")
		}
	}
	if cfg.Server.Features.TTSDirect {
		ttsHandler := ttsapi.New(cfg, app.TTSRouter)
		ttsHandler.Mount(app.Mux)
		ttsHandler.MountOpenAICompat(app.Mux)
		switch {
		case app.TTSRouter != nil && app.TTSEnabled:
			app.Health.SetReady("api.tts_direct", StatusOK, "listening")
		case !cfg.TTS.Enabled:
			// TTS deliberately off (self-hosted defaults disable it when
			// no cloud TTS key is present). Mark non-blocking so /readyz
			// stays green for the other modes that don't depend on TTS.
			app.Health.SetReadyWithOptions("api.tts_direct", StatusUnavailable, "tts disabled", ComponentOptions{
				Blocking: false,
				Kind:     "feature",
			})
		default:
			app.Health.SetReady("api.tts_direct", StatusUnavailable, "tts router unavailable")
		}
	}

	// Wake-word training-data uploads (v0.37.5). Always wired so the
	// device-side uploader can probe the endpoint; AcceptUploads=false
	// (the default) makes every request return 503 with a structured
	// "training_data_disabled" payload. See
	// docs/wakeword-training-data.md for the full privacy contract.
	wireWakewordTraining(cfg, app)
	for _, wire := range optionalWiring {
		wire(ctx, cfg, app)
	}

	// Wake-word model catalog (openWakeWord ONNX + microWakeWord manifests).
	// Public + default-on: serves already-public model metadata so a
	// SpeechKit-trained phrase can be individualized on ESPHome satellites and
	// the Kombify-Box on-device (microWakeWord), while host consumers read the
	// openWakeWord triplet.
	wireWakewordModels(cfg, app)

	if app.ModeEnabled(ModeAssist) {
		service, notes, err := buildAssistService(ctx, cfg, app)
		for _, note := range notes {
			slog.Info("assist wiring", "msg", note)
		}
		if err != nil {
			return fmt.Errorf("core.Run: build assist service: %w", err)
		}
		app.AssistService = service

		h, err := assist.New(assist.Options{
			Processor:              service,
			Transcriber:            app.STTRouter,
			MaxUploadMB:            cfg.Server.MaxUploadMB,
			MaxDecodedAudioSeconds: cfg.Server.MaxDecodedAudioSeconds,
			DefaultLocale:          cfg.General.Language,
			Store:                  app.Store,
			ActiveTemplateIDs:      cfg.Customization.ActiveTemplateIDs,
		})
		if err != nil {
			return fmt.Errorf("core.Run: build assist handler: %w", err)
		}
		h.Mount(app.Mux)
		app.Health.SetReady("mode.assist", StatusOK, "listening")
		slog.Info("mode enabled", "mode", "assist", "path", "/v1/assist/process")
	} else {
		mountModeDisabled(app.Mux, ModeAssist, "/v1/assist/process", "/v1/assist/self-test")
		app.Health.SetReady("mode.assist", StatusDisabled, "configured off")
	}

	if app.ModeEnabled(ModeVoiceAgent) {
		// Persona registry is scoped to the Voice Agent mode: the CRUD
		// endpoints (/v1/personas etc.) exist only when voiceagent is on.
		// Initialize the durable store first so persona writes persist
		// across restarts when a SQL backend is configured.
		if err := ensureStore(cfg, app); err != nil { //nolint:contextcheck // store.Open has no context-aware API; startup migration is bounded by CI/runtime gates.
			return fmt.Errorf("core.Run: %w", err)
		}
		ensurePersonaRegistry(ctx, cfg, app)

		personaHandler, err := persona.New(persona.HandlerOptions{
			Registry:    app.PersonaRegistry,
			AllowWrites: true,
		})
		if err != nil {
			return fmt.Errorf("core.Run: build persona handler: %w", err)
		}
		personaHandler.Mount(app.Mux)
		slog.Info("mounted persona CRUD endpoints",
			"paths", "/v1/personas, /v1/roles, /v1/sequences")

		h, status, err := buildVoiceAgentHandler(ctx, cfg, app)
		if err != nil {
			return fmt.Errorf("core.Run: build voiceagent handler: %w", err)
		}
		h.Mount(app.Mux)
		h.MountAnonymous(app.Mux)
		app.VoiceAgentShutdown = h.Shutdown
		switch {
		case strings.HasPrefix(status, "degraded"), strings.HasPrefix(status, "unavailable"):
			app.Health.SetReady("mode.voiceagent", StatusDegraded, status)
		case strings.HasPrefix(status, "partial"):
			app.Health.SetReady("mode.voiceagent", StatusOK, "listening: "+status)
		default:
			app.Health.SetReady("mode.voiceagent", StatusOK, "listening: "+status)
		}
		slog.Info("mode enabled", "mode", "voiceagent",
			"provider", firstVANonEmpty(cfg.VoiceAgent.Provider, "assemblyai"),
			"create", "/v1/voiceagent/sessions",
			"ws", "/v1/voiceagent/sessions/{id}/ws",
			"status", status)
	} else {
		mountModeDisabled(app.Mux, ModeVoiceAgent, "/v1/voiceagent/sessions")
		if !cfg.Server.Features.StorageReads {
			mountModeDisabled(app.Mux, ModeVoiceAgent, "/v1/voiceagent/sessions/")
		}
		app.Health.SetReady("mode.voiceagent", StatusDisabled, "configured off")
	}

	if opts.HandlerHooks != nil {
		opts.HandlerHooks(app.Mux, app)
	}

	// Start the separate Box listener only after every normal server handler
	// has been built successfully. This avoids exposing the HA-capable local
	// path during a startup that will later fail for an unrelated mode.
	if _, err := wireBoxMediaListener(ctx, cfg, app); err != nil {
		return fmt.Errorf("core.Run: wire local Box media listener: %w", err)
	}

	// Always-on server component. Mode handlers flip their own entries above.
	app.Health.SetReady("server", StatusOK, "listening")

	// Wyoming voice backend (ESPHome / Home Assistant). Non-blocking: launches
	// its own TCP listener in a goroutine, torn down on ctx cancellation. No-op
	// unless [server.wyoming].enabled.
	startWyoming(ctx, cfg, app)

	return serveServer(ctx, cfg, app)
}
