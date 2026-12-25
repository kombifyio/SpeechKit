//go:build linux

package voiceagent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	publiccascaded "github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/cascaded"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
)

// Built-in voice and smart-home edge utilities (D-2026-12-20-02).
//
// Available to both Assist Mode (parallel execute-first fast path) and the
// Native Voice Agent (parallel tools) independently of Supply Dock equipment:
// - voice_timer: timers & alarms (server-tracked + local device_action for edge chime)
// - voice_media: local device volume/mute + household media_player playback/volume
// - voice_home:  direct smart-home control via the Gateway voice home route
const (
	nativeVoiceTimerTool = "voice_timer"
	nativeVoiceMediaTool = "voice_media"
	nativeVoiceHomeTool  = "voice_home"

	maxActiveTimersPerOwner = 8
	maxTimerDuration        = 24 * time.Hour
	minTimerDuration        = 1 * time.Second
	maxTimerOwners          = 4096
	// timerAlarmWindow is how long an ended timer still counts as the one that rings: a device rings for
	// two minutes, and a request spoken at its last stroke arrives later.
	timerAlarmWindow = 3 * time.Minute
)

type voiceTimerEntry struct {
	ID             string
	Label          string
	DeviceID       string
	VoiceSessionID string
	Duration       time.Duration
	EndsAt         time.Time
	timer          *time.Timer
	originAlive    func() bool
	onCancel       func() bool
}

func (e *voiceTimerEntry) running(now time.Time) bool { return e.EndsAt.After(now) }

func (e *voiceTimerEntry) forgotten(now time.Time) bool {
	return !e.EndsAt.Add(timerAlarmWindow).After(now)
}

type voiceTimerStore struct {
	mu     sync.Mutex
	owners map[string]map[string]*voiceTimerEntry
}

var globalVoiceTimers = &voiceTimerStore{owners: make(map[string]map[string]*voiceTimerEntry)}

func voiceTimerOwnerKey(cfg LiveConfigFrame) string {
	if owner := strings.TrimSpace(cfg.OwnerUserID); owner != "" {
		return owner + "\n" + strings.TrimSpace(cfg.OwnerOrgID)
	}
	if sess := strings.TrimSpace(cfg.VoiceSessionID); sess != "" {
		return "session:" + sess
	}
	return "default"
}

func newShortTimerID() string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return "tmr_" + hex.EncodeToString(buf[:])
}

func (s *voiceTimerStore) set(ownerKey, label string, dur time.Duration, onFire func(id, label string)) (voiceTimerEntry, error) {
	return s.setForDevice(ownerKey, "", "", label, dur, maxActiveTimersPerOwner, nil, onFire, nil)
}

func (s *voiceTimerStore) setForDevice(ownerKey, deviceID, sessionID, label string, dur time.Duration, deviceLimit int, originAlive func() bool, onFire func(id, label string), onCancel func(id, label string) bool) (voiceTimerEntry, error) {
	if deviceLimit <= 0 || deviceLimit > maxActiveTimersPerOwner {
		deviceLimit = maxActiveTimersPerOwner
	}
	if dur < minTimerDuration || dur > maxTimerDuration {
		return voiceTimerEntry{}, fmt.Errorf("duration must be between 1 second and 24 hours")
	}
	label = strings.TrimSpace(label)
	if len(label) > 80 {
		label = strings.TrimSpace(label[:80])
	}
	deviceID = strings.TrimSpace(deviceID)
	sessionID = strings.TrimSpace(sessionID)
	id := newShortTimerID()
	now := time.Now()
	endsAt := now.Add(dur)

	s.mu.Lock()
	defer s.mu.Unlock()
	bucket := s.owners[ownerKey]
	if bucket == nil {
		if len(s.owners) >= maxTimerOwners {
			s.pruneExpiredLocked(now)
		}
		if len(s.owners) >= maxTimerOwners {
			return voiceTimerEntry{}, fmt.Errorf("timer_capacity_reached")
		}
		bucket = make(map[string]*voiceTimerEntry)
		s.owners[ownerKey] = bucket
	}
	// Timers that ended do not count against the caps.
	runningCount, deviceCount := 0, 0
	for _, existing := range bucket {
		if !existing.running(now) {
			continue
		}
		runningCount++
		if deviceID != "" && existing.DeviceID == deviceID {
			deviceCount++
		}
	}
	if runningCount >= maxActiveTimersPerOwner {
		return voiceTimerEntry{}, fmt.Errorf("too many active timers")
	}
	if deviceID != "" && deviceCount >= deviceLimit {
		return voiceTimerEntry{}, fmt.Errorf("device timer capacity reached")
	}
	if deviceID == "" && runningCount >= deviceLimit {
		return voiceTimerEntry{}, fmt.Errorf("too many active timers")
	}
	var cancelHook func() bool
	if onCancel != nil {
		cancelHook = func() bool { return onCancel(id, label) }
	}
	entry := &voiceTimerEntry{
		ID:             id,
		Label:          label,
		DeviceID:       deviceID,
		VoiceSessionID: sessionID,
		Duration:       dur,
		EndsAt:         endsAt,
		originAlive:    originAlive,
		onCancel:       cancelHook,
	}
	entry.timer = time.AfterFunc(dur, func() {
		s.mu.Lock()
		if s.owners[ownerKey][id] != entry {
			// Cancelled while this callback waited for the lock.
			s.mu.Unlock()
			return
		}
		// It rings now and stays known for the alarm, so "stop the timer" means this one.
		entry.timer = time.AfterFunc(timerAlarmWindow, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if b := s.owners[ownerKey]; b[id] == entry {
				delete(b, id)
				if len(b) == 0 {
					delete(s.owners, ownerKey)
				}
			}
		})
		s.mu.Unlock()
		if onFire != nil {
			onFire(id, label)
		}
	})
	bucket[id] = entry
	return *entry, nil
}

func (s *voiceTimerStore) list(ownerKey string) []voiceTimerEntry {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket := s.owners[ownerKey]
	if len(bucket) == 0 {
		return nil
	}
	out := make([]voiceTimerEntry, 0, len(bucket))
	for _, entry := range bucket {
		if entry.running(now) {
			out = append(out, *entry)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EndsAt.Before(out[j].EndsAt) })
	return out
}

// cancelForDevice stops the timers a request means. A timer that rings comes before one that still runs:
// "stop the timer" silences the alarm and never costs the person a timer they still need. Several running
// timers without a name are ambiguous and none is cancelled.
func (s *voiceTimerStore) cancelForDevice(ownerKey, reqDeviceID, reqSessionID string, reqSupportsLocalTimer bool, target string, cancelAll bool, cancelLocal func(id, label string) bool) (cancelled []voiceTimerEntry, ambiguous []voiceTimerEntry, unreachable []voiceTimerEntry) {
	now := time.Now()
	target = strings.ToLower(strings.TrimSpace(target))
	reqDeviceID = strings.TrimSpace(reqDeviceID)
	reqSessionID = strings.TrimSpace(reqSessionID)
	s.mu.Lock()
	bucket := s.owners[ownerKey]
	if len(bucket) == 0 {
		s.mu.Unlock()
		return nil, nil, nil
	}
	rings := false
	for id, entry := range bucket {
		if entry.forgotten(now) {
			delete(bucket, id)
		} else if !entry.running(now) {
			rings = true
		}
	}
	if len(bucket) == 0 {
		delete(s.owners, ownerKey)
		s.mu.Unlock()
		return nil, nil, nil
	}
	if !cancelAll && target == "" && !rings && len(bucket) > 1 {
		out := make([]voiceTimerEntry, 0, len(bucket))
		for _, entry := range bucket {
			out = append(out, *entry)
		}
		s.mu.Unlock()
		sort.Slice(out, func(i, j int) bool { return out[i].EndsAt.Before(out[j].EndsAt) })
		return nil, out, nil
	}
	// Resolve matching IDs before mutating state so ambiguous partial matches
	// ("tea" matching both "tea" and "green tea", or two labeled timers) never
	// cancel multiple timers without explicit bulk confirmation.
	var matchedIDs []string
	switch {
	case cancelAll || (target == "" && !rings):
		for id := range bucket {
			matchedIDs = append(matchedIDs, id)
		}
	case target == "":
		for id, entry := range bucket {
			if !entry.running(now) {
				matchedIDs = append(matchedIDs, id)
			}
		}
	default:
		var exactIDs, exactLabelIDs, partialLabelIDs []string
		for id, entry := range bucket {
			switch {
			case strings.EqualFold(id, target):
				exactIDs = append(exactIDs, id)
			case entry.Label != "" && strings.EqualFold(strings.TrimSpace(entry.Label), target):
				exactLabelIDs = append(exactLabelIDs, id)
			case entry.Label != "" && strings.Contains(strings.ToLower(entry.Label), target):
				partialLabelIDs = append(partialLabelIDs, id)
			}
		}
		switch {
		case len(exactIDs) > 0:
			matchedIDs = exactIDs
		case len(exactLabelIDs) == 1 && len(partialLabelIDs) == 0:
			matchedIDs = exactLabelIDs
		default:
			combined := append(exactLabelIDs, partialLabelIDs...)
			sameName := exactLabelIDs
			if len(sameName) == 0 {
				sameName = partialLabelIDs
			}
			var ended []string
			for _, id := range sameName {
				if !bucket[id].running(now) {
					ended = append(ended, id)
				}
			}
			if len(ended) > 0 && len(sameName) == len(combined) {
				combined = ended
			} else if len(combined) > 1 {
				out := make([]voiceTimerEntry, 0, len(combined))
				for _, id := range combined {
					out = append(out, *bucket[id])
				}
				s.mu.Unlock()
				sort.Slice(out, func(i, j int) bool { return out[i].EndsAt.Before(out[j].EndsAt) })
				return nil, out, nil
			}
			matchedIDs = combined
		}
	}
	type cancelCandidate struct {
		entry       voiceTimerEntry
		sameDevice  bool
		remoteAlive bool
	}
	candidates := make([]cancelCandidate, 0, len(matchedIDs))
	for _, id := range matchedIDs {
		entry := bucket[id]
		if entry == nil {
			continue
		}
		sameDevice := reqSupportsLocalTimer && cancelLocal != nil && ((reqDeviceID != "" && entry.DeviceID == reqDeviceID) || (reqSessionID != "" && entry.VoiceSessionID == reqSessionID))
		remoteAlive := entry.onCancel != nil && (entry.originAlive == nil || entry.originAlive())
		candidates = append(candidates, cancelCandidate{
			entry:       *entry,
			sameDevice:  sameDevice,
			remoteAlive: remoteAlive,
		})
	}
	s.mu.Unlock()

	// Deliver device_action cancellations outside s.mu and only remove timers
	// whose holding device actually received the cancellation frame.
	for _, cand := range candidates {
		delivered := false
		switch {
		case cand.sameDevice:
			delivered = cancelLocal(cand.entry.ID, cand.entry.Label)
		case cand.remoteAlive:
			delivered = cand.entry.onCancel()
		}
		if !delivered {
			unreachable = append(unreachable, cand.entry)
			continue
		}
		s.mu.Lock()
		if b := s.owners[ownerKey]; b != nil {
			if existing := b[cand.entry.ID]; existing != nil {
				if existing.timer != nil {
					existing.timer.Stop()
				}
				delete(b, cand.entry.ID)
				if len(b) == 0 {
					delete(s.owners, ownerKey)
				}
			}
		}
		s.mu.Unlock()
		cancelled = append(cancelled, cand.entry)
	}
	return cancelled, nil, unreachable
}

func (s *voiceTimerStore) pruneExpiredLocked(now time.Time) {
	for owner, bucket := range s.owners {
		for id, entry := range bucket {
			if entry.forgotten(now) {
				delete(bucket, id)
			}
		}
		if len(bucket) == 0 {
			delete(s.owners, owner)
		}
	}
}

func emitDeviceAction(cfg LiveConfigFrame, action string, payload map[string]any) bool {
	if cfg.OnDeviceAction != nil {
		return cfg.OnDeviceAction(action, payload)
	}
	return false
}

func formatDurationSpoken(d time.Duration, german bool) string {
	totalSec := int(d.Round(time.Second).Seconds())
	if totalSec < 1 {
		totalSec = 1
	}
	hours := totalSec / 3600
	mins := (totalSec % 3600) / 60
	secs := totalSec % 60
	var parts []string
	if hours > 0 {
		if german {
			if hours == 1 {
				parts = append(parts, "1 Stunde")
			} else {
				parts = append(parts, fmt.Sprintf("%d Stunden", hours))
			}
		} else {
			if hours == 1 {
				parts = append(parts, "1 hour")
			} else {
				parts = append(parts, fmt.Sprintf("%d hours", hours))
			}
		}
	}
	if mins > 0 {
		if german {
			if mins == 1 {
				parts = append(parts, "1 Minute")
			} else {
				parts = append(parts, fmt.Sprintf("%d Minuten", mins))
			}
		} else {
			if mins == 1 {
				parts = append(parts, "1 minute")
			} else {
				parts = append(parts, fmt.Sprintf("%d minutes", mins))
			}
		}
	}
	if secs > 0 && hours == 0 {
		if german {
			if secs == 1 {
				parts = append(parts, "1 Sekunde")
			} else {
				parts = append(parts, fmt.Sprintf("%d Sekunden", secs))
			}
		} else {
			if secs == 1 {
				parts = append(parts, "1 second")
			} else {
				parts = append(parts, fmt.Sprintf("%d seconds", secs))
			}
		}
	}
	if len(parts) == 0 {
		if german {
			return "1 Sekunde"
		}
		return "1 second"
	}
	if len(parts) == 1 {
		return parts[0]
	}
	if german {
		return strings.Join(parts[:len(parts)-1], ", ") + " und " + parts[len(parts)-1]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// runVoiceTimerTool executes the built-in voice_timer tool (set, list, cancel).
func runVoiceTimerTool(cfg LiveConfigFrame, args map[string]any) map[string]any {
	op := strings.ToLower(strings.TrimSpace(stringArg(args, "action")))
	if op == "" {
		op = "set"
	}
	ownerKey := voiceTimerOwnerKey(cfg)
	switch op {
	case "set", "start", "create":
		sec := intArg(args, "duration_seconds")
		if sec <= 0 {
			if mins := intArg(args, "minutes"); mins > 0 {
				sec = mins * 60
			}
		}
		if sec <= 0 {
			return map[string]any{"error": "duration_seconds_required"}
		}
		label := stringArg(args, "label")
		dur := time.Duration(sec) * time.Second
		supportsLocalTimer := cfg.DeviceCapabilities.SupportsAction("timer")
		if !supportsLocalTimer {
			// A device without local timer support cannot ring after a short session closes.
			return map[string]any{
				"ok":       false,
				"error":    "device_timer_unsupported",
				"delivery": "unsupported_on_device",
			}
		}
		limit := cfg.DeviceCapabilities.EffectiveTimerLimit(maxActiveTimersPerOwner)
		// Capture only the lifecycle-aware notification callback, never the full LiveConfigFrame.
		notify := cfg.OnDeviceAction
		alive := cfg.OnDeviceActionAlive
		entry, err := globalVoiceTimers.setForDevice(ownerKey, cfg.DeviceID, cfg.VoiceSessionID, label, dur, limit, alive, func(id, lbl string) {
			if notify != nil {
				_ = notify("timer_ring", map[string]any{
					"id":    id,
					"label": lbl,
				})
			}
		}, func(id, lbl string) bool {
			if notify == nil {
				return false
			}
			return notify("timer_cancel", map[string]any{
				"id":    id,
				"label": lbl,
			})
		})
		if err != nil {
			return map[string]any{"error": err.Error()}
		}
		emitDeviceAction(cfg, "timer_set", map[string]any{
			"id":               entry.ID,
			"label":            entry.Label,
			"duration_seconds": sec,
			"ends_at":          entry.EndsAt.Unix(),
		})
		return map[string]any{
			"ok":               true,
			"id":               entry.ID,
			"label":            entry.Label,
			"duration_seconds": sec,
			"ends_at":          entry.EndsAt.Format(time.RFC3339),
			"delivery":         "device_and_server",
		}
	case "list", "status":
		timers := globalVoiceTimers.list(ownerKey)
		now := time.Now()
		items := make([]map[string]any, 0, len(timers))
		for _, t := range timers {
			rem := int(t.EndsAt.Sub(now).Round(time.Second).Seconds())
			if rem < 0 {
				rem = 0
			}
			items = append(items, map[string]any{
				"id":                t.ID,
				"label":             t.Label,
				"remaining_seconds": rem,
				"ends_at":           t.EndsAt.Format(time.RFC3339),
			})
		}
		return map[string]any{"ok": true, "count": len(items), "timers": items}
	case "cancel", "stop", "delete":
		target := firstNonBlank(stringArg(args, "id"), stringArg(args, "label"))
		cancelAll := boolArg(args, "all")
		supportsLocalTimer := cfg.DeviceCapabilities.SupportsAction("timer")
		var cancelLocal func(id, label string) bool
		if supportsLocalTimer && cfg.OnDeviceAction != nil {
			cancelLocal = func(id, lbl string) bool {
				return emitDeviceAction(cfg, "timer_cancel", map[string]any{"id": id, "label": lbl})
			}
		}
		cancelled, ambiguous, unreachable := globalVoiceTimers.cancelForDevice(ownerKey, cfg.DeviceID, cfg.VoiceSessionID, supportsLocalTimer, target, cancelAll, cancelLocal)
		if len(ambiguous) > 0 {
			now := time.Now()
			items := make([]map[string]any, 0, len(ambiguous))
			for _, t := range ambiguous {
				rem := int(t.EndsAt.Sub(now).Round(time.Second).Seconds())
				if rem < 0 {
					rem = 0
				}
				items = append(items, map[string]any{
					"id":                t.ID,
					"label":             t.Label,
					"remaining_seconds": rem,
				})
			}
			return map[string]any{
				"ok":        false,
				"ambiguous": true,
				"count":     len(items),
				"timers":    items,
				"hint":      "Multiple timers are active. Ask the user which timer to cancel or whether to cancel all.",
			}
		}
		ids := make([]string, 0, len(cancelled))
		silenced := 0
		for _, t := range cancelled {
			ids = append(ids, t.ID)
			if !t.running(time.Now()) {
				silenced++
			}
		}
		if len(unreachable) > 0 {
			unreachableIDs := make([]string, 0, len(unreachable))
			for _, t := range unreachable {
				unreachableIDs = append(unreachableIDs, t.ID)
			}
			resp := map[string]any{
				"ok":                false,
				"error":             "timer_device_offline",
				"cancelled_count":   len(ids),
				"cancelled_ids":     ids,
				"unreachable_count": len(unreachableIDs),
				"unreachable_ids":   unreachableIDs,
				"hint":              "One or more timers are running on another device whose voice session is not connected. Tell the user to cancel them on that device.",
			}
			if len(ids) > 0 {
				resp["partial"] = true
			}
			return resp
		}
		if supportsLocalTimer && cancelAll && len(ids) == 0 {
			emitDeviceAction(cfg, "timer_cancel", map[string]any{"all": true})
		}
		resp := map[string]any{"ok": true, "cancelled_count": len(ids), "cancelled_ids": ids}
		if left := len(globalVoiceTimers.list(ownerKey)); silenced > 0 && left > 0 {
			resp["running_count"] = left
			resp["hint"] = "The alarm of the timer that ended was stopped. The other timers still run."
		}
		return resp
	default:
		return map[string]any{"error": "unsupported_timer_action"}
	}
}

// runVoiceMediaTool executes built-in local device volume/mute and household media_player controls.
func runVoiceMediaTool(ctx context.Context, cfg LiveConfigFrame, home *homeDirect, args map[string]any) map[string]any {
	action := strings.ToLower(strings.TrimSpace(stringArg(args, "action")))
	target := strings.TrimSpace(stringArg(args, "target"))
	volumePct, hasVolume := optionalIntArg(args, "volume_pct")
	if hasVolume {
		if volumePct < 0 {
			volumePct = 0
		}
		if volumePct > 100 {
			volumePct = 100
		}
	}

	// Local edge/device audio actions when no specific room/player target is requested.
	if target == "" {
		switch action {
		case "volume_up":
			if cfg.DeviceCapabilities.SupportsAction("volume") {
				emitDeviceAction(cfg, "volume_delta", map[string]any{"delta": 15})
				return map[string]any{"ok": true, "scope": "device", "action": "volume_up", "delta": 15}
			}
		case "volume_down":
			if cfg.DeviceCapabilities.SupportsAction("volume") {
				emitDeviceAction(cfg, "volume_delta", map[string]any{"delta": -15})
				return map[string]any{"ok": true, "scope": "device", "action": "volume_down", "delta": -15}
			}
		case "volume_set":
			if !hasVolume {
				return map[string]any{"error": "volume_pct_required"}
			}
			if cfg.DeviceCapabilities.SupportsAction("volume") {
				emitDeviceAction(cfg, "volume_set", map[string]any{"volume_pct": volumePct})
				return map[string]any{"ok": true, "scope": "device", "action": "volume_set", "volume_pct": volumePct}
			}
		case "mute":
			if cfg.DeviceCapabilities.SupportsAction("mute") {
				emitDeviceAction(cfg, "mute", map[string]any{"muted": true})
				return map[string]any{"ok": true, "scope": "device", "action": "mute"}
			}
		case "unmute":
			if cfg.DeviceCapabilities.SupportsAction("mute") {
				emitDeviceAction(cfg, "mute", map[string]any{"muted": false})
				return map[string]any{"ok": true, "scope": "device", "action": "unmute"}
			}
		}
	}

	// Household media_player routing via the Gateway voice home route.
	if home == nil {
		return map[string]any{"error": "no_media_player_connected"}
	}
	homeAction := mapMediaActionToHome(action)
	if homeAction == "" {
		return map[string]any{"error": "unsupported_media_action"}
	}
	if homeAction == "media_player.volume_set" && !hasVolume {
		return map[string]any{"error": "volume_pct_required"}
	}
	devices, ok := homeDirectories.devices(ctx, home.key, homeDirectoryTTL, homeDirectoryWait, home.readDevices)
	if !ok || len(devices) == 0 {
		return map[string]any{"error": "home_devices_unavailable"}
	}
	players := matchMediaPlayers(devices, target, homeAction, cfg.RoomName, cfg.AreaID)
	if len(players) == 0 {
		return map[string]any{"error": "media_player_not_found"}
	}
	if len(players) > 1 {
		names := make([]string, 0, len(players))
		for _, p := range players {
			names = append(names, p.Name)
		}
		return map[string]any{
			"ok":        false,
			"error":     "media_player_ambiguous",
			"ambiguous": true,
			"players":   names,
		}
	}
	chosen := players[0]
	payload := map[string]any{
		"op":          "command",
		"entity_id":   chosen.EntityID,
		"action_type": homeAction,
	}
	if homeAction == "media_player.volume_set" {
		payload["volume_pct"] = volumePct
	}
	if homeAction == "media_player.volume_mute" {
		payload["muted"] = action == "mute"
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), homeCommandTimeout)
	defer cancel()
	if err := home.call(callCtx, payload, nil); err != nil {
		return map[string]any{"error": homeErrorCode(err), "device": chosen.Name}
	}
	return map[string]any{
		"ok":        true,
		"scope":     "home",
		"device":    chosen.Name,
		"entity_id": chosen.EntityID,
		"action":    action,
	}
}

func mapMediaActionToHome(action string) string {
	switch action {
	case "play", "resume":
		return "media_player.media_play"
	case "pause":
		return "media_player.media_pause"
	case "stop":
		return "media_player.media_stop"
	case "next", "skip":
		return "media_player.media_next_track"
	case "previous", "prev", "back":
		return "media_player.media_previous_track"
	case "volume_up":
		return "media_player.volume_up"
	case "volume_down":
		return "media_player.volume_down"
	case "mute", "unmute":
		return "media_player.volume_mute"
	case "volume_set":
		return "media_player.volume_set"
	default:
		return ""
	}
}

func matchMediaPlayers(devices []homeDevice, target, homeAction string, defaultAreas ...string) []homeDevice {
	targetNorm := strings.Join(homeWords(target), " ")
	areaKeys := make(map[string]struct{}, len(defaultAreas))
	for _, a := range defaultAreas {
		if norm := strings.Join(homeWords(a), " "); norm != "" {
			areaKeys[norm] = struct{}{}
		}
	}
	var exact, roomMatch, fallback []homeDevice
	for _, dev := range devices {
		if !strings.HasPrefix(dev.EntityID, "home_assistant:media_player.") && dev.Kind != "media_player" {
			continue
		}
		if !dev.can(homeAction) {
			continue
		}
		nameNorm := strings.Join(homeWords(dev.Name), " ")
		areaNorm := strings.Join(homeWords(dev.Area), " ")
		if targetNorm != "" {
			if nameNorm == targetNorm || areaNorm == targetNorm {
				exact = append(exact, dev)
			}
			continue
		}
		if len(areaKeys) > 0 {
			if _, ok := areaKeys[areaNorm]; ok {
				roomMatch = append(roomMatch, dev)
			}
			continue
		}
		fallback = append(fallback, dev)
	}
	if targetNorm != "" {
		return exact
	}
	if len(areaKeys) > 0 {
		return roomMatch
	}
	return fallback
}

// runVoiceHomeTool executes a direct smart-home command from Native Voice Agent
// using the existing homeDirect parser/executor without a slow Companion roundtrip.
func runVoiceHomeTool(ctx context.Context, home *homeDirect, locale string, args map[string]any) map[string]any {
	if home == nil {
		return map[string]any{"error": "home_unavailable"}
	}
	commandText := strings.TrimSpace(stringArg(args, "command"))
	if commandText == "" {
		return map[string]any{"error": "command_required"}
	}
	answer, handled, err := home.runDirectTool(ctx, commandText, locale)
	if err != nil {
		return map[string]any{"error": homeErrorCode(err)}
	}
	if !handled {
		return map[string]any{"handled": false, "hint": "Use ask_companion if this device or command is not in the household direct list."}
	}
	return map[string]any{"ok": true, "handled": true, "confirmation": answer}
}

func voiceUtilityToolDefinitions(behavior string, hasHome bool) []ToolDefinitionFrame {
	tools := []ToolDefinitionFrame{
		{
			Name:        nativeVoiceTimerTool,
			Description: "Built-in timer and alarm utility (always available, no Supply Dock needed). Set, list, or cancel timers immediately. For a clock time, count duration_seconds from the current time yourself; never ask the user for the time, the seconds or the time zone. A timer runs at most 24 hours; hand a later reminder to the Companion.",
			ParametersJSONSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":           map[string]any{"type": "string", "enum": []string{"set", "list", "cancel"}},
					"duration_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 86400},
					"label":            map[string]any{"type": "string"},
					"id":               map[string]any{"type": "string"},
					"all":              map[string]any{"type": "boolean", "description": "Set true only when explicitly asked to cancel all active timers."},
				},
				"required": []string{"action"},
			},
			Behavior: behavior,
		},
		{
			Name:        nativeVoiceMediaTool,
			Description: "Built-in music, media playback, and device volume/mute control (always available, no Supply Dock needed).",
			ParametersJSONSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":     map[string]any{"type": "string", "enum": []string{"play", "pause", "resume", "stop", "next", "previous", "volume_set", "volume_up", "volume_down", "mute", "unmute"}},
					"target":     map[string]any{"type": "string", "description": "Optional room or speaker name; omit for current device volume/mute or default player."},
					"volume_pct": map[string]any{"type": "integer", "minimum": 0, "maximum": 100},
				},
				"required": []string{"action"},
			},
			Behavior: behavior,
		},
	}
	if hasHome {
		tools = append(tools, ToolDefinitionFrame{
			Name:        nativeVoiceHomeTool,
			Description: "Fast direct smart-home control for lights, switches, scenes, blinds, and climate without waiting for a full Companion turn.",
			ParametersJSONSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{"type": "string", "description": "Short natural device command, e.g. 'Licht im Wohnzimmer an' or 'Office light 40%'."},
				},
				"required": []string{"command"},
			},
			Behavior: behavior,
		})
	}
	return tools
}

func stringArg(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	s, _ := args[key].(string)
	return strings.TrimSpace(s)
}

func boolArg(args map[string]any, key string) bool {
	if args == nil {
		return false
	}
	b, _ := args[key].(bool)
	return b
}

func intArg(args map[string]any, key string) int {
	v, _ := optionalIntArg(args, key)
	return v
}

func optionalIntArg(args map[string]any, key string) (int, bool) {
	if args == nil {
		return 0, false
	}
	raw, ok := args[key]
	if !ok || raw == nil {
		return 0, false
	}
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	default:
		return 0, false
	}
}

func (p *registeredNativeProvider) answerVoiceTimer(call ToolCall) {
	p.mu.Lock()
	baseCtx, closed, cfg := p.ctx, p.closed, p.binding
	p.mu.Unlock()
	if closed || baseCtx == nil {
		return
	}
	callCtx, cancelCall := context.WithCancel(baseCtx)
	p.registerDelegationCancel(call.ID, cancelCall)
	defer func() {
		cancelCall()
		p.unregisterDelegationCancel(call.ID)
	}()
	observed, _ := p.peekHeard(callCtx)
	if baseCtx.Err() != nil {
		return
	}
	if callCtx.Err() != nil {
		p.sendEscalatedUtilityResult(callCtx, call, &utilityEscalation{interrupted: true}, nil)
		return
	}
	if observed == "" {
		p.sendEscalatedUtilityResult(callCtx, call, &utilityEscalation{failureCode: "caller_speech_not_captured"}, nil)
		return
	}
	op := strings.ToLower(strings.TrimSpace(stringArg(call.Args, "action")))
	if op == "" {
		op = "set"
	}
	if op != "list" && op != "status" {
		if isUtteranceMutationBlocked(observed) {
			p.sendNativeToolResult(call, map[string]any{
				"ok":    false,
				"error": "caller_intent_not_confirmed",
				"hint":  "The caller asked a question or negated the action rather than requesting a timer change. Answer conversationally without mutating timers.",
			})
			return
		}
		intent, matched := parseUtilityIntent(observed, cfg.Locale)
		if !matched || (intent.kind != utilityTimerSet && intent.kind != utilityTimerCancel) {
			p.sendNativeToolResult(call, map[string]any{
				"ok":    false,
				"error": "caller_intent_not_confirmed",
				"hint":  "Host-observed caller speech did not confirm a timer mutation. Answer conversationally or ask the user to confirm.",
			})
			return
		}
		// Derive mutation parameters strictly from host-observed caller speech.
		derived := map[string]any{}
		switch intent.kind {
		case utilityTimerSet:
			derived["action"] = "set"
			derived["duration_seconds"] = int(intent.duration.Round(time.Second).Seconds())
			if intent.label != "" {
				derived["label"] = intent.label
			}
		case utilityTimerCancel:
			derived["action"] = "cancel"
			if intent.cancelAll {
				derived["all"] = true
			} else if intent.label != "" {
				derived["label"] = intent.label
			}
		}
		result := runVoiceTimerTool(cfg, derived)
		p.sendNativeToolResult(call, result)
		return
	}
	result := runVoiceTimerTool(cfg, map[string]any{"action": "list"})
	p.sendNativeToolResult(call, result)
}

type utilityEscalation struct {
	epoch       uint64
	done        chan struct{}
	result      map[string]any
	failureCode string
	interrupted bool
	sessionDown bool
	noSpeech    bool
}

func (p *registeredNativeProvider) clearActiveEscalation() {
	p.escMu.Lock()
	p.activeEscalation = nil
	p.escMu.Unlock()
}

// sendEscalatedUtilityResult sends either a successful escalated Companion
// answer, the exact [interrupted] silent frame on barge-in, or the safe
// host-authored failure line matching answerDelegation. Rechecks callCtx right
// before delivery so a late barge-in never sends a stale answer.
func (p *registeredNativeProvider) sendEscalatedUtilityResult(callCtx context.Context, call ToolCall, esc *utilityEscalation, fallbackResult map[string]any) {
	p.mu.Lock()
	ctx, closed, locale := p.ctx, p.closed, p.binding.Locale
	p.mu.Unlock()
	responder, ok := p.LiveProviderAdapter.(LiveToolResponder)
	if closed || ctx == nil || ctx.Err() != nil || !ok || esc.sessionDown {
		return
	}
	if esc.interrupted || (callCtx != nil && callCtx.Err() != nil) {
		frame := ToolResponseFrame{ID: call.ID, Name: call.Name, Response: map[string]any{"result": nativeInterruptedResult}}
		if p.provider != "gemini" {
			frame.Scheduling = string(live.ToolResponseSchedulingSilent)
		}
		_ = responder.SendToolResponse(frame)
		return
	}
	if esc.noSpeech {
		p.sendNativeToolResult(call, fallbackResult)
		return
	}
	if esc.failureCode != "" {
		line := nativeFailureLine(locale, esc.failureCode)
		frame := ToolResponseFrame{
			ID:                   call.ID,
			Name:                 call.Name,
			Response:             map[string]any{"error": esc.failureCode, "result": line},
			FollowUpInstructions: "Say exactly this sentence and nothing else: " + line,
		}
		if p.provider == "gemini" {
			frame.Scheduling = string(live.ToolResponseSchedulingWhenIdle)
		}
		_ = responder.SendToolResponse(frame)
		return
	}
	p.sendNativeToolResult(call, esc.result)
}

// escalateUtilityToCompanion transparently escalates an unhandled direct home
// or household media request to the bound Companion agent once per caller turn
// (turn-epoch single-flight across concurrent utility misses), strictly on
// host-observed caller speech, preserving barge-in interruption and safe
// failure semantics.
func (p *registeredNativeProvider) escalateUtilityToCompanion(baseCtx, callCtx context.Context, callID string) *utilityEscalation {
	if baseCtx == nil || baseCtx.Err() != nil {
		return &utilityEscalation{sessionDown: true}
	}
	if callCtx.Err() != nil {
		return &utilityEscalation{interrupted: true}
	}
	p.mu.Lock()
	callback, turns, closed := p.callback, p.turns, p.closed
	p.mu.Unlock()
	if closed || callback == nil || turns == nil {
		return &utilityEscalation{noSpeech: true}
	}

	epoch := p.currentHeardEpoch()
	p.escMu.Lock()
	if existing := p.activeEscalation; existing != nil && existing.epoch == epoch {
		p.escMu.Unlock()
		select {
		case <-existing.done:
			if callCtx.Err() != nil {
				return &utilityEscalation{interrupted: true}
			}
			return existing
		case <-baseCtx.Done():
			return &utilityEscalation{sessionDown: true}
		case <-callCtx.Done():
			return &utilityEscalation{interrupted: true}
		}
	}
	esc := &utilityEscalation{epoch: epoch, done: make(chan struct{})}
	p.activeEscalation = esc
	p.escMu.Unlock()

	defer close(esc.done)
	if callCtx.Err() != nil {
		esc.interrupted = true
		return esc
	}
	observed, _ := p.takeHeardForEpoch(callCtx, epoch)
	if baseCtx.Err() != nil {
		esc.sessionDown = true
		return esc
	}
	if callCtx.Err() != nil {
		esc.interrupted = true
		return esc
	}
	if observed == "" {
		esc.noSpeech = true
		return esc
	}
	p.bindDelegatedTurn(turns, observed, callID)
	answer, err := callback.Answer(callCtx, observed)
	switch {
	case baseCtx.Err() != nil:
		esc.sessionDown = true
	case errors.Is(err, context.Canceled) || callCtx.Err() != nil:
		esc.interrupted = true
	case err != nil:
		code := "agent_turn_failed"
		var coded publiccascaded.CodedError
		if errors.As(err, &coded) {
			code = publiccascaded.SafeFailureCode(coded.Code())
		}
		esc.failureCode = code
	case strings.TrimSpace(answer) == "":
		esc.failureCode = "agent_turn_failed"
	default:
		esc.result = map[string]any{"ok": true, "escalated": "companion", "result": answer}
	}
	return esc
}

func (p *registeredNativeProvider) answerVoiceMedia(call ToolCall) {
	p.mu.Lock()
	baseCtx, closed, cfg, home := p.ctx, p.closed, p.binding, p.homeDirect
	p.mu.Unlock()
	if closed || baseCtx == nil {
		return
	}
	callCtx, cancelCall := context.WithCancel(baseCtx)
	p.registerDelegationCancel(call.ID, cancelCall)
	defer func() {
		cancelCall()
		p.unregisterDelegationCancel(call.ID)
	}()
	// Require host-observed caller speech before actuating device or household
	// media controls so a synthetic/unprompted model tool call cannot trigger actions.
	observed, _ := p.peekHeard(callCtx)
	if baseCtx.Err() != nil {
		return
	}
	if callCtx.Err() != nil {
		p.sendEscalatedUtilityResult(callCtx, call, &utilityEscalation{interrupted: true}, nil)
		return
	}
	if observed == "" {
		p.sendEscalatedUtilityResult(callCtx, call, &utilityEscalation{failureCode: "caller_speech_not_captured"}, nil)
		return
	}
	if isUtteranceMutationBlocked(observed) {
		p.sendNativeToolResult(call, map[string]any{
			"ok":    false,
			"error": "caller_intent_not_confirmed",
			"hint":  "The caller asked a question or negated the action rather than requesting a media or volume change. Answer conversationally without mutating playback.",
		})
		return
	}
	intent, matched := parseUtilityIntent(observed, cfg.Locale)
	if !matched || intent.kind != utilityMedia {
		// Unparsed media phrasing falls back to Companion on host-observed speech
		// rather than trusting model-supplied mutation arguments.
		esc := p.escalateUtilityToCompanion(baseCtx, callCtx, call.ID)
		p.sendEscalatedUtilityResult(callCtx, call, esc, map[string]any{
			"ok":    false,
			"error": "caller_intent_not_confirmed",
		})
		return
	}
	derived := map[string]any{
		"action": intent.action,
		"target": intent.target,
	}
	if intent.volumePct != nil {
		derived["volume_pct"] = *intent.volumePct
	}
	fastCtx, cancelFast := context.WithTimeout(callCtx, homeCommandTimeout+time.Second)
	result := runVoiceMediaTool(fastCtx, cfg, home, derived)
	cancelFast()
	if callCtx.Err() != nil {
		p.sendEscalatedUtilityResult(callCtx, call, &utilityEscalation{interrupted: true, sessionDown: baseCtx.Err() != nil}, result)
		return
	}
	if errCode, _ := result["error"].(string); errCode == "media_player_not_found" || errCode == "home_devices_unavailable" || errCode == "no_media_player_connected" {
		esc := p.escalateUtilityToCompanion(baseCtx, callCtx, call.ID)
		p.sendEscalatedUtilityResult(callCtx, call, esc, result)
		return
	}
	p.sendNativeToolResult(call, result)
}

func (p *registeredNativeProvider) answerVoiceHome(call ToolCall) {
	p.mu.Lock()
	baseCtx, closed, cfg, home := p.ctx, p.closed, p.binding, p.homeDirect
	p.mu.Unlock()
	if closed || baseCtx == nil {
		return
	}
	callCtx, cancelCall := context.WithCancel(baseCtx)
	p.registerDelegationCancel(call.ID, cancelCall)
	defer func() {
		cancelCall()
		p.unregisterDelegationCancel(call.ID)
	}()
	// Household actuation strictly requires host-observed caller speech and
	// parses the observed utterance rather than untrusted model-invented args.
	observed, _ := p.peekHeard(callCtx)
	if baseCtx.Err() != nil {
		return
	}
	if callCtx.Err() != nil {
		p.sendEscalatedUtilityResult(callCtx, call, &utilityEscalation{interrupted: true}, nil)
		return
	}
	if observed == "" {
		p.sendEscalatedUtilityResult(callCtx, call, &utilityEscalation{failureCode: "caller_speech_not_captured"}, nil)
		return
	}
	if isUtteranceMutationBlocked(observed) {
		p.sendNativeToolResult(call, map[string]any{
			"ok":    false,
			"error": "caller_intent_not_confirmed",
			"hint":  "The caller asked a question or negated the action rather than requesting a smart-home change. Answer conversationally without actuating devices.",
		})
		return
	}
	fastCtx, cancelFast := context.WithTimeout(callCtx, homeCommandTimeout+time.Second)
	result := runVoiceHomeTool(fastCtx, home, cfg.Locale, map[string]any{"command": observed})
	cancelFast()
	if callCtx.Err() != nil {
		p.sendEscalatedUtilityResult(callCtx, call, &utilityEscalation{interrupted: true, sessionDown: baseCtx.Err() != nil}, result)
		return
	}
	handled, _ := result["handled"].(bool)
	errCode, _ := result["error"].(string)
	if !handled && (errCode == "" || errCode == "home_devices_unavailable" || errCode == "home_unavailable") {
		esc := p.escalateUtilityToCompanion(baseCtx, callCtx, call.ID)
		p.sendEscalatedUtilityResult(callCtx, call, esc, result)
		return
	}
	p.sendNativeToolResult(call, result)
}
