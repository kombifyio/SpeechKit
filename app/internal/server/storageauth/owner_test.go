//go:build linux

package storageauth_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kombifyio/SpeechKit/app/internal/server/assist"
	"github.com/kombifyio/SpeechKit/app/internal/server/customization"
	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/server/storageauth"
	"github.com/kombifyio/SpeechKit/app/internal/server/transcripts"
	"github.com/kombifyio/SpeechKit/app/internal/server/vocabulary"
	"github.com/kombifyio/SpeechKit/app/internal/server/wakewordtraining"
	"github.com/kombifyio/SpeechKit/app/internal/store"
	"github.com/kombifyio/SpeechKit/pkg/speechkit"
	speechcustomize "github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
)

func TestCanReadOwned(t *testing.T) {
	tests := []struct {
		name        string
		id          middleware.Identity
		ownerUserID string
		ownerOrgID  string
		want        bool
	}{
		{
			name: "admin reads anything",
			id:   middleware.Identity{UserID: "u1", OrgID: "o1", Role: "admin"},
			// even a record owned by someone else
			ownerUserID: "other", ownerOrgID: "otherorg",
			want: true,
		},
		{
			name:        "admin reads ownerless",
			id:          middleware.Identity{UserID: "u1", OrgID: "o1", Role: "admin"},
			ownerUserID: "", ownerOrgID: "",
			want: true,
		},
		{
			name:        "owner reads own record",
			id:          middleware.Identity{UserID: "u1", OrgID: "o1"},
			ownerUserID: "u1", ownerOrgID: "o1",
			want: true,
		},
		{
			name:        "non-owner cannot read other user record",
			id:          middleware.Identity{UserID: "u1", OrgID: "o1"},
			ownerUserID: "u2", ownerOrgID: "o1",
			want: false,
		},
		{
			name:        "non-owner cannot read other org record",
			id:          middleware.Identity{UserID: "u1", OrgID: "o1"},
			ownerUserID: "u1", ownerOrgID: "o2",
			want: false,
		},
		{
			name:        "non-admin cannot read ownerless record",
			id:          middleware.Identity{UserID: "u1", OrgID: "o1"},
			ownerUserID: "", ownerOrgID: "",
			want: false,
		},
		{
			name:        "whitespace owner is trimmed before compare",
			id:          middleware.Identity{UserID: "u1", OrgID: "o1"},
			ownerUserID: "  u1  ", ownerOrgID: " o1 ",
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/v1/resource", nil)
			r = r.WithContext(middleware.InjectIdentityForTest(r.Context(), tt.id))
			if got := storageauth.CanReadOwned(r, tt.ownerUserID, tt.ownerOrgID); got != tt.want {
				t.Fatalf("CanReadOwned(owner=%q/%q, id=%+v) = %v, want %v",
					tt.ownerUserID, tt.ownerOrgID, tt.id, got, tt.want)
			}
		})
	}
}

func TestListOptsForIdentity(t *testing.T) {
	t.Run("admin gets unrestricted opts", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/v1/resource", nil)
		r = r.WithContext(middleware.InjectIdentityForTest(r.Context(),
			middleware.Identity{UserID: "admin", OrgID: "o1", Role: "admin"}))

		opts := storageauth.ListOptsForIdentity(r, 25)
		if !opts.IncludeAllOwners || !opts.IncludeOwnerless {
			t.Fatalf("admin must see all owners + ownerless, got %+v", opts)
		}
		if opts.OwnerUserID != "" || opts.OwnerOrgID != "" {
			t.Fatalf("admin opts must not be scoped to an owner, got %+v", opts)
		}
		if opts.Limit != 25 {
			t.Fatalf("limit not propagated: got %d", opts.Limit)
		}
	})

	t.Run("non-admin is scoped to own owner", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/v1/resource", nil)
		r = r.WithContext(middleware.InjectIdentityForTest(r.Context(),
			middleware.Identity{UserID: "u1", OrgID: "o1"}))

		opts := storageauth.ListOptsForIdentity(r, 10)
		if opts.IncludeAllOwners || opts.IncludeOwnerless {
			t.Fatalf("non-admin must not see other owners, got %+v", opts)
		}
		if opts.OwnerUserID != "u1" || opts.OwnerOrgID != "o1" {
			t.Fatalf("non-admin opts must be scoped to caller, got %+v", opts)
		}
	})
}

func TestContextWithRequestOwner(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/resource", nil)
	r = r.WithContext(middleware.InjectIdentityForTest(r.Context(),
		middleware.Identity{UserID: "u1", OrgID: "o1", Source: "bearer"}))

	ctx := storageauth.ContextWithRequestOwner(r.Context(), r)
	owner, ok := store.RecordOwnerFromContext(ctx)
	if !ok {
		t.Fatal("expected record owner to be present in context")
	}
	if owner.UserID != "u1" || owner.OrgID != "o1" || owner.Source != "bearer" {
		t.Fatalf("owner mismatch: got %+v", owner)
	}
}

// ownerCheckedStore refuses every tenant read and write with err and records
// the owner each call carried.
type ownerCheckedStore struct {
	*store.SQLiteStore
	err    error
	failAt string // refuse only this call; "" refuses all
	calls  map[string]store.RecordOwner
}

func (s *ownerCheckedStore) call(ctx context.Context, name string) error {
	s.calls[name], _ = store.RecordOwnerFromContext(ctx)
	if s.failAt != "" && s.failAt != name {
		return nil
	}
	return s.err
}

func (s *ownerCheckedStore) ListTranscriptions(ctx context.Context, _ store.ListOpts) ([]store.Transcription, error) {
	return nil, s.call(ctx, "ListTranscriptions")
}

func (s *ownerCheckedStore) GetTranscription(ctx context.Context, _ int64) (*store.Transcription, error) {
	return nil, s.call(ctx, "GetTranscription")
}

func (s *ownerCheckedStore) GetVoiceAgentSession(ctx context.Context, _ int64) (*store.VoiceAgentSession, error) {
	return nil, s.call(ctx, "GetVoiceAgentSession")
}

func (s *ownerCheckedStore) SumWakewordActivationBytesForUser(ctx context.Context, _, _ string) (int64, error) {
	return 0, s.call(ctx, "SumWakeword")
}

func (s *ownerCheckedStore) SaveWakewordActivation(ctx context.Context, a store.WakewordActivation) (*store.WakewordActivation, error) {
	return &a, s.call(ctx, "SaveWakeword")
}

func (s *ownerCheckedStore) ListWakewordActivations(ctx context.Context, _, _ string, _ store.ListOpts) ([]store.WakewordActivation, error) {
	return nil, s.call(ctx, "ListWakeword")
}

func (s *ownerCheckedStore) GetWakewordActivation(ctx context.Context, _, _, _ string) (*store.WakewordActivation, error) {
	return nil, s.call(ctx, "GetWakeword")
}

func (s *ownerCheckedStore) UpdateWakewordActivationLabel(ctx context.Context, _, _, _, _ string) error {
	return s.call(ctx, "UpdateWakeword")
}

func (s *ownerCheckedStore) DeleteWakewordActivation(ctx context.Context, _, _, _ string) (string, error) {
	return "gone.wav", s.call(ctx, "DeleteWakeword")
}

func (s *ownerCheckedStore) ClearWakewordFileRecord(ctx context.Context, _, _ string) error {
	return s.call(ctx, "ClearWakeword")
}

// Transcript and wake-word routes hand the store the authenticated owner, so a
// database context signed for somebody else is refused, and answer a refusal
// with the canonical 503/403 without the database's own words.
func TestTranscriptAndWakewordRoutesCarryOwnerAndFailClosed(t *testing.T) {
	const internal = "relation kombify_ctx.keys"
	caller := middleware.Identity{UserID: "auth0|alice", OrgID: "org_acme", Source: "edge_hmac"}
	want := store.RecordOwner{UserID: caller.UserID, OrgID: caller.OrgID, Source: caller.Source}

	serve := func(t *testing.T, st *ownerCheckedStore, method, path, body, contentType string) (*httptest.ResponseRecorder, string) {
		t.Helper()
		audioDir := t.TempDir()
		mux := http.NewServeMux()
		reads := transcripts.New(st)
		reads.Mount(mux)
		reads.MountVoiceAgentReads(mux)
		wakeword, err := wakewordtraining.New(wakewordtraining.Options{Store: st, AudioDir: audioDir, PerUserQuotaBytes: 1 << 20, AcceptUploads: true})
		if err != nil {
			t.Fatal(err)
		}
		wakeword.Mount(mux)
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req = req.WithContext(middleware.InjectIdentityForTest(req.Context(), caller))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec, audioDir
	}

	var form bytes.Buffer
	parts := multipart.NewWriter(&form)
	if err := parts.WriteField("metadata", `{"id":"act-1","phrase_id":"p"}`); err != nil {
		t.Fatal(err)
	}
	audio, err := parts.CreateFormFile("audio", "act-1.wav")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := audio.Write([]byte("audio")); err != nil {
		t.Fatal(err)
	}
	if err := parts.Close(); err != nil {
		t.Fatal(err)
	}

	raw := newTestSQLiteStore(t)
	t.Run("invalid reads never reach storage", func(t *testing.T) {
		st := &ownerCheckedStore{SQLiteStore: raw, calls: make(map[string]store.RecordOwner), err: store.ErrMissingDBContext}
		mux := http.NewServeMux()
		reads := transcripts.New(st)
		reads.Mount(mux)
		reads.MountVoiceAgentReads(mux)
		for _, path := range []string{"/v1/transcripts", "/v1/transcripts/7", "/v1/voiceagent/sessions/7/summary"} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s without caller: status %d", path, rec.Code)
			}
		}
		rec, _ := serve(t, st, http.MethodGet, "/v1/voiceagent/sessions/7/unknown", "", "")
		if rec.Code != http.StatusNotFound || len(st.calls) != 0 {
			t.Fatalf("unknown subresource status=%d, unexpected storage calls=%v", rec.Code, st.calls)
		}
	})
	const activations = "/v1/wakeword/activations"
	for _, route := range []struct {
		call, method, path, body, contentType, fallbackCode string
	}{
		{"ListTranscriptions", http.MethodGet, "/v1/transcripts", "", "", "transcripts_read_failed"},
		{"GetTranscription", http.MethodGet, "/v1/transcripts/7", "", "", "transcript_read_failed"},
		{"GetVoiceAgentSession", http.MethodGet, "/v1/voiceagent/sessions/7/transcript", "", "", "session_read_failed"},
		{"SumWakeword", http.MethodPost, activations, form.String(), parts.FormDataContentType(), "quota_check_failed"},
		{"SaveWakeword", http.MethodPost, activations, form.String(), parts.FormDataContentType(), "store_save_failed"},
		{"ListWakeword", http.MethodGet, activations, "", "", "list_failed"},
		{"GetWakeword", http.MethodGet, activations + "/act-1", "", "", "store_error"},
		{"UpdateWakeword", http.MethodPatch, activations + "/act-1", `{"label":"correct"}`, "", "store_error"},
		{"DeleteWakeword", http.MethodDelete, activations + "/act-1", "", "", "store_error"},
	} {
		for _, failure := range []struct {
			err    error
			status int
			code   string
		}{
			{store.ErrMissingDBContext, http.StatusServiceUnavailable, "db_context_required"},
			{store.ErrDBContextRejected, http.StatusForbidden, "db_context_rejected"},
			{store.ErrDBContextMismatch, http.StatusForbidden, "db_context_rejected"},
			{errors.New("permission denied"), http.StatusInternalServerError, route.fallbackCode},
		} {
			t.Run(route.call+"/"+failure.err.Error(), func(t *testing.T) {
				st := &ownerCheckedStore{
					SQLiteStore: raw, failAt: route.call, calls: map[string]store.RecordOwner{},
					err: fmt.Errorf("%s: %w", internal, failure.err),
				}
				rec, audioDir := serve(t, st, route.method, route.path, route.body, route.contentType)
				var answer struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
					t.Fatalf("body %q: %v", rec.Body.String(), err)
				}
				if rec.Code != failure.status || answer.Error.Code != failure.code {
					t.Fatalf("status=%d body=%s, want %d %s", rec.Code, rec.Body.String(), failure.status, failure.code)
				}
				if strings.Contains(rec.Body.String(), internal) || strings.Contains(rec.Body.String(), "permission denied") {
					t.Fatalf("answer leaks the store's error: %s", rec.Body.String())
				}
				if got := st.calls[route.call]; got != want {
					t.Fatalf("store call owner = %+v, want %+v", got, want)
				}
				if err := filepath.WalkDir(audioDir, func(path string, entry os.DirEntry, err error) error {
					if err == nil && !entry.IsDir() {
						return fmt.Errorf("refused upload left %s", path)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}

	t.Run("completed delete clears its record as the owner", func(t *testing.T) {
		st := &ownerCheckedStore{SQLiteStore: raw, calls: map[string]store.RecordOwner{}}
		rec, _ := serve(t, st, http.MethodDelete, activations+"/act-1", "", "")
		if got, called := st.calls["ClearWakeword"]; rec.Code != http.StatusNoContent || !called || got != want {
			t.Fatalf("status=%d owner=%+v called=%v, want 204 as %+v", rec.Code, got, called, want)
		}
	})
}

type hostedRuntimeSQLiteStore struct {
	*store.SQLiteStore
}

func (hostedRuntimeSQLiteStore) IsPostgresRuntimeRole() bool { return true }

type dbContextErrStore struct {
	*store.SQLiteStore
	err error
}

func (s dbContextErrStore) ListUserDictionaryEntries(context.Context, string) ([]store.UserDictionaryEntry, error) {
	return nil, s.err
}

func (s dbContextErrStore) ReplaceUserDictionaryEntries(context.Context, string, []store.UserDictionaryEntry) error {
	return s.err
}

func (s dbContextErrStore) ListWords(context.Context, store.CustomizationListOpts) ([]speechcustomize.Word, error) {
	return nil, s.err
}

func (s dbContextErrStore) ReplaceWordsWithOptions(context.Context, store.CustomizationReplaceOpts, []speechcustomize.Word) error {
	return s.err
}

type readbackErrStore struct {
	*store.SQLiteStore
	listDictErr         error
	listWordsErr        error
	listReplacementsErr error
	listLexiconsErr     error
	listRulesetsErr     error
}

func (s readbackErrStore) ListUserDictionaryEntries(ctx context.Context, language string) ([]store.UserDictionaryEntry, error) {
	if s.listDictErr != nil {
		return nil, s.listDictErr
	}
	return s.SQLiteStore.ListUserDictionaryEntries(ctx, language)
}

func (s readbackErrStore) ListWords(ctx context.Context, opts store.CustomizationListOpts) ([]speechcustomize.Word, error) {
	if s.listWordsErr != nil {
		return nil, s.listWordsErr
	}
	return s.SQLiteStore.ListWords(ctx, opts)
}

func (s readbackErrStore) ListReplacements(ctx context.Context, opts store.CustomizationListOpts) ([]speechcustomize.Replacement, error) {
	if s.listReplacementsErr != nil {
		return nil, s.listReplacementsErr
	}
	return s.SQLiteStore.ListReplacements(ctx, opts)
}

func (s readbackErrStore) ListLexicons(ctx context.Context, opts store.CustomizationListOpts) ([]speechcustomize.Lexicon, error) {
	if s.listLexiconsErr != nil {
		return nil, s.listLexiconsErr
	}
	return s.SQLiteStore.ListLexicons(ctx, opts)
}

func (s readbackErrStore) ListRulesets(ctx context.Context, opts store.CustomizationListOpts) ([]speechcustomize.Ruleset, error) {
	if s.listRulesetsErr != nil {
		return nil, s.listRulesetsErr
	}
	return s.SQLiteStore.ListRulesets(ctx, opts)
}

type stubAssistProcessor struct {
	lastReq speechkit.AssistRequest
}

func (s *stubAssistProcessor) Process(_ context.Context, req speechkit.AssistRequest) (speechkit.AssistResult, error) {
	s.lastReq = req
	return speechkit.AssistResult{Text: "ok:" + req.Text, Action: "reply", Locale: req.Locale}, nil
}

func newTestSQLiteStore(t *testing.T) *store.SQLiteStore {
	t.Helper()
	st, err := store.NewSQLiteStore(store.StoreConfig{
		Backend:    "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "speechkit.db"),
	})
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestTrustedUserIdentityAndScopeResolution(t *testing.T) {
	hostedStore := hostedRuntimeSQLiteStore{}

	t.Run("trusted user identity sources", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			id     middleware.Identity
			wantOK bool
		}{
			{"edge_hmac user", middleware.Identity{UserID: "auth0|alice", OrgID: "org_acme", Source: "edge_hmac"}, true},
			{"edge_hmac personal default", middleware.Identity{UserID: "auth0|alice", OrgID: "default", Source: "edge_hmac"}, true},
			{"edge_hmac admin user", middleware.Identity{UserID: "auth0|admin", OrgID: "org_kombify", Role: "admin", Source: "edge_hmac"}, true},
			{"oidc user", middleware.Identity{UserID: "sub-1", OrgID: "org_acme", Source: "oidc"}, true},
			{"edge_hmac service role", middleware.Identity{UserID: "auth0|svc-caller", OrgID: "org_acme", Role: "service", Source: "edge_hmac"}, false},
			{"oidc service role", middleware.Identity{UserID: "svc-sub", OrgID: "org_acme", Role: "service", Source: "oidc"}, false},
			{"edge_hmac m2m @clients", middleware.Identity{UserID: "client123@clients", OrgID: "default", Source: "edge_hmac"}, false},
			{"oidc m2m @clients", middleware.Identity{UserID: "client123@clients", OrgID: "org_acme", Source: "oidc"}, false},
			{"edge_hmac service subject prefix", middleware.Identity{UserID: "service:agents", OrgID: "default", Source: "edge_hmac"}, false},
			{"oidc service subject exact", middleware.Identity{UserID: "service", OrgID: "default", Source: "oidc"}, false},
			{"edge_hmac anonymous", middleware.Identity{UserID: "anonymous:guide", OrgID: "public", Plan: "anonymous", Role: "anonymous", Source: "edge_hmac"}, false},
			{"edge_hmac v4 anonymous", middleware.Identity{UserID: "anonymous:dev", OrgID: "default", Role: "anonymous", Source: "edge_hmac", VoiceInDoubt: true}, false},
			{"oidc anonymous role", middleware.Identity{UserID: "user-1", OrgID: "default", Role: "anonymous", Source: "oidc"}, false},
			{"oidc anonymous plan", middleware.Identity{UserID: "user-1", OrgID: "default", Plan: "anonymous", Source: "oidc"}, false},
			{"oidc anonymous subject", middleware.Identity{UserID: "anonymous", OrgID: "default", Source: "oidc"}, false},
			{"service bearer", middleware.Identity{UserID: "service", OrgID: "default", Role: "admin", Source: "bearer"}, false},
			{"basic admin", middleware.Identity{UserID: "operator", OrgID: "default", Role: "admin", Source: "basic"}, false},
			{"admin session", middleware.Identity{UserID: "operator", OrgID: "default", Role: "admin", Source: "admin_session"}, false},
			{"smoke", middleware.Identity{UserID: "smoke", OrgID: "public", Plan: "demo", Source: "smoke"}, false},
			{"device token", middleware.Identity{UserID: "device:d1", OrgID: "default", Source: "device_token"}, false},
			{"loopback none", middleware.Identity{UserID: "anonymous", OrgID: "public", Source: "none"}, false},
			{"empty", middleware.Identity{}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, _, ok := storageauth.TrustedUserIdentity(tc.id)
				if ok != tc.wantOK {
					t.Fatalf("TrustedUserIdentity(%+v) ok=%v, want %v", tc.id, ok, tc.wantOK)
				}
			})
		}
	})

	t.Run("hosted read scope order excludes install and unverified org", func(t *testing.T) {
		orgCtx := middleware.InjectIdentityForTest(context.Background(), middleware.Identity{UserID: "auth0|alice", OrgID: "org_acme", Source: "edge_hmac"})
		order, ok := storageauth.HostedCustomizationReadScopeOrder(orgCtx)
		if !ok || len(order) != 4 ||
			order[0].Kind != speechcustomize.ScopeBuiltin ||
			order[1].Kind != speechcustomize.ScopeApp ||
			order[2] != (speechcustomize.ScopeRef{Kind: speechcustomize.ScopeOrg, Key: "org_acme"}) ||
			order[3] != (speechcustomize.ScopeRef{Kind: speechcustomize.ScopeUser, Key: "auth0|alice"}) {
			t.Fatalf("HostedCustomizationReadScopeOrder(org user) = %+v, ok=%v", order, ok)
		}

		personalCtx := middleware.InjectIdentityForTest(context.Background(), middleware.Identity{UserID: "auth0|alice", OrgID: "default", Source: "edge_hmac"})
		pOrder, ok := storageauth.HostedCustomizationReadScopeOrder(personalCtx)
		if !ok || len(pOrder) != 3 ||
			pOrder[0].Kind != speechcustomize.ScopeBuiltin ||
			pOrder[1].Kind != speechcustomize.ScopeApp ||
			pOrder[2] != (speechcustomize.ScopeRef{Kind: speechcustomize.ScopeUser, Key: "auth0|alice"}) {
			t.Fatalf("HostedCustomizationReadScopeOrder(personal user) = %+v, ok=%v", pOrder, ok)
		}

		for _, id := range []middleware.Identity{
			{UserID: "service", OrgID: "default", Source: "bearer"},
			{UserID: "auth0|svc", OrgID: "org_acme", Role: "service", Source: "edge_hmac"},
			{UserID: "anonymous", OrgID: "public", Source: "none"},
		} {
			if _, ok := storageauth.HostedCustomizationReadScopeOrder(middleware.InjectIdentityForTest(context.Background(), id)); ok {
				t.Fatalf("HostedCustomizationReadScopeOrder(%+v) = ok, want false", id)
			}
		}
	})

	t.Run("explicit own user retains org and non-hosted admin other user does not inherit admin org", func(t *testing.T) {
		alice := middleware.Identity{UserID: "auth0|alice", OrgID: "org_acme", Source: "edge_hmac"}
		req := httptest.NewRequest(http.MethodGet, "/v1/words?scope=user&scope_key=auth0|alice", nil)
		ctx := middleware.InjectIdentityForTest(req.Context(), alice)

		scopedCtx, scopeErr := storageauth.ResolveCustomizationScopeContext(ctx, req, speechcustomize.ScopeRef{}, hostedStore, storageauth.ScopeTargetCustomization, false)
		if scopeErr != nil {
			t.Fatalf("unexpected error: %+v", scopeErr)
		}
		got := speechstorage.ScopeFromContext(scopedCtx)
		if got.UserID != "auth0|alice" || got.TenantID != "org_acme" {
			t.Fatalf("explicit own user scope = %+v, want UserID=auth0|alice TenantID=org_acme", got)
		}

		// Non-hosted admin may select another user without stamping admin's org onto that user.
		admin := middleware.Identity{UserID: "auth0|admin", OrgID: "org_kombify", Role: "admin", Source: "edge_hmac"}
		otherReq := httptest.NewRequest(http.MethodGet, "/v1/words?scope=user&scope_key=auth0|bob", nil)
		adminCtx := middleware.InjectIdentityForTest(otherReq.Context(), admin)
		otherScopedCtx, scopeErr := storageauth.ResolveCustomizationScopeContext(adminCtx, otherReq, speechcustomize.ScopeRef{}, nil, storageauth.ScopeTargetCustomization, false)
		if scopeErr != nil {
			t.Fatalf("unexpected non-hosted admin error: %+v", scopeErr)
		}
		otherScope := speechstorage.ScopeFromContext(otherScopedCtx)
		if otherScope.UserID != "auth0|bob" || otherScope.TenantID != "" {
			t.Fatalf("non-hosted admin explicit other user scope = %+v, want UserID=auth0|bob TenantID=\"\"", otherScope)
		}

		// Hosted admin cannot select another user or org (no cross-tenant hosted access).
		if _, err := storageauth.ResolveCustomizationScopeContext(adminCtx, otherReq, speechcustomize.ScopeRef{}, hostedStore, storageauth.ScopeTargetCustomization, false); err == nil || err.Status != http.StatusForbidden {
			t.Fatalf("hosted admin cross-user read = %+v, want 403", err)
		}
		otherOrgReq := httptest.NewRequest(http.MethodGet, "/v1/vocabulary/dictionary?scope=org&scope_key=org_beta", nil)
		if _, err := storageauth.ResolveCustomizationScopeContext(adminCtx, otherOrgReq, speechcustomize.ScopeRef{}, hostedStore, storageauth.ScopeTargetDictionary, false); err == nil || err.Status != http.StatusForbidden {
			t.Fatalf("hosted admin cross-org dictionary read = %+v, want 403", err)
		}
	})

	t.Run("non-admin bearer and personal default org cannot select synthetic user or placeholder org", func(t *testing.T) {
		bearer := middleware.Identity{UserID: "service", OrgID: "default", Source: "bearer"}
		if storageauth.CallerMaySelectCustomizationScope(bearer, speechcustomize.ScopeRef{Kind: speechcustomize.ScopeUser, Key: "service"}) {
			t.Fatal("non-admin bearer must not select synthetic user:service scope")
		}
		personal := middleware.Identity{UserID: "auth0|alice", OrgID: "default", Source: "edge_hmac"}
		if storageauth.CallerMaySelectCustomizationScope(personal, speechcustomize.ScopeRef{Kind: speechcustomize.ScopeOrg, Key: "default"}) {
			t.Fatal("org-less user must not select placeholder org default")
		}
		orgUser := middleware.Identity{UserID: "auth0|alice", OrgID: "org_acme", Source: "edge_hmac"}
		if !storageauth.CallerMaySelectCustomizationScope(orgUser, speechcustomize.ScopeRef{Kind: speechcustomize.ScopeOrg, Key: "org_acme"}) {
			t.Fatal("org user must be allowed to select own org_ scope")
		}
		if storageauth.CallerMaySelectCustomizationScope(orgUser, speechcustomize.ScopeRef{Kind: speechcustomize.ScopeOrg, Key: "org_other"}) {
			t.Fatal("org user must not select another org scope")
		}
	})
}

func TestCustomizationAndVocabularyHostedAndLocalScoping(t *testing.T) {
	t.Run("hosted trusted user defaults to own user+org and matches explicit own user", func(t *testing.T) {
		rawStore := newTestSQLiteStore(t)
		hostedStore := hostedRuntimeSQLiteStore{SQLiteStore: rawStore}
		custHandler := customization.New(hostedStore)
		vocabHandler := vocabulary.New(hostedStore)
		mux := http.NewServeMux()
		custHandler.Mount(mux)
		vocabHandler.Mount(mux)

		aliceAdmin := middleware.Identity{UserID: "auth0|alice", OrgID: "org_acme", Role: "admin", Source: "edge_hmac"}
		aliceUser := middleware.Identity{UserID: "auth0|alice", OrgID: "org_acme", Source: "edge_hmac"}
		bobUser := middleware.Identity{UserID: "auth0|bob", OrgID: "org_beta", Source: "edge_hmac"}

		// Write words without explicit scope -> lands in Alice's user+org scope, NOT install:local.
		postWords := httptest.NewRequest(http.MethodPost, "/v1/words", strings.NewReader(`{"language":"en","words":[{"term":"KombifyAlpha","sounds_like":["combify alpha"],"enabled":true}]}`))
		postWords = postWords.WithContext(middleware.InjectIdentityForTest(postWords.Context(), aliceAdmin))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, postWords)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /v1/words status=%d body=%s", rec.Code, rec.Body.String())
		}

		// install:local must remain empty.
		localWords, err := rawStore.ListWords(context.Background(), store.CustomizationListOpts{Language: "en"})
		if err != nil {
			t.Fatalf("ListWords(install:local): %v", err)
		}
		if len(localWords) != 0 {
			t.Fatalf("expected install:local to stay empty, got %+v", localWords)
		}

		// Default GET /v1/words and explicit own-user GET /v1/words?scope=user&scope_key=auth0|alice return the same word.
		for _, target := range []string{"/v1/words?language=en", "/v1/words?language=en&scope=user&scope_key=auth0|alice"} {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req = req.WithContext(middleware.InjectIdentityForTest(req.Context(), aliceUser))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
			}
			var out struct {
				Words []speechcustomize.Word `json:"words"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode %s: %v", target, err)
			}
			if len(out.Words) != 1 || out.Words[0].Term != "KombifyAlpha" {
				t.Fatalf("GET %s words = %+v, want KombifyAlpha", target, out.Words)
			}
		}

		// Bob cannot see Alice's words by default or via explicit scope.
		bobDefault := httptest.NewRequest(http.MethodGet, "/v1/words?language=en", nil)
		bobDefault = bobDefault.WithContext(middleware.InjectIdentityForTest(bobDefault.Context(), bobUser))
		bobRec := httptest.NewRecorder()
		mux.ServeHTTP(bobRec, bobDefault)
		if bobRec.Code != http.StatusOK || strings.Contains(bobRec.Body.String(), "KombifyAlpha") {
			t.Fatalf("Bob default GET /v1/words leaked Alice's word: status=%d body=%s", bobRec.Code, bobRec.Body.String())
		}

		bobCross := httptest.NewRequest(http.MethodGet, "/v1/words?scope=user&scope_key=auth0|alice", nil)
		bobCross = bobCross.WithContext(middleware.InjectIdentityForTest(bobCross.Context(), bobUser))
		bobCrossRec := httptest.NewRecorder()
		mux.ServeHTTP(bobCrossRec, bobCross)
		if bobCrossRec.Code != http.StatusForbidden {
			t.Fatalf("Bob cross-user GET /v1/words status=%d, want 403", bobCrossRec.Code)
		}

		// Dictionary POST/GET isolates per trusted user+org and enforces explicit scope auth.
		postDict := httptest.NewRequest(http.MethodPost, "/v1/vocabulary/dictionary", strings.NewReader(`{"language":"en","entries":[{"spoken":"kubi beta","canonical":"KubiBeta","enabled":true}]}`))
		postDict = postDict.WithContext(middleware.InjectIdentityForTest(postDict.Context(), aliceAdmin))
		dictRec := httptest.NewRecorder()
		mux.ServeHTTP(dictRec, postDict)
		if dictRec.Code != http.StatusOK {
			t.Fatalf("POST /v1/vocabulary/dictionary status=%d body=%s", dictRec.Code, dictRec.Body.String())
		}
		localDict, err := rawStore.ListUserDictionaryEntries(context.Background(), "en")
		if err != nil {
			t.Fatalf("ListUserDictionaryEntries(install:local): %v", err)
		}
		if len(localDict) != 0 {
			t.Fatalf("expected install:local dictionary to stay empty, got %+v", localDict)
		}

		aliceDictReq := httptest.NewRequest(http.MethodGet, "/v1/vocabulary/dictionary?language=en", nil)
		aliceDictReq = aliceDictReq.WithContext(middleware.InjectIdentityForTest(aliceDictReq.Context(), aliceUser))
		aliceDictRec := httptest.NewRecorder()
		mux.ServeHTTP(aliceDictRec, aliceDictReq)
		if aliceDictRec.Code != http.StatusOK || !strings.Contains(aliceDictRec.Body.String(), "KubiBeta") {
			t.Fatalf("Alice GET /v1/vocabulary/dictionary status=%d body=%s", aliceDictRec.Code, aliceDictRec.Body.String())
		}

		bobDictReq := httptest.NewRequest(http.MethodGet, "/v1/vocabulary/dictionary?language=en", nil)
		bobDictReq = bobDictReq.WithContext(middleware.InjectIdentityForTest(bobDictReq.Context(), bobUser))
		bobDictRec := httptest.NewRecorder()
		mux.ServeHTTP(bobDictRec, bobDictReq)
		if bobDictRec.Code != http.StatusOK || strings.Contains(bobDictRec.Body.String(), "KubiBeta") {
			t.Fatalf("Bob GET /v1/vocabulary/dictionary leaked Alice's entry: status=%d body=%s", bobDictRec.Code, bobDictRec.Body.String())
		}

		bobDictCross := httptest.NewRequest(http.MethodGet, "/v1/vocabulary/dictionary?scope=user&scope_key=auth0|alice", nil)
		bobDictCross = bobDictCross.WithContext(middleware.InjectIdentityForTest(bobDictCross.Context(), bobUser))
		bobDictCrossRec := httptest.NewRecorder()
		mux.ServeHTTP(bobDictCrossRec, bobDictCross)
		if bobDictCrossRec.Code != http.StatusForbidden {
			t.Fatalf("Bob cross-user GET /v1/vocabulary/dictionary status=%d, want 403", bobDictCrossRec.Code)
		}
	})

	t.Run("hosted enforces 045 dictionary own-user-only, no org/catalog writes, and no legacy install:local exposure", func(t *testing.T) {
		rawStore := newTestSQLiteStore(t)
		hostedStore := hostedRuntimeSQLiteStore{SQLiteStore: rawStore}
		mux := http.NewServeMux()
		customization.New(hostedStore).Mount(mux)
		vocabulary.New(hostedStore).Mount(mux)

		// Seed legacy install:local, unkeyed app catalog, org_acme, and Alice's own scope.
		if err := rawStore.ReplaceUserDictionaryEntries(context.Background(), "en", []store.UserDictionaryEntry{{Spoken: "legacy", Canonical: "LegacyInstallSecret", Language: "en", Enabled: true}}); err != nil {
			t.Fatalf("seed install:local dictionary: %v", err)
		}
		appCtx := speechstorage.WithScope(context.Background(), speechstorage.Scope{
			InstallID: speechstorage.LocalInstallID,
			Labels:    map[string]string{"customization_scope": "app", "customization_key": "default"},
		})
		if err := rawStore.ReplaceWords(appCtx, "en", []speechcustomize.Word{{Term: "AppCatalogTerm", Enabled: true}}); err != nil {
			t.Fatalf("seed app catalog word: %v", err)
		}
		aliceCtx := speechstorage.WithScope(context.Background(), speechstorage.Scope{InstallID: speechstorage.LocalInstallID, TenantID: "org_acme", UserID: "auth0|alice"})
		if err := rawStore.ReplaceUserDictionaryEntries(aliceCtx, "en", []store.UserDictionaryEntry{{Spoken: "secret", Canonical: "AliceSecret", Language: "en", Enabled: true}}); err != nil {
			t.Fatalf("seed alice dictionary: %v", err)
		}
		orgCtx := speechstorage.WithScope(context.Background(), speechstorage.Scope{InstallID: speechstorage.LocalInstallID, TenantID: "org_acme"})
		if err := rawStore.ReplaceWords(orgCtx, "en", []speechcustomize.Word{{Term: "OrgSecret", Enabled: true}}); err != nil {
			t.Fatalf("seed org word: %v", err)
		}

		// Non-person callers (bearer, bearer+admin, basic, admin_session, edge service, OIDC M2M)
		// must fail closed on BOTH reads (including no-scope reads) and writes on hosted.
		nonPersonIdentities := []middleware.Identity{
			{UserID: "service", OrgID: "default", Source: "bearer"},
			{UserID: "service", OrgID: "default", Role: "admin", Source: "bearer"},
			{UserID: "operator", OrgID: "default", Role: "admin", Source: "basic"},
			{UserID: "operator", OrgID: "default", Role: "admin", Source: "admin_session"},
			{UserID: "service:workflow", OrgID: "org_acme", Role: "service", Source: "edge_hmac"},
			{UserID: "client123@clients", OrgID: "org_acme", Role: "admin", Source: "oidc"},
		}
		for _, id := range nonPersonIdentities {
			for _, tc := range []struct {
				path string
				body string
			}{
				{"/v1/words", `{"language":"en","words":[{"term":"Leaked","enabled":true}]}`},
				{"/v1/words?scope=install", `{"language":"en","words":[{"term":"Leaked","enabled":true}]}`},
				{"/v1/words?scope=install&scope_key=local", `{"language":"en","words":[{"term":"Leaked","enabled":true}]}`},
				{"/v1/words?scope=user&scope_key=auth0|alice", `{"language":"en","words":[{"term":"Leaked","enabled":true}]}`},
				{"/v1/words?scope=org&scope_key=org_acme", `{"language":"en","words":[{"term":"Leaked","enabled":true}]}`},
				{"/v1/words?scope=builtin", `{"language":"en","words":[{"term":"Leaked","enabled":true}]}`},
				{"/v1/words", `{"language":"en","scope":{"kind":"install"},"words":[{"term":"Leaked","enabled":true}]}`},
				{"/v1/words", `{"language":"en","scope":{"kind":"user","key":"auth0|alice"},"words":[{"term":"Leaked","enabled":true}]}`},
				{"/v1/words", `{"language":"en","scope":{"kind":"org","key":"org_acme"},"words":[{"term":"Leaked","enabled":true}]}`},
				{"/v1/vocabulary/dictionary", `{"language":"en","entries":[{"spoken":"leak","canonical":"Leaked","enabled":true}]}`},
				{"/v1/vocabulary/dictionary?scope=install", `{"language":"en","entries":[{"spoken":"leak","canonical":"Leaked","enabled":true}]}`},
				{"/v1/vocabulary/dictionary?scope=user&scope_key=auth0|alice", `{"language":"en","entries":[{"spoken":"leak","canonical":"Leaked","enabled":true}]}`},
				{"/v1/vocabulary/dictionary?scope=org&scope_key=org_acme", `{"language":"en","entries":[{"spoken":"leak","canonical":"Leaked","enabled":true}]}`},
			} {
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
				req = req.WithContext(middleware.InjectIdentityForTest(req.Context(), id))
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("hosted write id=%+v path=%s status=%d body=%s, want 403", id, tc.path, rec.Code, rec.Body.String())
				}
			}

			// Hosted reads (no-scope AND explicit) must never expose legacy install:local or tenant data.
			for _, path := range []string{
				"/v1/vocabulary/dictionary",
				"/v1/vocabulary/dictionary?language=en",
				"/v1/vocabulary/dictionary?scope=user&scope_key=auth0|alice",
				"/v1/vocabulary/dictionary?scope=org&scope_key=org_acme",
				"/v1/words",
				"/v1/words?language=en",
				"/v1/words?scope=user&scope_key=auth0|alice",
				"/v1/words?scope=org&scope_key=org_acme",
				"/v1/words?scope=builtin",
			} {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req = req.WithContext(middleware.InjectIdentityForTest(req.Context(), id))
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("hosted non-person GET id=%+v path=%s status=%d body=%s, want 403", id, path, rec.Code, rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), "LegacyInstallSecret") {
					t.Fatalf("hosted non-person GET leaked legacy install:local: id=%+v path=%s body=%s", id, path, rec.Body.String())
				}
			}
		}

		// Trusted hosted user WITH role=admin:
		// - dictionary endpoint rejects org, app, builtin, install even for GET (045 3a own-user-only).
		// - customization endpoint rejects explicit own-org, app, builtin, install WRITES (045 3b own-user-only writes).
		aliceAdmin := middleware.Identity{UserID: "auth0|alice", OrgID: "org_acme", Role: "admin", Source: "edge_hmac"}
		for _, path := range []string{
			"/v1/vocabulary/dictionary?scope=org&scope_key=org_acme",
			"/v1/vocabulary/dictionary?scope=app",
			"/v1/vocabulary/dictionary?scope=builtin",
			"/v1/vocabulary/dictionary?scope=install",
			"/v1/vocabulary/dictionary?scope=user&scope_key=auth0|bob",
		} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req = req.WithContext(middleware.InjectIdentityForTest(req.Context(), aliceAdmin))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("hosted admin GET %s status=%d body=%s, want 403", path, rec.Code, rec.Body.String())
			}
		}
		for _, tc := range []struct {
			path string
			body string
		}{
			{"/v1/words?scope=org&scope_key=org_acme", `{"language":"en","words":[{"term":"BadOrgWrite","enabled":true}]}`},
			{"/v1/words", `{"language":"en","scope":{"kind":"org","key":"org_acme"},"words":[{"term":"BadOrgWrite","enabled":true}]}`},
			{"/v1/words?scope=app", `{"language":"en","words":[{"term":"BadCatalogWrite","enabled":true}]}`},
			{"/v1/words?scope=builtin", `{"language":"en","words":[{"term":"BadCatalogWrite","enabled":true}]}`},
			{"/v1/words?scope=install", `{"language":"en","words":[{"term":"BadInstallWrite","enabled":true}]}`},
			{"/v1/vocabulary/dictionary?scope=org&scope_key=org_acme", `{"language":"en","entries":[{"spoken":"x","canonical":"BadOrgWrite","enabled":true}]}`},
			{"/v1/vocabulary/dictionary?scope=app", `{"language":"en","entries":[{"spoken":"x","canonical":"BadCatalogWrite","enabled":true}]}`},
			{"/v1/vocabulary/dictionary?scope=builtin", `{"language":"en","entries":[{"spoken":"x","canonical":"BadCatalogWrite","enabled":true}]}`},
		} {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req = req.WithContext(middleware.InjectIdentityForTest(req.Context(), aliceAdmin))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("hosted admin non-own-user POST %s status=%d body=%s, want 403", tc.path, rec.Code, rec.Body.String())
			}
		}

		// Authorized hosted reads:
		// - Alice's dictionary GET returns ONLY AliceSecret (never LegacyInstallSecret, AppCatalogTerm, or OrgSecret).
		// - Bob's dictionary GET returns empty (never LegacyInstallSecret, AppCatalogTerm, OrgSecret, or AliceSecret).
		// - Alice's customization GET reads own user, own org_*, and unkeyed app/builtin catalogs.
		alice := middleware.Identity{UserID: "auth0|alice", OrgID: "org_acme", Source: "edge_hmac"}
		bob := middleware.Identity{UserID: "auth0|bob", OrgID: "org_beta", Source: "edge_hmac"}
		for _, path := range []string{
			"/v1/vocabulary/dictionary?language=en",
			"/v1/vocabulary/dictionary?language=en&scope=user&scope_key=auth0|alice",
		} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req = req.WithContext(middleware.InjectIdentityForTest(req.Context(), alice))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			body := rec.Body.String()
			if rec.Code != http.StatusOK || !strings.Contains(body, "AliceSecret") {
				t.Fatalf("hosted Alice GET %s status=%d body=%s, want AliceSecret", path, rec.Code, body)
			}
			for _, forbidden := range []string{"LegacyInstallSecret", "AppCatalogTerm", "OrgSecret"} {
				if strings.Contains(body, forbidden) {
					t.Fatalf("hosted Alice GET %s leaked %s: %s", path, forbidden, body)
				}
			}
		}
		bobDictReq := httptest.NewRequest(http.MethodGet, "/v1/vocabulary/dictionary?language=en", nil)
		bobDictReq = bobDictReq.WithContext(middleware.InjectIdentityForTest(bobDictReq.Context(), bob))
		bobDictRec := httptest.NewRecorder()
		mux.ServeHTTP(bobDictRec, bobDictReq)
		if bobDictRec.Code != http.StatusOK || strings.Contains(bobDictRec.Body.String(), "LegacyInstallSecret") || strings.Contains(bobDictRec.Body.String(), "AppCatalogTerm") || strings.Contains(bobDictRec.Body.String(), "AliceSecret") {
			t.Fatalf("hosted Bob GET /v1/vocabulary/dictionary leaked data: status=%d body=%s", bobDictRec.Code, bobDictRec.Body.String())
		}
		for _, tc := range []struct {
			path string
			want string
		}{
			{"/v1/words?language=en&scope=org&scope_key=org_acme", "OrgSecret"},
			{"/v1/words?language=en&scope=app", "AppCatalogTerm"},
			{"/v1/words?language=en&scope=builtin", `"words"`},
		} {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req = req.WithContext(middleware.InjectIdentityForTest(req.Context(), alice))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("hosted authorized GET %s status=%d body=%s, want %s", tc.path, rec.Code, rec.Body.String(), tc.want)
			}
		}

		// Legacy install:local must remain untouched by any hosted write attempt.
		localWords, err := rawStore.ListWords(context.Background(), store.CustomizationListOpts{Language: "en"})
		if err != nil || len(localWords) != 1 || localWords[0].Term != "LegacyInstallSecret" {
			t.Fatalf("install:local words unexpectedly modified: words=%+v err=%v", localWords, err)
		}
		orgWords, err := rawStore.ListWords(orgCtx, store.CustomizationListOpts{Language: "en"})
		if err != nil || len(orgWords) != 1 || orgWords[0].Term != "OrgSecret" {
			t.Fatalf("org_acme words unexpectedly modified: words=%+v err=%v", orgWords, err)
		}

		// Raw own-user dictionary fallback when projection is empty/cleared:
		// seed builtin catalog and Bob's dictionary too, then clear Alice's
		// customization projection while keeping Alice's raw user_dictionary_entries row.
		builtinCtx := speechstorage.WithScope(context.Background(), speechstorage.Scope{
			InstallID: speechstorage.LocalInstallID,
			Labels:    map[string]string{"customization_scope": "builtin", "customization_key": "default"},
		})
		if err := rawStore.ReplaceWords(builtinCtx, "en", []speechcustomize.Word{{Term: "BuiltinCatalogTerm", Enabled: true}}); err != nil {
			t.Fatalf("seed builtin catalog word: %v", err)
		}
		bobCtx := speechstorage.WithScope(context.Background(), speechstorage.Scope{InstallID: speechstorage.LocalInstallID, TenantID: "org_beta", UserID: "auth0|bob"})
		if err := rawStore.ReplaceUserDictionaryEntries(bobCtx, "en", []store.UserDictionaryEntry{{Spoken: "bob", Canonical: "BobSecret", Language: "en", Enabled: true}}); err != nil {
			t.Fatalf("seed bob dictionary: %v", err)
		}
		if err := rawStore.ReplaceWords(aliceCtx, "en", nil); err != nil {
			t.Fatalf("clear alice projected words: %v", err)
		}
		if err := rawStore.ReplaceReplacements(aliceCtx, "en", nil); err != nil {
			t.Fatalf("clear alice projected replacements: %v", err)
		}

		for _, path := range []string{
			"/v1/vocabulary/dictionary?language=en",
			"/v1/vocabulary/dictionary?language=en&scope=user&scope_key=auth0|alice",
		} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req = req.WithContext(middleware.InjectIdentityForTest(req.Context(), alice))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			body := rec.Body.String()
			if rec.Code != http.StatusOK || !strings.Contains(body, "AliceSecret") {
				t.Fatalf("hosted Alice raw-fallback GET %s status=%d body=%s, want AliceSecret", path, rec.Code, body)
			}
			for _, forbidden := range []string{"LegacyInstallSecret", "AppCatalogTerm", "BuiltinCatalogTerm", "OrgSecret", "BobSecret"} {
				if strings.Contains(body, forbidden) {
					t.Fatalf("hosted Alice raw-fallback GET %s leaked %s: %s", path, forbidden, body)
				}
			}
		}

		// A hosted user with neither projection nor raw rows gets an empty list.
		carol := middleware.Identity{UserID: "auth0|carol", OrgID: "org_acme", Source: "edge_hmac"}
		carolReq := httptest.NewRequest(http.MethodGet, "/v1/vocabulary/dictionary?language=en", nil)
		carolReq = carolReq.WithContext(middleware.InjectIdentityForTest(carolReq.Context(), carol))
		carolRec := httptest.NewRecorder()
		mux.ServeHTTP(carolRec, carolReq)
		if carolRec.Code != http.StatusOK {
			t.Fatalf("hosted Carol GET /v1/vocabulary/dictionary status=%d body=%s", carolRec.Code, carolRec.Body.String())
		}
		var carolOut struct {
			Entries []store.UserDictionaryEntry `json:"entries"`
		}
		if err := json.Unmarshal(carolRec.Body.Bytes(), &carolOut); err != nil {
			t.Fatalf("decode Carol dictionary response: %v", err)
		}
		if len(carolOut.Entries) != 0 {
			t.Fatalf("hosted Carol GET /v1/vocabulary/dictionary leaked entries: %+v", carolOut.Entries)
		}

		// Hosted user-only dictionary read with NO verified user in scope never broadens.
		noUserEntries, err := rawStore.ListUserDictionaryEntries(store.WithUserOnlyDictionaryRead(context.Background()), "en")
		if err != nil {
			t.Fatalf("hosted no-user ListUserDictionaryEntries: %v", err)
		}
		if len(noUserEntries) != 0 {
			t.Fatalf("hosted no-user ListUserDictionaryEntries broadened to %+v, want empty", noUserEntries)
		}

		// Local/standalone unscoped read still sees install:local and device catalogs unchanged.
		localUnscopedEntries, err := rawStore.ListUserDictionaryEntries(context.Background(), "en")
		if err != nil {
			t.Fatalf("local unscoped ListUserDictionaryEntries: %v", err)
		}
		if len(localUnscopedEntries) == 0 {
			t.Fatal("local unscoped ListUserDictionaryEntries unexpectedly returned empty")
		}
	})

	t.Run("local non-hosted operator explicit scopes and install:local stay intact", func(t *testing.T) {
		localStore := newTestSQLiteStore(t)
		mux := http.NewServeMux()
		customization.New(localStore).Mount(mux)
		vocabulary.New(localStore).Mount(mux)

		bearerAdmin := middleware.Identity{UserID: "service", OrgID: "default", Role: "admin", Source: "bearer"}
		postDict := httptest.NewRequest(http.MethodPost, "/v1/vocabulary/dictionary", strings.NewReader(`{"language":"en","entries":[{"spoken":"homelab","canonical":"HomelabLocal","enabled":true}]}`))
		postDict = postDict.WithContext(middleware.InjectIdentityForTest(postDict.Context(), bearerAdmin))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, postDict)
		if rec.Code != http.StatusOK {
			t.Fatalf("local bearer POST /v1/vocabulary/dictionary status=%d body=%s", rec.Code, rec.Body.String())
		}

		// Local operator with admin role can still manage explicit org/user scopes.
		postOrgWords := httptest.NewRequest(http.MethodPost, "/v1/words?scope=org&scope_key=org_local", strings.NewReader(`{"language":"en","words":[{"term":"LocalOrgWord","enabled":true}]}`))
		postOrgWords = postOrgWords.WithContext(middleware.InjectIdentityForTest(postOrgWords.Context(), bearerAdmin))
		orgRec := httptest.NewRecorder()
		mux.ServeHTTP(orgRec, postOrgWords)
		if orgRec.Code != http.StatusOK || !strings.Contains(orgRec.Body.String(), "LocalOrgWord") {
			t.Fatalf("local bearer POST /v1/words?scope=org status=%d body=%s", orgRec.Code, orgRec.Body.String())
		}

		noneCaller := middleware.Identity{UserID: "anonymous", OrgID: "public", Source: "none"}
		getWords := httptest.NewRequest(http.MethodGet, "/v1/words?language=en", nil)
		getWords = getWords.WithContext(middleware.InjectIdentityForTest(getWords.Context(), noneCaller))
		getRec := httptest.NewRecorder()
		mux.ServeHTTP(getRec, getWords)
		if getRec.Code != http.StatusOK || !strings.Contains(getRec.Body.String(), "HomelabLocal") {
			t.Fatalf("local none GET /v1/words status=%d body=%s, want HomelabLocal", getRec.Code, getRec.Body.String())
		}
		getOrgWords := httptest.NewRequest(http.MethodGet, "/v1/words?language=en&scope=org&scope_key=org_local", nil)
		getOrgWords = getOrgWords.WithContext(middleware.InjectIdentityForTest(getOrgWords.Context(), noneCaller))
		getOrgRec := httptest.NewRecorder()
		mux.ServeHTTP(getOrgRec, getOrgWords)
		if getOrgRec.Code != http.StatusOK || !strings.Contains(getOrgRec.Body.String(), "LocalOrgWord") {
			t.Fatalf("local none GET /v1/words?scope=org status=%d body=%s, want LocalOrgWord", getOrgRec.Code, getOrgRec.Body.String())
		}
	})

	t.Run("post-Replace readback and pack read errors are mapped instead of returning fabricated empty 200", func(t *testing.T) {
		aliceAdmin := middleware.Identity{UserID: "auth0|alice", OrgID: "org_acme", Role: "admin", Source: "edge_hmac"}
		for _, tc := range []struct {
			name       string
			method     string
			path       string
			body       string
			makeStore  func(*store.SQLiteStore) readbackErrStore
			wantStatus int
			wantCode   string
		}{
			{
				name:   "POST dictionary readback ErrDBContextRejected",
				method: http.MethodPost, path: "/v1/vocabulary/dictionary",
				body: `{"language":"en","entries":[{"spoken":"a","canonical":"Alpha","enabled":true}]}`,
				makeStore: func(s *store.SQLiteStore) readbackErrStore {
					return readbackErrStore{SQLiteStore: s, listDictErr: store.ErrDBContextRejected}
				},
				wantStatus: http.StatusForbidden, wantCode: "db_context_rejected",
			},
			{
				name:   "POST words readback ErrMissingDBContext",
				method: http.MethodPost, path: "/v1/words",
				body: `{"language":"en","words":[{"term":"Alpha","enabled":true}]}`,
				makeStore: func(s *store.SQLiteStore) readbackErrStore {
					return readbackErrStore{SQLiteStore: s, listWordsErr: store.ErrMissingDBContext}
				},
				wantStatus: http.StatusServiceUnavailable, wantCode: "db_context_required",
			},
			{
				name:   "POST vocabulary readback replacements error",
				method: http.MethodPost, path: "/v1/customization/vocabulary",
				body: `{"language":"en","words":[{"term":"Alpha","enabled":true}]}`,
				makeStore: func(s *store.SQLiteStore) readbackErrStore {
					return readbackErrStore{SQLiteStore: s, listReplacementsErr: store.ErrDBContextMismatch}
				},
				wantStatus: http.StatusForbidden, wantCode: "db_context_rejected",
			},
			{
				name:   "POST replacements readback generic store error",
				method: http.MethodPost, path: "/v1/replacements",
				body: `{"language":"en","replacements":[{"kind":"substitution","stage":"post_stt","match":{"type":"phrase","pattern":"a"},"output":{"text":"Alpha"},"enabled":true}]}`,
				makeStore: func(s *store.SQLiteStore) readbackErrStore {
					return readbackErrStore{SQLiteStore: s, listReplacementsErr: errors.New("read failed")}
				},
				wantStatus: http.StatusInternalServerError, wantCode: "replacements_read_failed",
			},
			{
				name:   "GET pack lexicons DB context error",
				method: http.MethodGet, path: "/v1/customization/pack",
				makeStore: func(s *store.SQLiteStore) readbackErrStore {
					return readbackErrStore{SQLiteStore: s, listLexiconsErr: store.ErrDBContextRejected}
				},
				wantStatus: http.StatusForbidden, wantCode: "db_context_rejected",
			},
			{
				name:   "GET pack rulesets DB context error",
				method: http.MethodGet, path: "/v1/customization/pack",
				makeStore: func(s *store.SQLiteStore) readbackErrStore {
					return readbackErrStore{SQLiteStore: s, listRulesetsErr: store.ErrMissingDBContext}
				},
				wantStatus: http.StatusServiceUnavailable, wantCode: "db_context_required",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				st := tc.makeStore(newTestSQLiteStore(t))
				mux := http.NewServeMux()
				customization.New(st).Mount(mux)
				vocabulary.New(st).Mount(mux)
				req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
				req = req.WithContext(middleware.InjectIdentityForTest(req.Context(), aliceAdmin))
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				if rec.Code != tc.wantStatus || !strings.Contains(rec.Body.String(), tc.wantCode) {
					t.Fatalf("%s %s status=%d body=%s, want status=%d code=%s", tc.method, tc.path, rec.Code, rec.Body.String(), tc.wantStatus, tc.wantCode)
				}
			})
		}
	})

	t.Run("db context errors map to 503 and 403 on vocabulary and customization", func(t *testing.T) {
		rawStore := newTestSQLiteStore(t)
		for _, tc := range []struct {
			err        error
			wantStatus int
		}{
			{store.ErrMissingDBContext, http.StatusServiceUnavailable},
			{store.ErrDBContextRejected, http.StatusForbidden},
			{store.ErrDBContextMismatch, http.StatusForbidden},
		} {
			errStore := dbContextErrStore{SQLiteStore: rawStore, err: tc.err}
			mux := http.NewServeMux()
			customization.New(errStore).Mount(mux)
			vocabulary.New(errStore).Mount(mux)
			id := middleware.Identity{UserID: "auth0|alice", OrgID: "org_acme", Role: "admin", Source: "edge_hmac"}
			for _, path := range []string{"/v1/words", "/v1/vocabulary/dictionary"} {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req = req.WithContext(middleware.InjectIdentityForTest(req.Context(), id))
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				if rec.Code != tc.wantStatus {
					t.Fatalf("GET %s err=%v status=%d, want %d", path, tc.err, rec.Code, tc.wantStatus)
				}
			}
		}
	})
}

func TestAssistCustomizationScopesOrgUserAndUsageCounting(t *testing.T) {
	rawStore := newTestSQLiteStore(t)
	hostedStore := hostedRuntimeSQLiteStore{SQLiteStore: rawStore}

	// Seed unkeyed app catalog, org_acme scope, Alice's user+org_acme scope, and legacy install:local.
	appCtx := speechstorage.WithScope(context.Background(), speechstorage.Scope{
		InstallID: speechstorage.LocalInstallID,
		Labels:    map[string]string{"customization_scope": "app", "customization_key": "default"},
	})
	if err := rawStore.ReplaceWords(appCtx, "en", []speechcustomize.Word{{Term: "CatalogTerm", SoundsLike: []string{"catalog alias"}, Enabled: true}}); err != nil {
		t.Fatalf("seed app catalog word: %v", err)
	}
	if err := rawStore.ReplaceReplacements(appCtx, "en", []speechcustomize.Replacement{{
		Kind:     speechcustomize.KindSubstitution,
		Language: "en",
		Modes:    []speechcustomize.Mode{speechcustomize.ModeAssist},
		Stage:    speechcustomize.StagePostSTT,
		Match:    speechcustomize.Match{Type: speechcustomize.MatchSpokenAlias, Pattern: "catalog alias", WordBoundary: true},
		Output:   speechcustomize.ReplacementOutput{Text: "CatalogTerm"},
		Enabled:  true,
	}}); err != nil {
		t.Fatalf("seed app catalog replacement: %v", err)
	}

	orgCtx := speechstorage.WithScope(context.Background(), speechstorage.Scope{InstallID: speechstorage.LocalInstallID, TenantID: "org_acme"})
	if err := rawStore.ReplaceWords(orgCtx, "en", []speechcustomize.Word{{Term: "OrgTerm", SoundsLike: []string{"org alias"}, Enabled: true}}); err != nil {
		t.Fatalf("seed org word: %v", err)
	}
	if err := rawStore.ReplaceReplacements(orgCtx, "en", []speechcustomize.Replacement{{
		Kind:     speechcustomize.KindSubstitution,
		Language: "en",
		Modes:    []speechcustomize.Mode{speechcustomize.ModeAssist},
		Stage:    speechcustomize.StagePostSTT,
		Match:    speechcustomize.Match{Type: speechcustomize.MatchSpokenAlias, Pattern: "org alias", WordBoundary: true},
		Output:   speechcustomize.ReplacementOutput{Text: "OrgTerm"},
		Enabled:  true,
	}}); err != nil {
		t.Fatalf("seed org replacement: %v", err)
	}

	aliceCtx := speechstorage.WithScope(context.Background(), speechstorage.Scope{InstallID: speechstorage.LocalInstallID, TenantID: "org_acme", UserID: "auth0|alice"})
	if err := rawStore.ReplaceUserDictionaryEntries(aliceCtx, "en", []store.UserDictionaryEntry{{Spoken: "alice alias", Canonical: "AliceTerm", Language: "en", Enabled: true}}); err != nil {
		t.Fatalf("seed alice dictionary: %v", err)
	}

	// Legacy install:local phrase that must NEVER leak into hosted Assist hints/replacements.
	if err := rawStore.ReplaceUserDictionaryEntries(context.Background(), "en", []store.UserDictionaryEntry{{Spoken: "legacy alias", Canonical: "LegacyInstallPhrase", Language: "en", Enabled: true}}); err != nil {
		t.Fatalf("seed install:local dictionary: %v", err)
	}

	proc := &stubAssistProcessor{}
	handler, err := assist.New(assist.Options{
		Processor:         proc,
		DefaultLocale:     "en",
		Store:             hostedStore,
		ActiveTemplateIDs: nil,
	})
	if err != nil {
		t.Fatalf("assist.New: %v", err)
	}

	// Alice reads catalog + org_acme + own-user layers, NEVER legacy install:local.
	aliceID := middleware.Identity{UserID: "auth0|alice", OrgID: "org_acme", Source: "edge_hmac"}
	req := httptest.NewRequest(http.MethodPost, "/v1/assist/process", bytes.NewBufferString(`{"text":"check catalog alias, org alias, alice alias, and legacy alias","locale":"en"}`))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(middleware.InjectIdentityForTest(req.Context(), aliceID))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/assist/process status=%d body=%s", rec.Code, rec.Body.String())
	}
	wantAlice := "check CatalogTerm, OrgTerm, AliceTerm, and legacy alias"
	if proc.lastReq.Text != wantAlice {
		t.Fatalf("alice assist transcript = %q, want %q", proc.lastReq.Text, wantAlice)
	}
	if strings.Contains(proc.lastReq.Context, "LegacyInstallPhrase") {
		t.Fatalf("alice assist context leaked legacy install:local hint: %q", proc.lastReq.Context)
	}

	// Under 045, usage increments ONLY on Alice's own user scope; shared org, catalog, and install:local stay 0.
	aliceWords, err := rawStore.ListWords(aliceCtx, store.CustomizationListOpts{Language: "en"})
	if err != nil || len(aliceWords) != 1 || aliceWords[0].Term != "AliceTerm" || aliceWords[0].UsageCount < 1 {
		t.Fatalf("alice word usage not incremented: words=%+v err=%v", aliceWords, err)
	}
	aliceReplacements, err := rawStore.ListReplacements(aliceCtx, store.CustomizationListOpts{Language: "en"})
	if err != nil || len(aliceReplacements) != 1 || aliceReplacements[0].UsageCount < 1 {
		t.Fatalf("alice replacement usage not incremented: replacements=%+v err=%v", aliceReplacements, err)
	}
	orgWords, err := rawStore.ListWords(orgCtx, store.CustomizationListOpts{Language: "en"})
	if err != nil || len(orgWords) != 1 || orgWords[0].UsageCount != 0 {
		t.Fatalf("hosted user must not increment org word usage (045), got words=%+v err=%v", orgWords, err)
	}
	orgReplacements, err := rawStore.ListReplacements(orgCtx, store.CustomizationListOpts{Language: "en"})
	if err != nil || len(orgReplacements) != 1 || orgReplacements[0].UsageCount != 0 {
		t.Fatalf("hosted user must not increment org replacement usage (045), got replacements=%+v err=%v", orgReplacements, err)
	}
	appWords, err := rawStore.ListWords(appCtx, store.CustomizationListOpts{Language: "en"})
	if err != nil || len(appWords) != 1 || appWords[0].UsageCount != 0 {
		t.Fatalf("hosted user must not increment catalog word usage (045), got words=%+v err=%v", appWords, err)
	}
	localWords, err := rawStore.ListWords(context.Background(), store.CustomizationListOpts{Language: "en"})
	if err != nil || len(localWords) != 1 || localWords[0].UsageCount != 0 {
		t.Fatalf("install:local word usage must stay 0 for hosted user, got words=%+v err=%v", localWords, err)
	}

	// Hosted service principals (bearer and signed edge role=service) must not resolve legacy install:local,
	// org_acme, catalog, or Alice's terms and must not increment any usage.
	for _, svcID := range []middleware.Identity{
		{UserID: "service", OrgID: "default", Source: "bearer"},
		{UserID: "auth0|svc-caller", OrgID: "org_acme", Role: "service", Source: "edge_hmac"},
	} {
		svcReq := httptest.NewRequest(http.MethodPost, "/v1/assist/process", bytes.NewBufferString(`{"text":"check catalog alias, org alias, alice alias, and legacy alias","locale":"en"}`))
		svcReq.Header.Set("Content-Type", "application/json")
		svcReq = svcReq.WithContext(middleware.InjectIdentityForTest(svcReq.Context(), svcID))
		svcRec := httptest.NewRecorder()
		handler.ServeHTTP(svcRec, svcReq)
		if svcRec.Code != http.StatusOK {
			t.Fatalf("hosted service assist (%+v) status=%d body=%s", svcID, svcRec.Code, svcRec.Body.String())
		}
		wantUnchanged := "check catalog alias, org alias, alice alias, and legacy alias"
		if proc.lastReq.Text != wantUnchanged {
			t.Fatalf("hosted service caller (%+v) resolved stored replacements: got %q, want %q", svcID, proc.lastReq.Text, wantUnchanged)
		}
	}
	localWordsAfter, err := rawStore.ListWords(context.Background(), store.CustomizationListOpts{Language: "en"})
	if err != nil || len(localWordsAfter) != 1 || localWordsAfter[0].UsageCount != 0 {
		t.Fatalf("hosted service callers must not increment install:local usage, got words=%+v err=%v", localWordsAfter, err)
	}

	// Bob in org_beta gets unkeyed catalog only; must not see org_acme, Alice, or legacy install:local.
	bobID := middleware.Identity{UserID: "auth0|bob", OrgID: "org_beta", Source: "edge_hmac"}
	bobReq := httptest.NewRequest(http.MethodPost, "/v1/assist/process", bytes.NewBufferString(`{"text":"check catalog alias, org alias, alice alias, and legacy alias","locale":"en"}`))
	bobReq.Header.Set("Content-Type", "application/json")
	bobReq = bobReq.WithContext(middleware.InjectIdentityForTest(bobReq.Context(), bobID))
	bobRec := httptest.NewRecorder()
	handler.ServeHTTP(bobRec, bobReq)
	if bobRec.Code != http.StatusOK {
		t.Fatalf("Bob assist status=%d body=%s", bobRec.Code, bobRec.Body.String())
	}
	wantBob := "check CatalogTerm, org alias, alice alias, and legacy alias"
	if proc.lastReq.Text != wantBob {
		t.Fatalf("Bob assist transcript = %q, want %q", proc.lastReq.Text, wantBob)
	}

	// Local/standalone (non-hosted) Assist still reads install:local and increments local usage.
	localProc := &stubAssistProcessor{}
	localHandler, err := assist.New(assist.Options{
		Processor:         localProc,
		DefaultLocale:     "en",
		Store:             rawStore,
		ActiveTemplateIDs: nil,
	})
	if err != nil {
		t.Fatalf("local assist.New: %v", err)
	}
	localReq := httptest.NewRequest(http.MethodPost, "/v1/assist/process", bytes.NewBufferString(`{"text":"check legacy alias","locale":"en"}`))
	localReq.Header.Set("Content-Type", "application/json")
	localReq = localReq.WithContext(middleware.InjectIdentityForTest(localReq.Context(), middleware.Identity{UserID: "anonymous", OrgID: "public", Source: "none"}))
	localRec := httptest.NewRecorder()
	localHandler.ServeHTTP(localRec, localReq)
	if localRec.Code != http.StatusOK || localProc.lastReq.Text != "check LegacyInstallPhrase" {
		t.Fatalf("local assist status=%d text=%q, want LegacyInstallPhrase", localRec.Code, localProc.lastReq.Text)
	}
	localWordsFinal, err := rawStore.ListWords(context.Background(), store.CustomizationListOpts{Language: "en"})
	if err != nil || len(localWordsFinal) != 1 || localWordsFinal[0].UsageCount < 1 {
		t.Fatalf("local assist did not increment install:local usage: words=%+v err=%v", localWordsFinal, err)
	}
}
