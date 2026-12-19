// Package ttsroute holds the single source of truth that maps a Voice-Output
// profile ID to the provider name the TTS routers use internally.
//
// It is a zero-dependency leaf package so that the public embeddable surface
// (pkg/speechkit/tts) and the host wiring (app/internal/ttswiring) share one
// mapping without violating the OSS boundary (pkg/** must not import
// app/internal/*). Keep the prefixes in sync with the TTS catalog entries.
package ttsroute

import "strings"

// PreferredProvider maps a Voice-Output profile ID to the provider name. It
// returns the empty string when the profile is unknown or unset — callers
// should treat that as "no preference, use default strategy ordering".
//
// Mapping:
//
//	tts.openai.*                        → "openai"
//	tts.google.gemini-*                 → "gemini"            (Gemini API speech)
//	tts.google.*                        → "google"
//	tts.deepgram.*                      → "deepgram"
//	tts.huggingface.*                   → "huggingface"
//	tts.foundry.*                       → "foundry"
//	tts.xai.*                           → "xai"              (opt-in xAI Grok Voice)
//	tts.mistral.*                       → "mistral"          (Mistral AI Voxtral, EU endpoint)
//	tts.openedai.* / tts.kokoro.*       → "kokoro"            (OpenAI-compatible self-hosted endpoint)
//	tts.local.kokoro*                   → "kokoro_local"      (ONNX in-process)
//	tts.local.supertonic*              → "supertonic_local"  (ONNX in-process, multilingual)
//	tts.local.chatterbox*              → "chatterbox_local"  (ONNX in-process, voice-clone)
//	tts.local.piper / tts.local.piper-* → "piper"             (Piper subprocess)
//	tts.local.sherpa-piper              → "sherpa_piper"      (bundled Piper voices via sherpa-onnx)
func PreferredProvider(profileID string) string {
	id := strings.TrimSpace(profileID)
	if id == "" {
		return ""
	}
	switch {
	case strings.HasPrefix(id, "tts.openai."):
		return "openai"
	case strings.HasPrefix(id, "tts.google.gemini-"):
		return "gemini"
	case strings.HasPrefix(id, "tts.google."):
		return "google"
	case strings.HasPrefix(id, "tts.deepgram."):
		return "deepgram"
	case strings.HasPrefix(id, "tts.huggingface."):
		return "huggingface"
	case strings.HasPrefix(id, "tts.foundry."):
		return "foundry"
	case strings.HasPrefix(id, "tts.xai."):
		return "xai"
	case strings.HasPrefix(id, "tts.mistral."):
		return "mistral"
	case strings.HasPrefix(id, "tts.openedai."), strings.HasPrefix(id, "tts.kokoro."):
		return "kokoro"
	case strings.HasPrefix(id, "tts.local.kokoro"):
		return "kokoro_local"
	case strings.HasPrefix(id, "tts.local.supertonic"):
		return "supertonic_local"
	case strings.HasPrefix(id, "tts.local.chatterbox"):
		return "chatterbox_local"
	case id == "tts.local.piper", strings.HasPrefix(id, "tts.local.piper-"):
		return "piper"
	case id == "tts.local.sherpa-piper":
		return "sherpa_piper"
	default:
		return ""
	}
}
