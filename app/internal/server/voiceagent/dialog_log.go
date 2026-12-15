//go:build linux

package voiceagent

import (
	"log/slog"
	"strings"
	"sync/atomic"
	"time"
)

// dialogStats counts what explains how a dialog ended: how many replies the
// session produced, how many of them handed the turn back (expects_reply) and
// what the last decision was. The device decides from expects_reply whether to
// keep listening, so this is the server half of any "the dialog ended after
// one answer" diagnosis. Only the ordered output path writes it; the session
// end reads it after the pumps stopped.
type dialogStats struct {
	turns       atomic.Int64
	followUps   atomic.Int64
	interrupted atomic.Int64
	// lastExpects is 0 before any decided reply, then 1 (false) or 2 (true).
	lastExpects atomic.Int32
	lastRule    atomic.Value // string
	endLogged   atomic.Bool
	// startedAtMs is the wall clock of the start frame (Unix ms); a prepared
	// session idles before it, so its creation time would inflate durations.
	startedAtMs atomic.Int64

	// The signals the session outcome is classified from (classifyOutcome).
	// startAccepted: a valid start frame left standby. providerConnected: the
	// provider leg connected. answered: replies that carried text. userTurns:
	// the caller's final transcripts. clientClosed: the client closed or
	// stopped the session. providerEnded: the provider closed its leg without
	// an error. failure: the first provider failure code of the session.
	startAccepted     atomic.Bool
	providerConnected atomic.Bool
	// answered counts replies that carried text; audioAnswered counts replies
	// that carried audio. They are kept apart so an audio-only reply is a
	// delivered reply, never a text failure (platform-9ph400.1.5).
	answered      atomic.Int64
	audioAnswered atomic.Int64
	userTurns     atomic.Int64
	// turnRecords accumulates the per-turn delivery records of this session.
	turnRecords   turnTracker
	clientClosed  atomic.Bool
	providerEnded atomic.Bool
	failure       atomic.Value // string
	// firstFinalAtMs and firstAudioAtMs (Unix ms) time the caller's first
	// final transcript and the first reply audio sent after it.
	firstFinalAtMs atomic.Int64
	firstAudioAtMs atomic.Int64
}

// Session outcomes, one per session (SessionOutcome.Outcome).
const (
	OutcomeAnswered       = "answered"
	OutcomeStandbyExpired = "standby_expired"
	OutcomeClientClosed   = "client_closed"
	OutcomeProviderIdle   = "provider_idle"
	OutcomeProviderFailed = "provider_failed"
)

// SessionOutcome is the classified end of one voice session: whether the
// person got a reply and, when not, which side ended it. It carries counts,
// durations and fixed codes only, never transcript, audio or free text.
type SessionOutcome struct {
	SessionID string
	Outcome   string
	// EndReason is the session_end wire reason, unchanged for clients.
	EndReason string
	Route     string
	Provider  string
	// FailureCode is the first provider failure code, "" without one.
	FailureCode string
	Turns       int64
	// AnsweredTurns counts textual replies only.
	AnsweredTurns int64
	// AudioTurns counts replies that sent audio; AudioOnlyTurns those without
	// any text. A session counts as answered on either channel.
	AudioTurns     int64
	AudioOnlyTurns int64
	NoInputTurns   int64
	VerifiedTurns  int64
	UserTurns      int64
	Interrupted    int64
	// TurnDeliveries is the per-turn delivery record list (opaque IDs only).
	TurnDeliveries []TurnDelivery
	// ReconciledTurns is ReconcileTurns(TurnDeliveries): the per-turn totals
	// across retry/fallback attempts, computed on the production
	// session-end path (platform-9ph400.1.5 review).
	ReconciledTurns []ReconciledTurn
	// FirstAudioMs runs from the caller's first final transcript to the first
	// reply audio sent after it; -1 when none was sent.
	FirstAudioMs int64
	DurationMs   int64
}

// noteProviderFailure keeps the first provider failure of the session.
func (a *Adapter) noteProviderFailure(code string) {
	if code == "" {
		code = "provider_failed"
	}
	a.dialog.failure.CompareAndSwap(nil, code)
}

// servingProviderName is the provider serving the session right now (its
// failover successor after a handover), normalized; "" without a provider.
func (a *Adapter) servingProviderName() string {
	if a.Provider == nil {
		return ""
	}
	if serving, ok := a.Provider.(interface{ ServingProvider() string }); ok {
		if name := normalizeProviderName(serving.ServingProvider()); name != "" {
			return name
		}
	}
	return normalizeProviderName(a.Provider.Name())
}

// stampTurnContext snapshots the route/provider/execution active now onto
// the tracker, so each turn is stamped with the provider serving that turn.
func (a *Adapter) stampTurnContext() {
	provider := a.servingProviderName()
	execution := ExecutionUnknown
	if provider != "" {
		execution = ExecutionRemote
	}
	a.dialog.turnRecords.setTurnContext(a.routeLabel(), provider, execution)
}

// noteUserFinal counts one final transcript of the caller. turnID is the
// authoritative ID bound to that exact final event at receive time
// (LiveMessage.TurnID); the output pump never re-reads a mutable provider
// sequence, so a delegated final that lands later cannot be mis-bound.
func (a *Adapter) noteUserFinal(turnID string) {
	a.dialog.userTurns.Add(1)
	a.dialog.firstFinalAtMs.CompareAndSwap(0, time.Now().UnixMilli())
	a.dialog.turnRecords.bind(a.logSessionID())
	a.stampTurnContext()
	if turnID != "" {
		a.dialog.turnRecords.startTurnID(turnID)
	} else {
		a.dialog.turnRecords.startTurn()
	}
}

// noteReplyAudio times the first reply audio after the caller's first final.
func (a *Adapter) noteReplyAudio() {
	if a.dialog.firstAudioAtMs.Load() == 0 && a.dialog.firstFinalAtMs.Load() > 0 {
		a.dialog.firstAudioAtMs.CompareAndSwap(0, time.Now().UnixMilli())
	}
	a.dialog.turnRecords.bind(a.logSessionID())
	a.stampTurnContext()
	a.dialog.turnRecords.noteAudio()
}

// deliveryComponents stamps the cost evidence of a turn from its route: a
// plain native realtime turn ("fast") bundles STT, reasoning and TTS into one
// provider charge; every composed or delegated route stays "unknown" here
// because its components settle in their own ledgers (fail-closed, never
// fabricated). Telephony is a separate call family and not applicable to
// in-app voice turns.
func deliveryComponents(route, provider string) (map[string]string, bool) {
	components := map[string]string{
		ComponentSTT: ComponentUnknown, ComponentTTS: ComponentUnknown,
		ComponentLLM: ComponentUnknown, ComponentTelephony: ComponentNotApplicable,
	}
	if route == "fast" && delegatedNativeProvider(normalizeProviderName(provider)) {
		components[ComponentSTT] = ComponentBundled
		components[ComponentTTS] = ComponentBundled
		components[ComponentLLM] = ComponentBundled
		return components, true
	}
	return components, false
}

// stampDeliveries fills only the fields a turn record does not already
// carry: each turn keeps the route/provider/execution/attempt stamped when
// it ran, so a mid-session failover never rewrites earlier turns with the
// session's final provider. Cost evidence is derived per record from its
// own route/provider.
func (a *Adapter) stampDeliveries(records []TurnDelivery) []TurnDelivery {
	route := a.routeLabel()
	provider := a.servingProviderName()
	execution := ExecutionUnknown
	if provider != "" {
		execution = ExecutionRemote
	}
	aiSessionID := ""
	if a.Session != nil {
		aiSessionID = a.Session.AISessionID
	}
	for i := range records {
		records[i].SessionID = a.logSessionID()
		records[i].AISessionID = aiSessionID
		if records[i].Route == "" {
			records[i].Route = route
		}
		if records[i].Provider == "" {
			records[i].Provider = provider
		}
		if records[i].Execution == "" || records[i].Execution == ExecutionUnknown {
			if records[i].Provider != "" || provider != "" {
				// A turn stamped at run time with a provider is remote;
				// an unstamped turn takes the session's serving provider.
				records[i].Execution = execution
				if records[i].Execution == ExecutionUnknown && records[i].Provider != "" {
					records[i].Execution = ExecutionRemote
				}
			}
		}
		if records[i].Components == nil {
			components, bundled := deliveryComponents(records[i].Route, records[i].Provider)
			records[i].Components = components
			records[i].Bundled = bundled
		}
		if records[i].TurnID == "" && a.logSessionID() != "" {
			records[i].TurnID = a.logSessionID() + ":greeting:0"
		}
	}
	return records
}

// classifyOutcome decides the session outcome. A session that answered is
// answered whatever ended it. Otherwise: one that never left standby (or whose
// wake candidate was not confirmed) expired there; a provider failure, or a
// provider that never connected, failed; a client that closed or stopped (a
// DELETE or a dropped connection ends the request as "shutdown") closed it; a
// provider that closed its leg, or an idle or duration limit, ended idle.
// Server-side policy ends (authorization, budget, go-away) count as failed,
// with EndReason telling them apart.
func classifyOutcome(d *dialogStats, endReason string) string {
	failure, _ := d.failure.Load().(string)
	switch {
	case d.answered.Load() > 0 || d.audioAnswered.Load() > 0:
		// Answered on either channel: an audio-only reply is a delivered
		// reply, not a text failure (platform-9ph400.1.5).
		return OutcomeAnswered
	case !d.startAccepted.Load():
		return OutcomeStandbyExpired
	case failure != "" || !d.providerConnected.Load():
		return OutcomeProviderFailed
	case d.clientClosed.Load() || endReason == "client_gone" || endReason == "client" || endReason == "shutdown":
		return OutcomeClientClosed
	case d.providerEnded.Load() || endReason == "idle" || endReason == "max_duration":
		return OutcomeProviderIdle
	default:
		return OutcomeProviderFailed
	}
}

// routeLabel names the route of this session for logs: the registered
// kombify-agent route ("agent"), an own endpoint ("direct") or the plain
// realtime Voice Agent ("fast").
func (a *Adapter) routeLabel() string {
	if a.Session == nil {
		return "unknown"
	}
	switch {
	case a.Session.VoiceAgentBinding.DirectEndpoint != nil:
		return "direct"
	case a.Session.VoiceAgentBinding.TargetAgentID != "":
		return "agent"
	default:
		return "fast"
	}
}

func (a *Adapter) logSessionID() string {
	if a.Session == nil {
		return ""
	}
	return a.Session.ID
}

// logDialogTurn records one finished reply: whether it expects an answer and
// which rule decided. No transcript text, only its length. audio reports
// whether the finished reply carried audio, counted apart from text.
func (a *Adapter) logDialogTurn(expects *bool, rule string, replyChars int, audio bool) {
	turn := a.dialog.turns.Add(1)
	if replyChars > 0 {
		a.dialog.answered.Add(1)
	}
	if audio {
		a.dialog.audioAnswered.Add(1)
	}
	label := "none"
	if expects != nil {
		if *expects {
			label = "true"
			a.dialog.followUps.Add(1)
			a.dialog.lastExpects.Store(2)
		} else {
			label = "false"
			a.dialog.lastExpects.Store(1)
		}
	}
	if expects != nil {
		a.dialog.lastRule.Store(rule)
	}
	slog.Info("voiceagent: dialog turn",
		"session_id", a.logSessionID(),
		"route", a.routeLabel(),
		"turn", turn,
		"expects_reply", label,
		"rule", rule,
		"follow_ups", a.dialog.followUps.Load(),
		"reply_chars", replyChars,
	)
}

// logSessionEnd records why the session ended together with the dialog
// counters, once per session.
func (a *Adapter) logSessionEnd(reason string) {
	if !a.dialog.endLogged.CompareAndSwap(false, true) {
		return
	}
	lastExpects := "none"
	switch a.dialog.lastExpects.Load() {
	case 1:
		lastExpects = "false"
	case 2:
		lastExpects = "true"
	}
	lastRule, _ := a.dialog.lastRule.Load().(string)
	var durationMs int64
	if started := a.dialog.startedAtMs.Load(); started > 0 {
		durationMs = time.Now().UnixMilli() - started
	}
	provider := ""
	if a.Provider != nil {
		provider = normalizeProviderName(a.Provider.Name())
	}
	outcome := SessionOutcome{
		SessionID: a.logSessionID(), Outcome: classifyOutcome(&a.dialog, reason), EndReason: reason,
		Route: a.routeLabel(), Provider: provider, Turns: a.dialog.turns.Load(), AnsweredTurns: a.dialog.answered.Load(),
		UserTurns: a.dialog.userTurns.Load(), Interrupted: a.dialog.interrupted.Load(), FirstAudioMs: -1, DurationMs: durationMs,
	}
	outcome.FailureCode, _ = a.dialog.failure.Load().(string)
	if final, audio := a.dialog.firstFinalAtMs.Load(), a.dialog.firstAudioAtMs.Load(); final > 0 && audio >= final {
		outcome.FirstAudioMs = audio - final
	}
	outcome.AudioTurns = a.dialog.audioAnswered.Load()
	// One no-input record when the session accepted a start but no caller
	// final ever arrived; a speaking-first turn already carries no_input.
	deliveries := a.stampDeliveries(a.dialog.turnRecords.bindAndSnapshot(a.logSessionID()))
	if len(deliveries) == 0 && a.dialog.startAccepted.Load() && a.dialog.userTurns.Load() == 0 {
		deliveries = a.stampDeliveries([]TurnDelivery{{
			TurnID: a.logSessionID() + ":greeting:0", Mode: VoiceModeVoiceAgent, Execution: ExecutionUnknown,
			FirstAudioMs: -1, PlaybackEvidence: ComponentUnknown, NoInput: true,
		}})
	}
	outcome.TurnDeliveries = deliveries
	outcome.ReconciledTurns = ReconcileTurns(deliveries)
	// Session totals derive from the RECONCILED turns, never the raw
	// attempts: a failover turn's failed and successor attempts are one
	// turn, so counting raw attempts would inflate audio-only, no-input
	// and verified totals per attempt instead of per turn.
	for _, d := range outcome.ReconciledTurns {
		if d.AudioReply && !d.TextReply {
			outcome.AudioOnlyTurns++
		}
		for _, stage := range d.Stages {
			switch stage {
			case StageNoInput:
				outcome.NoInputTurns++
			case StageVerifiedAction:
				outcome.VerifiedTurns++
			}
		}
	}
	if a.OnOutcome != nil {
		a.OnOutcome(outcome)
	}
	slog.Info("voiceagent: session end",
		"session_id", a.logSessionID(),
		"route", a.routeLabel(),
		"provider", provider,
		"reason", reason,
		"outcome", outcome.Outcome,
		"failure", outcome.FailureCode,
		"answered", outcome.AnsweredTurns,
		"user_turns", outcome.UserTurns,
		"first_audio_ms", outcome.FirstAudioMs,
		"turns", a.dialog.turns.Load(),
		"follow_ups", a.dialog.followUps.Load(),
		"interrupted", a.dialog.interrupted.Load(),
		"last_expects_reply", lastExpects,
		"last_rule", lastRule,
		"duration_ms", durationMs,
	)
}

// globalLimitRetryAfter is the Retry-After (seconds) of a refusal at the
// global abuse ceiling (platform/standards/API-FIRST-STANDARD.md §18.4).
const globalLimitRetryAfter = "30"

// serviceCapacityMessage is the sentence for a refusal at the global abuse
// ceiling: an overall service limit, never a missing right of the account.
func serviceCapacityMessage(locale string) string {
	tag := strings.ToLower(strings.TrimSpace(locale))
	switch {
	case strings.HasPrefix(tag, "de"):
		return "Der Sprachdienst ist gerade insgesamt ausgelastet. Versuche es gleich noch einmal."
	case strings.HasPrefix(tag, "es"):
		return "El servicio de voz está al límite de su capacidad. Inténtalo de nuevo en un momento."
	default:
		return "The voice service is at its overall capacity right now. Try again in a moment."
	}
}
