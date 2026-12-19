package tts

import "strings"

// EnabledProviders carries the per-provider options a host has already resolved
// from its own config (env secrets, model/voice defaults). Nil fields are
// skipped. It lets the Device- and Server-Targets share one router-assembly
// path (BuildRouter) while each keeps its own config-resolution specifics.
type EnabledProviders struct {
	OpenAI *OpenAIOpts
	Google *GoogleOpts
	// Gemini registers Gemini API speech (Gemini 3.8 TTS) as the "gemini"
	// provider; hosts enable it instead of Google on the same Gemini key.
	Gemini      *GeminiOpts
	Deepgram    *DeepgramOpts
	HuggingFace *HuggingFaceOpts
	Foundry     *FoundryOpts
	// XAI registers xAI Grok Voice speech as the opt-in "xai" provider; a host
	// sets it only for a user who explicitly selected xAI speech output with
	// their own XAI_API_KEY. It is never a default: BuildRouter registers it
	// after every other provider, so only an explicit PreferredProfileID moves
	// it ahead of them.
	XAI *XAIOpts
	// Mistral registers Mistral AI Voxtral speech (EU endpoint by default).
	Mistral *MistralOpts
	// FoundrySpeech routes Foundry speech output to the resource's Azure
	// Speech surface (MAI-Voice) instead of the OpenAI-compatible route. Both
	// adapters report the shared "foundry" provider id, so a host enables one
	// of Foundry / FoundrySpeech, not both.
	FoundrySpeech *AzureSpeechOpts
	Piper         *PiperOpts
	// SherpaPiper registers the bundled on-device Piper voices (German and
	// English) that run through the speechkit-tts-sherpa sidecar. A fresh
	// install enables it with no key.
	SherpaPiper *SherpaPiperOpts
	// SelfHostedOpenAI registers an operator-run OpenAI-compatible TTS server
	// (Kokoro-FastAPI, Speaches) as the "kokoro" Local Provider.
	SelfHostedOpenAI *SelfHostedOpenAIOpts
	// PreferredProfileID optionally pins the provider matching this
	// model_selection profile to the front of the strategy order.
	PreferredProfileID string
}

// BuildRouter is the single source of truth for assembling a TTS router from a
// set of enabled providers: it constructs each enabled provider in a stable
// order, applies optional model_selection pinning, and returns the router plus
// human-readable notes. ok is false (router nil) when nothing is enabled.
func BuildRouter(strategy Strategy, enabled EnabledProviders) (router *Router, ok bool, notes []string) {
	var providers []Provider

	if enabled.OpenAI != nil {
		providers = append(providers, NewOpenAI(*enabled.OpenAI))
		notes = append(notes, "TTS: OpenAI registered (voice="+enabled.OpenAI.Voice+")")
	}
	if enabled.Google != nil {
		providers = append(providers, NewGoogle(*enabled.Google))
		notes = append(notes, "TTS: Google registered (voice="+enabled.Google.Voice+")")
	}
	if enabled.Gemini != nil {
		providers = append(providers, NewGemini(*enabled.Gemini))
		notes = append(notes, "TTS: Gemini registered (model="+enabled.Gemini.Model+")")
	}
	if enabled.Deepgram != nil {
		providers = append(providers, NewDeepgram(*enabled.Deepgram))
		notes = append(notes, "TTS: Deepgram Aura registered (model="+enabled.Deepgram.Model+")")
	}
	if enabled.HuggingFace != nil {
		providers = append(providers, NewHuggingFace(*enabled.HuggingFace))
		notes = append(notes, "TTS: HuggingFace registered")
	}
	if enabled.Mistral != nil {
		providers = append(providers, NewMistral(*enabled.Mistral))
		notes = append(notes, "TTS: Mistral Voxtral registered (voice="+enabled.Mistral.Voice+")")
	}
	if enabled.Foundry != nil {
		if strings.TrimSpace(enabled.Foundry.BaseURL) != "" {
			providers = append(providers, NewFoundry(*enabled.Foundry))
			notes = append(notes, "TTS: Microsoft Foundry registered (deployment="+enabled.Foundry.Model+", voice="+enabled.Foundry.Voice+")")
		} else {
			notes = append(notes, "TTS: Microsoft Foundry skipped (project endpoint missing)")
		}
	}
	if enabled.FoundrySpeech != nil {
		if strings.TrimSpace(enabled.FoundrySpeech.Host) != "" {
			providers = append(providers, NewAzureSpeech(*enabled.FoundrySpeech))
			notes = append(notes, "TTS: Microsoft Foundry registered (Azure Speech voice="+enabled.FoundrySpeech.Voice+")")
		} else {
			notes = append(notes, "TTS: Microsoft Foundry skipped (Speech host missing)")
		}
	}
	if enabled.Piper != nil {
		piper, err := NewPiper(*enabled.Piper)
		if err != nil {
			notes = append(notes, "TTS: Piper init failed: "+err.Error())
		} else {
			providers = append(providers, piper)
			notes = append(notes, "TTS: Piper registered (voice_dir="+strings.TrimSpace(enabled.Piper.VoiceDir)+")")
		}
	}
	if enabled.SherpaPiper != nil {
		local, err := NewSherpaPiper(*enabled.SherpaPiper)
		if err != nil {
			notes = append(notes, "TTS: bundled local voices skipped: "+err.Error())
		} else {
			providers = append(providers, local)
			notes = append(notes, "TTS: bundled local voices registered (sherpa-onnx Piper, de+en)")
		}
	}

	if enabled.SelfHostedOpenAI != nil {
		local, err := NewSelfHostedOpenAI(*enabled.SelfHostedOpenAI)
		if err != nil {
			notes = append(notes, "TTS: self-hosted OpenAI-compatible server skipped: "+err.Error())
		} else {
			providers = append(providers, local)
			notes = append(notes, "TTS: self-hosted OpenAI-compatible server registered (url="+strings.TrimSpace(enabled.SelfHostedOpenAI.BaseURL)+")")
		}
	}
	// xAI is opt-in and registers last, behind every local engine: only a
	// host-resolved explicit selection sets it, and a pinned profile moves it
	// to the front below.
	if enabled.XAI != nil {
		providers = append(providers, NewXAI(*enabled.XAI))
		notes = append(notes, "TTS: xAI Grok Voice registered (voice="+enabled.XAI.Voice+")")
	}

	if len(providers) == 0 {
		return nil, false, notes
	}

	if profileID := strings.TrimSpace(enabled.PreferredProfileID); profileID != "" {
		if preferred := PreferredProviderForProfileID(profileID); preferred != "" {
			ordered := OrderByPreferredProvider(providers, preferred)
			if len(ordered) > 0 && ordered[0].Name() == preferred {
				notes = append(notes, "TTS: model_selection profile "+profileID+" pinned provider "+preferred+" first")
			} else {
				notes = append(notes, "TTS: model_selection profile "+profileID+" requested provider "+preferred+" but it is not configured; using strategy order")
			}
			providers = ordered
		}
	}

	return NewRouter(strategy, providers...), true, notes
}
