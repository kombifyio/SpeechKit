//go:build linux

package voiceagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/cascaded"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/a2a"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/live/openailive"
)

const (
	// nativeDelegateTool is the legacy single function name accepted alongside ask_companion.
	nativeDelegateTool = "ask_registered_agent"
	// nativeCompanionTool is the on-demand Companion tool offered to native realtime models.
	nativeCompanionTool = "ask_companion"
	// nativeWikiSearchTool and nativeWikiReadTool are the read-only knowledge tools the host answers directly
	// against the session's signed wiki endpoint, without a Companion turn.
	nativeWikiSearchTool = "wiki_search"
	nativeWikiReadTool   = "wiki_read"
	// nativeBackgroundTool starts Companion work without blocking the realtime model (non-Gemini providers;
	// Gemini has native non-blocking function calls).
	nativeBackgroundTool = "start_background_task"
	// nativeWikiResponseLimit bounds one wiki answer returned to the vendor.
	nativeWikiResponseLimit = 8 << 10
	// nativeBackgroundQueueLimit bounds finished background results waiting for an idle boundary.
	nativeBackgroundQueueLimit = 8
	// nativeHeardWait bounds how long a delegation waits for the caller's
	// transcript when the vendor's tool call overtakes it.
	nativeHeardWait = 1500 * time.Millisecond
	// nativeHeardQuiet is the pause after the last transcript fragment that
	// ends the caller's utterance when no transcript-done event arrives.
	nativeHeardQuiet = 300 * time.Millisecond
)

// nativeInterruptedResult settles a delegation whose agent turn a barge-in
// canceled; the prompt tells the vendor to ignore it without speaking.
const nativeInterruptedResult = "[interrupted]"

// delegatedNativeProvider reports whether the media provider is answered
// in-process instead of through the vendor custom-LLM callback.
func delegatedNativeProvider(provider string) bool {
	switch provider {
	case "gpt-live", "openai", "gemini", "xai", "deepgram", "assemblyai":
		return true
	default:
		return false
	}
}

func applyNativeDelegation(cfg *LiveConfigFrame, provider string) {
	cfg.NativeClientDelegation = false
	prompt := "\n\nYou are the user's Companion. Speak naturally." + replyLanguageRule(cfg.Locale) + spokenLengthRule +
		" Answer ordinary conversation directly. Never claim you cannot do something, look something up, control a device, set a timer, play media, or save a note when one of your tools can fulfill or delegate it." +
		" Always route personal account data, memory, Supply Dock tools, homelab/device state, web lookups, or multi-step actions through " + nativeCompanionTool + "." +
		" Call the needed tool immediately without speaking a filler phrase first." +
		" If a tool returns \"" + nativeInterruptedResult + "\", the user interrupted: say nothing and listen."
	// Gemini Live (with thinking enabled) and legacy extended-thinking Live models reject blocking tools, and Gemini calls non-blocking natively.
	behavior := "blocking"
	if provider == "gemini" {
		behavior = "non_blocking"
	}
	cfg.Tools = append(cfg.Tools, companionToolDefinition(behavior))
	cfg.Tools = append(cfg.Tools, voiceUtilityToolDefinitions(behavior, cfg.HomeEndpoint != "")...)
	cfg.Tools = append(cfg.Tools, notesAndSummaryToolDefinitions(behavior, cfg.notesToolAvailable(), cfg.summaryToolAvailable())...)
	prompt += " Use " + nativeVoiceTimerTool + " for timers/alarms and " + nativeVoiceMediaTool + " for music/media or device volume/mute directly (no Supply Dock required)."
	if cfg.HomeEndpoint != "" {
		prompt += " Use " + nativeVoiceHomeTool + " for quick smart-home device control."
	}
	if cfg.notesToolAvailable() {
		prompt += " Use " + nativeSaveNoteTool + " to save spoken notes in the user's notes workspace."
	}
	if cfg.summaryToolAvailable() {
		prompt += " Use " + nativeSaveDialogueSummaryTool + " when asked to save a summary of this conversation; it appears in the user's Companion chat."
	}
	prompt += " Independent tools run in parallel without blocking conversation."
	if provider != "gemini" {
		cfg.Tools = append(cfg.Tools, ToolDefinitionFrame{
			Name:                 nativeBackgroundTool,
			Description:          "Start longer Companion work (research, multi-step actions) without pausing the conversation. Returns at once; the result arrives later as a message to relay briefly.",
			ParametersJSONSchema: map[string]any{"type": "object", "properties": map[string]any{"request": map[string]any{"type": "string"}}, "required": []string{"request"}},
			Behavior:             "blocking",
		})
		prompt += " For longer work call " + nativeBackgroundTool + ", then keep talking; when its result arrives as a message, relay it briefly."
	}
	if cfg.WikiEndpoint != "" {
		cfg.Tools = append(cfg.Tools, wikiToolDefinitions(behavior)...)
		prompt += " Use " + nativeWikiSearchTool + " and " + nativeWikiReadTool + " for quick lookups in the user's knowledge wiki instead of " + nativeCompanionTool + "."
	}
	if cfg.SessionClock != "" {
		prompt += " " + cfg.SessionClock
	}
	cfg.SystemPrompt = strings.TrimSpace(cfg.SystemPrompt + prompt)
}

func companionToolDefinition(behavior string) ToolDefinitionFrame {
	return ToolDefinitionFrame{
		Name:                 nativeCompanionTool,
		Description:          "Call only for personal data, memory, homelab or device control, or actions. Answer normal conversation directly.",
		ParametersJSONSchema: map[string]any{"type": "object", "properties": map[string]any{"request": map[string]any{"type": "string"}}, "required": []string{"request"}},
		Behavior:             behavior,
	}
}

// wikiToolDefinitions are the two fast read-only knowledge tools. They answer in well under a second, so
// behavior stays whatever the provider accepts for ask_companion (never "blocking" on Gemini).
func wikiToolDefinitions(behavior string) []ToolDefinitionFrame {
	return []ToolDefinitionFrame{{
		Name:        nativeWikiSearchTool,
		Description: "Quickly search the user's knowledge wiki. Read-only.",
		ParametersJSONSchema: map[string]any{"type": "object", "properties": map[string]any{
			"query":   map[string]any{"type": "string"},
			"project": map[string]any{"type": "string"},
			"limit":   map[string]any{"type": "integer", "minimum": 1, "maximum": 10},
		}, "required": []string{"query"}},
		Behavior: behavior,
	}, {
		Name:        nativeWikiReadTool,
		Description: "Read one page of the user's knowledge wiki by slug. Read-only.",
		ParametersJSONSchema: map[string]any{"type": "object", "properties": map[string]any{
			"pageSlug":  map[string]any{"type": "string"},
			"spaceSlug": map[string]any{"type": "string"},
			"project":   map[string]any{"type": "string"},
			"anchor":    map[string]any{"type": "string"},
		}, "required": []string{"pageSlug"}},
		Behavior: behavior,
	}}
}

// wikiToolsAvailable reports whether the session can sign direct wiki reads: only a registered agent's
// delegation (lease, bearer and signed delegation headers) authorizes them.
func (cfg LiveConfigFrame) wikiToolsAvailable() bool {
	return cfg.WikiEndpoint != "" && cfg.DirectEndpoint == nil && cfg.AgentTargetID != "" && cfg.AgentEndpoint != ""
}

// noteBoundHeardTurn records a final's authoritative turn binding for the
// heard-clearing decisions in delegateTurns. When the newly bound turn
// supersedes a turn whose vendor reply had already started (and whose Done
// has not arrived), that turn's Done is still in flight: it joins
// heardStaleDones so the delayed Done is later recognised as stale and
// never clears the successor's captured transcript. The captured heard
// transcript at bind time belongs to the newly bound final (delegateTurns
// captured it from this same message before bindFinalTurn ran), so
// heardTurnID follows it — unless a delegation already took the transcript,
// in which case there is nothing captured to associate. Lock order: this
// takes heardMu while bindFinalTurn holds delegMu; no path takes delegMu
// while holding heardMu, so the order cannot deadlock.
func (p *registeredNativeProvider) noteBoundHeardTurn(turnID string) {
	if turnID == "" {
		return
	}
	p.heardMu.Lock()
	defer p.heardMu.Unlock()
	if p.boundTurnID != turnID {
		p.heardEpoch++
		p.clearActiveEscalation()
		if p.boundTurnID != "" && p.heardReplySeen {
			p.heardStaleDones = append(p.heardStaleDones, p.boundTurnID)
			p.heardReplySeen = false
		}
	}
	p.boundTurnID = turnID
	if strings.TrimSpace(p.heard) != "" {
		p.heardTurnID = turnID
	}
}

// consumeHeardStaleDoneLocked decides — once, provider-locally — whether a
// Done belongs to a superseded turn rather than to the turn the captured
// heard transcript belongs to, consuming the provider-local stale record
// when it does. An explicit TurnID matches its queue entry exactly, or is
// stale when it differs from heardTurnID (a delayed Done for an older turn
// whose transcript the successor's capture already replaced). A bare Done
// consumes the oldest queued stale Done: provider Dones arrive in turn
// order, so that is still the first Done in flight even when the successor
// has already started its own reply. Caller holds heardMu.
func (p *registeredNativeProvider) consumeHeardStaleDoneLocked(message *LiveMessage) bool {
	if message.TurnID != "" {
		for i, pending := range p.heardStaleDones {
			if pending == message.TurnID {
				p.heardStaleDones = append(p.heardStaleDones[:i], p.heardStaleDones[i+1:]...)
				return true
			}
		}
		return p.heardTurnID != "" && message.TurnID != p.heardTurnID
	}
	if len(p.heardStaleDones) == 0 {
		return false
	}
	p.heardStaleDones = p.heardStaleDones[1:]
	return true
}

func (p *registeredNativeProvider) delegateTurns(message *LiveMessage) bool {
	consumed := len(message.ToolCalls) > 0 || len(message.ToolCallCancellationIDs) > 0
	p.noteSpoken(message)
	p.heardMu.Lock()
	if message.Interrupted {
		// Barge-in starts a new caller turn: leftovers must not prefix it.
		// A reply that had started for the interrupted turn still owes its
		// provider Done: record that turn as stale-pending now, so the
		// delayed Done cannot later clear the successor's transcript.
		if p.heardReplySeen && p.boundTurnID != "" {
			queued := false
			for _, pending := range p.heardStaleDones {
				if pending == p.boundTurnID {
					queued = true
				}
			}
			if !queued {
				p.heardStaleDones = append(p.heardStaleDones, p.boundTurnID)
			}
		}
		p.heard, p.heardObserved, p.heardDone, p.heardTaken, p.heardTurnID = "", "", false, false, ""
		p.heardReplySeen = false
		p.heardEpoch++
		p.clearActiveEscalation()
	}
	if message.InputTranscript != "" {
		if full, ok := message.ProviderMetadata["transcript"].(string); ok {
			p.heard = full // Cumulative transcript that may correct earlier words.
		} else {
			if p.heard != "" && !strings.HasSuffix(p.heard, " ") && !strings.HasPrefix(message.InputTranscript, " ") {
				p.heard += " "
			}
			p.heard += message.InputTranscript
		}
		p.heardObserved = p.heard
		p.heardAt = time.Now()
	}
	if message.InputTranscriptDone {
		p.heardDone = true
	}
	if !message.Interrupted && len(message.ToolCalls) == 0 {
		if len(message.Audio) > 0 || message.OutputTranscript != "" {
			// The vendor answered directly without delegating: clear heard
			// fragments so p.heard never accumulates across turns or feeds
			// a later synthetic tool call with stale caller speech. The
			// reply counts as started for this turn either way.
			p.heardReplySeen = true
			p.heard, p.heardObserved, p.heardDone, p.heardTaken, p.heardTurnID = "", "", false, false, ""
		}
		if message.Done {
			// A Done that closes a superseded turn must not clear the
			// successor's captured transcript: only a Done closing the
			// very turn that produced the capture clears it. The Adapter
			// tracker makes the same decision for delivery from its own
			// queue; this provider-local record is consumed here only.
			if !p.consumeHeardStaleDoneLocked(message) {
				p.heard, p.heardObserved, p.heardDone, p.heardTaken, p.heardTurnID = "", "", false, false, ""
				p.heardReplySeen = false
				p.heardEpoch++
				p.clearActiveEscalation()
			}
		}
	}
	p.heardMu.Unlock()
	if flush := p.noteSpeaking(message); flush != "" {
		// An idle boundary: the vendor finished its turn, so the oldest finished background result may speak.
		go p.sendBackgroundText(flush)
	}
	if len(message.ToolCallCancellationIDs) > 0 {
		p.cancelDelegations(message.ToolCallCancellationIDs)
		message.ToolCallCancellationIDs = nil
	}
	remaining := message.ToolCalls[:0]
	for _, call := range message.ToolCalls {
		switch {
		case call.Name == nativeCompanionTool || call.Name == nativeDelegateTool || call.Name == openailive.ClientDelegationTool:
			// The task/turn binding happens in the delegation goroutine
			// before it answers (see answerDelegation): it pairs the call
			// ID with the authoritative turn ID observed for this exact
			// delegation, never a sequence re-read later by the pump.
			// The turn runs on the provider's signed session lifetime (p.ctx),
			// not on the context of the read that observed the vendor's tool
			// call: the call outlives that read. p.ctx is written once, when
			// Connect admits the session, before any read can reach it.
			p.work(func() { p.answerDelegation(p.ctx, call) })
		case call.Name == nativeBackgroundTool && p.provider != "gemini":
			p.work(func() { p.startBackgroundTask(p.ctx, call) })
		case call.Name == nativeVoiceTimerTool:
			p.work(func() { p.answerVoiceTimer(call) })
		case call.Name == nativeVoiceMediaTool:
			p.work(func() { p.answerVoiceMedia(call) })
		case call.Name == nativeVoiceHomeTool && p.binding.HomeEndpoint != "":
			p.work(func() { p.answerVoiceHome(call) })
		case call.Name == nativeSaveNoteTool && p.binding.notesToolAvailable():
			p.work(func() { p.answerSaveNote(call) })
		case call.Name == nativeSaveDialogueSummaryTool && p.binding.summaryToolAvailable():
			p.work(func() { p.answerSaveDialogueSummary(call) })
		case (call.Name == nativeWikiSearchTool || call.Name == nativeWikiReadTool) && p.binding.wikiToolsAvailable():
			p.work(func() { p.answerWiki(call) })
		case call.Name == replyLanguageTool && p.switchesSpeakLanguage():
			p.work(func() { p.answerReplyLanguage(call) })
		default:
			remaining = append(remaining, call)
		}
	}
	message.ToolCalls = remaining
	return consumed && len(message.ToolCalls) == 0 && len(message.Audio) == 0 && message.OutputTranscript == "" && !message.OutputTranscriptDone &&
		message.InputTranscript == "" && !message.InputTranscriptDone && !message.Done && !message.Interrupted &&
		!message.GoAway && !message.SessionResumable && message.ErrorCode == "" && message.ErrorMessage == ""
}

// work runs a call whose result the person still waits for. It counts at once, so the end of the reply that announced
// the call already sees it.
func (p *registeredNativeProvider) work(run func()) {
	p.workingCalls.Add(1)
	go func() {
		defer p.workingCalls.Add(-1)
		run()
	}()
}

// working reports whether a delegated turn or a background task still runs.
func (p *registeredNativeProvider) working() bool { return p.workingCalls.Load() > 0 }

func (p *registeredNativeProvider) registerDelegationCancel(id string, cancel context.CancelFunc) {
	if id == "" || cancel == nil {
		return
	}
	p.callsMu.Lock()
	if p.activeCalls == nil {
		p.activeCalls = make(map[string]context.CancelFunc)
	}
	p.activeCalls[id] = cancel
	p.callsMu.Unlock()
}

func (p *registeredNativeProvider) unregisterDelegationCancel(id string) {
	if id == "" {
		return
	}
	p.callsMu.Lock()
	delete(p.activeCalls, id)
	p.callsMu.Unlock()
}

func (p *registeredNativeProvider) cancelDelegations(ids []string) {
	p.callsMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(ids))
	for _, id := range ids {
		if cancel, ok := p.activeCalls[id]; ok {
			cancels = append(cancels, cancel)
			delete(p.activeCalls, id)
		}
	}
	p.callsMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (p *registeredNativeProvider) cancelAllDelegations() {
	p.callsMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(p.activeCalls))
	for id, cancel := range p.activeCalls {
		cancels = append(cancels, cancel)
		delete(p.activeCalls, id)
	}
	p.callsMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// bindDelegatedTurn pairs a delegation with its authoritative turn ID at
// observe time. Lookup, observation and insertion run in ONE critical
// section under delegMu — the same lock bindFinalTurn holds — so concurrent
// observers serialize and can never allocate two identities for one
// utterance. Pairing rules, in order: an exact call-ID match reuses its ID
// (a retransmitted delegation); otherwise the oldest still-unpaired final
// observed by the receive loop with the same normalized text pairs with
// this delegation (consumed exactly once, by observation order, so a
// second distinct "yes" delegation pairs with the second final, never the
// first); otherwise this delegation observes the utterance itself (the
// callback's Resolve needs the final recorded) and remembers the ID so a
// late transcript-done reuses it instead of minting a second sequence.
func (p *registeredNativeProvider) bindDelegatedTurn(turns interface {
	ObserveAndCurrent(string, string) string
}, observed string, callID string) string {
	if turns == nil || observed == "" {
		return ""
	}
	normalized := normalizeDelegatedFinal(observed)
	p.delegMu.Lock()
	turnID, ok := "", false
	if callID != "" {
		turnID, ok = p.delegByCall[callID]
	}
	if !ok && callID != "" {
		if peekedID, peeked := p.peekDelegPendingLocked(func(e delegPendingFinal) bool {
			return !e.final && e.eventID == callID
		}); peeked {
			turnID, ok = peekedID, true
			p.recordDelegReplayLocked("", callID, turnID)
		}
	}
	if !ok {
		if entry, taken := p.takeDelegPendingLocked(func(e delegPendingFinal) bool {
			return e.final && e.text == normalized
		}); taken {
			turnID, ok = entry.turnID, true
			// Pairing retains BOTH identities: this call ID and the
			// paired final's item ID (from the consumed entry).
			p.recordDelegReplayLocked(entry.eventID, callID, turnID)
		}
	}
	if !ok {
		turnID = turns.ObserveAndCurrent(observed, callID)
		if turnID != "" {
			p.recordDelegReplayLocked("", callID, turnID)
			p.addDelegPendingLocked(delegPendingFinal{turnID: turnID, eventID: callID, text: normalized})
		}
	}
	p.delegMu.Unlock()
	if p.onDelegatedTask != nil && callID != "" {
		p.onDelegatedTask(callID, turnID)
	}
	return turnID
}

// answerDelegation runs the registered agent strictly on the host-observed
// caller utterance (never on model-invented arguments without caller speech)
// and returns its answer, or a safe failure code, to the vendor.
func (p *registeredNativeProvider) answerDelegation(ctx context.Context, call ToolCall) {
	p.mu.Lock()
	callback, turns, closed, locale := p.callback, p.turns, p.closed, p.binding.Locale
	p.mu.Unlock()
	responder, ok := p.LiveProviderAdapter.(LiveToolResponder)
	if closed || callback == nil || turns == nil || ctx == nil || !ok {
		return
	}
	callCtx, cancelCall := context.WithCancel(ctx)
	p.registerDelegationCancel(call.ID, cancelCall)
	defer func() {
		p.unregisterDelegationCancel(call.ID)
		cancelCall()
	}()
	code := "caller_speech_not_captured"
	if observed, _ := p.takeHeard(callCtx); observed != "" {
		p.bindDelegatedTurn(turns, observed, call.ID)
		answer, err := callback.Answer(callCtx, observed)
		switch {
		case ctx.Err() != nil:
			return // Teardown: the vendor session is closing.
		case errors.Is(err, context.Canceled) || callCtx.Err() != nil:
			frame := ToolResponseFrame{ID: call.ID, Name: call.Name, Response: map[string]any{"result": nativeInterruptedResult}}
			if p.provider != "gemini" {
				frame.Scheduling = string(live.ToolResponseSchedulingSilent)
			}
			_ = responder.SendToolResponse(frame)
			return
		case err != nil:
			code = "agent_turn_failed"
			var coded cascaded.CodedError
			if errors.As(err, &coded) {
				code = cascaded.SafeFailureCode(coded.Code())
			}
		case strings.TrimSpace(answer) == "":
			code = "agent_turn_failed"
		default:
			frame := ToolResponseFrame{ID: call.ID, Name: call.Name, Response: map[string]any{"result": answer}}
			if p.provider == "gemini" {
				frame.Scheduling = string(live.ToolResponseSchedulingWhenIdle)
			}
			_ = responder.SendToolResponse(frame)
			return
		}
	}
	// A failed or empty turn never lets the vendor improvise: the result is
	// a fixed host line, and the follow-up response may only say it.
	line := nativeFailureLine(locale, code)
	frame := ToolResponseFrame{ID: call.ID, Name: call.Name,
		Response:             map[string]any{"error": code, "result": line},
		FollowUpInstructions: "Say exactly this sentence and nothing else: " + line}
	if p.provider == "gemini" {
		frame.Scheduling = string(live.ToolResponseSchedulingWhenIdle)
	}
	_ = responder.SendToolResponse(frame)
}

// nativeFailureLine is the host-authored sentence spoken for a delegation
// that produced no agent answer.
func nativeFailureLine(locale, code string) string {
	german := strings.HasPrefix(strings.ToLower(locale), "de")
	switch {
	case code == "caller_speech_not_captured" && german:
		return "Entschuldigung, das habe ich nicht verstanden. Bitte sag es noch einmal."
	case code == "caller_speech_not_captured":
		return "Sorry, I didn't catch that. Please say it again."
	case german:
		return "Entschuldigung, das konnte ich gerade nicht erledigen. Bitte versuch es noch einmal."
	default:
		return "Sorry, I couldn't complete that request. Please try again."
	}
}

func (p *registeredNativeProvider) normalizeCallerText(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if p.binding.NormalizeTranscript != nil {
		text = strings.TrimSpace(p.binding.NormalizeTranscript(text))
	}
	return text
}

func (p *registeredNativeProvider) currentHeardEpoch() uint64 {
	p.heardMu.Lock()
	defer p.heardMu.Unlock()
	return p.heardEpoch
}

// takeHeard returns and clears the caller's transcript since the last
// delegated turn. When the vendor's delegation arrives before or during
// transcription it waits for a transcript-done event or a quiet pause after
// the last fragment, bounded by nativeHeardWait.
func (p *registeredNativeProvider) takeHeard(ctx context.Context) (string, bool) {
	return p.takeHeardScoped(ctx, 0, false)
}

func (p *registeredNativeProvider) takeHeardForEpoch(ctx context.Context, expectedEpoch uint64) (string, bool) {
	return p.takeHeardScoped(ctx, expectedEpoch, true)
}

// peekHeard waits for host-observed caller speech without consuming p.heard,
// so built-in native utilities can authorize household actions on real caller
// speech while leaving the transcript available for companion escalation in
// the same turn. Unlike takeHeardForEpoch, it tolerates the initial turn-bind
// epoch bump when the vendor emits ToolCall slightly ahead of InputTranscriptDone;
// barge-in cancels ctx via cancelAllDelegations.
func (p *registeredNativeProvider) peekHeard(ctx context.Context) (string, bool) {
	deadline := time.Now().Add(nativeHeardWait)
	for {
		if ctx.Err() != nil {
			return "", false
		}
		p.heardMu.Lock()
		if ctx.Err() != nil {
			p.heardMu.Unlock()
			return "", false
		}
		heard := strings.TrimSpace(p.heard)
		if heard == "" && p.heardTaken {
			heard = strings.TrimSpace(p.heardObserved)
		}
		now := time.Now()
		settled := heard != "" && (p.heardDone || p.heardTaken || now.Sub(p.heardAt) >= nativeHeardQuiet)
		if settled || !now.Before(deadline) {
			done := p.heardDone
			p.heardMu.Unlock()
			return p.normalizeCallerText(heard), done
		}
		p.heardMu.Unlock()
		select {
		case <-ctx.Done():
			return "", false
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (p *registeredNativeProvider) takeHeardScoped(ctx context.Context, expectedEpoch uint64, checkEpoch bool) (string, bool) {
	deadline := time.Now().Add(nativeHeardWait)
	for {
		if ctx.Err() != nil {
			return "", false
		}
		p.heardMu.Lock()
		if ctx.Err() != nil || (checkEpoch && p.heardEpoch != expectedEpoch) {
			p.heardMu.Unlock()
			return "", false
		}
		heard := strings.TrimSpace(p.heard)
		now := time.Now()
		settled := heard != "" && (p.heardDone || now.Sub(p.heardAt) >= nativeHeardQuiet)
		if settled || !now.Before(deadline) {
			done := p.heardDone
			p.heard, p.heardDone, p.heardTurnID = "", false, ""
			p.heardTaken = heard != ""
			p.heardMu.Unlock()
			return p.normalizeCallerText(heard), done
		}
		p.heardMu.Unlock()
		select {
		case <-ctx.Done():
			return "", false
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// noteSpeaking tracks who is talking from the vendor's events, so a finished background result is spoken only at an
// idle boundary. It returns the oldest pending result when this event is the vendor's turn end (Done) and nobody is
// talking; the caller sends it.
func (p *registeredNativeProvider) noteSpeaking(message *LiveMessage) string {
	p.bgMu.Lock()
	defer p.bgMu.Unlock()
	if len(message.Audio) > 0 || message.OutputTranscript != "" {
		p.vendorSpeaking = true
	}
	if message.InputTranscriptDone {
		p.userSpeaking = false
	}
	if message.Done {
		p.vendorSpeaking, p.userSpeaking = false, false
	}
	if message.Interrupted {
		p.vendorSpeaking, p.userSpeaking = false, true
	}
	if message.Done && !message.Interrupted && !p.vendorSpeaking && !p.userSpeaking && len(p.pendingBg) > 0 {
		next := p.pendingBg[0]
		p.pendingBg = p.pendingBg[1:]
		p.vendorSpeaking = true // The text below starts the vendor's next response.
		return next
	}
	return ""
}

// formatBackgroundResult frames a finished background result as host-authored text the vendor relays once.
func formatBackgroundResult(result string) string {
	return "[Background task finished. Tell the user this result briefly, in their language, without calling tools: " + strings.TrimSpace(result) + "]"
}

// sendBackgroundText hands a background result to the vendor's own text input. It never goes through the public
// SendText, which stays refused so external clients cannot inject instructions.
func (p *registeredNativeProvider) sendBackgroundText(text string) {
	if err := p.LiveProviderAdapter.SendText(formatBackgroundResult(text)); err != nil {
		p.bgMu.Lock()
		p.vendorSpeaking = false
		p.bgMu.Unlock()
		slog.Warn("voiceagent: background result could not be delivered", "provider", p.provider)
	}
}

// deliverBackground speaks a finished background result without interrupting anyone: Deepgram queues it natively;
// the other vendors get it as text when idle, else after their current turn ends (noteSpeaking).
func (p *registeredNativeProvider) deliverBackground(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	if injector, ok := p.LiveProviderAdapter.(LiveAgentMessageInjector); ok {
		err := injector.InjectAgentMessage(text, "queue")
		if err == nil {
			return
		}
		slog.Warn("voiceagent: background result could not be queued; it goes as text", "provider", p.provider, "err", err)
	}
	p.bgMu.Lock()
	if p.vendorSpeaking || p.userSpeaking {
		if len(p.pendingBg) >= nativeBackgroundQueueLimit {
			p.pendingBg = p.pendingBg[1:]
		}
		p.pendingBg = append(p.pendingBg, text)
		p.bgMu.Unlock()
		return
	}
	p.vendorSpeaking = true // The text below starts the vendor's next response.
	p.bgMu.Unlock()
	p.sendBackgroundText(text)
}

// nativeBackgroundTaskLimit bounds concurrently running background tasks of one session.
const nativeBackgroundTaskLimit = 4

func (p *registeredNativeProvider) registerBackgroundTask(id string, cancel context.CancelFunc) bool {
	p.bgMu.Lock()
	defer p.bgMu.Unlock()
	if p.bgStopped || len(p.activeBgTasks) >= nativeBackgroundTaskLimit {
		return false
	}
	if p.activeBgTasks == nil {
		p.activeBgTasks = make(map[string]context.CancelFunc)
	}
	p.activeBgTasks[id] = cancel
	return true
}

func (p *registeredNativeProvider) unregisterBackgroundTask(id string) {
	p.bgMu.Lock()
	delete(p.activeBgTasks, id)
	p.bgMu.Unlock()
}

func (p *registeredNativeProvider) hasBackgroundTasks() bool {
	p.bgMu.Lock()
	defer p.bgMu.Unlock()
	return len(p.activeBgTasks) > 0
}

// cancelBackgroundTasks cancels every running background task; final also drops queued results and refuses new tasks.
func (p *registeredNativeProvider) cancelBackgroundTasks(final bool) {
	p.bgMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(p.activeBgTasks))
	for id, cancel := range p.activeBgTasks {
		cancels = append(cancels, cancel)
		delete(p.activeBgTasks, id)
	}
	if final {
		p.bgStopped = true
		p.pendingBg = nil
	}
	p.bgMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// startBackgroundTask runs Companion work off the vendor's tool call. Like ask_companion it runs strictly on the
// host-observed caller utterance (never on model-authored arguments without caller speech). The vendor gets the
// "running" acknowledgement at once and keeps talking; the answer is spoken later by deliverBackground.
func (p *registeredNativeProvider) startBackgroundTask(ctx context.Context, call ToolCall) {
	p.mu.Lock()
	callback, turns, closed, locale := p.callback, p.turns, p.closed, p.binding.Locale
	p.mu.Unlock()
	responder, ok := p.LiveProviderAdapter.(LiveToolResponder)
	if closed || callback == nil || turns == nil || ctx == nil || !ok {
		return
	}
	refuse := func(code string) {
		line := nativeFailureLine(locale, code)
		_ = responder.SendToolResponse(ToolResponseFrame{ID: call.ID, Name: call.Name,
			Response:             map[string]any{"error": code, "result": line},
			FollowUpInstructions: "Say exactly this sentence and nothing else: " + line})
	}
	taskCtx, cancelTask := context.WithCancel(ctx)
	defer cancelTask()
	observed, _ := p.takeHeard(taskCtx)
	if observed == "" {
		refuse("caller_speech_not_captured")
		return
	}
	taskID := call.ID
	if taskID == "" {
		taskID = "bg-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	if !p.registerBackgroundTask(taskID, cancelTask) {
		refuse("agent_turn_failed")
		return
	}
	defer p.unregisterBackgroundTask(taskID)
	p.bindDelegatedTurn(turns, observed, taskID)
	if err := responder.SendToolResponse(ToolResponseFrame{ID: call.ID, Name: call.Name,
		Response: map[string]any{"status": "running", "task_id": taskID}}); err != nil {
		return
	}
	answer, err := callback.Answer(taskCtx, observed)
	if ctx.Err() != nil || taskCtx.Err() != nil || errors.Is(err, context.Canceled) {
		return // Teardown or barge-in: the task is abandoned, nothing is spoken.
	}
	if err != nil || strings.TrimSpace(answer) == "" {
		code := "agent_turn_failed"
		var coded cascaded.CodedError
		if errors.As(err, &coded) {
			code = cascaded.SafeFailureCode(coded.Code())
		}
		answer = nativeFailureLine(locale, code)
	}
	p.deliverBackground(answer)
}

// wikiHTTPClient is the bounded client for direct wiki and notes calls over
// the shared pooled Gateway transport; redirects are never followed with credentials.
func (p *registeredNativeProvider) wikiHTTPClient() *http.Client {
	p.wikiOnce.Do(func() {
		client := voiceGatewayClient(8 * time.Second)
		p.wikiClient = &client
	})
	return p.wikiClient
}

// answerWiki executes one fast read-only wiki tool directly and returns its answer, or a safe failure code, to the
// vendor. Reads need no Companion turn and no caller-speech binding.
func (p *registeredNativeProvider) answerWiki(call ToolCall) {
	p.mu.Lock()
	ctx, closed, cfg := p.ctx, p.closed, p.binding
	p.mu.Unlock()
	responder, ok := p.LiveProviderAdapter.(LiveToolResponder)
	if closed || ctx == nil || !ok {
		return
	}
	frame := ToolResponseFrame{ID: call.ID, Name: call.Name, Response: p.runWikiTool(ctx, cfg, call)}
	if ctx.Err() != nil {
		return
	}
	if p.provider == "gemini" {
		frame.Scheduling = string(live.ToolResponseSchedulingWhenIdle)
	}
	_ = responder.SendToolResponse(frame)
}

// switchesSpeakLanguage reports whether the vendor's voice can follow a requested language (replyLanguageTool).
func (p *registeredNativeProvider) switchesSpeakLanguage() bool {
	_, ok := p.LiveProviderAdapter.(LiveSpeakLanguageSwitcher)
	return ok
}

// answerReplyLanguage switches the vendor's voice to the language the user asked for and returns the result to
// the vendor. The voice changes before the result goes back, so the answer that follows is spoken by it.
func (p *registeredNativeProvider) answerReplyLanguage(call ToolCall) {
	p.mu.Lock()
	ctx, closed, sessionID := p.ctx, p.closed, p.sessionID
	p.mu.Unlock()
	responder, ok := p.LiveProviderAdapter.(LiveToolResponder)
	switcher, switches := p.LiveProviderAdapter.(LiveSpeakLanguageSwitcher)
	if closed || ctx == nil || !ok || !switches {
		return
	}
	response := switchReplyLanguage(ctx, switcher, sessionID, call.Args)
	if ctx.Err() != nil {
		return
	}
	_ = responder.SendToolResponse(ToolResponseFrame{ID: call.ID, Name: call.Name, Response: response})
}

// wikiRequestBody validates the model's arguments and builds the endpoint's JSON request.
func wikiRequestBody(cfg LiveConfigFrame, call ToolCall) ([]byte, bool) {
	text := func(key string, limit int) (string, bool) {
		value, present := call.Args[key]
		if !present || value == nil {
			return "", true
		}
		str, ok := value.(string)
		str = strings.TrimSpace(str)
		return str, ok && len(str) <= limit
	}
	body := map[string]any{"op": call.Name}
	project, ok := text("project", 128)
	if !ok {
		return nil, false
	}
	if project != "" {
		body["project"] = project
	}
	switch call.Name {
	case nativeWikiSearchTool:
		query, ok := text("query", 512)
		if !ok || query == "" {
			return nil, false
		}
		body["query"] = query
		if raw, present := call.Args["limit"]; present && raw != nil {
			var limit int
			switch n := raw.(type) {
			case float64:
				limit = int(n)
			case int:
				limit = n
			default:
				return nil, false
			}
			body["limit"] = min(max(limit, 1), 10)
		}
	case nativeWikiReadTool:
		page, ok := text("pageSlug", 256)
		if !ok || page == "" {
			return nil, false
		}
		space, ok := text("spaceSlug", 128)
		if !ok {
			return nil, false
		}
		anchor, ok := text("anchor", 256)
		if !ok {
			return nil, false
		}
		body["pageSlug"] = page
		space = firstNonBlank(space, cfg.DefaultSpaceSlug)
		if space == "" {
			return nil, false
		}
		body["spaceSlug"] = space
		if anchor != "" {
			body["anchor"] = anchor
		}
	default:
		return nil, false
	}
	encoded, err := json.Marshal(body)
	return encoded, err == nil
}

// runWikiTool posts one wiki operation to the session's signed wiki endpoint with the registered agent's current
// delegation (bearer, capability lease, signed delegation headers bound to this request). The response is bounded.
func (p *registeredNativeProvider) runWikiTool(ctx context.Context, cfg LiveConfigFrame, call ToolCall) map[string]any {
	failure := func(code string) map[string]any { return map[string]any{"error": code} }
	secret := ""
	if p.sessions != nil && p.sessions.signingSecret != nil {
		secret = strings.TrimSpace(p.sessions.signingSecret())
	}
	if !cfg.wikiToolsAvailable() || secret == "" {
		return failure("wiki_unavailable")
	}
	body, ok := wikiRequestBody(cfg, call)
	if !ok {
		return failure("wiki_arguments_invalid")
	}
	// The delegation's request binding covers the path it is sent to: sign for the wiki endpoint.
	signed := cfg
	signed.AgentEndpoint = cfg.WikiEndpoint
	headers, err := registeredAgentHeaders(signed, secret)(ctx, a2a.RequestContext{
		TargetAgentID: cfg.AgentTargetID, SessionID: firstNonBlank(cfg.AISessionID, cfg.VoiceSessionID), RequestBody: body})
	if err != nil {
		if errors.Is(err, errAuthorizationExpired) {
			return failure("auth_expired")
		}
		return failure("wiki_unavailable")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.WikiEndpoint, bytes.NewReader(body))
	if err != nil {
		return failure("wiki_unavailable")
	}
	request.Header = headers.Clone()
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := p.wikiHTTPClient().Do(request)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return failure("wiki_timeout")
		}
		return failure("wiki_unavailable")
	}
	defer func() { _ = response.Body.Close() }()
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return failure("permission_denied")
	case response.StatusCode == http.StatusNotFound:
		return failure("wiki_not_found")
	case response.StatusCode == http.StatusTooManyRequests:
		return failure("rate_limited")
	case response.StatusCode < 200 || response.StatusCode > 299:
		return failure("wiki_unavailable")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, nativeWikiResponseLimit+1))
	if err != nil {
		return failure("wiki_unavailable")
	}
	if len(data) <= nativeWikiResponseLimit {
		var decoded any
		if json.Unmarshal(data, &decoded) == nil {
			if object, ok := decoded.(map[string]any); ok {
				return object
			}
			return map[string]any{"result": decoded}
		}
	}
	truncated := len(data) > nativeWikiResponseLimit
	if truncated {
		data = data[:nativeWikiResponseLimit]
	}
	return map[string]any{"result": strings.ToValidUTF8(string(data), ""), "truncated": truncated}
}

// modeTurnState rides the context of one mode reasoner turn: the host-observed utterance the turn answers and
// whether its Companion hand-over already ran.
type modeTurnState struct {
	utterance    string
	mu           sync.Mutex
	companionRan bool
}

type modeTurnStateKey struct{}

func modeTurnFrom(ctx context.Context) *modeTurnState {
	state, _ := ctx.Value(modeTurnStateKey{}).(*modeTurnState)
	return state
}

// newPlatformThinkAgent builds the reasoner of a Deepgram or AssemblyAI session in platform think mode: the owner's
// default model mode through the Gateway thinks, and offers the Companion hand-over and the wiki reads as server
// tools it executes in-process. The hand-over runs the registered agent on the turn's host-observed utterance.
func (p *registeredNativeProvider) newPlatformThinkAgent(ctx context.Context, cfg LiveConfigFrame, secret string) (*modeChatAgent, *a2a.Agent, error) {
	client := agentHTTPClient()
	companion, err := a2a.New(a2a.Config{Endpoint: cfg.AgentEndpoint, TargetAgentID: cfg.AgentTargetID, SessionID: firstNonBlank(cfg.AISessionID, cfg.VoiceSessionID),
		HTTPClient: client, Headers: registeredAgentHeaders(cfg, secret), Conversation: cfg.Conversation, TimeZone: cfg.Timezone})
	if err != nil {
		return nil, nil, err
	}
	tools := []ToolDefinitionFrame{companionToolDefinition("blocking")}
	if cfg.wikiToolsAvailable() {
		tools = append(tools, wikiToolDefinitions("blocking")...)
	}
	run := func(ctx context.Context, call ToolCall) (map[string]any, bool) {
		switch call.Name {
		case nativeWikiSearchTool, nativeWikiReadTool:
			return p.runWikiTool(ctx, cfg, call), true
		case nativeCompanionTool:
			return runCompanionHandover(ctx, companion, cfg.Locale), true
		default:
			return nil, false
		}
	}
	agent, err := newModeChatAgent(cfg, tools, run)
	if err != nil {
		return nil, nil, err
	}
	p.warm = gatewayPolicyWarmer(ctx, cfg.AgentEndpoint, client)
	return agent, companion, nil
}

// runCompanionHandover asks the registered agent once per turn, and only on the turn's host-observed utterance:
// never on the model-authored arguments.
func runCompanionHandover(ctx context.Context, companion a2a.TurnStreamer, locale string) map[string]any {
	state := modeTurnFrom(ctx)
	if state == nil || strings.TrimSpace(state.utterance) == "" {
		return map[string]any{"error": "caller_speech_not_captured"}
	}
	state.mu.Lock()
	already := state.companionRan
	state.companionRan = true
	state.mu.Unlock()
	if already {
		return map[string]any{"error": "companion_already_asked"}
	}
	out, err := companion.StreamTurn(ctx, cascaded.AgentInput{Utterance: state.utterance, Locale: locale},
		"speechkit-companion-"+strconv.FormatInt(time.Now().UnixNano(), 36), nil)
	if err != nil {
		code := "agent_turn_failed"
		var coded cascaded.CodedError
		if errors.As(err, &coded) {
			code = cascaded.SafeFailureCode(coded.Code())
		}
		return map[string]any{"error": code}
	}
	if strings.TrimSpace(out.Text) == "" {
		return map[string]any{"error": "agent_turn_failed"}
	}
	return map[string]any{"result": out.Text}
}
