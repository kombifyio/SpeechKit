//go:build linux

package middleware

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/SpeechKit/app/internal/store"
)

const envelopeTestSecret = "edge-envelope-secret"

func TestAnonymousEdgeCannotEnterAccountRoutes(t *testing.T) {
	for _, path := range []string{"/api/v1/settings", "/api/v1/voiceagent/sessions", "/api/v1/anonymous/voiceagent/sessions/any/renew", "/api/v1/personas"} {
		t.Run(path, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, path, nil)
			if err := SignEdgeEnvelope(r, EdgeKey{ID: "primary", Secret: envelopeTestSecret}, Identity{UserID: "anonymous:voice:synthetic", OrgID: "default", Role: "anonymous", Plan: "anonymous"}, time.Now()); err != nil {
				t.Fatal(err)
			}
			h := envelopeAuth(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
			if got := serve(h, r); got != http.StatusUnauthorized {
				t.Fatalf("anonymous identity entered private route: %d", got)
			}
		})
	}
}

func TestAnonymousRouteRequiresScopedEdgeIdentity(t *testing.T) {
	for _, id := range []Identity{
		{UserID: "anonymous:voice:synthetic", OrgID: "default", Role: "anonymous", Plan: "anonymous"},
		{UserID: "user-42", OrgID: "org-1", Role: "admin", Plan: "pro"},
		{UserID: "anonymous:voice:synthetic", OrgID: "default", Role: "admin", Plan: "anonymous"},
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/anonymous/voiceagent/sessions", nil)
		if err := SignEdgeEnvelope(r, EdgeKey{ID: "primary", Secret: envelopeTestSecret}, id, time.Now()); err != nil {
			t.Fatal(err)
		}
		h := envelopeAuth(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
		want := http.StatusUnauthorized
		if IsAnonymousEdge(Identity{UserID: id.UserID, OrgID: id.OrgID, Role: id.Role, Plan: id.Plan, Source: "edge_hmac"}) {
			want = http.StatusOK
		}
		if got := serve(h, r); got != want {
			t.Fatalf("anonymous admission got %d want %d", got, want)
		}
	}
}

func envelopeAuth(t *testing.T, next http.Handler) http.Handler {
	t.Helper()
	return Auth(AuthOptions{
		Mode: "edge_hmac", EdgeReplay: LocalEdgeReplay(),
		EdgeSecretProvider: func() string { return envelopeTestSecret },
		EdgeKeysProvider:   func() []EdgeKey { return []EdgeKey{{ID: "primary", Secret: envelopeTestSecret}} },
	})(next)
}

func signedEnvelopeRequest(t *testing.T, method, target string, key EdgeKey) *http.Request {
	t.Helper()
	r := httptest.NewRequest(method, target, nil)
	if err := SignEdgeEnvelope(r, key, Identity{UserID: "user-42", OrgID: "org-1", Plan: "pro", Role: "admin"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	return r
}

func serve(h http.Handler, r *http.Request) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Code
}

func TestEdgeEnvelopeAcceptedWithVoiceBudgetOverlay(t *testing.T) {
	var got Identity
	var budget VoiceBudget
	h := envelopeAuth(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = IdentityFromContext(r.Context())
		budget = VoiceBudgetFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))
	r := signedEnvelopeRequest(t, http.MethodPost, "/api/v1/voiceagent/sessions?mode=live", EdgeKey{ID: "primary", Secret: envelopeTestSecret})
	expiry := strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)
	mac := hmac.New(sha256.New, []byte(envelopeTestSecret))
	_, _ = mac.Write([]byte(strings.Join([]string{"speechkit.voice_budget.v1", "user-42", "org-1", "reservation-1", expiry}, "\n")))
	r.Header.Set(VoiceBudgetReservationHeader, "reservation-1")
	r.Header.Set(VoiceBudgetExpiresAtHeader, expiry)
	r.Header.Set(VoiceBudgetHMACHeader, hex.EncodeToString(mac.Sum(nil)))

	if code := serve(h, r); code != http.StatusOK {
		t.Fatalf("valid envelope rejected: %d", code)
	}
	if got.UserID != "user-42" || got.OrgID != "org-1" || got.Plan != "pro" || got.Role != "admin" {
		t.Fatalf("identity not taken from the envelope: %+v", got)
	}
	if budget.ReservationID != "reservation-1" {
		t.Fatalf("voice budget overlay not applied: %+v", budget)
	}
}

// A prepared (deferred) admission is signed under its own version: the edge
// cannot be made to hold minutes it never reserved, and an immediate admission
// cannot be replayed as a prepared one (or the reverse).
func TestEdgeEnvelopeDeferredVoiceBudgetActivation(t *testing.T) {
	receipt := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	expiry := strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)
	sign := func(version string, id Identity, extra ...string) string {
		mac := hmac.New(sha256.New, []byte(envelopeTestSecret))
		_, _ = mac.Write([]byte(strings.Join(append([]string{version, id.UserID, id.OrgID, "reservation-1", expiry}, extra...), "\n")))
		return hex.EncodeToString(mac.Sum(nil))
	}
	for _, tc := range []struct {
		name   string
		mutate func(*http.Request, Identity)
		want   int
		isDef  bool
	}{
		{name: "v3 accepted", want: http.StatusOK, isDef: true},
		{name: "immediate v2 admission replayed as prepared", mutate: func(r *http.Request, id Identity) {
			r.Header.Set(VoiceBudgetHMACHeader, sign("speechkit.voice_budget.v2", id, receipt))
		}},
		{name: "activation marker stripped", mutate: func(r *http.Request, _ Identity) { r.Header.Del(VoiceBudgetActivationHeader) }},
		{name: "unknown activation mode", mutate: func(r *http.Request, id Identity) {
			r.Header.Set(VoiceBudgetActivationHeader, "immediate")
			r.Header.Set(VoiceBudgetHMACHeader, sign("speechkit.voice_budget.v3", id, receipt, "immediate"))
		}},
		{name: "duplicate activation marker", mutate: func(r *http.Request, _ Identity) { r.Header.Add(VoiceBudgetActivationHeader, "deferred") }},
		{name: "prepared admission without receipt", mutate: func(r *http.Request, id Identity) {
			r.Header.Del(VoiceBudgetReceiptHeader)
			r.Header.Set(VoiceBudgetHMACHeader, sign("speechkit.voice_budget.v3", id, "deferred"))
		}},
		{name: "marker alone is not an admission", mutate: func(r *http.Request, _ Identity) {
			r.Header.Del(VoiceBudgetReservationHeader)
			r.Header.Del(VoiceBudgetExpiresAtHeader)
			r.Header.Del(VoiceBudgetReceiptHeader)
			r.Header.Del(VoiceBudgetHMACHeader)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := Identity{UserID: "auth0:actor", OrgID: "default", Plan: "pro", Role: "admin"}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/voiceagent/sessions", nil)
			r.Header.Set(VoiceBudgetReservationHeader, "reservation-1")
			r.Header.Set(VoiceBudgetExpiresAtHeader, expiry)
			r.Header.Set(VoiceBudgetReceiptHeader, receipt)
			r.Header.Set(VoiceBudgetActivationHeader, "deferred")
			r.Header.Set(VoiceBudgetHMACHeader, sign("speechkit.voice_budget.v3", id, receipt, "deferred"))
			if tc.mutate != nil {
				tc.mutate(r, id)
			}
			if err := SignEdgeEnvelope(r, EdgeKey{ID: "primary", Secret: envelopeTestSecret}, id, time.Now()); err != nil {
				t.Fatal(err)
			}
			var budget VoiceBudget
			h := envelopeAuth(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				budget = VoiceBudgetFromContext(r.Context())
				w.WriteHeader(http.StatusOK)
			}))
			want := tc.want
			if want == 0 {
				want = http.StatusUnauthorized
			}
			if got := serve(h, r); got != want {
				t.Fatalf("status = %d, want %d", got, want)
			}
			if tc.isDef && (!budget.Deferred || budget.ReceiptToken != receipt || budget.ReservationID != "reservation-1") {
				t.Fatalf("prepared admission was not retained as deferred: %+v", budget)
			}
		})
	}
}

func TestEdgeEnvelopeVoiceBudgetReceiptBinding(t *testing.T) {
	receipt := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	expiry := strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)
	for _, tc := range []struct {
		name        string
		mutate      func(*http.Request, *Identity)
		signReceipt bool
		want        int
	}{
		{name: "v2 accepted", want: http.StatusOK},
		{name: "AI credit receipt accepted", signReceipt: true, want: http.StatusOK, mutate: func(r *http.Request, _ *Identity) { r.Header.Set(VoiceBudgetReceiptHeader, "vc1."+receipt) }},
		{name: "AI receipt prefix tampered", mutate: func(r *http.Request, _ *Identity) { r.Header.Set(VoiceBudgetReceiptHeader, "vc1."+receipt) }},
		{name: "tampered receipt", mutate: func(r *http.Request, _ *Identity) {
			r.Header.Set(VoiceBudgetReceiptHeader, "B"+receipt[1:])
		}},
		{name: "stripped receipt", mutate: func(r *http.Request, _ *Identity) { r.Header.Del(VoiceBudgetReceiptHeader) }},
		{name: "duplicate receipt", mutate: func(r *http.Request, _ *Identity) { r.Header.Add(VoiceBudgetReceiptHeader, receipt) }},
		{name: "empty receipt", signReceipt: true, mutate: func(r *http.Request, _ *Identity) { r.Header.Set(VoiceBudgetReceiptHeader, "") }},
		{name: "noncanonical trailing bits", signReceipt: true, mutate: func(r *http.Request, _ *Identity) {
			r.Header.Set(VoiceBudgetReceiptHeader, receipt[:42]+"B")
		}},
		{name: "padded receipt", signReceipt: true, mutate: func(r *http.Request, _ *Identity) { r.Header.Set(VoiceBudgetReceiptHeader, receipt+"=") }},
		{name: "whitespace receipt", signReceipt: true, mutate: func(r *http.Request, _ *Identity) { r.Header.Set(VoiceBudgetReceiptHeader, " "+receipt) }},
		{name: "short receipt", signReceipt: true, mutate: func(r *http.Request, _ *Identity) { r.Header.Set(VoiceBudgetReceiptHeader, receipt[:42]) }},
		{name: "actor binding", mutate: func(_ *http.Request, id *Identity) { id.UserID = "auth0:other-actor" }},
		{name: "org binding", mutate: func(_ *http.Request, id *Identity) { id.OrgID = "other-org" }},
		{name: "reservation binding", mutate: func(r *http.Request, _ *Identity) { r.Header.Set(VoiceBudgetReservationHeader, "other-reservation") }},
		{name: "expiry binding", mutate: func(r *http.Request, _ *Identity) {
			r.Header.Set(VoiceBudgetExpiresAtHeader, strconv.FormatInt(time.Now().Add(2*time.Minute).Unix(), 10))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := Identity{UserID: "auth0:actor", OrgID: "default", Plan: "pro", Role: "admin"}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/voiceagent/sessions", nil)
			mac := hmac.New(sha256.New, []byte(envelopeTestSecret))
			_, _ = mac.Write([]byte(strings.Join([]string{"speechkit.voice_budget.v2", id.UserID, id.OrgID, "reservation-1", expiry, receipt}, "\n")))
			r.Header.Set(VoiceBudgetReservationHeader, "reservation-1")
			r.Header.Set(VoiceBudgetExpiresAtHeader, expiry)
			r.Header.Set(VoiceBudgetReceiptHeader, receipt)
			r.Header.Set(VoiceBudgetHMACHeader, hex.EncodeToString(mac.Sum(nil)))
			if tc.mutate != nil {
				tc.mutate(r, &id)
			}
			if tc.signReceipt {
				// A valid HMAC over malformed receipt text must still fail the
				// canonical capability check, not merely the signature check.
				mac.Reset()
				_, _ = mac.Write([]byte(strings.Join([]string{"speechkit.voice_budget.v2", id.UserID, id.OrgID, "reservation-1", expiry, r.Header.Get(VoiceBudgetReceiptHeader)}, "\n")))
				r.Header.Set(VoiceBudgetHMACHeader, hex.EncodeToString(mac.Sum(nil)))
			}
			// Re-sign the outer envelope so failures discriminate budget binding
			// from the independent caller/request authentication.
			if err := SignEdgeEnvelope(r, EdgeKey{ID: "primary", Secret: envelopeTestSecret}, id, time.Now()); err != nil {
				t.Fatal(err)
			}
			called := false
			h := envelopeAuth(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				budget := VoiceBudgetFromContext(r.Context())
				if budget.ReceiptToken != r.Header.Get(VoiceBudgetReceiptHeader) || budget.ReservationID != "reservation-1" || strconv.FormatInt(budget.ExpiresAt, 10) != expiry {
					t.Error("verified reservation capability was not retained")
				}
				public, err := json.Marshal(budget)
				if err != nil || strings.Contains(string(public), receipt) || strings.Contains(string(public), "ReceiptToken") {
					t.Error("reservation capability escaped into public budget JSON")
				}
				w.WriteHeader(http.StatusOK)
			}))
			want := tc.want
			if want == 0 {
				want = http.StatusUnauthorized
			}
			if code := serve(h, r); code != want {
				t.Fatalf("budget authentication = %d, want %d", code, want)
			}
			if called != (want == http.StatusOK) {
				t.Fatal("denied budget reached the protected handler")
			}
		})
	}
}

func TestEdgeEnvelopeRequiresReplayGuard(t *testing.T) {
	key := EdgeKey{ID: "primary", Secret: envelopeTestSecret}
	r := signedEnvelopeRequest(t, http.MethodGet, "/api/v1/settings", key)
	if _, ok := verifyEdgeEnvelope(r, []EdgeKey{key}, nil, time.Now()); ok {
		t.Fatal("missing replay store admitted an edge request")
	}
}

func TestEdgeEnvelopeReplayRejected(t *testing.T) {
	h := envelopeAuth(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	first := signedEnvelopeRequest(t, http.MethodGet, "/api/v1/settings", EdgeKey{ID: "primary", Secret: envelopeTestSecret})
	replay := httptest.NewRequest(http.MethodGet, "/api/v1/settings", nil)
	replay.Header = first.Header.Clone()

	if code := serve(h, first); code != http.StatusOK {
		t.Fatalf("first use rejected: %d", code)
	}
	if code := serve(h, replay); code != http.StatusUnauthorized {
		t.Fatalf("replayed envelope must be rejected; got %d", code)
	}
}

func TestEdgeEnvelopeWrongRequestBindingRejected(t *testing.T) {
	h := envelopeAuth(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	signed := signedEnvelopeRequest(t, http.MethodGet, "/api/v1/settings", EdgeKey{ID: "primary", Secret: envelopeTestSecret})
	// Same envelope presented for another path.
	moved := httptest.NewRequest(http.MethodGet, "/api/v1/deployment/status", nil)
	moved.Header = signed.Header.Clone()

	if code := serve(h, moved); code != http.StatusUnauthorized {
		t.Fatalf("envelope bound to /api/v1/settings accepted for another path; got %d", code)
	}

	// Same envelope presented with another body: refused, and the nonce stays
	// usable for the genuine request, whose handler reads every byte.
	const body = `{"text":"first"}`
	key := EdgeKey{ID: "primary", Secret: envelopeTestSecret}
	digest := sha256.Sum256([]byte(body))
	var read string
	h = envelopeAuth(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		read = string(raw)
	}))
	bound := signedEnvelopeRequest(t, http.MethodPost, "/api/v1/settings", key)
	nonce := bound.Header.Get(EdgeAuthNonceHeader) + ".b1." + base64.RawURLEncoding.EncodeToString(digest[:])
	bound.Header.Set(EdgeAuthNonceHeader, nonce)
	bound.Header.Set(EdgeAuthSignatureHeader, "v2="+signEdgePayload(key.Secret, edgeEnvelopePayload(key.ID, http.MethodPost, "/api/v1/settings", "user-42", "org-1", "pro", "admin", "", bound.Header.Get(EdgeAuthTimestampHeader), nonce)))
	for _, tc := range []struct {
		body string
		want int
	}{{body + " ", http.StatusUnauthorized}, {"", http.StatusUnauthorized}, {body, http.StatusOK}} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/settings", strings.NewReader(tc.body))
		r.Header = bound.Header.Clone()
		if code := serve(h, r); code != tc.want {
			t.Fatalf("body %q: status %d, want %d", tc.body, code, tc.want)
		}
	}
	if read != body {
		t.Fatalf("handler read %q, want the complete body", read)
	}
}

func TestEdgeEnvelopeUnknownKeyIDRejected(t *testing.T) {
	h := envelopeAuth(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	r := signedEnvelopeRequest(t, http.MethodGet, "/api/v1/settings", EdgeKey{ID: "retired", Secret: envelopeTestSecret})

	if code := serve(h, r); code != http.StatusUnauthorized {
		t.Fatalf("envelope under an unknown key id accepted; got %d", code)
	}
}

// TestLegacyEdgeHMACRejected: the retired replayable X-Edge-Auth-Hmac
// identity signature no longer authenticates, even when correctly signed.
func TestLegacyEdgeHMACRejected(t *testing.T) {
	h := envelopeAuth(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(envelopeTestSecret))
	mac.Write([]byte(strings.Join([]string{"user-42", "org-1", "pro", "admin", ts}, "\n")))
	r := httptest.NewRequest(http.MethodGet, "/v1/any", nil)
	r.Header.Set("X-Edge-User-Id", "user-42")
	r.Header.Set("X-Edge-Org-Id", "org-1")
	r.Header.Set("X-Edge-Plan", "pro")
	r.Header.Set("X-Edge-Role", "admin")
	r.Header.Set("X-Edge-Auth-Ts", ts)
	r.Header.Set("X-Edge-Auth-Hmac", hex.EncodeToString(mac.Sum(nil)))

	if code := serve(h, r); code != http.StatusUnauthorized {
		t.Fatalf("legacy HMAC accepted; got %d", code)
	}
}

// The v3 envelope binds the edge-resolved device; SpeechKit counts sessions per
// device on it (D-2026-10-26-14), so only a signed device may reach Identity.
func TestEdgeEnvelopeV3DeviceBinding(t *testing.T) {
	key := EdgeKey{ID: "primary", Secret: envelopeTestSecret}
	device := "dev_" + strings.Repeat("A", 43)
	for _, tc := range []struct {
		name       string
		device     string
		mutate     func(*http.Request)
		want       int
		wantDevice string
	}{
		{name: "v3 device accepted", device: device, want: http.StatusOK, wantDevice: device},
		{name: "client bucket accepted", device: "client:abc123", want: http.StatusOK, wantDevice: "client:abc123"},
		{name: "v3 device swapped", device: device, mutate: func(r *http.Request) { r.Header.Set(EdgeDeviceIDHeader, "dev_"+strings.Repeat("B", 43)) }, want: http.StatusUnauthorized},
		{name: "v3 device stripped", device: device, mutate: func(r *http.Request) { r.Header.Del(EdgeDeviceIDHeader) }, want: http.StatusUnauthorized},
		{name: "v3 downgraded to v2", device: device, mutate: func(r *http.Request) {
			r.Header.Set(EdgeAuthSignatureHeader, "v2="+strings.TrimPrefix(r.Header.Get(EdgeAuthSignatureHeader), "v3="))
		}, want: http.StatusUnauthorized},
		{name: "unsigned device beside v2 ignored", mutate: func(r *http.Request) { r.Header.Set(EdgeDeviceIDHeader, device) }, want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got Identity
			h := envelopeAuth(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = IdentityFromContext(r.Context())
				w.WriteHeader(http.StatusOK)
			}))
			r := httptest.NewRequest(http.MethodPost, "/api/v1/voiceagent/sessions", nil)
			if err := SignEdgeEnvelope(r, key, Identity{UserID: "user-42", OrgID: "org-1", Plan: "pro", DeviceID: tc.device}, time.Now()); err != nil {
				t.Fatal(err)
			}
			if tc.mutate != nil {
				tc.mutate(r)
			}
			if code := serve(h, r); code != tc.want {
				t.Fatalf("status %d, want %d", code, tc.want)
			}
			if tc.want == http.StatusOK && got.DeviceID != tc.wantDevice {
				t.Fatalf("device %q, want %q", got.DeviceID, tc.wantDevice)
			}
		})
	}
	if err := SignEdgeEnvelope(httptest.NewRequest(http.MethodPost, "/x", nil), key, Identity{UserID: "u", OrgID: "o", DeviceID: "dev with space"}, time.Now()); err == nil {
		t.Fatal("a device id with whitespace was signed")
	}
}

// Fixed vector shared with the fronting edge signer, so both implementations
// build the same v3 payload.
func TestEdgeEnvelopeV3PayloadVector(t *testing.T) {
	payload := edgeEnvelopePayload("primary", "post", "/api/v1/voiceagent/sessions", "auth0|user-42", "org-1", "pro", "", "dev_"+strings.Repeat("A", 43), "1767225600", "nonce-1")
	if got := signEdgePayload("speechkit-edge-v3-vector-secret", payload); got != "mGH2JLj00hb7yfKbEJVvJ6V_vMrsRnC6ehrV5LRlMac" {
		t.Fatalf("v3 vector signature %s", got)
	}
}

func TestVoiceContinuityEnvelopeIsScopedAndIgnoresAuthorityOverlays(t *testing.T) {
	key := EdgeKey{ID: "primary", Secret: envelopeTestSecret}
	now := time.Now()
	for _, tc := range []struct {
		method, path, user, role string
		want                     int
	}{
		{http.MethodPost, "/api/v1/voiceagent/sessions", "auth0|subject", "", http.StatusOK},
		{http.MethodPost, "/api/v1/dictation/stream/sessions", "anonymous:voice:device-key", "anonymous", http.StatusOK},
		{http.MethodGet, "/api/v1/words", "auth0|subject", "", http.StatusUnauthorized},
		{http.MethodGet, "/api/v1/customization/vocabulary", "auth0|subject", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/v1/voiceagent/sessions/record/renew", "auth0|subject", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/v1/voiceagent/home", "auth0|subject", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/v1/audio/transcriptions", "auth0|subject", "", http.StatusOK},
		{http.MethodGet, "/api/v1/words?scope=user&scope_key=other", "auth0|subject", "", http.StatusUnauthorized},
		{http.MethodDelete, "/api/v1/voiceagent/sessions/record", "auth0|subject", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/v1/words", "auth0|subject", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/v1/voiceagent/sessions", "auth0|subject", "admin", http.StatusUnauthorized},
	} {
		t.Run(tc.method+" "+tc.path+" "+tc.role, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			id := Identity{UserID: tc.user, OrgID: "default", Role: tc.role, DeviceID: "dev_continuity"}
			if err := SignEdgeEnvelope(r, key, id, now); err != nil {
				t.Fatal(err)
			}
			payload := strings.Join([]string{"speechkit.edge_auth.v4", key.ID, tc.method, requestSignedPath(r),
				id.UserID, id.OrgID, id.Plan, id.Role, id.DeviceID, r.Header.Get(EdgeAuthTimestampHeader), r.Header.Get(EdgeAuthNonceHeader)}, "\n")
			r.Header.Set(EdgeAuthSignatureHeader, "v4="+signEdgePayload(key.Secret, payload))
			r.Header.Set(VoiceBudgetReservationHeader, "invalid-untrusted-overlay")
			r.Header.Set(EdgeOboSubjectTokenHeader, "untrusted-overlay")
			handler := envelopeAuth(t, http.HandlerFunc(func(w http.ResponseWriter, admitted *http.Request) {
				got := IdentityFromContext(admitted.Context())
				if !got.VoiceInDoubt || got.UserID != id.UserID || got.DeviceID != id.DeviceID ||
					VoiceBudgetFromContext(admitted.Context()).ReservationID != "" || EdgeOboSubjectTokenFromContext(admitted.Context()) != "" {
					t.Fatalf("unexpected continuity context: %+v", got)
				}
				w.WriteHeader(http.StatusOK)
			}))
			if status := serve(handler, r); status != tc.want {
				t.Fatalf("got %d, want %d", status, tc.want)
			}
			if tc.want == http.StatusOK && serve(handler, r) != http.StatusUnauthorized {
				t.Fatal("voice continuity envelope replayed")
			}
		})
	}
}

// Voice-route pin verification (platform-9ph400.1.8): the Gateway-signed
// pin envelope is admitted only for its exact owner, unexpired and with a
// complete execution path; anything forged, spliced or malformed fails.
func signVoiceRoutePin(t *testing.T, secret string, proof voiceRoutePinProof) (string, string) {
	t.Helper()
	raw, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("speechkit-voice-route-pin-v1\n" + encoded))
	return encoded, hex.EncodeToString(mac.Sum(nil))
}

func validVoicePinProof() voiceRoutePinProof {
	return voiceRoutePinProof{
		Version: 1, Kind: "voice-route-pin", Subject: "user-42", OrgID: "org-1",
		ExpiresAt: time.Now().Add(10 * time.Minute).Unix(),
		Pin: VoiceRoutePin{
			Revision: 7, Mode: "default", Language: "de", DeviceClass: "phone",
			Execution: "hosted", ReasoningModel: "gpt-5", ReasoningEffort: "medium",
			Realtime: "realtime.openai.gpt-realtime-2",
			RealtimeRoutes: []VoiceRoutePinRoute{
				{ID: "realtime.openai.gpt-realtime-2", Provider: "openai"},
				{ID: "realtime.assemblyai.voice-agent", Provider: "assemblyai"},
			},
			Fallback:          VoiceRoutePinFallback{ProviderOutage: "next_allowed", Reconnect: "resume_pinned", SubsidyExhausted: "soft_quota_continue"},
			BackgroundBudgets: VoiceRoutePinBudgets{},
			Evidence:          "ready", Qualified: true, Reasons: []string{},
		},
	}
}

func TestVoiceRoutePinVerification(t *testing.T) {
	id := Identity{UserID: "user-42", OrgID: "org-1"}
	requestWithPin := func(encoded, signature string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/voiceagent/sessions", nil)
		if encoded != "" {
			r.Header.Set(VoiceRoutePinHeader, encoded)
		}
		if signature != "" {
			r.Header.Set(VoiceRoutePinHMACHeader, signature)
		}
		return r
	}
	encoded, signature := signVoiceRoutePin(t, envelopeTestSecret, validVoicePinProof())
	pin, present, err := verifiedVoiceRoutePinFromRequest(requestWithPin(encoded, signature), id, envelopeTestSecret)
	if err != nil || !present || pin == nil || pin.Revision != 7 || pin.Realtime != "realtime.openai.gpt-realtime-2" ||
		len(pin.RealtimeRoutes) != 2 || pin.RealtimeRoutes[1].Provider != "assemblyai" {
		t.Fatalf("valid pin refused: present=%v err=%v pin=%+v", present, err, pin)
	}
	if _, present, err := verifiedVoiceRoutePinFromRequest(requestWithPin("", ""), id, envelopeTestSecret); err != nil || present {
		t.Fatalf("absent pin present=%v err=%v, want absent without error", present, err)
	}
	refusals := map[string]func() (string, string){
		"forged signature": func() (string, string) { return encoded, strings.Repeat("0", 64) },
		"wrong secret": func() (string, string) {
			return signVoiceRoutePin(t, "other-secret", validVoicePinProof())
		},
		"half presented": func() (string, string) { return encoded, "" },
		"expired": func() (string, string) {
			proof := validVoicePinProof()
			proof.ExpiresAt = time.Now().Add(-time.Minute).Unix()
			return signVoiceRoutePin(t, envelopeTestSecret, proof)
		},
		"wrong owner": func() (string, string) {
			proof := validVoicePinProof()
			proof.Subject = "user-43"
			return signVoiceRoutePin(t, envelopeTestSecret, proof)
		},
		"primary not route head": func() (string, string) {
			proof := validVoicePinProof()
			proof.Pin.RealtimeRoutes[0].ID = "realtime.xai.grok-voice"
			return signVoiceRoutePin(t, envelopeTestSecret, proof)
		},
		"on-device with hosted legs": func() (string, string) {
			proof := validVoicePinProof()
			proof.Pin.Execution = "on_device"
			return signVoiceRoutePin(t, envelopeTestSecret, proof)
		},
		"incomplete hosted path": func() (string, string) {
			proof := validVoicePinProof()
			proof.Pin.Realtime = ""
			proof.Pin.RealtimeRoutes = nil
			proof.Pin.ASR = "stt.groq.whisper-large-v3-turbo"
			proof.Pin.ASRRoutes = []VoiceRoutePinRoute{{ID: "stt.groq.whisper-large-v3-turbo", Provider: "groq"}}
			return signVoiceRoutePin(t, envelopeTestSecret, proof)
		},
		"providerless route": func() (string, string) {
			proof := validVoicePinProof()
			proof.Pin.RealtimeRoutes[0].Provider = ""
			return signVoiceRoutePin(t, envelopeTestSecret, proof)
		},
		"unknown fallback action": func() (string, string) {
			proof := validVoicePinProof()
			proof.Pin.Fallback.Reconnect = "next_allowed_everywhere"
			return signVoiceRoutePin(t, envelopeTestSecret, proof)
		},
	}
	for name, mutate := range refusals {
		t.Run(name, func(t *testing.T) {
			enc, sig := mutate()
			if _, present, err := verifiedVoiceRoutePinFromRequest(requestWithPin(enc, sig), id, envelopeTestSecret); err == nil || !present {
				t.Fatalf("invalid pin admitted: present=%v err=%v", present, err)
			}
		})
	}
	// A composed ASR+TTS pin and a pure on-device pin are complete shapes.
	for name, mutate := range map[string]func(*voiceRoutePinProof){
		"composed": func(proof *voiceRoutePinProof) {
			proof.Pin.Realtime = ""
			proof.Pin.RealtimeRoutes = nil
			proof.Pin.ASR = "stt.groq.whisper-large-v3-turbo"
			proof.Pin.ASRRoutes = []VoiceRoutePinRoute{{ID: "stt.groq.whisper-large-v3-turbo", Provider: "groq"}}
			proof.Pin.TTS = "tts.openai.gpt-4o-mini-tts"
			proof.Pin.TTSRoutes = []VoiceRoutePinRoute{{ID: "tts.openai.gpt-4o-mini-tts", Provider: "openai"}}
		},
		"on-device": func(proof *voiceRoutePinProof) {
			proof.Pin.Execution = "on_device"
			proof.Pin.Realtime = ""
			proof.Pin.RealtimeRoutes = nil
		},
		"catalog reasoning model": func(proof *voiceRoutePinProof) {
			proof.Pin.ReasoningModel = "cloudflare/@cf/meta/llama-3.1-8b-instruct"
		},
	} {
		t.Run(name, func(t *testing.T) {
			proof := validVoicePinProof()
			mutate(&proof)
			enc, sig := signVoiceRoutePin(t, envelopeTestSecret, proof)
			if _, present, err := verifiedVoiceRoutePinFromRequest(requestWithPin(enc, sig), id, envelopeTestSecret); err != nil || !present {
				t.Fatalf("complete %s pin refused: present=%v err=%v", name, present, err)
			}
		})
	}
}

func TestVoiceContinuityV4InteroperabilityVector(t *testing.T) {
	payload := voiceContinuityPayload("primary", "POST", "/api/v1/voiceagent/sessions?locale=de",
		"auth0|voice-vector", "default", "", "", "dev_vector", "1796889600", "voice-vector-nonce")
	const expected = "zNMqIdrT8o-yGXO77JJsbN1A7qwgZZXe61ve1vqYM_0"
	if actual := signEdgePayload("voice-continuity-vector-secret", payload); actual != expected {
		t.Fatalf("v4 signature differs from the Gateway vector: %q", actual)
	}
}

func TestAuthPropagatesDBContextTokenOnEdgeHMACOnly(t *testing.T) {
	if dbContextHeaderName == "" {
		t.Skip("hosted database context header is disabled in OSS build")
	}
	const bearerToken = "static-bearer-token-0123456789"
	const dbToken = "v1.sk-dbctx-v1.eyJzdWIiOiJ1c3JfMSIsIm9yZyI6Im9yZ18xIiwiYXVkIjpbInNwZWVjaGtpdF9hcHAiXSwiaWF0IjoxODAwMDAwMDAwLCJleHAiOjE4MDAwMDAzMDB9.sig"

	var gotToken string
	var gotMalformed bool
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = store.DBContextTokenFromContext(r.Context())
		gotMalformed = store.DBContextTokenMalformed(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	key := EdgeKey{ID: "primary", Secret: envelopeTestSecret}
	h := envelopeAuth(t, next)

	// 1. Edge-HMAC authenticated request propagates a valid database context header.
	req := signedEnvelopeRequest(t, http.MethodGet, "/api/v1/history", key)
	req.Header.Set(dbContextHeaderName, dbToken)
	gotToken, gotMalformed = "", true
	if code := serve(h, req); code != http.StatusOK {
		t.Fatalf("edge request status = %d, want 200", code)
	}
	if gotToken != dbToken || gotMalformed {
		t.Fatalf("edge DB context token = %q malformed=%v, want %q / false", gotToken, gotMalformed, dbToken)
	}

	// 2. Absent database context header leaves both token empty and malformed false (Phase 1 expand-safe).
	reqAbsent := signedEnvelopeRequest(t, http.MethodGet, "/api/v1/history", key)
	gotToken, gotMalformed = "sentinel", true
	if code := serve(h, reqAbsent); code != http.StatusOK || gotToken != "" || gotMalformed {
		t.Fatalf("absent header: status=%d token=%q malformed=%v, want 200 / empty / false", code, gotToken, gotMalformed)
	}

	// 3. Duplicate database context headers mark malformed so the store always fails closed.
	reqDup := signedEnvelopeRequest(t, http.MethodGet, "/api/v1/history", key)
	reqDup.Header.Add(dbContextHeaderName, dbToken)
	reqDup.Header.Add(dbContextHeaderName, dbToken)
	gotToken, gotMalformed = "sentinel", false
	if code := serve(h, reqDup); code != http.StatusOK || gotToken != "" || !gotMalformed {
		t.Fatalf("duplicate header: status=%d token=%q malformed=%v, want 200 / empty / true", code, gotToken, gotMalformed)
	}

	// 4. Empty present database context header marks malformed.
	reqEmpty := signedEnvelopeRequest(t, http.MethodGet, "/api/v1/history", key)
	reqEmpty.Header.Set(dbContextHeaderName, "   ")
	gotToken, gotMalformed = "sentinel", false
	if code := serve(h, reqEmpty); code != http.StatusOK || gotToken != "" || !gotMalformed {
		t.Fatalf("empty present header: status=%d token=%q malformed=%v, want 200 / empty / true", code, gotToken, gotMalformed)
	}

	// 5. Oversized database context header marks malformed.
	reqBig := signedEnvelopeRequest(t, http.MethodGet, "/api/v1/history", key)
	reqBig.Header.Set(dbContextHeaderName, strings.Repeat("a", maxDBContextTokenBytes+1))
	gotToken, gotMalformed = "sentinel", false
	if code := serve(h, reqBig); code != http.StatusOK || gotToken != "" || !gotMalformed {
		t.Fatalf("oversized header: status=%d token=%q malformed=%v, want 200 / empty / true", code, gotToken, gotMalformed)
	}

	// 6. Bearer-authenticated request does NOT propagate or inspect the database context header.
	hBearer := Auth(AuthOptions{
		Mode:                string(AuthModeBearer),
		BearerTokenProvider: func() string { return bearerToken },
	})(next)
	reqBearer := httptest.NewRequest(http.MethodGet, "/api/v1/history", nil)
	reqBearer.Header.Set("Authorization", "Bearer "+bearerToken)
	reqBearer.Header.Set(dbContextHeaderName, dbToken)
	gotToken, gotMalformed = "sentinel", true
	if code := serve(hBearer, reqBearer); code != http.StatusOK || gotToken != "" || gotMalformed {
		t.Fatalf("bearer request: status=%d token=%q malformed=%v, want 200 / empty / false", code, gotToken, gotMalformed)
	}
}
