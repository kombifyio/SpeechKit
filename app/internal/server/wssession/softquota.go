package wssession

import (
	"errors"
	"time"
)

// SoftQuotaGrace is the window the owner's golden rules (D-2026-12-09-02)
// allow a speaking person to keep talking when a Voice budget, quota or
// authority check cannot be verified. Voice is never refused: the
// check runs alongside the conversation, the session continues on this window,
// and the minutes it produces are reconciled afterwards as overage.
const SoftQuotaGrace = 60 * time.Minute

// SoftQuotaFailOpen reports whether a refusal is one the golden rules turn
// into a soft limit: an unverifiable or exhausted Voice budget, and the device
// caps that bound one account's parallel speech. The global abuse ceiling and
// a draining server stay refusals, because they are server-side capacity
// rather than the person's own quota.
func SoftQuotaFailOpen(err error) bool {
	return errors.Is(err, ErrVoiceBudgetUnavailable) ||
		errors.Is(err, ErrIdentityLimitExceeded) ||
		errors.Is(err, ErrAccountDeviceLimitExceeded)
}

// GraceBudget is the fail-open admission that replaces a reservation the
// authority could not verify. It holds no reservation receipt, runs for
// SoftQuotaGrace from now, and settles its connected time as overage.
func GraceBudget(now time.Time) VoiceBudget {
	return VoiceBudget{Grace: true, ExpiresAt: now.Add(SoftQuotaGrace).Unix()}
}
