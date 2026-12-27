//go:build linux

package voiceagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
)

// VoiceUsage is provider-authoritative connected time. The server starts the
// clock only after the realtime provider accepts the session and stops it when
// the adapter terminates.
type VoiceUsage struct {
	SessionID     string
	AISessionID   string
	Provider      string
	Duration      time.Duration
	ReservationID string
	// ReceiptToken is retained from the signed admission, never from media or
	// client frames. It authorizes only this reservation's final accounting.
	ReceiptToken string `json:"-"`
	// Segment numbers the reservations a renewed session settled in order;
	// each Cloud reservation settles exactly once under its own event.
	Segment int
	// Overage marks connected time that ran on the fail-open grace window of a
	// budget, quota or authority check that could not be verified
	// (D-2026-12-09-02). It carries no reservation, so it is recorded for
	// post-hoc settlement instead of settling a hold.
	Overage bool
	// Retained from the authenticated session owner, never from the expired
	// bridge credential or a client-controlled usage payload.
	OwnerUserID string
	OwnerOrgID  string
	// TurnIDs and TaskIDs are the opaque per-turn delivery IDs observed in
	// this session up to this segment (platform-9ph400.1.5). They ride in
	// ledger metadata only, joining the minutes row to the turn records;
	// they never change the reported value, so nothing counts twice.
	TurnIDs []string
	TaskIDs []string
	// TurnTasks pairs each newly reported turn with its newly reported
	// tasks; LateTurnTasks pairs a late task with its already-reported
	// turn (the turn itself is not re-reported).
	TurnTasks     []TurnTaskBinding
	LateTurnTasks []TurnTaskBinding
}

// voiceUsageEventID keeps the first reservation's historical event and gives
// every renewed reservation its own idempotency key.
func voiceUsageEventID(usage VoiceUsage) string {
	if usage.Segment > 0 {
		return "voice-session:" + usage.SessionID + ":r" + strconv.Itoa(usage.Segment) + ":connected"
	}
	return "voice-session:" + usage.SessionID + ":connected"
}

type UsageReporter interface {
	Report(context.Context, string, VoiceUsage) error
}

// A continuity stream has no spending authority. Keep ordinary reporting
// and settlement of any independently reserved usage unchanged.
func (h *Handler) reportSessionUsage(ctx context.Context, session *ManagedSession, usage VoiceUsage) {
	if session.Owner.VoiceInDoubt && usage.ReservationID == "" {
		if usage.Duration > 0 {
			slog.Info("voice.platform_usage", "workload", "conversation", "provider", usage.Provider, "connected_ms", usage.Duration.Milliseconds())
		}
		return
	}
	credential := session.DelegatedCredential
	if session.AgentAuthority != nil {
		// A renewed delegation replaces the mint credential for every later report.
		credential = session.AgentAuthority.Current().Credential
	}
	h.reportVoiceUsage(ctx, credential, usage)
}

func (h *Handler) reportUnstartedSession(ctx context.Context, session *ManagedSession) {
	if session.AnonymousGuide || session.VoiceBudget.ReservationID == "" {
		return
	}
	h.reportVoiceUsage(ctx, "", VoiceUsage{
		SessionID: session.ID, AISessionID: session.AISessionID, ReservationID: session.VoiceBudget.ReservationID,
		ReceiptToken: session.VoiceBudget.ReceiptToken,
		OwnerUserID:  session.Owner.UserID, OwnerOrgID: session.Owner.OrgID,
	})
}

// Credit-settlement telemetry bounds (platform-9ph400.1.5): the Gateway
// admits at most 32 turn bindings in total across turn_tasks and
// late_turn_tasks, and reads at most 8192 bytes. SpeechKit therefore caps
// the combined bindings at 32 and trims trailing telemetry until the
// payload is strictly under 7600 bytes — well below the Gateway limit —
// so telemetry can never break the financial settlement it rides on.
const (
	maxCreditSettlementBindings = 32
	maxCreditSettlementBytes    = 7600
)

// usageRetryDelays spaces the retries of a final receipt over about ten
// minutes, inside the hold's receipt grace in Cloud. The event id is stable,
// so a retry never charges twice.
var usageRetryDelays = []time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second, 90 * time.Second, 180 * time.Second, 300 * time.Second}

// usageSettlement counts the final receipts in flight (first send and
// retries), so shutdown waits for each of them before the process exits.
type usageSettlement struct {
	mu       sync.Mutex
	inflight int
	stop     chan struct{} // closed at shutdown: retries no longer back off
	stopOnce sync.Once
}

func newUsageSettlement() *usageSettlement {
	return &usageSettlement{stop: make(chan struct{})}
}

func (s *usageSettlement) begin() {
	s.mu.Lock()
	s.inflight++
	s.mu.Unlock()
}

func (s *usageSettlement) end() {
	s.mu.Lock()
	s.inflight--
	s.mu.Unlock()
}

func (s *usageSettlement) idle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inflight == 0
}

// pause waits out one retry delay; once shutdown has begun every retry
// follows a second after the previous one.
func (s *usageSettlement) pause(delay time.Duration) {
	select {
	case <-s.stop:
		time.Sleep(time.Second)
	default:
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-s.stop:
		}
	}
}

func (h *Handler) reportVoiceUsage(ctx context.Context, credential string, usage VoiceUsage) {
	if h.usage == nil {
		return
	}
	s := h.settlement
	if s != nil {
		s.begin()
	}
	// Teardown may outlive the request/credential. The existing hosted service
	// reporter signs a fresh, bounded owner-specific accounting request.
	err := h.sendVoiceUsage(ctx, credential, usage)
	if err == nil || s == nil || !usageRetryable(err) {
		if err != nil {
			slog.ErrorContext(ctx, "voiceagent: usage report failed", "session_id", usage.SessionID, "reservation_id", usage.ReservationID, "code", "usage_report_failed") // #nosec G706 -- IDs are structured attributes; upstream details may contain credentials.
		}
		if s != nil {
			s.end()
		}
		return
	}
	slog.Warn("voiceagent: usage report failed; retrying", "session_id", usage.SessionID, "reservation_id", usage.ReservationID, "code", "usage_report_retry") // #nosec G706 -- IDs are structured attributes; upstream details may contain credentials.
	go func() {
		defer s.end()
		for i, delay := range usageRetryDelays {
			s.pause(delay)
			err := h.sendVoiceUsage(ctx, credential, usage)
			if err == nil {
				slog.Info("voiceagent: usage report settled after retry", "session_id", usage.SessionID, "reservation_id", usage.ReservationID, "attempt", i+2) // #nosec G706 -- IDs are structured attributes.
				return
			}
			if !usageRetryable(err) {
				break
			}
		}
		slog.ErrorContext(ctx, "voiceagent: usage report failed", "session_id", usage.SessionID, "reservation_id", usage.ReservationID, "code", "usage_report_failed") // #nosec G706 -- IDs are structured attributes; upstream details may contain credentials.
	}()
}

func (h *Handler) sendVoiceUsage(ctx context.Context, credential string, usage VoiceUsage) error {
	// The receipt outlives the request that started the session, so the
	// caller hands in a context detached from that cancellation; this bound
	// keeps one attempt short.
	sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return h.usage.Report(sendCtx, credential, usage)
}

// Shutdown settles every Voice reservation this process holds before it
// exits: unconnected sessions at zero, live ones with their connected time,
// and the receipts still being retried are sent again every second until
// they land or ctx ends.
func (h *Handler) Shutdown(ctx context.Context) error {
	if h == nil || h.manager == nil {
		return nil
	}
	s := h.settlement
	if s != nil {
		s.stopOnce.Do(func() { close(s.stop) })
	}
	// Settlements run side by side: each may wait on the ledger.
	for _, settle := range h.manager.Drain() {
		go settle()
	}
	for !h.manager.Settled() || (s != nil && !s.idle()) {
		select {
		case <-ctx.Done():
			return errors.New("voiceagent: Voice reservations still unsettled at shutdown")
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil
}

// usageRejectedError is a non-2xx answer of the usage endpoint.
type usageRejectedError struct{ status int }

func (e usageRejectedError) Error() string {
	return fmt.Sprintf("voiceagent usage rejected with status %d", e.status)
}

// usageRetryable: transport failures, 5xx and 429 may succeed later; any
// other refusal and a local validation error will not.
func usageRetryable(err error) bool {
	var rejected usageRejectedError
	if errors.As(err, &rejected) {
		return rejected.status >= 500 || rejected.status == http.StatusTooManyRequests
	}
	return errors.Is(err, errUsageTransport)
}

var errUsageTransport = errors.New("voiceagent usage transport failed")

type HTTPUsageReporter struct {
	Endpoint         string
	Client           *http.Client
	CreditSettlement bool
}

func NewHTTPUsageReporter(endpoint string) *HTTPUsageReporter {
	return &HTTPUsageReporter{
		Endpoint: strings.TrimSpace(endpoint),
		Client:   netsec.NewClient(netsec.ClientOptions{Timeout: 5 * time.Second}),
	}
}

func (r *HTTPUsageReporter) Report(ctx context.Context, credential string, usage VoiceUsage) error {
	if strings.TrimSpace(credential) == "" {
		return errors.New("voiceagent usage credential is missing")
	}
	return r.report(ctx, usage, func(req *http.Request) error {
		req.Header.Set("Authorization", "Bearer "+credential)
		return nil
	}, false)
}

// report shares the ledger event and retry semantics across legacy bearer and
// hosted service credentials. A retry never creates a second usage event.
func (r *HTTPUsageReporter) report(ctx context.Context, usage VoiceUsage, authorize func(*http.Request) error, forbidRedirects bool) error {
	if r == nil || strings.TrimSpace(r.Endpoint) == "" {
		return errors.New("voiceagent usage endpoint is not configured")
	}
	if usage.Duration < 0 || (usage.Duration == 0 && usage.ReservationID == "" && !usage.Overage) || strings.TrimSpace(usage.SessionID) == "" {
		return errors.New("voiceagent usage is invalid")
	}
	metadata := map[string]string{
		"session_id":    usage.SessionID,
		"ai_session_id": usage.AISessionID,
		"provider":      usage.Provider,
	}
	if usage.Overage {
		// The minutes a fail-open grace window produced carry no reservation:
		// they are recorded so Cloud can settle them after the fact.
		metadata["overage"] = "true"
	}
	// Bounded join keys to the per-turn delivery telemetry (metadata only;
	// the event id and value above stay the single counted row).
	if len(usage.TurnIDs) > 0 {
		bounded, overflow := BoundedIDs(usage.TurnIDs, 128)
		metadata["turn_ids"] = strings.Join(bounded, ",")
		metadata["turn_count"] = strconv.Itoa(len(bounded) + overflow)
		if overflow > 0 {
			metadata["turns_truncated"] = strconv.Itoa(overflow)
		}
	}
	if len(usage.TaskIDs) > 0 {
		bounded, overflow := BoundedIDs(usage.TaskIDs, 128)
		metadata["task_ids"] = strings.Join(bounded, ",")
		metadata["task_count"] = strconv.Itoa(len(bounded) + overflow)
	}
	event := map[string]any{
		"tool": "SPEECHKIT",
		"events": []map[string]any{{
			"event_id": voiceUsageEventID(usage),
			"metric":   "audio_minutes",
			"value":    usage.Duration.Minutes(),
			"metadata": metadata,
		}},
	}
	if usage.ReservationID != "" {
		event["reservation_id"] = usage.ReservationID
		if usage.ReceiptToken != "" {
			event["reservation_receipt"] = usage.ReceiptToken
		}
	}
	// Credit-settlement telemetry is bounded twice over (below), and the
	// variables live at function scope so the size trim after the branch
	// can drop trailing telemetry without ever touching the counted
	// settlement fields.
	var (
		creditSettlement bool
		creditTurnIDs    []string
		creditTaskIDs    []string
		creditTurnPairs  []map[string]any
		creditLatePairs  []map[string]any
	)
	applyCreditTelemetry := func() {
		// Omit the optional slices entirely when nothing valid remains:
		// a nil slice would serialize as JSON null, which the Gateway
		// must never have to reject to settle the minutes. The counts are
		// the FULL deduped totals computed before any trimming, so a
		// trimmed slice still reports its exact remainder through them.
		if len(creditTurnIDs) > 0 {
			event["turn_ids"] = creditTurnIDs
		} else {
			delete(event, "turn_ids")
		}
		if len(creditTaskIDs) > 0 {
			event["task_ids"] = creditTaskIDs
		} else {
			delete(event, "task_ids")
		}
		if len(creditTurnPairs) > 0 {
			event["turn_tasks"] = creditTurnPairs
		} else {
			delete(event, "turn_tasks")
		}
		if len(creditLatePairs) > 0 {
			event["late_turn_tasks"] = creditLatePairs
		} else {
			delete(event, "late_turn_tasks")
		}
	}
	if r.CreditSettlement && !usage.Overage {
		if usage.ReservationID == "" || !strings.HasPrefix(usage.ReceiptToken, "vc1.") {
			return errors.New("voiceagent credit settlement requires a reservation receipt")
		}
		creditSettlement = true
		event = map[string]any{"reservation_id": usage.ReservationID, "reservation_receipt": usage.ReceiptToken, "actual_minutes": usage.Duration.Minutes()}
		// The same bounded join keys ride the credit settlement so the
		// Gateway can emit its turn-delivery usage event; minutes stay the
		// only counted value. turn_count/task_count always carry the full
		// deduped totals (the remainder mechanism), even when the ID lists
		// or bindings below are trimmed to fit the Gateway's limits.
		if len(usage.TurnIDs) > 0 {
			bounded, overflow := BoundedIDs(usage.TurnIDs, 32)
			creditTurnIDs = bounded
			if total := len(bounded) + overflow; total > 0 {
				event["turn_count"] = total
			}
		}
		if len(usage.TaskIDs) > 0 {
			bounded, overflow := BoundedIDs(usage.TaskIDs, 32)
			creditTaskIDs = bounded
			if total := len(bounded) + overflow; total > 0 {
				event["task_count"] = total
			}
		}
		bindings := func(list []TurnTaskBinding) []map[string]any {
			out := make([]map[string]any, 0, len(list))
			for _, b := range list {
				tasks, _ := BoundedIDs(b.TaskIDs, 32)
				if b.TurnID == "" || !opaqueVoiceID.MatchString(b.TurnID) {
					continue
				}
				entry := map[string]any{"turn_id": b.TurnID}
				if len(tasks) > 0 {
					entry["task_ids"] = tasks
				}
				out = append(out, entry)
			}
			return out
		}
		creditTurnPairs = bindings(usage.TurnTasks)
		creditLatePairs = bindings(usage.LateTurnTasks)
		// ONE combined binding budget across turn_tasks + late_turn_tasks:
		// at most 32 bindings ever ride the settlement. Overflow drops
		// from the trailing end (late bindings are the most recent
		// telemetry and the first to go); the turns/tasks themselves stay
		// counted in full turn_count/task_count above.
		for len(creditTurnPairs)+len(creditLatePairs) > maxCreditSettlementBindings {
			if len(creditLatePairs) > 0 {
				creditLatePairs = creditLatePairs[:len(creditLatePairs)-1]
			} else {
				creditTurnPairs = creditTurnPairs[:len(creditTurnPairs)-1]
			}
		}
		applyCreditTelemetry()
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("encode voiceagent usage: %w", err)
	}
	// Hard size bound: the Gateway reads at most 8192 bytes, and a payload
	// over that would fail the financial settlement itself. Trim trailing
	// telemetry bindings (then trailing ID lists) until the payload fits
	// strictly under maxCreditSettlementBytes. reservation_id,
	// reservation_receipt, actual_minutes and the exact
	// turn_count/task_count totals are never trimmed, and trimming never
	// fails the settlement — worst case every binding and ID list is
	// dropped and only the counted settlement rides.
	for creditSettlement && len(payload) > maxCreditSettlementBytes {
		trimmed := true
		switch {
		case len(creditLatePairs) > 0:
			creditLatePairs = creditLatePairs[:len(creditLatePairs)-1]
		case len(creditTurnPairs) > 0:
			creditTurnPairs = creditTurnPairs[:len(creditTurnPairs)-1]
		case len(creditTaskIDs) > 0:
			creditTaskIDs = creditTaskIDs[:len(creditTaskIDs)-1]
		case len(creditTurnIDs) > 0:
			creditTurnIDs = creditTurnIDs[:len(creditTurnIDs)-1]
		default:
			trimmed = false
		}
		if !trimmed {
			break
		}
		applyCreditTelemetry()
		payload, err = json.Marshal(event)
		if err != nil {
			return fmt.Errorf("encode voiceagent usage: %w", err)
		}
	}
	client := r.Client
	if client == nil {
		client = netsec.NewClient(netsec.ClientOptions{Timeout: 5 * time.Second})
	}
	if forbidRedirects || usage.ReceiptToken != "" {
		// Redirects can retain custom service-auth headers or replay a receipt
		// in the POST body. Both capabilities are bound to the configured broker.
		isolated := *client
		isolated.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &isolated
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.Endpoint, bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("create voiceagent usage request: %w", err)
		}
		if err := authorize(req); err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("send voiceagent usage: %w: %w", errUsageTransport, err)
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		lastErr = usageRejectedError{status: resp.StatusCode}
		if resp.StatusCode < 500 {
			break
		}
	}
	return lastErr
}
