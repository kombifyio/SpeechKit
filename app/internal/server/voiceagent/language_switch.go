//go:build linux

package voiceagent

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/live/deepgram"
)

// replyLanguageTool switches the language a session answers in together with
// its voice. A Deepgram Aura voice speaks one language, so an answer the user
// explicitly asked for in English was read by the session's German voice; the
// model calls this tool first and the provider moves to a voice of that
// language (LiveSpeakLanguageSwitcher). Providers whose voices speak every
// language (Gemini Live, GPT-Live) need no tool and are offered none.
const replyLanguageTool = "set_reply_language"

// replyLanguageSwitchRule tells the model when to call replyLanguageTool.
const replyLanguageSwitchRule = " When the user explicitly asks you to answer in another language, or to switch back, first call " +
	replyLanguageTool + " with that language, then answer in it."

func replyLanguageToolDefinition(behavior string) ToolDefinitionFrame {
	return ToolDefinitionFrame{
		Name: replyLanguageTool,
		Description: "Switch the language you answer in, and your voice with it. Call it only when the user explicitly asks you " +
			"to answer in another language or to switch back, then answer in that language.",
		ParametersJSONSchema: map[string]any{"type": "object", "properties": map[string]any{
			"language": map[string]any{"type": "string", "description": "Language code of the requested language, for example en, de, es or fr."},
		}, "required": []string{"language"}},
		Behavior: behavior,
	}
}

// replyLanguageSwitchedRule is added to the session's instructions after a
// switch: the earlier session language rule no longer applies.
func replyLanguageSwitchedRule(locale string) string {
	name := languageName(locale)
	return "Language switch: the user asked for answers in " + name + ". From now on the session language is " + name +
		", the language your voice now speaks. Always answer in " + name +
		" until the user explicitly asks for another language; this replaces the earlier session language."
}

// speakLanguageSwitcher returns the session provider's language switcher,
// looking through the registered native wrapper of a mode session.
func speakLanguageSwitcher(provider LiveProviderAdapter) (LiveSpeakLanguageSwitcher, bool) {
	if native, ok := provider.(*registeredNativeProvider); ok {
		provider = native.LiveProviderAdapter
	}
	switcher, ok := provider.(LiveSpeakLanguageSwitcher)
	return switcher, ok
}

// switchReplyLanguage executes one replyLanguageTool call and returns the tool
// result for the model.
func switchReplyLanguage(ctx context.Context, switcher LiveSpeakLanguageSwitcher, sessionID string, args map[string]any) map[string]any {
	raw, _ := args["language"].(string)
	locale := strings.TrimSpace(raw)
	if !validLocaleTag(locale) {
		return map[string]any{"error": map[string]any{
			"code":    "language_invalid",
			"message": "Name the requested language as a language code such as en or de.",
		}}
	}
	name := languageName(locale)
	voice, err := switcher.SwitchSpeakLanguage(ctx, locale, replyLanguageSwitchedRule(locale))
	switch {
	case errors.Is(err, ErrSpeakLanguageUnsupported):
		slog.Info("voiceagent: reply language unsupported", "session_id", sessionID, "language", locale)
		return map[string]any{"status": "unsupported", "language": locale,
			"message": "No voice of this session speaks " + name + ". Say so briefly in the current language and keep answering in it."}
	case err != nil:
		slog.Warn("voiceagent: reply language switch failed", "session_id", sessionID, "language", locale, "err", err)
		return map[string]any{"error": map[string]any{
			"code":    "language_switch_failed",
			"message": "The voice could not be switched. Say so briefly in the current language and keep answering in it.",
		}}
	}
	slog.Info("voiceagent: reply language switched", "session_id", sessionID, "language", locale, "voice", voice)
	return map[string]any{"status": "switched", "language": locale,
		"message": "Your voice now speaks " + name + ". Answer in " + name + " from now on, until the user explicitly asks for another language."}
}

// geminiVoiceForAura gives a Gemini Live session the prebuilt voice of the
// same gender as the Aura voice a Box names for its locale: Charon for a
// masculine Aura voice, Kore otherwise (the catalog's Google voice pair).
// Gemini's native-audio voices speak every language, so the voice also fits
// an answer the user asks for in another language.
func geminiVoiceForAura(voice string) string {
	if deepgram.VoiceMasculine(voice) {
		return "Charon"
	}
	return "Kore"
}

// sanitizeProviderVoice prevents Deepgram Aura voice IDs (from a Box start
// frame or a default persona) from reaching realtime providers that reject
// unknown voice names.
func sanitizeProviderVoice(provider, voice string) string {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(voice)), "aura-") {
		return voice
	}
	switch normalizeProviderName(provider) {
	case "gemini":
		return geminiVoiceForAura(voice)
	case "openai", "gpt-live", "foundry-gpt-live", "xai", "assemblyai":
		return ""
	default:
		return voice
	}
}
