//go:build linux

package voiceagent

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
)

type authorizationExpired struct{}

func (authorizationExpired) Error() string { return "voiceagent: session authorization expired" }
func (authorizationExpired) Code() string  { return "auth_expired" }

var errAuthorizationExpired error = authorizationExpired{}

var errVoiceBudgetExpired = errors.New("voiceagent: reserved Voice quota expired")

func voiceAuthorizationExpiry(cfg LiveConfigFrame) (time.Time, error) {
	if cfg.modeOnly() {
		// No registered agent: the Gateway-signed mode binding bounds the session.
		_, _, _, expiresAt := cfg.ModeNow()
		return time.Unix(expiresAt, 0), nil
	}
	if cfg.DirectEndpoint == nil {
		return cfg.registeredExpiry()
	}
	if cfg.EndpointBinding == "" || cfg.EndpointSignature == "" || cfg.OboSubjectToken == "" || cfg.CredentialExpiresAt <= time.Now().Unix() {
		return time.Time{}, errAuthorizationExpired
	}
	expiry := time.Unix(cfg.CredentialExpiresAt, 0)
	if tokenExpiry, err := boundTokenExpiry(cfg.OboSubjectToken); err == nil {
		expiry = minTime(expiry, tokenExpiry)
	}
	return expiry, nil
}

// agentDelegation returns the registered-agent delegation a turn presents now: the renewable authority when the
// session has one (every accepted Gateway renewal is visible at once), else the snapshot.
func (cfg LiveConfigFrame) agentDelegation() wssession.AgentDelegation {
	if cfg.Agent != nil {
		return cfg.Agent.Current()
	}
	return wssession.AgentDelegation{Lease: cfg.CapabilityLease, Credential: cfg.OboSubjectToken, CredentialExpiresAt: cfg.CredentialExpiresAt, InstanceAuth: cfg.AgentInstanceAuth}
}

// withCurrentDelegation returns the frame with the current delegation in place of the snapshot, so a check that
// signs with the lease and expiry (the native consent read) presents the renewed ones. Live consent stays as read.
func (cfg LiveConfigFrame) withCurrentDelegation() LiveConfigFrame {
	if cfg.Agent == nil {
		return cfg
	}
	current := cfg.Agent.Current()
	cfg.CapabilityLease, cfg.OboSubjectToken, cfg.CredentialExpiresAt, cfg.AgentInstanceAuth = current.Lease, current.Credential, current.CredentialExpiresAt, current.InstanceAuth
	cfg.NativeConsent.ExpiresAt = current.CredentialExpiresAt
	return cfg
}

// registeredExpiry is the deadline of the current registered-agent delegation.
func (cfg LiveConfigFrame) registeredExpiry() (time.Time, error) {
	return cfg.expiryOf(cfg.agentDelegation())
}

// expiryOf is the deadline of one delegation read through agentDelegation, so a caller that also presents
// that delegation never pairs its credential with another generation's deadline.
func (cfg LiveConfigFrame) expiryOf(delegation wssession.AgentDelegation) (time.Time, error) {
	if cfg.Agent != nil {
		if delegation.ExpiresAt <= 0 {
			return time.Time{}, errAuthorizationExpired
		}
		return time.Unix(delegation.ExpiresAt, 0), nil
	}
	return registeredAuthorizationExpiry(delegation.Lease, delegation.Credential, delegation.CredentialExpiresAt)
}

// newAgentDelegation derives the effective deadline of a Gateway-issued delegation.
func newAgentDelegation(lease, credential string, credentialExpiresAt int64, instanceAuth string) (wssession.AgentDelegation, error) {
	expiresAt, err := registeredAuthorizationExpiry(lease, credential, credentialExpiresAt)
	if err != nil {
		return wssession.AgentDelegation{}, err
	}
	return wssession.AgentDelegation{Lease: lease, Credential: credential, CredentialExpiresAt: credentialExpiresAt, InstanceAuth: instanceAuth, ExpiresAt: expiresAt.Unix()}, nil
}

// These claims only shorten the lifetime of a binding already authenticated
// by the edge middleware. This is not token verification or grant issuance;
// Gateway remains the authority for signature, audience, scope and revocation.
func registeredAuthorizationExpiry(lease, delegatedToken string, issuerExpiry int64) (time.Time, error) {
	leaseExpiry, err := boundTokenExpiry(lease)
	if err != nil {
		return time.Time{}, err
	}
	if issuerExpiry > 0 {
		leaseExpiry = minTime(leaseExpiry, time.Unix(issuerExpiry, 0))
	}
	tokenExpiry, err := boundTokenExpiry(delegatedToken)
	if err != nil {
		// Opaque credentials require an expiry authenticated by the edge binding.
		// A lease cannot establish the lifetime of a different credential.
		if issuerExpiry <= 0 || strings.TrimSpace(delegatedToken) == "" {
			return time.Time{}, errAuthorizationExpired
		}
		return leaseExpiry, nil
	}
	return minTime(leaseExpiry, tokenExpiry), nil
}

func boundTokenExpiry(token string) (time.Time, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, errors.New("voiceagent: bound authorization expiry is unavailable")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, errors.New("voiceagent: bound authorization expiry is unavailable")
	}
	var claims struct {
		ExpiresAt int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.ExpiresAt <= 0 {
		return time.Time{}, errors.New("voiceagent: bound authorization expiry is unavailable")
	}
	return time.Unix(claims.ExpiresAt, 0), nil
}

func minTime(left, right time.Time) time.Time {
	if left.Before(right) {
		return left
	}
	return right
}
