//go:build linux

package voiceagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	publiccascaded "github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/cascaded"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/a2a"
)

// Direct home commands of an Assist turn.
//
// "Licht an" should switch the light within a second of the person falling silent. A turn of a one-shot (Assist)
// session whose transcript is a spoken home command that names the household's devices without doubt (home_intent.go)
// runs that command on the Gateway's voice home route and answers with one short confirmation; the agent never sees it.
// Everything else, and everything this path is unsure about (an unknown name, no device list yet, a question, another
// language), goes to the agent unchanged. Several rooms that fit are asked about once. The route acts as the person,
// with the same single-use turn proof and capability lease as the agent's own turns: this path adds no authority, and
// a refused or failed command is said as such, never retried and never handed to the agent to try again.

const (
	// homeDirectoryTTL is how long a household's device list serves absolute commands ("an", "aus", "auf 30 Prozent").
	homeDirectoryTTL = 10 * time.Minute
	// homeLevelTTL is how old a device list may be for "heller" and "dunkler", which step from the current brightness.
	homeLevelTTL = 90 * time.Second
	// homeDirectoryWait is how long a turn waits for a device list still being read before it goes to the agent.
	homeDirectoryWait = 700 * time.Millisecond
	// homeDirectoryRead bounds one device list read.
	homeDirectoryRead = 4 * time.Second
	// homeCommandTimeout bounds one device command.
	homeCommandTimeout = 4 * time.Second
	// homeQuestionTTL is how long the answer to "which room?" is awaited.
	homeQuestionTTL   = 30 * time.Second
	homeResponseLimit = 96 * 1024
	homeDirectoryCap  = 2048
)

// homeDirectories holds the device lists of the people this process serves, keyed by person and route.
var homeDirectories = &homeDirectoryCache{entries: map[string]*homeDirectoryEntry{}}

type homeDirectoryCache struct {
	mu      sync.Mutex
	entries map[string]*homeDirectoryEntry
}

type homeDirectoryEntry struct {
	devices []homeDevice // never changed in place: a command stores a changed copy
	read    time.Time    // start of the last successful read
	changed time.Time    // a command invalidated previously read levels
	loading chan struct{}
	failed  time.Time // the last read failed: no new read before backoff has passed
	backoff time.Duration
}

func (entry *homeDirectoryEntry) fresh(maxAge time.Duration) bool {
	return !entry.read.IsZero() && time.Since(entry.read) < maxAge &&
		(maxAge != homeLevelTTL || !entry.changed.After(entry.read))
}

func homeDirectoryKey(cfg LiveConfigFrame) string {
	sum := sha256.Sum256([]byte(cfg.OwnerUserID + "\n" + cfg.OwnerOrgID + "\n" + cfg.HomeEndpoint))
	return hex.EncodeToString(sum[:])
}

// refresh starts one background read unless one runs or the list was read within fresh.
func (c *homeDirectoryCache) refresh(key string, fresh time.Duration, read func(context.Context) ([]homeDevice, error)) chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if entry == nil {
		if len(c.entries) >= homeDirectoryCap {
			c.evictOldestLocked()
		}
		entry = &homeDirectoryEntry{}
		c.entries[key] = entry
	}
	if entry.loading != nil {
		return entry.loading
	}
	if entry.fresh(fresh) {
		return nil
	}
	if !entry.failed.IsZero() && time.Since(entry.failed) < entry.backoff {
		return nil
	}
	loading := make(chan struct{})
	entry.loading = loading
	go func() {
		started := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), homeDirectoryRead)
		devices, err := read(ctx)
		cancel()
		c.mu.Lock()
		if err == nil {
			entry.devices, entry.read, entry.failed = prepareHomeDevices(devices), started, time.Time{}
		} else {
			if errors.Is(err, errHomeListPartial) || errors.Is(err, errHomeSourceUnavailable) {
				// A stale list no longer proves a unique match.
				entry.devices, entry.read = nil, time.Time{}
			}
			entry.failed, entry.backoff = time.Now(), homeReadBackoff(err)
			slog.Info("voiceagent: home device list unavailable", "event", "home_direct_directory", "outcome", homeErrorCode(err))
		}
		entry.loading = nil
		c.mu.Unlock()
		close(loading)
	}()
	return loading
}

// homeReadBackoff is how long a failed read keeps the direct path off for a person: long when the home said no (no
// household, no device), short when it could not answer.
func homeReadBackoff(err error) time.Duration {
	if errors.Is(err, errHomeListPartial) {
		return homeDirectoryTTL
	}
	var route *homeRouteError
	if errors.As(err, &route) {
		switch {
		case route.status == http.StatusBadRequest || route.status == http.StatusNotFound || route.status == http.StatusConflict:
			return homeDirectoryTTL
		case route.status < 500:
			return 2 * time.Minute
		}
	}
	return 30 * time.Second
}

func (c *homeDirectoryCache) evictOldestLocked() {
	var oldestKey string
	var oldest time.Time
	for key, entry := range c.entries {
		if entry.loading == nil && (oldestKey == "" || entry.read.Before(oldest)) {
			oldestKey, oldest = key, entry.read
		}
	}
	if oldestKey != "" {
		delete(c.entries, oldestKey)
	}
}

// current returns the device list held for key when it was read within maxAge. It never reads the home.
func (c *homeDirectoryCache) current(key string, maxAge time.Duration) ([]homeDevice, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if entry == nil || !entry.fresh(maxAge) {
		return nil, false
	}
	return entry.devices, true
}

// devices returns a device list read within maxAge, waiting up to wait for a read under way.
func (c *homeDirectoryCache) devices(ctx context.Context, key string, maxAge, wait time.Duration,
	read func(context.Context) ([]homeDevice, error)) ([]homeDevice, bool) {
	if devices, ok := c.current(key, maxAge); ok {
		return devices, true
	}
	loading := c.refresh(key, maxAge, read)
	if loading == nil {
		return c.current(key, maxAge)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-loading:
		return c.current(key, maxAge)
	case <-timer.C:
	case <-ctx.Done():
	}
	return nil, false
}

// Keep confirmed state only. An accepted or ambiguous command invalidates
// the previous level so a subsequent "brighter" cannot start from a guess.
func (c *homeDirectoryCache) update(key string, changes map[string]string) {
	if len(changes) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if entry == nil {
		return
	}
	devices := append([]homeDevice(nil), entry.devices...)
	for i := range devices {
		if state, changed := changes[devices[i].EntityID]; changed {
			devices[i].State = state
			devices[i].BrightnessPct = nil
		}
	}
	entry.devices = devices
	// Absolute commands can still use the directory. Only a relative
	// command needs a level read that began after this acknowledgement.
	entry.changed = time.Now()
}

// homeDirect is one voice session's direct home path.
type homeDirect struct {
	cfg    LiveConfigFrame
	secret string
	key    string
	client *http.Client

	mu       sync.Mutex
	turn     uint64 // counts turns: a turn that another one overtook leaves no state behind
	pending  *homePending
	timing   map[string]int64
	asked    bool // the previous turn asked "which room?"; a second question goes to the agent
	answered bool // the last turn was this path's
}

// errHomeSuperseded ends a turn that a later turn of the same session overtook before it acted. It is a cancellation:
// the caller says nothing for it.
var errHomeSuperseded = fmt.Errorf("voiceagent: home turn superseded: %w", context.Canceled)

// homePending is a command that waits for the answer to "which room?".
type homePending struct {
	intent homeIntent
	groups []homeGroup
	asked  time.Time
}

// newHomeDirect returns the session's direct home path, or nil when the session is not a registered agent session
// with the Gateway's voice home route. It starts reading the household's devices when the session is one-shot.
func newHomeDirect(cfg LiveConfigFrame, secret string) *homeDirect {
	if cfg.HomeEndpoint == "" || secret == "" || cfg.AgentTargetID == "" || cfg.DirectEndpoint != nil ||
		cfg.TurnReceiptStart != nil || cfg.Conversation == nil || cfg.OwnerUserID == "" {
		return nil
	}
	c := voiceGatewayClient(homeCommandTimeout + time.Second)
	h := &homeDirect{cfg: cfg, secret: secret, key: homeDirectoryKey(cfg), client: &c}
	if h.oneShot() {
		// The person is still speaking: the list is usually there before the transcript is.
		homeDirectories.refresh(h.key, 15*time.Second, h.readDevices)
	}
	return h
}

// newHomeDirectForNative returns a homeDirect handle for Native Voice Agent
// built-in voice_home and voice_media tools (works in conversation mode too).
func newHomeDirectForNative(cfg LiveConfigFrame, secret string) *homeDirect {
	if cfg.HomeEndpoint == "" || secret == "" || cfg.AgentTargetID == "" || cfg.DirectEndpoint != nil || cfg.OwnerUserID == "" {
		return nil
	}
	c := voiceGatewayClient(homeCommandTimeout + time.Second)
	h := &homeDirect{cfg: cfg, secret: secret, key: homeDirectoryKey(cfg), client: &c}
	homeDirectories.refresh(h.key, 15*time.Second, h.readDevices)
	return h
}

// A handled turn is never delegated again, even if its outcome is uncertain.
type homeResult struct {
	text   string
	status string
}

// runDirectTool executes a spoken smart-home command from Native Voice Agent
// without requiring one-shot Assist mode or sharing Assist turn supersession.
// Independent parallel Native tool calls cancel only via their own ctx.
func (h *homeDirect) runDirectTool(ctx context.Context, utterance, locale string, warmOnly bool) (homeResult, error) {
	if h == nil {
		return homeResult{}, nil
	}
	if err := ctx.Err(); err != nil {
		return homeResult{}, err
	}
	start := time.Now()
	timing := map[string]int64{}
	german, ok := homeLanguage(locale)
	if !ok {
		return homeResult{}, nil
	}
	intent, ok := parseHomeIntent(utterance)
	if !ok {
		return homeResult{}, nil
	}
	var devices []homeDevice
	if warmOnly {
		devices, ok = homeDirectories.current(h.key, homeListMaxAge(intent))
	} else {
		devices, ok = homeDirectories.devices(ctx, h.key, homeListMaxAge(intent), homeDirectoryWait, h.readDevices)
	}
	timing["home_directory_ms"] = time.Since(start).Milliseconds()
	if err := ctx.Err(); err != nil {
		return homeResult{}, err
	}
	if !ok || len(devices) == 0 {
		return homeResult{}, nil
	}
	resolution, ok := resolveHomeIntentInArea(intent, devices, h.cfg.RoomName, h.cfg.AreaID)
	if !ok || resolution.plan == nil || len(resolution.question) > 0 {
		return homeResult{}, nil
	}
	return h.executePlan(ctx, 0, false, resolution.plan, german, start, timing, "native_tool")
}

func (h *homeDirect) oneShot() bool {
	return h.cfg.Conversation != nil && h.cfg.Conversation.Snapshot().Mode == "oneshot"
}

// homeOpenEnd are words a spoken command does not end on: an article, a preposition or a conjunction leaves the
// sentence open ("Licht an im ...", "turn on the ..."). "ein" is not one: "Schalte das Licht ein" ends on it.
var homeOpenEnd = map[string]bool{"das": true, "die": true, "der": true, "den": true, "dem": true, "des": true,
	"im": true, "in": true, "ins": true, "am": true, "vom": true, "von": true, "beim": true, "bei": true, "fuer": true,
	"eine": true, "einen": true, "und": true, "oder": true, "the": true, "a": true, "of": true, "to": true,
	"and": true, "or": true, "my": true, "our": true}

// homeLanguage reports whether this path serves a turn's language, and whether it answers in German.
func homeLanguage(locale string) (german, ok bool) {
	locale = strings.ToLower(locale)
	german = strings.HasPrefix(locale, "de")
	return german, german || strings.HasPrefix(locale, "en")
}

// homeListMaxAge is how old a device list may be for an intent: "heller" and "dunkler" step from the current level.
func homeListMaxAge(intent homeIntent) time.Duration {
	if intent.verb == homeVerbBrighter || intent.verb == homeVerbDimmer {
		return homeLevelTTL
	}
	return homeDirectoryTTL
}

// complete reports whether the words of an Assist turn heard so far are a home command this path would run as they
// stand: it parses, and the device list already held resolves it to commands, not to a question. When the person
// pauses, the turn asks the recogniser for the words so far and asks complete about them, so a complete command ends
// the turn after a short silence instead of the full end-of-speech wait (recognition_router.go). It never reads the
// home and never waits; whatever it calls complete still goes through answer on the turn's final transcript.
func (h *homeDirect) complete(utterance, locale string) bool {
	if h == nil || !h.oneShot() {
		return false
	}
	if _, ok := homeLanguage(locale); !ok {
		return false
	}
	intent, ok := parseHomeIntent(utterance)
	if !ok {
		return false
	}
	devices, ok := homeDirectories.current(h.key, homeListMaxAge(intent))
	if !ok || len(devices) == 0 {
		return false
	}
	resolution, ok := resolveHomeIntentInArea(intent, devices, h.cfg.RoomName, h.cfg.AreaID)
	return ok && resolution.plan != nil && len(resolution.question) == 0
}

// answer runs a spoken home command. Only turns with no attempted
// command and no clarification are handed to the agent.
func (h *homeDirect) answer(ctx context.Context, utterance, locale string) (string, bool, error) {
	if h == nil {
		return "", false, nil
	}
	if err := ctx.Err(); err != nil {
		// A turn already cancelled neither acts nor clears what a live turn left.
		return "", true, err
	}
	start := time.Now()
	timing := map[string]int64{}
	// Every turn starts clean: a question of an earlier turn is answered by this one or by none, and the timing of
	// an earlier direct turn is never reported for an agent turn.
	h.mu.Lock()
	h.turn++
	turn, pending, askedBefore := h.turn, h.pending, h.asked
	h.pending, h.asked, h.answered, h.timing = nil, false, false, nil
	h.mu.Unlock()
	if !h.oneShot() {
		return "", false, nil
	}
	german, ok := homeLanguage(locale)
	if !ok {
		return "", false, nil
	}

	if pending != nil && time.Since(pending.asked) < homeQuestionTTL {
		if chosen, ok := pickHomeGroup(utterance, pending.intent.class, pending.groups); ok {
			plan, planned := planHomeCommands(pending.intent, chosen)
			if planned {
				return h.finish(ctx, turn, plan, german, start, timing, "answered_question")
			}
		}
	}
	intent, ok := parseHomeIntent(utterance)
	if !ok {
		return "", false, nil
	}
	devices, ok := homeDirectories.devices(ctx, h.key, homeListMaxAge(intent), homeDirectoryWait, h.readDevices)
	timing["home_directory_ms"] = time.Since(start).Milliseconds()
	if err := ctx.Err(); err != nil {
		return "", true, err
	}
	if !ok || len(devices) == 0 {
		h.log("fallback", "no_device_list", timing)
		return "", false, nil
	}
	resolution, ok := resolveHomeIntentInArea(intent, devices, h.cfg.RoomName, h.cfg.AreaID)
	if !ok {
		h.log("fallback", "not_matched", timing)
		return "", false, nil
	}
	if len(resolution.question) > 0 {
		if askedBefore {
			h.log("fallback", "asked_before", timing)
			return "", false, nil
		}
		if err := ctx.Err(); err != nil {
			return "", true, err
		}
		h.mu.Lock()
		if h.turn != turn {
			h.mu.Unlock()
			return "", true, errHomeSuperseded
		}
		h.pending = &homePending{intent: intent, groups: resolution.question, asked: time.Now()}
		h.asked, h.answered = true, true
		timing["home_total_ms"] = time.Since(start).Milliseconds()
		h.timing = timing
		h.mu.Unlock()
		h.log("asked", "", timing)
		return homeQuestion(intent.class, resolution.question, german), true, nil
	}
	return h.finish(ctx, turn, resolution.plan, german, start, timing, "executed")
}

// finish runs an Assist turn plan's commands together and returns the spoken confirmation. A turn cancelled before its
// commands are sent sends none; once sent they run to their end, and a turn cancelled meanwhile says nothing more.
func (h *homeDirect) finish(ctx context.Context, turn uint64, plan *homePlan, german bool,
	start time.Time, timing map[string]int64, outcome string) (string, bool, error) {
	result, err := h.executePlan(ctx, turn, true, plan, german, start, timing, outcome)
	return result.text, true, err
}

func (h *homeDirect) executePlan(ctx context.Context, turn uint64, trackTurn bool, plan *homePlan, german bool,
	start time.Time, timing map[string]int64, outcome string) (homeResult, error) {
	if err := ctx.Err(); err != nil {
		return homeResult{}, err
	}
	if trackTurn {
		h.mu.Lock()
		superseded := h.turn != turn
		h.mu.Unlock()
		if superseded {
			return homeResult{}, errHomeSuperseded
		}
	}
	// Prepare every body-bound proof before committing the batch. A
	// cancellation or signing failure here must leave every light alone.
	// Once committed, all independent requests finish under their own
	// timeouts even if a barge-in suppresses the spoken result.
	commandStart := time.Now()
	requests := make([]*http.Request, len(plan.commands))
	for i, command := range plan.commands {
		request, err := h.prepare(ctx, command.payload())
		if err != nil {
			requests = nil
			break
		}
		requests[i] = request
	}
	if err := ctx.Err(); err != nil {
		return homeResult{}, err
	}
	type commandResult struct {
		command homeCommand
		state   string
		err     error
	}
	results := make(chan commandResult, len(plan.commands))
	for i, command := range plan.commands {
		if requests == nil {
			results <- commandResult{command: command, err: errHomeNotSent}
			continue
		}
		go func() {
			state, err := h.dispatch(requests[i], command.device.EntityID, command.action)
			results <- commandResult{command, state, err}
		}()
	}
	changes := make(map[string]string, len(plan.commands))
	confirmed, accepted, uncertain := 0, 0, 0
	observe := func(r commandResult) {
		switch {
		case r.err != nil:
			if !homeOutcomeUncertain(r.err) {
				return
			}
			uncertain++
		case r.state != "":
			confirmed++
		default:
			accepted++
		}
		if r.command.device.Kind == "light" {
			changes[r.command.device.EntityID] = r.state
		}
	}
	for pending := len(plan.commands); pending > 0; pending-- {
		select {
		case r := <-results:
			observe(r)
		case <-ctx.Done():
			// Already dispatched commands finish, without speaking over
			// the next turn. Transfer sole ownership of changes to the drain.
			go func() {
				for range pending {
					observe(<-results)
				}
				homeDirectories.update(h.key, changes)
			}()
			return homeResult{}, ctx.Err()
		}
	}
	timing["home_command_ms"] = time.Since(commandStart).Milliseconds()
	timing["home_total_ms"] = time.Since(start).Milliseconds()
	homeDirectories.update(h.key, changes)
	if trackTurn {
		h.mu.Lock()
		if h.turn == turn {
			h.answered = true
			h.timing = timing
		}
		h.mu.Unlock()
	}
	var result homeResult
	switch {
	case confirmed == len(plan.commands):
		result = homeResult{homeConfirmation(plan, german), "confirmed"}
	case confirmed+accepted == len(plan.commands):
		result = homeResult{homeText(german, "Befehl angenommen.", "Command accepted."), "accepted"}
	case confirmed+accepted > 0:
		result = homeResult{homeText(german, "Nur ein Teil wurde bestätigt.", "Only some commands were acknowledged."), "partial"}
	case uncertain > 0:
		result = homeResult{homeText(german, "Die Bestätigung fehlt.", "No confirmation received."), "uncertain"}
	default:
		result = homeResult{homeText(german, "Das hat nicht geklappt.", "That didn't work."), "failed"}
	}
	h.log(outcome, result.status, timing)
	return result, nil
}

func (h *homeDirect) log(outcome, detail string, timing map[string]int64) {
	attrs := []any{"event", "home_direct", "outcome", outcome}
	if detail != "" {
		attrs = append(attrs, "detail", detail)
	}
	for name, ms := range timing {
		attrs = append(attrs, name, ms)
	}
	slog.Info("voiceagent: direct home command", attrs...)
}

// lastTiming reports the phases of the last turn this path answered; ok is false for an agent turn.
func (h *homeDirect) lastTiming() (map[string]int64, bool) {
	if h == nil {
		return nil, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.answered {
		return nil, false
	}
	out := make(map[string]int64, len(h.timing))
	for name, ms := range h.timing {
		out[name] = ms
	}
	return out, true
}

// homeRouteError is a refused or failed call of the voice home route.
type homeRouteError struct {
	status int
	code   string
}

func (e *homeRouteError) Error() string {
	return fmt.Sprintf("voiceagent: home route %d %s", e.status, e.code)
}

// homeOutcomeUncertain reports whether a command may have run although it did not confirm: the home did not answer
// in time or failed after the command left.
func homeOutcomeUncertain(err error) bool {
	if errors.Is(err, errHomeNotSent) {
		return false
	}
	var route *homeRouteError
	if errors.As(err, &route) {
		return route.status >= 500
	}
	return true
}

var errHomeNotSent = errors.New("voiceagent: home request not sent")

// errHomeListPartial is a device list the route cut short: without every device, "Licht an" could miss the room meant.
var errHomeListPartial = errors.New("voiceagent: home device list partial")
var errHomeSourceUnavailable = errors.New("voiceagent: home source unavailable")

func homeErrorCode(err error) string {
	var route *homeRouteError
	if errors.As(err, &route) {
		return route.code
	}
	if errors.Is(err, errHomeListPartial) {
		return "partial"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "unavailable"
}

func (h *homeDirect) readDevices(ctx context.Context) ([]homeDevice, error) {
	var state struct {
		Op        string       `json:"op"`
		Devices   []homeDevice `json:"devices"`
		Truncated bool         `json:"truncated"`
		Reason    string       `json:"reason"`
	}
	request, err := h.prepare(ctx, map[string]any{"op": "state"})
	if err != nil {
		return nil, err
	}
	if err := h.send(request, &state); err != nil {
		return nil, err
	}
	if state.Reason == "home_sources_unavailable" {
		return nil, errHomeSourceUnavailable
	}
	if state.Truncated || state.Op != "state" {
		return nil, errHomeListPartial
	}
	seen := make(map[string]bool, len(state.Devices))
	for _, device := range state.Devices {
		if device.EntityID == "" || seen[device.EntityID] {
			return nil, errHomeListPartial
		}
		seen[device.EntityID] = true
	}
	return state.Devices, nil
}

func (h *homeDirect) command(ctx context.Context, body map[string]any) (string, error) {
	request, err := h.prepare(ctx, body)
	if err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", errHomeNotSent
	}
	entity, _ := body["entity_id"].(string)
	action, _ := body["action_type"].(string)
	return h.dispatch(request, entity, action)
}

// dispatch checks the receipt even for a 2xx. Only the exact device
// and action in the signed request can acknowledge this command.
func (h *homeDirect) dispatch(request *http.Request, entity, action string) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), homeCommandTimeout)
	defer cancel()
	var receipt struct {
		Op     string `json:"op"`
		Entity string `json:"entity_id"`
		Action string `json:"action_type"`
		State  string `json:"new_state"`
	}
	if err := h.send(request.WithContext(ctx), &receipt); err != nil {
		return "", err
	}
	if receipt.Op != "command" || receipt.Entity != entity || receipt.Action != action {
		return "", &homeRouteError{status: http.StatusBadGateway, code: "home_receipt_invalid"}
	}
	// A scene receipt or an "on" result for brightness is no proof of
	// a scene's effects or a specific level. No extra read or retry.
	if (action == "light.turn_on" && receipt.State == "on") || (action == "light.turn_off" && receipt.State == "off") {
		return receipt.State, nil
	}
	return "", nil
}

func (command homeCommand) payload() map[string]any {
	body := map[string]any{"op": "command", "entity_id": command.device.EntityID, "action_type": command.action}
	if command.brightnessPct != nil {
		body["brightness_pct"] = *command.brightnessPct
	}
	return body
}

// prepare signs one request to the voice home route with a fresh single-use turn proof bound to its body.
func (h *homeDirect) prepare(ctx context.Context, payload map[string]any) (*http.Request, error) {
	if ctx.Err() != nil {
		return nil, errHomeNotSent
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, errHomeNotSent
	}
	// The delegation's request binding covers the path it is sent to: sign for the home endpoint.
	signed := h.cfg
	signed.AgentEndpoint = h.cfg.HomeEndpoint
	headers, err := registeredAgentHeaders(signed, h.secret)(ctx, a2a.RequestContext{
		TargetAgentID: h.cfg.AgentTargetID, SessionID: firstNonBlank(h.cfg.AISessionID, h.cfg.VoiceSessionID), RequestBody: body})
	if err != nil {
		return nil, errors.Join(errHomeNotSent, err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, h.cfg.HomeEndpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errHomeNotSent
	}
	request.Header = headers.Clone()
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	return request, nil
}

func (h *homeDirect) send(request *http.Request, into any) error {
	response, err := h.client.Do(request)
	if err != nil {
		var dial *net.OpError
		var dns *net.DNSError
		if (errors.As(err, &dial) && dial.Op == "dial") || errors.As(err, &dns) {
			// No connection: the command never left this host.
			return errors.Join(errHomeNotSent, err)
		}
		return err
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(response.Body, homeResponseLimit+1))
	if err != nil || len(data) > homeResponseLimit {
		return &homeRouteError{status: http.StatusBadGateway, code: "home_response_invalid"}
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		var denial struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(data, &denial)
		return &homeRouteError{status: response.StatusCode, code: firstNonBlank(denial.Reason, http.StatusText(response.StatusCode))}
	}
	if json.Unmarshal(data, into) != nil {
		return &homeRouteError{status: http.StatusBadGateway, code: "home_response_invalid"}
	}
	return nil
}

func homeText(german bool, de, en string) string {
	if german {
		return de
	}
	return en
}

// homeConfirmation is reserved for observed on/off state.
func homeConfirmation(plan *homePlan, german bool) string {
	many := len(plan.commands) > 1
	off := plan.commands[0].action == "light.turn_off"
	switch {
	case many && off:
		return homeText(german, "Lichter sind aus.", "Lights are off.")
	case many:
		return homeText(german, "Lichter sind an.", "Lights are on.")
	case off:
		return homeText(german, "Licht ist aus.", "Light is off.")
	default:
		return homeText(german, "Licht ist an.", "Light is on.")
	}
}

// homeQuestion asks once which room a command means, naming at most four of them.
func homeQuestion(class homeClass, groups []homeGroup, german bool) string {
	labels := make([]string, 0, 5)
	for _, group := range groups {
		if len(labels) == 4 {
			break
		}
		labels = append(labels, group.label)
	}
	labels = append(labels, homeText(german, "alle", "all"))
	subject := homeText(german, "Welches Licht", "Which light")
	switch class {
	case homeClassCover:
		subject = homeText(german, "Welches Rollo", "Which blind")
	case homeClassScene:
		subject = homeText(german, "Welche Szene", "Which scene")
	}
	return subject + ": " + strings.Join(labels[:len(labels)-1], ", ") + homeText(german, " oder ", " or ") + labels[len(labels)-1] + "?"
}

// homeDirectAgent runs a cascaded session's spoken home commands itself and hands every other turn to the agent.
type homeDirectAgent struct {
	inner publiccascaded.Agent
	home  *homeDirect
}

func newHomeDirectAgent(inner publiccascaded.Agent, home *homeDirect) publiccascaded.Agent {
	if home == nil {
		return inner
	}
	return &homeDirectAgent{inner: inner, home: home}
}

func (a *homeDirectAgent) Run(ctx context.Context, input publiccascaded.AgentInput) (publiccascaded.AgentOutput, error) {
	if text, ok, err := a.home.answer(ctx, input.Utterance, input.Locale); ok {
		return publiccascaded.AgentOutput{Text: text}, err
	}
	return a.inner.Run(ctx, input)
}

func (a *homeDirectAgent) Stream(ctx context.Context, input publiccascaded.AgentInput, emit func(string) error) (publiccascaded.AgentOutput, error) {
	if text, ok, err := a.home.answer(ctx, input.Utterance, input.Locale); ok {
		if err != nil {
			return publiccascaded.AgentOutput{}, err
		}
		if emit != nil {
			if err := emit(text); err != nil {
				return publiccascaded.AgentOutput{}, err
			}
		}
		return publiccascaded.AgentOutput{Text: text}, nil
	}
	if streamer, ok := a.inner.(publiccascaded.StreamingAgent); ok {
		return streamer.Stream(ctx, input, emit)
	}
	out, err := a.inner.Run(ctx, input)
	if err == nil && emit != nil && strings.TrimSpace(out.Text) != "" {
		err = emit(out.Text)
	}
	return out, err
}

// LastTurnTiming reports this path's phases for a turn it answered and the agent's otherwise.
func (a *homeDirectAgent) LastTurnTiming() map[string]int64 {
	if timing, ok := a.home.lastTiming(); ok {
		return timing
	}
	if reporter, ok := a.inner.(publiccascaded.TimingReporter); ok {
		return reporter.LastTurnTiming()
	}
	return nil
}

// nativeHomeDirectAgent is homeDirectAgent behind a native media callback.
type nativeHomeDirectAgent struct {
	inner a2a.TurnStreamer
	home  *homeDirect
}

func newNativeHomeDirectAgent(inner a2a.TurnStreamer, home *homeDirect) a2a.TurnStreamer {
	if home == nil {
		return inner
	}
	return &nativeHomeDirectAgent{inner: inner, home: home}
}

func (n *nativeHomeDirectAgent) StreamTurn(ctx context.Context, input publiccascaded.AgentInput, turnID string, emit func(string) error) (publiccascaded.AgentOutput, error) {
	if text, ok, err := n.home.answer(ctx, input.Utterance, input.Locale); ok {
		if err != nil {
			return publiccascaded.AgentOutput{}, err
		}
		if emit != nil {
			if err := emit(text); err != nil {
				return publiccascaded.AgentOutput{}, err
			}
		}
		return publiccascaded.AgentOutput{Text: text}, nil
	}
	return n.inner.StreamTurn(ctx, input, turnID, emit)
}
