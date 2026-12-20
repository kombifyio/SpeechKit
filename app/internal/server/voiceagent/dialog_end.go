//go:build linux

package voiceagent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
)

// assistRounds is the length of a quick exchange: question and answer, at most
// three times. A conversation the person started has no limit.
const assistRounds = 3

// How clearly a turn closes the dialogue.
type dialogEnd int

const (
	dialogGoesOn dialogEnd = iota
	// dialogEndsRound: a thank-you or a plain no. The answer to it never asks
	// back; a running conversation stays open.
	dialogEndsRound
	// dialogEndsTalk: a goodbye or a clear end. A conversation closes too.
	dialogEndsTalk
)

func wordSet(words string) map[string]bool {
	set := make(map[string]bool)
	for _, w := range strings.Fields(words) {
		set[w] = true
	}
	return set
}

// Words of a closing turn, as normalizeIntentText writes them. A turn closes
// only when it holds nothing but these words, so "Danke, und wie wird es
// morgen?" and "Nein, die Küche" go on.
var (
	endThanks = wordSet("danke dank dankeschoen merci thanks thank thx gracias grazie obrigado obrigada bedankt dankjewel dziekuje dziękuję dzieki")
	endNo     = wordSet("nein nee ne noe nichts garnichts no nope nah nothing non rien nada niente nao não nie niets")
	endStop   = wordSet("nacht ende schluss stopp stop fertig reicht genug aufhoeren tschuess tschuss tschau ciao feierabend " +
		"done enough bye goodbye finished fini termine terminé suffit basta adios adiós finito arrivederci klaar genoeg koniec wystarczy fim chega")
	endFillers = wordSet("ok okay oke gut gute so super prima perfekt toll klasse alles klar passt ja dann also jetzt schon mal erstmal erst fuer heute das es ist war wars " +
		"dir dich euch sehr schoen schoenen vielen besten lieben herzlichen tausend mehr weiter sonst gar brauche ich wir sind bin bitte " +
		"you very much so that thats this is it all for now great good right well please im i am were we are kind of fine " +
		"muchas muchos mil beaucoup cest ça ca tout bien va mas más eso es todo molte tante tutto per ora a dopo muito tudo heel erg dat is alles bardzo to wszystko")
	// The assistant's names, as in anyNameRE, and the wake word: "Danke, Kubi" closes too.
	endNames = wordSet("companion kompanion kubi kuby kubie cubi kuebi kombify")
	// Short stop commands that immediately interrupt an active reply and close
	// conversation mode without waiting for the agent to finish speaking.
	stopInterruptWords   = wordSet("stopp stop halt abbrechen aufhoeren schluss ruhe still ruhig cancel abort quiet silence")
	stopInterruptFillers = wordSet("bitte jetzt mal sofort sei be please now just ok okay hey")
)

// isStopInterruptCommand reports whether text is a short spoken stop command
// ("Stopp", "Stop", "Abbrechen", "Halt", "Aufhören", "Sei still", optionally
// prefixed by the wake word/assistant name). Longer sentences ("Stopp die
// Musik") and questions ("Stopp?") return false so they reach the agent.
func isStopInterruptCommand(text, wakeCore string) bool {
	if strings.HasSuffix(strings.TrimSpace(text), "?") {
		return false
	}
	norm := stripLeadingWake(normalizeIntentText(text), wakeCore)
	words := strings.Fields(strings.ReplaceAll(norm, ",", " "))
	if len(words) == 0 || len(words) > 4 {
		return false
	}
	hasStop := false
	for _, w := range words {
		switch {
		case stopInterruptWords[w]:
			hasStop = true
		case stopInterruptFillers[w] || endNames[w] || (wakeCore != "" && w == wakeCore):
		default:
			return false
		}
	}
	return hasStop
}

func (a *Adapter) isStopCommand(text string) bool {
	core := ""
	if a.front != nil {
		core = a.front.wakeCore
	}
	return isStopInterruptCommand(text, core)
}

// classifyDialogEnd decides from the caller's whole turn whether the person is
// done. wakeCore is the distinctive word of the session's wake phrase.
func classifyDialogEnd(turn, wakeCore string) dialogEnd {
	// "Reicht das?" and "Fertig?" ask something.
	if strings.HasSuffix(strings.TrimSpace(turn), "?") {
		return dialogGoesOn
	}
	norm := stripLeadingWake(normalizeIntentText(turn), wakeCore)
	words := strings.Fields(strings.ReplaceAll(norm, ",", " "))
	if len(words) == 0 || len(words) > 8 {
		return dialogGoesOn
	}
	var thanks, no, stop bool
	for _, w := range words {
		switch {
		case endThanks[w]:
			thanks = true
		case endNo[w]:
			no = true
		case endStop[w]:
			stop = true
		case endNames[w] || (wakeCore != "" && w == wakeCore):
		case !endFillers[w]:
			return dialogGoesOn
		}
	}
	text := strings.Join(words, " ")
	switch {
	case stop || (thanks && no) || strings.Contains(text, "das wars") || strings.Contains(text, "das war es") ||
		strings.Contains(text, "das ist alles") || strings.Contains(text, "thats all") || strings.Contains(text, "that is all") || strings.Contains(text, "thats it"):
		return dialogEndsTalk
	case thanks || no:
		return dialogEndsRound
	}
	return dialogGoesOn
}

// quickExchange reports a session in Assist mode: the device asked for single
// answers and no conversation was started.
func (a *Adapter) quickExchange() bool {
	if a.conversation != nil {
		return a.conversation.Snapshot().Mode == frontModeOneShot
	}
	return a.front != nil && a.front.currentMode() == frontModeOneShot
}

// noteDialogEnd follows the caller's turn. Several final segments may make one
// turn; the first one after reply output belongs to the next turn, also when
// it interrupted that reply.
func (a *Adapter) noteDialogEnd(segment string) {
	if a.heardReply {
		a.heardTurn, a.heardReply = "", false
	}
	a.heardTurn = strings.TrimSpace(a.heardTurn + " " + strings.TrimSpace(segment))
	core := ""
	if a.front != nil {
		core = a.front.wakeCore
	}
	a.heardEnd = classifyDialogEnd(a.heardTurn, core)
}

// closeEndedTalk returns a conversation the person clearly ended to single
// answers. It runs with the reply to the whole turn and before that reply's
// last frame: a correction in a later segment ("Nein, danke … ich meinte das
// andere Licht") still counts, and the device knows the mode when it decides
// whether to listen again.
func (a *Adapter) closeEndedTalk(ctx context.Context) {
	if a.heardEnd != dialogEndsTalk {
		return
	}
	if a.conversation != nil {
		if a.conversation.Snapshot().Mode == frontModeOneShot {
			return
		}
		if err := a.conversation.End(ctx, fmt.Sprintf("end-%d-%s", a.rounds, a.logSessionID())); err != nil {
			slog.Warn("voiceagent: ended conversation not confirmed to the device", "session_id", a.logSessionID(), "err", err)
		}
		return
	}
	if a.front != nil && a.Session != nil && a.front.currentMode() != frontModeOneShot {
		a.sendFrontMode(ctx, a.front, frontModeOneShot, followUpRuleUserDone)
	}
}

// nextHeardTurn forgets the answered turn.
func (a *Adapter) nextHeardTurn() {
	a.heardTurn, a.heardEnd, a.heardReply = "", dialogGoesOn, false
}

// endsDialog overrules a reply that asks back although the person is done or
// the quick exchange is used up.
func (a *Adapter) endsDialog() (bool, string) {
	if a.heardEnd != dialogGoesOn {
		return true, followUpRuleUserDone
	}
	if a.rounds+1 >= assistRounds && a.quickExchange() {
		return true, followUpRuleRoundLimit
	}
	return false, ""
}
