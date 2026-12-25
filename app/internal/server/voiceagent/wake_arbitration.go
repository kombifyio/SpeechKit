//go:build linux

package voiceagent

import (
	"context"
	"math"
	"strings"
	"sync"
	"time"
)

const (
	// wakeArbitrationWindow is how long a multi-device household waits for
	// sibling satellites hearing the same utterance to report acoustic quality
	// before electing the closest winner. Single-device accounts pay 0 ms.
	wakeArbitrationWindow = 180 * time.Millisecond
	// wakeLateDuplicateWindow deduplicates a late arrival from another satellite
	// in the same acoustic group over slow Wi-Fi.
	wakeLateDuplicateWindow = 500 * time.Millisecond
	// wakeDeviceMemoryTTL remembers recently seen waking devices per owner.
	wakeDeviceMemoryTTL  = 24 * time.Hour
	maxArbitrationOwners = 4096
	maxDevicesPerOwner   = 32
	maxRoundsPerOwner    = 16
)

type wakeArbitrationCandidate struct {
	deviceID    string
	areaKey     string
	quality     float64
	hasAcoustic bool
	arrivedAt   time.Time
	done        chan bool
	cancelled   bool
}

type wakeArbitrationRound struct {
	key        string
	winnerID   string
	winnerArea string
	decided    bool
	decidedAt  time.Time
	candidates []*wakeArbitrationCandidate
	timer      *time.Timer
}

type wakeOwnerState struct {
	devices   map[string]time.Time
	rounds    map[string]*wakeArbitrationRound
	lastTouch time.Time
}

type wakeArbiter struct {
	mu     sync.Mutex
	owners map[string]*wakeOwnerState
	window time.Duration
}

var globalWakeArbiter = &wakeArbiter{
	owners: make(map[string]*wakeOwnerState),
	window: wakeArbitrationWindow,
}

// Arbitrate decides whether this waking device should claim the turn when
// multiple satellites in the same household hear the same wake word.
//
// Guardrails:
//   - Single-device accounts return immediately (0 ms latency).
//   - Candidates with distinct non-empty areaIDs (different rooms) never
//     suppress each other, preserving simultaneous independent requests.
//   - Without acoustic telemetry (rms_db/snr_db) from at least one sibling,
//     no turn is suppressed purely by account+phrase collision.
//   - Cancelled candidates are removed immediately under the mutex so a
//     disconnected satellite can never win and reject live satellites.
func (w *wakeArbiter) Arbitrate(
	ctx context.Context,
	userID, orgID, deviceID, areaID, phrase string,
	score float64,
	rmsDB, snrDB *float64,
) bool {
	userID = strings.TrimSpace(userID)
	deviceID = strings.TrimSpace(deviceID)
	areaKey := strings.ToLower(strings.TrimSpace(areaID))
	phrase = strings.ToLower(strings.TrimSpace(phrase))
	// Require explicit room/acoustic-zone metadata (areaKey != "") before
	// suppressing sibling satellites so independent unassigned rooms never
	// interfere with each other (Golden Rule 2).
	if userID == "" || deviceID == "" || areaKey == "" || phrase == "" {
		return true
	}
	if len(phrase) > 64 {
		phrase = phrase[:64]
	}
	if len(deviceID) > 64 {
		deviceID = deviceID[:64]
	}

	hasAcoustic := (snrDB != nil && !math.IsNaN(*snrDB) && !math.IsInf(*snrDB, 0)) ||
		(rmsDB != nil && !math.IsNaN(*rmsDB) && !math.IsInf(*rmsDB, 0))
	ownerKey := userID + "\n" + strings.TrimSpace(orgID)
	// Scope rounds by room when areaID is explicitly set so two people speaking
	// in different rooms never suppress each other.
	roundKey := phrase
	if areaKey != "" {
		roundKey = phrase + "\x00" + areaKey
	}
	quality := wakeCandidateQuality(score, rmsDB, snrDB)
	now := time.Now()

	w.mu.Lock()
	owner := w.owners[ownerKey]
	if owner == nil {
		if len(w.owners) >= maxArbitrationOwners {
			w.evictOldestLocked(now)
		}
		if len(w.owners) >= maxArbitrationOwners {
			w.mu.Unlock()
			// Never reject a spoken turn when capacity is saturated (fail open).
			return true
		}
		owner = &wakeOwnerState{
			devices: make(map[string]time.Time),
			rounds:  make(map[string]*wakeArbitrationRound),
		}
		w.owners[ownerKey] = owner
	}
	owner.lastTouch = now
	w.pruneOwnerLocked(owner, now)
	if _, exists := owner.devices[deviceID]; !exists && len(owner.devices) >= maxDevicesPerOwner {
		evictOldestDeviceLocked(owner)
	}
	owner.devices[deviceID] = now
	knownMultiDevice := len(owner.devices) >= 2

	round := owner.rounds[roundKey]
	if round != nil && round.decided {
		if now.Sub(round.decidedAt) <= wakeLateDuplicateWindow {
			if round.winnerID == deviceID {
				w.mu.Unlock()
				return true
			}
			// Suppress late duplicate only when acoustic evidence is present.
			if hasAcoustic {
				w.mu.Unlock()
				return false
			}
			w.mu.Unlock()
			return true
		}
		delete(owner.rounds, roundKey)
		round = nil
	}

	// Single-device household or no acoustic telemetry and no open round:
	// claim immediately (0 ms) without risking false suppression.
	if round == nil && (!knownMultiDevice || !hasAcoustic) {
		if len(owner.rounds) < maxRoundsPerOwner {
			owner.rounds[roundKey] = &wakeArbitrationRound{
				key:        roundKey,
				winnerID:   deviceID,
				winnerArea: areaKey,
				decided:    true,
				decidedAt:  now,
			}
		}
		w.mu.Unlock()
		return true
	}

	if round == nil && len(owner.rounds) >= maxRoundsPerOwner {
		w.mu.Unlock()
		return true
	}

	cand := &wakeArbitrationCandidate{
		deviceID:    deviceID,
		areaKey:     areaKey,
		quality:     quality,
		hasAcoustic: hasAcoustic,
		arrivedAt:   now,
		done:        make(chan bool, 1),
	}
	if round == nil {
		round = &wakeArbitrationRound{
			key:        roundKey,
			candidates: []*wakeArbitrationCandidate{cand},
		}
		owner.rounds[roundKey] = round
		winDur := w.window
		if winDur <= 0 {
			winDur = wakeArbitrationWindow
		}
		rRef := round
		round.timer = time.AfterFunc(winDur, func() {
			w.finishRound(ownerKey, roundKey, rRef)
		})
	} else {
		replaced := false
		for i, existing := range round.candidates {
			if existing.deviceID == deviceID {
				existing.cancelled = true
				select {
				case existing.done <- false:
				default:
				}
				round.candidates[i] = cand
				replaced = true
				break
			}
		}
		if !replaced {
			round.candidates = append(round.candidates, cand)
		}
	}
	w.mu.Unlock()

	select {
	case won := <-cand.done:
		return won
	case <-ctx.Done():
		// Remove cancelled candidate so a disconnected device never wins and rejects live siblings.
		w.mu.Lock()
		cand.cancelled = true
		if owner := w.owners[ownerKey]; owner != nil && owner.rounds[roundKey] == round && !round.decided {
			kept := round.candidates[:0]
			for _, c := range round.candidates {
				if c != cand && !c.cancelled {
					kept = append(kept, c)
				}
			}
			round.candidates = kept
		}
		w.mu.Unlock()
		return false
	}
}

func (w *wakeArbiter) finishRound(ownerKey, roundKey string, target *wakeArbitrationRound) {
	w.mu.Lock()
	defer w.mu.Unlock()
	owner := w.owners[ownerKey]
	if owner == nil || owner.rounds[roundKey] != target || target.decided {
		return
	}
	var winner *wakeArbitrationCandidate
	anyAcoustic := false
	for _, c := range target.candidates {
		if c.cancelled {
			continue
		}
		if c.hasAcoustic {
			anyAcoustic = true
		}
		if winner == nil ||
			c.quality > winner.quality ||
			(c.quality == winner.quality && c.arrivedAt.Before(winner.arrivedAt)) ||
			(c.quality == winner.quality && c.arrivedAt.Equal(winner.arrivedAt) && c.deviceID < winner.deviceID) {
			winner = c
		}
	}
	if winner == nil {
		// All participating candidates cancelled before election: drop the round
		// instead of leaving an empty-winner round that would reject live wakes.
		delete(owner.rounds, roundKey)
		return
	}
	target.decided = true
	target.decidedAt = time.Now()
	target.winnerID = winner.deviceID
	target.winnerArea = winner.areaKey
	for _, c := range target.candidates {
		if c.cancelled {
			continue
		}
		// Without acoustic telemetry from any candidate, fail open rather than arbitrarily dropping turns.
		won := !anyAcoustic || (winner != nil && c == winner)
		select {
		case c.done <- won:
		default:
		}
	}
	target.candidates = nil
}

func (w *wakeArbiter) pruneOwnerLocked(owner *wakeOwnerState, now time.Time) {
	for id, seen := range owner.devices {
		if now.Sub(seen) > wakeDeviceMemoryTTL {
			delete(owner.devices, id)
		}
	}
	for k, r := range owner.rounds {
		if r.decided && now.Sub(r.decidedAt) > wakeLateDuplicateWindow {
			delete(owner.rounds, k)
		}
	}
}

func evictOldestDeviceLocked(owner *wakeOwnerState) {
	var oldestID string
	var oldest time.Time
	for id, seen := range owner.devices {
		if oldestID == "" || seen.Before(oldest) {
			oldestID, oldest = id, seen
		}
	}
	if oldestID != "" {
		delete(owner.devices, oldestID)
	}
}

func (w *wakeArbiter) ownerHasActiveRoundLocked(owner *wakeOwnerState) bool {
	for _, r := range owner.rounds {
		if !r.decided {
			return true
		}
	}
	return false
}

func (w *wakeArbiter) evictOldestLocked(now time.Time) {
	var oldestKey string
	var oldest time.Time
	for k, st := range w.owners {
		w.pruneOwnerLocked(st, now)
		if w.ownerHasActiveRoundLocked(st) {
			continue
		}
		if now.Sub(st.lastTouch) > wakeDeviceMemoryTTL {
			delete(w.owners, k)
			continue
		}
		if oldestKey == "" || st.lastTouch.Before(oldest) {
			oldestKey, oldest = k, st.lastTouch
		}
	}
	if len(w.owners) >= maxArbitrationOwners && oldestKey != "" {
		delete(w.owners, oldestKey)
	}
}

// wakeCandidateQuality combines acoustic proximity (SNR preferred, else RMS)
// with the on-device detector score into a comparable ranking value.
func wakeCandidateQuality(score float64, rmsDB, snrDB *float64) float64 {
	if math.IsNaN(score) || math.IsInf(score, 0) {
		score = 0
	}
	if score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}
	q := score * 25.0
	switch {
	case snrDB != nil && !math.IsNaN(*snrDB) && !math.IsInf(*snrDB, 0):
		snr := *snrDB
		if snr < -20 {
			snr = -20
		}
		if snr > 60 {
			snr = 60
		}
		q += snr * 2.0
	case rmsDB != nil && !math.IsNaN(*rmsDB) && !math.IsInf(*rmsDB, 0):
		rms := *rmsDB
		if rms < -96 {
			rms = -96
		}
		if rms > 0 {
			rms = 0
		}
		q += rms + 96.0
	}
	return q
}
