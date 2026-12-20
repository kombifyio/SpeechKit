package config

import (
	"os"
	"strings"
)

// KombifyDeploymentDefaultsEnv opts the Server-Target into the kombify
// reference deployment defaults (OpenAI Realtime Voice Agent with Deepgram
// STT/TTS and Voice Agent failover, per D-2026-12-18-03). The Device reference
// build enables the same overlay through the `kombify_reference` build tag
// instead of this env.
const KombifyDeploymentDefaultsEnv = "SPEECHKIT_KOMBIFY_DEFAULTS"

// Profile IDs the overlay pins. These mirror entries in
// pkg/speechkit/catalog/ and the OpenAI / Deepgram adapters.
const (
	kombifyDeepgramSTTProfileID = "stt.deepgram.nova-3"
	kombifyDeepgramTTSProfileID = "tts.deepgram.aura-2"
	kombifyOpenAIVAProfileID    = "realtime.openai.gpt-realtime-2"
	kombifyOpenAIRealtimeModel  = "gpt-realtime-2.1-mini"
	kombifyDeepgramVAProfileID  = "realtime.deepgram.voice-agent"
	kombifyDeepgramSTTModel     = "nova-3"
	kombifyDeepgramTTSModel     = "aura-2-thalia-en"
)

// KombifyDeploymentDefaultsRequested reports whether the Server-Target env opt-in
// is set. The Device reference build does not consult this — it calls
// ApplyKombifyDeploymentDefaults directly behind a build tag.
func KombifyDeploymentDefaultsRequested() bool {
	return parseManagedBool(os.Getenv(KombifyDeploymentDefaultsEnv))
}

// ApplyKombifyDeploymentDefaults applies kombify's reference provider defaults
// (OpenAI Realtime for Voice Agent per D-2026-12-18-03, Deepgram for STT/TTS
// and Voice Agent failover) — WITHOUT touching the OSS framework default
// constants. It only enables a provider when its API key resolves, so external
// builds without kombify keys keep the local-first defaults.
//
// The overlay preserves the primary/secondary pattern: the reference provider
// becomes the primary profile and the previously-selected profile is demoted to
// the fallback. Returns human-readable notes for startup logging.
func ApplyKombifyDeploymentDefaults(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	dgKey, dgEnv, _ := ResolveProviderCredentialValue(cfg, "deepgram")
	if strings.TrimSpace(dgEnv) == "" {
		dgEnv = ProviderCredentialEnvName(cfg, "deepgram")
	}
	oaiKey, oaiEnv, _ := ResolveProviderCredentialValue(cfg, "openai")
	if strings.TrimSpace(oaiEnv) == "" {
		oaiEnv = ProviderCredentialEnvName(cfg, "openai")
	}
	hasDeepgram := strings.TrimSpace(dgKey) != ""
	hasOpenAI := strings.TrimSpace(oaiKey) != ""
	if !hasDeepgram && !hasOpenAI {
		return []string{"kombify defaults: neither OPENAI_API_KEY (env=" + oaiEnv + ") nor DEEPGRAM_API_KEY (env=" + dgEnv + ") resolved; reference defaults skipped"}
	}

	var notes []string

	if hasDeepgram {
		// ── STT (Dictation + the Assist/Voice-Agent STT leg share this router) ──
		if !cfg.Providers.Deepgram.Enabled {
			cfg.Providers.Deepgram.Enabled = true
			notes = append(notes, "kombify defaults: enabled Deepgram STT provider")
		}
		if strings.TrimSpace(cfg.Providers.Deepgram.STTModel) == "" {
			cfg.Providers.Deepgram.STTModel = kombifyDeepgramSTTModel
			cfg.Providers.Deepgram.STTSmartFormat = true
			cfg.Providers.Deepgram.STTNumerals = true
			cfg.Providers.Deepgram.STTUseVocabularyKeyterms = true
		}
		if setModePrimaryWithFallback(&cfg.ModelSelection.Dictate, kombifyDeepgramSTTProfileID, DefaultDictatePrimaryProfileID) {
			notes = append(notes, "kombify defaults: Dictate primary = "+kombifyDeepgramSTTProfileID)
		}

		// ── TTS (Aura-2 voice output for Assist + Voice Agent) ──
		if !cfg.TTS.Enabled {
			cfg.TTS.Enabled = true
		}
		if !cfg.TTS.Deepgram.Enabled {
			cfg.TTS.Deepgram.Enabled = true
			notes = append(notes, "kombify defaults: enabled Deepgram Aura TTS")
		}
		if strings.TrimSpace(cfg.TTS.Deepgram.Model) == "" {
			cfg.TTS.Deepgram.Model = kombifyDeepgramTTSModel
		}
		if setModePrimaryWithFallback(&cfg.ModelSelection.TTS, kombifyDeepgramTTSProfileID, DefaultTTSPrimaryProfileID) {
			notes = append(notes, "kombify defaults: TTS primary = "+kombifyDeepgramTTSProfileID)
		}
	}

	// ── Voice Agent (OpenAI Realtime default per D-2026-12-18-03, Deepgram failover) ──
	// Kombify's own deployments never default to Gemini Live: Google stays
	// selectable per session / account preference, not the deployment default.
	if hasOpenAI {
		if !cfg.Providers.OpenAI.Enabled {
			cfg.Providers.OpenAI.Enabled = true
			notes = append(notes, "kombify defaults: enabled OpenAI Realtime provider")
		}
		if m := strings.TrimSpace(cfg.Providers.OpenAI.RealtimeModel); m == "" || m == "gpt-realtime-2.1" {
			cfg.Providers.OpenAI.RealtimeModel = kombifyOpenAIRealtimeModel
		}
		if p := strings.ToLower(strings.TrimSpace(cfg.VoiceAgent.Provider)); p == "" || NormalizeVoiceAgentProviderName(p) == "gemini" {
			cfg.VoiceAgent.Provider = "openai"
			notes = append(notes, "kombify defaults: Voice Agent provider = openai")
		}
		if NormalizeVoiceAgentProviderName(cfg.VoiceAgent.Provider) == "openai" {
			fallback := DefaultVoiceAgentPrimaryProfileID
			if hasDeepgram {
				fallback = kombifyDeepgramVAProfileID
			}
			if setModePrimaryWithFallback(&cfg.ModelSelection.VoiceAgent, kombifyOpenAIVAProfileID, fallback) {
				notes = append(notes, "kombify defaults: Voice Agent primary = "+kombifyOpenAIVAProfileID)
			}
		}
	} else if hasDeepgram {
		if p := strings.ToLower(strings.TrimSpace(cfg.VoiceAgent.Provider)); p == "" || NormalizeVoiceAgentProviderName(p) == "gemini" {
			cfg.VoiceAgent.Provider = "deepgram"
			notes = append(notes, "kombify defaults: Voice Agent provider = deepgram (OPENAI_API_KEY not resolved)")
		}
		if NormalizeVoiceAgentProviderName(cfg.VoiceAgent.Provider) == "deepgram" {
			if setModePrimaryWithFallback(&cfg.ModelSelection.VoiceAgent, kombifyDeepgramVAProfileID, DefaultVoiceAgentPrimaryProfileID) {
				notes = append(notes, "kombify defaults: Voice Agent primary = "+kombifyDeepgramVAProfileID)
			}
		}
	}

	switch strings.ToLower(strings.TrimSpace(cfg.HandsFree.ActivationPhraseID)) {
	case "", "hey_quby":
		cfg.HandsFree.ActivationPhraseID = "hey_kubi"
		cfg.Wakeword.PhraseID = "hey_kubi"
		notes = append(notes, "kombify defaults: wake phrase = hey_kubi")
	}

	return notes
}

// setModePrimaryWithFallback pins primary as the mode's primary profile and, if
// no fallback is set yet, demotes the previous primary (or the supplied default)
// to the fallback slot. Returns true when the primary changed.
func setModePrimaryWithFallback(sel *ModeModelSelection, primary, fallbackDefault string) bool {
	if sel == nil || strings.TrimSpace(primary) == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(sel.PrimaryProfileID), primary) {
		return false
	}
	prev := strings.TrimSpace(sel.PrimaryProfileID)
	sel.PrimaryProfileID = primary
	if strings.TrimSpace(sel.FallbackProfileID) == "" {
		switch {
		case prev != "" && !strings.EqualFold(prev, primary):
			sel.FallbackProfileID = prev
		case strings.TrimSpace(fallbackDefault) != "":
			sel.FallbackProfileID = fallbackDefault
		}
	}
	if strings.TrimSpace(sel.ModeSource) == "" {
		sel.ModeSource = ModeSourceLocal
	}
	return true
}
