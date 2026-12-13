package cloudlink

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	testRemediationID  = "rem_0123456789abcdef01234567"
	testRemediationID2 = "rem_111122223333444455556666"
)

type gatewayStep struct {
	status  int
	pending *PendingRemediation
}

type fakeGateway struct {
	mu     sync.Mutex
	srv    *httptest.Server
	steps  []gatewayStep
	bodies []map[string]any
	raw    [][]byte
}

func (g *fakeGateway) handler(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/.well-known/openid-configuration":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"device_authorization_endpoint":%q,"token_endpoint":%q,"revocation_endpoint":%q}`,
			g.srv.URL+"/device", g.srv.URL+"/token", g.srv.URL+"/revoke")
	case r.URL.Path == "/token":
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"access-test","refresh_token":"refresh-test","expires_in":3600}`)
	case r.URL.Path == "/revoke":
		w.WriteHeader(http.StatusOK)
	case strings.HasPrefix(r.URL.Path, "/v1/connect/edge-devices/"):
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(body, &decoded)
		g.mu.Lock()
		g.bodies = append(g.bodies, decoded)
		g.raw = append(g.raw, append([]byte(nil), body...))
		step := gatewayStep{status: http.StatusOK}
		if len(g.steps) > 0 {
			step = g.steps[0]
			g.steps = g.steps[1:]
		}
		g.mu.Unlock()
		if step.status != http.StatusOK {
			w.WriteHeader(step.status)
			_, _ = io.WriteString(w, `{"error":"boom"}`)
			return
		}
		resp := map[string]any{"poll_after_seconds": 60}
		if step.pending != nil {
			resp["pending_remediation"] = step.pending
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *fakeGateway) push(steps ...gatewayStep) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.steps = append(g.steps, steps...)
}

func (g *fakeGateway) bodyAt(t *testing.T, i int) map[string]any {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if i >= len(g.bodies) {
		t.Fatalf("check-in body %d missing (%d recorded)", i, len(g.bodies))
	}
	return g.bodies[i]
}

func (g *fakeGateway) ackAt(t *testing.T, i int) map[string]any {
	t.Helper()
	body := g.bodyAt(t, i)
	ack, ok := body["remediation_result"].(map[string]any)
	if !ok {
		t.Fatalf("body %d has no remediation_result: %v", i, body)
	}
	return ack
}

func (g *fakeGateway) noAckAt(t *testing.T, i int) {
	t.Helper()
	body := g.bodyAt(t, i)
	if _, present := body["remediation_result"]; present {
		t.Fatalf("body %d unexpectedly carries remediation_result: %v", i, body["remediation_result"])
	}
}

func futurePending(id, action string) *PendingRemediation {
	return &PendingRemediation{
		RemediationID: id,
		Action:        action,
		RequestedAt:   time.Now().UTC().Add(-time.Minute).Format(time.RFC3339),
		ExpiresAt:     time.Now().UTC().Add(15 * time.Minute).Format(time.RFC3339),
	}
}

func setupRemediationManager(t *testing.T, report func() Report) (*Manager, *fakeGateway, string) {
	t.Helper()
	g := &fakeGateway{}
	g.srv = httptest.NewServer(http.HandlerFunc(g.handler))
	t.Cleanup(g.srv.Close)
	dir := t.TempDir()
	cred := &credential{
		DeviceID:     "dev_testinstanceid0000000000000000000001",
		Issuer:       g.srv.URL,
		ClientID:     "test-client",
		Audience:     "test-aud",
		RefreshToken: "refresh-test",
		LinkedAt:     time.Date(2026, 12, 11, 22, 0, 0, 0, time.UTC),
	}
	if err := saveCredential(dir, cred); err != nil {
		t.Fatalf("saveCredential: %v", err)
	}
	if report == nil {
		report = func() Report {
			return Report{Version: "1.2.3", Modes: []string{"assist"}, LANURL: "http://192.168.1.20:8080"}
		}
	}
	settings := Settings{
		Issuer:     g.srv.URL,
		ClientID:   "test-client",
		Audience:   "test-aud",
		Scope:      DefaultScope,
		GatewayURL: g.srv.URL,
		StateDir:   dir,
	}
	return NewManager(settings, nil, "1.2.3", report), g, dir
}

func mustCheckIn(t *testing.T, m *Manager) {
	t.Helper()
	if _, err := m.CheckIn(context.Background()); err != nil {
		t.Fatalf("CheckIn: %v", err)
	}
}

func TestRemediationCollectDiagnosticsLifecycle(t *testing.T) {
	m, g, _ := setupRemediationManager(t, nil)
	calls := 0
	m.SetRemediationHooks(RemediationHooks{
		CollectDiagnostics: func(context.Context) (string, error) {
			calls++
			return "diag ok", nil
		},
	})
	g.push(gatewayStep{status: 200, pending: futurePending(testRemediationID, ActionCollectDiagnostics)})
	g.push(gatewayStep{status: 200})
	g.push(gatewayStep{status: 200})

	mustCheckIn(t, m)
	if calls != 1 {
		t.Fatalf("hook calls = %d, want 1", calls)
	}
	st := m.Status()
	if st.LastRemediation == nil {
		t.Fatal("Status().LastRemediation is nil")
	}
	if st.LastRemediation.RemediationID != testRemediationID || st.LastRemediation.Action != ActionCollectDiagnostics ||
		st.LastRemediation.Status != "succeeded" || st.LastRemediation.ResultCode != "diagnostics_collected" {
		t.Fatalf("LastRemediation = %+v", st.LastRemediation)
	}
	if st.LastRemediation.ResultSummary != "diag ok" {
		t.Fatalf("summary = %q", st.LastRemediation.ResultSummary)
	}

	mustCheckIn(t, m)
	ack := g.ackAt(t, 1)
	if ack["remediation_id"] != testRemediationID || ack["status"] != "succeeded" ||
		ack["result_code"] != "diagnostics_collected" || ack["result_summary"] != "diag ok" {
		t.Fatalf("ack = %v", ack)
	}
	if calls != 1 {
		t.Fatalf("hook calls after ack = %d, want 1", calls)
	}

	mustCheckIn(t, m)
	g.noAckAt(t, 2)
}

func TestRemediationDefaultDiagnostics(t *testing.T) {
	m, g, _ := setupRemediationManager(t, nil)
	g.push(gatewayStep{status: 200, pending: futurePending(testRemediationID, ActionCollectDiagnostics)})
	g.push(gatewayStep{status: 200})
	mustCheckIn(t, m)
	mustCheckIn(t, m)
	ack := g.ackAt(t, 1)
	if ack["result_code"] != "diagnostics_collected" || ack["status"] != "succeeded" {
		t.Fatalf("ack = %v", ack)
	}
	summary, _ := ack["result_summary"].(string)
	if !strings.Contains(summary, "version=1.2.3") || !strings.Contains(summary, "arch=") ||
		!strings.Contains(summary, "modes=assist") || !strings.Contains(summary, "lan_url_configured=yes") {
		t.Fatalf("default summary = %q", summary)
	}
	if strings.Contains(summary, "192.168") {
		t.Fatalf("diagnostics leaked LAN address: %q", summary)
	}
}

func TestRemediationResyncSettingsRefreshesReport(t *testing.T) {
	currentMode := "assist"
	report := func() Report {
		return Report{Version: "1.2.3", Modes: []string{currentMode}}
	}
	m, g, _ := setupRemediationManager(t, report)
	calls := 0
	m.SetRemediationHooks(RemediationHooks{
		ResyncSettings: func(context.Context) (string, error) {
			calls++
			currentMode = "dictation"
			return "resynced fresh", nil
		},
	})
	g.push(gatewayStep{status: 200, pending: futurePending(testRemediationID, ActionResyncSettings)})
	g.push(gatewayStep{status: 200})
	mustCheckIn(t, m)
	mustCheckIn(t, m)
	if calls != 1 {
		t.Fatalf("resync calls = %d", calls)
	}
	ack := g.ackAt(t, 1)
	if ack["status"] != "succeeded" || ack["result_code"] != "settings_resynced" {
		t.Fatalf("ack = %v", ack)
	}
	reported, _ := g.bodyAt(t, 1)["reported"].(map[string]any)
	modes, _ := reported["modes"].([]any)
	if len(modes) != 1 || modes[0] != "dictation" {
		t.Fatalf("second check-in reported modes = %v, want refreshed [dictation]", modes)
	}
}

func TestRemediationRejectsUnknownAction(t *testing.T) {
	m, g, _ := setupRemediationManager(t, nil)
	calls := 0
	count := func(context.Context) (string, error) { calls++; return "should not run", nil }
	m.SetRemediationHooks(RemediationHooks{
		CollectDiagnostics: count, ResyncSettings: count,
		RestartAssistantService: count, RebootSafe: count,
	})
	g.push(gatewayStep{status: 200, pending: futurePending(testRemediationID, "exec_shell")})
	g.push(gatewayStep{status: 200})
	mustCheckIn(t, m)
	mustCheckIn(t, m)
	if calls != 0 {
		t.Fatalf("hooks ran %d times for unknown action", calls)
	}
	ack := g.ackAt(t, 1)
	if ack["status"] != "failed" || ack["result_code"] != "unsupported_action" ||
		ack["result_summary"] != "action is outside the closed remediation allowlist" {
		t.Fatalf("ack = %v", ack)
	}
}

func TestRemediationRejectsExpired(t *testing.T) {
	m, g, _ := setupRemediationManager(t, nil)
	calls := 0
	m.SetRemediationHooks(RemediationHooks{
		CollectDiagnostics: func(context.Context) (string, error) { calls++; return "late", nil },
	})
	expired := futurePending(testRemediationID, ActionCollectDiagnostics)
	expired.ExpiresAt = time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	g.push(gatewayStep{status: 200, pending: expired})
	g.push(gatewayStep{status: 200})
	mustCheckIn(t, m)
	mustCheckIn(t, m)
	if calls != 0 {
		t.Fatalf("expired hook ran %d times", calls)
	}
	ack := g.ackAt(t, 1)
	if ack["status"] != "failed" || ack["result_code"] != "remediation_expired" ||
		ack["result_summary"] != "remediation expired before execution" {
		t.Fatalf("ack = %v", ack)
	}
}

func TestRemediationDeduplicatesRepeatedID(t *testing.T) {
	m, g, _ := setupRemediationManager(t, nil)
	calls := 0
	m.SetRemediationHooks(RemediationHooks{
		CollectDiagnostics: func(context.Context) (string, error) {
			calls++
			return "diag ok", nil
		},
	})
	pending := futurePending(testRemediationID, ActionCollectDiagnostics)
	g.push(gatewayStep{status: 200, pending: pending})
	g.push(gatewayStep{status: 200, pending: pending})
	g.push(gatewayStep{status: 200})
	mustCheckIn(t, m)
	mustCheckIn(t, m)
	mustCheckIn(t, m)
	if calls != 1 {
		t.Fatalf("hook calls = %d, want exactly 1 across redelivery", calls)
	}
	ack1 := g.ackAt(t, 1)
	ack2 := g.ackAt(t, 2)
	if ack1["remediation_id"] != ack2["remediation_id"] || ack1["result_code"] != ack2["result_code"] ||
		ack1["result_summary"] != ack2["result_summary"] {
		t.Fatalf("cached ack differs: %v vs %v", ack1, ack2)
	}
}

func TestRemediationSanitizesHookOutput(t *testing.T) {
	if got, want := sanitizeResultSummary("hello\nworld\x07 again\r\nline\there\x7f!"), "hello world again line here!"; got != want {
		t.Fatalf("sanitizeResultSummary = %q, want %q", got, want)
	}
	long := sanitizeResultSummary(strings.Repeat("é", 600))
	if n := len(utf16.Encode([]rune(long))); n > 512 {
		t.Fatalf("long BMP summary UTF-16 units = %d, want <=512", n)
	}
	if !utf8.ValidString(long) {
		t.Fatalf("long summary is not valid UTF-8: %q", long)
	}
	for _, astral := range []string{
		strings.Repeat("😀", 512),
		strings.Repeat("a", 400) + strings.Repeat("😀", 112),
	} {
		san := sanitizeResultSummary(astral)
		if u := len(utf16.Encode([]rune(san))); u == 0 || u > 512 {
			t.Fatalf("astral summary UTF-16 units = %d, want 1..512", u)
		}
		if !utf8.ValidString(san) {
			t.Fatalf("astral summary invalid UTF-8: %q", san)
		}
	}
	if got := sanitizeResultCode("  Bad_CODE!! "); got != "bad_code" {
		t.Fatalf("sanitizeResultCode = %q", got)
	}
	if got := sanitizeResultCode("!!!"); got != "" {
		t.Fatalf("sanitizeResultCode invalid = %q, want empty", got)
	}
	if !isValidRemediationID(testRemediationID) || isValidRemediationID("rem_xyz") || isValidRemediationID("REM_0123456789ABCDEF01234567") {
		t.Fatal("isValidRemediationID misclassified")
	}

	m, g, _ := setupRemediationManager(t, nil)
	m.SetRemediationHooks(RemediationHooks{
		CollectDiagnostics: func(context.Context) (string, error) {
			return "dirty\nsummary\x07" + strings.Repeat("x", 600), nil
		},
	})
	g.push(gatewayStep{status: 200, pending: futurePending(testRemediationID, ActionCollectDiagnostics)})
	g.push(gatewayStep{status: 200})
	mustCheckIn(t, m)
	mustCheckIn(t, m)
	ack := g.ackAt(t, 1)
	summary, _ := ack["result_summary"].(string)
	if strings.ContainsAny(summary, "\n\r\t\x07\x7f") {
		t.Fatalf("ack summary carries control chars: %q", summary)
	}
	if n := utf8.RuneCountInString(summary); n == 0 || n > 512 {
		t.Fatalf("ack summary runes = %d", n)
	}
	if !strings.HasPrefix(summary, "dirty summary") {
		t.Fatalf("ack summary = %q", summary)
	}
}

func TestRemediationAckRetainedAcross500(t *testing.T) {
	m, g, _ := setupRemediationManager(t, nil)
	calls := 0
	m.SetRemediationHooks(RemediationHooks{
		CollectDiagnostics: func(context.Context) (string, error) { calls++; return "diag ok", nil },
	})
	g.push(gatewayStep{status: 200, pending: futurePending(testRemediationID, ActionCollectDiagnostics)})
	g.push(gatewayStep{status: 500})
	g.push(gatewayStep{status: 200})
	g.push(gatewayStep{status: 200})
	mustCheckIn(t, m)
	if _, err := m.CheckIn(context.Background()); err == nil {
		t.Fatal("expected 500 check-in error")
	}
	g.ackAt(t, 1) // the failed attempt carried the ack
	mustCheckIn(t, m)
	ack := g.ackAt(t, 2)
	if ack["remediation_id"] != testRemediationID || ack["status"] != "succeeded" {
		t.Fatalf("retried ack = %v", ack)
	}
	if calls != 1 {
		t.Fatalf("hook calls = %d, want 1", calls)
	}
	mustCheckIn(t, m)
	g.noAckAt(t, 3)
}

func TestRemediationUnlinkClearsState(t *testing.T) {
	m, g, dir := setupRemediationManager(t, nil)
	calls := 0
	m.SetRemediationHooks(RemediationHooks{
		CollectDiagnostics: func(context.Context) (string, error) { calls++; return "diag ok", nil },
	})
	pending := futurePending(testRemediationID, ActionCollectDiagnostics)
	g.push(gatewayStep{status: 200, pending: pending})
	mustCheckIn(t, m)
	if m.Status().LastRemediation == nil {
		t.Fatal("LastRemediation nil before unlink")
	}
	if _, err := m.Unlink(context.Background()); err != nil {
		t.Fatalf("Unlink: %v", err)
	}
	if st := m.Status(); st.LastRemediation != nil {
		t.Fatalf("LastRemediation after unlink = %+v", st.LastRemediation)
	}
	// A new link (different LinkedAt => different link identity) must not
	// inherit the ack, and the same remediation_id executes afresh.
	cred := &credential{
		DeviceID:     "dev_testinstanceid0000000000000000000001",
		Issuer:       g.srv.URL,
		ClientID:     "test-client",
		Audience:     "test-aud",
		RefreshToken: "refresh-test",
		LinkedAt:     time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC),
	}
	if err := saveCredential(dir, cred); err != nil {
		t.Fatalf("saveCredential relink: %v", err)
	}
	g.push(gatewayStep{status: 200, pending: pending})
	g.push(gatewayStep{status: 200})
	mustCheckIn(t, m)
	g.noAckAt(t, 1)
	if calls != 2 {
		t.Fatalf("hook calls after relink = %d, want 2 (dedup cleared)", calls)
	}
	mustCheckIn(t, m)
	if ack := g.ackAt(t, 2); ack["remediation_id"] != testRemediationID {
		t.Fatalf("relink ack = %v", ack)
	}
}

func TestRemediationRestartAndRebootFailClosedWithoutHooks(t *testing.T) {
	m, g, _ := setupRemediationManager(t, nil)
	// No hooks wired: both dangerous actions fail closed honestly.
	g.push(gatewayStep{status: 200, pending: futurePending(testRemediationID, ActionRestartAssistantService)})
	g.push(gatewayStep{status: 200, pending: futurePending(testRemediationID2, ActionRebootSafe)})
	g.push(gatewayStep{status: 200})
	mustCheckIn(t, m)
	mustCheckIn(t, m)
	restartAck := g.ackAt(t, 1)
	if restartAck["status"] != "failed" || restartAck["result_code"] != "restart_hook_unavailable" ||
		restartAck["result_summary"] != "no managed assistant restart hook is wired in this runtime" {
		t.Fatalf("restart ack = %v", restartAck)
	}
	mustCheckIn(t, m)
	rebootAck := g.ackAt(t, 2)
	if rebootAck["status"] != "failed" || rebootAck["result_code"] != "reboot_not_supported_in_server" ||
		rebootAck["result_summary"] != "speechkit-server runs as an unprivileged service and cannot reboot the host OS" {
		t.Fatalf("reboot ack = %v", rebootAck)
	}
}

func TestRemediationAckDroppedOnPermanent400(t *testing.T) {
	m, g, _ := setupRemediationManager(t, nil)
	m.SetRemediationHooks(RemediationHooks{
		CollectDiagnostics: func(context.Context) (string, error) { return "diag ok", nil },
	})
	g.push(gatewayStep{status: 200, pending: futurePending(testRemediationID, ActionCollectDiagnostics)})
	g.push(gatewayStep{status: 400})
	g.push(gatewayStep{status: 200})
	mustCheckIn(t, m)
	if _, err := m.CheckIn(context.Background()); err == nil {
		t.Fatal("expected 400 check-in error")
	}
	g.ackAt(t, 1) // 400 attempt carried the ack
	// Next check-in must succeed without the rejected ack so the channel never wedges.
	mustCheckIn(t, m)
	g.noAckAt(t, 2)
}

func TestRemediationRejectsMalformedExpiresAt(t *testing.T) {
	m, g, _ := setupRemediationManager(t, nil)
	calls := 0
	m.SetRemediationHooks(RemediationHooks{
		CollectDiagnostics: func(context.Context) (string, error) { calls++; return "should not run", nil },
	})
	g.push(gatewayStep{status: 200, pending: &PendingRemediation{
		RemediationID: testRemediationID,
		Action:        ActionCollectDiagnostics,
		ExpiresAt:     "not-a-timestamp",
	}})
	g.push(gatewayStep{status: 200})
	mustCheckIn(t, m)
	if calls != 0 {
		t.Fatalf("hook calls = %d, want 0 for malformed expires_at", calls)
	}
	mustCheckIn(t, m)
	ack := g.ackAt(t, 1)
	if ack["status"] != "failed" || ack["result_code"] != "invalid_expires_at" {
		t.Fatalf("malformed expiry ack = %v", ack)
	}
}

func TestRemediationConcurrentInFlightDedup(t *testing.T) {
	m, g, _ := setupRemediationManager(t, nil)
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	m.SetRemediationHooks(RemediationHooks{
		CollectDiagnostics: func(context.Context) (string, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			return "diag ok", nil
		},
	})
	pending := futurePending(testRemediationID, ActionCollectDiagnostics)
	g.push(gatewayStep{status: 200, pending: pending})
	g.push(gatewayStep{status: 200, pending: pending})
	g.push(gatewayStep{status: 200})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		mustCheckIn(t, m)
	}()
	<-started
	// Second concurrent CheckIn arrives while first hook is still running; it must not execute a second time.
	mustCheckIn(t, m)
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent hook calls = %d, want exactly 1", got)
	}
	mustCheckIn(t, m)
	ack := g.ackAt(t, 2)
	if ack["remediation_id"] != testRemediationID || ack["status"] != "succeeded" {
		t.Fatalf("ack after concurrent dedup = %v", ack)
	}
}

func TestRemediationUnlinkDuringHookLeavesNoCacheEntry(t *testing.T) {
	m, g, _ := setupRemediationManager(t, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	m.SetRemediationHooks(RemediationHooks{
		CollectDiagnostics: func(context.Context) (string, error) {
			close(started)
			<-release
			return "stale diag", nil
		},
	})
	g.push(gatewayStep{status: 200, pending: futurePending(testRemediationID, ActionCollectDiagnostics)})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		mustCheckIn(t, m)
	}()
	<-started
	if _, err := m.Unlink(context.Background()); err != nil {
		t.Fatalf("Unlink during hook: %v", err)
	}
	close(release)
	wg.Wait()

	m.mu.Lock()
	cacheLen := len(m.remediationCache)
	pendingAck := m.pendingAck
	lastRem := m.lastRemediation
	m.mu.Unlock()
	if cacheLen != 0 || pendingAck != nil || lastRem != nil {
		t.Fatalf("state leaked after Unlink during hook: cacheLen=%d pendingAck=%v lastRem=%v", cacheLen, pendingAck, lastRem)
	}
}
