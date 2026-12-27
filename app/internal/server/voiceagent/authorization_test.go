//go:build linux

package voiceagent

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
	"github.com/kombifyio/SpeechKit/app/internal/store"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/a2a"
)

func TestTurnReceiptSurvivesReopenAndIsOwnerScoped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipts.db")
	open := func() *store.SQLiteStore {
		s, err := store.NewSQLiteStore(store.StoreConfig{SQLitePath: path, MaxAudioStorageMB: 100})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	receipt := store.VoiceTurnReceipt{SessionID: "voice-1", TurnID: "voice-1:1", Status: "unknown"}
	if err := s.BeginVoiceTurn(context.Background(), "alice", "org-a", receipt); err != nil {
		t.Fatal(err)
	}
	otherOrg := store.VoiceTurnReceipt{SessionID: "voice-2", TurnID: "voice-2:1", Status: "unknown"}
	if err := s.BeginVoiceTurn(context.Background(), "alice", "org-b", otherOrg); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginVoiceTurn(context.Background(), "bob", "org-b", otherOrg); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginVoiceTurn(context.Background(), "alice", "org-a", receipt); err == nil {
		t.Fatal("duplicate dispatch admitted")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	h := &Handler{store: s}
	request := func(user, org, source string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/v1/voiceagent/sessions/voice-1/turns/voice-1:1", nil)
		r = r.WithContext(middleware.InjectIdentityForTest(r.Context(), middleware.Identity{UserID: user, OrgID: org, Source: source}))
		w := httptest.NewRecorder()
		h.itemHandler(w, r)
		return w
	}
	if w := request("alice", "org-a", "bearer"); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"unknown"`) {
		t.Fatalf("owner: %d %s", w.Code, w.Body.String())
	}
	listRequest := httptest.NewRequest(http.MethodGet, "/v1/voiceagent/sessions/voice-1/turns", nil)
	listRequest = listRequest.WithContext(middleware.InjectIdentityForTest(listRequest.Context(), middleware.Identity{UserID: "alice", OrgID: "org-a", Source: "bearer"}))
	list := httptest.NewRecorder()
	h.itemHandler(list, listRequest)
	if list.Code != 200 || !strings.Contains(list.Body.String(), `"turn_id":"voice-1:1"`) {
		t.Fatalf("list: %d %s", list.Code, list.Body.String())
	}
	if w := request("bob", "org-a", "bearer"); w.Code != 404 {
		t.Fatalf("other user: %d", w.Code)
	}
	if w := request("alice", "org-b", "bearer"); w.Code != 404 {
		t.Fatalf("other organization: %d", w.Code)
	}
	if w := request("alice", "org-a", "none"); w.Code != 401 {
		t.Fatalf("anonymous: %d", w.Code)
	}
	if err := s.MarkVoiceTurnDispatched(context.Background(), "alice", "org-a", receipt); err != nil {
		t.Fatal(err)
	}
	if w := request("alice", "org-a", "bearer"); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"dispatched"`) {
		t.Fatalf("dispatched: %d %s", w.Code, w.Body.String())
	}
	if err := s.CompleteVoiceTurn(context.Background(), "alice", "org-a", receipt); err != nil {
		t.Fatal(err)
	}
	if w := request("alice", "org-a", "bearer"); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"completed"`) {
		t.Fatalf("completed: %d %s", w.Code, w.Body.String())
	}
	if _, err := s.DeleteSubject(context.Background(), "alice"); err != nil {
		t.Fatal(err)
	}
	if w := request("alice", "org-a", "bearer"); w.Code != 404 {
		t.Fatalf("erased: %d", w.Code)
	}
	if _, err := s.GetVoiceTurn(context.Background(), "alice", "org-b", "voice-2", "voice-2:1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("other org not erased: %v", err)
	}
	if _, err := s.GetVoiceTurn(context.Background(), "bob", "org-b", "voice-2", "voice-2:1"); err != nil {
		t.Fatalf("unrelated owner lost: %v", err)
	}
}

func boundTestToken(expiresAt int64) string {
	payload, _ := json.Marshal(map[string]any{"exp": expiresAt, "capabilities": []string{"agent.conversation"}})
	return "header." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

func startReliabilityAdapter(t *testing.T, provider LiveProviderAdapter, session *ManagedSession, timeout time.Duration) (*websocket.Conn, <-chan struct{}) {
	t.Helper()
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		adapter := &Adapter{Session: session, Conn: conn, Provider: provider, Persona: &fakeResolver{}, MaxDuration: time.Hour, ConnectTimeout: timeout, OnClose: func() { close(done) }}
		adapter.Run(r.Context())
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn, done
}

func TestRegisteredSessionEndsAtEarliestAuthorizationExpiry(t *testing.T) {
	for _, first := range []string{"lease", "jwt", "issuer opaque", "issuer cannot extend", "lease before start"} {
		t.Run(first, func(t *testing.T) {
			expiry := time.Now().Add(2 * time.Second).Unix()
			leaseExpiry, jwtExpiry, issuerExpiry := expiry+600, expiry+600, int64(0)
			token := ""
			switch first {
			case "lease", "lease before start":
				leaseExpiry = expiry
			case "jwt":
				jwtExpiry = expiry
			case "issuer opaque":
				issuerExpiry = expiry
				token = "opaque-credential"
			case "issuer cannot extend":
				leaseExpiry = expiry
				issuerExpiry = expiry + 600
			}
			if token == "" {
				token = boundTestToken(jwtExpiry)
			}
			session := &ManagedSession{ID: "expiry-session", DelegatedCredential: token}
			session.VoiceAgentBinding.TargetAgentID = "test-agent"
			session.VoiceAgentBinding.Lease = boundTestToken(leaseExpiry)
			session.VoiceAgentBinding.CredentialExpiresAt = issuerExpiry
			provider := newFakeProvider()
			conn, done := startReliabilityAdapter(t, provider, session, 0)
			beforeStart := first == "lease before start"
			failureCode, endReason := "auth_expired", "authorization_expired"
			if !beforeStart {
				sendStart(t, conn, StartFrame{})
				var ready StateFrame
				readJSONFrame(t, conn, &ready)
				if ready.EventType != EventSessionReady {
					t.Fatal("authorized session did not become usable")
				}
			}
			var end SessionEndFrame
			// Read past the declared expiry with a bounded scheduling margin;
			// a fixed two-second read can race this two-second token itself.
			endCtx, endCancel := context.WithDeadline(context.Background(), time.Unix(expiry, 0).Add(time.Second))
			defer endCancel()
			if beforeStart {
				kind, data, err := conn.Read(endCtx)
				var failure ErrorFrame
				if err != nil || kind != websocket.MessageText || json.Unmarshal(data, &failure) != nil ||
					!failure.Fatal || failure.Code != failureCode {
					t.Fatalf("pre-start expiry did not deliver fatal authorization failure: frame=%+v err=%v", failure, err)
				}
			}
			kind, data, err := conn.Read(endCtx)
			if err != nil || kind != websocket.MessageText || json.Unmarshal(data, &end) != nil {
				t.Fatalf("read authorization expiry: kind=%v err=%v", kind, err)
			}
			if end.Type != MsgSessionEnd || end.Reason != endReason {
				t.Fatalf("expiry did not end session: %+v", end)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if _, _, err := conn.Read(ctx); err == nil {
				t.Fatal("downlink continued after terminal frame")
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("expired session was not removed")
			}
			provider.mu.Lock()
			closed := provider.closed
			connected := provider.connectCfg != nil
			provider.mu.Unlock()
			if beforeStart && connected {
				t.Fatal("expired pre-start binding admitted provider setup")
			}
			if !beforeStart && !closed {
				t.Fatal("expired session retained provider")
			}
			_, err = registeredAgentHeaders(LiveConfigFrame{CapabilityLease: boundTestToken(leaseExpiry), OboSubjectToken: token, CredentialExpiresAt: issuerExpiry}, "secret")(context.Background(), a2a.RequestContext{})
			if err == nil {
				t.Fatal("expired binding admitted a later agent turn")
			}
		})
	}
}

func TestOpaqueCredentialWithoutIssuerExpiryCannotStart(t *testing.T) {
	provider := newFakeProvider()
	session := &ManagedSession{ID: "missing-expiry", DelegatedCredential: "opaque-credential"}
	session.VoiceAgentBinding.TargetAgentID = "test-agent"
	session.VoiceAgentBinding.Lease = boundTestToken(time.Now().Add(time.Hour).Unix())
	conn, _ := startReliabilityAdapter(t, provider, session, 0)
	var failure ErrorFrame
	readJSONFrame(t, conn, &failure)
	if !failure.Fatal || failure.Code != "auth_expired" {
		t.Fatalf("unknown credential lifetime admitted: %+v", failure)
	}
	var end SessionEndFrame
	readJSONFrame(t, conn, &end)
	if end.Reason != "authorization_expired" {
		t.Fatalf("missing expiry not terminal: %+v", end)
	}
}

type stalledConnectProvider struct{ *fakeProvider }

func TestProviderAuthorizationFailureDeliversTerminalBeforeClose(t *testing.T) {
	provider := newFakeProvider()
	conn, done := startReliabilityAdapter(t, provider, &ManagedSession{ID: "provider-expired"}, 0)
	sendStart(t, conn, StartFrame{})
	var ready StateFrame
	readJSONFrame(t, conn, &ready)
	provider.push(&LiveMessage{ErrorCode: "auth_expired"})
	var failure ErrorFrame
	readJSONFrame(t, conn, &failure)
	if !failure.Fatal || failure.Code != "auth_expired" {
		t.Fatalf("provider expiry not reported as fatal: %+v", failure)
	}
	var end SessionEndFrame
	readJSONFrame(t, conn, &end)
	if end.Type != MsgSessionEnd || end.Reason != "authorization_expired" {
		t.Fatalf("provider expiry lost terminal delivery: %+v", end)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, _, err := conn.Read(ctx); err == nil {
		t.Fatal("downlink continued after authorization failure")
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("failed session retained resources")
	}
}

func (p *stalledConnectProvider) Connect(ctx context.Context, _ LiveConfigFrame) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestProviderReadinessTimeoutEndsAndReleasesSession(t *testing.T) {
	provider := &stalledConnectProvider{newFakeProvider()}
	conn, done := startReliabilityAdapter(t, provider, &ManagedSession{ID: "stalled"}, 10*time.Millisecond)
	sendStart(t, conn, StartFrame{})
	var failure ErrorFrame
	readJSONFrame(t, conn, &failure)
	if failure.Code != "provider_connect_failed" || !failure.Fatal {
		t.Fatalf("readiness failure was not terminal: %+v", failure)
	}
	var end SessionEndFrame
	readJSONFrame(t, conn, &end)
	if end.Type != MsgSessionEnd || end.Reason != "error" {
		t.Fatalf("readiness failure did not end session: %+v", end)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stalled session was not released")
	}
}

type continuityUsageRecorder struct {
	reservations []string
}

func (r *continuityUsageRecorder) Report(_ context.Context, _ string, usage VoiceUsage) error {
	r.reservations = append(r.reservations, usage.ReservationID)
	return nil
}

func TestVoiceContinuityMintsWithNoBudgetOrPrivateBinding(t *testing.T) {
	manager := mustManager(t, Options{})
	handler := &Handler{manager: manager, requireVoiceBudget: true}
	mint := func(inDoubt bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/v1/voiceagent/sessions",
			strings.NewReader(`{"provider":"kombify-agent","ai_session_id":"private-chat","target_agent_id":"private-agent","locale":"de"}`))
		r = r.WithContext(middleware.InjectIdentityForTest(r.Context(), middleware.Identity{
			UserID: "auth0|voice-owner", OrgID: "default", Source: "edge_hmac", VoiceInDoubt: inDoubt,
		}))
		w := httptest.NewRecorder()
		handler.createSession(w, r)
		return w
	}
	if w := mint(false); w.Code != http.StatusForbidden {
		t.Fatalf("ordinary hosted admission without a budget got %d: %s", w.Code, w.Body)
	}
	w := mint(true)
	if w.Code != http.StatusCreated {
		t.Fatalf("voice continuity admission got %d: %s", w.Code, w.Body)
	}
	var reply createSessionResponse
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Remove(reply.SessionID) })
	session, err := manager.Get(reply.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !reply.MediaOnly || !session.Owner.VoiceInDoubt || session.AISessionID != "" || session.AgentAuthority != nil || session.ModeAuthority != nil ||
		session.VoiceBudget.ReservationID != "" || manager.VerifyTicket(reply.SessionID, reply.Ticket) != nil {
		t.Fatal("continuity did not mint an isolated, ticketed session")
	}
	standalone := &Adapter{
		Session: session, DefaultProvider: "kombify-agent", FailoverProvider: "assemblyai", SecondFailover: "openai",
		Providers: map[string]ProviderFactory{
			"assemblyai": adaptedProviderFactory{provider: newFakeProvider()},
			"openai":     adaptedProviderFactory{provider: newFakeProvider()},
		},
	}
	if standalone.standaloneProvider() != "openai" || standalone.failoverProviderFor("gemini") != "openai" ||
		standalone.failoverProviderFor("openai") != "" {
		t.Fatal("standalone voice selected a provider requiring a separate grant")
	}
	// Connecting alone does not grant permission to disclose an owner's usage.
	accounting := &continuityUsageRecorder{}
	handler.usage = accounting
	segment := VoiceUsage{SessionID: session.ID, OwnerUserID: session.Owner.UserID, OwnerOrgID: session.Owner.OrgID}
	handler.reportSessionUsage(t.Context(), session, segment)
	if len(accounting.reservations) != 0 {
		t.Fatal("continuity disclosed usage without a reservation")
	}
	// The server owns a single grace deadline. The device sees no paid
	// reservation to renew, and a fresh mint is needed for private authority.
	if !session.VoiceBudget.Grace || session.VoiceBudget.ExpiresAt != session.CreatedAt.Add(wssession.SoftQuotaGrace).Unix() ||
		reply.BudgetExpiresAt != "" || reply.SessionExpiresAt != "" {
		t.Fatal("continuity did not get its own server-only grace window")
	}
	renewal := wssession.VoiceBudget{ReservationID: "refused-renewal", ExpiresAt: time.Now().Add(time.Minute).Unix()}
	if err := manager.RenewVoiceBudget(session.ID, session.Owner, renewal); !errors.Is(err, wssession.ErrVoiceBudgetNotRenewable) {
		t.Fatalf("continuity renewal returned %v", err)
	}
	if err := manager.RenewVoiceBudget(session.ID, session.Owner, wssession.GraceBudget(time.Now())); !errors.Is(err, wssession.ErrVoiceBudgetNotRenewable) {
		t.Fatalf("continuity grace renewed: %v", err)
	}
	if err := manager.RenewVoiceBudget(session.ID, Identity{UserID: "different"}, wssession.GraceBudget(time.Now())); !errors.Is(err, wssession.ErrSessionOwnerMismatch) {
		t.Fatalf("wrong owner could request grace: %v", err)
	}
	regular := &ManagedSession{ID: "regular-session", Owner: Identity{UserID: session.Owner.UserID, OrgID: session.Owner.OrgID}}
	segment.SessionID = regular.ID
	handler.reportSessionUsage(t.Context(), regular, segment)
	segment.ReservationID = "regular-hold"
	handler.reportSessionUsage(t.Context(), regular, segment)
	if len(accounting.reservations) != 2 || accounting.reservations[0] != "" || accounting.reservations[1] != segment.ReservationID {
		t.Fatal("ordinary reporting changed for an unreserved or reserved session")
	}
}

// ── in-session provider failover (D-2026-12-09-02) ──────────────────────────

// adaptedProviderFactory is a provider factory that also hands the session's
// config to its provider in the provider's own terms, the way the deployment's
// Deepgram wiring does (voiceagent.ProviderConfigAdapter).
type adaptedProviderFactory struct {
	provider LiveProviderAdapter
	adapt    func(LiveConfigFrame) LiveConfigFrame
}

func (f adaptedProviderFactory) NewProvider() LiveProviderAdapter { return f.provider }

func (f adaptedProviderFactory) AdaptConfig(cfg LiveConfigFrame) LiveConfigFrame {
	if f.adapt == nil {
		return cfg
	}
	return f.adapt(cfg)
}

// startFailoverAdapter runs a production-shaped adapter over a real socket: the
// session's provider comes from the factory map (never pre-injected), so a
// provider failure takes the failover path a deployment takes.
func startFailoverAdapter(t *testing.T, providers map[string]ProviderFactory, resolver *fakeResolver, bridge MediaBridgeFactory) (*websocket.Conn, <-chan struct{}) {
	t.Helper()
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		adapter := &Adapter{
			Session:          &ManagedSession{ID: "failover-session", Owner: Identity{UserID: "u1"}},
			Conn:             conn,
			Providers:        providers,
			DefaultProvider:  "gemini",
			FailoverProvider: "deepgram",
			Persona:          resolver,
			MediaBridge:      bridge,
			MaxDuration:      time.Hour,
			OnClose:          func() { close(done) },
		}
		adapter.Run(r.Context())
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("client dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn, done
}

func TestProviderConnectFailureContinuesOnFailoverProvider(t *testing.T) {
	primary := newFakeProvider()
	primary.name = "gemini"
	primary.connectErr = errors.New("gemini: 1007 no matching speaker voice")
	fallback := newFakeProvider()
	fallback.name = "deepgram-agent"
	voice := "Kore"
	conn, done := startFailoverAdapter(t, map[string]ProviderFactory{
		"gemini": staticProviderFactory{provider: primary},
		"deepgram": adaptedProviderFactory{provider: fallback, adapt: func(cfg LiveConfigFrame) LiveConfigFrame {
			// The takeover provider speaks its own config: its key and, for a
			// voice id its speak leg does not know, the locale's own voice.
			cfg.APIKey = "deepgram-key"
			cfg.Voice = ""
			return cfg
		}},
	}, &fakeResolver{frame: LiveConfigFrame{Voice: voice, Locale: "de"}}, nil)

	sendStart(t, conn, StartFrame{Type: MsgStart, Provider: "gemini"})
	var ready StateFrame
	readJSONFrame(t, conn, &ready)
	if ready.EventType != EventSessionReady || ready.State != "listening" {
		t.Fatalf("session did not become ready after the provider failure: %+v", ready)
	}
	if ready.Provider != "deepgram" {
		t.Fatalf("session_ready provider = %q, want the failover provider", ready.Provider)
	}

	primary.mu.Lock()
	primaryVoice := ""
	if primary.connectCfg != nil {
		primaryVoice = primary.connectCfg.Voice
	}
	primary.mu.Unlock()
	if primaryVoice != voice {
		t.Fatalf("failed provider got voice %q, want the session's own %q", primaryVoice, voice)
	}
	fallback.mu.Lock()
	fallbackCfg := fallback.connectCfg
	fallback.mu.Unlock()
	if fallbackCfg == nil {
		t.Fatal("failover provider was never connected")
	}
	if fallbackCfg.APIKey != "deepgram-key" || fallbackCfg.Voice != "" || fallbackCfg.Locale != "de" {
		t.Fatalf("failover config = key %q voice %q locale %q, want its own key, an accepted voice and the session locale",
			fallbackCfg.APIKey, fallbackCfg.Voice, fallbackCfg.Locale)
	}

	// The conversation answers over the failover provider.
	fallback.push(&LiveMessage{Audio: make([]byte, 480)})
	if n := readBinaryFrame(t, conn); n != 480 {
		t.Fatalf("downlink audio = %d bytes, want 480", n)
	}

	stop, _ := json.Marshal(map[string]string{"type": MsgStop})
	if err := conn.Write(context.Background(), websocket.MessageText, stop); err != nil {
		t.Fatalf("stop session: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("failover session did not end on the client's stop")
	}
}

// stallingProvider never finishes its connect: a vendor that accepts the socket
// and then says nothing.
type stallingProvider struct{ *fakeProvider }

func (p stallingProvider) Connect(ctx context.Context, _ LiveConfigFrame) error {
	<-ctx.Done()
	return ctx.Err()
}

// The failover provider's own failure reaches a second provider, a vendor that
// stays silent at connect is given up in time, and a session on the person's
// own model never moves to another model.
func TestEveryNativeProviderHasASuccessor(t *testing.T) {
	a := &Adapter{FailoverProvider: "deepgram", SecondFailover: "openai"}
	for provider, want := range map[string]string{
		"gemini": "deepgram", "openai": "deepgram", "gpt-live": "deepgram", "xai": "deepgram", "assemblyai": "deepgram",
		"deepgram-agent": "openai", "cascaded": "", "kombify-agent": "", "anonymous-guide": "",
	} {
		if got := a.failoverProviderFor(provider); got != want {
			t.Errorf("successor of %s = %q, want %q", provider, got, want)
		}
	}
	for name, own := range map[string]bool{"hosted": false, "own model": true} {
		t.Run(name, func(t *testing.T) {
			second := newFakeProvider()
			second.name = "openai"
			a.Providers = map[string]ProviderFactory{"openai": adaptedProviderFactory{provider: second}}
			wrapped, ok := a.withProviderFailover(stallingProvider{newFakeProvider()}, "deepgram").(*providerFailover)
			if !ok {
				t.Fatal("the failover provider has no successor of its own")
			}
			wrapped.onSwitch = nil
			wrapped.connectBudget = 20 * time.Millisecond
			cfg := LiveConfigFrame{Locale: "de"}
			if own {
				cfg.NativeLLMBaseURL = "https://models.example.test/v1"
			}
			// The whole session has this long to connect; without a successor the
			// first provider gets all of it.
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			started := time.Now()
			err := wrapped.Connect(ctx, cfg)
			if waited := time.Since(started); own && waited < 200*time.Millisecond {
				t.Fatalf("the person's own model was given up after %v", waited)
			}
			if moved := wrapped.ServingProvider() == "openai"; moved == own || (err == nil) == own {
				t.Fatalf("moved=%v err=%v, own model=%v", moved, err, own)
			}
			_ = wrapped.Close()
		})
	}
}

func TestProviderReceiveFailureReplaysTheTurnOnFailoverProvider(t *testing.T) {
	primary := newFakeProvider()
	primary.name = "gemini"
	fallback := newFakeProvider()
	fallback.name = "deepgram-agent"
	conn, _ := startFailoverAdapter(t, map[string]ProviderFactory{
		"gemini":   staticProviderFactory{provider: primary},
		"deepgram": adaptedProviderFactory{provider: fallback},
	}, &fakeResolver{}, nil)

	sendStart(t, conn, StartFrame{Type: MsgStart, Provider: "gemini"})
	var ready StateFrame
	readJSONFrame(t, conn, &ready)

	// The caller speaks one turn and finishes it.
	first, second := make([]byte, 3200), make([]byte, 1600)
	for _, chunk := range [][]byte{first, second} {
		if err := conn.Write(context.Background(), websocket.MessageBinary, chunk); err != nil {
			t.Fatalf("write audio: %v", err)
		}
	}
	audioEnd, _ := json.Marshal(map[string]string{"type": MsgAudioEnd})
	if err := conn.Write(context.Background(), websocket.MessageText, audioEnd); err != nil {
		t.Fatalf("write audio end: %v", err)
	}
	waitFor(t, "the provider to receive the turn", func() bool {
		primary.mu.Lock()
		defer primary.mu.Unlock()
		return len(primary.sentAudio) == 2 && primary.streamEndCalls == 1
	})

	// The provider dies before it answers.
	primary.failNextReceive(errors.New("gemini: received close 1011"))

	var switched StateFrame
	readJSONFrame(t, conn, &switched)
	if switched.Type != MsgState || switched.Provider != "deepgram" || switched.EventType != "" {
		t.Fatalf("provider switch frame = %+v, want a plain state frame naming the failover provider", switched)
	}

	fallback.mu.Lock()
	replayed := append([][]byte(nil), fallback.sentAudio...)
	replayedEnd := fallback.streamEndCalls
	fallback.mu.Unlock()
	if len(replayed) != 2 || string(replayed[0]) != string(first) || string(replayed[1]) != string(second) {
		t.Fatalf("replayed chunks = %d, want the turn's own two chunks", len(replayed))
	}
	if replayedEnd != 1 {
		t.Fatalf("replayed stream ends = %d, want the finished turn", replayedEnd)
	}

	// And the turn is answered, so the person hears the answer they asked for.
	fallback.push(&LiveMessage{Audio: make([]byte, 480)})
	if n := readBinaryFrame(t, conn); n != 480 {
		t.Fatalf("downlink audio = %d bytes, want 480", n)
	}
}

func TestProviderFailoverDoesNotAnswerAnAnsweredTurnTwice(t *testing.T) {
	primary := newFakeProvider()
	primary.name = "gemini"
	fallback := newFakeProvider()
	fallback.name = "deepgram-agent"
	conn, _ := startFailoverAdapter(t, map[string]ProviderFactory{
		"gemini":   staticProviderFactory{provider: primary},
		"deepgram": adaptedProviderFactory{provider: fallback},
	}, &fakeResolver{}, nil)

	sendStart(t, conn, StartFrame{Type: MsgStart, Provider: "gemini"})
	var ready StateFrame
	readJSONFrame(t, conn, &ready)

	if err := conn.Write(context.Background(), websocket.MessageBinary, make([]byte, 3200)); err != nil {
		t.Fatalf("write audio: %v", err)
	}
	audioEnd, _ := json.Marshal(map[string]string{"type": MsgAudioEnd})
	if err := conn.Write(context.Background(), websocket.MessageText, audioEnd); err != nil {
		t.Fatalf("write audio end: %v", err)
	}
	waitFor(t, "the provider to receive the turn", func() bool {
		primary.mu.Lock()
		defer primary.mu.Unlock()
		return len(primary.sentAudio) == 1 && primary.streamEndCalls == 1
	})
	// The provider answers the turn before it fails.
	primary.push(&LiveMessage{Audio: make([]byte, 480)})
	if n := readBinaryFrame(t, conn); n != 480 {
		t.Fatalf("downlink audio = %d bytes, want 480", n)
	}

	primary.failNextReceive(errors.New("gemini: received close 1011"))
	var switched StateFrame
	readJSONFrame(t, conn, &switched)
	if switched.Provider != "deepgram" {
		t.Fatalf("provider switch frame = %+v, want the failover provider", switched)
	}

	fallback.mu.Lock()
	replayed := len(fallback.sentAudio)
	fallback.mu.Unlock()
	if replayed != 0 {
		t.Fatalf("failover replayed %d chunks of an answered turn, want none", replayed)
	}
}

func TestProviderFailoverEndsLiveKitMediaTheSuccessorCannotCarry(t *testing.T) {
	primary := newFakeProvider()
	primary.name = "gemini"
	primary.liveKitSupport = true
	fallback := newFakeProvider() // carries no LiveKit transport
	fallback.name = "deepgram-agent"
	bridgeFactory := &fakeMediaBridgeFactory{}
	conn, _ := startFailoverAdapter(t, map[string]ProviderFactory{
		"gemini":   staticProviderFactory{provider: primary},
		"deepgram": adaptedProviderFactory{provider: fallback},
	}, &fakeResolver{}, bridgeFactory)

	sendStart(t, conn, StartFrame{Type: MsgStart, Provider: "gemini", MediaTransport: MediaTransportLiveKit})
	var ready StateFrame
	readJSONFrame(t, conn, &ready)
	if ready.MediaTransport != MediaTransportLiveKit {
		t.Fatalf("session_ready transport = %q, want livekit", ready.MediaTransport)
	}

	primary.failNextReceive(errors.New("gemini: received close 1011"))
	var switched StateFrame
	readJSONFrame(t, conn, &switched)
	if switched.Provider != "deepgram" || switched.MediaTransport != MediaTransportWebSocket {
		t.Fatalf("switch frame = %+v, want the failover provider on the websocket transport", switched)
	}
	waitFor(t, "the LiveKit media bridge to be closed", func() bool {
		bridgeFactory.mu.Lock()
		defer bridgeFactory.mu.Unlock()
		return bridgeFactory.bridge != nil && bridgeFactory.bridge.closed
	})
}

func TestProviderFailoverIsAttemptedOncePerSession(t *testing.T) {
	primary := newFakeProvider()
	primary.name = "gemini"
	fallback := newFakeProvider()
	fallback.name = "deepgram-agent"
	conn, done := startFailoverAdapter(t, map[string]ProviderFactory{
		"gemini":   staticProviderFactory{provider: primary},
		"deepgram": adaptedProviderFactory{provider: fallback},
	}, &fakeResolver{}, nil)

	sendStart(t, conn, StartFrame{Type: MsgStart, Provider: "gemini"})
	var ready StateFrame
	readJSONFrame(t, conn, &ready)
	primary.failNextReceive(errors.New("gemini: received close 1011"))
	var switched StateFrame
	readJSONFrame(t, conn, &switched)

	// A successor that fails too ends the session through the adapter's own
	// terminal path, with its failure notice, instead of looping.
	fallback.failNextReceive(errors.New("deepgram: socket closed"))
	var failure ErrorFrame
	readJSONFrame(t, conn, &failure)
	if !failure.Fatal || failure.Code != "provider_receive_failed" {
		t.Fatalf("second failure = %+v, want a fatal provider_receive_failed", failure)
	}
	var end SessionEndFrame
	readJSONFrame(t, conn, &end)
	if end.Type != MsgSessionEnd {
		t.Fatalf("second failure did not end the session: %+v", end)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session was not released after the second provider failure")
	}
}

// The mint-time voice-route pin (platform-9ph400.1.8) defaults the provider
// of a session only when neither the start frame nor the person's own model
// preference named one. Explicit selection always wins, an on-device pin
// names no hosted provider, and an unconfigured pinned provider is skipped
// rather than failing the session.
func TestVoiceRoutePinDefaultsProviderOnlyWhenUnset(t *testing.T) {
	factory := func() ProviderFactory { return staticProviderFactory{provider: newFakeProvider()} }
	providers := map[string]ProviderFactory{
		"openai":   factory(),
		"xai":      factory(),
		"cascaded": factory(),
		"gemini":   factory(),
	}
	realtimePin := &VoiceRoutePin{
		Revision: 7, Mode: "default", Language: "de", DeviceClass: "phone", Execution: "hosted",
		ReasoningModel: "gpt-5", Realtime: "realtime.openai.gpt-realtime-2",
		RealtimeRoutes: []VoiceRoutePinRoute{
			{ID: "realtime.openai.gpt-realtime-2", Provider: "openai"},
			{ID: "realtime.assemblyai.voice-agent", Provider: "assemblyai"},
		},
	}
	for _, tc := range []struct {
		name  string
		pin   *VoiceRoutePin
		prefs VoicePrefs
		start StartFrame
		want  string
	}{
		{"pin defaults the provider", realtimePin, VoicePrefs{}, StartFrame{}, "openai"},
		{"explicit start provider wins over pin", realtimePin, VoicePrefs{}, StartFrame{Provider: "gemini"}, "gemini"},
		{"own model preference wins over pin", realtimePin, VoicePrefs{VAModel: "realtime.xai.grok-voice"}, StartFrame{}, "xai"},
		{"composed pin defaults cascaded", &VoiceRoutePin{
			Execution: "hosted", ASR: "stt.groq.whisper-large-v3-turbo", TTS: "tts.openai.gpt-4o-mini-tts",
		}, VoicePrefs{}, StartFrame{}, "cascaded"},
		{"on-device pin defaults nothing", &VoiceRoutePin{Execution: "on_device"}, VoicePrefs{}, StartFrame{}, ""},
		{"unconfigured pinned provider skipped", &VoiceRoutePin{
			Execution: "hosted", Realtime: "realtime.deepgram.voice-agent",
		}, VoicePrefs{}, StartFrame{}, ""},
		{"no pin keeps previous behaviour", nil, VoicePrefs{}, StartFrame{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := &ManagedSession{ID: "voice-pin-test", VoicePrefs: tc.prefs, VoiceRoutePin: tc.pin}
			adapter := &Adapter{Session: session, Providers: providers}
			adapter.applyVoicePrefDefaults(&tc.start)
			if tc.start.Provider != tc.want {
				t.Fatalf("provider = %q, want %q", tc.start.Provider, tc.want)
			}
		})
	}
}
