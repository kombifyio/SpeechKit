// Package auravoice is the one table of Deepgram Aura-2 voices: which voice
// speaks which language. Speech output and the Voice Agent both read it.
package auravoice

import "strings"

// Pair is a feminine and a masculine Aura-2 voice of one language.
type Pair struct{ Feminine, Masculine string }

// voices are the Aura-2 voices of every language Deepgram's speak leg covers
// (developers.deepgram.com/docs/tts-models). The feminine voice is the
// language's default; the masculine one keeps a masculine voice masculine when
// the language changes.
var voices = map[string]Pair{
	"en": {Feminine: "aura-2-thalia-en", Masculine: "aura-2-apollo-en"},
	"de": {Feminine: "aura-2-viktoria-de", Masculine: "aura-2-julius-de"},
	"es": {Feminine: "aura-2-celeste-es", Masculine: "aura-2-nestor-es"},
	"fr": {Feminine: "aura-2-agathe-fr", Masculine: "aura-2-hector-fr"},
	"it": {Feminine: "aura-2-livia-it", Masculine: "aura-2-dionisio-it"},
	"ja": {Feminine: "aura-2-izanami-ja", Masculine: "aura-2-fujin-ja"},
	"nl": {Feminine: "aura-2-rhea-nl", Masculine: "aura-2-sander-nl"},
}

// masculine are the Aura-2 voices Deepgram's catalog expresses as masculine,
// without the "aura-2-" prefix. Every other voice counts as feminine, the
// gender of the language defaults.
var masculine = map[string]bool{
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

// IsMasculine reports whether a Deepgram voice id names an Aura-2 voice that
// Deepgram's catalog expresses as masculine.
func IsMasculine(model string) bool {
	return masculine[strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "aura-2-")]
}

// ForLanguage returns the voices of a primary language subtag such as "de".
// ok is false when Aura-2 has no voice of that language.
func ForLanguage(language string) (pair Pair, ok bool) {
	pair, ok = voices[language]
	return pair, ok
}

// Language is the primary language subtag of a BCP-47 locale, or "" when the
// locale is empty or multilingual ("auto", "multi").
func Language(locale string) string {
	value := strings.ToLower(strings.TrimSpace(locale))
	if idx := strings.IndexAny(value, "-_"); idx > 0 {
		value = value[:idx]
	}
	if value == "auto" || value == "multi" {
		return ""
	}
	return value
}

// LanguageOf is the language suffix of a Deepgram TTS model id
// ("aura-2-thalia-en" -> "en", "flux-kit-en" -> "en"), or "" when the id
// carries none.
func LanguageOf(model string) string {
	value := strings.ToLower(strings.TrimSpace(model))
	idx := strings.LastIndex(value, "-")
	if idx < 0 || len(value)-idx-1 != 2 {
		return ""
	}
	return value[idx+1:]
}

// Speaking returns the voice that reads locale: voice itself where it speaks
// that language or the locale names none, else the language's own voice of the
// same gender. ok is false when no Aura-2 voice speaks the language.
func Speaking(locale, voice string) (model string, ok bool) {
	language := Language(locale)
	if language == "" || LanguageOf(voice) == language {
		return voice, true
	}
	pair, ok := voices[language]
	if !ok {
		return "", false
	}
	if IsMasculine(voice) {
		return pair.Masculine, true
	}
	return pair.Feminine, true
}
