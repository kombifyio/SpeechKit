package deepgram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/coder/websocket"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/auravoice"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
)

// VoiceMasculine reports whether a Deepgram voice id names an Aura-2 voice
// that Deepgram's catalog expresses as masculine. A host uses it to give a
// session on another provider a voice of the same gender.
func VoiceMasculine(model string) bool {
	return auravoice.IsMasculine(model)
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
	language := auravoice.Language(locale)
	pair, ok := auravoice.ForLanguage(language)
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
	voice := pair.Feminine
	if VoiceMasculine(sessionVoice) {
		voice = pair.Masculine
	}
	speak := any(map[string]any{"provider": map[string]any{"type": "deepgram", "model": voice}})
	// Only a single Aura voice comes back as it was: UpdateSpeak is documented for one
	// provider object, not for the Flux fallback array.
	if sessionSpeak != nil && auravoice.LanguageOf(sessionVoice) == language && !deepgramModelUsesFlux(sessionVoice) {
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
