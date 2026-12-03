package deepgram

import (
	"math"
	"strings"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
)

// buildSettings assembles the Voice Agent Settings message: audio formats plus
// the listen/think/speak providers, the system prompt, and any tool functions.
// It is pure (no I/O) so the listen/think/speak wiring can be unit-tested.
func (p *Provider) buildSettings(cfg live.LiveConfig) map[string]any {
	resolved := live.ResolveLiveOptions("deepgram", deepgramVoiceAgentProfileID, cfg, nil, nil)
	think := p.buildThink(cfg)

	listenModel := dgFirst(p.ListenModel, deepgramListenModelDefault)
	listenProvider := map[string]any{
		"type":  "deepgram",
		"model": listenModel,
	}
	// VocabularyHint boosts recognition of domain terms — Nova-3 exposes this
	// as keyterms on the listen provider.
	// Capped like Listen: past 500 tokens Deepgram refuses the whole session.
	if keyterms := provideropts.CapKeyterms(resolved.Keyterms, provideropts.DeepgramKeytermLimits); len(keyterms) > 0 {
		listenProvider["keyterms"] = keyterms
	}
	hints := deepgramListenLanguageHints(resolved.LanguageHints, resolved.Locale, listenModel)
	// Only multilingual Flux accepts listen language_hints. Keep the resolved
	// hints for the independent speak-language guard even on other listen legs.
	if len(hints) > 0 && strings.EqualFold(strings.TrimSpace(listenModel), "flux-general-multi") {
		listenProvider["language_hints"] = hints
	}
	if deepgramModelUsesFlux(listenModel) {
		// Flux runs on the Voice Agent API's v2 listen leg; the version field is
		// required for it and invalid for the Nova (v1) models. Turn detection is
		// model-integrated, so the thresholds only exist on this path.
		listenProvider["version"] = "v2"
		if v, ok := dgClamp(p.EOTThreshold, deepgramEOTThresholdMin, deepgramEOTThresholdMax); ok {
			listenProvider["eot_threshold"] = v
		}
		if v, ok := dgClamp(p.EagerEOTThreshold, deepgramEagerEOTThresholdMin, deepgramEagerEOTThresholdMax); ok {
			listenProvider["eager_eot_threshold"] = v
		}
		if v, ok := dgClamp(float64(p.EOTTimeoutMs), deepgramEOTTimeoutMinMs, deepgramEOTTimeoutMaxMs); ok {
			listenProvider["eot_timeout_ms"] = int(v)
		}
	}

	agent := map[string]any{
		"listen": map[string]any{"provider": listenProvider},
		"think":  think,
		"speak":  p.buildSpeak(resolved.Locale, resolved.Voice, hints),
	}
	if lang := deepgramAgentLanguage(resolved.Locale); lang != "" && !deepgramModelUsesFlux(listenModel) {
		agent["language"] = lang
	}

	return map[string]any{
		"type": "Settings",
		"audio": map[string]any{
			"input": map[string]any{
				"encoding":    "linear16",
				"sample_rate": deepgramAgentInputSampleRate,
			},
			"output": map[string]any{
				"encoding":    "linear16",
				"sample_rate": deepgramAgentOutputSampleRate,
				"container":   "none",
			},
		},
		"agent": agent,
	}
}

// thinkModel is the Deepgram think provider type and model id of a session.
type thinkModel struct{ provider, model string }

// ErrThinkNotConfigured is returned by Connect when the provider has neither
// an explicit think model nor a think endpoint. The package holds no default
// model: a hosted deployment resolves thinking per turn through the person's
// mode behind a think endpoint, a standalone one names its own model or
// endpoint.
var ErrThinkNotConfigured error = thinkNotConfiguredError{}

type thinkNotConfiguredError struct{}

func (thinkNotConfiguredError) Error() string {
	return "think route not configured: set a think model or a think endpoint"
}

// Code is the public wire code of the refusal.
func (thinkNotConfiguredError) Code() string { return "think_not_configured" }

// thinkRoute is this session's think model: the explicit ThinkProvider and
// ThinkModel. A bring-your-own endpoint (the host's own callback or a user's
// LLM) names the model it expects; Deepgram forwards it unchanged.
func (p *Provider) thinkRoute() (thinkModel, error) {
	model := strings.TrimSpace(p.ThinkModel)
	if model == "" {
		return thinkModel{}, ErrThinkNotConfigured
	}
	return thinkModel{provider: dgFirst(p.ThinkProvider, deepgramThinkProviderDefault), model: model}, nil
}

// buildThink assembles agent.think for the session's think route.
func (p *Provider) buildThink(cfg live.LiveConfig) map[string]any {
	resolved := live.ResolveLiveOptions("deepgram", deepgramVoiceAgentProfileID, cfg, nil, nil)
	selected, _ := p.thinkRoute() // Connect refused a session without a route.
	think := map[string]any{
		"provider": map[string]any{
			"type":  selected.provider,
			"model": selected.model,
		},
	}
	if endpoint := p.thinkEndpoint(); endpoint != nil {
		think["endpoint"] = endpoint
	}
	if prompt := live.AppendContextPrompt(composeDeepgramPrompt(cfg), resolved.ContextPrompt); prompt != "" {
		think["prompt"] = prompt
	}
	if funcs := buildDeepgramFunctions(cfg.Tools); len(funcs) > 0 {
		think["functions"] = funcs
	}
	return think
}

// thinkEndpoint returns the agent.think.endpoint block for a bring-your-own
// think LLM, or nil to use Deepgram's managed model. Per the Deepgram Voice
// Agent Settings schema, a BYO credential travels as an Authorization header on
// the endpoint — the provider object itself carries no key.
func (p *Provider) thinkEndpoint() map[string]any {
	url := strings.TrimSpace(p.ThinkEndpointURL)
	if url == "" {
		return nil
	}
	endpoint := map[string]any{"url": url}
	headers := map[string]any{}
	for name, value := range p.ThinkHeaders {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" && name != "authorization" && strings.TrimSpace(value) != "" {
			headers[name] = strings.TrimSpace(value)
		}
	}
	if key := strings.TrimSpace(p.ThinkAPIKey); key != "" {
		headers["authorization"] = "Bearer " + key
	}
	if len(headers) > 0 {
		endpoint["headers"] = headers
	}
	return endpoint
}

// buildSpeak assembles agent.speak. An Aura voice stays a single provider
// object; a Flux TTS voice travels on the v2 leg and is emitted as the array
// form, with the locale's Aura-2 voice as the second entry so Deepgram falls
// back if the Flux leg is unavailable. Speak is always sent explicitly —
// omitting it makes Deepgram default to Flux TTS server-side, which would
// silently break non-English sessions.
func (p *Provider) buildSpeak(locale, voice string, hints []string) any {
	speakModel := p.resolveSpeakModel(locale, voice, hints)
	aura := map[string]any{
		"provider": map[string]any{"type": "deepgram", "model": deepgramAuraModelForLocale(locale)},
	}
	if !deepgramModelUsesFlux(speakModel) {
		return map[string]any{
			"provider": map[string]any{"type": "deepgram", "model": speakModel},
		}
	}
	flux := map[string]any{"type": "deepgram", "version": "v2", "model": speakModel}
	if speed := deepgramFluxSpeakSpeed(p.SpeakSpeed); speed > 0 {
		flux["speed"] = speed
	}
	if expressivity := deepgramFluxSpeakExpressivity(p.SpeakExpressivity); expressivity != 0 {
		flux["expressivity"] = expressivity
	}
	return []any{map[string]any{"provider": flux}, aura}
}

// resolveSpeakModel picks the Deepgram voice for a session. An explicit voice
// wins over the configured SpeakModel, which wins over the locale default.
// Either one is honoured only when it speaks the session's language: a voice
// whose language differs from the locale (for example a persona's English
// default in a German session) yields the locale's native Aura-2 voice, so
// German text is never read with an English voice. A locale without a native
// catalogued voice keeps the selected one.
//
// Flux TTS voices are English-only, while a Flux listen session can code-switch
// mid-call, so a Flux voice is honoured only when the session is English-pinned:
// an English (or unset) locale and no non-English language hint. Anything else
// falls back to the Aura-2 voice for the locale. Deepgram's speak fallback array
// cannot cover this — it fires on provider failure, not on a successful
// synthesis in the wrong language.
func (p *Provider) resolveSpeakModel(locale, voice string, hints []string) string {
	selected := ""
	if v := strings.TrimSpace(voice); deepgramIsSpeakVoice(v) {
		selected = v
	} else if p.SpeakModel != "" {
		selected = strings.TrimSpace(p.SpeakModel)
	}
	if selected == "" {
		return deepgramAuraModelForLocale(locale)
	}
	if deepgramModelUsesFlux(selected) && !deepgramSessionIsEnglishPinned(locale, hints) {
		fallback := deepgramAuraModelForLocale(locale)
		p.log().Warn("deepgram agent: Flux TTS is English-only; using Aura-2 for this session",
			"requested_voice", selected, "locale", locale, "language_hints", hints, "speak_model", fallback)
		return fallback
	}
	language := deepgramLocaleLanguage(locale)
	if voiceLanguage := deepgramVoiceLanguage(selected); language != "" && voiceLanguage != "" && voiceLanguage != language {
		if native, ok := deepgramAuraNativeVoices[language]; ok {
			p.log().Info("deepgram agent: voice language differs from the session locale; using the locale's native voice",
				"requested_voice", selected, "locale", locale, "speak_model", native)
			return native
		}
	}
	return selected
}

// deepgramAuraNativeVoices are the catalogued Aura-2 default voices per
// language (pkg/speechkit/catalog profiles_tts.go, tts.deepgram.aura-2).
var deepgramAuraNativeVoices = map[string]string{
	"en": deepgramSpeakModelDefaultEN,
	"de": deepgramSpeakModelDefaultDE,
}

// deepgramLocaleLanguage is the primary language subtag of a BCP-47 locale, or
// "" when the locale is empty or multilingual ("auto", "multi").
func deepgramLocaleLanguage(locale string) string {
	value := strings.ToLower(strings.TrimSpace(locale))
	if idx := strings.IndexAny(value, "-_"); idx > 0 {
		value = value[:idx]
	}
	if value == "auto" || value == "multi" {
		return ""
	}
	return value
}

// deepgramVoiceLanguage is the language suffix of a Deepgram TTS model id
// ("aura-2-thalia-en" -> "en", "flux-kit-en" -> "en"), or "" when the id
// carries none.
func deepgramVoiceLanguage(model string) string {
	value := strings.ToLower(strings.TrimSpace(model))
	idx := strings.LastIndex(value, "-")
	if idx < 0 || len(value)-idx-1 != 2 {
		return ""
	}
	return value[idx+1:]
}

// deepgramIsSpeakVoice reports whether a configured voice names a Deepgram TTS
// model (Aura or Flux) rather than another provider's voice id.
func deepgramIsSpeakVoice(voice string) bool {
	lower := strings.ToLower(strings.TrimSpace(voice))
	return strings.HasPrefix(lower, "aura") || strings.HasPrefix(lower, "flux")
}

func deepgramAuraModelForLocale(locale string) string {
	if native, ok := deepgramAuraNativeVoices[deepgramLocaleLanguage(locale)]; ok {
		return native
	}
	return deepgramSpeakModelDefaultEN
}

// deepgramSessionIsEnglishPinned reports whether every language the session can
// produce is English. An empty locale and empty hints count as pinned: that is
// the framework's English default, not an unknown language.
func deepgramSessionIsEnglishPinned(locale string, hints []string) bool {
	isEnglish := func(value string) bool {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" {
			return true
		}
		if value == "auto" || value == "multi" {
			return false
		}
		if idx := strings.IndexAny(value, "-_"); idx > 0 {
			value = value[:idx]
		}
		return value == "en"
	}
	if !isEnglish(locale) {
		return false
	}
	for _, hint := range hints {
		if !isEnglish(hint) {
			return false
		}
	}
	return true
}

// deepgramFluxSpeakSpeed snaps a configured speed onto the steps Flux TTS
// accepts (0.5–1.5 in 0.05 increments since September 2026). Out-of-range
// values clamp to the nearest bound; 0 means "unset" and returns 0 so the
// field is omitted.
func deepgramFluxSpeakSpeed(speed float64) float64 {
	if speed <= 0 {
		return 0
	}
	speed = math.Min(math.Max(speed, 0.5), 1.5)
	return math.Round(speed*20) / 20
}

// deepgramFluxSpeakExpressivity clamps expressivity into the -2..2 range Flux
// TTS accepts; Deepgram fails the connection on any other value.
func deepgramFluxSpeakExpressivity(expressivity int) int {
	return min(max(expressivity, -2), 2)
}

// dgClamp reports whether an optional numeric tuning value was set (> 0) and
// returns it clamped into the provider's accepted range.
func dgClamp(value, lower, upper float64) (float64, bool) {
	if value <= 0 {
		return 0, false
	}
	if value < lower {
		return lower, true
	}
	if value > upper {
		return upper, true
	}
	return value, true
}

// composeDeepgramPrompt merges the framework + refinement prompts into the
// single system prompt Deepgram's think leg accepts (agent.think.prompt).
func composeDeepgramPrompt(cfg live.LiveConfig) string {
	prompt := strings.TrimSpace(cfg.FrameworkPrompt)
	if refinement := strings.TrimSpace(cfg.RefinementPrompt); refinement != "" {
		if prompt == "" {
			prompt = refinement
		} else {
			prompt = prompt + "\n\n" + refinement
		}
	}
	return prompt
}

// deepgramAgentLanguage reduces a SpeechKit locale ("de-DE", "en-US") to the
// two-letter language code Deepgram's agent.language expects. "auto"/empty
// returns "" so the field is omitted.
func deepgramAgentLanguage(locale string) string {
	locale = strings.ToLower(strings.TrimSpace(locale))
	// "multi" is the automatic multilingual selection, not a language Deepgram accepts.
	if locale == "" || locale == "auto" || locale == "multi" {
		return ""
	}
	if idx := strings.IndexAny(locale, "-_"); idx > 0 {
		return locale[:idx]
	}
	return locale
}

// deepgramModelUsesFlux reports whether a listen or speak model names a Flux
// model ("flux-general-multi", "flux-kit-en", …). Both legs move to the
// provider's v2 API when it does.
func deepgramModelUsesFlux(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "flux-")
}

func deepgramListenLanguageHints(hints []string, locale, listenModel string) []string {
	out := make([]string, 0, len(hints)+1)
	seen := map[string]struct{}{}
	add := func(value string) {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" || value == "auto" {
			return
		}
		if idx := strings.IndexAny(value, "-_"); idx > 0 {
			value = value[:idx]
		}
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	for _, hint := range hints {
		add(hint)
	}
	if deepgramModelUsesFlux(listenModel) {
		add(locale)
	}
	return out
}

// buildDeepgramFunctions translates kernel ToolDefinitions into the
// agent.think.functions array. Deepgram treats a function without an endpoint
// object as client-side and rejects an explicit client_side key in Settings
// with UNPARSABLE_CLIENT_MESSAGE (client_side only appears on incoming
// FunctionCallRequest frames).
func buildDeepgramFunctions(defs []live.ToolDefinition) []map[string]any {
	if len(defs) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(defs))
	for _, def := range defs {
		entry := map[string]any{
			"name":        def.Name,
			"description": def.Description,
		}
		if def.Behavior == live.ToolBehaviorBlocking {
			entry["defer_until_eot"] = true
		}
		if def.ParametersJSONSchema != nil {
			entry["parameters"] = def.ParametersJSONSchema
		}
		out = append(out, entry)
	}
	return out
}

func dgFirst(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
