//go:build linux

package voiceagent

import (
	"context"
	"errors"
	"time"

	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
)

// maxVoiceBudgetSeconds is the longest window an external budget authority
// ever grants a session.
const maxVoiceBudgetSeconds = 4 * 60 * 60

var (
	// ErrVoiceActivationExhausted: no voice minutes left to hold.
	ErrVoiceActivationExhausted = errors.New("voiceagent: Voice minutes are used up")
	// ErrVoiceActivationUnavailable covers every other refusal or unusable
	// answer. The conversation is never started on it.
	ErrVoiceActivationUnavailable = errors.New("voiceagent: Voice budget activation unavailable")
)

// VoiceBudgetGrant is the budget authority's answer to activating a prepared hold.
type VoiceBudgetGrant struct {
	ReservationID  string
	GrantedSeconds int64
	ExpiresAt      int64
}

// VoiceBudgetActivator activates a prepared (deferred) Voice reservation at
// conversation start. It only transports the request; the caller validates the
// grant (activatedVoiceBudget) before any media runs.
type VoiceBudgetActivator interface {
	Activate(context.Context, wssession.Identity, wssession.VoiceBudget) (VoiceBudgetGrant, error)
}

// activatedVoiceBudget turns a grant into the budget the conversation runs on,
// or refuses it. The hold is the first-class limit: the time left to the
// grant's expiry must not exceed the seconds granted, the grant must not
// outlive the prepared window, and no grant exceeds the maximum duration.
func activatedVoiceBudget(prepared wssession.VoiceBudget, grant VoiceBudgetGrant, now time.Time) (wssession.VoiceBudget, error) {
	unix := now.Unix()
	remaining := grant.ExpiresAt - unix
	if !prepared.Deferred || prepared.ReservationID == "" || prepared.ReceiptToken == "" ||
		grant.ReservationID != prepared.ReservationID ||
		grant.GrantedSeconds <= 0 || grant.GrantedSeconds > maxVoiceBudgetSeconds ||
		grant.ExpiresAt <= unix || remaining > grant.GrantedSeconds || remaining > maxVoiceBudgetSeconds ||
		grant.ExpiresAt > prepared.ExpiresAt {
		return wssession.VoiceBudget{}, ErrVoiceActivationUnavailable
	}
	activated := prepared
	activated.Deferred = false
	activated.ExpiresAt = grant.ExpiresAt
	return activated, nil
}
