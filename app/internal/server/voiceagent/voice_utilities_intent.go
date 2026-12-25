//go:build linux

package voiceagent

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	publiccascaded "github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/cascaded"
)

// Fast deterministic intent parser and parallel execute-first Assist wrapper
// (D-2026-12-20-02). Runs timers, volume/mute, music/media, and smart-home
// actions without waiting for a slow LLM roundtrip, and parallelizes action
// execution with spoken TTS confirmation.

type utilityIntentKind int

const (
	utilityNone utilityIntentKind = iota
	utilityTimerSet
	utilityTimerList
	utilityTimerCancel
	utilityMedia
)

type utilityIntent struct {
	kind      utilityIntentKind
	duration  time.Duration
	label     string
	cancelAll bool
	action    string
	target    string
	volumePct *int
	german    bool
}

var (
	reTimerDurationDE = regexp.MustCompile(`(?i)\b(\d+|ein(?:e|en|em)?|zwei|drei|vier|fuenf|fünf|sechs|sieben|acht|neun|zehn|fuenfzehn|fünfzehn|zwanzig|dreissig|dreißig)\s*(sekunden?|sek\.?|minuten?|min\.?|stunden?|std\.?)\b`)
	reTimerDurationEN = regexp.MustCompile(`(?i)\b(\d+|a|an|one|two|three|four|five|six|seven|eight|nine|ten|fifteen|twenty|thirty)\s*(seconds?|secs?|minutes?|mins?|hours?|hrs?)\b`)
	reTimerLabelDE    = regexp.MustCompile(`(?i)\b(?:fuer|für|namens)\s+([a-zäöüß0-9][a-zäöüß0-9 -]{0,36})`)
	reTimerLabelEN    = regexp.MustCompile(`(?i)\b(?:for|called|named)\s+([a-z0-9][a-z0-9 -]{0,36})`)
	reVolumePct       = regexp.MustCompile(`(?i)\b(\d{1,3})\s*(?:%|prozent|percent)\b`)
	reMediaTargetDE   = regexp.MustCompile(`(?i)\b(?:im|in\s+der|in\s+dem|in|auf\s+dem|auf\s+der|auf)\s+([a-zäöüß0-9][a-zäöüß0-9 -]{1,36})$`)
	reMediaTargetEN   = regexp.MustCompile(`(?i)\b(?:in\s+the|on\s+the|in|on)\s+([a-z0-9][a-z0-9 -]{1,36})$`)
	reTimerID         = regexp.MustCompile(`(?i)\btmr_[a-f0-9]{4,16}\b`)
)

// utilityOpenEndTokens are words that indicate a spoken command is still in
// progress (prepositions, articles, conjunctions). Early utterance completion
// and deterministic parsing refuse to cut off an utterance ending on one.
var utilityOpenEndTokens = map[string]bool{
	"für": true, "fuer": true, "namens": true, "im": true, "in": true, "ins": true,
	"auf": true, "am": true, "an": true, "mit": true, "von": true, "vom": true,
	"der": true, "die": true, "das": true, "den": true, "dem": true, "des": true,
	"ein": true, "eine": true, "einen": true, "einem": true, "und": true, "oder": true,
	"for": true, "called": true, "named": true, "on": true, "at": true, "to": true,
	"of": true, "the": true, "a": true, "and": true, "or": true, "my": true, "our": true,
}

func tokenizeUtterance(lower string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for _, r := range lower {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func hasToken(tokens []string, needle string) bool {
	for _, t := range tokens {
		if t == needle {
			return true
		}
	}
	return false
}

func hasAnyToken(tokens []string, needles ...string) bool {
	for _, needle := range needles {
		if hasToken(tokens, needle) {
			return true
		}
	}
	return false
}

func hasPhrase(tokens []string, phrase ...string) bool {
	if len(phrase) == 0 || len(tokens) < len(phrase) {
		return false
	}
	for i := 0; i <= len(tokens)-len(phrase); i++ {
		matched := true
		for j := range phrase {
			if tokens[i+j] != phrase[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func endsWithOpenToken(tokens []string) bool {
	if len(tokens) == 0 {
		return true
	}
	return utilityOpenEndTokens[tokens[len(tokens)-1]]
}

func parseSpokenNumber(token string) (int, bool) {
	t := strings.ToLower(strings.TrimSpace(token))
	if n, err := strconv.Atoi(t); err == nil && n > 0 {
		return n, true
	}
	words := map[string]int{
		"ein": 1, "eine": 1, "einen": 1, "einem": 1, "a": 1, "an": 1, "one": 1,
		"zwei": 2, "two": 2, "drei": 3, "three": 3, "vier": 4, "four": 4,
		"fuenf": 5, "fünf": 5, "five": 5, "sechs": 6, "six": 6,
		"sieben": 7, "seven": 7, "acht": 8, "eight": 8, "neun": 9, "nine": 9,
		"zehn": 10, "ten": 10, "fuenfzehn": 15, "fünfzehn": 15, "fifteen": 15,
		"zwanzig": 20, "twenty": 20, "dreissig": 30, "dreißig": 30, "thirty": 30,
	}
	n, ok := words[t]
	return n, ok
}

func parseUtilityIntent(transcript, locale string) (utilityIntent, bool) {
	raw := strings.TrimSpace(transcript)
	if raw == "" || len(raw) > 220 {
		return utilityIntent{}, false
	}
	lower := strings.ToLower(raw)
	tokens := tokenizeUtterance(lower)
	if len(tokens) == 0 || endsWithOpenToken(tokens) {
		return utilityIntent{}, false
	}
	german := strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "de") ||
		strings.ContainsAny(lower, "äöüß") ||
		hasAnyToken(tokens, "stell", "stelle", "musik", "lauter", "leiser", "lautstaerke", "lautstärke", "stumm", "stummschalten", "wecker", "naechstes", "nächstes", "vorheriges", "minuten", "sekunden", "stunden", "abbrechen", "loesche", "lösche", "loeschen", "löschen", "pausiere", "pausieren")

	// Negated utterances ("nicht alle Timer abbrechen", "don't cancel all timers",
	// "do not cancel all timers") must fall through rather than mutating state.
	if isNegatedUtterance(tokens) {
		return utilityIntent{}, false
	}

	// 1. Read-only timer status queries may be phrased as questions
	// ("Wie lange läuft der Timer?", "How long is left on my timer?").
	hasTimerSubject := hasAnyToken(tokens, "timer", "timers", "wecker", "countdown", "alarm", "alarms") || reTimerID.MatchString(raw)
	if hasTimerSubject && (hasPhrase(tokens, "wie", "lange") || hasPhrase(tokens, "how", "long") ||
		hasAnyToken(tokens, "status", "welche", "restzeit", "remaining", "list", "active", "aktive", "laufen", "läuft", "laeuft")) &&
		!hasAnyToken(tokens, "abbrechen", "stopp", "stoppen", "stop", "cancel", "loeschen", "löschen", "loesche", "lösche", "beenden", "delete", "clear") {
		return utilityIntent{kind: utilityTimerList, german: german}, true
	}

	// Informational, how-to, or hypothetical questions ("How do I cancel all timers?",
	// "If I cancel all timers, can I restore them?", "Wie breche ich alle Timer ab?")
	// must never trigger state-mutating actions; let them fall through to the conversational agent.
	if isInformationalQuestion(raw, tokens) {
		return utilityIntent{}, false
	}

	// 2. Timer / Alarm mutating intents
	if hasTimerSubject {
		if hasAnyToken(tokens, "abbrechen", "stopp", "stoppen", "stop", "cancel", "loeschen", "löschen", "loesche", "lösche", "beenden", "aus", "ausschalten", "delete", "clear") {
			cancelAll := hasAnyToken(tokens, "alle", "all", "every", "sämtliche", "saemtliche")
			label := ""
			if !cancelAll {
				label = extractTimerCancelLabel(raw, tokens, german)
			}
			return utilityIntent{kind: utilityTimerCancel, label: label, cancelAll: cancelAll, german: german}, true
		}
		if dur, ok := parseTimerDuration(lower); ok {
			label := extractTimerLabel(raw, german)
			return utilityIntent{kind: utilityTimerSet, duration: dur, label: label, german: german}, true
		}
	}

	target := extractMediaTarget(raw, german)

	// 2. Volume / Mute intents (local device action unless explicit room/player target named)
	if hasAnyToken(tokens, "lautstaerke", "lautstärke", "volume") {
		if m := reVolumePct.FindStringSubmatch(lower); len(m) == 2 {
			if pct, err := strconv.Atoi(m[1]); err == nil && pct >= 0 && pct <= 100 {
				return utilityIntent{kind: utilityMedia, action: "volume_set", target: target, volumePct: &pct, german: german}, true
			}
		}
		if hasAnyToken(tokens, "hoch", "rauf", "lauter", "erhoehen", "erhöhen", "up", "louder", "increase") {
			return utilityIntent{kind: utilityMedia, action: "volume_up", target: target, german: german}, true
		}
		if hasAnyToken(tokens, "runter", "leiser", "senken", "down", "quieter", "lower", "decrease") {
			return utilityIntent{kind: utilityMedia, action: "volume_down", target: target, german: german}, true
		}
	}
	if hasPhrase(tokens, "lauter") && len(tokens) <= 5 && hasOnlyPrefixOrTarget(tokens, []string{"mach", "etwas", "bitte", "etwas", "ein", "bisschen", "es"}, "lauter", target) {
		return utilityIntent{kind: utilityMedia, action: "volume_up", target: target, german: german}, true
	}
	if hasPhrase(tokens, "leiser") && len(tokens) <= 5 && hasOnlyPrefixOrTarget(tokens, []string{"mach", "etwas", "bitte", "ein", "bisschen", "es"}, "leiser", target) {
		return utilityIntent{kind: utilityMedia, action: "volume_down", target: target, german: german}, true
	}
	if (len(tokens) == 1 && (tokens[0] == "louder" || tokens[0] == "quieter")) ||
		hasPhrase(tokens, "volume", "up") || hasPhrase(tokens, "volume", "down") ||
		hasPhrase(tokens, "turn", "up") || hasPhrase(tokens, "turn", "down") {
		act := "volume_up"
		if hasAnyToken(tokens, "quieter", "down") {
			act = "volume_down"
		}
		return utilityIntent{kind: utilityMedia, action: act, target: target, german: german}, true
	}
	if hasAnyToken(tokens, "unmute") || hasPhrase(tokens, "ton", "an") || hasPhrase(tokens, "stumm", "aus") ||
		hasPhrase(tokens, "stummschaltung", "aufheben") || hasPhrase(tokens, "stummschaltung", "aus") ||
		hasPhrase(tokens, "sound", "on") {
		return utilityIntent{kind: utilityMedia, action: "unmute", target: target, german: german}, true
	}
	if hasAnyToken(tokens, "stumm", "stummschalten", "mute") || hasPhrase(tokens, "ton", "aus") || hasPhrase(tokens, "sound", "off") {
		if !hasAnyToken(tokens, "aus", "aufheben", "unmute") || hasPhrase(tokens, "ton", "aus") || hasPhrase(tokens, "sound", "off") {
			return utilityIntent{kind: utilityMedia, action: "mute", target: target, german: german}, true
		}
	}

	// 3. Music / Media playback intents
	if hasAnyToken(tokens, "musik", "music", "lied", "song", "track", "wiedergabe", "playback", "spotify", "radio") {
		switch {
		case hasAnyToken(tokens, "naechstes", "nächstes", "naechster", "nächster", "weiter", "skip", "next"):
			return utilityIntent{kind: utilityMedia, action: "next", target: target, german: german}, true
		case hasAnyToken(tokens, "vorheriges", "vorheriger", "zurueck", "zurück", "previous", "prev", "back"):
			return utilityIntent{kind: utilityMedia, action: "previous", target: target, german: german}, true
		case hasAnyToken(tokens, "pause", "pausieren", "pausiere"):
			return utilityIntent{kind: utilityMedia, action: "pause", target: target, german: german}, true
		case hasAnyToken(tokens, "stopp", "stoppen", "stop", "aus", "ausschalten", "beenden"):
			return utilityIntent{kind: utilityMedia, action: "stop", target: target, german: german}, true
		case hasAnyToken(tokens, "spiel", "spiele", "abspielen", "starte", "starten", "an", "einschalten", "play", "resume", "fortsetzen"):
			return utilityIntent{kind: utilityMedia, action: "play", target: target, german: german}, true
		}
	}

	return utilityIntent{}, false
}

func isNegatedUtterance(tokens []string) bool {
	return hasAnyToken(tokens, "nicht", "kein", "keine", "keinen", "never", "dont", "not") ||
		hasPhrase(tokens, "do", "not") ||
		hasPhrase(tokens, "don", "t") ||
		hasPhrase(tokens, "won", "t") ||
		hasPhrase(tokens, "can", "t") ||
		hasPhrase(tokens, "didn", "t")
}

// isPoliteImperativeOpener recognizes direct spoken requests phrased politely
// ("Can you set a timer?", "Kannst du bitte die Musik pausieren?") as opposed
// to informational or hypothetical questions.
func isPoliteImperativeOpener(tokens []string) bool {
	if len(tokens) < 2 {
		return false
	}
	a, b := tokens[0], tokens[1]
	return (a == "can" && b == "you") ||
		(a == "could" && b == "you") ||
		(a == "will" && b == "you") ||
		(a == "would" && b == "you") ||
		(a == "kannst" && b == "du") ||
		(a == "könntest" && b == "du") ||
		(a == "koenntest" && b == "du") ||
		(a == "können" && b == "sie") ||
		(a == "koennen" && b == "sie") ||
		(a == "würdest" && b == "du") ||
		(a == "wuerdest" && b == "du")
}

// isInformationalQuestion rejects how-to, explanatory, and hypothetical questions
// so asking about timers or controls never mutates live state.
func isInformationalQuestion(raw string, tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	switch tokens[0] {
	case "how", "why", "what", "when", "where", "who", "which", "explain",
		"if", "suppose", "assuming", "does", "do", "is", "are", "should",
		"wie", "warum", "wieso", "weshalb", "was", "wann", "wo", "wer",
		"welche", "welcher", "welches", "wozu", "woran",
		"wenn", "falls", "ob", "angenommen", "ist", "sind", "gibt", "darf", "soll",
		"erkläre", "erklaere", "erklär", "erklaer":
		return true
	}
	if hasAnyToken(tokens,
		"explain", "erkläre", "erklaere", "erklär", "erklaer", "erklären", "erklaeren",
		"describe", "beschreib", "beschreibe", "beschreiben",
		"why", "warum", "wieso", "weshalb",
		"how", "wie", "what", "was", "whether", "ob",
		"if", "wenn", "falls", "suppose", "assuming", "angenommen",
		"should", "soll", "sollte", "sollten",
		"restore", "undo", "revert", "wiederherstellen", "rückgängig", "rueckgaengig",
		"zurücknehmen", "zuruecknehmen", "widerrufen", "befehl", "command",
		"beispiel", "example", "mean", "bedeutet",
		"possible", "möglich", "moeglich",
		"tell", "sagen", "sag", "sage", "ask", "frag", "frage", "wonder", "wondering", "curious") {
		return true
	}
	if hasPhrase(tokens, "if", "i") ||
		hasPhrase(tokens, "if", "you") ||
		hasPhrase(tokens, "if", "we") ||
		hasPhrase(tokens, "wenn", "ich") ||
		hasPhrase(tokens, "wenn", "man") ||
		hasPhrase(tokens, "wenn", "du") ||
		hasPhrase(tokens, "falls", "ich") ||
		hasPhrase(tokens, "falls", "man") ||
		hasPhrase(tokens, "how", "do", "i") ||
		hasPhrase(tokens, "how", "can", "i") ||
		hasPhrase(tokens, "how", "to") ||
		hasPhrase(tokens, "how", "would", "i") ||
		hasPhrase(tokens, "how", "does") ||
		hasPhrase(tokens, "what", "happens") ||
		hasPhrase(tokens, "what", "if") ||
		hasPhrase(tokens, "is", "it", "possible") ||
		hasPhrase(tokens, "do", "you", "know") ||
		hasPhrase(tokens, "can", "one") ||
		hasPhrase(tokens, "can", "i", "restore") ||
		hasPhrase(tokens, "can", "i", "undo") ||
		hasPhrase(tokens, "wie", "kann", "ich") ||
		hasPhrase(tokens, "wie", "kann", "man") ||
		hasPhrase(tokens, "wie", "macht", "man") ||
		hasPhrase(tokens, "wie", "geht") ||
		hasPhrase(tokens, "wie", "funktioniert") ||
		hasPhrase(tokens, "wie", "breche", "ich") ||
		hasPhrase(tokens, "wie", "stoppe", "ich") ||
		hasPhrase(tokens, "wie", "lösche", "ich") ||
		hasPhrase(tokens, "wie", "loesche", "ich") ||
		hasPhrase(tokens, "wie", "stelle", "ich") ||
		hasPhrase(tokens, "was", "passiert") ||
		hasPhrase(tokens, "was", "wenn") ||
		hasPhrase(tokens, "kann", "man") ||
		hasPhrase(tokens, "darf", "man") ||
		hasPhrase(tokens, "ist", "es", "möglich") ||
		hasPhrase(tokens, "ist", "es", "moeglich") ||
		hasPhrase(tokens, "weißt", "du") ||
		hasPhrase(tokens, "weisst", "du") ||
		hasPhrase(tokens, "wissen", "sie") {
		return true
	}
	// Any remaining explicit question ("...?") is informational unless it is a
	// direct polite imperative ("Can you set a timer?", "Kannst du die Musik pausieren?").
	if strings.Contains(raw, "?") && !isPoliteImperativeOpener(tokens) {
		return true
	}
	return false
}

// isUtteranceMutationBlocked reports whether host-observed caller speech is
// negated or phrased as an informational/hypothetical question and therefore
// must never authorize a mutating built-in voice tool call.
func isUtteranceMutationBlocked(observed string) bool {
	raw := strings.TrimSpace(observed)
	if raw == "" {
		return true
	}
	tokens := tokenizeUtterance(strings.ToLower(raw))
	if len(tokens) == 0 {
		return true
	}
	return isNegatedUtterance(tokens) || isInformationalQuestion(raw, tokens)
}

// hasOnlyPrefixOrTarget ensures short bare commands like "lauter" or "mach lauter im Wohnzimmer"
// do not trigger on unrelated longer sentences mentioning "lauter" ("lauter Leute").
func hasOnlyPrefixOrTarget(tokens []string, allowedPrefix []string, keyword, target string) bool {
	targetTokens := tokenizeUtterance(strings.ToLower(target))
	allowed := map[string]bool{
		keyword: true, "im": true, "in": true, "auf": true, "der": true, "dem": true, "the": true, "on": true,
	}
	for _, p := range allowedPrefix {
		allowed[p] = true
	}
	for _, t := range targetTokens {
		allowed[t] = true
	}
	for _, tok := range tokens {
		if !allowed[tok] {
			return false
		}
	}
	return true
}

func extractMediaTarget(raw string, german bool) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), ".,!?;:")
	re := reMediaTargetEN
	if german {
		re = reMediaTargetDE
	}
	m := re.FindStringSubmatch(trimmed)
	if len(m) < 2 {
		return ""
	}
	cand := strings.TrimSpace(strings.Trim(m[1], ".,!?;:"))
	candTokens := tokenizeUtterance(strings.ToLower(cand))
	if len(candTokens) == 0 || len(candTokens) > 4 {
		return ""
	}
	// Reject non-location suffixes like "auf 50 prozent" or "on mute".
	if reVolumePct.MatchString(cand) || hasAnyToken(candTokens, "prozent", "percent", "mute", "unmute", "pause", "stop", "stopp", "play") {
		return ""
	}
	return cand
}

func parseTimerDuration(lower string) (time.Duration, bool) {
	var total time.Duration
	for _, re := range []*regexp.Regexp{reTimerDurationDE, reTimerDurationEN} {
		matches := re.FindAllStringSubmatch(lower, -1)
		for _, m := range matches {
			n, ok := parseSpokenNumber(m[1])
			if !ok {
				continue
			}
			unit := strings.ToLower(m[2])
			switch {
			case strings.HasPrefix(unit, "sek") || strings.HasPrefix(unit, "sec"):
				total += time.Duration(n) * time.Second
			case strings.HasPrefix(unit, "min"):
				total += time.Duration(n) * time.Minute
			case strings.HasPrefix(unit, "std") || strings.HasPrefix(unit, "stun") || strings.HasPrefix(unit, "hour") || strings.HasPrefix(unit, "hr"):
				total += time.Duration(n) * time.Hour
			}
		}
		if total > 0 {
			break
		}
	}
	if total < minTimerDuration || total > maxTimerDuration {
		return 0, false
	}
	return total, true
}

func extractTimerLabel(raw string, german bool) string {
	re := reTimerLabelEN
	if german {
		re = reTimerLabelDE
	}
	m := re.FindStringSubmatch(raw)
	if len(m) < 2 {
		return ""
	}
	candidate := strings.TrimSpace(strings.Trim(m[1], ".,!?;:"))
	// Avoid treating duration text ("for 5 minutes") as the label.
	if parseTimerDurationOnly(strings.ToLower(candidate)) {
		return ""
	}
	return candidate
}

// extractTimerCancelLabel extracts an explicit timer name or ID from a cancel
// command (e.g. "Pasta Timer abbrechen", "cancel timer for tea", "stop tmr_1234abcd").
func extractTimerCancelLabel(raw string, tokens []string, german bool) string {
	// Match generated timer IDs directly from raw text before underscore tokenization.
	if id := reTimerID.FindString(raw); id != "" {
		return strings.ToLower(id)
	}
	if explicit := extractTimerLabel(raw, german); explicit != "" {
		// Strip trailing cancel verbs that might have been captured ("für Pasta abbrechen").
		cleaned := stripCancelKeywords(explicit)
		if cleaned != "" {
			return cleaned
		}
	}
	// Extract modifier words remaining after stripping timer/cancel filler words.
	stopWords := map[string]bool{
		"timer": true, "timers": true, "wecker": true, "countdown": true, "alarm": true, "alarms": true,
		"abbrechen": true, "stopp": true, "stoppen": true, "stop": true, "cancel": true,
		"loeschen": true, "löschen": true, "loesche": true, "lösche": true, "beenden": true,
		"aus": true, "ausschalten": true, "delete": true, "clear": true,
		"den": true, "die": true, "das": true, "der": true, "dem": true, "ein": true, "eine": true, "einen": true,
		"mein": true, "meinen": true, "meine": true, "bitte": true, "mal": true, "jetzt": true, "für": true, "fuer": true, "namens": true,
		"the": true, "a": true, "an": true, "my": true, "our": true, "please": true, "now": true, "for": true, "called": true, "named": true,
	}
	var kept []string
	for _, tok := range tokens {
		if !stopWords[tok] {
			kept = append(kept, tok)
		}
	}
	if len(kept) == 0 || len(kept) > 4 {
		return ""
	}
	return strings.Join(kept, " ")
}

func stripCancelKeywords(s string) string {
	tokens := tokenizeUtterance(strings.ToLower(s))
	drop := map[string]bool{
		"abbrechen": true, "stopp": true, "stoppen": true, "stop": true, "cancel": true,
		"loeschen": true, "löschen": true, "loesche": true, "lösche": true, "beenden": true,
		"aus": true, "ausschalten": true, "delete": true, "clear": true, "bitte": true, "please": true,
	}
	var kept []string
	for _, tok := range tokens {
		if !drop[tok] {
			kept = append(kept, tok)
		}
	}
	return strings.Join(kept, " ")
}

func parseTimerDurationOnly(s string) bool {
	if _, ok := parseTimerDuration(s); !ok {
		return false
	}
	trimmed := reTimerDurationDE.ReplaceAllString(s, "")
	trimmed = reTimerDurationEN.ReplaceAllString(trimmed, "")
	trimmed = strings.TrimSpace(strings.Trim(trimmed, "und and .,!?"))
	return trimmed == ""
}

// parallelAssistAgent wraps the cascaded Assist turn with zero-delay parallel
// utility & smart-home execution (D-2026-12-20-02):
//  1. Early utterance completion (`complete`) detects complete timer, media,
//     volume, or smart-home intents during streaming STT without waiting for
//     the full VAD silence tail.
//  2. Deterministic built-in utilities (timers, volume/mute, household media)
//     execute concurrently with immediate spoken confirmation (execute-first),
//     bypassing a slow LLM turn.
//  3. Anything not matched falls cleanly through to homeDirect → Companion A2A.
type parallelAssistAgent struct {
	cfg   LiveConfigFrame
	home  *homeDirect
	inner publiccascaded.Agent
}

func newParallelAssistAgent(cfg LiveConfigFrame, home *homeDirect, inner publiccascaded.Agent) *parallelAssistAgent {
	return &parallelAssistAgent{cfg: cfg, home: home, inner: inner}
}

func (a *parallelAssistAgent) complete(partial, locale string) bool {
	effLocale := firstNonBlank(locale, a.cfg.Locale)
	if _, ok := parseUtilityIntent(partial, effLocale); ok {
		return true
	}
	if a.home != nil && a.home.complete(partial, effLocale) {
		return true
	}
	return false
}

// LastTurnTiming forwards timing telemetry from the wrapped Assist agent so
// cascaded providers retain home and Companion phase measurements.
func (a *parallelAssistAgent) LastTurnTiming() map[string]int64 {
	if t, ok := a.inner.(interface{ LastTurnTiming() map[string]int64 }); ok {
		return t.LastTurnTiming()
	}
	return nil
}

func (a *parallelAssistAgent) Run(ctx context.Context, input publiccascaded.AgentInput) (publiccascaded.AgentOutput, error) {
	if reply, handled := a.tryExecuteParallel(ctx, input.Utterance, firstNonBlank(input.Locale, a.cfg.Locale), nil); handled {
		return publiccascaded.AgentOutput{Text: reply}, nil
	}
	return a.inner.Run(ctx, input)
}

func (a *parallelAssistAgent) Stream(ctx context.Context, input publiccascaded.AgentInput, emit func(string) error) (publiccascaded.AgentOutput, error) {
	if reply, handled := a.tryExecuteParallel(ctx, input.Utterance, firstNonBlank(input.Locale, a.cfg.Locale), emit); handled {
		return publiccascaded.AgentOutput{Text: reply}, nil
	}
	if streaming, ok := a.inner.(publiccascaded.StreamingAgent); ok {
		return streaming.Stream(ctx, input, emit)
	}
	out, err := a.inner.Run(ctx, input)
	if err == nil && emit != nil && strings.TrimSpace(out.Text) != "" {
		err = emit(out.Text)
	}
	return out, err
}

// tryExecuteParallel matches built-in voice utilities and executes them
// immediately, bypassing a slow LLM roundtrip.
func (a *parallelAssistAgent) tryExecuteParallel(ctx context.Context, userText, locale string, emit func(string) error) (string, bool) {
	intent, ok := parseUtilityIntent(userText, locale)
	if !ok {
		return "", false
	}
	say := func(text string) (string, bool) {
		if emit != nil && text != "" {
			_ = emit(text)
		}
		return text, true
	}

	switch intent.kind {
	case utilityTimerSet:
		sec := int(intent.duration.Round(time.Second).Seconds())
		res := runVoiceTimerTool(a.cfg, map[string]any{
			"action":           "set",
			"duration_seconds": sec,
			"label":            intent.label,
		})
		if errCode, hasErr := res["error"].(string); hasErr {
			if errCode == "too many active timers" {
				return say(homeText(intent.german,
					fmt.Sprintf("Es laufen bereits %d Timer. Bitte stoppe zuerst einen Timer.", maxActiveTimersPerOwner),
					fmt.Sprintf("You already have %d active timers. Please cancel one first.", maxActiveTimersPerOwner)))
			}
			return say(homeText(intent.german, "Der Timer konnte nicht gestellt werden.", "Could not set the timer."))
		}
		durText := formatDurationSpoken(intent.duration, intent.german)
		if intent.label != "" {
			return say(homeText(intent.german,
				fmt.Sprintf("Timer für %s auf %s gestellt.", intent.label, durText),
				fmt.Sprintf("Timer for %s set to %s.", intent.label, durText)))
		}
		return say(homeText(intent.german,
			fmt.Sprintf("Timer auf %s gestellt.", durText),
			fmt.Sprintf("Timer set for %s.", durText)))

	case utilityTimerList:
		timers := globalVoiceTimers.list(voiceTimerOwnerKey(a.cfg))
		if len(timers) == 0 {
			return say(homeText(intent.german, "Aktuell läuft kein Timer.", "There are no active timers."))
		}
		rem := time.Until(timers[0].EndsAt)
		if rem < time.Second {
			rem = time.Second
		}
		durText := formatDurationSpoken(rem, intent.german)
		if len(timers) == 1 {
			return say(homeText(intent.german,
				fmt.Sprintf("Noch %s verbleibend.", durText),
				fmt.Sprintf("%s remaining.", durText)))
		}
		return say(homeText(intent.german,
			fmt.Sprintf("%d aktive Timer. Der nächste endet in %s.", len(timers), durText),
			fmt.Sprintf("%d active timers. The next ends in %s.", len(timers), durText)))

	case utilityTimerCancel:
		args := map[string]any{"action": "cancel"}
		if intent.cancelAll {
			args["all"] = true
		} else if intent.label != "" {
			args["label"] = intent.label
		}
		res := runVoiceTimerTool(a.cfg, args)
		if ambiguous, _ := res["ambiguous"].(bool); ambiguous {
			count, _ := res["count"].(int)
			return say(homeText(intent.german,
				fmt.Sprintf("Es laufen %d Timer. Welchen soll ich stoppen, oder alle?", count),
				fmt.Sprintf("You have %d active timers. Which one should I cancel, or all of them?", count)))
		}
		if errCode, _ := res["error"].(string); errCode == "timer_device_offline" {
			cancelledCount, _ := res["cancelled_count"].(int)
			unreachableCount, _ := res["unreachable_count"].(int)
			if cancelledCount > 0 {
				return say(homeText(intent.german,
					fmt.Sprintf("%d Timer gestoppt, aber %d Timer laufen auf einem anderen, gerade nicht verbundenen Gerät und müssen direkt dort gestoppt werden.", cancelledCount, unreachableCount),
					fmt.Sprintf("Cancelled %d timer(s), but %d timer(s) are running on another offline device and must be cancelled directly there.", cancelledCount, unreachableCount)))
			}
			return say(homeText(intent.german,
				"Dieser Timer läuft auf einem anderen Gerät, das gerade nicht verbunden ist. Bitte stoppe ihn direkt dort.",
				"That timer is running on another device that is currently offline. Please cancel it directly on that device."))
		}
		if count, _ := res["cancelled_count"].(int); count == 0 {
			if intent.label != "" {
				return say(homeText(intent.german,
					fmt.Sprintf("Keinen aktiven Timer für %s gefunden.", intent.label),
					fmt.Sprintf("No active timer found for %s.", intent.label)))
			}
			return say(homeText(intent.german, "Kein aktiver Timer gefunden.", "No active timer found."))
		}
		if intent.cancelAll {
			return say(homeText(intent.german, "Alle Timer gestoppt.", "All timers cancelled."))
		}
		return say(homeText(intent.german, "Timer gestoppt.", "Timer cancelled."))

	case utilityMedia:
		args := map[string]any{"action": intent.action, "target": intent.target}
		if intent.volumePct != nil {
			args["volume_pct"] = *intent.volumePct
		}
		// Local device audio actions execute synchronously in microseconds when supported.
		if intent.target == "" && (intent.action == "volume_up" || intent.action == "volume_down" || intent.action == "volume_set" || intent.action == "mute" || intent.action == "unmute") {
			res := runVoiceMediaTool(ctx, a.cfg, a.home, args)
			if okVal, _ := res["ok"].(bool); !okVal {
				return "", false
			}
			return say(mediaConfirmationText(intent))
		}
		// Remote household media player: wait bounded for truthful result, falling back to Companion on miss.
		if a.home == nil {
			return "", false
		}
		res := runVoiceMediaTool(ctx, a.cfg, a.home, args)
		if okVal, _ := res["ok"].(bool); !okVal {
			return "", false
		}
		return say(mediaConfirmationText(intent))
	}
	return "", false
}

func mediaConfirmationText(intent utilityIntent) string {
	switch intent.action {
	case "volume_up":
		return homeText(intent.german, "Lauter.", "Volume up.")
	case "volume_down":
		return homeText(intent.german, "Leiser.", "Volume down.")
	case "volume_set":
		if intent.volumePct != nil {
			return homeText(intent.german, fmt.Sprintf("Lautstärke auf %d Prozent.", *intent.volumePct), fmt.Sprintf("Volume set to %d percent.", *intent.volumePct))
		}
		return homeText(intent.german, "Lautstärke angepasst.", "Volume updated.")
	case "mute":
		return homeText(intent.german, "Stummgeschaltet.", "Muted.")
	case "unmute":
		return homeText(intent.german, "Ton wieder an.", "Unmuted.")
	case "play", "resume":
		return homeText(intent.german, "Musik läuft.", "Playing music.")
	case "pause":
		return homeText(intent.german, "Pausiert.", "Paused.")
	case "stop":
		return homeText(intent.german, "Wiedergabe gestoppt.", "Playback stopped.")
	case "next":
		return homeText(intent.german, "Nächster Titel.", "Next track.")
	case "previous":
		return homeText(intent.german, "Vorheriger Titel.", "Previous track.")
	default:
		return homeText(intent.german, "Erledigt.", "Done.")
	}
}
