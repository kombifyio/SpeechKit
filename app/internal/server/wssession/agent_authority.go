package wssession

import (
	"errors"
	"strings"
	"sync"
	"time"
)

// AgentDelegation is one Gateway-issued delegation of a registered-agent session: the capability lease,
// the delegated AI credential, the expiry the edge binding signed for it, the owned-instance handle (empty
// for a root agent) and the effective authorization expiry the caller derived from all of them. The lease
// and the credential are memory-only secrets: never logged, serialized or sent to a client.
type AgentDelegation struct {
	Lease               string
	Credential          string
	CredentialExpiresAt int64
	InstanceAuth        string
	// ExpiresAt is the effective deadline (unix seconds): the earliest of the lease, the credential and
	// the signed credential expiry.
	ExpiresAt int64
}

// AgentAuthority is the renewable delegation of one live registered-agent session. The Gateway re-issues
// the delegation when the client renews the session with a fresh token (a new credential and lease for the
// same agent, route and chat); SpeechKit swaps it in for every later turn. The edge middleware verifies the
// binding HMAC and the owner before a delegation reaches here; this type owns the identity the session keeps
// across renewals (agent target, A2A route, chat) and the order of deadlines: a renewal only moves the
// deadline forward. A refused renewal leaves the current delegation and its deadline untouched.
type AgentAuthority struct {
	// renewal serializes whole renewals of the session (check, budget adoption, swap); see LockRenewal.
	renewal  sync.Mutex
	mu       sync.RWMutex
	target   string
	endpoint string
	chat     string
	current  AgentDelegation
	// expired is set once the watch observed the current deadline: the session is ending and no renewal
	// can revive it, so expiry and renewal are mutually exclusive transitions.
	expired bool
}

// ErrAgentRenewalInvalid is returned when a renewed delegation is not the same session's, later delegation.
var ErrAgentRenewalInvalid = errors.New("ws session: invalid registered agent renewal")

func validDelegation(delegation AgentDelegation, now int64) bool {
	return strings.TrimSpace(delegation.Lease) != "" && strings.TrimSpace(delegation.Credential) != "" &&
		delegation.CredentialExpiresAt > now && delegation.ExpiresAt > now && delegation.ExpiresAt <= delegation.CredentialExpiresAt
}

// NewAgentAuthority starts a session's delegation from its verified mint binding.
func NewAgentAuthority(target, endpoint, chat string, delegation AgentDelegation) (*AgentAuthority, error) {
	if target == "" || endpoint == "" || chat == "" || !validDelegation(delegation, time.Now().Unix()) {
		return nil, ErrAgentRenewalInvalid
	}
	return &AgentAuthority{target: target, endpoint: endpoint, chat: chat, current: delegation}, nil
}

// Current returns the delegation a turn presents now.
func (a *AgentAuthority) Current() AgentDelegation {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.current
}

// LockRenewal serializes the renewals of this session: a renewal holds it from its checks through the budget
// adoption to the swap, so two renewals never interleave and a checked renewal is still valid when it commits.
func (a *AgentAuthority) LockRenewal() (unlock func()) {
	a.renewal.Lock()
	return a.renewal.Unlock
}

// CheckRenewal reports whether a verified delegation may replace the current one: the same agent target,
// route and chat, an owned-instance handle exactly when the session has one, and a strictly later deadline,
// while the current delegation is still in force (an expired session is never renewed).
func (a *AgentAuthority) CheckRenewal(target, endpoint, chat string, next AgentDelegation) error {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.checkLocked(target, endpoint, chat, next)
}

func (a *AgentAuthority) checkLocked(target, endpoint, chat string, next AgentDelegation) error {
	now := time.Now().Unix()
	if a.expired || a.current.ExpiresAt <= now || target != a.target || endpoint != a.endpoint || chat != a.chat ||
		(next.InstanceAuth == "") != (a.current.InstanceAuth == "") || !validDelegation(next, now) || next.ExpiresAt <= a.current.ExpiresAt {
		return ErrAgentRenewalInvalid
	}
	return nil
}

// Renew swaps the renewed delegation in, as one unit, for every later turn.
func (a *AgentAuthority) Renew(target, endpoint, chat string, next AgentDelegation) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.checkLocked(target, endpoint, chat, next); err != nil {
		return err
	}
	a.current = next
	return nil
}

// WatchExpiry calls end once the current deadline has passed, following renewals: the watch sleeps to the
// deadline it sees and looks again, so a renewal extends the session. The returned stop releases it.
func (a *AgentAuthority) WatchExpiry(end func()) (stop func()) {
	done := make(chan struct{})
	var once sync.Once
	go func() {
		for {
			a.mu.Lock()
			remaining := time.Until(time.Unix(a.current.ExpiresAt, 0))
			if remaining <= 0 {
				a.expired = true
			}
			a.mu.Unlock()
			if remaining <= 0 {
				end()
				return
			}
			timer := time.NewTimer(remaining)
			select {
			case <-done:
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	return func() { once.Do(func() { close(done) }) }
}
