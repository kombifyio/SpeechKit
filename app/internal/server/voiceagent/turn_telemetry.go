//go:build linux

package voiceagent

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Per-turn voice delivery telemetry (platform-9ph400.1.5, AP08.3).
//
// One TurnDelivery per voice turn records which delivery stages were actually
// observed, counted separately for text and for audio, so an audio-only reply
// is never reported as a text failure and never as a proven completion.
// Records carry opaque session/turn/task IDs only: no transcript, no audio and
// no user identity ever enters this type, so it is safe to join against the
// provider usage ledger (Cloud tool_usage_events metadata, Gateway credit
// settlements) by turn_id/task_id and to mirror to product analytics.
//
// Evidence rules are fail-closed: playback_confirmed needs named playback
// evidence, verified_action needs named verification evidence, and a missing
// cost or playback fact stays "unknown" instead of being fabricated.

const (
	// VoiceModeVoiceAgent is the only mode this server-side producer emits.
	// Dictation and Assist have their own producers and never merge into it:
	// reconciliation groups by mode first.
	VoiceModeVoiceAgent = "voice_agent"
	VoiceModeDictation  = "dictation"
	VoiceModeAssist     = "assist"
)

// Delivery stages, in the order a turn passes them.
const (
	StageNoInput                = "no_input"
	StageInputAccepted          = "input_accepted"
	StageFirstAudioSent         = "first_audio_sent"
	StagePlaybackConfirmed      = "playback_confirmed"
	StageDeliberateInterruption = "deliberate_interruption"
	StageCompletion             = "completion"
	StageVerifiedAction         = "verified_action"
)

// Execution placements. Local/on-device execution is counted distinctly from
// remote execution and is never billed as provider usage.
const (
	ExecutionRemote  = "remote"
	ExecutionLocal   = "local"
	ExecutionUnknown = "unknown"
)

// Per-component cost evidence. A component is counted only when it was billed
// separately; a native realtime turn bundles STT/reasoning/TTS into one
// provider charge that is counted once; local execution is not provider cost.
const (
	ComponentBilledSeparately = "billed_separately"
	ComponentBundled          = "bundled"
	ComponentLocal            = "local"
	ComponentNotApplicable    = "not_applicable"
	ComponentUnknown          = "unknown"
)

// Component names used in TurnDelivery.Components.
const (
	ComponentSTT       = "stt"
	ComponentTTS       = "tts"
	ComponentLLM       = "llm"
	ComponentTelephony = "telephony"
)

var opaqueVoiceID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// TurnDelivery is the observed delivery record of one voice turn. Counts and
// durations only; FirstAudioMs is -1 while no first-audio time was observed.
type TurnDelivery struct {
	SessionID string
	// AISessionID is the upstream assistant conversation the turn belongs to, when
	// the session has one; it is the join key to the AI usage ledger.
	AISessionID string
	TurnID      string
	// TaskID is the opaque delegated task of the turn, "" when the turn ran
	// without one. It is never derived from transcript content.
	TaskID string
	// ExtraTaskIDs holds further delegated tasks of the same turn (the first
	// task stays in TaskID for compatibility); a task that arrives after the
	// turn was already reported attaches here without re-reporting the turn.
	ExtraTaskIDs []string
	Mode         string
	Route        string
	Provider     string
	// Execution is remote, local or unknown placement of this turn.
	Execution string

	NoInput                bool
	InputAccepted          bool
	FirstAudioSent         bool
	PlaybackConfirmed      bool
	DeliberateInterruption bool
	Completion             bool
	VerifiedAction         bool

	// PlaybackEvidence names the observed playback confirmation; it must be
	// non-empty and not "unknown" wherever PlaybackConfirmed is true.
	PlaybackEvidence string
	// VerifiedEvidence names the verification behind VerifiedAction (for
	// example a completed turn receipt); empty without one.
	VerifiedEvidence string

	// TextReply and AudioReply count the two reply channels separately.
	TextReply  bool
	AudioReply bool
	// AudioOnly is derived at finish time: an audio reply without text.
	AudioOnly bool
	// TextChars is the reply text length only, never the text itself.
	TextChars int
	// FirstAudioMs runs from the accepted input to the first reply audio;
	// -1 when unknown.
	FirstAudioMs int64

	// Attempt numbers retries/fallbacks of the same turn: 0 is the first
	// attempt, each retry or fallback serving the same turn increments it.
	Attempt  int
	Fallback bool

	// Bundled marks a native realtime turn whose provider charges one
	// bundled total for STT, reasoning and TTS.
	Bundled bool
	// Components maps stt/tts/llm/telephony to their cost evidence.
	Components map[string]string
}

// Stages lists the observed stages in canonical order.
func (d TurnDelivery) Stages() []string {
	stages := make([]string, 0, 7)
	if d.NoInput {
		stages = append(stages, StageNoInput)
	}
	if d.InputAccepted {
		stages = append(stages, StageInputAccepted)
	}
	if d.FirstAudioSent {
		stages = append(stages, StageFirstAudioSent)
	}
	if d.PlaybackConfirmed {
		stages = append(stages, StagePlaybackConfirmed)
	}
	if d.DeliberateInterruption {
		stages = append(stages, StageDeliberateInterruption)
	}
	if d.Completion {
		stages = append(stages, StageCompletion)
	}
	if d.VerifiedAction {
		stages = append(stages, StageVerifiedAction)
	}
	return stages
}

func validComponentEvidence(value string) bool {
	switch value {
	case ComponentBilledSeparately, ComponentBundled, ComponentLocal, ComponentNotApplicable, ComponentUnknown:
		return true
	}
	return false
}

// Validate fails closed on any record that would fabricate evidence or carry
// content. The record type has no transcript/audio/identity fields by
// construction; this checks the evidence invariants and ID shapes.
func (d TurnDelivery) Validate() error {
	if !opaqueVoiceID.MatchString(d.TurnID) {
		return errors.New("voiceagent: turn delivery turn_id is invalid")
	}
	if d.TaskID != "" && !opaqueVoiceID.MatchString(d.TaskID) {
		return errors.New("voiceagent: turn delivery task_id is invalid")
	}
	for _, extra := range d.ExtraTaskIDs {
		if !opaqueVoiceID.MatchString(extra) {
			return errors.New("voiceagent: turn delivery task_id is invalid")
		}
	}
	if d.SessionID != "" && !opaqueVoiceID.MatchString(d.SessionID) {
		return errors.New("voiceagent: turn delivery session_id is invalid")
	}
	if d.AISessionID != "" && !opaqueVoiceID.MatchString(d.AISessionID) {
		return errors.New("voiceagent: turn delivery ai_session_id is invalid")
	}
	switch d.Mode {
	case VoiceModeVoiceAgent, VoiceModeDictation, VoiceModeAssist:
	default:
		return fmt.Errorf("voiceagent: turn delivery mode %q is invalid", d.Mode)
	}
	switch d.Execution {
	case ExecutionRemote, ExecutionLocal, ExecutionUnknown:
	default:
		return fmt.Errorf("voiceagent: turn delivery execution %q is invalid", d.Execution)
	}
	if d.PlaybackConfirmed && (d.PlaybackEvidence == "" || d.PlaybackEvidence == ComponentUnknown) {
		return errors.New("voiceagent: playback_confirmed without playback evidence")
	}
	if d.VerifiedAction && d.VerifiedEvidence == "" {
		return errors.New("voiceagent: verified_action without verification evidence")
	}
	if d.Attempt < 0 {
		return errors.New("voiceagent: turn delivery attempt is negative")
	}
	if d.TextChars < 0 {
		return errors.New("voiceagent: turn delivery text_chars is negative")
	}
	if d.AudioOnly && (!d.AudioReply || d.TextReply) {
		return errors.New("voiceagent: audio_only requires an audio reply without a text reply")
	}
	for name, evidence := range d.Components {
		if !validComponentEvidence(evidence) {
			return fmt.Errorf("voiceagent: turn delivery component %q evidence %q is invalid", name, evidence)
		}
		if evidence == ComponentBilledSeparately && d.Execution == ExecutionLocal {
			return errors.New("voiceagent: local execution cannot bill a component separately")
		}
	}
	return nil
}

// ReconciledTurn is the per-turn total across its retry and fallback attempts.
type ReconciledTurn struct {
	Mode        string
	TurnID      string
	SessionID   string
	AISessionID string
	Route       string
	// Provider is the provider of the highest attempt; Providers lists every
	// distinct attempt provider in first-seen order, preserving failover
	// attribution instead of overwriting the failed attempt.
	Provider  string
	Providers []string
	Execution string
	// MaxAttempt is the highest attempt number; Fallback is true when the
	// turn ran on more than one attempt or any attempt was a fallback.
	MaxAttempt   int
	Fallback     bool
	TextChars    int
	FirstAudioMs int64
	Components   map[string]string
	TaskIDs      []string
	Attempts     int
	Stages       []string
	// BilledSeparately counts, per component, the distinct attempts that
	// were billed separately. A repeated report of the same attempt (a
	// retry of the telemetry itself) counts once.
	BilledSeparately map[string]int
	// BundledCounted reports whether the one bundled native total stands
	// counted for this turn; it is counted once however many attempts ran.
	BundledCounted bool
	// LocalAttempts counts distinct local attempts, kept apart from billed
	// provider components.
	LocalAttempts int
	// UnknownComponents lists components whose cost evidence stayed unknown;
	// they contribute no counted cost.
	UnknownComponents []string
	PlaybackConfirmed bool
	VerifiedAction    bool
	PlaybackEvidence  string
	VerifiedEvidence  string
	TextReply         bool
	AudioReply        bool
}

// ReconcileTurns merges the attempts of each turn into one reconciled total.
// Modes never merge: a dictation, assist and voice_agent turn that share an
// opaque ID stay three records. Invalid records fail closed (skipped), and
// playback/verified stages survive only with their evidence.
func ReconcileTurns(records []TurnDelivery) []ReconciledTurn {
	type key struct{ mode, turn string }
	groups := map[key]*ReconciledTurn{}
	seenAttempt := map[key]map[int]struct{}{}
	seenTask := map[key]map[string]struct{}{}
	unknown := map[key]map[string]struct{}{}
	stageSeen := map[key]map[string]struct{}{}

	for _, d := range records {
		if err := d.Validate(); err != nil {
			continue
		}
		k := key{d.Mode, d.TurnID}
		out, ok := groups[k]
		if !ok {
			out = &ReconciledTurn{Mode: d.Mode, TurnID: d.TurnID, BilledSeparately: map[string]int{}, Components: map[string]string{}, FirstAudioMs: -1}
			groups[k] = out
			seenAttempt[k] = map[int]struct{}{}
			seenTask[k] = map[string]struct{}{}
			unknown[k] = map[string]struct{}{}
			stageSeen[k] = map[string]struct{}{}
		}
		for _, taskID := range append([]string{d.TaskID}, d.ExtraTaskIDs...) {
			if taskID == "" {
				continue
			}
			if _, dup := seenTask[k][taskID]; !dup {
				seenTask[k][taskID] = struct{}{}
				out.TaskIDs = append(out.TaskIDs, taskID)
			}
		}
		if out.SessionID == "" {
			out.SessionID = d.SessionID
		}
		if out.AISessionID == "" {
			out.AISessionID = d.AISessionID
		}
		if d.Provider != "" {
			found := false
			for _, p := range out.Providers {
				if p == d.Provider {
					found = true
					break
				}
			}
			if !found {
				out.Providers = append(out.Providers, d.Provider)
			}
		}
		if d.Attempt >= out.MaxAttempt {
			out.MaxAttempt = d.Attempt
			if d.Provider != "" {
				out.Provider = d.Provider
			}
			if d.Route != "" {
				out.Route = d.Route
			}
			if d.Execution != "" {
				out.Execution = d.Execution
			}
		}
		if d.Fallback {
			out.Fallback = true
		}
		if _, dup := seenAttempt[k][d.Attempt]; dup {
			// A re-report of the same attempt: stages still merge below,
			// but its costs never count twice.
			for _, s := range d.Stages() {
				stageSeen[k][s] = struct{}{}
			}
			continue
		}
		seenAttempt[k][d.Attempt] = struct{}{}
		out.Attempts++
		out.TextChars += d.TextChars
		if d.FirstAudioMs >= 0 && (out.FirstAudioMs <= 0 || d.FirstAudioMs < out.FirstAudioMs) {
			out.FirstAudioMs = d.FirstAudioMs
		}
		for _, s := range d.Stages() {
			stageSeen[k][s] = struct{}{}
		}
		out.TextReply = out.TextReply || d.TextReply
		out.AudioReply = out.AudioReply || d.AudioReply
		if d.PlaybackConfirmed {
			out.PlaybackConfirmed = true
			out.PlaybackEvidence = d.PlaybackEvidence
		}
		if d.VerifiedAction {
			out.VerifiedAction = true
			out.VerifiedEvidence = d.VerifiedEvidence
		}
		if d.Execution == ExecutionLocal {
			out.LocalAttempts++
		}
		rank := func(e string) int {
			switch e {
			case ComponentBilledSeparately:
				return 4
			case ComponentBundled:
				return 3
			case ComponentLocal:
				return 2
			case ComponentNotApplicable:
				return 1
			default:
				return 0
			}
		}
		for name, evidence := range d.Components {
			if rank(evidence) > rank(out.Components[name]) {
				out.Components[name] = evidence
			}
			switch evidence {
			case ComponentBilledSeparately:
				out.BilledSeparately[name]++
			case ComponentBundled:
				out.BundledCounted = true
			case ComponentUnknown:
				unknown[k][name] = struct{}{}
			}
		}
		if d.Bundled {
			out.BundledCounted = true
		}
	}
	ordered := make([]key, 0, len(groups))
	for k := range groups {
		ordered = append(ordered, k)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].mode != ordered[j].mode {
			return ordered[i].mode < ordered[j].mode
		}
		return ordered[i].turn < ordered[j].turn
	})
	result := make([]ReconciledTurn, 0, len(ordered))
	for _, k := range ordered {
		out := groups[k]
		for _, stage := range []string{StageNoInput, StageInputAccepted, StageFirstAudioSent, StagePlaybackConfirmed, StageDeliberateInterruption, StageCompletion, StageVerifiedAction} {
			if _, ok := stageSeen[k][stage]; ok {
				out.Stages = append(out.Stages, stage)
			}
		}
		for name := range unknown[k] {
			if _, billed := out.BilledSeparately[name]; !billed && !out.BundledCounted {
				out.UnknownComponents = append(out.UnknownComponents, name)
			}
		}
		sort.Strings(out.UnknownComponents)
		sort.Strings(out.TaskIDs)
		if out.Attempts > 1 {
			out.Fallback = true
		}
		result = append(result, *out)
	}
	return result
}

// BoundedIDs dedupes opaque IDs, drops malformed ones and caps the list for
// ledger metadata; overflow is the number of valid IDs beyond the cap.
func BoundedIDs(ids []string, limit int) (bounded []string, overflow int) {
	seen := map[string]struct{}{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || !opaqueVoiceID.MatchString(id) {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if len(bounded) < limit {
			bounded = append(bounded, id)
		} else {
			overflow++
		}
	}
	return bounded, overflow
}

// turnTracker accumulates the observed stages of the current turn. The
// adapter's ordered output path and the audio write path both touch it, so it
// carries its own lock; completed records are immutable copies.
// TurnTaskBinding pairs a turn with the delegated tasks newly reported for
// it in one settlement segment. A binding in a late list pairs a task that
// arrived after its turn was already reported: the turn itself is not
// re-reported (no double count), only the task joins by its turn_id.
type TurnTaskBinding struct {
	TurnID  string
	TaskIDs []string
}

type turnTracker struct {
	mu             sync.Mutex
	sessionID      string
	seq            int64
	syntheticSeq   int64
	current        *TurnDelivery
	currentInputMs int64
	completed      []TurnDelivery
	verified       map[string]string
	// route/provider/execution snapshot stamped onto the turn that is active
	// when the turn starts, so a mid-session failover never rewrites earlier
	// turns retrospectively (platform-9ph400.1.5 review).
	route     string
	provider  string
	execution string
	// attempt is the session's current retry/fallback attempt; each real
	// failover increments it and turns started afterwards carry it.
	attempt int
	// reportedTurns/reportedTasks mark IDs already handed to a settled
	// usage segment, so a renewal reports only its own delta (never a
	// cumulative total that would double-count settled turns).
	reportedTurns map[string]struct{}
	reportedTasks map[string]struct{}
	// pendingStaleDoneTurns holds, in order, the turn IDs of replies that
	// were superseded (interrupted or overtaken by a newer final) after
	// their reply audio/text started — or after a deliberate interruption
	// whose audio was muted before delivery — but before the provider
	// Done for them arrived. That Done is still in flight: when it lands
	// it must be consumed as stale instead of finishing the successor
	// turn that is current by then (platform-9ph400.1.5, rounds 6-7).
	pendingStaleDoneTurns []string
}

func newTurnTracker() *turnTracker {
	return &turnTracker{verified: map[string]string{}, reportedTurns: map[string]struct{}{}, reportedTasks: map[string]struct{}{}}
}

// bind records the server session ID used to stamp opaque turn IDs
// ("{session}:{seq}", the same shape as turn receipts). The adapter binds it
// on every touch; an unbound tracker leaves IDs blank rather than inventing
// them, and the record then fails validation downstream (fail-closed).
func (t *turnTracker) bind(sessionID string) {
	if sessionID == "" {
		return
	}
	t.mu.Lock()
	if t.sessionID == "" {
		t.sessionID = sessionID
	}
	t.mu.Unlock()
}

func (t *turnTracker) turnIDLocked() string {
	if t.sessionID == "" {
		return ""
	}
	return fmt.Sprintf("%s:%d", t.sessionID, t.seq)
}

// syntheticTurnIDLocked mints a speaking-first/greeting turn ID with a
// distinct prefix, so it can never collide with an authoritative
// "{session}:1" receipt ID.
func (t *turnTracker) syntheticTurnIDLocked() string {
	if t.sessionID == "" {
		return ""
	}
	t.syntheticSeq++
	return fmt.Sprintf("%s:greeting:%d", t.sessionID, t.syntheticSeq)
}

func isSyntheticTurnID(id string) bool { return strings.Contains(id, ":greeting:") }

// setTurnContext records the route/provider/execution active now; turns
// started afterwards are stamped with it, earlier turns keep theirs.
func (t *turnTracker) setTurnContext(route, provider, execution string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if route != "" {
		t.route = route
	}
	if provider != "" {
		t.provider = provider
	}
	if execution != "" {
		t.execution = execution
	}
}

// noteFailover records a real provider failover with true attempt
// separation: the failed attempt is closed and preserved verbatim (its own
// provider/component evidence), then a NEW attempt record for the same turn
// opens with the incremented attempt and the successor's evidence. The
// failed attempt is never mutated in place.
func (t *turnTracker) noteFailover(provider string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var prev *TurnDelivery
	if t.current != nil {
		saved := *t.current
		prev = &saved
		// Close the failed attempt without completion; its stages, provider
		// and components stand as observed.
		t.finishLocked(false)
	}
	t.attempt++
	if provider != "" {
		t.provider = provider
	}
	if prev != nil {
		next := t.newCurrentLocked(prev.InputAccepted)
		next.TurnID = prev.TurnID
		next.TaskID = prev.TaskID
		next.ExtraTaskIDs = append([]string(nil), prev.ExtraTaskIDs...)
		next.SessionID = prev.SessionID
		next.AISessionID = prev.AISessionID
		t.current = next
		// Preserve the input timing of the replayed turn.
		t.currentInputMs = time.Now().UnixMilli()
		if prev.FirstAudioMs >= 0 && prev.InputAccepted {
			// Timing restarts from the replay; keep unknown until successor audio.
			t.current.FirstAudioMs = -1
		}
	}
}

func (t *turnTracker) executionLocked() string {
	if t.execution != "" {
		return t.execution
	}
	return ExecutionUnknown
}

func (t *turnTracker) newCurrentLocked(inputAccepted bool) *TurnDelivery {
	d := &TurnDelivery{
		TurnID: t.turnIDLocked(), Mode: VoiceModeVoiceAgent, Route: t.route,
		Provider: t.provider, Execution: t.executionLocked(),
		FirstAudioMs: -1, PlaybackEvidence: ComponentUnknown, InputAccepted: inputAccepted,
		Attempt: t.attempt, Fallback: t.attempt > 0,
	}
	components, bundled := deliveryComponents(d.Route, d.Provider)
	d.Components = components
	d.Bundled = bundled
	return d
}

// startTurn begins a turn for an accepted user final. A split utterance (a
// further final before any reply) continues the same turn; a final after a
// reply started a new turn.
func (t *turnTracker) startTurn() {
	t.startTurnSeq(0)
}

// startTurnSeq is startTurn bound to the authoritative native final sequence
// (final_turn.go / the turn-receipt turn ID): telemetry turn IDs always use
// that sequence, so receipt `session:N` and telemetry `session:N` agree even
// when consecutive finals merge into one turn (the merged turn takes the
// latest final's identity, exactly like the native receipt binding). A zero
// sequence keeps the tracker's own counter for non-native routes.
func (t *turnTracker) startTurnSeq(seq int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.startTurnIDLocked(seq, "")
}

func (t *turnTracker) startTurnIDLocked(seq int64, turnID string) {
	if seq > 0 && seq > t.seq {
		t.seq = seq
	}
	if turnID == "" && seq > 0 {
		turnID = t.turnIDLocked()
	}
	if t.current != nil && !t.current.AudioReply && !t.current.TextReply && !t.current.DeliberateInterruption {
		t.current.InputAccepted = true
		if turnID != "" {
			t.current.TurnID = turnID
		} else if seq <= 0 {
			// Non-native route: keep the tracker's own counter identity,
			// advancing it only when this turn has no ID yet.
			if t.current.TurnID == "" || isSyntheticTurnID(t.current.TurnID) {
				t.seq++
				t.current.TurnID = t.turnIDLocked()
			}
		}
		t.currentInputMs = time.Now().UnixMilli()
		return
	}
	t.notePendingStaleDoneLocked()
	t.finishLocked(false)
	if seq <= 0 && turnID == "" {
		t.seq++
	}
	t.current = t.newCurrentLocked(true)
	if turnID != "" {
		t.current.TurnID = turnID
	}
	t.currentInputMs = time.Now().UnixMilli()
}

// startTurnID begins/continues a turn bound to the exact authoritative turn
// ID carried by its event (never a mutable sequence re-read in the pump).
func (t *turnTracker) startTurnID(turnID string) {
	if turnID == "" {
		t.startTurn()
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.startTurnIDLocked(0, turnID)
}

func (t *turnTracker) ensureCurrentLocked() {
	if t.current == nil {
		// Speaking-first/greeting turn: synthetic ID, never "{session}:N".
		t.current = t.newCurrentLocked(false)
		t.current.TurnID = t.syntheticTurnIDLocked()
	}
}

// noteAudio records reply audio of the current turn (starting a
// speaking-first turn when none has input yet).
func (t *turnTracker) noteAudio() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureCurrentLocked()
	now := time.Now().UnixMilli()
	if !t.current.AudioReply {
		t.current.AudioReply = true
		t.current.FirstAudioSent = true
		if t.currentInputMs > 0 && now >= t.currentInputMs {
			t.current.FirstAudioMs = now - t.currentInputMs
		}
	}
}

// noteText records reply text of the current turn by length only.
func (t *turnTracker) noteText(chars int) {
	if chars <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureCurrentLocked()
	t.current.TextReply = true
	t.current.TextChars += chars
	// Recompute audio_only at finish; keep it consistent meanwhile.
	t.current.AudioOnly = t.current.AudioReply && !t.current.TextReply
}

func addTaskLocked(d *TurnDelivery, taskID string) {
	if d.TaskID == "" {
		d.TaskID = taskID
		return
	}
	if d.TaskID == taskID {
		return
	}
	for _, existing := range d.ExtraTaskIDs {
		if existing == taskID {
			return
		}
	}
	d.ExtraTaskIDs = append(d.ExtraTaskIDs, taskID)
}

// noteTaskID binds the opaque delegated task of the current turn; further
// tasks of the same turn accumulate in ExtraTaskIDs. When no turn is in
// flight the task attaches to the most recent completed turn as a late task
// (reported paired with that turn_id, without re-reporting the turn).
func (t *turnTracker) noteTaskID(taskID string) {
	t.bindTask(taskID, "")
}

// bindTask binds a delegated task to the exact authoritative turn ID carried
// with its delegation event. An empty turnID falls back to the current (or
// most recent completed) turn.
func (t *turnTracker) bindTask(taskID, turnID string) {
	if taskID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if turnID != "" {
		if t.current != nil && t.current.TurnID == turnID {
			addTaskLocked(t.current, taskID)
			return
		}
		if t.current != nil && isSyntheticTurnID(t.current.TurnID) && !t.current.AudioReply && !t.current.TextReply {
			t.current.TurnID = turnID
			t.current.InputAccepted = true
			addTaskLocked(t.current, taskID)
			return
		}
		// Exact completed match (e.g. a failover attempt already closed, or
		// a late task for a settled turn): attach to the last matching record.
		for i := len(t.completed) - 1; i >= 0; i-- {
			if t.completed[i].TurnID == turnID {
				// If a successor attempt for the same turn is in flight,
				// the task belongs to the in-flight attempt instead.
				if t.current != nil && t.current.TurnID == turnID {
					addTaskLocked(t.current, taskID)
					return
				}
				addTaskLocked(&t.completed[i], taskID)
				return
			}
		}
		if t.current != nil && (t.current.AudioReply || t.current.TextReply || t.current.DeliberateInterruption) {
			t.notePendingStaleDoneLocked()
			t.finishLocked(false)
		} else if t.current != nil {
			// A pre-final placeholder for a different turn: close it so the
			// authoritative turn starts cleanly instead of inheriting it.
			t.finishLocked(false)
		}
		t.current = t.newCurrentLocked(true)
		t.current.TurnID = turnID
		t.currentInputMs = time.Now().UnixMilli()
		addTaskLocked(t.current, taskID)
		return
	}
	if t.current != nil {
		addTaskLocked(t.current, taskID)
		return
	}
	if len(t.completed) > 0 {
		addTaskLocked(&t.completed[len(t.completed)-1], taskID)
		return
	}
	t.ensureCurrentLocked()
	addTaskLocked(t.current, taskID)
}

// noteInterruption records a deliberate interruption: only a barge-in or a
// client cancel while a reply was actually playing counts, never an idle
// acknowledgement.
func (t *turnTracker) noteInterruption(deliberate bool) {
	if !deliberate {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.current == nil {
		return
	}
	t.current.DeliberateInterruption = true
}

// noteVerified records turn-receipt completion evidence for a turn ID. It
// applies to the current turn, to a later snapshot, and — when the evidence
// arrives after finishLocked already closed the record — reconciles the
// matching completed record in place by its authoritative turn ID, never a
// later turn. An unmatched ID simply never verifies a record instead of
// verifying a wrong one.
func (t *turnTracker) noteVerified(turnID, evidence string) {
	if turnID == "" || evidence == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.verified == nil {
		t.verified = map[string]string{}
	}
	t.verified[turnID] = evidence
	// Strictly one exact record: the in-flight one if it matches, otherwise
	// the first completed record with this exact turn ID. Never fan out to
	// multiple records that happen to share an ID (attempts of one turn
	// reconcile through the verified map at finish time).
	if t.current != nil && t.current.TurnID == turnID && !isSyntheticTurnID(turnID) {
		t.current.VerifiedAction = true
		t.current.VerifiedEvidence = evidence
		return
	}
	for i := range t.completed {
		if t.completed[i].TurnID == turnID {
			t.completed[i].VerifiedAction = true
			t.completed[i].VerifiedEvidence = evidence
			break
		}
	}
}

// notePendingStaleDoneLocked records that the current turn is being
// superseded before its provider Done arrived: exactly one Done for it is
// still in flight. A turn whose reply started (audio or text) qualifies, and
// so does a deliberately interrupted turn whose reply audio was muted
// before delivery (no audio/text ever recorded): its Done is equally still
// in flight. A turn with neither has no response in flight, so nothing is
// recorded for it. Caller holds t.mu.
func (t *turnTracker) notePendingStaleDoneLocked() {
	if t.current == nil || (!t.current.AudioReply && !t.current.TextReply && !t.current.DeliberateInterruption) {
		return
	}
	t.pendingStaleDoneTurns = append(t.pendingStaleDoneTurns, t.current.TurnID)
}

// consumeStaleDone reports whether a provider Done belongs to a superseded
// turn rather than the current one, consuming it as stale so the caller
// finishes and retires NOTHING. A Done carrying an explicit turn ID only
// ever finishes the turn with that exact ID. A bare Done with no ID is
// consumed as the oldest pending stale Done whenever one is pending —
// even if the successor turn has already started streaming its own reply:
// provider Dones arrive in turn order, so the oldest pending stale Done is
// still the first Done in flight, and a bare Done belonging to the
// successor can only follow it. With no stale Done pending, a bare Done is
// the current turn's own (possibly empty) Done and finishes it as before.
func (t *turnTracker) consumeStaleDone(doneTurnID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if doneTurnID != "" {
		if t.current != nil && t.current.TurnID == doneTurnID {
			return false
		}
		for i, pending := range t.pendingStaleDoneTurns {
			if pending == doneTurnID {
				t.pendingStaleDoneTurns = append(t.pendingStaleDoneTurns[:i], t.pendingStaleDoneTurns[i+1:]...)
				break
			}
		}
		return true
	}
	if len(t.pendingStaleDoneTurns) == 0 {
		return false
	}
	t.pendingStaleDoneTurns = t.pendingStaleDoneTurns[1:]
	return true
}

// finishLocked closes the current turn into the completed list. Completion
// is only ever a normally delivered reply: a deliberately interrupted reply
// or an empty accepted-input termination (no text and no audio delivered)
// never receives it, whatever the caller asked for.
func (t *turnTracker) finishLocked(completion bool) string {
	if t.current == nil {
		return ""
	}
	d := *t.current
	d.Completion = completion && !d.DeliberateInterruption && (d.TextReply || d.AudioReply)
	d.NoInput = !d.InputAccepted
	d.AudioOnly = d.AudioReply && !d.TextReply
	if evidence, ok := t.verified[d.TurnID]; ok && d.TurnID != "" {
		d.VerifiedAction = true
		d.VerifiedEvidence = evidence
	}
	t.completed = append(t.completed, d)
	t.current = nil
	t.currentInputMs = 0
	return d.TurnID
}

// finish closes the current turn and returns its turn ID ("" when none was in
// flight); completion marks a normally ended reply.
func (t *turnTracker) finish(completion bool) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.finishLocked(completion)
}

// replyStartedAudio reports whether the current turn already sent reply
// audio, for the text/audio accounting at the turn's Done.
func (t *turnTracker) replyStartedAudio() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.current != nil && t.current.AudioReply
}

// completionEligible reports whether the current turn delivered a reply
// (text or audio) without a deliberate interruption — the only shape that
// may carry the completion stage.
func (t *turnTracker) completionEligible() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.current != nil && (t.current.TextReply || t.current.AudioReply) && !t.current.DeliberateInterruption
}

// replyStarted reports whether the current turn already carries a reply
// fragment (text or audio); an interruption then cuts a real reply.
func (t *turnTracker) replyStarted() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.current != nil && (t.current.AudioReply || t.current.TextReply)
}

// bindAndSnapshot binds the session ID and returns copies of every turn
// record, finishing the current one without completion.
func (t *turnTracker) bindAndSnapshot(sessionID string) []TurnDelivery {
	t.bind(sessionID)
	return t.snapshot()
}

// snapshot returns copies of every turn record of the session, finishing the
// current one without completion. Identity fields are filled by the caller.
func (t *turnTracker) snapshot() []TurnDelivery {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.finishLocked(false)
	out := make([]TurnDelivery, len(t.completed))
	copy(out, t.completed)
	return out
}

// deltaReport returns only the IDs of completed/finished turns not yet
// reported to a settled usage segment, marking them reported. An in-flight
// turn is never marked: its final ID and delegated tasks may still settle,
// so a mid-turn renewal reports nothing for it and the merged final turn
// stays stable. Tasks newly attached to an already-reported turn are
// returned as late bindings (paired with their turn_id, turn not re-emitted).
func (t *turnTracker) deltaReport() (turnIDs, taskIDs []string, pairings, late []TurnTaskBinding) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.reportedTurns == nil {
		t.reportedTurns = map[string]struct{}{}
	}
	if t.reportedTasks == nil {
		t.reportedTasks = map[string]struct{}{}
	}
	preReported := make(map[string]struct{}, len(t.reportedTurns))
	for id := range t.reportedTurns {
		preReported[id] = struct{}{}
	}
	// A turn whose successor attempt is still in flight is not settled: the
	// just-closed failed attempt shares the active attempt's turn ID, so
	// reporting or marking it now would count the turn before its final
	// attempt (and its tasks) are known. Exclude the active turn ID
	// entirely — neither counted nor marked reported — until no attempt
	// for that ID remains open.
	activeTurnID := ""
	if t.current != nil {
		activeTurnID = t.current.TurnID
	}
	pairByTurn := map[string]*TurnTaskBinding{}
	var pairOrder []string
	lateByTurn := map[string]*TurnTaskBinding{}
	var lateOrder []string
	for i := range t.completed {
		d := &t.completed[i]
		if activeTurnID != "" && d.TurnID == activeTurnID {
			continue
		}
		turnFresh := false
		if d.TurnID != "" {
			if _, seen := t.reportedTurns[d.TurnID]; !seen {
				t.reportedTurns[d.TurnID] = struct{}{}
				turnIDs = append(turnIDs, d.TurnID)
				turnFresh = true
			}
		}
		var newTasks []string
		for _, taskID := range append([]string{d.TaskID}, d.ExtraTaskIDs...) {
			if taskID == "" {
				continue
			}
			if _, seen := t.reportedTasks[taskID]; !seen {
				t.reportedTasks[taskID] = struct{}{}
				taskIDs = append(taskIDs, taskID)
				newTasks = append(newTasks, taskID)
			}
		}
		if d.TurnID == "" {
			continue
		}
		_, wasReported := preReported[d.TurnID]
		if turnFresh || !wasReported {
			b, ok := pairByTurn[d.TurnID]
			if !ok {
				b = &TurnTaskBinding{TurnID: d.TurnID}
				pairByTurn[d.TurnID] = b
				pairOrder = append(pairOrder, d.TurnID)
			}
			b.TaskIDs = append(b.TaskIDs, newTasks...)
		} else if len(newTasks) > 0 {
			b, ok := lateByTurn[d.TurnID]
			if !ok {
				b = &TurnTaskBinding{TurnID: d.TurnID}
				lateByTurn[d.TurnID] = b
				lateOrder = append(lateOrder, d.TurnID)
			}
			b.TaskIDs = append(b.TaskIDs, newTasks...)
		}
	}
	for _, id := range pairOrder {
		pairings = append(pairings, *pairByTurn[id])
	}
	for _, id := range lateOrder {
		late = append(late, *lateByTurn[id])
	}
	return turnIDs, taskIDs, pairings, late
}

// deltaIDs returns only completed turn/task IDs not yet reported (see
// deltaReport); late tasks for reported turns appear in taskIDs only.
func (t *turnTracker) deltaIDs() (turnIDs, taskIDs []string) {
	turnIDs, taskIDs, _, _ = t.deltaReport()
	return turnIDs, taskIDs
}

// ids returns the bounded turn and task IDs observed so far, for the usage
// ledger join. The current turn is included without being finished.
func (t *turnTracker) ids() (turnIDs, taskIDs []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	collect := func(d *TurnDelivery) {
		turnIDs = append(turnIDs, d.TurnID)
		for _, taskID := range append([]string{d.TaskID}, d.ExtraTaskIDs...) {
			if taskID != "" {
				taskIDs = append(taskIDs, taskID)
			}
		}
	}
	for i := range t.completed {
		d := t.completed[i]
		collect(&d)
	}
	if t.current != nil {
		collect(t.current)
	}
	return turnIDs, taskIDs
}
