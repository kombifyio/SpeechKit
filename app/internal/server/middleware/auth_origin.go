//go:build linux

package middleware

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/kombifyio/SpeechKit/app/internal/config"
)

// adminCrossOriginProtection guards the credentials a browser attaches on its
// own: the admin session cookie and cached HTTP Basic credentials. It uses the
// browser's Sec-Fetch-Site header, falling back to comparing Origin with Host,
// and always lets GET, HEAD and OPTIONS through. A request without either
// header comes from a non-browser client (CLI, API, native app), which holds
// no ambient credentials, so it passes.
//
// The server never answers CORS requests with Allow-Credentials, so no
// legitimate cross-origin page can send a credentialed state change here.
var adminCrossOriginProtection = http.NewCrossOriginProtection()

// AdminRequestFromOwnOrigin reports whether r is a safe-method request, a
// same-origin browser request or a non-browser request. Login endpoints call
// it before they mint an admin session cookie, so a cross-site page cannot
// sign a browser in (login CSRF) or refresh its session.
//
// publicURL is the configured [server].public_url. Its origin also counts as
// this server's own: browsers send no Sec-Fetch-Site to plain-HTTP LAN
// origins, so behind a reverse proxy that rewrites Host the Origin/Host
// comparison alone would refuse the server's own pages.
func AdminRequestFromOwnOrigin(r *http.Request, publicURL string) bool {
	if r == nil {
		return false
	}
	protection := adminCrossOriginProtection
	if origin := originOf(publicURL); origin != "" {
		protection = http.NewCrossOriginProtection()
		if err := protection.AddTrustedOrigin(origin); err != nil {
			protection = adminCrossOriginProtection
		}
	}
	return protection.Check(r) == nil
}

// originOf returns scheme://host[:port] of an http(s) URL, or "".
func originOf(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return scheme + "://" + parsed.Host
}

// ambientCredentialSource reports whether the identity came from a credential
// the browser attaches without the page's involvement.
func ambientCredentialSource(source string) bool {
	return source == "admin_session" || source == "basic"
}

// writeCrossOriginDenied answers a cross-origin state change that relied on
// browser-attached admin credentials.
func writeCrossOriginDenied(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`{"error":{"code":"cross_origin_request","message":"cross-origin request with admin browser credentials refused"}}`))
}

// OperatorOriginOptions configures OperatorOrigin.
type OperatorOriginOptions struct {
	// Enabled is evaluated per request; nil means always.
	Enabled func() bool
	// Operator selects the operator pages and their API.
	Operator func(path string) bool
	// OwnURLs returns the addresses the operator configured for this server
	// and the browser origins it admits.
	OwnURLs func() []string
}

// OperatorOrigin refuses requests to the operator pages that arrive under a
// foreign Host or from a foreign Origin. Those pages answer without
// credentials on a local server, and a web page can point its own DNS name at
// 127.0.0.1 (DNS rebinding), which makes it same-origin to the browser: only
// the Host header still names it.
//
// An IP address and a name no public DNS zone can hold (localhost, a LAN
// name) cannot be rebound and count as this server's own. A public name must
// be configured, for example with SPEECHKIT_PUBLIC_URL.
func OperatorOrigin(opts OperatorOriginOptions) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if opts.Operator == nil || !opts.Operator(r.URL.Path) || (opts.Enabled != nil && !opts.Enabled()) {
				next.ServeHTTP(w, r)
				return
			}
			var own []string
			if opts.OwnURLs != nil {
				own = opts.OwnURLs()
			}
			if !ownHost(r.Host, own) || !ownOrigin(r, own) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":"foreign_origin","message":"this address does not belong to the server; set SPEECHKIT_PUBLIC_URL to the address you open it with"}}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func ownHost(host string, own []string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	host = strings.TrimSuffix(strings.Trim(host, "[]"), ".")
	if host == "" {
		return false
	}
	if net.ParseIP(host) != nil || config.LANScopedHost(host) {
		return true
	}
	for _, raw := range own {
		if parsed, err := url.Parse(strings.TrimSpace(raw)); err == nil && strings.EqualFold(parsed.Hostname(), host) {
			return true
		}
	}
	return false
}

func ownOrigin(r *http.Request, own []string) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	if parsed, err := url.Parse(origin); err == nil && parsed.Host != "" && strings.EqualFold(parsed.Host, r.Host) {
		return true
	}
	for _, raw := range own {
		if ownURL := originOf(raw); ownURL != "" && strings.EqualFold(ownURL, origin) {
			return true
		}
	}
	return false
}
