//go:build linux

package wssession

import (
	"sync"
	"time"
)

// VoiceBudgetLease owns a live session's reserved-media deadline. A renewal
// replaces the Cloud reservation and moves the deadline forward; the time
// spent on the previous reservation is settled as its own segment, because a
// Cloud reservation settles exactly once and never beyond its grant.
//
// Quota is a soft limit (D-2026-12-09-02): a paid window that runs out never
// ends the conversation. It settles its own segment and continues on the
// SoftQuotaGrace overage window, and only that grace window ending ends the
// session.
type VoiceBudgetLease struct {
	mu          sync.Mutex
	budget      VoiceBudget
	segment     int
	since       time.Time // start of the current segment; zero for the first
	connectedAt time.Time
	provider    string
	timer       *time.Timer
	expired     bool
	stopped     bool
	onExpire    func()
	// onSegment receives each segment settled while the session runs: a paid
	// window that lapsed into the grace window. Nil drops them.
	onSegment func(VoiceBudgetSegment)
}

// VoiceBudgetSegment is the settled share of one reservation.
type VoiceBudgetSegment struct {
	Budget   VoiceBudget
	Segment  int
	Provider string
	Duration time.Duration
}

// NewVoiceBudgetLease starts one deadline for either streaming dictation or conversation.
func NewVoiceBudgetLease(budget VoiceBudget, onExpire func(), settle func(VoiceBudgetSegment)) *VoiceBudgetLease {
	l := &VoiceBudgetLease{budget: budget, onExpire: onExpire, onSegment: settle}
	l.mu.Lock()
	l.timer = time.AfterFunc(time.Until(time.Unix(budget.ExpiresAt, 0)), l.fire)
	l.mu.Unlock()
	return l
}

func (l *VoiceBudgetLease) fire() {
	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		return
	}
	if l.budget.Grace {
		// The grace window is the last one: once it is spent, interruption is
		// allowed and the session ends.
		l.expired = true
		l.mu.Unlock()
		l.onExpire()
		return
	}
	now := time.Now()
	previous := l.segmentLocked(now)
	grace := GraceBudget(now)
	l.budget, l.segment, l.since = grace, l.segment+1, now
	l.timer = time.AfterFunc(time.Until(time.Unix(grace.ExpiresAt, 0)), l.fire)
	settle := l.onSegment
	l.mu.Unlock()
	if settle != nil {
		settle(previous)
	}
}

// Ended reports whether the session's last permitted window — the grace window
// of a check that could not be verified — is used up. A paid reservation
// running out is never an end: fire continues the session on the grace window.
func (l *VoiceBudgetLease) Ended() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.expired {
		return true
	}
	return l.budget.Grace && !time.Now().Before(time.Unix(l.budget.ExpiresAt, 0))
}

func (l *VoiceBudgetLease) MarkConnected(at time.Time, provider string) {
	l.mu.Lock()
	l.connectedAt, l.provider = at, provider
	l.mu.Unlock()
}

// Renew adopts a strictly later reservation while the current one is still
// live and returns the previous reservation's settled segment.
func (l *VoiceBudgetLease) Renew(next VoiceBudget, now time.Time) (VoiceBudgetSegment, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// A prepared hold has no minutes to extend: it is activated, never renewed.
	// Only a real reservation can supersede an existing grace window.
	if (next.Grace && (l.budget.Grace || next.ReservationID != "" || next.ExpiresAt > GraceBudget(now).ExpiresAt)) ||
		(!next.Grace && next.ReservationID == "") || l.stopped || l.expired || l.budget.Deferred || next.Deferred || !now.Before(time.Unix(l.budget.ExpiresAt, 0)) ||
		next.ExpiresAt <= l.budget.ExpiresAt || !l.timer.Stop() {
		return VoiceBudgetSegment{}, ErrVoiceBudgetNotRenewable
	}
	previous := l.segmentLocked(now)
	l.budget, l.segment, l.since = next, l.segment+1, now
	l.timer = time.AfterFunc(time.Until(time.Unix(next.ExpiresAt, 0)), l.fire)
	return previous, nil
}

// Activate replaces a prepared hold with its activated grant: the same
// reservation and receipt, a deadline inside the prepared window, and no
// minutes held before this moment. The deadline only ever moves earlier.
func (l *VoiceBudgetLease) Activate(next VoiceBudget, now time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped || l.expired || !l.budget.Deferred || next.Deferred || next.ReservationID != l.budget.ReservationID ||
		next.ReceiptToken != l.budget.ReceiptToken || next.ExpiresAt > l.budget.ExpiresAt || !now.Before(time.Unix(next.ExpiresAt, 0)) || !l.timer.Stop() {
		return ErrVoiceBudgetUnavailable
	}
	l.budget = next
	l.timer = time.AfterFunc(time.Until(time.Unix(next.ExpiresAt, 0)), l.fire)
	return nil
}

// Grace replaces a prepared hold with the fail-open window of a reservation
// whose activation the authority could not verify. The hold keeps no minutes
// for this conversation, so the grace segment is a new segment with no
// reservation behind it, and its minutes settle as overage.
func (l *VoiceBudgetLease) Grace(next VoiceBudget, now time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped || l.expired || !l.budget.Deferred || !next.Grace || !now.Before(time.Unix(next.ExpiresAt, 0)) || !l.timer.Stop() {
		return ErrVoiceBudgetUnavailable
	}
	l.budget, l.segment, l.since = next, l.segment+1, now
	l.timer = time.AfterFunc(time.Until(time.Unix(next.ExpiresAt, 0)), l.fire)
	return nil
}

// Finish stops the deadline and returns the current reservation's segment.
func (l *VoiceBudgetLease) Finish(endedAt time.Time) VoiceBudgetSegment {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopped = true
	l.timer.Stop()
	return l.segmentLocked(endedAt)
}

func (l *VoiceBudgetLease) segmentLocked(end time.Time) VoiceBudgetSegment {
	if expiry := time.Unix(l.budget.ExpiresAt, 0); end.After(expiry) {
		end = expiry
	}
	start := l.connectedAt
	if l.since.After(start) {
		start = l.since
	}
	duration := time.Duration(0)
	if !l.connectedAt.IsZero() && end.After(start) {
		duration = end.Sub(start)
	}
	return VoiceBudgetSegment{Budget: l.budget, Segment: l.segment, Provider: l.provider, Duration: duration}
}
