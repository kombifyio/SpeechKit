//go:build linux

package middleware

import (
	"net/http"
	"net/url"
	"strings"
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
