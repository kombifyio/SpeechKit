//go:build linux

package voiceagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/a2a"
)

func TestHTTPUsageReporterSendsIdempotentConnectedMinutes(t *testing.T) {
	const receipt = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "Bearer session-token" {
			t.Fatalf("authorization = %q", auth)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	reporter := NewHTTPUsageReporter(server.URL)
	usage := VoiceUsage{
		SessionID:     "session-123",
		AISessionID:   "ai-session-456",
		Provider:      "kombify-agent",
		Duration:      90 * time.Second,
		ReservationID: "reservation-123",
		ReceiptToken:  receipt,
	}
	err := reporter.Report(context.Background(), "session-token", usage)
	if err != nil {
		t.Fatalf("report usage: %v", err)
	}
	events, ok := got["events"].([]any)
	if !ok || len(events) != 1 {
		t.Fatalf("events = %#v", got["events"])
	}
	event := events[0].(map[string]any)
	if event["event_id"] != "voice-session:session-123:connected" {
		t.Fatalf("event_id = %#v", event["event_id"])
	}
	if event["metric"] != "audio_minutes" || event["value"] != 1.5 {
		t.Fatalf("metered event = %#v", event)
	}
	if got["reservation_id"] != "reservation-123" {
		t.Fatal("receipt did not settle its reserved quota")
	}
	assertReceipt := func() {
		t.Helper()
		if got["reservation_receipt"] != receipt {
			t.Fatal("terminal broker request lost its reservation capability")
		}
		nested, err := json.Marshal(got["events"])
		if err != nil || strings.Contains(string(nested), receipt) || strings.Contains(string(nested), "reservation_receipt") {
			t.Fatal("reservation capability escaped into event metadata")
		}
	}
	assertReceipt()
	for name, value := range map[string]any{
		"usage":           usage,
		"session budget":  wssession.VoiceBudget{ReservationID: usage.ReservationID, ReceiptToken: receipt},
		"managed session": ManagedSession{VoiceBudget: wssession.VoiceBudget{ReservationID: usage.ReservationID, ReceiptToken: receipt}},
	} {
		public, err := json.Marshal(value)
		if err != nil || strings.Contains(string(public), receipt) || strings.Contains(string(public), "ReceiptToken") || strings.Contains(string(public), "reservation_receipt") {
			t.Fatalf("reservation capability escaped into public %s JSON", name)
		}
	}
	usage.Duration = 0
	if err := reporter.Report(context.Background(), "session-token", usage); err != nil {
		t.Fatalf("trusted zero settlement failed: %v", err)
	}
	assertReceipt()
	zeroEvent := got["events"].([]any)[0].(map[string]any)
	if zeroEvent["value"] != float64(0) || zeroEvent["event_id"] != event["event_id"] || got["reservation_id"] != usage.ReservationID {
		t.Fatal("zero settlement changed the reserved accounting event")
	}
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, destination := range []string{"same_origin_route", "other_host"} {
			t.Run("redirect_"+strconv.Itoa(status)+"_"+destination, func(t *testing.T) {
				var redirected, callbacks atomic.Int32
				targetHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					redirected.Add(1)
					w.WriteHeader(http.StatusOK)
				})
				target := httptest.NewServer(targetHandler)
				defer target.Close()
				var broker *httptest.Server
				broker = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/redirected" {
						targetHandler.ServeHTTP(w, r)
						return
					}
					location := broker.URL + "/redirected"
					if destination == "other_host" {
						location = strings.Replace(target.URL, "127.0.0.1", "localhost", 1) + "/redirected"
					}
					http.Redirect(w, r, location, status)
				}))
				defer broker.Close()
				reporter := NewHTTPUsageReporter(broker.URL)
				// A custom permissive client must not override capability custody.
				// The reporter must also leave that shared client unchanged for v1.
				reporter.Client.CheckRedirect = func(*http.Request, []*http.Request) error {
					callbacks.Add(1)
					return nil
				}
				if err := reporter.Report(context.Background(), "session-token", usage); err == nil {
					t.Error("receipt-bearing report accepted a redirect")
				}
				if redirected.Load() != 0 || callbacks.Load() != 0 {
					t.Error("receipt-bearing report followed a redirect")
				}
				// The same destination is reachable and the pre-existing v1
				// redirect behavior remains available without a receipt.
				before := redirected.Load()
				legacy := usage
				legacy.ReceiptToken = ""
				if err := reporter.Report(context.Background(), "session-token", legacy); err != nil {
					t.Fatalf("legacy redirect compatibility: %v", err)
				}
				if redirected.Load() != before+1 || callbacks.Load() == 0 {
					t.Fatal("legacy control did not reach the redirect destination")
				}
			})
		}
	}
}

func TestAdapterMetersOnlyProviderConnectedSessions(t *testing.T) {
	provider := newFakeProvider()
	env := startAdapterEnv(t, 0, provider, &fakeResolver{})
	start, _ := json.Marshal(StartFrame{Type: MsgStart})
	if err := env.conn.Write(context.Background(), websocket.MessageText, start); err != nil {
		t.Fatalf("start session: %v", err)
	}
	if _, _, err := env.conn.Read(context.Background()); err != nil {
		t.Fatalf("read ready frame: %v", err)
	}
	stop, _ := json.Marshal(map[string]string{"type": MsgStop})
	if err := env.conn.Write(context.Background(), websocket.MessageText, stop); err != nil {
		t.Fatalf("stop session: %v", err)
	}
	select {
	case usage := <-env.usage:
		if usage.SessionID != "test-session" || usage.Duration <= 0 || usage.OwnerUserID != "u1" {
			t.Fatalf("usage = %#v", usage)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("connected session did not emit usage")
	}

	failed := newFakeProvider()
	failed.connectErr = errors.New("provider unavailable")
	failedEnv := startAdapterEnv(t, 0, failed, &fakeResolver{})
	if err := failedEnv.conn.Write(context.Background(), websocket.MessageText, start); err != nil {
		t.Fatalf("start failed-provider session: %v", err)
	}
	select {
	case usage := <-failedEnv.usage:
		t.Fatalf("failed provider emitted usage: %#v", usage)
	case <-failedEnv.done:
	}
	reservedFailure := newFakeProvider()
	reservedFailure.connectErr = errors.New("provider unavailable")
	reservedEnv := startAdapterEnv(t, 0, reservedFailure, &fakeResolver{}, "reserved-failure")
	if err := reservedEnv.conn.Write(context.Background(), websocket.MessageText, start); err != nil {
		t.Fatal(err)
	}
	select {
	case usage := <-reservedEnv.usage:
		if usage.ReservationID != "reserved-failure" || usage.Duration != 0 || usage.OwnerUserID != "u1" {
			t.Fatalf("failed reserved connection did not settle trusted zero: %+v", usage)
		}
	case <-time.After(time.Second):
		t.Fatal("failed reserved connection retained its hold without a final receipt")
	}
}

func TestHTTPUsageReporterRetriesTransientFailureWithSameEvent(t *testing.T) {
	requests := 0
	eventIDs := make([]string, 0, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var body struct {
			Events []struct {
				EventID string `json:"event_id"`
			} `json:"events"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		eventIDs = append(eventIDs, body.Events[0].EventID)
		if requests == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	err := NewHTTPUsageReporter(server.URL).Report(context.Background(), "token", VoiceUsage{
		SessionID: "session-retry",
		Duration:  time.Minute,
	})
	if err != nil {
		t.Fatalf("report usage: %v", err)
	}
	if requests != 2 || eventIDs[0] != eventIDs[1] {
		t.Fatalf("retry requests=%d event_ids=%v", requests, eventIDs)
	}
}

func baseTurn() TurnDelivery {
	return TurnDelivery{
		SessionID: "voice-1", TurnID: "voice-1:1", Mode: VoiceModeVoiceAgent,
		Route: "fast", Provider: "openai", Execution: ExecutionRemote,
		InputAccepted: true, FirstAudioSent: true, FirstAudioMs: 120,
		AudioReply: true, AudioOnly: true, Completion: true,
		PlaybackEvidence: ComponentUnknown,
		Components:       map[string]string{ComponentSTT: ComponentUnknown, ComponentTelephony: ComponentNotApplicable},
	}
}

func TestTurnDeliveryValidateFailClosed(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*TurnDelivery)
	}{
		{"playback without evidence", func(d *TurnDelivery) { d.PlaybackConfirmed = true }},
		{"playback with unknown evidence", func(d *TurnDelivery) {
			d.PlaybackConfirmed = true
			d.PlaybackEvidence = ComponentUnknown
		}},
		{"verified without evidence", func(d *TurnDelivery) { d.VerifiedAction = true }},
		{"bad mode", func(d *TurnDelivery) { d.Mode = "call" }},
		{"bad execution", func(d *TurnDelivery) { d.Execution = "cloud" }},
		{"local billed separately", func(d *TurnDelivery) {
			d.Execution = ExecutionLocal
			d.Components[ComponentLLM] = ComponentBilledSeparately
		}},
		{"audio only with text", func(d *TurnDelivery) { d.TextReply = true }},
		{"bad turn id", func(d *TurnDelivery) { d.TurnID = "has space" }},
		{"bad component evidence", func(d *TurnDelivery) { d.Components[ComponentSTT] = "free" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := baseTurn()
			tc.mutate(&d)
			if err := d.Validate(); err == nil {
				t.Fatalf("Validate() = nil, want fail-closed error")
			}
		})
	}
	// Evidenced playback and verification pass; unknown stays unknown.
	d := baseTurn()
	d.PlaybackConfirmed = true
	d.PlaybackEvidence = "client_playback_ack"
	d.VerifiedAction = true
	d.VerifiedEvidence = "turn_receipt_completed"
	if err := d.Validate(); err != nil {
		t.Fatalf("evidenced record rejected: %v", err)
	}
	if err := baseTurn().Validate(); err != nil {
		t.Fatalf("plain audio-only record rejected: %v", err)
	}
}

func TestReconcileTurnsNoDoubleCount(t *testing.T) {
	bundled := baseTurn()
	bundled.Bundled = true
	bundled.Components = map[string]string{
		ComponentSTT: ComponentBundled, ComponentTTS: ComponentBundled, ComponentLLM: ComponentBundled,
	}
	// Same bundled turn served by a fallback attempt, plus a re-report of
	// attempt 0: the bundled total must count exactly once.
	fallback := bundled
	fallback.Attempt = 1
	fallback.Fallback = true
	rereport := bundled
	out := ReconcileTurns([]TurnDelivery{bundled, fallback, rereport})
	if len(out) != 1 {
		t.Fatalf("records = %d, want 1 reconciled turn: %+v", len(out), out)
	}
	if !out[0].BundledCounted || out[0].Attempts != 2 {
		t.Fatalf("bundled turn = %+v, want counted once over 2 attempts", out[0])
	}
	if len(out[0].BilledSeparately) != 0 {
		t.Fatalf("bundled turn billed separately: %+v", out[0].BilledSeparately)
	}
	// Audio-only survives reconciliation as audio, never as text failure.
	if !out[0].AudioReply || out[0].TextReply {
		t.Fatalf("audio-only turn = %+v, want audio without text", out[0])
	}

	// Separately billed components count once per distinct attempt.
	cascaded := baseTurn()
	cascaded.Route = "agent"
	cascaded.AudioReply, cascaded.AudioOnly = false, false
	cascaded.TextReply = true
	cascaded.Components = map[string]string{ComponentSTT: ComponentBilledSeparately, ComponentLLM: ComponentBilledSeparately}
	retry := cascaded
	retry.Attempt = 1
	retry.Fallback = true
	out = ReconcileTurns([]TurnDelivery{cascaded, cascaded, retry})
	if len(out) != 1 || out[0].BilledSeparately[ComponentLLM] != 2 || out[0].BilledSeparately[ComponentSTT] != 2 {
		t.Fatalf("separately billed reconciliation = %+v, want 2 attempts counted once each", out)
	}
	if len(out[0].UnknownComponents) != 0 {
		t.Fatalf("unknown components = %v, want none (telephony is not_applicable)", out[0].UnknownComponents)
	}
}

func TestReconcileTurnsModesAndUnknownStayApart(t *testing.T) {
	voice := baseTurn()
	dictation := baseTurn()
	dictation.Mode = VoiceModeDictation
	dictation.Execution = ExecutionLocal
	dictation.Components = map[string]string{ComponentSTT: ComponentLocal}
	out := ReconcileTurns([]TurnDelivery{voice, dictation})
	if len(out) != 2 {
		t.Fatalf("records = %d, want dictation and voice_agent kept apart: %+v", len(out), out)
	}
	for _, r := range out {
		if r.Mode == VoiceModeDictation {
			if r.LocalAttempts != 1 || len(r.BilledSeparately) != 0 || r.BundledCounted {
				t.Fatalf("local dictation = %+v, want local counted apart from billed", r)
			}
		}
		if r.Mode == VoiceModeVoiceAgent {
			if r.PlaybackConfirmed {
				t.Fatalf("playback confirmed without evidence survived reconciliation: %+v", r)
			}
			if len(r.UnknownComponents) != 1 || r.UnknownComponents[0] != ComponentSTT {
				t.Fatalf("unknown components = %v, want [stt] staying unknown", r.UnknownComponents)
			}
		}
	}
	// Invalid records (fabricated playback) never reach a reconciled total.
	fake := baseTurn()
	fake.TurnID = "voice-1:9"
	fake.PlaybackConfirmed = true
	if got := ReconcileTurns([]TurnDelivery{fake}); len(got) != 0 {
		t.Fatalf("fabricated playback reconciled: %+v", got)
	}
}

func TestAudioOnlyReplyIsAnsweredNotFailed(t *testing.T) {
	// A reply turn with audio but no text: answered by audio, not by text.
	a := &Adapter{}
	a.logDialogTurn(nil, followUpRuleNoText, 0, true)
	if got := classifyOutcome(&a.dialog, "client"); got != OutcomeAnswered {
		t.Fatalf("audio-only outcome = %q, want %q", got, OutcomeAnswered)
	}
	if a.dialog.answered.Load() != 0 || a.dialog.audioAnswered.Load() != 1 {
		t.Fatalf("answered=%d audioAnswered=%d, want text 0 / audio 1",
			a.dialog.answered.Load(), a.dialog.audioAnswered.Load())
	}
	// No input at all stays no-input, never answered.
	empty := &Adapter{}
	empty.dialog.startAccepted.Store(true)
	if got := classifyOutcome(&empty.dialog, "idle"); got == OutcomeAnswered {
		t.Fatalf("empty session outcome = %q, want not answered", got)
	}
}

func TestTurnTrackerStages(t *testing.T) {
	tr := newTurnTracker()
	tr.bind("voice-9")
	tr.startTurn()
	tr.noteAudio()
	tr.noteText(0)
	tr.noteInterruption(true)
	tr.finish(true)
	got := tr.snapshot()
	if len(got) != 1 {
		t.Fatalf("records = %d, want 1: %+v", len(got), got)
	}
	d := got[0]
	// An interrupted reply never carries completion, even when the pump
	// asked to finish it as complete.
	if d.TurnID != "voice-9:1" || !d.InputAccepted || !d.FirstAudioSent || !d.AudioOnly ||
		!d.DeliberateInterruption || d.Completion || d.TextReply {
		t.Fatalf("turn = %+v, want audio-only interrupted turn without completion", d)
	}
	if stages := strings.Join(d.Stages(), ","); stages != "input_accepted,first_audio_sent,deliberate_interruption" {
		t.Fatalf("stages = %q", stages)
	}
	// Idle interruption records nothing.
	tr2 := newTurnTracker()
	tr2.bind("voice-9")
	tr2.noteInterruption(false)
	if got := tr2.snapshot(); len(got) != 0 {
		t.Fatalf("idle interruption produced %d records, want 0", len(got))
	}
}

func TestUsageReporterCarriesTurnJoinWithoutChangingValue(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	reporter := NewHTTPUsageReporter(server.URL)
	usage := VoiceUsage{
		SessionID: "session-1", Provider: "openai", Duration: 90 * time.Second, ReservationID: "res-1",
		TurnIDs: append([]string{"session-1:1", "session-1:2", "session-1:1", "bad id"}, ids129()...),
		TaskIDs: []string{"task-1"},
	}
	if err := reporter.Report(context.Background(), "tok", usage); err != nil {
		t.Fatalf("report: %v", err)
	}
	events := got["events"].([]any)
	ev := events[0].(map[string]any)
	if ev["value"].(float64) != 1.5 || ev["event_id"] != "voice-session:session-1:connected" {
		t.Fatalf("counted event changed: %+v", ev)
	}
	meta := ev["metadata"].(map[string]any)
	if meta["turn_count"] != "131" || meta["turns_truncated"] != "3" {
		t.Fatalf("turn join metadata = %+v, want 131 turns, 3 truncated (dup/bad dropped)", meta)
	}
	if !strings.Contains(meta["turn_ids"].(string), "session-1:1,session-1:2") {
		t.Fatalf("turn_ids = %q", meta["turn_ids"])
	}
	if meta["task_ids"] != "task-1" {
		t.Fatalf("task_ids = %q", meta["task_ids"])
	}
	for _, banned := range []string{"transcript", "audio", "user_id", "subject"} {
		if _, ok := meta[banned]; ok {
			t.Fatalf("banned identity/content key %q in ledger metadata", banned)
		}
	}
}

// Authoritative native sequence: consecutive merged finals take the latest
// final's identity, so telemetry `session:N` always matches the receipt
// `session:N` bound by final_turn.go — never a divergent tracker counter.
func TestTurnTrackerAuthoritativeSequence(t *testing.T) {
	tr := newTurnTracker()
	tr.bind("voice-9")
	tr.startTurnSeq(1)
	tr.startTurnSeq(2) // split utterance: same turn, latest final identity
	tr.noteAudio()
	tr.finish(true)
	got := tr.snapshot()
	if len(got) != 1 || got[0].TurnID != "voice-9:2" {
		t.Fatalf("merged turns = %+v, want one turn voice-9:2", got)
	}
	tr.startTurnSeq(3)
	tr.noteText(4)
	tr.finish(true)
	got = tr.snapshot()
	if len(got) != 2 || got[1].TurnID != "voice-9:3" || !got[1].Completion {
		t.Fatalf("turns = %+v, want second turn voice-9:3 completed by text", got)
	}
}

// Late verification evidence arriving after finishLocked reconciles the
// matching completed record by authoritative turn ID and never attaches to
// a later turn.
func TestTurnTrackerLateVerification(t *testing.T) {
	tr := newTurnTracker()
	tr.bind("voice-9")
	tr.startTurnSeq(1)
	tr.noteAudio()
	tr.finish(false)
	tr.startTurnSeq(2)
	tr.noteAudio()
	tr.noteVerified("voice-9:1", "turn_receipt_completed")
	got := tr.snapshot()
	if len(got) != 2 {
		t.Fatalf("records = %d, want 2: %+v", len(got), got)
	}
	if !got[0].VerifiedAction || got[0].VerifiedEvidence != "turn_receipt_completed" {
		t.Fatalf("late verification did not reconcile turn 1: %+v", got[0])
	}
	if got[1].VerifiedAction {
		t.Fatalf("verification leaked onto a later turn: %+v", got[1])
	}
}

// Completion requires a delivered reply without interruption: an empty
// accepted-input termination and an interrupted reply never complete.
func TestTurnTrackerCompletionSemantics(t *testing.T) {
	tr := newTurnTracker()
	tr.bind("voice-9")
	tr.startTurn()
	tr.finish(true) // accepted input, nothing delivered
	tr.startTurn()
	tr.noteAudio()
	tr.noteInterruption(true)
	tr.finish(true)
	got := tr.snapshot()
	if len(got) != 2 || got[0].Completion || got[1].Completion {
		t.Fatalf("empty/interrupted completions = %+v, want both false", got)
	}
	tr.startTurn()
	tr.noteAudio()
	if !tr.completionEligible() {
		t.Fatal("delivered uninterrupted audio reply must be completion-eligible")
	}
	tr.finish(true)
	got = tr.snapshot()
	if !got[2].Completion {
		t.Fatalf("normal audio reply completion = %+v, want true", got[2])
	}
}

// Each usage segment reports only its own delta turn/task IDs: a 2-turn
// renewal segment plus a 1-turn final segment reports 2 + 1, never 2 + 3.
func TestTurnTrackerDeltaIDs(t *testing.T) {
	tr := newTurnTracker()
	tr.bind("voice-9")
	tr.startTurn()
	tr.noteTaskID("task-1")
	tr.noteAudio()
	tr.finish(true)
	tr.startTurn()
	tr.noteAudio()
	tr.finish(true)
	turns, tasks := tr.deltaIDs()
	if len(turns) != 2 || len(tasks) != 1 || tasks[0] != "task-1" {
		t.Fatalf("renewal delta turns=%v tasks=%v, want 2 turns + task-1", turns, tasks)
	}
	tr.startTurn()
	tr.noteAudio()
	tr.finish(true)
	turns, tasks = tr.deltaIDs()
	if len(turns) != 1 || turns[0] != "voice-9:3" || len(tasks) != 0 {
		t.Fatalf("final delta turns=%v tasks=%v, want only voice-9:3", turns, tasks)
	}
	if all, _ := tr.ids(); len(all) != 3 {
		t.Fatalf("cumulative ids = %v, want 3", all)
	}
}

// Per-turn provider stamping: turns keep the provider serving them; a
// failover advances the attempt for the turn in flight and later turns, and
// session-end stamping never rewrites earlier turns retrospectively.
func TestTurnProviderStampSurvivesFailover(t *testing.T) {
	tr := newTurnTracker()
	tr.bind("voice-9")
	tr.setTurnContext("fast", "openai", ExecutionRemote)
	tr.startTurn()
	tr.noteAudio()
	tr.finish(true)
	tr.setTurnContext("fast", "deepgram", ExecutionRemote)
	tr.noteFailover("deepgram")
	tr.startTurn()
	tr.noteAudio()
	tr.finish(true)
	got := tr.snapshot()
	if len(got) != 2 {
		t.Fatalf("records = %d: %+v", len(got), got)
	}
	if got[0].Provider != "openai" || got[0].Attempt != 0 || got[0].Fallback {
		t.Fatalf("first turn restamped by failover: %+v", got[0])
	}
	if got[1].Provider != "deepgram" || got[1].Attempt != 1 || !got[1].Fallback {
		t.Fatalf("failover turn = %+v, want deepgram attempt 1 fallback", got[1])
	}
	recs := tr.snapshot()
	stamped := (&Adapter{Session: &ManagedSession{ID: "voice-9"}}).stampDeliveries(append([]TurnDelivery(nil), recs...))
	if stamped[0].Provider != "openai" || stamped[1].Provider != "deepgram" {
		t.Fatalf("session-end stamping overwrote per-turn providers: %+v", stamped)
	}
}

// Credit-settlement payloads omit empty optional ID slices entirely (never
// JSON null) when nothing valid remains.
func TestCreditSettlementOmitsEmptyIDSlices(t *testing.T) {
	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	reporter := NewHTTPUsageReporter(server.URL)
	reporter.CreditSettlement = true
	usage := VoiceUsage{
		SessionID: "session-1", Provider: "openai", Duration: time.Minute, ReservationID: "res-1",
		ReceiptToken: "vc1." + strings.Repeat("a", 43),
		TurnIDs:      []string{"bad id", "also bad!"},
		TaskIDs:      []string{""},
	}
	if err := reporter.Report(context.Background(), "tok", usage); err != nil {
		t.Fatalf("report: %v", err)
	}
	if strings.Contains(string(body), "turn_ids") || strings.Contains(string(body), "task_ids") || strings.Contains(string(body), "null") {
		t.Fatalf("empty optional slices serialized: %s", body)
	}
}

func ids129() []string {
	ids := make([]string, 0, 129)
	for i := 3; i <= 131; i++ {
		ids = append(ids, "session-1:x"+strconv.Itoa(i))
	}
	return ids
}

// Speaking-first/greeting replies get a synthetic ID that can never collide
// with the authoritative "{session}:1" receipt ID.
func TestGreetingTurnNeverCollidesWithAuthoritative(t *testing.T) {
	tr := newTurnTracker()
	tr.bind("voice-9")
	tr.noteAudio() // speaking-first, no prior user final
	tr.finish(true)
	tr.startTurnID("voice-9:1")
	tr.noteText(3)
	tr.finish(true)
	got := tr.snapshot()
	if len(got) != 2 || got[0].TurnID != "voice-9:greeting:1" || got[1].TurnID != "voice-9:1" {
		t.Fatalf("turns = %+v, want greeting:1 then authoritative :1", got)
	}
}

// True failover attempt separation: the failed attempt is preserved verbatim
// and a new attempt opens; reconciliation yields exactly one turn with both
// providers and fallback attribution.
func TestFailoverAttemptSeparationAndReconciledEmission(t *testing.T) {
	tr := newTurnTracker()
	tr.bind("voice-9")
	tr.setTurnContext("fast", "openai", ExecutionRemote)
	tr.startTurnID("voice-9:1")
	tr.noteAudio()
	tr.setTurnContext("agent", "deepgram", ExecutionRemote)
	tr.noteFailover("deepgram")
	tr.noteAudio()
	tr.finish(true)
	got := tr.snapshot()
	if len(got) != 2 {
		t.Fatalf("attempt records = %d, want 2 separated attempts: %+v", len(got), got)
	}
	if got[0].Provider != "openai" || got[0].Attempt != 0 || got[0].Fallback {
		t.Fatalf("failed attempt mutated: %+v", got[0])
	}
	if got[1].Provider != "deepgram" || got[1].Attempt != 1 || !got[1].Fallback {
		t.Fatalf("successor attempt = %+v, want deepgram attempt 1 fallback", got[1])
	}
	out := ReconcileTurns(got)
	if len(out) != 1 || out[0].Attempts != 2 || out[0].MaxAttempt != 1 || !out[0].Fallback || out[0].Provider != "deepgram" {
		t.Fatalf("reconciled = %+v, want exactly 1 with attempts=2 fallback deepgram", out)
	}
	if len(out[0].Providers) != 2 || out[0].Providers[0] != "openai" || out[0].Providers[1] != "deepgram" {
		t.Fatalf("providers = %v, want [openai deepgram] preserved", out[0].Providers)
	}
}

// deltaIDs never marks an in-flight turn; a late task for an already
// reported turn is emitted paired with its turn_id without re-emitting it.
func TestDeltaIDsInFlightAndLateTask(t *testing.T) {
	tr := newTurnTracker()
	tr.bind("voice-9")
	tr.startTurnID("voice-9:1")
	tr.noteAudio()
	if turns, tasks := tr.deltaIDs(); len(turns) != 0 || len(tasks) != 0 {
		t.Fatalf("mid-turn delta = %v/%v, want empty (in-flight not counted)", turns, tasks)
	}
	tr.finish(true)
	turns, _, pairings, late := tr.deltaReport()
	if len(turns) != 1 || turns[0] != "voice-9:1" || len(late) != 0 {
		t.Fatalf("merged-final delta turns=%v late=%v, want voice-9:1 stable", turns, late)
	}
	if len(pairings) != 1 || pairings[0].TurnID != "voice-9:1" {
		t.Fatalf("pairings = %+v", pairings)
	}
	tr.noteTaskID("task-late") // attaches to the settled turn
	turns, tasks, _, late := tr.deltaReport()
	if len(turns) != 0 || len(tasks) != 1 || tasks[0] != "task-late" {
		t.Fatalf("late delta turns=%v tasks=%v, want no turn re-emit + task-late", turns, tasks)
	}
	if len(late) != 1 || late[0].TurnID != "voice-9:1" || len(late[0].TaskIDs) != 1 || late[0].TaskIDs[0] != "task-late" {
		t.Fatalf("late pairings = %+v, want paired with voice-9:1", late)
	}
}

// A failed transcript write records no text delivery and no completion.
func TestFailedTranscriptWriteRecordsNoDelivery(t *testing.T) {
	a := &Adapter{Session: &ManagedSession{ID: "voice-9"}}
	a.closed.set(true) // every write fails closed
	a.dialog.turnRecords.bind("voice-9")
	a.dialog.turnRecords.startTurnID("voice-9:1")
	a.forwardProviderOutput(context.Background(), &LiveMessage{OutputTranscript: "hello there", OutputTranscriptDone: true, Done: true}, "")
	got := a.dialog.turnRecords.snapshot()
	if len(got) != 1 || got[0].TextReply || got[0].Completion {
		t.Fatalf("failed write delivery = %+v, want no text reply/completion", got)
	}
	if a.dialog.answered.Load() != 0 {
		t.Fatalf("answered = %d after failed write, want 0", a.dialog.answered.Load())
	}
}

// Client cancellation is recorded on the tracker before writeMu is released,
// so a concurrent Done cannot finish the turn as completed.
func TestCancelRecordsInterruptionBeforeDone(t *testing.T) {
	tr := newTurnTracker()
	tr.bind("voice-9")
	tr.startTurnID("voice-9:1")
	tr.noteAudio()
	// Simulate handleCancel ordering: interruption inside the write fence,
	// then the pump's Done finish must not complete the turn.
	tr.noteInterruption(true)
	tr.finish(true)
	got := tr.snapshot()
	if len(got) != 1 || got[0].Completion || !got[0].DeliberateInterruption {
		t.Fatalf("cancelled turn = %+v, want deliberate interruption without completion", got)
	}

	// Once the provider reports Done a device can still be playing queued
	// samples. The cancel ack must follow the flush even in this window.
	bridge := &fakeMediaBridge{}
	p := newFakeProvider()
	p.name, p.liveKitSupport = "gemini", true
	env := startAdapterEnvWithBridge(t, 10*time.Second, p, &fakeResolver{frame: LiveConfigFrame{Automatic: true}}, &fakeMediaBridgeFactory{bridge: bridge})
	sendStart(t, env.conn, StartFrame{Type: MsgStart, Provider: p.name, MediaTransport: MediaTransportLiveKit})
	var ready StateFrame
	readJSONFrame(t, env.conn, &ready)
	if ready.MediaTransport != MediaTransportLiveKit {
		t.Fatalf("transport = %q", ready.MediaTransport)
	}
	queued := func() int {
		bridge.mu.Lock()
		defer bridge.mu.Unlock()
		return len(bridge.audio)
	}
	p.push(&LiveMessage{Audio: make([]byte, 480)})
	p.push(&LiveMessage{Done: true})
	var end EventFrame
	readJSONFrame(t, env.conn, &end)
	if end.EventType != EventTurnEnd || queued() != 1 {
		t.Fatalf("expected one queued fragment after turn end, got %q with %d", end.EventType, queued())
	}
	// The control channel cannot end a track ahead of its decoder.
	if err := env.conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"audio_end"}`)); err != nil {
		t.Fatal(err)
	}
	if err := env.conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"cancel"}`)); err != nil {
		t.Fatal(err)
	}
	var ack InterruptedFrame
	readJSONFrame(t, env.conn, &ack)
	if ack.Type != MsgInterrupted || queued() != 0 {
		t.Fatalf("ack = %q with %d stale fragments", ack.Type, queued())
	}
	p.mu.Lock()
	commits := p.streamEndCalls
	p.mu.Unlock()
	if commits != 0 {
		t.Fatalf("control socket ended automatic RTC input %d times", commits)
	}
	p.push(&LiveMessage{Audio: make([]byte, 480)})
	waitFor(t, "the next reply to play after a late interruption", func() bool { return queued() == 1 })
}

// Two distinct "yes" finals (different provider item IDs) are two turns:
// neither may reuse the other's cached identity, while a retransmission of
// the same item ID keeps its identity.
func TestNativeTurnIdentityDistinctYesFinals(t *testing.T) {
	provider := &registeredNativeProvider{turns: a2a.NewFinalTurnBinding("voice-9")}
	final := func(itemID string) string {
		msg := &LiveMessage{InputTranscript: "yes", InputTranscriptDone: true,
			ProviderMetadata: map[string]any{"item_id": itemID}}
		provider.bindFinalTurn(msg)
		return msg.TurnID
	}
	first, second := final("item-1"), final("item-2")
	if first == "" || second == "" || first == second {
		t.Fatalf("distinct yes finals bound to %q / %q, want two distinct turn IDs", first, second)
	}
	if again := final("item-1"); again != first {
		t.Fatalf("retransmitted item-1 bound to %q, want original %q", again, first)
	}
}

// A delegation-observed utterance and the receive loop's final for that same
// utterance pair by observation order (consumed exactly once), so the second
// distinct "yes" pairs with the second final — and concurrent final /
// delegation observers of one utterance never mint two identities.
func TestNativeTurnIdentityDelegationPairingAndConcurrency(t *testing.T) {
	provider := &registeredNativeProvider{turns: a2a.NewFinalTurnBinding("voice-9")}
	bindFinal := func(itemID string) string {
		msg := &LiveMessage{InputTranscript: "yes", InputTranscriptDone: true,
			ProviderMetadata: map[string]any{"item_id": itemID}}
		provider.bindFinalTurn(msg)
		return msg.TurnID
	}
	delegated1 := provider.bindDelegatedTurn(provider.turns, "yes", "call-1")
	if got := bindFinal("item-1"); got != delegated1 {
		t.Fatalf("first final bound to %q, want delegation identity %q", got, delegated1)
	}
	delegated2 := provider.bindDelegatedTurn(provider.turns, "yes", "call-2")
	if delegated2 == delegated1 {
		t.Fatalf("second yes delegation reused %q, want a distinct turn ID", delegated2)
	}
	if got := bindFinal("item-2"); got != delegated2 {
		t.Fatalf("second final bound to %q, want second delegation identity %q", got, delegated2)
	}

	for i := 0; i < 50; i++ {
		race := &registeredNativeProvider{turns: a2a.NewFinalTurnBinding("voice-9")}
		msg := &LiveMessage{InputTranscript: "yes", InputTranscriptDone: true,
			ProviderMetadata: map[string]any{"item_id": "item-1"}}
		var delegated string
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			race.bindFinalTurn(msg)
		}()
		go func() {
			defer wg.Done()
			<-start
			delegated = race.bindDelegatedTurn(race.turns, "yes", "call-1")
		}()
		close(start)
		wg.Wait()
		if delegated == "" || msg.TurnID != delegated {
			t.Fatalf("iteration %d: concurrent observers minted final=%q delegation=%q, want one identity", i, msg.TurnID, delegated)
		}
	}
}

// Round 4 reviewer probes (platform-9ph400.1.5): pairing must retain BOTH
// provider identities for replay, and a directly answered final must never
// capture a later delegation.
func TestNativeTurnIdentityReviewerProbes(t *testing.T) {
	newProvider := func() *registeredNativeProvider {
		return &registeredNativeProvider{turns: a2a.NewFinalTurnBinding("voice-9")}
	}
	final := func(p *registeredNativeProvider, itemID string) string {
		msg := &LiveMessage{InputTranscript: "yes", InputTranscriptDone: true,
			ProviderMetadata: map[string]any{"item_id": itemID}}
		p.bindFinalTurn(msg)
		return msg.TurnID
	}
	delegated := func(p *registeredNativeProvider, callID string) string {
		return p.bindDelegatedTurn(p.turns, "yes", callID)
	}
	want := func(t *testing.T, step, got, want string) {
		t.Helper()
		if got != want {
			t.Fatalf("%s bound to %q, want %q", step, got, want)
		}
	}

	// delegation-first: s:1, s:1, s:2
	p := newProvider()
	want(t, "delegation-first call-1", delegated(p, "call-1"), "voice-9:1")
	want(t, "delegation-first item-1", final(p, "item-1"), "voice-9:1")
	want(t, "delegation-first call-2", delegated(p, "call-2"), "voice-9:2")

	// final-first: s:1, s:1, s:2, s:2
	p = newProvider()
	want(t, "final-first item-1", final(p, "item-1"), "voice-9:1")
	want(t, "final-first call-1", delegated(p, "call-1"), "voice-9:1")
	want(t, "final-first item-2", final(p, "item-2"), "voice-9:2")
	want(t, "final-first call-2", delegated(p, "call-2"), "voice-9:2")

	// replay-after-next-call: retransmitting turn 1 identities after turn 2
	// returns s:1, never a spurious s:3 — in both pairing directions.
	p = newProvider()
	want(t, "replay call-1", delegated(p, "call-1"), "voice-9:1")
	want(t, "replay item-1", final(p, "item-1"), "voice-9:1")
	want(t, "replay call-2", delegated(p, "call-2"), "voice-9:2")
	want(t, "replay item-2", final(p, "item-2"), "voice-9:2")
	want(t, "replay item-1 again", final(p, "item-1"), "voice-9:1")
	want(t, "replay call-1 again", delegated(p, "call-1"), "voice-9:1")
	want(t, "replay item-2 again", final(p, "item-2"), "voice-9:2")
	want(t, "replay call-2 again", delegated(p, "call-2"), "voice-9:2")

	p = newProvider()
	want(t, "replay-final-first item-1", final(p, "item-1"), "voice-9:1")
	want(t, "replay-final-first call-1", delegated(p, "call-1"), "voice-9:1")
	want(t, "replay-final-first item-2", final(p, "item-2"), "voice-9:2")
	want(t, "replay-final-first call-2", delegated(p, "call-2"), "voice-9:2")
	want(t, "replay-final-first item-1 again", final(p, "item-1"), "voice-9:1")
	want(t, "replay-final-first call-1 again", delegated(p, "call-1"), "voice-9:1")

	// direct-then-delegated: final 1 answered directly and its turn
	// finishes, so the delegation of the second "yes" binds to the
	// authoritative current turn s:2, never the completed s:1.
	p = newProvider()
	want(t, "direct-then-delegated item-1", final(p, "item-1"), "voice-9:1")
	p.retireAnsweredPendingFinal("voice-9:1") // direct response concluded the turn
	want(t, "direct-then-delegated item-2", final(p, "item-2"), "voice-9:2")
	want(t, "direct-then-delegated call-2", delegated(p, "call-2"), "voice-9:2")

	// Same sequence without an explicit finish: the second distinct final
	// itself supersedes the unmatched directly answered first final.
	p = newProvider()
	want(t, "direct-superseded item-1", final(p, "item-1"), "voice-9:1")
	want(t, "direct-superseded item-2", final(p, "item-2"), "voice-9:2")
	want(t, "direct-superseded call-2", delegated(p, "call-2"), "voice-9:2")
}

// Round 5 reviewer probes (platform-9ph400.1.5): a delayed Done must retire
// only its own turn's pending final, and identical item/call IDs must consume
// the opposite-side pending entry instead of leaving a stale pairing.
func TestNativeTurnIdentityRound5Probes(t *testing.T) {
	newProvider := func() *registeredNativeProvider {
		return &registeredNativeProvider{turns: a2a.NewFinalTurnBinding("voice-9")}
	}
	final := func(p *registeredNativeProvider, itemID string) string {
		msg := &LiveMessage{InputTranscript: "yes", InputTranscriptDone: true,
			ProviderMetadata: map[string]any{"item_id": itemID}}
		p.bindFinalTurn(msg)
		return msg.TurnID
	}
	delegated := func(p *registeredNativeProvider, callID string) string {
		return p.bindDelegatedTurn(p.turns, "yes", callID)
	}
	want := func(step, got, exp string) {
		t.Helper()
		if got != exp {
			t.Fatalf("%s bound to %q, want %q", step, got, exp)
		}
	}

	// Delayed completion: final 1 binds s:1 and its Done awaits delivery;
	// final 2 binds s:2 on the read pump in the meantime. The delayed
	// commitReply for s:1 retires ONLY s:1, so the delegation of final 2
	// returns s:2 — never a freshly minted s:3.
	p := newProvider()
	want("delayed final item-1", final(p, "item-1"), "voice-9:1")
	want("delayed final item-2", final(p, "item-2"), "voice-9:2")
	p.retireAnsweredPendingFinal("")          // no completed turn recorded: no-op
	p.retireAnsweredPendingFinal("voice-9:1") // delayed commitReply for turn 1
	want("delayed delegation call-2", delegated(p, "call-2"), "voice-9:2")

	// Identical item/call IDs, delegation observed first: the opposite-side
	// pairing consumes the delegation's pending entry, so no stale s:1 entry
	// remains for the second final to take by text order.
	p = newProvider()
	want("identical delegation same-1", delegated(p, "same-1"), "voice-9:1")
	want("identical final same-1", final(p, "same-1"), "voice-9:1")
	want("identical final same-2", final(p, "same-2"), "voice-9:2")
	want("identical delegation same-2", delegated(p, "same-2"), "voice-9:2")

	// Identical item/call IDs, final observed first, pairs consumptively too.
	p = newProvider()
	want("identical-final-first final same-1", final(p, "same-1"), "voice-9:1")
	want("identical-final-first delegation same-1", delegated(p, "same-1"), "voice-9:1")
	want("identical-final-first final same-2", final(p, "same-2"), "voice-9:2")
	want("identical-final-first delegation same-2", delegated(p, "same-2"), "voice-9:2")
}

// While a failover successor attempt for a turn is still in flight, the
// just-closed failed attempt is neither reported nor marked reported: the
// turn counts once, after its final attempt settles.
func TestDeltaReportExcludesFailoverActiveTurn(t *testing.T) {
	tr := newTurnTracker()
	tr.bind("voice-9")
	tr.setTurnContext("fast", "openai", ExecutionRemote)
	tr.startTurnID("voice-9:1")
	tr.noteTaskID("task-1")
	tr.noteAudio()
	tr.setTurnContext("agent", "deepgram", ExecutionRemote)
	tr.noteFailover("deepgram") // failed attempt closed; successor in flight
	turns, tasks, pairings, late := tr.deltaReport()
	if len(turns) != 0 || len(tasks) != 0 || len(pairings) != 0 || len(late) != 0 {
		t.Fatalf("mid-failover delta turns=%v tasks=%v pairings=%+v late=%+v, want all empty (active turn excluded, unmarked)", turns, tasks, pairings, late)
	}
	tr.noteAudio()
	tr.finish(true)
	turns, tasks, pairings, late = tr.deltaReport()
	if len(turns) != 1 || turns[0] != "voice-9:1" || len(tasks) != 1 || tasks[0] != "task-1" || len(pairings) != 1 || len(late) != 0 {
		t.Fatalf("settled failover delta turns=%v tasks=%v pairings=%+v late=%+v, want voice-9:1 + task-1 once", turns, tasks, pairings, late)
	}
	turns, tasks, _, _ = tr.deltaReport()
	if len(turns) != 0 || len(tasks) != 0 {
		t.Fatalf("second delta turns=%v tasks=%v, want empty (already reported)", turns, tasks)
	}
}

// The credit settlement never carries more than 32 bindings combined and
// never exceeds the byte bound, while reservation, minutes and the exact
// turn/task totals survive any trimming.
func TestCreditSettlementBoundsBindingsAndPayload(t *testing.T) {
	capture := func(usage VoiceUsage) ([]byte, map[string]any) {
		var body []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		reporter := NewHTTPUsageReporter(server.URL)
		reporter.CreditSettlement = true
		if err := reporter.Report(context.Background(), "tok", usage); err != nil {
			t.Fatalf("report: %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Fatalf("decode settlement %s: %v", body, err)
		}
		return body, decoded
	}
	base := VoiceUsage{SessionID: "session-1", Provider: "openai", Duration: time.Minute,
		ReservationID: "res-1", ReceiptToken: "vc1." + strings.Repeat("a", 43)}

	// 33 short bindings + 5 late bindings: combined cap is 32, totals stay 33.
	usage := base
	for i := 1; i <= 33; i++ {
		usage.TurnIDs = append(usage.TurnIDs, fmt.Sprintf("session-1:%d", i))
		usage.TaskIDs = append(usage.TaskIDs, fmt.Sprintf("task-%d", i))
		usage.TurnTasks = append(usage.TurnTasks,
			TurnTaskBinding{TurnID: fmt.Sprintf("session-1:%d", i), TaskIDs: []string{fmt.Sprintf("task-%d", i)}})
	}
	for i := 1; i <= 5; i++ {
		usage.LateTurnTasks = append(usage.LateTurnTasks,
			TurnTaskBinding{TurnID: fmt.Sprintf("session-1:%d", i), TaskIDs: []string{fmt.Sprintf("late-%d", i)}})
	}
	body, decoded := capture(usage)
	bindings := func(key string) int {
		list, _ := decoded[key].([]any)
		return len(list)
	}
	if total := bindings("turn_tasks") + bindings("late_turn_tasks"); total > 32 {
		t.Fatalf("combined bindings = %d, want at most 32: %s", total, body)
	}
	if decoded["reservation_id"] != "res-1" || decoded["actual_minutes"] != float64(1) ||
		decoded["turn_count"] != float64(33) || decoded["task_count"] != float64(33) {
		t.Fatalf("settlement identity/totals = %v/%v/%v/%v, want res-1/1/33/33: %s",
			decoded["reservation_id"], decoded["actual_minutes"], decoded["turn_count"], decoded["task_count"], body)
	}
	if len(body) > maxCreditSettlementBytes {
		t.Fatalf("settlement payload = %d bytes, want <= %d", len(body), maxCreditSettlementBytes)
	}

	// 32 bindings whose turn/task IDs are 56 chars each: byte bound trims.
	usage = base
	usage.TurnTasks, usage.LateTurnTasks = nil, nil
	for i := 1; i <= 32; i++ {
		turnID := fmt.Sprintf("t%02d-%s", i, strings.Repeat("a", 52))
		taskID := fmt.Sprintf("k%02d-%s", i, strings.Repeat("b", 52))
		if len(turnID) != 56 || len(taskID) != 56 {
			t.Fatalf("fixture IDs = %d/%d chars, want 56", len(turnID), len(taskID))
		}
		usage.TurnIDs = append(usage.TurnIDs, turnID)
		usage.TaskIDs = append(usage.TaskIDs, taskID)
		usage.TurnTasks = append(usage.TurnTasks, TurnTaskBinding{TurnID: turnID, TaskIDs: []string{taskID}})
	}
	body, decoded = capture(usage)
	if len(body) > maxCreditSettlementBytes {
		t.Fatalf("56-char settlement payload = %d bytes, want <= %d: %s", len(body), maxCreditSettlementBytes, body)
	}
	if decoded["reservation_id"] != "res-1" || decoded["actual_minutes"] != float64(1) ||
		decoded["turn_count"] != float64(32) || decoded["task_count"] != float64(32) {
		t.Fatalf("56-char settlement identity/totals lost: %v", decoded)
	}
	if total := bindings("turn_tasks") + bindings("late_turn_tasks"); total > 32 {
		t.Fatalf("56-char combined bindings = %d, want at most 32", total)
	}
}

// A fragment whose transcript write failed (non-terminal) never joins the
// reply buffer: only the later successfully written fragment is delivered.
func TestFailedNonTerminalFragmentNeverBuffered(t *testing.T) {
	a := &Adapter{Session: &ManagedSession{ID: "voice-9"}}
	a.dialog.turnRecords.bind("voice-9")
	a.dialog.turnRecords.startTurnID("voice-9:1")
	first := a.prepareReply(&LiveMessage{OutputTranscript: "hello there"})
	if a.replyText.Len() != 0 {
		t.Fatalf("prepareReply buffered %q before any write, want empty (write-gated)", a.replyText.String())
	}
	// The write of `first` fails: commitReply is not called for it. The next
	// fragment writes successfully and is the only text delivered.
	second := a.prepareReply(&LiveMessage{OutputTranscript: "world", Done: true})
	a.commitReply(&LiveMessage{Done: true}, second)
	got := a.dialog.turnRecords.snapshot()
	if len(got) != 1 || got[0].TextChars != len("world") || !got[0].TextReply {
		t.Fatalf("turn = %+v, want only the written fragment (%d chars)", got, len("world"))
	}
	_ = first
}

// Session totals derive from reconciled turns: a failover turn counts once
// per turn for audio-only / no-input / verified, never once per attempt.
func TestSessionTotalsDeriveFromReconciledTurns(t *testing.T) {
	var outcome SessionOutcome
	a := &Adapter{Session: &ManagedSession{ID: "voice-9"}, OnOutcome: func(o SessionOutcome) { outcome = o }}
	tr := &a.dialog.turnRecords
	tr.bind("voice-9")
	tr.startTurnID("voice-9:1")
	tr.noteAudio()
	tr.noteVerified("voice-9:1", "turn_receipt_completed")
	tr.noteFailover("deepgram")
	tr.noteAudio()
	tr.finish(true)
	// Speaking-first (no-input) turn, also served by two attempts.
	tr.noteAudio()
	tr.noteFailover("deepgram")
	tr.noteAudio()
	tr.finish(true)
	a.logSessionEnd("client")
	if len(outcome.TurnDeliveries) != 4 {
		t.Fatalf("raw deliveries = %d, want 4 attempts (2 turns x 2 attempts): %+v", len(outcome.TurnDeliveries), outcome.TurnDeliveries)
	}
	if len(outcome.ReconciledTurns) != 2 {
		t.Fatalf("reconciled turns = %d, want 2: %+v", len(outcome.ReconciledTurns), outcome.ReconciledTurns)
	}
	if outcome.AudioOnlyTurns != 2 || outcome.NoInputTurns != 1 || outcome.VerifiedTurns != 1 {
		t.Fatalf("session totals audioOnly=%d noInput=%d verified=%d, want reconciled 2/1/1 (raw attempts would inflate)",
			outcome.AudioOnlyTurns, outcome.NoInputTurns, outcome.VerifiedTurns)
	}
}

// Round 6 (platform-9ph400.1.5): a delayed Done for an interrupted (or
// superseded) reply must not finish or retire the successor turn that a
// newer final already started. Exercised through the real reply path
// (bindFinalTurn -> noteUserFinal -> prepareReply/commitReply ->
// retireAnsweredNativeFinal): final 1 "yes" (voice-9:1) gets audio and is
// interrupted, final 2 "yes" arrives before Done 1 (voice-9:2, no reply
// yet), delayed Done 1 runs through commitReply, and the delegation of
// final 2 must still return voice-9:2 — never a freshly minted voice-9:3.
func TestDelayedDoneFromInterruptedTurnDoesNotRetireSuccessor(t *testing.T) {
	newStack := func() (*Adapter, *registeredNativeProvider) {
		provider := &registeredNativeProvider{
			LiveProviderAdapter: newFakeProvider(),
			turns:               a2a.NewFinalTurnBinding("voice-9"),
		}
		return &Adapter{Session: &ManagedSession{ID: "voice-9"}, Provider: provider}, provider
	}
	final := func(t *testing.T, a *Adapter, p *registeredNativeProvider, itemID string) string {
		t.Helper()
		msg := &LiveMessage{InputTranscript: "yes", InputTranscriptDone: true,
			ProviderMetadata: map[string]any{"item_id": itemID}}
		p.bindFinalTurn(msg)
		if msg.TurnID == "" {
			t.Fatalf("final %s bound to no turn ID", itemID)
		}
		a.noteUserFinal(msg.TurnID)
		return msg.TurnID
	}
	done := func(a *Adapter, msg *LiveMessage) {
		a.commitReply(msg, a.prepareReply(msg))
	}
	currentID := func(a *Adapter) string {
		tr := &a.dialog.turnRecords
		tr.mu.Lock()
		defer tr.mu.Unlock()
		if tr.current == nil {
			return ""
		}
		return tr.current.TurnID
	}

	// Bare Done (no TurnID): the interrupted voice-9:1 case.
	a, p := newStack()
	if got := final(t, a, p, "item-1"); got != "voice-9:1" {
		t.Fatalf("final 1 bound to %q, want voice-9:1", got)
	}
	a.noteReplyAudio()
	interrupted := &LiveMessage{Interrupted: true}
	a.commitReply(interrupted, a.prepareReply(interrupted))
	if got := final(t, a, p, "item-2"); got != "voice-9:2" {
		t.Fatalf("final 2 bound to %q, want voice-9:2", got)
	}
	// Delayed Done 1 arrives before any reply content for voice-9:2.
	done(a, &LiveMessage{Done: true})
	if got := currentID(a); got != "voice-9:2" {
		t.Fatalf("after delayed Done 1 current turn = %q, want still-open voice-9:2", got)
	}
	if got := a.dialog.turns.Load(); got != 0 {
		t.Fatalf("dialog turns = %d after stale Done, want 0 (stale Done logged no reply)", got)
	}
	if got := p.bindDelegatedTurn(p.turns, "yes", "call-2"); got != "voice-9:2" {
		t.Fatalf("delegation of final 2 bound to %q, want voice-9:2 (not voice-9:3)", got)
	}
	// voice-9:2 stays open until its own reply finishes.
	a.noteReplyAudio()
	done(a, &LiveMessage{Done: true})
	got := a.dialog.turnRecords.snapshot()
	if len(got) != 2 || got[0].TurnID != "voice-9:1" || got[1].TurnID != "voice-9:2" {
		t.Fatalf("turns = %+v, want completed voice-9:1 then voice-9:2", got)
	}
	if !got[0].AudioReply || !got[0].DeliberateInterruption || got[0].Completion {
		t.Fatalf("interrupted turn 1 = %+v, want audio + interruption without completion", got[0])
	}
	if !got[1].AudioReply || got[1].DeliberateInterruption || !got[1].Completion {
		t.Fatalf("turn 2 = %+v, want uninterrupted completed audio reply", got[1])
	}

	// Explicit TurnID on the delayed Done: same protection when a newer
	// final superseded a reply that was never interrupted.
	a, p = newStack()
	final(t, a, p, "item-1")
	a.noteReplyAudio()
	final(t, a, p, "item-2")
	done(a, &LiveMessage{Done: true, TurnID: "voice-9:1"})
	if got := currentID(a); got != "voice-9:2" {
		t.Fatalf("after explicit delayed Done 1 current turn = %q, want still-open voice-9:2", got)
	}
	if got := p.bindDelegatedTurn(p.turns, "yes", "call-2"); got != "voice-9:2" {
		t.Fatalf("explicit-ID delegation of final 2 bound to %q, want voice-9:2", got)
	}
	a.noteReplyAudio()
	done(a, &LiveMessage{Done: true, TurnID: "voice-9:2"})
	got = a.dialog.turnRecords.snapshot()
	if len(got) != 2 || got[1].TurnID != "voice-9:2" || !got[1].Completion {
		t.Fatalf("turns = %+v, want voice-9:2 completed by its own explicit Done", got)
	}

	// A bare empty Done with no superseded reply still finishes its own
	// turn cleanly (no completion: nothing was delivered).
	empty := &Adapter{Session: &ManagedSession{ID: "voice-9"}}
	empty.noteUserFinal("")
	done(empty, &LiveMessage{Done: true})
	got = empty.dialog.turnRecords.snapshot()
	if len(got) != 1 || got[0].TurnID != "voice-9:1" || got[0].Completion || got[0].AudioReply || got[0].TextReply {
		t.Fatalf("empty Done turn = %+v, want one undelivered voice-9:1 without completion", got)
	}
}

// round7NativeStack builds a connected delegated native provider (real
// delegateTurns/bindFinalTurn path, fake media, one-shot "Ready." agent)
// plus its Adapter, for the round-7 delayed-Done probes. The session is
// voice-9 so bound turn IDs are the literal voice-9:N the probes assert.
func round7NativeStack(t *testing.T) (*Adapter, *registeredNativeProvider, *fakeProvider, *string) {
	t.Helper()
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","result":{"parts":[{"kind":"text","text":"Ready."}]}}`)
	}))
	t.Cleanup(agent.Close)
	media := newFakeProvider()
	provider, _, err := nativeAsyncTestProvider(t, media, "openai", agent.URL, func(cfg *LiveConfigFrame) {
		cfg.VoiceSessionID = "voice-9"
	})
	if err != nil {
		t.Fatal(err)
	}
	bound := new(string)
	provider.onDelegatedTask = func(taskID, turnID string) {
		if taskID == "call-2" {
			*bound = turnID
		}
	}
	return &Adapter{Session: &ManagedSession{ID: "voice-9"}, Provider: provider}, provider, media, bound
}

// Round 7 sub-case 1 (platform-9ph400.1.5): a delayed Done 1 on the
// provider receive path must not clear Final 2's captured transcript, so
// the full native delegation path (delegateTurns -> speechCall)
// still succeeds and binds voice-9:2 — for both a bare Done and an
// explicit-TurnID Done.
func TestRound7DelayedDonePreservesSuccessorHeardForDelegation(t *testing.T) {
	for _, tc := range []struct {
		name string
		done *LiveMessage
	}{
		{"bare", &LiveMessage{Done: true}},
		{"explicit", &LiveMessage{Done: true, TurnID: "voice-9:1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p, media, bound := round7NativeStack(t)
			final := func(itemID string) string {
				media.push(&LiveMessage{InputTranscript: "yes", InputTranscriptDone: true,
					ProviderMetadata: map[string]any{"item_id": itemID}})
				msg := receiveOne(t, p)
				if msg.TurnID == "" {
					t.Fatalf("final %s bound to no turn ID", itemID)
				}
				a.noteUserFinal(msg.TurnID)
				return msg.TurnID
			}
			providerAudio := func() {
				media.push(&LiveMessage{Audio: []byte{1, 0}})
				receiveOne(t, p)
			}
			interrupted := func() {
				media.push(&LiveMessage{Interrupted: true})
				receiveOne(t, p)
				msg := &LiveMessage{Interrupted: true}
				a.commitReply(msg, a.prepareReply(msg))
			}
			doneThrough := func(msg *LiveMessage) {
				media.push(msg)
				got := receiveOne(t, p)
				a.commitReply(got, a.prepareReply(got))
			}

			if got := final("item-1"); got != "voice-9:1" {
				t.Fatalf("final 1 bound to %q, want voice-9:1", got)
			}
			providerAudio()
			a.noteReplyAudio()
			interrupted()
			if got := final("item-2"); got != "voice-9:2" {
				t.Fatalf("final 2 bound to %q, want voice-9:2", got)
			}
			// Delayed Done 1: bare and explicit forms take the same path.
			delayed := *tc.done
			doneThrough(&delayed)
			p.heardMu.Lock()
			staleLeft := len(p.heardStaleDones)
			p.heardMu.Unlock()
			if staleLeft != 0 {
				t.Fatalf("provider stale Done queue = %d after delayed Done 1, want drained", staleLeft)
			}
			// The delegation must find Final 2's transcript intact.
			p.speechCall(ToolCall{ID: "call-2", Name: "ask_companion"}, p.heardEpoch).run()
			responses := media.responses()
			if len(responses) != 1 || responses[0].Response["error"] != nil || responses[0].Response["result"] != "Ready." {
				t.Fatalf("delegation responses = %+v, want one Ready. answer (no caller_speech_not_captured)", responses)
			}
			if *bound != "voice-9:2" {
				t.Fatalf("delegation bound to %q, want voice-9:2", *bound)
			}
			// Final 2's own Done finishes voice-9:2 cleanly.
			a.noteReplyAudio()
			doneThrough(&LiveMessage{Done: true})
			got := a.dialog.turnRecords.snapshot()
			if len(got) != 2 || got[0].TurnID != "voice-9:1" || got[1].TurnID != "voice-9:2" || !got[1].Completion {
				t.Fatalf("turns = %+v, want completed voice-9:2 after its own Done", got)
			}
		})
	}
}

// Round 7 sub-case 2 (platform-9ph400.1.5): an interrupted turn whose
// audio was muted before delivery (tracker recorded no audio/text reply)
// still leaves its Done in flight, so the delayed Done 1 must be consumed
// as stale for voice-9:1 and voice-9:2 must stay open and bind — never
// voice-9:3. The early-Done shape (Done 1 before Final 2) records nothing
// pending and Final 2's own Done still finishes it.
func TestRound7MutedInterruptedTurnDelayedDone(t *testing.T) {
	final := func(t *testing.T, a *Adapter, p *registeredNativeProvider, media *fakeProvider, itemID string) string {
		t.Helper()
		media.push(&LiveMessage{InputTranscript: "yes", InputTranscriptDone: true,
			ProviderMetadata: map[string]any{"item_id": itemID}})
		msg := receiveOne(t, p)
		if msg.TurnID == "" {
			t.Fatalf("final %s bound to no turn ID", itemID)
		}
		a.noteUserFinal(msg.TurnID)
		return msg.TurnID
	}
	doneThrough := func(t *testing.T, a *Adapter, p *registeredNativeProvider, media *fakeProvider, msg *LiveMessage) {
		t.Helper()
		media.push(msg)
		got := receiveOne(t, p)
		a.commitReply(got, a.prepareReply(got))
	}
	currentAndPending := func(a *Adapter) (string, []string) {
		tr := &a.dialog.turnRecords
		tr.mu.Lock()
		defer tr.mu.Unlock()
		current := ""
		if tr.current != nil {
			current = tr.current.TurnID
		}
		return current, append([]string(nil), tr.pendingStaleDoneTurns...)
	}

	// Muted-before-delivery interrupted turn 1.
	a, p, media, bound := round7NativeStack(t)
	if got := final(t, a, p, media, "item-1"); got != "voice-9:1" {
		t.Fatalf("final 1 bound to %q, want voice-9:1", got)
	}
	// The vendor's audio reaches the provider (and is admitted) but is
	// muted before delivery: the tracker never records a reply.
	media.push(&LiveMessage{Audio: []byte{1, 0}})
	receiveOne(t, p)
	a.replyActive.set(true)
	media.push(&LiveMessage{Interrupted: true})
	receiveOne(t, p)
	interrupted := &LiveMessage{Interrupted: true}
	a.commitReply(interrupted, a.prepareReply(interrupted))
	if got := final(t, a, p, media, "item-2"); got != "voice-9:2" {
		t.Fatalf("final 2 bound to %q, want voice-9:2", got)
	}
	if current, pending := currentAndPending(a); current != "voice-9:2" || len(pending) != 1 || pending[0] != "voice-9:1" {
		t.Fatalf("after final 2 current=%q pending=%v, want voice-9:2 open with voice-9:1 stale-pending", current, pending)
	}
	doneThrough(t, a, p, media, &LiveMessage{Done: true})
	if current, pending := currentAndPending(a); current != "voice-9:2" || len(pending) != 0 {
		t.Fatalf("after delayed Done 1 current=%q pending=%v, want voice-9:2 still open, queue drained", current, pending)
	}
	p.speechCall(ToolCall{ID: "call-2", Name: "ask_companion"}, p.heardEpoch).run()
	responses := media.responses()
	if len(responses) != 1 || responses[0].Response["error"] != nil || responses[0].Response["result"] != "Ready." {
		t.Fatalf("delegation responses = %+v, want one Ready. answer", responses)
	}
	if *bound != "voice-9:2" {
		t.Fatalf("delegation bound to %q, want voice-9:2 (not voice-9:3)", *bound)
	}
	a.noteReplyAudio()
	doneThrough(t, a, p, media, &LiveMessage{Done: true})
	got := a.dialog.turnRecords.snapshot()
	if len(got) != 2 || got[0].TurnID != "voice-9:1" || got[0].AudioReply || got[0].TextReply ||
		!got[0].DeliberateInterruption || got[0].Completion || got[1].TurnID != "voice-9:2" || !got[1].Completion {
		t.Fatalf("turns = %+v, want muted interrupted voice-9:1 then completed voice-9:2", got)
	}

	// Early Done: Done 1 lands BEFORE Final 2, so the tracker is already
	// closed (current nil, nothing pending) when Final 2 starts, and
	// Final 2's own bare Done finishes it rather than being eaten.
	a, p, media, _ = round7NativeStack(t)
	final(t, a, p, media, "item-1")
	media.push(&LiveMessage{Audio: []byte{1, 0}})
	receiveOne(t, p)
	a.noteReplyAudio()
	doneThrough(t, a, p, media, &LiveMessage{Done: true}) // Done 1, before Final 2
	if got := final(t, a, p, media, "item-2"); got != "voice-9:2" {
		t.Fatalf("early-Done final 2 bound to %q, want voice-9:2", got)
	}
	if current, pending := currentAndPending(a); current != "voice-9:2" || len(pending) != 0 {
		t.Fatalf("early-Done after final 2 current=%q pending=%v, want voice-9:2 open, nothing pending", current, pending)
	}
	if got := p.bindDelegatedTurn(p.turns, "yes", "call-2"); got != "voice-9:2" {
		t.Fatalf("early-Done delegation bound to %q, want voice-9:2", got)
	}
	a.noteReplyAudio()
	doneThrough(t, a, p, media, &LiveMessage{Done: true}) // Done 2 finishes turn 2
	got = a.dialog.turnRecords.snapshot()
	if len(got) != 2 || got[1].TurnID != "voice-9:2" || !got[1].Completion {
		t.Fatalf("early-Done turns = %+v, want voice-9:2 completed by its own Done", got)
	}
}

// Round 7 sub-case 3 (platform-9ph400.1.5): a bare delayed Done 1 that
// arrives after Final 2 has already started streaming text AND audio is
// still consumed as the oldest pending stale Done; voice-9:2 stays open,
// the delegation binds voice-9:2, and Done 2 finishes it cleanly.
func TestRound7BareDelayedDoneAfterSuccessorReplyStarted(t *testing.T) {
	a, p, media, _ := round7NativeStack(t)
	final := func(itemID string) string {
		media.push(&LiveMessage{InputTranscript: "yes", InputTranscriptDone: true,
			ProviderMetadata: map[string]any{"item_id": itemID}})
		msg := receiveOne(t, p)
		if msg.TurnID == "" {
			t.Fatalf("final %s bound to no turn ID", itemID)
		}
		a.noteUserFinal(msg.TurnID)
		return msg.TurnID
	}
	doneThrough := func(msg *LiveMessage) {
		media.push(msg)
		got := receiveOne(t, p)
		a.commitReply(got, a.prepareReply(got))
	}

	if got := final("item-1"); got != "voice-9:1" {
		t.Fatalf("final 1 bound to %q, want voice-9:1", got)
	}
	media.push(&LiveMessage{Audio: []byte{1, 0}})
	receiveOne(t, p)
	a.noteReplyAudio()
	media.push(&LiveMessage{Interrupted: true})
	receiveOne(t, p)
	interrupted := &LiveMessage{Interrupted: true}
	a.commitReply(interrupted, a.prepareReply(interrupted))
	if got := final("item-2"); got != "voice-9:2" {
		t.Fatalf("final 2 bound to %q, want voice-9:2", got)
	}
	// Final 2 starts streaming text, then audio, before Done 1 lands.
	media.push(&LiveMessage{OutputTranscript: "hello there"})
	textMsg := receiveOne(t, p)
	a.commitReply(textMsg, a.prepareReply(textMsg))
	media.push(&LiveMessage{Audio: []byte{1, 0}})
	receiveOne(t, p)
	a.noteReplyAudio()

	doneThrough(&LiveMessage{Done: true}) // bare delayed Done 1
	tr := &a.dialog.turnRecords
	tr.mu.Lock()
	current := ""
	if tr.current != nil {
		current = tr.current.TurnID
	}
	pending := len(tr.pendingStaleDoneTurns)
	tr.mu.Unlock()
	if current != "voice-9:2" || pending != 0 {
		t.Fatalf("after bare Done 1 current=%q pending=%d, want voice-9:2 still open, stale queue drained", current, pending)
	}
	if got := p.bindDelegatedTurn(p.turns, "yes", "call-2"); got != "voice-9:2" {
		t.Fatalf("delegation bound to %q, want voice-9:2 (not voice-9:3)", got)
	}
	doneThrough(&LiveMessage{Done: true}) // Done 2 finishes Final 2's turn
	got := a.dialog.turnRecords.snapshot()
	if len(got) != 2 || got[0].TurnID != "voice-9:1" || !got[0].DeliberateInterruption || got[0].Completion ||
		got[1].TurnID != "voice-9:2" || !got[1].TextReply || !got[1].AudioReply || got[1].DeliberateInterruption || !got[1].Completion {
		t.Fatalf("turns = %+v, want interrupted voice-9:1 then completed text+audio voice-9:2", got)
	}
}
