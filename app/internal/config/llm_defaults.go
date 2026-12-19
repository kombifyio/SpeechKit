package config

import "strings"

const (
	DefaultAssemblyAISTTModels = "assemblyai-stt-3-7,universal-2"
	// DefaultAssemblyAIStreamingModel is AssemblyAI-STT-3.7-Realtime
	// (2026-11-17, 32 languages); it is streaming-only, so the pre-recorded
	// chain above stays on AssemblyAI-STT-3.7. Voice agents built on
	// AssemblyAI streaming use assemblyai-stt-3-7-realtime-agent instead.
	DefaultAssemblyAIStreamingModel         = "assemblyai-stt-3-7-realtime"
	DefaultAssemblyAILLMGatewayBaseURL      = "https://llm-gateway.assemblyai.com/v1"
	DefaultAssemblyAILLMGatewayUtilityModel = "qwen3.5-4b-32k-fast"
	DefaultAssemblyAILLMGatewayAssistModel  = "qwen3-32B"
	// DefaultAssemblyAILLMGatewayAgentModel powers the Genkit agent flows via
	// the gateway. gemini-3.7-flash is the newest Gemini on the gateway's
	// documented model list and supports tools, which the agent tier requires
	// (https://www.assemblyai.com/docs/llm-gateway/available-models).
	DefaultAssemblyAILLMGatewayAgentModel  = "gemini-3.7-flash"
	DefaultCloudflareAIGatewayUtilityModel = "@cf/meta/llama-3.2-3b-instruct"
	DefaultCloudflareAIGatewayAssistModel  = "@cf/meta/llama-3.1-8b-instruct-fast"
	CloudflareAIGatewayAuthTokenEnv        = "CLOUDFLARE_AI_GATEWAY_AUTH_TOKEN"
	CloudflareAccountIDEnv                 = "CLOUDFLARE_ACCOUNT_ID"
	CloudflareAIGatewayIDEnv               = "CLOUDFLARE_AI_GATEWAY_ID"
	CloudflareAPITokenEnv                  = "CLOUDFLARE_API_TOKEN"
)

// xAI defaults. xAI stays an opt-in provider: these only fill the speech
// slots, they never enable it. grok-voice-transcribe-2.0 is the Grok
// speech-to-text model and "eve" a voice of GET /v1/tts/voices. There is no
// default Grok language model: the Assist, utility and agent slots stay empty
// until the user picks a Grok Assist profile, so enabling xAI never moves
// Assist or summaries to Grok.
const (
	DefaultXAISTTModel = "grok-voice-transcribe-2.0"
	DefaultXAITTSVoice = "eve"
)

// Mistral AI defaults, all on the EU endpoint; the German voice is the preset
// Heidi.
const (
	DefaultMistralBaseURL  = "https://api.eu.mistral.ai"
	DefaultMistralSTTModel = "voxtral-mini-transcribe-3"
	DefaultMistralTTSModel = "voxtral-mini-tts-3"
	DefaultMistralTTSVoice = "01a0f318-4ae8-7446-a3e4-45aa092940b2"
)

// ApplyAssemblyAILLMDefaults fills AssemblyAI-STT-3.7 and LLM Gateway slots
// whenever AssemblyAI is enabled — as the STT provider or as the Voice Agent
// backend — and keeps streaming LLM on so Assist / summaries never start
// without a native model.
func ApplyAssemblyAILLMDefaults(cfg *Config) {
	if cfg == nil || !AssemblyAILLMGatewayWanted(cfg) {
		return
	}
	a := &cfg.Providers.AssemblyAI
	if strings.TrimSpace(a.STTModels) == "" || assemblyAINeedsFlagshipUpgrade(a.STTModels) {
		a.STTModels = DefaultAssemblyAISTTModels
	}
	if streamingNeedsFlagshipUpgrade(a.StreamingModel) {
		a.StreamingModel = DefaultAssemblyAIStreamingModel
	}
	if strings.TrimSpace(a.LLMGatewayBaseURL) == "" {
		a.LLMGatewayBaseURL = DefaultAssemblyAILLMGatewayBaseURL
	}
	if strings.TrimSpace(a.LLMGatewayUtilityModel) == "" {
		a.LLMGatewayUtilityModel = DefaultAssemblyAILLMGatewayUtilityModel
	}
	if strings.TrimSpace(a.LLMGatewayAssistModel) == "" {
		a.LLMGatewayAssistModel = DefaultAssemblyAILLMGatewayAssistModel
	}
	if strings.TrimSpace(a.LLMGatewayAgentModel) == "" {
		a.LLMGatewayAgentModel = DefaultAssemblyAILLMGatewayAgentModel
	}
	a.StreamingLLM = true
}

// AssemblyAILLMGatewayWanted reports whether the AssemblyAI LLM gateway should
// be configured: the provider is enabled for speech, or a Voice Agent session
// runs on AssemblyAI and needs the gateway for its summary. Field test
// 2026-08-28 (rb3c): a Voice Agent on AssemblyAI with the STT toggle off ended
// every session without a summary and without saying why.
func AssemblyAILLMGatewayWanted(cfg *Config) bool {
	if cfg == nil {
		return false
	}
	return cfg.Providers.AssemblyAI.Enabled || EffectiveVoiceAgentProvider(cfg) == "assemblyai"
}

func assemblyAINeedsFlagshipUpgrade(models string) bool {
	trimmed := strings.TrimSpace(models)
	if trimmed == "" {
		return true
	}
	if strings.Contains(trimmed, "assemblyai-stt-3-7") {
		return false
	}
	// Universal-3.5 Pro is deprecated (AssemblyAI routes it to 3.7 after its
	// retirement); older Universal-3 ids already stopped working.
	return strings.Contains(trimmed, "universal-3-5-pro") || strings.Contains(trimmed, "universal-3-pro") || strings.Contains(trimmed, "u3-rt-pro")
}

func streamingNeedsFlagshipUpgrade(model string) bool {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return true
	}
	switch trimmed {
	case "universal-3-pro", "u3-rt-pro", "u3-pro", "universal-3-5-pro", "universal-3-6-pro":
		// 3.7 Realtime replaces Universal-Streaming and 3.6 Pro Realtime
		// (32 languages, GA 2026-11-17).
		return true
	default:
		return false
	}
}

// ApplyCloudflareAIGatewayDefaults fills the small Workers AI models used
// through Cloudflare AI Gateway. Does not enable the provider; callers do
// that when credentials or kombify Cloud are present.
func ApplyCloudflareAIGatewayDefaults(cfg *Config) {
	if cfg == nil {
		return
	}
	c := &cfg.Providers.Cloudflare
	if strings.TrimSpace(c.APITokenEnv) == "" {
		c.APITokenEnv = CloudflareAIGatewayAuthTokenEnv
	}
	if strings.TrimSpace(c.AccountIDEnv) == "" {
		c.AccountIDEnv = CloudflareAccountIDEnv
	}
	if strings.TrimSpace(c.GatewayIDEnv) == "" {
		c.GatewayIDEnv = CloudflareAIGatewayIDEnv
	}
	if strings.TrimSpace(c.UtilityModel) == "" {
		c.UtilityModel = DefaultCloudflareAIGatewayUtilityModel
	}
	if strings.TrimSpace(c.AssistModel) == "" {
		c.AssistModel = DefaultCloudflareAIGatewayAssistModel
	}
}

// EnableAlwaysOnLLM keeps a native LLM available whenever AssemblyAI is
// enabled, Cloudflare credentials resolve, or the device is connected to
// kombify Cloud. Call this on load and after provider / cloud toggles.
func EnableAlwaysOnLLM(cfg *Config) {
	if cfg == nil {
		return
	}
	ApplyAssemblyAILLMDefaults(cfg)
	ApplyCloudflareAIGatewayDefaults(cfg)
	if KombifyCloudConnected(cfg) || CloudflareAIGatewayReady(cfg) {
		cfg.Providers.Cloudflare.Enabled = true
	}
}

func ResolveCloudflareAccountID(cfg *Config) string {
	if cfg != nil {
		if id := strings.TrimSpace(cfg.Providers.Cloudflare.AccountID); id != "" {
			return id
		}
		envName := strings.TrimSpace(cfg.Providers.Cloudflare.AccountIDEnv)
		if envName == "" {
			envName = CloudflareAccountIDEnv
		}
		if id := strings.TrimSpace(ResolveSecret(envName)); id != "" {
			return id
		}
	}
	return strings.TrimSpace(ResolveSecret(CloudflareAccountIDEnv))
}

func ResolveCloudflareGatewayID(cfg *Config) string {
	if cfg != nil {
		if id := strings.TrimSpace(cfg.Providers.Cloudflare.GatewayID); id != "" {
			return id
		}
		envName := strings.TrimSpace(cfg.Providers.Cloudflare.GatewayIDEnv)
		if envName == "" {
			envName = CloudflareAIGatewayIDEnv
		}
		if id := strings.TrimSpace(ResolveSecret(envName)); id != "" {
			return id
		}
	}
	if id := strings.TrimSpace(ResolveSecret(CloudflareAIGatewayIDEnv)); id != "" {
		return id
	}
	return "default"
}

func CloudflareAIGatewayReady(cfg *Config) bool {
	if cfg == nil {
		return false
	}
	token, _, _ := ResolveProviderCredentialValue(cfg, "cloudflare")
	return strings.TrimSpace(token) != "" && ResolveCloudflareAccountID(cfg) != ""
}

func KombifyCloudConnected(cfg *Config) bool {
	if cfg == nil || !cfg.ServerConnection.Enabled {
		return false
	}
	// Exact host match: a substring test also accepted
	// https://evil.example/api.kombify.io.
	return IsKombifyCloudURL(cfg.ServerConnection.URL)
}
