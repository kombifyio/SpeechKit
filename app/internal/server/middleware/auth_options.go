//go:build linux

package middleware

import (
	"net/http"

	edgeauth "github.com/kombifyio/SpeechKit/internal/edgeauthv1"
)

// AuthMode selects which credential format the server accepts.
type AuthMode string

const (
	// AuthModeNone disables built-in server authentication. The request still
	// receives a stable anonymous identity so mode handlers can apply session
	// ownership and rate-limit logic without requiring an upstream auth layer.
	AuthModeNone AuthMode = "none"
	// AuthModeBearer requires a static bearer token from the configured env
	// var. Minimum viable auth; suitable for same-network service-to-service
	// calls (e.g. an upstream service calling SpeechKit over a private network).
	AuthModeBearer AuthMode = "bearer"
	// AuthModeEdgeHMAC trusts a signed edge envelope from a known edge
	// (edge worker / reverse proxy). The actual user identity comes from
	// the edge: X-Edge-User-Id, X-Edge-Org-Id, X-Edge-Plan and optional
	// X-Edge-Role, signed with key id, timestamp, nonce, method and path
	// (see auth_edge_envelope.go).
	AuthModeEdgeHMAC AuthMode = "edge_hmac"
	// AuthModeBearerOrEdge accepts either credential format; handy when a
	// single deployment serves both internal services (bearer) and
	// browser-originated traffic (edge-signed).
	AuthModeBearerOrEdge AuthMode = "bearer_or_edge"
	// AuthModeOIDC validates a Bearer JWT issued by an external identity
	// provider (Azure AD, Okta, Google Workspace, Auth0, ...) against a
	// configured JWKS endpoint. The caller identity — UserID, OrgID, Role —
	// is sourced from the token's claims, giving self-hosted deployments real
	// multi-tenancy without writing an edge-HMAC proxy. See oidc.go.
	AuthModeOIDC AuthMode = "oidc"
	// AuthModeBearerOrOIDC accepts either the static service bearer token or
	// an IdP-issued JWT on the same deployment. This is the mobile/native
	// onboarding shape: existing service callers (box, CI, smoke) keep the
	// static bearer while per-user clients present OIDC JWTs — no separate
	// deployment or edge proxy required. The static bearer is compared
	// first (constant-time, cheap); JWT validation runs only when it
	// doesn't match.
	AuthModeBearerOrOIDC AuthMode = "bearer_or_oidc"
)

// AuthOptions configures the Auth middleware.
type AuthOptions struct {
	// EdgeReplay is shared by the origin and voice grants. Missing guards deny edge credentials.
	EdgeReplay        edgeauth.ReplayGuard
	Mode              string
	BearerTokenEnv    string
	EdgeSecretEnv     string
	BearerRole        string
	AllowPublicPaths  []string // exact path matches that skip auth entirely (e.g. /healthz)
	AllowPublicRoutes []PublicRoute
	// SelfAuthenticatedRoutes use handler-owned authentication instead of the
	// user/edge envelope. Register only exact paths whose handlers fail closed.
	SelfAuthenticatedRoutes []PublicRoute
	// HTMLUnauthorizedPaths/Routes keep browser-facing admin UI failures out
	// of the JSON API envelope while still requiring normal credentials.
	HTMLUnauthorizedPaths  []string
	HTMLUnauthorizedRoutes []PublicRoute
	// Dynamic providers are evaluated for every request. They let first-run
	// setup generate a token without rebuilding the middleware chain.
	ModeProvider              func() string
	BearerTokenProvider       func() string
	EdgeSecretProvider        func() string
	BearerRoleProvider        func() string
	AdminUsernameProvider     func() string
	AdminPasswordHashProvider func() string
	// SmokeTokenProvider returns the optional public demo token used by the
	// smoke UI on `/`. When non-empty and matching the presented Bearer,
	// the middleware attaches a Source="smoke", Plan="demo" identity so
	// handlers and the rate-limiter can treat demo traffic accordingly.
	SmokeTokenProvider func() string
	// OptionalIdentityRoutes answer anonymous callers too, but a caller with
	// valid credentials keeps its identity: the settings snapshot shows more
	// to an admin than to a page that has not signed in yet.
	OptionalIdentityRoutes []PublicRoute
	// Bootstrap paths and routes are public only while BootstrapAllowed
	// returns true. The server uses this for the setup page itself, which
	// holds no secret; no write is ever a bootstrap route.
	AllowBootstrapPaths  []string
	AllowBootstrapRoutes []PublicRoute
	BootstrapAllowed     func(*http.Request) bool
	// RequireAuthenticatedMode is defence-in-depth on top of
	// config.ValidateServerProductionAuth. When true, the AuthModeNone
	// branch of verify() refuses to issue the anonymous Identity even if
	// the resolved mode is "none" or empty. Bootstrap sets this for
	// non-loopback binds so a future code path that skips startup
	// validation cannot accidentally serve unauthenticated traffic to the
	// public internet. Admin-session and smoke-token fallbacks remain
	// available — only the implicit anonymous identity is suppressed.
	RequireAuthenticatedMode bool
	TrustedProxyCIDRs        []string
	// PublicURLProvider returns [server].public_url. Its origin counts as
	// this server's own when admin browser requests are checked for
	// cross-origin use (see AdminRequestFromOwnOrigin). Nil means none.
	PublicURLProvider func() string
	// OIDCVerifier validates a request's Bearer JWT and maps its claims to an
	// Identity. Set by bootstrap only when AuthMode is "oidc"; nil otherwise.
	OIDCVerifier func(*http.Request) (Identity, bool)
	// OIDCVerifierWithError validates a request's Bearer JWT and returns
	// ErrOIDCUnavailable when JWKS cannot be reached, so Auth responds 503
	// instead of 401. Preferred over OIDCVerifier when both are set.
	OIDCVerifierWithError func(*http.Request) (Identity, error)
	// OboSubjectTokenHeader overrides the header name carrying the
	// edge-forwarded OBO subject token (see EdgeOboSubjectTokenHeader).
	// Empty uses the default. The header is only honoured on identities
	// whose Source is "edge_hmac"; its value is never logged.
	OboSubjectTokenHeader string
	// EdgeKeysProvider returns the accepted edge envelope keys. Nil derives
	// them from the edge secret (key id from EDGE_AUTH_KEY_ID, default
	// "primary") plus the "<edge secret env>_NEXT" rotation slot (key id
	// from EDGE_AUTH_KEY_ID_NEXT, default "next").
	EdgeKeysProvider func() []EdgeKey
	// DataProfileMode is off (default) or enforce on hosted content routes.
	// A carried profile is always verified, even before activation.
	DataProfileMode string
	// ProfileKeysProvider uses only the separate EDGE_PROFILE_SECRET keys.
	ProfileKeysProvider func() []EdgeKey

	// DeviceTokenVerifier resolves a per-device LAN pairing token
	// (speechkit.pairing.v2) after the configured mode rejected the request.
	// It returns a device identity (Source "device_token", never a role) only
	// for the device-facing routes it admits. Nil disables device tokens.
	DeviceTokenVerifier func(*http.Request) (Identity, bool)
}

type PublicRoute struct {
	Path       string
	PathPrefix string
	PathSuffix string
	Methods    []string
}
