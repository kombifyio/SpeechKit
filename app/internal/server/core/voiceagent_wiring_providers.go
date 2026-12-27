//go:build linux

package core

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/kombifyio/SpeechKit/app/internal/config"
	vsserver "github.com/kombifyio/SpeechKit/app/internal/server/voiceagent"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/cascaded"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/live/assemblyai"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/live/deepgram"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/live/openai"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/live/openailive"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/live/xai"
)

func buildNativeVoiceConsentReader() vsserver.NativeConsentReader {
	reader := vsserver.NativeConsentHTTPReader{
		Endpoint:  "https://api.kombify.io/v1/speechkit/voiceagent/session-authority",
		Authorize: authorizeNativeVoiceConsent,
	}
	return func(ctx context.Context, cfg vsserver.LiveConfigFrame) (vsserver.NativeVoiceConsent, error) {
		current := reader
		if cfg.DirectEndpoint != nil {
			endpoint, err := url.Parse(cfg.AgentEndpoint)
			if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.Path != "/v1/ai/responses" {
				return vsserver.NativeVoiceConsent{}, errors.New("voiceagent: trusted endpoint origin unavailable")
			}
			endpoint.Path = "/v1/speechkit/voiceagent/session-authority"
			current.Endpoint = endpoint.String()
		}
		return current.Read(ctx, cfg)
	}
}

func authorizeNativeVoiceConsent(req *http.Request, cfg vsserver.LiveConfigFrame) error {
	signer, err := vsserver.ServiceTokenSignerFromEnv()
	now := time.Now().Unix()
	if err != nil || cfg.OwnerUserID == "" || (cfg.DirectEndpoint == nil && (cfg.AgentTargetID == "" || cfg.CapabilityLease == "")) || cfg.CredentialExpiresAt <= now {
		return errors.New("voiceagent: current consent service binding is unavailable")
	}
	owner := map[string]string{"sub": cfg.OwnerUserID}
	if cfg.OwnerOrgID != "" && cfg.OwnerOrgID != "default" {
		owner["org_id"] = cfg.OwnerOrgID
	}
	claims := jwt.MapClaims{
		"iss": "kombify-speechkit-server", "svc": "speechkit-server", "aud": "kombify-gateway",
		"scope": "speechkit.voice_consent.read", "iat": now, "exp": min(now+60, cfg.CredentialExpiresAt),
		"on_behalf_of": owner, "target_agent_id": cfg.AgentTargetID, "session_expires_at": cfg.CredentialExpiresAt,
	}
	if cfg.DirectEndpoint != nil {
		claims["voice_endpoint_binding"], claims["voice_endpoint_signature"] = cfg.EndpointBinding, cfg.EndpointSignature
		delete(claims, "target_agent_id")
	}
	if binding, signature, _, _ := cfg.ModeNow(); binding != "" && cfg.VoiceSessionID != "" && cfg.DirectEndpoint == nil {
		// A Companion session that also holds a platform-mode binding: the Gateway checks it is the live session.
		claims["session_id"], claims["voice_mode_binding"], claims["voice_mode_signature"] = cfg.VoiceSessionID, binding, signature
	}
	token, err := signer.Sign(claims)
	if err != nil {
		return errors.New("voiceagent: current consent service credential could not be issued")
	}
	req.Header.Set("X-Kombify-Service-Auth", token)
	req.Header.Set("X-Kombify-Capability-Lease", cfg.CapabilityLease)
	return nil
}

func mapKernelLiveMessage(msg *live.LiveMessage) *vsserver.LiveMessage {
	if msg == nil {
		return nil
	}
	eventTypes := make([]string, 0, len(msg.EventTypes))
	for _, eventType := range msg.EventTypes {
		eventTypes = append(eventTypes, string(eventType))
	}
	// A failed turn leaves the session usable: it travels as a non-fatal
	// in-band error with its public code, never as a session failure.
	errorCode := ""
	if msg.TurnError != nil {
		errorCode = "turn_failed"
		var coded cascaded.CodedError
		if errors.As(msg.TurnError, &coded) {
			errorCode = cascaded.SafeFailureCode(coded.Code())
		}
	}
	return &vsserver.LiveMessage{
		ErrorCode:               errorCode,
		EventType:               string(msg.EventType),
		EventTypes:              eventTypes,
		ProviderMetadata:        msg.ProviderMetadata,
		Audio:                   msg.Audio,
		Done:                    msg.Done,
		InputTranscript:         msg.InputTranscript,
		InputTranscriptDone:     msg.InputTranscriptDone,
		InputSpeakerLabel:       msg.InputSpeakerLabel,
		InputPersonID:           msg.InputPersonID,
		InputDisplayName:        msg.InputDisplayName,
		InputSpeakerConfidence:  msg.InputSpeakerConfidence,
		OutputTranscript:        msg.OutputTranscript,
		OutputTranscriptDone:    msg.OutputTranscriptDone,
		ToolCalls:               mapKernelToolCalls(msg.ToolCalls),
		ToolCallCancellationIDs: append([]string(nil), msg.ToolCallCancellationIDs...),
		Interrupted:             msg.Interrupted,
		GoAway:                  msg.GoAway,
		SessionResumable:        msg.SessionResumable,
	}
}

// kernelToolDefinitions maps server-frame tool definitions (from the tool
// bridge) onto the kernel's live ToolDefinition type. Used by live bridges
// with tool support; cascaded has no tool support and skips it.
func kernelToolDefinitions(defs []vsserver.ToolDefinitionFrame) []live.ToolDefinition {
	if len(defs) == 0 {
		return nil
	}
	out := make([]live.ToolDefinition, 0, len(defs))
	for _, def := range defs {
		out = append(out, live.ToolDefinition{
			Name:                 def.Name,
			Description:          def.Description,
			ParametersJSONSchema: def.ParametersJSONSchema,
			Behavior:             live.ToolBehavior(def.Behavior),
		})
	}
	return out
}

func mapKernelToolCalls(calls []live.ToolCall) []vsserver.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]vsserver.ToolCall, 0, len(calls))
	for _, call := range calls {
		out = append(out, vsserver.ToolCall{
			ID:   call.ID,
			Name: call.Name,
			Args: call.Args,
		})
	}
	return out
}

// ── OpenAI Realtime provider factory + bridge ───────────────────────────────

type openaiProviderFactory struct{ cfg *config.Config }

// AdaptConfig gives a Realtime session the config it must receive when it takes
// over from a failed provider (voiceagent.ProviderConfigAdapter): this
// deployment's OpenAI key and Realtime model, and a voice of the same gender.
func (f *openaiProviderFactory) AdaptConfig(cfg vsserver.LiveConfigFrame) vsserver.LiveConfigFrame {
	cfg.APIKey = resolveRealtimeAPIKey(f.cfg, ProviderOpenAI)
	cfg.Model = firstNonEmpty(f.cfg.Providers.OpenAI.RealtimeModel, liveDefaultModel(ProviderOpenAI), openai.DefaultRealtimeModel)
	cfg.FallbackModel = ""
	if deepgram.VoiceMasculine(cfg.Voice) {
		cfg.Voice = "cedar"
	} else {
		cfg.Voice = "marin"
	}
	return cfg
}

func (f *openaiProviderFactory) NewProvider() vsserver.LiveProviderAdapter {
	return &openaiLiveBridge{inner: openai.New(), keyLabel: "OpenAI"}
}

// xaiProviderFactory builds xAI Grok Voice sessions. Grok Voice speaks the
// OpenAI Realtime event protocol, so it shares the Realtime bridge.
type xaiProviderFactory struct{}

func (f *xaiProviderFactory) NewProvider() vsserver.LiveProviderAdapter {
	return &openaiLiveBridge{inner: xai.New(), keyLabel: "xAI"}
}

// realtimeProvider is the OpenAI Realtime protocol surface shared by
// openai.Provider and the Realtime-compatible xai.Provider.
type realtimeProvider interface {
	live.LiveProvider
	UpdateInstructions(context.Context, live.LiveConfig) error
	CancelResponse() error
}

// openaiLiveBridge adapts a Realtime-protocol provider to the narrow
// interface the WebSocket handler consumes. Kernel enum types are rebuilt from
// string fields on vsserver.LiveConfigFrame.
type openaiLiveBridge struct {
	inner    realtimeProvider
	keyLabel string
	lastCfg  live.LiveConfig
	pending  []*live.LiveMessage
}

func (b *openaiLiveBridge) Connect(ctx context.Context, cfg vsserver.LiveConfigFrame) error {
	if cfg.APIKey == "" {
		return errors.New("voiceagent: no " + b.keyLabel + " API key configured for this deployment")
	}
	liveCfg := live.LiveConfig{
		Model:            cfg.Model,
		FallbackModel:    cfg.FallbackModel,
		APIKey:           cfg.APIKey,
		Voice:            cfg.Voice,
		FrameworkPrompt:  cfg.SystemPrompt,
		RefinementPrompt: cfg.RefinementPrompt,
		VocabularyHint:   cfg.VocabularyHint,
		Locale:           cfg.Locale,
		Speaker:          cfg.Speaker,
		Options:          vocabularyOptions(cfg.Keyterms, cfg.VocabularyPrompt),
		Tools:            kernelToolDefinitions(cfg.Tools),
		Policies: live.LivePolicies{
			EnableInputAudioTranscription:  true,
			EnableOutputAudioTranscription: true,
			ActivityDetection: live.ActivityDetectionPolicy{
				Automatic:         cfg.Automatic,
				StartSensitivity:  live.StartSensitivity(strings.ToLower(cfg.StartSensitivity)),
				EndSensitivity:    live.EndSensitivity(strings.ToLower(cfg.EndSensitivity)),
				PrefixPaddingMs:   cfg.PrefixPaddingMs,
				SilenceDurationMs: live.ResolveSilenceDurationMs(ProviderOpenAI, cfg.SilenceDurationMs),
				ActivityHandling:  live.ActivityHandling(strings.ToLower(cfg.ActivityHandling)),
				TurnCoverage:      live.TurnCoverage(strings.ToLower(cfg.TurnCoverage)),
			},
		},
	}
	b.lastCfg = liveCfg
	if err := b.inner.Connect(ctx, liveCfg); err != nil {
		return err
	}
	var err error
	b.pending, err = waitVoiceProviderReady(ctx, b.inner.Receive)
	return err
}

func (b *openaiLiveBridge) SendAudio(chunk []byte) error { return b.inner.SendAudio(chunk) }
func (b *openaiLiveBridge) SendAudioStreamEnd() error    { return b.inner.SendAudioStreamEnd() }
func (b *openaiLiveBridge) SendText(text string) error   { return b.inner.SendText(text) }
func (b *openaiLiveBridge) Close() error                 { return b.inner.Close() }
func (b *openaiLiveBridge) Name() string                 { return b.inner.Name() }
func (b *openaiLiveBridge) SupportsLiveKitTransport() bool {
	return true
}

func (b *openaiLiveBridge) UpdateInstructions(ctx context.Context, cfg vsserver.LiveConfigFrame) error {
	liveCfg := b.lastCfg
	if cfg.Model != "" {
		liveCfg.Model = cfg.Model
	}
	if cfg.Voice != "" {
		liveCfg.Voice = cfg.Voice
	}
	liveCfg.FrameworkPrompt = cfg.SystemPrompt
	liveCfg.RefinementPrompt = cfg.RefinementPrompt
	if cfg.Locale != "" {
		liveCfg.Locale = cfg.Locale
	}
	if cfg.Speaker.WantsDiarization() || cfg.Speaker.WantsIdentification() {
		liveCfg.Speaker = cfg.Speaker
	}
	if len(cfg.Tools) > 0 {
		liveCfg.Tools = kernelToolDefinitions(cfg.Tools)
	}
	b.lastCfg = liveCfg
	return b.inner.UpdateInstructions(ctx, liveCfg)
}

// CancelResponse forwards the client's tap-to-interrupt to the Realtime
// `response.cancel` event. Only the OpenAI bridge implements
// vsserver.LiveResponseCanceller: Gemini Live, Deepgram Voice Agent, and
// AssemblyAI Voice Agent expose no client-side cancel message (interruption
// there is speech-driven server-side), so those sessions rely on the
// adapter's downlink suppression until the current turn ends.
func (b *openaiLiveBridge) CancelResponse() error { return b.inner.CancelResponse() }

func (b *openaiLiveBridge) SendToolResponse(frame vsserver.ToolResponseFrame) error {
	return b.inner.SendToolResponse(live.ToolResponse{
		ID:       frame.ID,
		Name:     frame.Name,
		Response: frame.Response,

		Scheduling:           live.ToolResponseScheduling(frame.Scheduling),
		FollowUpInstructions: frame.FollowUpInstructions,
	})
}

func (b *openaiLiveBridge) Receive(ctx context.Context) (*vsserver.LiveMessage, error) {
	if len(b.pending) > 0 {
		msg := b.pending[0]
		b.pending = b.pending[1:]
		return mapKernelLiveMessage(msg), nil
	}
	msg, err := b.inner.Receive(ctx)
	if err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, nil
	}
	return mapKernelLiveMessage(msg), nil
}

// ── OpenAI GPT-Live provider factory + bridge ───────────────────────────────

// gptLiveProviderFactory builds GPT-Live sessions. GPT-Live runs tools only in
// a delegated backend Responses model; the configured OpenAI agent model is
// that backend.
type gptLiveProviderFactory struct {
	backendModel string
}

func (f *gptLiveProviderFactory) NewProvider() vsserver.LiveProviderAdapter {
	inner := openailive.New()
	inner.BackendModel = f.backendModel
	return &gptLiveBridge{inner: inner}
}

// gptLiveBridge adapts the public openailive.Provider to the WebSocket
// handler. GPT-Live is full duplex with no turn-detection or cancel control,
// so only the session fields it accepts are forwarded.
type gptLiveBridge struct {
	inner *openailive.Provider
}

func (b *gptLiveBridge) Connect(ctx context.Context, cfg vsserver.LiveConfigFrame) error {
	if cfg.APIKey == "" {
		return errors.New("voiceagent: no OpenAI API key configured for this deployment")
	}
	if cfg.NativeClientDelegation {
		// A registered agent answers every delegation; no backend model
		// may reason or run tools for this session.
		b.inner.BackendModel = ""
		b.inner.ClientDelegation = true
	}
	liveCfg := live.LiveConfig{
		Model:            cfg.Model,
		APIKey:           cfg.APIKey,
		Voice:            cfg.Voice,
		FrameworkPrompt:  cfg.SystemPrompt,
		RefinementPrompt: cfg.RefinementPrompt,
		VocabularyHint:   cfg.VocabularyHint,
		Locale:           cfg.Locale,
		Speaker:          cfg.Speaker,
		Options:          vocabularyOptions(cfg.Keyterms, cfg.VocabularyPrompt),
		Tools:            kernelToolDefinitions(cfg.Tools),
	}
	if err := b.inner.Connect(ctx, liveCfg); err != nil {
		slog.Warn("voiceagent: GPT-Live connect failed", "err", err)
		return err
	}
	return nil
}

func (b *gptLiveBridge) SendAudio(chunk []byte) error { return b.inner.SendAudio(chunk) }
func (b *gptLiveBridge) SendAudioStreamEnd() error    { return b.inner.SendAudioStreamEnd() }
func (b *gptLiveBridge) SendText(text string) error   { return b.inner.SendText(text) }
func (b *gptLiveBridge) Close() error                 { return b.inner.Close() }
func (b *gptLiveBridge) Name() string                 { return b.inner.Name() }
func (b *gptLiveBridge) ContinuousDuplex() bool       { return b.inner.ContinuousDuplex() }

func (b *gptLiveBridge) SendToolResponse(frame vsserver.ToolResponseFrame) error {
	return b.inner.SendToolResponse(live.ToolResponse{
		ID:       frame.ID,
		Name:     frame.Name,
		Response: frame.Response,

		Scheduling:           live.ToolResponseScheduling(frame.Scheduling),
		FollowUpInstructions: frame.FollowUpInstructions,
	})
}

func (b *gptLiveBridge) Receive(ctx context.Context) (*vsserver.LiveMessage, error) {
	msg, err := b.inner.Receive(ctx)
	if err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, nil
	}
	return mapKernelLiveMessage(msg), nil
}

// ── AssemblyAI Voice Agent provider factory + bridge ────────────────────────

type assemblyAIProviderFactory struct{}

func (f *assemblyAIProviderFactory) NewProvider() vsserver.LiveProviderAdapter {
	return &assemblyAILiveBridge{inner: assemblyai.New()}
}

// assemblyAILiveBridge adapts the kernel's AssemblyAI Voice Agent provider to
// the server WebSocket adapter contract. Note: cfg.Model is forwarded for
// contract uniformity only — the AssemblyAI Voice Agents WS API session config
// carries no model/LLM field (agent_id binds a stored server-side agent
// instead), so the kernel provider intentionally does not send it; see
// assemblyAISessionUpdate in pkg/speechkit/voiceagent/live.
type assemblyAILiveBridge struct {
	inner *assemblyai.Provider
}

func (b *assemblyAILiveBridge) Connect(ctx context.Context, cfg vsserver.LiveConfigFrame) error {
	if cfg.APIKey == "" {
		return errors.New("voiceagent: no AssemblyAI API key configured for this deployment")
	}
	liveCfg := live.LiveConfig{
		StoredAgentID:     cfg.StoredAgentID,
		Tools:             kernelToolDefinitions(cfg.Tools),
		TranscriptionMode: live.TranscriptionMode(cfg.TranscriptionMode),
		Provider:          ProviderAssemblyAI,
		ProfileID:         "realtime.assemblyai.voice-agent",
		Model:             cfg.Model,
		FallbackModel:     cfg.FallbackModel,
		APIKey:            cfg.APIKey,
		Voice:             cfg.Voice,
		FrameworkPrompt:   cfg.SystemPrompt,
		RefinementPrompt:  cfg.RefinementPrompt,
		VocabularyHint:    cfg.VocabularyHint,
		Locale:            cfg.Locale,
		Speaker:           cfg.Speaker,
		Policies: live.LivePolicies{
			EnableInputAudioTranscription:  true,
			EnableOutputAudioTranscription: true,
			ActivityDetection: live.ActivityDetectionPolicy{
				Automatic:         cfg.Automatic,
				StartSensitivity:  live.StartSensitivity(strings.ToLower(cfg.StartSensitivity)),
				EndSensitivity:    live.EndSensitivity(strings.ToLower(cfg.EndSensitivity)),
				PrefixPaddingMs:   cfg.PrefixPaddingMs,
				SilenceDurationMs: live.ResolveSilenceDurationMs(ProviderAssemblyAI, cfg.SilenceDurationMs),
				ActivityHandling:  live.ActivityHandling(strings.ToLower(cfg.ActivityHandling)),
				TurnCoverage:      live.TurnCoverage(strings.ToLower(cfg.TurnCoverage)),
			},
		},
	}
	liveCfg.Options = vocabularyOptions(cfg.Keyterms, cfg.VocabularyPrompt)
	if err := b.inner.Connect(ctx, liveCfg); err != nil {
		slog.Warn("voiceagent: AssemblyAI Voice Agent connect failed", "err", err)
		return err
	}
	return nil
}

func (b *assemblyAILiveBridge) SendAudio(chunk []byte) error { return b.inner.SendAudio(chunk) }
func (b *assemblyAILiveBridge) SendAudioStreamEnd() error    { return b.inner.SendAudioStreamEnd() }
func (b *assemblyAILiveBridge) SendText(text string) error   { return b.inner.SendText(text) }
func (b *assemblyAILiveBridge) Close() error                 { return b.inner.Close() }
func (b *assemblyAILiveBridge) Name() string                 { return b.inner.Name() }
func (b *assemblyAILiveBridge) SupportsLiveKitTransport() bool {
	return true
}

func (b *assemblyAILiveBridge) UpdateInstructions(ctx context.Context, cfg vsserver.LiveConfigFrame) error {
	return b.inner.UpdateInstructions(ctx, live.LiveConfig{
		Provider:         ProviderAssemblyAI,
		ProfileID:        "realtime.assemblyai.voice-agent",
		Model:            cfg.Model,
		Voice:            cfg.Voice,
		FrameworkPrompt:  cfg.SystemPrompt,
		RefinementPrompt: cfg.RefinementPrompt,
		Locale:           cfg.Locale,
		Speaker:          cfg.Speaker,
		Tools:            kernelToolDefinitions(cfg.Tools),
	})
}

func (b *assemblyAILiveBridge) SendToolResponse(frame vsserver.ToolResponseFrame) error {
	return b.inner.SendToolResponse(live.ToolResponse{
		ID:       frame.ID,
		Name:     frame.Name,
		Response: frame.Response,

		Scheduling:           live.ToolResponseScheduling(frame.Scheduling),
		FollowUpInstructions: frame.FollowUpInstructions,
	})
}

func (b *assemblyAILiveBridge) Receive(ctx context.Context) (*vsserver.LiveMessage, error) {
	msg, err := b.inner.Receive(ctx)
	if err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, nil
	}
	return mapKernelLiveMessage(msg), nil
}

// ── Cascaded provider factory ───────────────────────────────────────────────

// cascadedProviderFactory produces CascadedProvider instances backed by the
// shared AI deps held on App. Each session gets its own provider so
// turn-state (buffer, conversation history, in-flight STT/LLM/TTS) is
// isolated between concurrent sessions. The STT router, agent flow, and
// TTS router themselves are stateless/thread-safe and are reused across
// sessions.
type cascadedProviderFactory struct {
	stt             vsserver.CascadedSTT
	speakerStreamer speaker.StreamingProvider
	agent           vsserver.CascadedAgent
	tts             vsserver.CascadedTTS
	cfg             *config.Config
}

type registeredAgentProviderFactory struct {
	deps vsserver.CascadedDeps
}

func (f *registeredAgentProviderFactory) NewProvider() vsserver.LiveProviderAdapter {
	return vsserver.NewRegisteredAgentProvider(f.deps, func() string {
		return os.Getenv("KOMBIFY_A2A_DELEGATION_SIGNING_SECRET")
	})
}

func (f *cascadedProviderFactory) NewProvider() vsserver.LiveProviderAdapter {
	return vsserver.NewCascadedProvider(vsserver.CascadedDeps{
		STT:             f.stt,
		SpeakerStreamer: f.speakerStreamer,
		// One slot per session: a hosted session binds its own mode reasoner to it (mode_chat.go).
		Agent: vsserver.NewModeAgentSlot(f.agent),
		TTS:   vsserver.NewDownlinkTTS(f.tts),
		Config: vsserver.CascadedConfig{
			TTSFormat: "wav",
			TTSSpeed:  nonZeroFloat(f.cfg.TTS.Speed, 1.0),
		},
	})
}

// moshiStubFactory returns providers that report a clear "not implemented"
// error at Connect time. Used until M9b wires the real Moshi client.
type moshiStubFactory struct{}

func (moshiStubFactory) NewProvider() vsserver.LiveProviderAdapter {
	return &moshiStubProvider{}
}

type moshiStubProvider struct{}

func (moshiStubProvider) Connect(_ context.Context, _ vsserver.LiveConfigFrame) error {
	return errors.New("voiceagent: moshi provider is experimental_unavailable (pending M9b)")
}
func (moshiStubProvider) SendAudio([]byte) error    { return nil }
func (moshiStubProvider) SendAudioStreamEnd() error { return nil }
func (moshiStubProvider) SendText(string) error     { return nil }
func (moshiStubProvider) Close() error              { return nil }
func (moshiStubProvider) Name() string              { return "moshi-stub" }
func (moshiStubProvider) Receive(ctx context.Context) (*vsserver.LiveMessage, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func nonZeroFloat(v, fallback float64) float64 {
	if v > 0 {
		return v
	}
	return fallback
}

func normalizeVoiceAgentProvider(provider string) string {
	// Canonical alias table lives in app/internal/config so the serving wiring,
	// catalog readiness, and the WebSocket adapter cannot drift.
	return config.NormalizeVoiceAgentProviderName(provider)
}

// ── Deepgram Voice Agent provider factory + bridge ───────────────────────────

type deepgramProviderFactory struct {
	cfg *config.Config
}

// EUQualified reports whether Deepgram Voice Agent sessions stay inside the
// EU (vsserver.EUQualifier): the deployment has a Deepgram key and thinks with
// a managed model Deepgram routes through EU infrastructure on its EU
// endpoint. A bring-your-own think endpoint of the deployment has no such
// guarantee.
func (f *deepgramProviderFactory) EUQualified() bool {
	if f.cfg == nil || strings.TrimSpace(resolveRealtimeAPIKey(f.cfg, ProviderDeepgram)) == "" {
		return false
	}
	think := f.cfg.DeepgramThinkConfig()
	provider := strings.TrimSpace(think.Provider)
	if provider == "" {
		provider = "open_ai"
	}
	return strings.TrimSpace(think.Model) != "" && strings.TrimSpace(think.EndpointURL) == "" && deepgram.DeepgramEUThinkProvider(provider)
}

func (f *deepgramProviderFactory) NewProvider() vsserver.LiveProviderAdapter {
	inner := deepgram.New()
	// All three legs are configurable. deepgram_think_* selects the think
	// provider/model and an optional bring-your-own endpoint+credential; a
	// non-Gemini [voice_agent].model is reused as the think model for back-compat
	// (a Gemini model id is ignored so it can't pin a non-existent Deepgram think
	// model). deepgram_listen_*/deepgram_speak_* — or the catalog's "listen+speak"
	// composite — select the audio legs and Flux turn-detection tuning.
	if f.cfg != nil {
		think := f.cfg.DeepgramThinkConfig()
		inner.ConfigureThink(think.Provider, think.Model, think.EndpointURL, think.APIKey)
		audio := f.cfg.DeepgramAudioConfig()
		inner.ConfigureAudio(deepgram.AudioSettings{
			ListenModel:       audio.ListenModel,
			SpeakModel:        audio.SpeakModel,
			SpeakSpeed:        audio.SpeakSpeed,
			SpeakExpressivity: audio.SpeakExpressivity,
			EOTThreshold:      audio.EOTThreshold,
			EagerEOTThreshold: audio.EagerEOTThreshold,
			EOTTimeoutMs:      audio.EOTTimeoutMs,
		})
	}
	return &deepgramLiveBridge{inner: inner}
}

// AdaptConfig gives a Deepgram session the config Deepgram must receive when it
// takes over from the provider that failed (voiceagent.ProviderConfigAdapter,
// D-2026-12-09-02): the Deepgram key of this deployment, the voice the session
// asks for only when Deepgram's speak leg knows it, and no model id of the
// failed provider.
func (f *deepgramProviderFactory) AdaptConfig(cfg vsserver.LiveConfigFrame) vsserver.LiveConfigFrame {
	cfg.APIKey = resolveRealtimeAPIKey(f.cfg, ProviderDeepgram)
	cfg.Model = ""
	cfg.Voice = deepgramSpeakVoice(cfg.Voice)
	return cfg
}

// deepgramSpeakVoice keeps the voice the session names when Deepgram's speak leg
// has it, and clears any other provider's voice id (Gemini's Kore, GPT-Live's
// marin) so Deepgram resolves the locale's own Aura-2 voice instead of being
// asked for a voice it does not know.
func deepgramSpeakVoice(voice string) string {
	name := strings.ToLower(strings.TrimSpace(voice))
	if strings.HasPrefix(name, "aura-") || strings.HasPrefix(name, "flux-") {
		return voice
	}
	return ""
}

// deepgramLiveBridge adapts the public deepgram.Provider to the narrow
// interface the WebSocket handler consumes. Same translation pattern as
// geminiLiveBridge / openaiLiveBridge.
type deepgramLiveBridge struct {
	inner   *deepgram.Provider
	pending []*live.LiveMessage
}

func (b *deepgramLiveBridge) Connect(ctx context.Context, cfg vsserver.LiveConfigFrame) error {
	if cfg.NativeLLMBaseURL != "" {
		b.inner.ConfigureThink("open_ai", cfg.NativeLLMModel, strings.TrimRight(cfg.NativeLLMBaseURL, "/")+"/chat/completions", cfg.NativeLLMToken)
		b.inner.ThinkHeaders = cfg.NativeLLMHeaders
	}
	if cfg.APIKey == "" {
		return errors.New("voiceagent: no Deepgram API key configured for this deployment")
	}
	liveCfg := live.LiveConfig{
		APIKey:           cfg.APIKey,
		Voice:            cfg.Voice,
		FrameworkPrompt:  cfg.SystemPrompt,
		RefinementPrompt: cfg.RefinementPrompt,
		VocabularyHint:   cfg.VocabularyHint,
		Locale:           cfg.Locale,
		Speaker:          cfg.Speaker,
		Tools:            kernelToolDefinitions(cfg.Tools),
	}
	liveCfg.Options = vocabularyOptions(cfg.Keyterms, cfg.VocabularyPrompt)
	if err := b.inner.Connect(ctx, liveCfg); err != nil {
		return err
	}
	var err error
	b.pending, err = waitVoiceProviderReady(ctx, b.inner.Receive)
	return err
}

func (b *deepgramLiveBridge) SendAudio(chunk []byte) error   { return b.inner.SendAudio(chunk) }
func (b *deepgramLiveBridge) SendAudioStreamEnd() error      { return b.inner.SendAudioStreamEnd() }
func (b *deepgramLiveBridge) SendText(text string) error     { return b.inner.SendText(text) }
func (b *deepgramLiveBridge) Close() error                   { return b.inner.Close() }
func (b *deepgramLiveBridge) Name() string                   { return b.inner.Name() }
func (b *deepgramLiveBridge) SupportsLiveKitTransport() bool { return true }

// NoteThinkRefusal forwards a final denial of the think route to the provider (see deepgram.Provider.NoteThinkRefusal).
func (b *deepgramLiveBridge) NoteThinkRefusal(code string) { b.inner.NoteThinkRefusal(code) }

// SwitchSpeakLanguage moves the session's Aura voice to the locale's language (UpdateSpeak) and adds the
// instruction to the agent's prompt (UpdatePrompt adds, never replaces).
func (b *deepgramLiveBridge) SwitchSpeakLanguage(ctx context.Context, locale, instruction string) (string, error) {
	voice, err := b.inner.UpdateSpeakLanguage(ctx, locale)
	if errors.Is(err, deepgram.ErrSpeakLanguageUnsupported) {
		return "", vsserver.ErrSpeakLanguageUnsupported
	}
	if err != nil {
		return "", err
	}
	if err := b.inner.AppendPrompt(ctx, instruction); err != nil {
		return "", err
	}
	return voice, nil
}

func (b *deepgramLiveBridge) UpdateInstructions(ctx context.Context, cfg vsserver.LiveConfigFrame) error {
	return b.inner.UpdateInstructions(ctx, live.LiveConfig{
		FrameworkPrompt:  cfg.SystemPrompt,
		RefinementPrompt: cfg.RefinementPrompt,
		Locale:           cfg.Locale,
		Voice:            cfg.Voice,
	})
}

func (b *deepgramLiveBridge) InjectAgentMessage(text, behavior string) error {
	return b.inner.InjectAgentMessage(text, behavior)
}

func (b *deepgramLiveBridge) SendToolResponse(frame vsserver.ToolResponseFrame) error {
	return b.inner.SendToolResponse(live.ToolResponse{
		ID:       frame.ID,
		Name:     frame.Name,
		Response: frame.Response,

		Scheduling:           live.ToolResponseScheduling(frame.Scheduling),
		FollowUpInstructions: frame.FollowUpInstructions,
	})
}

func (b *deepgramLiveBridge) Receive(ctx context.Context) (*vsserver.LiveMessage, error) {
	if len(b.pending) > 0 {
		msg := b.pending[0]
		b.pending = b.pending[1:]
		return mapKernelLiveMessage(msg), nil
	}
	msg, err := b.inner.Receive(ctx)
	if err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, nil
	}
	return mapKernelLiveMessage(msg), nil
}
