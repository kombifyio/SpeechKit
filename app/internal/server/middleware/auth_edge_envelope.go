//go:build linux

package middleware

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	edgeauth "github.com/kombifyio/SpeechKit/internal/edgeauthv1"
)

// Signed edge envelope. A trusted edge (reverse proxy or edge worker) that has
// already authenticated the caller forwards the identity in X-Edge-User-Id,
// X-Edge-Org-Id, X-Edge-Plan and X-Edge-Role and signs it together with the
// request it belongs to:
//
//	X-Edge-Auth-Signature:   v2=<base64url(HMAC-SHA256(secret, payload))>
//	X-Edge-Auth-Key-Id:      id of the signing key (rotation slot)
//	X-Edge-Auth-Ts:          signing time, Unix seconds
//	X-Edge-Auth-Nonce:       unique value per request
//	X-Edge-Auth-Signed-Path: request path and query as the server receives it
//
// payload = "speechkit.edge_auth.v2" LF key id LF METHOD LF signed path LF
// user LF org LF plan LF role LF ts LF nonce.
//
// Version v3 (`X-Edge-Auth-Signature: v3=...`, domain "speechkit.edge_auth.v3")
// additionally binds X-Edge-Device-Id directly after the role: the device the
// edge resolved for the caller (a registered edge device such as `dev_...`, or
// `client:<oauth client>` for an app without a registered device). Session
// admission counts per account and device (D-2026-10-26-14), so the device is
// read only from a verified v3 envelope, never from a client header; a v2
// envelope carries no device and counts as the account's unassigned device.
//
// The server accepts an envelope only for a known key id, within
// edgeHMACMaxSkew of its own clock, for the method and path it was signed for,
// and only once: a nonce seen inside the window is rejected. A nonce that ends
// in ".b1.<SHA-256>" also binds the request body (auth_edge_body.go); any other
// nonce leaves the body unbound.
const (
	EdgeAuthSignatureHeader  = "X-Edge-Auth-Signature"
	EdgeAuthKeyIDHeader      = "X-Edge-Auth-Key-Id"
	EdgeAuthTimestampHeader  = "X-Edge-Auth-Ts"
	EdgeAuthNonceHeader      = "X-Edge-Auth-Nonce"
	EdgeAuthSignedPathHeader = "X-Edge-Auth-Signed-Path"

	// EdgeDeviceIDHeader carries the edge-resolved device; only v3 signs it.
	EdgeDeviceIDHeader = "X-Edge-Device-Id"

	edgeEnvelopeVersion   = "v2"
	edgeEnvelopeDomain    = "speechkit.edge_auth.v2"
	edgeEnvelopeVersionV3 = "v3"
	edgeEnvelopeDomainV3  = "speechkit.edge_auth.v3"
	edgeEnvelopeVersionV4 = "v4"
	edgeEnvelopeDomainV4  = "speechkit.edge_auth.v4"
	edgeNonceMaxLen       = 128
	edgeDeviceIDMaxLen    = 128

	// EdgeAuthKeyIDEnv names the key id of the primary edge secret;
	// EdgeAuthNextKeyIDEnv the id of the rotation secret held in
	// "<edge secret env>_NEXT".
	EdgeAuthKeyIDEnv     = "EDGE_AUTH_KEY_ID"
	EdgeAuthNextKeyIDEnv = "EDGE_AUTH_KEY_ID_NEXT"

	defaultEdgeKeyID     = "primary"
	defaultEdgeNextKeyID = "next"
)

// EdgeKey is one accepted edge signing key.
type EdgeKey struct {
	ID     string
	Secret string
}

// edgeKeysFromEnv returns the primary key and, when configured, the rotation
// key. Key ids default to "primary" and "next".
func edgeKeysFromEnv(primarySecret, secretEnv string) []EdgeKey {
	keys := make([]EdgeKey, 0, 2)
	if secret := strings.TrimSpace(primarySecret); secret != "" {
		keys = append(keys, EdgeKey{ID: envOr(EdgeAuthKeyIDEnv, defaultEdgeKeyID), Secret: secret})
	}
	if secretEnv = strings.TrimSpace(secretEnv); secretEnv != "" {
		if next := strings.TrimSpace(os.Getenv(secretEnv + "_NEXT")); next != "" {
			keys = append(keys, EdgeKey{ID: envOr(EdgeAuthNextKeyIDEnv, defaultEdgeNextKeyID), Secret: next})
		}
	}
	return keys
}

func envOr(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func hasEdgeEnvelope(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get(EdgeAuthSignatureHeader)) != ""
}

func verifyEdgeEnvelope(r *http.Request, keys []EdgeKey, replay edgeauth.ReplayGuard, now time.Time) (Identity, bool) {
	signature := strings.TrimSpace(r.Header.Get(EdgeAuthSignatureHeader))
	keyID := strings.TrimSpace(r.Header.Get(EdgeAuthKeyIDHeader))
	ts := strings.TrimSpace(r.Header.Get(EdgeAuthTimestampHeader))
	nonce := strings.TrimSpace(r.Header.Get(EdgeAuthNonceHeader))
	signedPath := strings.TrimSpace(r.Header.Get(EdgeAuthSignedPathHeader))
	userID := strings.TrimSpace(r.Header.Get("X-Edge-User-Id"))
	orgID := strings.TrimSpace(r.Header.Get("X-Edge-Org-Id"))
	plan := strings.TrimSpace(r.Header.Get("X-Edge-Plan"))
	role := strings.TrimSpace(r.Header.Get("X-Edge-Role"))
	if signature == "" || keyID == "" || ts == "" || nonce == "" || len(nonce) > edgeNonceMaxLen || signedPath == "" || userID == "" || orgID == "" || replay == nil {
		return Identity{}, false
	}
	// v4 is scoped to the hosted voice data plane and signs a device slot
	// even when no device was resolved. Older envelopes retain their payload.
	deviceID := ""
	presented, continuity := strings.CutPrefix(signature, edgeEnvelopeVersionV4+"=")
	if continuity && (!voiceContinuityRoute(r) || (role != "" && role != "anonymous")) {
		return Identity{}, false
	}
	ok := continuity
	if !continuity {
		presented, ok = strings.CutPrefix(signature, edgeEnvelopeVersionV3+"=")
	}
	if ok {
		deviceID = strings.TrimSpace(r.Header.Get(EdgeDeviceIDHeader))
		if (!continuity || deviceID != "") && !validEdgeDeviceID(deviceID) {
			return Identity{}, false
		}
	} else {
		presented, ok = strings.CutPrefix(signature, edgeEnvelopeVersion+"=")
	}
	if !ok || presented == "" {
		return Identity{}, false
	}
	secret := ""
	for _, key := range keys {
		if key.ID == keyID && key.Secret != "" {
			secret = key.Secret
			break
		}
	}
	if secret == "" {
		return Identity{}, false
	}
	if signedPath != requestSignedPath(r) {
		return Identity{}, false
	}
	if !edgeTimestampFresh(ts, now) {
		return Identity{}, false
	}
	payload := edgeEnvelopePayload(keyID, r.Method, signedPath, userID, orgID, plan, role, deviceID, ts, nonce)
	if continuity {
		payload = voiceContinuityPayload(keyID, r.Method, signedPath, userID, orgID, plan, role, deviceID, ts, nonce)
	}
	if !hmacEqual([]byte(presented), []byte(signEdgePayload(secret, payload))) {
		return Identity{}, false
	}
	if err := verifyBoundEdgeBody(r, nonce); err != nil {
		slog.Warn("edge envelope refused", "reason", err.Error())
		return Identity{}, false
	}
	// Claim the nonce only after signature and body verified, so neither
	// unauthenticated traffic nor a swapped body can fill the guard.
	if replay.Seen(r.Context(), keyID, nonce) {
		return Identity{}, false
	}
	return Identity{UserID: userID, OrgID: orgID, Plan: plan, Role: role, DeviceID: deviceID, Source: "edge_hmac", VoiceInDoubt: continuity}, true
}

// edgeEnvelopePayload is the v2 payload for an empty deviceID and the v3
// payload (device directly after role) otherwise.
func edgeEnvelopePayload(keyID, method, signedPath, userID, orgID, plan, role, deviceID, ts, nonce string) string {
	if deviceID == "" {
		return strings.Join([]string{edgeEnvelopeDomain, keyID, strings.ToUpper(method), signedPath, userID, orgID, plan, role, ts, nonce}, "\n")
	}
	return strings.Join([]string{edgeEnvelopeDomainV3, keyID, strings.ToUpper(method), signedPath, userID, orgID, plan, role, deviceID, ts, nonce}, "\n")
}

// validEdgeDeviceID admits a non-empty, bounded, printable ASCII token
// without whitespace, so a v3 device is never empty and never splits the
// line-separated payload.
func validEdgeDeviceID(deviceID string) bool {
	if deviceID == "" || len(deviceID) > edgeDeviceIDMaxLen {
		return false
	}
	for i := 0; i < len(deviceID); i++ {
		if c := deviceID[i]; c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	return true
}

func signEdgePayload(secret, payload string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// requestSignedPath is the escaped path plus query the server received, the
// value an edge signs as X-Edge-Auth-Signed-Path.
func requestSignedPath(r *http.Request) string {
	path := r.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	return path
}

// SignEdgeEnvelope sets a signed edge envelope for id on r, bound to r's
// method and path. It is the reference signer for edge implementations and
// tests; production edges sign the same payload in their own runtime.
func SignEdgeEnvelope(r *http.Request, key EdgeKey, id Identity, signedAt time.Time) error {
	if r == nil || strings.TrimSpace(key.ID) == "" || strings.TrimSpace(key.Secret) == "" || strings.TrimSpace(id.UserID) == "" || strings.TrimSpace(id.OrgID) == "" {
		return errors.New("edge envelope: request, key and identity are required")
	}
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return err
	}
	nonce := hex.EncodeToString(nonceBytes)
	ts := strconv.FormatInt(signedAt.Unix(), 10)
	signedPath := requestSignedPath(r)
	r.Header.Set("X-Edge-User-Id", id.UserID)
	r.Header.Set("X-Edge-Org-Id", id.OrgID)
	r.Header.Set("X-Edge-Plan", id.Plan)
	if id.Role != "" {
		r.Header.Set("X-Edge-Role", id.Role)
	} else {
		r.Header.Del("X-Edge-Role")
	}
	version := edgeEnvelopeVersion
	if id.DeviceID != "" {
		if !validEdgeDeviceID(id.DeviceID) {
			return errors.New("edge envelope: device id is invalid")
		}
		version = edgeEnvelopeVersionV3
		r.Header.Set(EdgeDeviceIDHeader, id.DeviceID)
	} else {
		r.Header.Del(EdgeDeviceIDHeader)
	}
	r.Header.Set(EdgeAuthKeyIDHeader, key.ID)
	r.Header.Set(EdgeAuthTimestampHeader, ts)
	r.Header.Set(EdgeAuthNonceHeader, nonce)
	r.Header.Set(EdgeAuthSignedPathHeader, signedPath)
	payload := edgeEnvelopePayload(key.ID, r.Method, signedPath, id.UserID, id.OrgID, id.Plan, id.Role, id.DeviceID, ts, nonce)
	r.Header.Set(EdgeAuthSignatureHeader, version+"="+signEdgePayload(key.Secret, payload))
	return nil
}

var voiceTicketPath = regexp.MustCompile(`^/v1/(voiceagent|dictation/stream)/sessions/[A-Za-z0-9_-]{1,128}/ws$`)

func voiceContinuityRoute(r *http.Request) bool {
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/api")
	switch r.Method {
	case http.MethodPost:
		switch path {
		case "/v1/voiceagent/sessions", "/v1/dictation/stream/sessions", "/v1/dictation/transcribe", "/v1/audio/transcriptions":
			return true
		}
	case http.MethodGet:
		switch path {
		case "/v1/words", "/v1/customization/vocabulary":
			return !r.URL.Query().Has("scope") && !r.URL.Query().Has("scope_key")
		}
		return voiceTicketPath.MatchString(path) && strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
	}
	return false
}

func voiceContinuityPayload(keyID, method, path, userID, orgID, plan, role, deviceID, ts, nonce string) string {
	return strings.Join([]string{edgeEnvelopeDomainV4, keyID, strings.ToUpper(method), path, userID, orgID, plan, role, deviceID, ts, nonce}, "\n")
}
