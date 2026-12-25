//go:build linux

package voiceagent

import (
	"strings"
	"time"
	_ "time/tzdata" // The server image may carry no zoneinfo; session clocks must still resolve.
)

const defaultSessionTimezone = "Europe/Berlin"

// sessionTimezone resolves the client's IANA zone, falling back to the
// product default when it is absent or unknown.
func sessionTimezone(name string) *time.Location {
	if name = strings.TrimSpace(name); name != "" && len(name) <= 64 {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc
		}
	}
	loc, err := time.LoadLocation(defaultSessionTimezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// spokenLengthRule keeps a spoken answer short enough to listen to: a voice
// reply cannot be skimmed, and a device without echo cancellation cannot be
// interrupted by speaking.
const spokenLengthRule = " Keep every spoken answer short: one to three sentences unless the user asks for detail. " +
	"Say the most important part instead of reading out long lists or explanations. Carry out a clear request at once and confirm it in a few words. " +
	"Ask a question only when you cannot answer or act without it, never to offer more help. " +
	"When the user thanks you, says no or says that they are done, answer with two or three words at most and ask nothing."

// replyLanguageRule names the language every reply is in: the session
// language, which is also the language of the session's voice. Without it a
// request that is only a name or an English word gets an English answer,
// read out by a voice for another language. The user can still ask for
// another language.
func replyLanguageRule(locale string) string {
	locale = strings.TrimSpace(locale)
	if !validLocaleTag(locale) {
		return " Always reply in the language the user speaks."
	}
	name := languageName(locale)
	return " The session language is " + name + ", the language your voice speaks. Always answer in " + name +
		", also when the user says only a name, a product name or a few words in another language. " +
		"Answer in another language only when the user explicitly asks you to."
}

// validLocaleTag reports whether a trimmed locale is a short tag of letters,
// digits, hyphens and underscores, safe to name in a prompt or a log.
func validLocaleTag(locale string) bool {
	return locale != "" && len(locale) <= 35 && strings.Trim(locale, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") == ""
}

// languageName names a valid locale for a prompt: "German (de-DE)", or the
// tag itself for a language without a name here.
func languageName(locale string) string {
	base, _, _ := strings.Cut(strings.ReplaceAll(locale, "_", "-"), "-")
	if n, ok := languageNames[strings.ToLower(base)]; ok {
		return n + " (" + locale + ")"
	}
	return locale
}

// languageNames covers the release catalogs and the other common speech
// languages; any other tag is named as it is.
var languageNames = map[string]string{
	"ar": "Arabic", "cs": "Czech", "da": "Danish", "de": "German", "el": "Greek", "en": "English",
	"es": "Spanish", "fi": "Finnish", "fr": "French", "hi": "Hindi", "hu": "Hungarian", "it": "Italian",
	"ja": "Japanese", "ko": "Korean", "nb": "Norwegian", "nl": "Dutch", "no": "Norwegian", "pl": "Polish",
	"pt": "Portuguese", "ro": "Romanian", "ru": "Russian", "sv": "Swedish", "tr": "Turkish", "uk": "Ukrainian",
	"zh": "Chinese",
}

// sessionClock tells a voice model the user's local date and time when the
// session starts; a realtime model has no clock of its own.
func sessionClock(now time.Time, timezone string) string {
	loc := sessionTimezone(timezone)
	return "Date and time at the start of this session: " + now.In(loc).Format("Monday, 2 January 2006, 15:04") +
		" (" + loc.String() + "). Use it for questions about the time, date or day."
}

// appendSessionContext adds what a server-prompted session cannot know on
// its own: the current local date and time, and, when the session has no
// tools, that it must not announce checks or actions it cannot perform.
// Sessions that bring their own agent prompt (registered agents, own
// endpoints, providers running their own tools) are left untouched.
func appendSessionContext(prompt string, now time.Time, timezone, locale string, hasTools bool) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(prompt))
	if b.Len() > 0 {
		b.WriteString("\n\n")
	}
	b.WriteString(sessionClock(now, timezone))
	b.WriteString(replyLanguageRule(locale))
	b.WriteString(spokenLengthRule)
	if !hasTools {
		b.WriteString("\nYou have no tools in this conversation: you cannot look anything up, check devices or take actions. " +
			"Never say that you will check, look up, do or come back to something. Answer directly from your own knowledge, " +
			"or say briefly and honestly that you cannot do that yet. End with a short question only when you need the user's answer or can " +
			"offer a concrete next step; never add a generic closer such as asking whether you can help with anything else.")
	}
	return b.String()
}
