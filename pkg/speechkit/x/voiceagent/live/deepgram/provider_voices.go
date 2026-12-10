package deepgram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/coder/websocket"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
)

// deepgramVoicePair is a feminine and a masculine Aura-2 voice of one language.
type deepgramVoicePair struct{ feminine, masculine string }

// deepgramAuraVoices are the Aura-2 voices of every language Deepgram's speak
// leg covers (developers.deepgram.com/docs/tts-models). The feminine voice is
// the language's default; the masculine one keeps a masculine voice masculine
// when the session's language changes.
var deepgramAuraVoices = map[string]deepgramVoicePair{
	"en": {feminine: deepgramSpeakModelDefaultEN, masculine: "aura-2-apollo-en"},
	"de": {feminine: deepgramSpeakModelDefaultDE, masculine: "aura-2-julius-de"},
	"es": {feminine: "aura-2-celeste-es", masculine: "aura-2-nestor-es"},
	"fr": {feminine: "aura-2-agathe-fr", masculine: "aura-2-hector-fr"},
	"it": {feminine: "aura-2-livia-it", masculine: "aura-2-dionisio-it"},
	"ja": {feminine: "aura-2-izanami-ja", masculine: "aura-2-fujin-ja"},
	"nl": {feminine: "aura-2-rhea-nl", masculine: "aura-2-sander-nl"},
}

// deepgramMasculineVoices are the Aura-2 voices Deepgram's catalog expresses
// as masculine, without the "aura-2-" prefix. Every other voice counts as
// feminine, the gender of the language defaults.
var deepgramMasculineVoices = map[string]bool{
	"apollo-en": true, "arcas-en": true, "aries-en": true, "atlas-en": true, "draco-en": true, "hermes-en": true,
	"hyperion-en": true, "jupiter-en": true, "mars-en": true, "neptune-en": true, "odysseus-en": true, "orion-en": true,
	"orpheus-en": true, "pluto-en": true, "saturn-en": true, "zeus-en": true,
	"sirio-es": true, "nestor-es": true, "alvaro-es": true, "aquila-es": true, "javier-es": true, "luciano-es": true, "valerio-es": true,
	"julius-de": true, "fabian-de": true,
	"hector-fr": true,
	"sander-nl": true, "lars-nl": true, "roman-nl": true,
	"elio-it": true, "flavio-it": true, "cesare-it": true, "dionisio-it": true,
	"fujin-ja": true, "ebisu-ja": true,
}

// VoiceMasculine reports whether a Deepgram voice id names an Aura-2 voice
// that Deepgram's catalog expresses as masculine. A host uses it to give a
// session on another provider a voice of the same gender.
func VoiceMasculine(model string) bool {
	return deepgramMasculineVoices[strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "aura-2-")]
}

// ErrSpeakLanguageUnsupported is returned by [Provider.UpdateSpeakLanguage]
// when Deepgram has no voice for the requested language.
var ErrSpeakLanguageUnsupported = errors.New("deepgram agent: no voice speaks this language")

// UpdateSpeakLanguage moves the session's voice to a voice of another
// language without a reconnect (Deepgram UpdateSpeak), so an answer the user
// asked for in another language is not read by a voice of the old one. The
// new voice keeps the gender of the session's voice, and the session's own
// Aura voice comes back for its own language. It returns the voice now speaking;
// Deepgram applies it to the speech it synthesises next.
func (p *Provider) UpdateSpeakLanguage(ctx context.Context, locale string) (string, error) {
	language := deepgramLocaleLanguage(locale)
	pair, ok := deepgramAuraVoices[language]
	if !ok {
		return "", ErrSpeakLanguageUnsupported
	}
	conn := p.snapshotConn()
	if conn == nil {
		return "", fmt.Errorf("deepgram agent: %w", live.ErrNotConnected)
	}
	p.mu.RLock()
	sessionSpeak := p.sessionSpeak
	p.mu.RUnlock()
	sessionVoice := deepgramSpeakModelOf(sessionSpeak)
	voice := pair.feminine
	if VoiceMasculine(sessionVoice) {
		voice = pair.masculine
	}
	speak := any(map[string]any{"provider": map[string]any{"type": "deepgram", "model": voice}})
	// Only a single Aura voice comes back as it was: UpdateSpeak is documented for one
	// provider object, not for the Flux fallback array.
	if sessionSpeak != nil && deepgramVoiceLanguage(sessionVoice) == language && !deepgramModelUsesFlux(sessionVoice) {
		voice, speak = sessionVoice, sessionSpeak
	}
	body, err := json.Marshal(map[string]any{"type": "UpdateSpeak", "speak": speak})
	if err != nil {
		return "", fmt.Errorf("deepgram agent: marshal UpdateSpeak: %w", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, body); err != nil {
		return "", fmt.Errorf("deepgram agent: UpdateSpeak: %w", err)
	}
	return voice, nil
}

// AppendPrompt adds text to the agent's system prompt without a reconnect:
// Deepgram's UpdatePrompt adds to the current prompt and never replaces it.
func (p *Provider) AppendPrompt(ctx context.Context, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	conn := p.snapshotConn()
	if conn == nil {
		return fmt.Errorf("deepgram agent: %w", live.ErrNotConnected)
	}
	body, err := json.Marshal(map[string]any{"type": "UpdatePrompt", "prompt": text})
	if err != nil {
		return fmt.Errorf("deepgram agent: marshal UpdatePrompt: %w", err)
	}
	return conn.Write(ctx, websocket.MessageText, body)
}

// deepgramSpeakModelOf is the voice of an agent.speak value: the model of a
// single provider object, or of the first (primary) entry of the array form.
func deepgramSpeakModelOf(speak any) string {
	if list, ok := speak.([]any); ok {
		if len(list) == 0 {
			return ""
		}
		speak = list[0]
	}
	entry, _ := speak.(map[string]any)
	provider, _ := entry["provider"].(map[string]any)
	model, _ := provider["model"].(string)
	return model
}
