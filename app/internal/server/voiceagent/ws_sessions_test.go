//go:build linux

package voiceagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/store"
)

func TestListSessionsReturnsCallerSessions(t *testing.T) {
	manager := mustManager(t, Options{})
	handler, err := New(HandlerOptions{
		Manager:  manager,
		Provider: staticProviderFactory{provider: newFakeProvider()},
		Persona:  &fakeResolver{},
	})
	if err != nil {
		t.Fatalf("New handler: %v", err)
	}
	own, _, err := manager.Create(Identity{UserID: "anonymous", OrgID: "public"})
	if err != nil {
		t.Fatalf("create own session: %v", err)
	}
	if _, _, err := manager.Create(Identity{UserID: "other", OrgID: "public"}); err != nil {
		t.Fatalf("create other session: %v", err)
	}

	mux := http.NewServeMux()
	handler.Mount(mux)
	wrapped := middleware.Auth(middleware.AuthOptions{Mode: "none"})(mux)

	req := httptest.NewRequest(http.MethodGet, "https://speechkit.test/v1/voiceagent/sessions", nil)
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var body listSessionsResponse
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(body.Sessions) != 1 || body.Sessions[0].SessionID != own.ID {
		t.Fatalf("sessions = %+v, want only %s", body.Sessions, own.ID)
	}
	if body.Metrics.TotalSessions != 2 || body.Metrics.IdentitySessions != 1 {
		t.Fatalf("metrics = %+v, want total=2 identity=1", body.Metrics)
	}
	if body.Metrics.MaxGlobalSessions != 100 || body.Metrics.MaxPerIdentitySessions != 3 {
		t.Fatalf("metric limits = %+v, want default 100/3", body.Metrics)
	}
}

func TestDeleteSessionRequiresOwnerOrAdmin(t *testing.T) {
	manager := mustManager(t, Options{})
	handler, err := New(HandlerOptions{
		Manager:  manager,
		Provider: staticProviderFactory{provider: newFakeProvider()},
		Persona:  &fakeResolver{},
	})
	if err != nil {
		t.Fatalf("New handler: %v", err)
	}
	own, _, err := manager.Create(Identity{UserID: "anonymous", OrgID: "public"})
	if err != nil {
		t.Fatalf("create own session: %v", err)
	}
	other, _, err := manager.Create(Identity{UserID: "other", OrgID: "public"})
	if err != nil {
		t.Fatalf("create other session: %v", err)
	}

	mux := http.NewServeMux()
	handler.Mount(mux)
	wrapped := middleware.Auth(middleware.AuthOptions{Mode: "none"})(mux)

	forbiddenReq := httptest.NewRequest(http.MethodDelete, "https://speechkit.test/v1/voiceagent/sessions/"+other.ID, nil)
	forbiddenRec := httptest.NewRecorder()
	wrapped.ServeHTTP(forbiddenRec, forbiddenReq)
	if forbiddenRec.Code != http.StatusForbidden {
		t.Fatalf("delete other got %d body=%s, want 403", forbiddenRec.Code, forbiddenRec.Body.String())
	}

	deleteReq := httptest.NewRequest(http.MethodDelete, "https://speechkit.test/v1/voiceagent/sessions/"+own.ID, nil)
	deleteRec := httptest.NewRecorder()
	wrapped.ServeHTTP(deleteRec, deleteReq)
	if deleteRec.Code != http.StatusNoContent {
		t.Fatalf("delete own got %d body=%s, want 204", deleteRec.Code, deleteRec.Body.String())
	}
	if _, err := manager.Get(own.ID); err != ErrSessionNotFound {
		t.Fatalf("deleted session lookup err = %v, want ErrSessionNotFound", err)
	}
	if _, err := manager.Get(other.ID); err != nil {
		t.Fatalf("other session should remain: %v", err)
	}
}

type refusedSessionRead struct {
	*store.SQLiteStore
	owner store.RecordOwner
	err   error
}

func (s *refusedSessionRead) GetVoiceAgentSession(ctx context.Context, _ int64) (*store.VoiceAgentSession, error) {
	s.owner, _ = store.RecordOwnerFromContext(ctx)
	return nil, fmt.Errorf("private database detail: %w", s.err)
}

func TestPersistedSessionSubresourcesRequireStoreAndOwnership(t *testing.T) {
	manager := mustManager(t, Options{})
	handlerWithoutStore, err := New(HandlerOptions{
		Manager:  manager,
		Provider: staticProviderFactory{provider: newFakeProvider()},
		Persona:  &fakeResolver{},
	})
	if err != nil {
		t.Fatalf("New handler without store: %v", err)
	}
	muxWithoutStore := http.NewServeMux()
	handlerWithoutStore.Mount(muxWithoutStore)
	wrappedWithoutStore := middleware.Auth(middleware.AuthOptions{Mode: "none"})(muxWithoutStore)

	missingStoreReq := httptest.NewRequest(http.MethodGet, "https://speechkit.test/v1/voiceagent/sessions/1/transcript", nil)
	missingStoreRec := httptest.NewRecorder()
	wrappedWithoutStore.ServeHTTP(missingStoreRec, missingStoreReq)
	if missingStoreRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing store got %d body=%s, want 503", missingStoreRec.Code, missingStoreRec.Body.String())
	}

	sqliteStore, err := store.NewSQLiteStore(store.StoreConfig{
		SQLitePath:        filepath.Join(t.TempDir(), "speechkit.db"),
		MaxAudioStorageMB: 100,
	})
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { _ = sqliteStore.Close() })
	ownerCtx := store.WithRecordOwner(context.Background(), store.RecordOwner{UserID: "anonymous", OrgID: "public", Source: "none"})
	sessionID, err := sqliteStore.SaveVoiceAgentSession(ownerCtx, store.VoiceAgentSession{
		StartedAt:   time.Now().Add(-time.Minute),
		EndedAt:     time.Now(),
		Language:    "en",
		Transcript:  "User: hello\nAgent: hi",
		Turns:       []store.VoiceAgentTurn{{Role: "user", Text: "hello"}},
		Summary:     store.VoiceAgentSessionSummary{Summary: "A short hello."},
		CreatedAt:   time.Now(),
		OwnerUserID: "anonymous",
		OwnerOrgID:  "public",
	})
	if err != nil {
		t.Fatalf("SaveVoiceAgentSession: %v", err)
	}

	handlerWithStore, err := New(HandlerOptions{
		Manager:  manager,
		Provider: staticProviderFactory{provider: newFakeProvider()},
		Persona:  &fakeResolver{},
		Store:    sqliteStore,
	})
	if err != nil {
		t.Fatalf("New handler with store: %v", err)
	}
	muxWithStore := http.NewServeMux()
	handlerWithStore.Mount(muxWithStore)
	wrappedWithStore := middleware.Auth(middleware.AuthOptions{Mode: "none"})(muxWithStore)

	transcriptReq := httptest.NewRequest(http.MethodGet, "https://speechkit.test/v1/voiceagent/sessions/"+strconv.FormatInt(sessionID, 10)+"/transcript", nil)
	transcriptRec := httptest.NewRecorder()
	wrappedWithStore.ServeHTTP(transcriptRec, transcriptReq)
	if transcriptRec.Code != http.StatusOK {
		t.Fatalf("transcript got %d body=%s, want 200", transcriptRec.Code, transcriptRec.Body.String())
	}
	if !strings.Contains(transcriptRec.Body.String(), "User: hello") {
		t.Fatalf("transcript body = %s", transcriptRec.Body.String())
	}

	summaryReq := httptest.NewRequest(http.MethodGet, "https://speechkit.test/v1/voiceagent/sessions/"+strconv.FormatInt(sessionID, 10)+"/summary", nil)
	summaryRec := httptest.NewRecorder()
	wrappedWithStore.ServeHTTP(summaryRec, summaryReq)
	if summaryRec.Code != http.StatusOK {
		t.Fatalf("summary got %d body=%s, want 200", summaryRec.Code, summaryRec.Body.String())
	}
	if !strings.Contains(summaryRec.Body.String(), "A short hello.") {
		t.Fatalf("summary body = %s", summaryRec.Body.String())
	}

	badIDReq := httptest.NewRequest(http.MethodGet, "https://speechkit.test/v1/voiceagent/sessions/not-numeric/transcript", nil)
	badIDRec := httptest.NewRecorder()
	wrappedWithStore.ServeHTTP(badIDRec, badIDReq)
	if badIDRec.Code != http.StatusNotFound {
		t.Fatalf("bad id got %d body=%s, want 404", badIDRec.Code, badIDRec.Body.String())
	}

	caller := middleware.Identity{UserID: "auth0|alice", OrgID: "org_acme", Source: "edge_hmac"}
	wantOwner := store.RecordOwner{UserID: caller.UserID, OrgID: caller.OrgID, Source: caller.Source}
	for _, path := range []string{"transcript", "summary"} {
		for _, tc := range []struct {
			err    error
			status int
			code   string
		}{
			{store.ErrMissingDBContext, http.StatusServiceUnavailable, "db_context_required"},
			{store.ErrDBContextMismatch, http.StatusForbidden, "db_context_rejected"},
			{store.ErrDBContextRejected, http.StatusForbidden, "db_context_rejected"},
			{errors.New("read error"), http.StatusInternalServerError, "session_read_failed"},
		} {
			denied := &refusedSessionRead{SQLiteStore: sqliteStore, err: tc.err}
			handlerWithStore.store = denied
			req := httptest.NewRequest(http.MethodGet, "/v1/voiceagent/sessions/1/"+path, nil)
			req = req.WithContext(middleware.InjectIdentityForTest(req.Context(), caller))
			rec := httptest.NewRecorder()
			muxWithStore.ServeHTTP(rec, req)
			if denied.owner != wantOwner || rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.code) || strings.Contains(rec.Body.String(), "private database detail") {
				t.Fatalf("%s %v: owner=%+v status=%d body=%s", path, tc.err, denied.owner, rec.Code, rec.Body.String())
			}
		}
	}
}

func TestVoiceAgentCreateSessionCapturesVocabularySnapshot(t *testing.T) {
	manager := mustManager(t, Options{})
	var calls int
	var seenToken string
	h, err := New(HandlerOptions{
		Manager:  manager,
		Provider: staticProviderFactory{provider: newFakeProvider()},
		Persona:  &fakeResolver{},
		Vocabulary: func(ctx context.Context, userID, orgID string, prefs VoicePrefs, locale string) (SessionVocabulary, error) {
			calls++
			seenToken = store.DBContextTokenFromContext(ctx)
			return SessionVocabulary{
				Keyterms: []string{"kombify", "StackKits"},
				Prompt:   "Prefer kombify terms",
				Hint:     "kombify",
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("New handler: %v", err)
	}
	mux := http.NewServeMux()
	h.Mount(mux)
	wrapped := middleware.Auth(middleware.AuthOptions{Mode: "none"})(mux)

	req := httptest.NewRequest(http.MethodPost, "https://speechkit.test/v1/voiceagent/sessions", strings.NewReader(`{"locale":"de"}`))
	req = req.WithContext(store.WithDBContextToken(req.Context(), "v1.sk-dbctx-v1.payload.sig"))
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session = %d body=%s, want 201", rec.Code, rec.Body.String())
	}
	var created createSessionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if calls != 1 {
		t.Fatalf("vocabulary resolver calls at mint = %d, want 1", calls)
	}
	if seenToken != "v1.sk-dbctx-v1.payload.sig" {
		t.Fatalf("vocabulary resolver saw DB context token %q, want mint request token", seenToken)
	}
	session, err := manager.Get(created.SessionID)
	if err != nil {
		t.Fatalf("manager.Get: %v", err)
	}
	if session.Vocabulary == nil || session.Vocabulary.Locale != "de" || len(session.Vocabulary.Keyterms) != 2 || session.Vocabulary.Keyterms[0] != "kombify" {
		t.Fatalf("session.Vocabulary not captured at mint: %+v", session.Vocabulary)
	}
}

func TestVoiceAgentCreateSessionFailsClosedOnDBContextVocabularyError(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		wantCode int
		wantBody string
	}{
		{"missing_db_context", store.ErrMissingDBContext, http.StatusServiceUnavailable, "db_context_required"},
		{"rejected_db_context", store.ErrDBContextRejected, http.StatusForbidden, "db_context_rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := mustManager(t, Options{})
			h, err := New(HandlerOptions{
				Manager:  manager,
				Provider: staticProviderFactory{provider: newFakeProvider()},
				Persona:  &fakeResolver{},
				Vocabulary: func(ctx context.Context, userID, orgID string, prefs VoicePrefs, locale string) (SessionVocabulary, error) {
					return SessionVocabulary{}, tc.err
				},
			})
			if err != nil {
				t.Fatalf("New handler: %v", err)
			}
			mux := http.NewServeMux()
			h.Mount(mux)
			wrapped := middleware.Auth(middleware.AuthOptions{Mode: "none"})(mux)

			req := httptest.NewRequest(http.MethodPost, "https://speechkit.test/v1/voiceagent/sessions", strings.NewReader(`{"locale":"de"}`))
			rec := httptest.NewRecorder()
			wrapped.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d body=%s, want %d", rec.Code, rec.Body.String(), tc.wantCode)
			}
			if !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Fatalf("body = %s, want code %q", rec.Body.String(), tc.wantBody)
			}
			if got := manager.Stats("anonymous").TotalSessions; got != 0 {
				t.Fatalf("total sessions after DB context failure = %d, want 0 (session must be removed)", got)
			}
		})
	}
}
