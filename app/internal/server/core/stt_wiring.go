//go:build linux

package core

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/app/internal/auditlog"
	"github.com/kombifyio/SpeechKit/app/internal/config"
	"github.com/kombifyio/SpeechKit/app/internal/models/sttbatteries"
	"github.com/kombifyio/SpeechKit/app/internal/providerpolicy"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/stt/allproviders"
	localstt "github.com/kombifyio/SpeechKit/pkg/speechkit/x/stt/local"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/stt/openaicompat"
)

// probeTimeout caps each provider Health() attempt. Cloud-API probes are
// usually sub-second; we allow a generous window so a sluggish DNS lookup or
// TLS handshake doesn't mark a perfectly fine provider as degraded.
const (
	probeTimeout  = 8 * time.Second
	probeDeadline = 2 * time.Minute
	probeInterval = 5 * time.Second

	sttAggregateComponent = "stt"
)

// buildSTTRouter constructs the STT router from config. It resolves the
// server's config (credentials via standard precedence, server defaults such
// as blank-strategy → cloud-only, intentionally no Ollama) into per-provider
// options and delegates router assembly to the shared allproviders.BuildRouter SSOT —
// the same path the Device-Target uses in app/cmd/speechkit/app_init.go.
//
// The returned namedProvider list lets bootstrap register each configured
// provider as a health-component after the router is built; keeping the check
// logic here keeps the bootstrap file focused on lifecycle.
func buildSTTRouter(cfg *config.Config) (*stt.Router, []namedProvider, []string) {
	// STT adapters are config-free (importable from pkg/speechkit/**); hand
	// the host secret resolver to the assembly so Google streaming credentials
	// still resolve through env + Doppler + token store, not just os.Getenv.
	strategy := stt.Strategy(strings.TrimSpace(cfg.Routing.Strategy))
	// Default to cloud-only when config leaves the field blank — the server
	// deployment target typically relies on managed cloud APIs even when a
	// local whisper.cpp is present.
	if strategy == "" {
		strategy = stt.StrategyCloudOnly
	}

	enabled := allproviders.EnabledProviders{Secrets: config.ResolveSecret}
	var notes []string
	credential := func(target string) (string, string) {
		if allowed, _ := cfg.ProviderConstructionAllowed(target, provideropts.ModalitySTT); !allowed {
			return "", ""
		}
		key, source, err := config.ResolveProviderCredentialValue(cfg, target)
		if err != nil {
			source = config.ProviderCredentialEnvName(cfg, target)
		}
		if strings.TrimSpace(source) == "" {
			source = config.ProviderCredentialEnvName(cfg, target)
		}
		return strings.TrimSpace(key), strings.TrimSpace(source)
	}

	// HuggingFace (cloud). Resolves token via standard precedence.
	if cfg.HuggingFace.Enabled {
		token, source := credential("huggingface")
		if token != "" {
			enabled.HuggingFace = &allproviders.HuggingFaceOpts{Model: cfg.HuggingFace.Model, Token: token}
			notes = append(notes, "HuggingFace STT registered (model="+cfg.HuggingFace.Model+", source="+source+")")
		} else {
			notes = append(notes, "HuggingFace STT disabled (token missing)")
		}
	}

	// OpenRouter speech-to-text (cloud gateway).
	if cfg.Providers.OpenRouter.Enabled {
		if key, source := credential("openrouter"); key != "" {
			enabled.OpenRouter = &allproviders.OpenRouterOpts{APIKey: key, Model: cfg.Providers.OpenRouter.STTModel}
			notes = append(notes, "OpenRouter STT registered (model="+cfg.Providers.OpenRouter.STTModel+")")
		} else {
			notes = append(notes, "OpenRouter STT disabled ("+source+" not set)")
		}
	}

	// OpenAI transcription (cloud). Model defaults to gpt-transcribe when unset.
	if cfg.Providers.OpenAI.Enabled {
		if key, source := credential("openai"); key != "" {
			model := firstNonEmpty(strings.TrimSpace(cfg.Providers.OpenAI.STTModel), openaicompat.OpenAIDefaultModel)
			enabled.OpenAI = &allproviders.OpenAIOpts{APIKey: key, Model: model}
			notes = append(notes, "OpenAI STT registered (model="+model+", source="+source+")")
		} else {
			notes = append(notes, "OpenAI STT disabled ("+source+" not set)")
		}
	}

	// Groq (cloud). Model defaults to whisper-large-v3-turbo when unset.
	if cfg.Providers.Groq.Enabled {
		if key, source := credential("groq"); key != "" {
			model := firstNonEmpty(cfg.Providers.Groq.STTModel, "whisper-large-v3-turbo")
			enabled.Groq = &allproviders.GroqOpts{APIKey: key, Model: model}
			notes = append(notes, "Groq STT registered (model="+model+", source="+source+")")
		} else {
			notes = append(notes, "Groq STT disabled ("+source+" not set)")
		}
	}

	// xAI Grok Voice Transcribe (opt-in BYOK cloud STT). Model defaults to
	// grok-voice-transcribe-2.0 when unset. It is never a fallback: it serves
	// dictation only when model_selection.dictate names an xAI profile, or a
	// request names xAI through provider_profile_id.
	if cfg.Providers.XAI.Enabled {
		if key, source := credential("xai"); key != "" {
			model := firstNonEmpty(cfg.Providers.XAI.STTModel, config.DefaultXAISTTModel)
			selected := cfg.ModelSelection.Dictate.NamesProvider("xai")
			enabled.XAI = &allproviders.XAIOpts{APIKey: key, Model: model, Selected: selected}
			notes = append(notes, "xAI STT registered (model="+model+", source="+source+", selected="+strconv.FormatBool(selected)+")")
		} else {
			notes = append(notes, "xAI STT disabled ("+source+" not set)")
		}
	}

	// Deepgram (direct cloud STT + diarization).
	if cfg.Providers.Deepgram.Enabled {
		if key, source := credential("deepgram"); key != "" {
			enabled.Deepgram = &allproviders.DeepgramOpts{
				APIKey:           key,
				Model:            cfg.Providers.Deepgram.STTModel,
				DiarizationModel: firstNonEmpty(cfg.Providers.Deepgram.DiarizationModel, "latest"),
				Listen:           deepgramOptionsFromConfig(cfg),
			}
			notes = append(notes, "Deepgram STT registered (model="+cfg.Providers.Deepgram.STTModel+", source="+source+")")
		} else {
			notes = append(notes, "Deepgram STT disabled ("+source+" not set)")
		}
	}

	// Mistral AI Voxtral (cloud STT on the EU endpoint). Model defaults to
	// voxtral-mini-transcribe-3; under the EU data profile a base_url outside
	// api.eu.mistral.ai is refused per request.
	if cfg.Providers.Mistral.Enabled {
		if key, source := credential("mistral"); key != "" {
			model := firstNonEmpty(cfg.Providers.Mistral.STTModel, config.DefaultMistralSTTModel)
			enabled.Mistral = &allproviders.MistralOpts{APIKey: key, Model: model, BaseURL: cfg.Providers.Mistral.BaseURL}
			notes = append(notes, "Mistral STT registered (model="+model+", source="+source+")")
		} else {
			notes = append(notes, "Mistral STT disabled ("+source+" not set)")
		}
	}

	// AssemblyAI (direct cloud STT + batch diarization / speaker identification).
	if cfg.Providers.AssemblyAI.Enabled {
		if key, source := credential("assemblyai"); key != "" {
			aai := cfg.Providers.AssemblyAI
			enabled.AssemblyAI = &allproviders.AssemblyAIOpts{
				APIKey:            key,
				Models:            aai.STTModels,
				StreamingModel:    aai.StreamingModel,
				StreamingBaseURL:  aai.StreamingBaseURL,
				SyncBaseURL:       aai.SyncBaseURL,
				DisableSync:       aai.DisableSync,
				StreamingLLM:      aai.StreamingLLM,
				StreamingLLMModel: aai.LLMGatewayUtilityModel,
			}
			notes = append(notes, "AssemblyAI STT registered (models="+aai.STTModels+", source="+source+")")
		} else {
			notes = append(notes, "AssemblyAI STT disabled ("+source+" not set)")
		}
	}

	// Google Cloud STT, or Gemini Transcribe when the Google STT model is one.
	// With [providers.google] vertex_* set, Gemini Transcribe runs on Vertex AI
	// with Application Default Credentials and reads no Google AI API key.
	if allowed, _ := cfg.ProviderConstructionAllowed("google", provideropts.ModalitySTT); cfg.Providers.Google.Enabled && allowed {
		if config.GeminiVertex(cfg) && config.GoogleSTTCredentialTarget(cfg) == "google" {
			if vertex, err := geminiTranscribeVertex(cfg); err != nil {
				notes = append(notes, "Google STT disabled (Gemini Transcribe on Vertex AI "+googleVertexWhere(cfg)+" found no Google Cloud credentials)")
			} else {
				enabled.Google = &allproviders.GoogleOpts{Model: cfg.Providers.Google.STTModel, GeminiVertex: vertex}
				notes = append(notes, "Google STT registered (model="+cfg.Providers.Google.STTModel+", source=Vertex AI "+googleVertexWhere(cfg)+")")
			}
		} else if key, ok := config.GoogleSTTUsable(cfg); ok {
			_, source := credential(config.GoogleSTTCredentialTarget(cfg))
			enabled.Google = &allproviders.GoogleOpts{
				APIKey:                    key,
				Model:                     cfg.Providers.Google.STTModel,
				CredentialsJSONEnv:        config.GoogleSTTCredentialsJSONEnvName(cfg),
				ApplicationCredentialsEnv: config.GoogleApplicationCredentialsEnvName(cfg),
				Region:                    config.GoogleSTTRegion(cfg),
			}
			notes = append(notes, "Google STT registered (model="+cfg.Providers.Google.STTModel+", source="+source+")")
		} else {
			notes = append(notes, "Google STT disabled (set "+config.GoogleSTTAPIKeyEnvName(cfg)+" or "+config.GoogleCloudSTTAPIKeyEnv+")")
		}
	}

	// VPS (self-hosted OpenAI-compatible). Model defaults to whisper-1.
	if allowed, _ := cfg.ProviderConstructionAllowed("vps", provideropts.ModalitySTT); cfg.VPS.Enabled && strings.TrimSpace(cfg.VPS.URL) != "" && allowed {
		key := config.ResolveSecret(cfg.VPS.APIKeyEnv)
		enabled.VPS = &allproviders.VPSOpts{URL: cfg.VPS.URL, APIKey: key, Model: cfg.VPS.Model}
		notes = append(notes, "VPS STT registered (url="+config.LogSafeURL(cfg.VPS.URL)+", model="+firstNonEmpty(strings.TrimSpace(cfg.VPS.Model), "whisper-1")+")")
	}

	// Local whisper.cpp. We DO register the provider so the router has a
	// local target, but lifecycle (StartServer) is managed separately — see
	// MaybeStartLocalSTT. This keeps the server usable with cloud-only
	// providers while still surfacing a local option.
	if allowed, _ := cfg.ProviderConstructionAllowed("local", provideropts.ModalitySTT); cfg.Local.Enabled && strings.TrimSpace(cfg.Local.ModelPath) != "" && allowed {
		enabled.Local = &allproviders.LocalOpts{Port: cfg.Local.Port, ModelPath: cfg.Local.ModelPath, GPU: cfg.Local.GPU}
		notes = append(notes, "Local whisper.cpp configured (not yet started; see readiness probe)")
	}

	// The provider allowlist and the retention scope, as on the desktop.
	notes = append(notes, providerpolicy.EnforceSTT(cfg, sttbatteries.EnabledSet{Enabled: &enabled})...)

	routerCfg := allproviders.RouterConfig{
		Strategy:             strategy,
		PreferLocalUnderSecs: cfg.Routing.PreferLocalUnderSeconds,
		ParallelCloud:        cfg.Routing.ParallelCloud,
		ReplaceOnBetter:      cfg.Routing.ReplaceOnBetter,
		OnProviderSelected:   auditlog.STTProviderSelected,
	}
	r, ok, _ := allproviders.BuildRouter(routerCfg, enabled)
	if !ok {
		// Keep returning a configured (empty) router so bootstrap and
		// handlers always have a routing target.
		r = &stt.Router{
			Strategy:             routerCfg.Strategy,
			PreferLocalUnderSecs: routerCfg.PreferLocalUnderSecs,
			ParallelCloud:        routerCfg.ParallelCloud,
			ReplaceOnBetter:      routerCfg.ReplaceOnBetter,
			OnProviderSelected:   routerCfg.OnProviderSelected,
		}
	}
	// Registered-agent Voice shares this router without a per-turn STT
	// override. Honor the configured primary and fallback before the remaining
	// providers, just as the Dictation handler does for its default selection.
	for _, profileID := range []string{cfg.ModelSelection.Dictate.FallbackProfileID, cfg.ModelSelection.Dictate.PrimaryProfileID} {
		name := stt.ProviderNameFromProfileID(profileID)
		if provider := r.Cloud(name); provider != nil {
			r.PreferCloud(name, provider)
		}
	}

	var providers []namedProvider
	for _, p := range r.Providers() {
		providers = append(providers, namedProvider{name: "stt." + p.Name(), provider: p})
	}

	return r, providers, notes
}

// startLocalSTT starts and supervises the router's host-local STT sidecar
// for the server's process lifetime, so a [local] model (the image's bundled
// Phonon-2.5 under the self-hosted defaults) serves Dictation, Assist and the
// Voice Agent without a separate STT container. The Box media listener
// starts and supervises the same runtime itself, so it is left to it there.
// The stt.local readiness component follows the sidecar: starting before each
// start, ok once it answers, degraded with the error after a failed start or
// an exit, and the stt aggregate is recomputed on every change.
func startLocalSTT(ctx context.Context, app *App, cfg *config.Config, router *stt.Router) {
	provider := supervisedLocalSTT(cfg, router)
	if provider == nil {
		return
	}
	component := namedProvider{name: "stt.local", provider: provider}
	onState := func(state localSTTState, err error) {
		if app == nil || app.Health == nil {
			return
		}
		switch state {
		case localSTTStarting:
			app.Health.SetReadyWithOptions(component.name, StatusStarting, "starting local STT sidecar", sttProviderOptions(component))
		case localSTTReady:
			app.Health.SetReadyWithOptions(component.name, StatusOK, "ready", sttProviderOptions(component))
		case localSTTDown:
			detail := "local STT sidecar is down"
			if err != nil {
				detail = err.Error()
			}
			app.Health.SetReadyWithOptions(component.name, StatusDegraded, detail, sttProviderOptions(component))
		}
		if app.ModeEnabled(ModeDictation) {
			updateSTTAggregate(app)
		}
	}
	go superviseLocalSTT(ctx, provider, cfg.Local.ModelPath, "STT wiring: local STT", "local dictation is unavailable until it restarts", onState)
}

// supervisedLocalSTT is the router's host-local provider when startLocalSTT
// runs it, nil otherwise.
func supervisedLocalSTT(cfg *config.Config, router *stt.Router) *localstt.Provider {
	if cfg == nil || router == nil || cfg.Server.DeviceAgent.BoxMedia.Enabled {
		return nil
	}
	provider, ok := router.Local().(*localstt.Provider)
	if !ok {
		return nil
	}
	return provider
}

// namedProvider pairs a provider with the health-component name the bootstrap
// registers it under.
type namedProvider struct {
	name     string
	provider stt.STTProvider
	// supervised components get their status from their supervisor
	// (startLocalSTT), not from the one-shot probe.
	supervised bool
}

// registerProviderHealth schedules a one-shot readiness check per provider
// that flips its health status once Health(ctx) succeeds. For cloud providers
// this is typically a cheap HTTP HEAD/GET; we don't want to block the server
// start on it, so we run the probes in background with a short per-attempt
// timeout.

func registerProviderHealth(app *App, providers []namedProvider, blockSTT bool) {
	if app == nil || app.Health == nil {
		return
	}
	if blockSTT {
		if len(providers) == 0 {
			app.Health.SetReadyWithOptions(sttAggregateComponent, StatusUnavailable, "no STT providers configured", sttAggregateOptions())
			return
		}
		app.Health.SetReadyWithOptions(sttAggregateComponent, StatusStarting, "probing STT providers", sttAggregateOptions())
	}
	for _, np := range providers {
		app.Health.SetReadyWithOptions(np.name, StatusStarting, "probing", sttProviderOptions(np))
		if np.supervised {
			continue
		}
		go probeProviderHealth(app, np, blockSTT)
	}
}

func probeProviderHealth(app *App, np namedProvider, blockSTT bool) {
	deadline := time.Now().Add(probeDeadline)
	var lastErr error
	for {
		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		err := np.provider.Health(ctx)
		cancel()
		if err == nil {
			slog.Info("STT provider ready", "component", np.name, "provider", np.provider.Name())
			app.Health.SetReadyWithOptions(np.name, StatusOK, "ready", sttProviderOptions(np))
			if blockSTT {
				updateSTTAggregate(app)
			}
			return
		}
		lastErr = err
		slog.Warn("STT provider health probe failed",
			"component", np.name,
			"provider", np.provider.Name(),
			"err", err,
		)
		if time.Now().After(deadline) {
			app.Health.SetReadyWithOptions(np.name, StatusDegraded, lastErr.Error(), sttProviderOptions(np))
			if blockSTT {
				updateSTTAggregate(app)
			}
			return
		}
		time.Sleep(probeInterval)
	}
}

func updateSTTAggregate(app *App) {
	if app == nil || app.Health == nil {
		return
	}
	_, components, _ := app.Health.Snapshot()
	providers := 0
	starting := 0
	degraded := 0
	for name, entry := range components {
		if !strings.HasPrefix(name, "stt.") {
			continue
		}
		switch entry.Status {
		case StatusOK:
			app.Health.SetReadyWithOptions(sttAggregateComponent, StatusOK, "at least one STT provider ready", sttAggregateOptions())
			return
		case StatusStarting:
			providers++
			starting++
		case StatusDegraded, StatusUnavailable:
			providers++
			degraded++
		case StatusDisabled:
			// Disabled STT components are intentional config choices,
			// not candidate providers for the aggregate readiness gate.
			continue
		}
	}
	if providers == 0 {
		app.Health.SetReadyWithOptions(sttAggregateComponent, StatusUnavailable, "no STT providers configured", sttAggregateOptions())
		return
	}
	if starting > 0 {
		app.Health.SetReadyWithOptions(sttAggregateComponent, StatusStarting, "probing STT providers", sttAggregateOptions())
		return
	}
	if degraded > 0 {
		app.Health.SetReadyWithOptions(sttAggregateComponent, StatusDegraded, "no STT provider is currently ready", sttAggregateOptions())
		return
	}
}

func sttProviderOptions(np namedProvider) ComponentOptions {
	provider := strings.TrimPrefix(np.name, "stt.")
	return ComponentOptions{
		Blocking: false,
		Kind:     "provider",
		Modes:    []string{string(ModeDictation), string(ModeAssist)},
		Provider: provider,
	}
}

func sttAggregateOptions() ComponentOptions {
	return ComponentOptions{
		Blocking: true,
		Kind:     "dependency",
		Modes:    []string{string(ModeDictation)},
	}
}
