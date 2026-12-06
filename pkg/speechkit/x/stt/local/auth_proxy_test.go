package local

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
)

func startTestProxy(t *testing.T) (*authProxy, *httptest.Server) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(upstream.Close)
	u, _ := url.Parse(upstream.URL)
	_, portStr, _ := net.SplitHostPort(u.Host)
	port, _ := strconv.Atoi(portStr)
	proxy, err := startAuthProxy(context.Background(), 0, port, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.close)
	return proxy, upstream
}

func proxyGet(t *testing.T, proxy *authProxy, key, origin string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, proxy.baseURL+"/health", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// The whisper port refuses a request without the per-start key and a browser
// request even with it; the keyed request reaches the child.
func TestWhisperProxyRefusesUnkeyedRequests(t *testing.T) {
	proxy, _ := startTestProxy(t)

	if got := proxyGet(t, proxy, "", "").StatusCode; got != http.StatusUnauthorized {
		t.Fatalf("unkeyed status = %d, want 401", got)
	}
	if got := proxyGet(t, proxy, "wrong", "").StatusCode; got != http.StatusUnauthorized {
		t.Fatalf("wrong key status = %d, want 401", got)
	}
	if got := proxyGet(t, proxy, proxy.key, "https://evil.example").StatusCode; got != http.StatusForbidden {
		t.Fatalf("browser-origin status = %d, want 403", got)
	}
	if got := proxyGet(t, proxy, proxy.key, "").StatusCode; got != http.StatusOK {
		t.Fatalf("keyed status = %d, want 200", got)
	}
}

// whisper-server answers every origin; the proxy must not pass that on.
func TestWhisperProxyStripsCORS(t *testing.T) {
	proxy, _ := startTestProxy(t)
	resp := proxyGet(t, proxy, proxy.key, "")
	if v := resp.Header.Get("Access-Control-Allow-Origin"); v != "" {
		t.Fatalf("CORS header leaked through the proxy: %q", v)
	}
}

// The proxy authenticates callers, then supplies a different secret to the
// child. Knowledge of the advertised bearer does not reveal the child path.
func TestWhisperProxyUsesPrivateChildRoutes(t *testing.T) {
	key, err := newProxyKey()
	if err != nil {
		t.Fatal(err)
	}
	prefix := "/" + key
	identityPath := "/0123456789abcdef0123456789abcdef.txt"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case prefix + "/health", prefix + "/v1/audio/transcriptions", identityPath:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	port, _ := strconv.Atoi(u.Port())
	proxy, err := startAuthProxy(context.Background(), 0, port, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/health", http.StatusNoContent},
		{http.MethodPost, "/v1/audio/transcriptions", http.StatusNoContent},
		{http.MethodGet, identityPath, http.StatusNoContent},
		{http.MethodPost, "/load", http.StatusNotFound},
		{http.MethodPost, prefix + "/load", http.StatusNotFound},
		{http.MethodGet, "/", http.StatusNotFound},
		{http.MethodGet, "/health/../load", http.StatusNotFound},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			req, err := http.NewRequestWithContext(context.Background(), tc.method, proxy.baseURL+tc.path, http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+proxy.key)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

func TestWhisperIdentityRequired(t *testing.T) {
	var identity *serverIdentity
	if err := identity.confirm(context.Background(), http.DefaultClient, "http://127.0.0.1:1"); err == nil {
		t.Fatal("readiness accepted a listener without identity proof")
	}
}
