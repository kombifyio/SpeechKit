package wssession

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustManager(t *testing.T, opts Options) *SessionManager {
	t.Helper()
	if len(opts.TicketSecret) == 0 {
		opts.TicketSecret = []byte("super-secret-key-16+bytes")
	}
	m, err := NewSessionManager(opts)
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	return m
}

func TestSessionManager_RequiresSecret(t *testing.T) {
	_, err := NewSessionManager(Options{TicketSecret: []byte("short")})
	if err == nil {
		t.Fatalf("expected error for short ticket secret")
	}
}

func TestSessionManager_GeneratesSecretWhenAbsent(t *testing.T) {
	m, err := NewSessionManager(Options{})
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}
	if len(m.opts.TicketSecret) < 16 {
		t.Fatalf("expected auto-generated secret to be >= 16 bytes, got %d", len(m.opts.TicketSecret))
	}
}

func TestSessionManager_DefaultTicketTTL(t *testing.T) {
	m := mustManager(t, Options{})
	if m.opts.TicketTTL != 90*time.Second {
		t.Fatalf("TicketTTL = %s, want 90s default", m.opts.TicketTTL)
	}
}

func TestSessionManager_CreateAndGet(t *testing.T) {
	m := mustManager(t, Options{})
	session, ticket, err := m.Create(Identity{UserID: "u1", OrgID: "o1"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if session.ID == "" || session.Owner.UserID != "u1" || session.State != StatePendingWS {
		t.Fatalf("unexpected session: %+v", session)
	}
	if ticket == "" {
		t.Fatalf("Create returned empty ticket")
	}
	got, err := m.Get(session.ID)
	if err != nil || got.ID != session.ID {
		t.Fatalf("Get: %v got=%+v", err, got)
	}
}

func TestSessionManager_CreateRejectsEmptyOwner(t *testing.T) {
	m := mustManager(t, Options{})
	if _, _, err := m.Create(Identity{}); err == nil {
		t.Fatalf("expected error when owner is empty")
	}
}

func TestSessionManager_PerIdentityLimit(t *testing.T) {
	m := mustManager(t, Options{MaxPerIdentitySessions: 2})
	for i := 0; i < 2; i++ {
		if _, _, err := m.Create(Identity{UserID: "u1"}); err != nil {
			t.Fatalf("create #%d: %v", i, err)
		}
	}
	_, _, err := m.Create(Identity{UserID: "u1"})
	if err != ErrIdentityLimitExceeded {
		t.Fatalf("expected ErrIdentityLimitExceeded, got %v", err)
	}
	// Different user is unaffected.
	if _, _, err := m.Create(Identity{UserID: "u2"}); err != nil {
		t.Fatalf("other user create: %v", err)
	}
}

func TestSessionManager_GlobalLimit(t *testing.T) {
	m := mustManager(t, Options{MaxGlobalSessions: 1})
	if _, _, err := m.Create(Identity{UserID: "u1"}); err != nil {
		t.Fatalf("create #1: %v", err)
	}
	_, _, err := m.Create(Identity{UserID: "u2"})
	if err != ErrGlobalLimitExceeded {
		t.Fatalf("expected ErrGlobalLimitExceeded, got %v", err)
	}
}

func TestSessionManager_RemoveDecrementsCounts(t *testing.T) {
	m := mustManager(t, Options{MaxPerIdentitySessions: 1})
	s1, _, _ := m.Create(Identity{UserID: "u1"})
	m.Remove(s1.ID)
	if _, _, err := m.Create(Identity{UserID: "u1"}); err != nil {
		t.Fatalf("create after remove: %v", err)
	}
}

func TestSessionManager_Attach(t *testing.T) {
	m := mustManager(t, Options{})
	s, _, _ := m.Create(Identity{UserID: "u1"})
	if err := m.Attach(s.ID); err != nil {
		t.Fatalf("attach: %v", err)
	}
	// Second attach rejected.
	if err := m.Attach(s.ID); err != ErrSessionAlreadyActive {
		t.Fatalf("second attach: %v", err)
	}
}

func TestSessionManager_AttachUnknownFails(t *testing.T) {
	m := mustManager(t, Options{})
	if err := m.Attach("no-such-id"); err != ErrSessionNotFound {
		t.Fatalf("expected ErrSessionNotFound, got %v", err)
	}
}

func TestSessionManager_VerifyTicketHappyPath(t *testing.T) {
	m := mustManager(t, Options{})
	s, ticket, _ := m.Create(Identity{UserID: "u1"})
	if err := m.VerifyTicket(s.ID, ticket); err != nil {
		t.Fatalf("verify: %v", err)
	}
}

func TestSessionManager_VerifyTicketRejectsWrongSession(t *testing.T) {
	m := mustManager(t, Options{})
	_, ticket, _ := m.Create(Identity{UserID: "u1"})
	if err := m.VerifyTicket("some-other-session-id", ticket); err != ErrInvalidTicket {
		t.Fatalf("expected ErrInvalidTicket, got %v", err)
	}
}

func TestSessionManager_VerifyTicketRejectsExpired(t *testing.T) {
	now := time.Now().UTC()
	clock := &mutableClock{t: now}
	m := mustManager(t, Options{TicketTTL: 10 * time.Second, Clock: clock.Now})
	s, ticket, _ := m.Create(Identity{UserID: "u1"})
	clock.Set(now.Add(20 * time.Second))
	if err := m.VerifyTicket(s.ID, ticket); err != ErrSessionExpired {
		t.Fatalf("expected ErrSessionExpired, got %v", err)
	}
}

func TestSessionManager_VerifyTicketRejectsTampered(t *testing.T) {
	m := mustManager(t, Options{})
	s, ticket, _ := m.Create(Identity{UserID: "u1"})

	raw, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil {
		t.Fatalf("decode ticket: %v", err)
	}
	// Flip a bit in the HMAC portion.
	raw[len(raw)-1] ^= 0x01
	tampered := base64.RawURLEncoding.EncodeToString(raw)
	if err := m.VerifyTicket(s.ID, tampered); err != ErrInvalidTicket {
		t.Fatalf("expected ErrInvalidTicket, got %v", err)
	}
}

func TestSessionManager_VerifyTicketRejectsGarbage(t *testing.T) {
	m := mustManager(t, Options{})
	for _, bad := range []string{"", "!!!", strings.Repeat("A", 16)} {
		if err := m.VerifyTicket("sid", bad); err != ErrInvalidTicket {
			t.Fatalf("expected ErrInvalidTicket for %q, got %v", bad, err)
		}
	}
}

func TestSessionManager_List(t *testing.T) {
	m := mustManager(t, Options{})
	_, _, _ = m.Create(Identity{UserID: "u1"})
	_, _, _ = m.Create(Identity{UserID: "u1"})
	_, _, _ = m.Create(Identity{UserID: "u2"})

	u1 := m.List("u1")
	if len(u1) != 2 {
		t.Fatalf("u1 list len = %d want 2", len(u1))
	}
	all := m.List("")
	if len(all) != 3 {
		t.Fatalf("all list len = %d want 3", len(all))
	}
}

func TestSessionManager_Stats(t *testing.T) {
	m := mustManager(t, Options{MaxGlobalSessions: 5, MaxPerIdentitySessions: 2})
	s1, _, _ := m.Create(Identity{UserID: "u1"})
	_, _, _ = m.Create(Identity{UserID: "u1"})
	_, _, _ = m.Create(Identity{UserID: "u2"})
	if err := m.Attach(s1.ID); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	stats := m.Stats("u1")
	if stats.TotalSessions != 3 {
		t.Fatalf("TotalSessions = %d, want 3", stats.TotalSessions)
	}
	if stats.ActiveSessions != 1 || stats.PendingSessions != 2 {
		t.Fatalf("active/pending = %d/%d, want 1/2", stats.ActiveSessions, stats.PendingSessions)
	}
	if stats.IdentitySessions != 2 {
		t.Fatalf("IdentitySessions = %d, want 2", stats.IdentitySessions)
	}
	if stats.MaxGlobalSessions != 5 || stats.MaxPerIdentitySessions != 2 {
		t.Fatalf("limits = %d/%d, want 5/2", stats.MaxGlobalSessions, stats.MaxPerIdentitySessions)
	}
}

func TestSessionManager_ConcurrentCreates(t *testing.T) {
	m := mustManager(t, Options{MaxGlobalSessions: 50, MaxPerIdentitySessions: 50})
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, _, err := m.Create(Identity{UserID: "u1"}); err != nil {
				t.Errorf("concurrent create #%d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	if got := len(m.List("u1")); got != 50 {
		t.Fatalf("concurrent creates produced %d sessions, want 50", got)
	}
}

func TestSessionManager_TicketStructureIsStable(t *testing.T) {
	// The ticket is 8 bytes expiry + sessionID + 32 bytes HMAC. We verify
	// the minimum decoded length so encoding changes don't silently shorten
	// the signature.
	m := mustManager(t, Options{})
	s, ticket, _ := m.Create(Identity{UserID: "u1"})
	raw, _ := base64.RawURLEncoding.DecodeString(ticket)
	if len(raw) < 8+len(s.ID)+sha256.Size {
		t.Fatalf("ticket too short: %d bytes", len(raw))
	}
}

// ── test helpers ────────────────────────────────────────────────────────────

// Public-guide identities cannot use the account preparation allowance.
func TestSessionManager_AnonymousAdmissionRetainsTotalCap(t *testing.T) {
	m := mustManager(t, Options{MaxPerIdentitySessions: 1, MaxPreparedPerIdentitySessions: 4})
	owner := Identity{UserID: "anonymous:guide", Role: "anonymous", Plan: "anonymous"}
	first, _, err := m.Create(owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Create(owner); err != ErrIdentityLimitExceeded {
		t.Fatalf("second public preparation: %v", err)
	}
	if err := m.Attach(first.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Create(owner); err != ErrIdentityLimitExceeded {
		t.Fatalf("public standby bypassed total cap: %v", err)
	}
}

// Active admission is a quota/security boundary. A journey cannot reliably
// schedule simultaneous starts; prove the atomic handoff and failed-start
// release here, while sk-e2e proves the HTTP/standby preparation regression.
func TestSessionManager_ConcurrentConversationAdmission(t *testing.T) {
	m := mustManager(t, Options{MaxPerIdentitySessions: 1, MaxPreparedPerIdentitySessions: 4})
	var sessions []*ManagedSession
	for i := 0; i < 4; i++ {
		s, _, err := m.Create(Identity{UserID: "same-account"})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Attach(s.ID); err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, s)
	}
	start := make(chan struct{})
	results := make(chan string, len(sessions))
	for _, s := range sessions {
		go func() {
			<-start
			err := m.StartConversation(s.ID)
			if err == nil {
				results <- s.ID
				return
			}
			if err != ErrIdentityLimitExceeded {
				t.Errorf("start: %v", err)
			}
			results <- ""
		}()
	}
	close(start)
	var winner string
	wins := 0
	for range sessions {
		if id := <-results; id != "" {
			winner = id
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("admitted %d concurrent conversations, want 1", wins)
	}
	stats := m.Stats("same-account")
	if stats.ActiveSessions != 1 || stats.PendingSessions != 3 {
		t.Fatalf("counts: %+v", stats)
	}
	spare, _, err := m.Create(Identity{UserID: "same-account"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Attach(spare.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.StartConversation(spare.ID); err != ErrIdentityLimitExceeded {
		t.Fatalf("start spare: %v", err)
	}
	stopped := false
	if err := m.SetConversationStop(winner, func() { stopped = true }); err != nil {
		t.Fatal(err)
	}
	m.Remove(winner)
	if !stopped {
		t.Fatal("DELETE did not request adapter shutdown")
	}
	if err := m.StartConversation(spare.ID); err != ErrIdentityLimitExceeded {
		t.Fatalf("DELETE released capacity before provider teardown: %v", err)
	}
	m.FinishConversation(winner) // provider-connect-failure/teardown path
	if err := m.StartConversation(spare.ID); err != nil {
		t.Fatalf("slot not released: %v", err)
	}
}

type mutableClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *mutableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *mutableClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// D-2026-10-26-14: the running cap counts one device, never the account, and
// the global abuse ceiling counts running conversations only.
func TestSessionManager_HouseholdDevicesAdmittedIndependently(t *testing.T) {
	m := mustManager(t, Options{MaxGlobalSessions: 2, MaxPerIdentitySessions: 1, MaxPreparedPerIdentitySessions: 2})
	open := func(device string) *ManagedSession {
		t.Helper()
		s, _, err := m.Create(Identity{UserID: "household", DeviceID: device})
		if err != nil {
			t.Fatalf("prepare on %q: %v", device, err)
		}
		if err := m.Attach(s.ID); err != nil {
			t.Fatal(err)
		}
		return s
	}
	kitchen, kitchenSpare, office := open("dev_kitchen"), open("dev_kitchen"), open("dev_office")
	if _, _, err := m.Create(Identity{UserID: "household", DeviceID: "dev_kitchen"}); err != ErrIdentityLimitExceeded {
		t.Fatalf("third prepared session on one device: %v", err)
	}
	if err := m.StartConversation(kitchen.ID); err != nil {
		t.Fatalf("kitchen start: %v", err)
	}
	if err := m.StartConversation(office.ID); err != nil {
		t.Fatalf("a running kitchen conversation refused the office device: %v", err)
	}
	if err := m.StartConversation(kitchenSpare.ID); err != ErrIdentityLimitExceeded {
		t.Fatalf("second running conversation on one device: %v", err)
	}
	// Prepared sessions never take global capacity; starting one does.
	hall := open("dev_hall")
	if err := m.StartConversation(hall.ID); err != ErrGlobalLimitExceeded {
		t.Fatalf("start beyond the running ceiling: %v", err)
	}
	m.FinishConversation(office.ID)
	if err := m.StartConversation(hall.ID); err != nil {
		t.Fatalf("ceiling not released by a finished conversation: %v", err)
	}
	if err := m.StartVoiceMedia(kitchenSpare.ID); err != ErrGlobalLimitExceeded {
		t.Fatalf("a soft device cap bypassed the global ceiling: %v", err)
	}
	m.FinishConversation(hall.ID)
	if err := m.StartVoiceMedia(kitchenSpare.ID); err != nil {
		t.Fatalf("a device quota refused the speaking socket: %v", err)
	}
	if err := m.StartVoiceMedia(open("dev_porch").ID); err != ErrGlobalLimitExceeded {
		t.Fatalf("a soft device admission did not count against global capacity: %v", err)
	}
}

// Device ids cannot multiply the per-device caps without limit: an account
// holds sessions on at most MaxDevicesPerAccount devices at once.
func TestSessionManager_AccountDeviceBound(t *testing.T) {
	m := mustManager(t, Options{MaxPreparedPerIdentitySessions: 1, MaxDevicesPerAccount: 2})
	first, _, err := m.Create(Identity{UserID: "u", DeviceID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Create(Identity{UserID: "u", DeviceID: "b"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Create(Identity{UserID: "u", DeviceID: "c"}); err != ErrAccountDeviceLimitExceeded {
		t.Fatalf("third device: %v", err)
	}
	if _, _, err := m.Create(Identity{UserID: "other", DeviceID: "c"}); err != nil {
		t.Fatalf("another account was bounded: %v", err)
	}
	m.Remove(first.ID)
	if _, _, err := m.Create(Identity{UserID: "u", DeviceID: "c"}); err != nil {
		t.Fatalf("device bound not released: %v", err)
	}
}

func testModeBinding(t *testing.T, nonce, admission, reservation string, expiresAt int64) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"version": 1, "kind": "platform-mode", "admission": admission, "sessionNonce": nonce, "reservationId": reservation, "expiresAt": expiresAt})
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// A renewal keeps the session's own nonce, admission kind and route and only moves the expiry forward;
// anything else (another session's binding, a later-looking binding of another kind, an older or equal expiry,
// another route, no signature) is refused and leaves the live binding untouched.
func TestModeAuthorityRenewsOnlyTheSameSessionForward(t *testing.T) {
	now := time.Now().Unix()
	endpoint := "https://gateway.example/v1/ai/responses"
	first := testModeBinding(t, "nonce-1", "plain", "res-1", now+600)
	authority, err := NewModeAuthority(first, "sig-1", endpoint, now+600)
	if err != nil {
		t.Fatal(err)
	}
	refused := map[string]struct {
		binding, signature, endpoint string
		expiresAt                    int64
	}{
		"other session": {testModeBinding(t, "nonce-2", "plain", "res-2", now+1200), "sig", endpoint, now + 1200},
		"other kind":    {testModeBinding(t, "nonce-1", "registered", "res-2", now+1200), "sig", endpoint, now + 1200},
		"same expiry":   {testModeBinding(t, "nonce-1", "plain", "res-2", now+600), "sig", endpoint, now + 600},
		"earlier":       {testModeBinding(t, "nonce-1", "plain", "res-2", now+300), "sig", endpoint, now + 300},
		"other route":   {testModeBinding(t, "nonce-1", "plain", "res-2", now+1200), "sig", "https://gateway.example/v1/ai/models", now + 1200},
		"unsigned":      {testModeBinding(t, "nonce-1", "plain", "res-2", now+1200), "", endpoint, now + 1200},
		"no nonce":      {testModeBinding(t, "", "plain", "res-2", now+1200), "sig", endpoint, now + 1200},
	}
	for name, renewal := range refused {
		if authority.Renew(renewal.binding, renewal.signature, renewal.endpoint, renewal.expiresAt) == nil {
			t.Fatalf("%s: renewal must be refused", name)
		}
	}
	if binding, signature, _, expiresAt := authority.Current(); binding != first || signature != "sig-1" || expiresAt != now+600 {
		t.Fatal("a refused renewal must leave the live binding untouched")
	}
	later := testModeBinding(t, "nonce-1", "plain", "res-2", now+1200)
	if err := authority.Renew(later, "sig-2", endpoint, now+1200); err != nil {
		t.Fatalf("the same session's later binding must renew: %v", err)
	}
	if binding, signature, _, expiresAt := authority.Current(); binding != later || signature != "sig-2" || expiresAt != now+1200 || authority.ReservationID() != "res-2" {
		t.Fatal("a renewal must replace the pair, the expiry and the reservation together")
	}
	if _, err := NewModeAuthority(testModeBinding(t, "nonce-1", "plain", "", now+600), "sig", endpoint, now+600); err == nil {
		t.Fatal("a binding without its reservation must not start an authority")
	}
}

// A session that holds a platform-mode binding reports its end to the Gateway's live registry exactly once, on every
// way it ends (client delete, a finished conversation with the adapter's reason, a drain), with the first recorded
// reason; a session without a binding reports nothing.
func TestModeSessionEndIsReportedOncePerEnd(t *testing.T) {
	type ended struct{ id, reason string }
	reports := make(chan ended, 8)
	m := mustManager(t, Options{})
	m.SetModeEndHook(func(id string, _ Identity, _ *ModeAuthority, reason string) { reports <- ended{id, reason} })
	now := time.Now().Unix()
	endpoint := "https://gateway.example/v1/ai/responses"
	newSession := func(withMode bool) *ManagedSession {
		t.Helper()
		session, _, err := m.Create(Identity{UserID: "u1", OrgID: "o1"})
		if err != nil {
			t.Fatal(err)
		}
		if withMode {
			if session.ModeAuthority, err = NewModeAuthority(testModeBinding(t, "nonce-"+session.ID, "plain", "res-1", now+600), "sig", endpoint, now+600); err != nil {
				t.Fatal(err)
			}
		}
		return session
	}
	wait := func(want ended) {
		t.Helper()
		select {
		case got := <-reports:
			if got != want {
				t.Fatalf("report = %+v, want %+v", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no end report for %+v", want)
		}
	}
	none := func() {
		t.Helper()
		select {
		case got := <-reports:
			t.Fatalf("unexpected report %+v", got)
		case <-time.After(100 * time.Millisecond):
		}
	}

	deleted := newSession(true)
	m.Remove(deleted.ID)
	m.Remove(deleted.ID)
	wait(ended{deleted.ID, "client_ended"})
	none()

	finished := newSession(true)
	if err := m.Attach(finished.ID); err != nil {
		t.Fatal(err)
	}
	m.SetEndReason(finished.ID, "provider_failed")
	m.SetEndReason(finished.ID, "socket_closed") // the first reason wins
	m.FinishConversation(finished.ID)
	wait(ended{finished.ID, "provider_failed"})

	plain := newSession(false)
	m.Remove(plain.ID)
	none()

	drained := newSession(true)
	m.Drain()
	wait(ended{drained.ID, "server_closed"})
}

// A binding attached to a session that closed while it was being minted is never lost: the attach reports the
// end itself and tells the caller to refuse the mint, while a live session keeps its binding under the lock.
func TestAttachModeAuthorityNeverMissesAnEndThatRacesTheMint(t *testing.T) {
	reports := make(chan string, 4)
	m := mustManager(t, Options{})
	m.SetModeEndHook(func(id string, _ Identity, _ *ModeAuthority, reason string) { reports <- id + ":" + reason })
	now := time.Now().Unix()
	authority, err := NewModeAuthority(testModeBinding(t, "nonce-1", "plain", "res-1", now+600), "sig", "https://gateway.example/v1/ai/responses", now+600)
	if err != nil {
		t.Fatal(err)
	}
	owner := Identity{UserID: "u1", OrgID: "o1"}
	live, _, err := m.Create(owner)
	if err != nil {
		t.Fatal(err)
	}
	if !m.AttachModeAuthority(live.ID, owner, authority) || m.ModeAuthorityOf(live.ID) != authority {
		t.Fatal("a live session must keep the attached binding")
	}
	gone, _, err := m.Create(owner)
	if err != nil {
		t.Fatal(err)
	}
	m.Remove(gone.ID) // closes while the mint is still filling the session in
	if m.AttachModeAuthority(gone.ID, owner, authority) {
		t.Fatal("a closed session must refuse the attach")
	}
	select {
	case got := <-reports:
		if got != gone.ID+":socket_closed" {
			t.Fatalf("report = %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the end that raced the mint was never reported")
	}
}

// A registered-agent session's delegation is swapped only for the same agent, route and chat with a strictly
// later deadline; any other renewal is refused and leaves the current delegation and deadline in force.
func TestAgentAuthorityRenewsOnlyTheSameSessionDelegation(t *testing.T) {
	now := time.Now().Unix()
	delegation := func(lease, credential string, expiresAt int64, instance string) AgentDelegation {
		return AgentDelegation{Lease: lease, Credential: credential, CredentialExpiresAt: expiresAt, InstanceAuth: instance, ExpiresAt: expiresAt}
	}
	target, endpoint, chat := "orchestrator", "https://agents.example/a2a/agents/orchestrator", "chat-1"
	if _, err := NewAgentAuthority(target, endpoint, "", delegation("lease-1", "credential-1", now+60, "")); err == nil {
		t.Fatal("a delegation without its chat must be refused")
	}
	if _, err := NewAgentAuthority(target, endpoint, chat, delegation("lease-1", "credential-1", now-1, "")); err == nil {
		t.Fatal("an expired delegation must be refused")
	}
	authority, err := NewAgentAuthority(target, endpoint, chat, delegation("lease-1", "credential-1", now+60, ""))
	if err != nil {
		t.Fatalf("NewAgentAuthority: %v", err)
	}
	renewed := delegation("lease-2", "credential-2", now+600, "")
	beyond := renewed
	beyond.CredentialExpiresAt = now + 300
	refused := map[string]func() error{
		"other agent": func() error { return authority.Renew("other-agent", endpoint, chat, renewed) },
		"other route": func() error {
			return authority.Renew(target, "https://agents.example/a2a/agents/other-agent", chat, renewed)
		},
		"other chat": func() error { return authority.Renew(target, endpoint, "chat-other", renewed) },
		"earlier": func() error {
			return authority.Renew(target, endpoint, chat, delegation("lease-2", "credential-2", now+30, ""))
		},
		"same deadline": func() error {
			return authority.Renew(target, endpoint, chat, delegation("lease-2", "credential-2", now+60, ""))
		},
		"expired": func() error {
			return authority.Renew(target, endpoint, chat, delegation("lease-2", "credential-2", now-1, ""))
		},
		"no credential": func() error { return authority.Renew(target, endpoint, chat, delegation("lease-2", "", now+600, "")) },
		"no lease": func() error {
			return authority.Renew(target, endpoint, chat, delegation("", "credential-2", now+600, ""))
		},
		"added instance": func() error {
			return authority.Renew(target, endpoint, chat, delegation("lease-2", "credential-2", now+600, "v1.handle"))
		},
		"beyond credential": func() error { return authority.Renew(target, endpoint, chat, beyond) },
	}
	for name, renew := range refused {
		if err := renew(); !errors.Is(err, ErrAgentRenewalInvalid) {
			t.Fatalf("%s: renewal must be refused, got %v", name, err)
		}
		if current := authority.Current(); current.Lease != "lease-1" || current.Credential != "credential-1" || current.ExpiresAt != now+60 {
			t.Fatalf("%s: a refused renewal changed the delegation", name)
		}
	}
	if err := authority.CheckRenewal(target, endpoint, chat, renewed); err != nil {
		t.Fatalf("CheckRenewal: %v", err)
	}
	if err := authority.Renew(target, endpoint, chat, renewed); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if current := authority.Current(); current != renewed {
		t.Fatalf("renewed delegation not adopted as one unit: %+v", current)
	}
}

// The expiry watch follows an accepted renewal instead of ending the session at the mint deadline.
func TestAgentAuthorityWatchFollowsRenewal(t *testing.T) {
	now := time.Now()
	first := now.Add(1500 * time.Millisecond).Unix()
	authority, err := NewAgentAuthority("agent", "https://agents.example/a2a/agents/agent", "chat-1",
		AgentDelegation{Lease: "lease-1", Credential: "credential-1", CredentialExpiresAt: first, ExpiresAt: first})
	if err != nil {
		t.Fatalf("NewAgentAuthority: %v", err)
	}
	ended := make(chan struct{})
	stop := authority.WatchExpiry(func() { close(ended) })
	defer stop()
	later := now.Add(4 * time.Second).Unix()
	if err := authority.Renew("agent", "https://agents.example/a2a/agents/agent", "chat-1",
		AgentDelegation{Lease: "lease-2", Credential: "credential-2", CredentialExpiresAt: later, ExpiresAt: later}); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	select {
	case <-ended:
		if time.Now().Unix() < later {
			t.Fatal("the session ended at the mint deadline despite an accepted renewal")
		}
	case <-time.After(6 * time.Second):
		t.Fatal("the session never ended at its renewed deadline")
	}
	// Once the watch ended the session, no renewal revives it.
	revived := time.Now().Add(time.Hour).Unix()
	if err := authority.Renew("agent", "https://agents.example/a2a/agents/agent", "chat-1",
		AgentDelegation{Lease: "lease-3", Credential: "credential-3", CredentialExpiresAt: revived, ExpiresAt: revived}); !errors.Is(err, ErrAgentRenewalInvalid) {
		t.Fatalf("a renewal after expiry must be refused, got %v", err)
	}
}

// A prepared (deferred) admission only starts a conversation: it is neither a
// renewal of a live one nor external media, and a refused attempt never claims
// the reservation, so its mint is still admitted.
func TestSessionManager_DeferredBudgetOnlyStartsAConversation(t *testing.T) {
	m := mustManager(t, Options{})
	owner := Identity{UserID: "u1"}
	deferred := VoiceBudget{ReservationID: "prepared-1", ExpiresAt: time.Now().Add(time.Minute).Unix(), ReceiptToken: "receipt", Deferred: true}
	session, _, err := m.Create(owner)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.RenewVoiceBudget(session.ID, owner, deferred); !errors.Is(err, ErrVoiceBudgetUnavailable) {
		t.Fatalf("prepared admission renewed a session: %v", err)
	}
	if err := m.ReserveExternal("external-1", owner, deferred, func() {}); !errors.Is(err, ErrVoiceBudgetUnavailable) {
		t.Fatalf("prepared admission reserved external media: %v", err)
	}
	if err := m.ClaimExternalBudget(deferred); !errors.Is(err, ErrVoiceBudgetUnavailable) {
		t.Fatalf("prepared admission claimed an external budget: %v", err)
	}
	if _, _, err := m.CreateWithVoiceBudget(owner, "", deferred, nil); err != nil {
		t.Fatalf("a refused attempt claimed the prepared reservation: %v", err)
	}
}

func TestAnonymousVoiceContinuityBoundsOneNetworkAcrossDeviceHints(t *testing.T) {
	manager := mustManager(t, Options{MaxGlobalSessions: 40, MaxPerIdentitySessions: 4, MaxPreparedPerIdentitySessions: 8})
	network := Identity{UserID: "anonymous:voice:network", Role: "anonymous", VoiceInDoubt: true}
	create := func(owner Identity, n int) string {
		t.Helper()
		owner.DeviceID = fmt.Sprintf("device-%d", n)
		session, _, err := manager.Create(owner)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { manager.Remove(session.ID) })
		return session.ID
	}
	for i := range maxVoiceContinuityActivePerSubject {
		id := create(network, i)
		if err := manager.Attach(id); err != nil {
			t.Fatal(err)
		}
		if err := manager.StartConversation(id); err != nil {
			t.Fatalf("network conversation %d: %v", i, err)
		}
	}
	extra := create(network, 100)
	if err := manager.Attach(extra); err != nil {
		t.Fatal(err)
	}
	if err := manager.StartConversation(extra); !errors.Is(err, ErrGlobalLimitExceeded) || SoftQuotaFailOpen(err) {
		t.Fatalf("extra device bypassed the network cap: %v", err)
	}
	// Pending tickets never charge a provider slot. Check the same
	// network can prepare a whole burst while the rooms are active.
	for i := 1; i < maxVoiceContinuityPreparedPerSubject; i++ {
		create(network, 100+i)
	}
	if _, _, err := manager.Create(network); !errors.Is(err, ErrGlobalLimitExceeded) || SoftQuotaFailOpen(err) {
		t.Fatalf("prepared burst did not enforce capacity: %v", err)
	}
	manager.Remove(extra)
	create(network, 100)
	otherNetwork := network
	otherNetwork.UserID = "anonymous:voice:other-network"
	other := create(otherNetwork, 100)
	if err := manager.Attach(other); err != nil {
		t.Fatal(err)
	}
	if err := manager.StartConversation(other); err != nil {
		t.Fatalf("another network lost capacity: %v", err)
	}

	// A verified user whose private binding was unavailable uses the
	// same pool. Neither device rotation nor changing subjects can fill
	// the service with isolated media at the expense of bound calls.
	signed := Identity{UserID: "verified", VoiceInDoubt: true}
	start := func(owner Identity, n int) error {
		id := create(owner, n)
		if err := manager.Attach(id); err != nil {
			t.Fatal(err)
		}
		return manager.StartVoiceMedia(id)
	}
	for i := range maxVoiceContinuityActivePerSubject {
		if err := start(signed, i); err != nil {
			t.Fatal(err)
		}
	}
	if err := start(signed, 99); !errors.Is(err, ErrGlobalLimitExceeded) {
		t.Fatalf("signed standalone caller bypassed the subject cap: %v", err)
	}
	for i := 1; i <= 5; i++ {
		if err := start(otherNetwork, i); err != nil {
			t.Fatal(err)
		}
	}
	if err := start(otherNetwork, 6); !errors.Is(err, ErrGlobalLimitExceeded) {
		t.Fatalf("isolated callers took a reserved slot: %v", err)
	}
	for i := range 10 {
		if err := start(Identity{UserID: fmt.Sprintf("registered-%d", i)}, 0); err != nil {
			t.Fatalf("registered room %d lost capacity: %v", i, err)
		}
	}
	// Count pending sockets and unused tickets together, separately from
	// active conversations. One subject already has 120, two starts failed.
	for i := maxVoiceContinuityPreparedPerSubject + 2; i < maxVoiceContinuityPrepared; i++ {
		create(Identity{UserID: fmt.Sprintf("pending-%d", i), VoiceInDoubt: true}, 0)
	}
	if _, _, err := manager.Create(otherNetwork); !errors.Is(err, ErrGlobalLimitExceeded) {
		t.Fatalf("standalone tickets grew past the global bound: %v", err)
	}
	create(Identity{UserID: "registered-spare"}, 1)

	// Surfaces with one pool for tickets and running sessions reserve
	// room for other networks even before any ticket attaches.
	shared := mustManager(t, Options{MaxGlobalSessions: 40})
	for range 10 {
		if _, _, err := shared.Create(network); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := shared.Create(network); !errors.Is(err, ErrGlobalLimitExceeded) {
		t.Fatalf("one network can monopolise the shared pool: %v", err)
	}
	if _, _, err := shared.Create(otherNetwork); err != nil {
		t.Fatalf("another network lost a shared slot: %v", err)
	}
}
