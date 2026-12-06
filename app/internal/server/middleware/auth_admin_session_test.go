//go:build linux

package middleware

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestAuth_AdminSessionAcceptsConfiguredPasswordHash(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("correct-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	expires := time.Now().Add(adminSessionTTL)
	cookie := &http.Cookie{
		Name:  adminSessionCookieName,
		Value: signAdminSessionToken(adminSessionClaims{User: "admin", ExpiresAt: expires.Unix(), Nonce: "test"}, string(hash)),
		Path:  "/",
	}
	handler := Auth(AuthOptions{
		Mode:                      "bearer",
		BearerTokenProvider:       func() string { return "api-token" },
		AdminUsernameProvider:     func() string { return "admin" },
		AdminPasswordHashProvider: func() string { return string(hash) },
		TrustedProxyCIDRs:         []string{"203.0.113.0/24"},
	})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := IdentityFromContext(r.Context())
			if id.UserID != "admin" || id.Role != "admin" || id.Source != "admin_session" {
				t.Fatalf("identity = %+v, want admin session identity", id)
			}
			w.WriteHeader(http.StatusOK)
		}),
	)

	req := httptest.NewRequest(http.MethodGet, "/setup", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("admin session should authenticate, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAuth_AdminSessionEndpointIssuesHttpOnlyCookie(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("correct-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	handler := Auth(AuthOptions{
		Mode:                      "bearer",
		BearerTokenProvider:       func() string { return "api-token" },
		AdminUsernameProvider:     func() string { return "admin" },
		AdminPasswordHashProvider: func() string { return string(hash) },
	})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := IdentityFromContext(r.Context())
			if id.Source != "admin_session" {
				t.Fatalf("identity source = %q, want admin_session", id.Source)
			}
			w.WriteHeader(http.StatusOK)
		}),
	)

	loginReq := httptest.NewRequest(http.MethodPost, "/v1/admin/session", nil)
	loginReq.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("admin:correct-password")))
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)

	if loginRec.Code != http.StatusOK {
		t.Fatalf("admin session login got %d body=%s", loginRec.Code, loginRec.Body.String())
	}
	cookies := loginRec.Result().Cookies()
	// S-13: login now issues the session cookie AND a paired CSRF
	// cookie. Identify them by name so test order isn't load-bearing.
	if len(cookies) != 2 {
		t.Fatalf("login cookies = %d, want 2 (session + csrf)", len(cookies))
	}
	var cookie, csrf *http.Cookie
	for _, c := range cookies {
		switch c.Name {
		case adminSessionCookieName:
			cookie = c
		case adminCSRFCookieName:
			csrf = c
		}
	}
	if cookie == nil {
		t.Fatalf("missing %s cookie among %+v", adminSessionCookieName, cookies)
	}
	if csrf == nil {
		t.Fatalf("missing %s cookie among %+v", adminCSRFCookieName, cookies)
	}
	if !cookie.HttpOnly {
		t.Fatal("admin session cookie must be HttpOnly")
	}
	if cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("admin session SameSite = %v, want Lax", cookie.SameSite)
	}
	if csrf.HttpOnly {
		t.Fatal("CSRF cookie must NOT be HttpOnly — JS reads it for the X-CSRF-Token header")
	}
	if csrf.SameSite != http.SameSiteStrictMode {
		t.Fatalf("CSRF cookie SameSite = %v, want Strict", csrf.SameSite)
	}
	if csrf.Value == "" {
		t.Fatal("CSRF cookie value must be non-empty")
	}
	if csrf.Value != csrfTokenFor(cookie.Value) {
		t.Fatalf("CSRF cookie value does not match csrfTokenFor(session)")
	}
	payload, _, ok := strings.Cut(cookie.Value, ".")
	if !ok {
		t.Fatalf("admin session cookie is not signed: %q", cookie.Value)
	}
	decodedPayload, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		t.Fatalf("decode admin session payload: %v", err)
	}
	for _, forbidden := range []string{"correct-password", string(hash), "password"} {
		if strings.Contains(strings.ToLower(string(decodedPayload)), strings.ToLower(forbidden)) {
			t.Fatalf("admin session payload leaks password-derived material: %s", decodedPayload)
		}
	}

	setupReq := httptest.NewRequest(http.MethodGet, "/setup", nil)
	setupReq.AddCookie(cookie)
	setupRec := httptest.NewRecorder()
	handler.ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusOK {
		t.Fatalf("setup with admin session got %d body=%s", setupRec.Code, setupRec.Body.String())
	}
}

func TestAuth_AdminSessionEndpointMarksCookiesSecureBehindHTTPSProxy(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("correct-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	handler := Auth(AuthOptions{
		Mode:                      "bearer",
		BearerTokenProvider:       func() string { return "api-token" },
		AdminUsernameProvider:     func() string { return "admin" },
		AdminPasswordHashProvider: func() string { return string(hash) },
		TrustedProxyCIDRs:         []string{"203.0.113.0/24"},
	})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
	)

	loginReq := httptest.NewRequest(http.MethodPost, "/v1/admin/session", nil)
	loginReq.RemoteAddr = "203.0.113.10:4321"
	loginReq.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("admin:correct-password")))
	loginReq.Header.Set("X-Forwarded-Proto", "https")
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)

	if loginRec.Code != http.StatusOK {
		t.Fatalf("admin session login got %d body=%s", loginRec.Code, loginRec.Body.String())
	}
	for _, cookie := range loginRec.Result().Cookies() {
		if cookie.Name != adminSessionCookieName && cookie.Name != adminCSRFCookieName {
			continue
		}
		if !cookie.Secure {
			t.Fatalf("%s must be Secure behind HTTPS proxy", cookie.Name)
		}
	}
}

func TestAuth_AdminSessionEndpointIgnoresForwardedProtoFromUntrustedRemote(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("correct-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	handler := Auth(AuthOptions{
		Mode:                      "bearer",
		BearerTokenProvider:       func() string { return "api-token" },
		AdminUsernameProvider:     func() string { return "admin" },
		AdminPasswordHashProvider: func() string { return string(hash) },
		TrustedProxyCIDRs:         []string{"203.0.113.0/24"},
	})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
	)

	loginReq := httptest.NewRequest(http.MethodPost, "/v1/admin/session", nil)
	loginReq.RemoteAddr = "198.51.100.10:4321"
	loginReq.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("admin:correct-password")))
	loginReq.Header.Set("X-Forwarded-Proto", "https")
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)

	if loginRec.Code != http.StatusOK {
		t.Fatalf("admin session login got %d body=%s", loginRec.Code, loginRec.Body.String())
	}
	for _, cookie := range loginRec.Result().Cookies() {
		if cookie.Name != adminSessionCookieName && cookie.Name != adminCSRFCookieName {
			continue
		}
		if cookie.Secure {
			t.Fatalf("%s must not trust X-Forwarded-Proto from untrusted remote", cookie.Name)
		}
	}
}

func TestAuth_AdminSessionStateChangeRequiresCSRFHeader(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("correct-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	handler := Auth(AuthOptions{
		Mode:                      "bearer",
		BearerTokenProvider:       func() string { return "api-token" },
		AdminUsernameProvider:     func() string { return "admin" },
		AdminPasswordHashProvider: func() string { return string(hash) },
	})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !EnforceAdminCSRF(w, r) {
				return
			}
			w.WriteHeader(http.StatusOK)
		}),
	)

	loginReq := httptest.NewRequest(http.MethodPost, "/v1/admin/session", nil)
	loginReq.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("admin:correct-password")))
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("admin session login got %d body=%s", loginRec.Code, loginRec.Body.String())
	}
	var sessionCookie, csrfCookie *http.Cookie
	for _, cookie := range loginRec.Result().Cookies() {
		switch cookie.Name {
		case adminSessionCookieName:
			sessionCookie = cookie
		case adminCSRFCookieName:
			csrfCookie = cookie
		}
	}
	if sessionCookie == nil || csrfCookie == nil {
		t.Fatalf("login did not issue session and csrf cookies: %+v", loginRec.Result().Cookies())
	}

	missingHeaderReq := httptest.NewRequest(http.MethodPatch, "/v1/server/settings", nil)
	missingHeaderReq.AddCookie(sessionCookie)
	missingHeaderReq.AddCookie(csrfCookie)
	missingHeaderRec := httptest.NewRecorder()
	handler.ServeHTTP(missingHeaderRec, missingHeaderReq)
	if missingHeaderRec.Code != http.StatusForbidden {
		t.Fatalf("admin session write without CSRF should get 403, got %d", missingHeaderRec.Code)
	}

	allowedReq := httptest.NewRequest(http.MethodPatch, "/v1/server/settings", nil)
	allowedReq.AddCookie(sessionCookie)
	allowedReq.AddCookie(csrfCookie)
	allowedReq.Header.Set(adminCSRFHeaderName, csrfCookie.Value)
	allowedRec := httptest.NewRecorder()
	handler.ServeHTTP(allowedRec, allowedReq)
	if allowedRec.Code != http.StatusOK {
		t.Fatalf("admin session write with CSRF should pass, got %d body=%s", allowedRec.Code, allowedRec.Body.String())
	}
}

func TestAuth_AdminSessionEndpointClearsCookie(t *testing.T) {
	handler := Auth(AuthOptions{Mode: "bearer"})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }),
	)

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/session", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout got %d", rec.Code)
	}
	cookies := rec.Result().Cookies()
	// S-13: logout also clears the paired CSRF cookie.
	if len(cookies) != 2 {
		t.Fatalf("logout cookies = %d, want 2 (cleared session + cleared csrf)", len(cookies))
	}
	seenSession := false
	seenCSRF := false
	for _, c := range cookies {
		if c.MaxAge >= 0 {
			t.Fatalf("logout cookie %q has MaxAge = %d, want negative (cleared)", c.Name, c.MaxAge)
		}
		switch c.Name {
		case adminSessionCookieName:
			seenSession = true
		case adminCSRFCookieName:
			seenCSRF = true
		}
	}
	if !seenSession || !seenCSRF {
		t.Fatalf("logout did not clear both cookies: session=%v csrf=%v (cookies=%+v)", seenSession, seenCSRF, cookies)
	}
}

func adminAuthTestHandler(t *testing.T, next http.HandlerFunc) http.Handler {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("correct-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	return Auth(AuthOptions{
		Mode:                      "bearer",
		BearerTokenProvider:       func() string { return "api-token" },
		AdminUsernameProvider:     func() string { return "admin" },
		AdminPasswordHashProvider: func() string { return string(hash) },
	})(next)
}

func adminBasicHeader() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:correct-password"))
}

func TestAuth_BasicAuthRequestNeverMintsSessionCookie(t *testing.T) {
	handler := adminAuthTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if id := IdentityFromContext(r.Context()); id.Source != "basic" || id.Role != "admin" {
			t.Fatalf("identity = %+v, want basic admin", id)
		}
		w.WriteHeader(http.StatusOK)
	})

	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
		req := httptest.NewRequest(method, "/setup", nil)
		req.Header.Set("Authorization", adminBasicHeader())
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s with Basic got %d body=%s", method, rec.Code, rec.Body.String())
		}
		if cookies := rec.Result().Cookies(); len(cookies) != 0 {
			t.Fatalf("%s with Basic set cookies %+v, want none", method, cookies)
		}
	}
}

func TestAuth_AdminSessionLoginRefusesCrossOriginBrowser(t *testing.T) {
	handler := adminAuthTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	cases := []struct {
		name    string
		headers map[string]string
	}{
		{name: "sec-fetch-site cross-site", headers: map[string]string{"Sec-Fetch-Site": "cross-site"}},
		{name: "sec-fetch-site same-site", headers: map[string]string{"Sec-Fetch-Site": "same-site"}},
		{name: "foreign origin", headers: map[string]string{"Origin": "https://attacker.example"}},
		{name: "null origin", headers: map[string]string{"Origin": "null"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range []string{http.MethodPost, http.MethodDelete} {
				req := httptest.NewRequest(method, "http://speechkit.lan:8080/v1/admin/session", nil)
				req.Header.Set("Authorization", adminBasicHeader())
				for name, value := range tc.headers {
					req.Header.Set(name, value)
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("%s got %d, want 403", method, rec.Code)
				}
				if cookies := rec.Result().Cookies(); len(cookies) != 0 {
					t.Fatalf("%s refused login set cookies %+v", method, cookies)
				}
			}
		})
	}
}

func TestAuth_AdminSessionLoginAcceptsSameOriginPlainHTTP(t *testing.T) {
	handler := adminAuthTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	cases := []struct {
		name    string
		target  string
		headers map[string]string
	}{
		{name: "docker localhost", target: "http://localhost:8080/v1/admin/session", headers: map[string]string{"Origin": "http://localhost:8080", "Sec-Fetch-Site": "same-origin"}},
		{name: "lan origin without fetch metadata", target: "http://192.168.1.20:8080/api/v1/admin/session", headers: map[string]string{"Origin": "http://192.168.1.20:8080"}},
		{name: "cli without browser headers", target: "http://speechkit.lan:8080/v1/admin/session"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.target, nil)
			req.Header.Set("Authorization", adminBasicHeader())
			for name, value := range tc.headers {
				req.Header.Set(name, value)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("same-origin login got %d body=%s", rec.Code, rec.Body.String())
			}
			var session, csrf *http.Cookie
			for _, c := range rec.Result().Cookies() {
				switch c.Name {
				case adminSessionCookieName:
					session = c
				case adminCSRFCookieName:
					csrf = c
				}
			}
			if session == nil || csrf == nil {
				t.Fatalf("login cookies = %+v, want session and csrf", rec.Result().Cookies())
			}
			if session.Secure || csrf.Secure {
				t.Fatal("plain-HTTP login must not force Secure cookies")
			}
			if csrf.Value != csrfTokenFor(session.Value) {
				t.Fatal("CSRF cookie is not bound to the session cookie")
			}
		})
	}
}

func TestAuth_AmbientAdminCredentialsRefuseCrossOriginStateChange(t *testing.T) {
	handler := adminAuthTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	loginReq := httptest.NewRequest(http.MethodPost, "/v1/admin/session", nil)
	loginReq.Header.Set("Authorization", adminBasicHeader())
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)
	var session *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == adminSessionCookieName {
			session = c
		}
	}
	if session == nil {
		t.Fatalf("login did not issue a session cookie: %d", loginRec.Code)
	}

	withSession := func(r *http.Request) { r.AddCookie(session) }
	withBasic := func(r *http.Request) { r.Header.Set("Authorization", adminBasicHeader()) }
	withBearer := func(r *http.Request) { r.Header.Set("Authorization", "Bearer api-token") }
	cases := []struct {
		name   string
		method string
		auth   func(*http.Request)
		site   string
		origin string
		want   int
	}{
		{name: "session cross-site post", method: http.MethodPost, auth: withSession, site: "cross-site", want: http.StatusForbidden},
		{name: "session same-site delete", method: http.MethodDelete, auth: withSession, site: "same-site", want: http.StatusForbidden},
		{name: "basic cross-site patch", method: http.MethodPatch, auth: withBasic, site: "cross-site", want: http.StatusForbidden},
		{name: "session foreign origin without fetch metadata", method: http.MethodPost, auth: withSession, origin: "http://attacker.lan:8080", want: http.StatusForbidden},
		{name: "basic null origin", method: http.MethodPost, auth: withBasic, origin: "null", want: http.StatusForbidden},
		{name: "session same-origin post", method: http.MethodPost, auth: withSession, site: "same-origin", want: http.StatusOK},
		{name: "session own origin without fetch metadata", method: http.MethodPost, auth: withSession, origin: "http://speechkit.lan:8080", want: http.StatusOK},
		{name: "session cross-site get", method: http.MethodGet, auth: withSession, site: "cross-site", want: http.StatusOK},
		{name: "basic cli post", method: http.MethodPost, auth: withBasic, want: http.StatusOK},
		{name: "bearer cross-site post", method: http.MethodPost, auth: withBearer, site: "cross-site", want: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://speechkit.lan:8080/v1/assist/process", nil)
			tc.auth(req)
			if tc.site != "" {
				req.Header.Set("Sec-Fetch-Site", tc.site)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("got %d, want %d body=%s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

func TestAuth_PublicURLOriginCountsAsOwnBehindHostRewritingProxy(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("correct-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	handler := Auth(AuthOptions{
		Mode:                      "bearer",
		BearerTokenProvider:       func() string { return "api-token" },
		AdminUsernameProvider:     func() string { return "admin" },
		AdminPasswordHashProvider: func() string { return string(hash) },
		PublicURLProvider:         func() string { return "http://speechkit.lan/api" },
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// A plain-HTTP LAN page sends no Sec-Fetch-Site, and the proxy rewrote
	// Host to the upstream name, so only public_url identifies the origin.
	for origin, want := range map[string]int{
		"http://speechkit.lan":    http.StatusOK,
		"https://speechkit.lan":   http.StatusForbidden,
		"http://attacker.lan":     http.StatusForbidden,
		"http://speechkit.lan:81": http.StatusForbidden,
	} {
		req := httptest.NewRequest(http.MethodPost, "http://speechkit-server:8080/v1/admin/session", nil)
		req.Header.Set("Authorization", adminBasicHeader())
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("login from %s got %d, want %d", origin, rec.Code, want)
		}
	}
}

func TestSetAdminSessionCookies_WritesPairThatPassesCSRF(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("correct-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	rec := httptest.NewRecorder()
	if err := SetAdminSessionCookies(rec, "admin", string(hash), false, time.Now()); err != nil {
		t.Fatalf("SetAdminSessionCookies: %v", err)
	}
	var session, csrf *http.Cookie
	for _, c := range rec.Result().Cookies() {
		switch c.Name {
		case adminSessionCookieName:
			session = c
		case adminCSRFCookieName:
			csrf = c
		}
	}
	if session == nil || csrf == nil {
		t.Fatalf("cookies = %+v, want session and csrf", rec.Result().Cookies())
	}
	if !session.HttpOnly || csrf.HttpOnly {
		t.Fatal("session cookie must be HttpOnly and the CSRF cookie JS-readable")
	}
	if session.Secure || csrf.Secure {
		t.Fatal("secure=false must not set Secure")
	}

	write := httptest.NewRequest(http.MethodPatch, "/v1/server/settings", nil)
	write.AddCookie(session)
	write.AddCookie(csrf)
	if ValidateAdminCSRF(write) {
		t.Fatal("CSRF check passed without the X-CSRF-Token header")
	}
	write.Header.Set(adminCSRFHeaderName, csrf.Value)
	if !ValidateAdminCSRF(write) {
		t.Fatal("CSRF check refused the cookie pair SetAdminSessionCookies wrote")
	}

	if err := SetAdminSessionCookies(httptest.NewRecorder(), "", "", false, time.Now()); err == nil {
		t.Fatal("SetAdminSessionCookies must refuse missing admin credentials")
	}
}
