package live

import (
	"strings"

	framework "github.com/kombifyio/SpeechKit/pkg/speechkit"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/catalog"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
)

// LiveCapabilityFlag names a realtime feature a [ProviderDescriptor]
// advertises. [ProviderIntent] requests flags and [ResolveProviderIntent]
// matches them against the descriptor catalog.
type LiveCapabilityFlag string

// Capability flags. They mirror the framework's speechkit.Capability ids so
// hosts reason about realtime and cascaded profiles with one vocabulary.
const (
	// LiveCapabilityRealtimeAudio is native audio-to-audio dialogue.
	LiveCapabilityRealtimeAudio LiveCapabilityFlag = "realtime_audio"
	// LiveCapabilityToolCalling means the model can call host-side tools.
	LiveCapabilityToolCalling LiveCapabilityFlag = "tool_calling"
	// LiveCapabilityNativeWords means the host's Words vocabulary is applied
	// through provider-native boosting instead of prompt text.
	LiveCapabilityNativeWords LiveCapabilityFlag = "native_words"
	// LiveCapabilityTranscript means the session emits input and output
	// transcripts.
	LiveCapabilityTranscript LiveCapabilityFlag = "transcript"
	// LiveCapabilityInterruptions means the user can barge in on playback.
	LiveCapabilityInterruptions LiveCapabilityFlag = "interruptions"
	// LiveCapabilitySessionResume means the provider implements
	// [LiveReconnector] and can resume a session after a reconnect.
	LiveCapabilitySessionResume LiveCapabilityFlag = "session_resume"
	// LiveCapabilityNativeContextPrompt means a context prompt is passed as a
	// native session field.
	LiveCapabilityNativeContextPrompt LiveCapabilityFlag = "native_context_prompt"
	// LiveCapabilityNativeKeyterms means key terms boost recognition natively.
	LiveCapabilityNativeKeyterms LiveCapabilityFlag = "native_keyterms"
	// LiveCapabilityLanguageHints means recognition can be biased toward
	// given languages.
	LiveCapabilityLanguageHints LiveCapabilityFlag = "language_hints"
	// LiveCapabilitySpeakerStreaming means input transcripts can carry
	// speaker labels.
	LiveCapabilitySpeakerStreaming LiveCapabilityFlag = "speaker_streaming"
	// LiveCapabilityPrivacyRedaction means PII can be redacted from
	// transcripts.
	LiveCapabilityPrivacyRedaction LiveCapabilityFlag = "privacy_redaction"
	// LiveCapabilityVoiceFocus means background voices can be suppressed.
	LiveCapabilityVoiceFocus LiveCapabilityFlag = "voice_focus"
	// LiveCapabilityMedicalDomain means a medical vocabulary domain is
	// available.
	LiveCapabilityMedicalDomain LiveCapabilityFlag = "medical_domain"
	// LiveCapabilityReasoningEffort means the model's reasoning effort is
	// configurable.
	LiveCapabilityReasoningEffort LiveCapabilityFlag = "reasoning_effort"
	// LiveCapabilityTranslation means the session can translate speech.
	LiveCapabilityTranslation LiveCapabilityFlag = "translation"
	// LiveCapabilityTranscriptionOnly means the session can transcribe
	// without producing an agent reply.
	LiveCapabilityTranscriptionOnly LiveCapabilityFlag = "transcription_only"
)

// LiveModelDescriptor is one realtime model a provider advertises, projected
// from the framework model catalog. Default marks the model
// [ProviderDescriptor.DefaultModel] returns, Recommended the catalog's
// preferred pick, and SourceURL the vendor page that evidences the entry.
type LiveModelDescriptor struct {
	Provider    string                   `json:"provider"`
	ModelID     string                   `json:"modelId"`
	Name        string                   `json:"name"`
	Lifecycle   framework.ModelLifecycle `json:"lifecycle"`
	Default     bool                     `json:"default,omitempty"`
	Recommended bool                     `json:"recommended,omitempty"`
	SourceURL   string                   `json:"sourceUrl"`
}

// ProviderDescriptor is the public catalog entry for a realtime provider: its
// canonical id and public profile id, advertised capabilities and models,
// accepted locales ("*" for any), the provider-native option ids it honours,
// how it authenticates ("api_key") and connects ("websocket"), and the
// vendor documentation that evidences the claims. OptIn marks a provider that
// [ResolveProviderIntent] only considers when the intent names it (provider,
// profile, model, or a preferred provider); it is never an implicit pick.
type ProviderDescriptor struct {
	Provider         string                  `json:"provider"`
	DisplayName      string                  `json:"displayName"`
	ProfileID        string                  `json:"profileId"`
	Capabilities     []LiveCapabilityFlag    `json:"capabilities"`
	Models           []LiveModelDescriptor   `json:"models,omitempty"`
	SupportedLocales []string                `json:"supportedLocales,omitempty"`
	NativeOptions    []provideropts.OptionID `json:"nativeOptions,omitempty"`
	AuthRequirement  string                  `json:"authRequirement,omitempty"`
	Transport        string                  `json:"transport,omitempty"`
	EvidenceURL      string                  `json:"evidenceUrl,omitempty"`
	OptIn            bool                    `json:"optIn,omitempty"`
}

// HasCapability reports whether this provider advertises a capability.
func (d ProviderDescriptor) HasCapability(flag LiveCapabilityFlag) bool {
	for _, candidate := range d.Capabilities {
		if candidate == flag {
			return true
		}
	}
	return false
}

// DefaultModel returns the provider's default live model. If no model is
// explicitly marked as default, it falls back to the first advertised model.
func (d ProviderDescriptor) DefaultModel() (LiveModelDescriptor, bool) {
	for _, model := range d.Models {
		if model.Default {
			return model, true
		}
	}
	if len(d.Models) > 0 {
		return d.Models[0], true
	}
	return LiveModelDescriptor{}, false
}

// DefaultProviderDescriptors returns the public live-provider catalog for
// embedders that want to switch providers by name/profile/model at runtime.
func DefaultProviderDescriptors() []ProviderDescriptor {
	return []ProviderDescriptor{
		{
			Provider:    "deepgram",
			DisplayName: "Deepgram Voice Agent",
			ProfileID:   "realtime.deepgram.voice-agent",
			Capabilities: []LiveCapabilityFlag{
				LiveCapabilityRealtimeAudio,
				LiveCapabilityToolCalling,
				LiveCapabilityNativeWords,
				LiveCapabilityNativeContextPrompt,
				LiveCapabilityNativeKeyterms,
				LiveCapabilityLanguageHints,
				LiveCapabilitySpeakerStreaming,
				LiveCapabilityTranscript,
				LiveCapabilityInterruptions,
			},
			Models:           liveModelsForProvider("deepgram"),
			SupportedLocales: []string{"en", "de", "es", "fr", "hi", "it", "ja", "nl", "pt", "ru"},
			NativeOptions:    nativeLiveOptions("deepgram"),
			AuthRequirement:  "api_key",
			Transport:        "websocket",
			EvidenceURL:      "https://developers.deepgram.com/docs/voice-agent-settings",
		},
		{
			Provider:    "assemblyai",
			DisplayName: "AssemblyAI Voice Agent",
			ProfileID:   "realtime.assemblyai.voice-agent",
			Capabilities: []LiveCapabilityFlag{
				LiveCapabilityRealtimeAudio,
				LiveCapabilityToolCalling,
				LiveCapabilityNativeWords,
				LiveCapabilityNativeContextPrompt,
				LiveCapabilityNativeKeyterms,
				LiveCapabilitySessionResume,
				LiveCapabilitySpeakerStreaming,
				LiveCapabilityTranscript,
				LiveCapabilityInterruptions,
			},
			Models:           liveModelsForProvider("assemblyai"),
			SupportedLocales: []string{"en", "es", "de", "fr", "pt", "it", "tr", "nl", "sv", "no", "da", "fi", "hi", "vi", "ar", "he", "ja", "zh"},
			NativeOptions:    nativeLiveOptions("assemblyai"),
			AuthRequirement:  "api_key",
			Transport:        "websocket",
			EvidenceURL:      "https://www.assemblyai.com/docs/voice-agents/voice-agent-api",
		},
		{
			Provider:    "openai",
			DisplayName: "OpenAI Realtime",
			ProfileID:   "realtime.openai.gpt-realtime-2",
			Capabilities: []LiveCapabilityFlag{
				LiveCapabilityRealtimeAudio,
				LiveCapabilityToolCalling,
				LiveCapabilityNativeContextPrompt,
				LiveCapabilityReasoningEffort,
				LiveCapabilityTranscript,
				LiveCapabilityInterruptions,
			},
			Models:           liveModelsForProvider("openai"),
			SupportedLocales: []string{"*"},
			NativeOptions:    nativeLiveOptions("openai"),
			AuthRequirement:  "api_key",
			Transport:        "websocket",
			EvidenceURL:      "https://developers.openai.com/api/docs/models/gpt-realtime-2.1",
		},
		{
			// GPT-Live is a full-duplex voice layer on its own protocol
			// (/v1/live/sessions) that delegates reasoning and tools to a
			// backend model, so it is a descriptor apart from OpenAI Realtime.
			Provider:    "gpt-live",
			DisplayName: "OpenAI GPT-Live",
			ProfileID:   "realtime.openai.gpt-live-1",
			Capabilities: []LiveCapabilityFlag{
				LiveCapabilityRealtimeAudio,
				LiveCapabilityToolCalling,
				LiveCapabilityTranscript,
			},
			Models:           liveModelsForProvider("gpt-live"),
			SupportedLocales: []string{"*"},
			NativeOptions:    nativeLiveOptions("gpt-live"),
			AuthRequirement:  "api_key",
			Transport:        "websocket",
			EvidenceURL:      "https://developers.openai.com/api/docs/models/gpt-live-1.1",
		},
		{
			Provider:    "foundry",
			DisplayName: "Microsoft Foundry Realtime",
			ProfileID:   "realtime.foundry.gpt-realtime-2",
			Capabilities: []LiveCapabilityFlag{
				LiveCapabilityRealtimeAudio,
				LiveCapabilityToolCalling,
				LiveCapabilityNativeContextPrompt,
				LiveCapabilityReasoningEffort,
				LiveCapabilityTranscript,
				LiveCapabilityInterruptions,
			},
			Models:           liveModelsForProvider("foundry"),
			SupportedLocales: []string{"*"},
			// Foundry speaks the OpenAI Realtime wire protocol, so it shares
			// the OpenAI native-option manifest.
			NativeOptions:   nativeLiveOptions("openai"),
			AuthRequirement: "api_key",
			Transport:       "websocket",
			EvidenceURL:     "https://learn.microsoft.com/azure/ai-foundry/openai/realtime-audio-quickstart",
		},
		{
			// Voice Live is a separate adapter on the same Foundry resource: a
			// hosted brain model plus Azure Speech in and out (MAI-Transcribe,
			// MAI-Voice-2) and server-side semantic turn detection. It is
			// listed apart from the OpenAI-Realtime-on-Foundry descriptor so
			// each one only advertises models its wire protocol can dial.
			Provider:    "foundry-voicelive",
			DisplayName: "Microsoft Foundry Voice Live",
			ProfileID:   "realtime.foundry.voice-live",
			Capabilities: []LiveCapabilityFlag{
				LiveCapabilityRealtimeAudio,
				LiveCapabilityToolCalling,
				LiveCapabilityNativeContextPrompt,
				LiveCapabilityTranscript,
				LiveCapabilityInterruptions,
			},
			Models:           liveModelsForProvider("foundry-voicelive"),
			SupportedLocales: []string{"*"},
			// Voice Live accepts the OpenAI session vocabulary for prompts and
			// turn detection; the Azure-only fields are provider settings.
			NativeOptions:   nativeLiveOptions("openai"),
			AuthRequirement: "api_key",
			Transport:       "websocket",
			EvidenceURL:     "https://learn.microsoft.com/azure/ai-services/speech-service/voice-live",
		},
		{
			// GPT-Live on Foundry is the GPT-Live protocol served from the
			// resource host (/openai/v1/live/sessions); the model id is the
			// deployment name and tools run in a Foundry Responses deployment.
			Provider:    "foundry-gpt-live",
			DisplayName: "Microsoft Foundry GPT-Live",
			ProfileID:   "realtime.foundry.gpt-live-1",
			Capabilities: []LiveCapabilityFlag{
				LiveCapabilityRealtimeAudio,
				LiveCapabilityToolCalling,
				LiveCapabilityTranscript,
			},
			Models:           liveModelsForProvider("foundry-gpt-live"),
			SupportedLocales: []string{"*"},
			// Same session vocabulary as OpenAI GPT-Live, so it shares the
			// gpt-live native-option manifest.
			NativeOptions:   nativeLiveOptions("gpt-live"),
			AuthRequirement: "api_key",
			Transport:       "websocket",
			EvidenceURL:     "https://learn.microsoft.com/azure/foundry/openai/how-to/gpt-live",
		},
		{
			// xAI Grok Voice is an opt-in BYOK provider on the OpenAI
			// Realtime event protocol: never picked by an intent that does
			// not name it.
			Provider:    "xai",
			DisplayName: "xAI Grok Voice",
			OptIn:       true,
			ProfileID:   "realtime.xai.grok-voice",
			Capabilities: []LiveCapabilityFlag{
				LiveCapabilityRealtimeAudio,
				LiveCapabilityToolCalling,
				LiveCapabilityNativeContextPrompt,
				LiveCapabilityReasoningEffort,
				LiveCapabilityTranscript,
				LiveCapabilityInterruptions,
			},
			Models:           liveModelsForProvider("xai"),
			SupportedLocales: []string{"*"},
			NativeOptions:    nativeLiveOptions("xai"),
			AuthRequirement:  "api_key",
			Transport:        "websocket",
			EvidenceURL:      "https://docs.x.ai/developers/model-capabilities/audio/speech-to-speech",
		},
		{
			// Google is an opt-in BYOK provider: listed last and never picked
			// by an intent that does not name it.
			Provider:    "google",
			DisplayName: "Gemini Live",
			OptIn:       true,
			ProfileID:   "realtime.google.gemini-native-audio",
			Capabilities: []LiveCapabilityFlag{
				LiveCapabilityRealtimeAudio,
				LiveCapabilityToolCalling,
				LiveCapabilityNativeContextPrompt,
				LiveCapabilityReasoningEffort,
				LiveCapabilitySessionResume,
				LiveCapabilityTranscript,
				LiveCapabilityInterruptions,
			},
			Models:           liveModelsForProviderProfile("google", "realtime.google.gemini-native-audio"),
			SupportedLocales: []string{"*"},
			NativeOptions:    nativeLiveOptions("google"),
			AuthRequirement:  "api_key",
			Transport:        "websocket",
			EvidenceURL:      "https://ai.google.dev/gemini-api/docs/live-guide",
		},
		{
			Provider:    "google",
			DisplayName: "Gemini Live Translate",
			OptIn:       true,
			ProfileID:   "realtime.google.gemini-live-translate",
			Capabilities: []LiveCapabilityFlag{
				LiveCapabilityRealtimeAudio,
				LiveCapabilityTranslation,
				LiveCapabilityTranscript,
				LiveCapabilityInterruptions,
			},
			Models:           liveModelsForProviderProfile("google", "realtime.google.gemini-live-translate"),
			SupportedLocales: []string{"*"},
			NativeOptions: []provideropts.OptionID{
				provideropts.OptionTranslation,
				provideropts.OptionTurnDetection,
			},
			AuthRequirement: "api_key",
			Transport:       "websocket",
			EvidenceURL:     "https://ai.google.dev/gemini-api/docs/models/gemini-4-live-translate",
		},
	}
}

// FindProviderDescriptor resolves provider ids, provider aliases, and profile
// ids to the canonical public descriptor.
func FindProviderDescriptor(providerOrProfile string) (ProviderDescriptor, bool) {
	profileID := strings.TrimSpace(providerOrProfile)
	for _, descriptor := range DefaultProviderDescriptors() {
		if strings.EqualFold(descriptor.ProfileID, profileID) {
			return descriptor, true
		}
	}
	canonical := NormalizeProviderID(providerOrProfile)
	for _, descriptor := range DefaultProviderDescriptors() {
		if descriptor.Provider == canonical {
			return descriptor, true
		}
	}
	return ProviderDescriptor{}, false
}

// DefaultLiveConfigForProvider returns a provider/profile/model tuple suitable
// for constructing an embedded Voice Agent session. Callers still supply API
// keys, prompts, tools, and policies.
func DefaultLiveConfigForProvider(providerOrProfile string) (LiveConfig, bool) {
	descriptor, ok := FindProviderDescriptor(providerOrProfile)
	if !ok {
		return LiveConfig{}, false
	}
	cfg := LiveConfig{
		Provider:  descriptor.Provider,
		ProfileID: descriptor.ProfileID,
	}
	if model, ok := descriptor.DefaultModel(); ok {
		cfg.Model = model.ModelID
	}
	return cfg, true
}

// ResolveSilenceDurationMs resolves the host's optional VAD override at
// the provider boundary. AssemblyAI Voice Agent disables adaptive pacing and
// entity-aware waiting when min_silence is sent. Leave it unset unless chosen.
// Other backends keep the host's existing 700 ms default.
func ResolveSilenceDurationMs(provider string, override *int32) int32 {
	if override != nil {
		return *override
	}
	if NormalizeProviderID(provider) == "assemblyai" {
		return 0
	}
	return 700
}

// NormalizeProviderID maps common provider aliases and public profile ids to
// the canonical provider id used by [ProviderDescriptor.Provider].
func NormalizeProviderID(providerOrProfile string) string {
	value := strings.ToLower(strings.TrimSpace(providerOrProfile))
	value = strings.ReplaceAll(value, "_", "-")
	switch value {
	case "google", "gemini", "gemini-live", "google-live", "realtime.google.gemini-native-audio", "realtime.google.gemini-live-translate":
		return "google"
	case "deepgram", "deepgram-agent", "deepgram-live", "realtime.deepgram.voice-agent":
		return "deepgram"
	case "assemblyai", "assembly-ai", "assemblyai-agent", "assemblyai-live", "realtime.assemblyai.voice-agent":
		return "assemblyai"
	case "gpt-live", "openai-gpt-live", "realtime.openai.gpt-live-1":
		return "gpt-live"
	case "openai", "openai-realtime", "openai-live", "realtime.openai.gpt-realtime-2":
		return "openai"
	case "foundry-voicelive", "foundry-voice-live", "voicelive", "voice-live", "realtime.foundry.voice-live":
		return "foundry-voicelive"
	case "foundry-gpt-live", "realtime.foundry.gpt-live-1":
		return "foundry-gpt-live"
	case "xai", "x-ai", "grok", "grok-voice", "xai-grok-voice", "realtime.xai.grok-voice":
		return "xai"
	case "foundry", "foundry-realtime", "foundry-live", "foundry-api", "microsoft-foundry", "realtime.foundry.gpt-realtime-2":
		return "foundry"
	case "cascaded", "local-cascaded", "pipeline", "pipeline-fallback", "voice-agent-cascaded", "voice_agent.cascaded.pipeline":
		return "cascaded"
	default:
		return value
	}
}

func liveModelsForProvider(provider string) []LiveModelDescriptor {
	return liveModelsForProviderProfile(provider, "")
}

func liveModelsForProviderProfile(provider, profileID string) []LiveModelDescriptor {
	var out []LiveModelDescriptor
	for _, row := range catalog.DefaultModelRegistry() {
		if row.Provider != provider || row.Mode != framework.ModeVoiceAgent {
			continue
		}
		if profileID != "" && !strings.EqualFold(row.ProfileID, profileID) {
			continue
		}
		out = append(out, LiveModelDescriptor{
			Provider:    row.Provider,
			ModelID:     row.ModelID,
			Name:        row.Name,
			Lifecycle:   row.Lifecycle,
			Default:     row.Default,
			Recommended: row.Recommended,
			SourceURL:   row.SourceURL,
		})
	}
	return out
}

func nativeLiveOptions(provider string) []provideropts.OptionID {
	manifest, ok := provideropts.FindManifest(provider, provideropts.ModalityVoiceAgent)
	if !ok {
		return nil
	}
	var out []provideropts.OptionID
	for _, opt := range manifest.Options {
		if opt.Status == provideropts.SupportNative {
			out = append(out, opt.ID)
		}
	}
	return out
}

// SessionCapabilitiesForProvider builds the [SessionCapabilities] a built-in
// provider reports: the profile, default model and capability flags of the
// catalog descriptor for provider (an id, alias or profile id). An unknown
// provider yields only the normalized provider id. The flags are copied, so
// callers may modify the result.
func SessionCapabilitiesForProvider(provider string) SessionCapabilities {
	descriptor, ok := FindProviderDescriptor(provider)
	if !ok {
		return SessionCapabilities{Provider: NormalizeProviderID(provider)}
	}
	cfg, _ := DefaultLiveConfigForProvider(descriptor.Provider)
	return SessionCapabilities{
		Provider:     descriptor.Provider,
		ProfileID:    descriptor.ProfileID,
		Model:        cfg.Model,
		Capabilities: append([]LiveCapabilityFlag(nil), descriptor.Capabilities...),
	}
}
