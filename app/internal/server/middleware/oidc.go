//go:build linux

package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
)

// oidcJWKSCacheTTL bounds how long a fetched JWKS is trusted before a refresh.
// A token whose kid is missing from the cache also forces an immediate refresh,
// so key rotation is picked up without waiting for the TTL.
const oidcJWKSCacheTTL = 5 * time.Minute

// oidcJWKSStaleGrace bounds how long a previously fetched JWKS may still verify
// known signing keys when the JWKS endpoint is temporarily unreachable
// (D-2026-11-18-10: transient IdP outages must not force signed-in users out).
// Token signature, issuer, audience, exp and nbf remain strictly validated.
const oidcJWKSStaleGrace = time.Hour

// ErrOIDCUnavailable signals that Bearer JWT verification could not complete
// because the JWKS dependency was unreachable and no cached key could verify
// the token. Callers must answer HTTP 503 (never 401).
var ErrOIDCUnavailable = errors.New("oidc: jwks verification dependency unavailable")

// oidcAllowedAlgorithms restricts accepted signature algorithms to asymmetric
// schemes. JWKS publishes public keys, so permitting a symmetric alg (e.g.
// HS256) would invite an algorithm-confusion attack where the public key is
// abused as an HMAC secret. go-jose v4 requires the permitted list at parse
// time, so a token with any other alg is rejected before its key is read.
var oidcAllowedAlgorithms = []jose.SignatureAlgorithm{
	jose.RS256, jose.RS384, jose.RS512,
	jose.PS256, jose.PS384, jose.PS512,
	jose.ES256, jose.ES384, jose.ES512,
}

// OIDCConfig configures Bearer-JWT validation against an external identity
// provider. JWKSURL, Issuer, and Audience are required.
type OIDCConfig struct {
	JWKSURL string
	// Issuer is the exact "iss" to require, or a template with {tenantid}
	// for a multi-tenant provider (Microsoft Entra), expanded from the
	// token's TenantClaim; see oidc_issuer.go.
	Issuer   string
	Audience string
	// AllowedTenants lists the tenants accepted with an issuer template
	// ("*" for every tenant). Required with a template.
	AllowedTenants   []string
	TenantClaim      string // claim carrying the tenant id; defaults to "tid"
	ClockSkewSeconds int    // tolerated exp/nbf skew; defaults to 60s
	OrgClaim         string // claim mapped to Identity.OrgID; defaults to "org_id"
	RoleClaim        string // claim mapped to Identity.Role; defaults to "role"

	// HTTPClient and now are injectable for tests; production defaults apply
	// when nil.
	HTTPClient *http.Client
	now        func() time.Time
}

// OIDCValidator validates Bearer JWTs against a cached JWKS and maps their
// claims to an [Identity]. It is safe for concurrent use.
type OIDCValidator struct {
	cfg         OIDCConfig
	issuer      oidcIssuerMatcher
	tenantClaim string
	httpClient  *http.Client
	now         func() time.Time
	leeway      time.Duration

	mu        sync.RWMutex
	keys      *jose.JSONWebKeySet
	fetchedAt time.Time
}

// NewOIDCValidator constructs a validator, returning an error when required
// configuration is missing or a multi-tenant issuer template comes without
// the tenants it may accept.
func NewOIDCValidator(cfg OIDCConfig) (*OIDCValidator, error) {
	if strings.TrimSpace(cfg.JWKSURL) == "" {
		return nil, fmt.Errorf("oidc: jwks_url is required")
	}
	issuer, err := newOIDCIssuerMatcher(cfg.Issuer, cfg.AllowedTenants)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.Audience) == "" {
		return nil, fmt.Errorf("oidc: audience is required")
	}

	v := &OIDCValidator{cfg: cfg, issuer: issuer, tenantClaim: strings.TrimSpace(cfg.TenantClaim)}
	if v.tenantClaim == "" {
		v.tenantClaim = "tid"
	}
	v.httpClient = cfg.HTTPClient
	if v.httpClient == nil {
		v.httpClient = netsec.NewClient(netsec.ClientOptions{Timeout: 10 * time.Second})
	}
	v.now = cfg.now
	if v.now == nil {
		v.now = time.Now
	}
	skew := cfg.ClockSkewSeconds
	if skew <= 0 {
		skew = 60
	}
	v.leeway = time.Duration(skew) * time.Second
	if strings.TrimSpace(v.cfg.OrgClaim) == "" {
		v.cfg.OrgClaim = "org_id"
	}
	if strings.TrimSpace(v.cfg.RoleClaim) == "" {
		v.cfg.RoleClaim = "role"
	}
	return v, nil
}

// Verify satisfies the AuthOptions.OIDCVerifier contract. It returns a mapped
// Identity only when the request carries a Bearer JWT that is correctly signed
// by a JWKS key and whose issuer, audience, and time claims validate.
func (v *OIDCValidator) Verify(r *http.Request) (Identity, bool) {
	id, err := v.VerifyWithError(r)
	return id, err == nil && id.UserID != ""
}

// VerifyWithError validates a Bearer JWT and distinguishes definite credential
// rejection (Identity{}, nil) from a transient JWKS dependency outage
// (Identity{}, ErrOIDCUnavailable) so middleware answers HTTP 503 instead of 401.
func (v *OIDCValidator) VerifyWithError(r *http.Request) (Identity, error) {
	raw := oidcBearerToken(r)
	if raw == "" {
		return Identity{}, nil
	}
	tok, err := jwt.ParseSigned(raw, oidcAllowedAlgorithms)
	if err != nil || len(tok.Headers) == 0 {
		return Identity{}, nil //nolint:nilerr // malformed JWT is a definite 401 rejection, not a 503 outage
	}

	key, err := v.keyForToken(r.Context(), tok.Headers[0].KeyID)
	if err != nil {
		return Identity{}, err
	}
	if key == nil {
		return Identity{}, nil
	}

	var registered jwt.Claims
	all := map[string]any{}
	if err := tok.Claims(key, &registered, &all); err != nil {
		return Identity{}, nil //nolint:nilerr // invalid JWT signature is a definite 401 rejection, not a 503 outage
	}
	// The tenant claim is read from the signature-verified claim set, so a
	// forged tenant cannot steer the expected issuer.
	expectedIssuer, ok := v.issuer.expectedIssuer(oidcStringClaim(all, v.tenantClaim))
	if !ok {
		return Identity{}, nil
	}
	if err := registered.ValidateWithLeeway(jwt.Expected{
		Issuer:      expectedIssuer,
		AnyAudience: jwt.Audience{v.cfg.Audience},
		Time:        v.now(),
	}, v.leeway); err != nil {
		return Identity{}, nil //nolint:nilerr // expired or mismatched JWT claims are a definite 401 rejection, not a 503 outage
	}
	if strings.TrimSpace(registered.Subject) == "" {
		return Identity{}, nil
	}

	org := oidcStringClaim(all, v.cfg.OrgClaim)
	if org == "" {
		org = "default"
	}
	return Identity{
		UserID: registered.Subject,
		OrgID:  org,
		Role:   oidcStringClaim(all, v.cfg.RoleClaim),
		Plan:   "oidc",
		Source: "oidc",
	}, nil
}

func (v *OIDCValidator) keyForToken(ctx context.Context, kid string) (any, error) {
	if key, ok := v.cachedKey(kid, oidcJWKSCacheTTL); ok {
		return key, nil
	}
	// Cache miss, stale, or rotated key — refresh once, then look up again.
	if err := v.refresh(ctx); err != nil {
		if key, ok := v.cachedKey(kid, oidcJWKSStaleGrace); ok {
			return key, nil
		}
		return nil, fmt.Errorf("%w: %w", ErrOIDCUnavailable, err)
	}
	key, ok := v.cachedKey(kid, oidcJWKSCacheTTL)
	if !ok {
		return nil, nil
	}
	return key, nil
}

func (v *OIDCValidator) cachedKey(kid string, maxAge time.Duration) (any, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.keys == nil || v.now().Sub(v.fetchedAt) > maxAge {
		return nil, false
	}
	matches := v.keys.Key(kid)
	if len(matches) == 0 {
		return nil, false
	}
	return matches[0].Key, true
}

func (v *OIDCValidator) refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.JWKSURL, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("oidc: jwks fetch returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(body, &set); err != nil {
		return fmt.Errorf("oidc: decode jwks: %w", err)
	}
	v.mu.Lock()
	v.keys = &set
	v.fetchedAt = v.now()
	v.mu.Unlock()
	return nil
}

// oidcBearerToken returns the raw token from an "Authorization: Bearer <jwt>"
// header, or "" when absent.
func oidcBearerToken(r *http.Request) string {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return strings.TrimSpace(h[len(prefix):])
	}
	return ""
}

// oidcStringClaim extracts a string claim, tolerating providers that emit it as
// the first element of an array (e.g. some group/role claims).
func oidcStringClaim(claims map[string]any, key string) string {
	if key == "" {
		return ""
	}
	switch val := claims[key].(type) {
	case string:
		return strings.TrimSpace(val)
	case []any:
		if len(val) > 0 {
			if s, ok := val[0].(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}
