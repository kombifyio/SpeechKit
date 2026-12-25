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
	// homeHoldOn is when a command still running gets a spoken "one moment".
	homeHoldOn = 1200 * time.Millisecond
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
	read    time.Time    // when the home last answered; zero before the first answer
	loading chan struct{}
	failed  time.Time // the last read failed: no new read before backoff has passed
	backoff time.Duration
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
	if !entry.read.IsZero() && time.Since(entry.read) < fresh {
		return nil
	}
	if !entry.failed.IsZero() && time.Since(entry.failed) < entry.backoff {
		return nil
	}
	loading := make(chan struct{})
	entry.loading = loading
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), homeDirectoryRead)
		devices, err := read(ctx)
		cancel()
		c.mu.Lock()
		if err == nil {
			entry.devices, entry.read, entry.failed = prepareHomeDevices(devices), time.Now(), time.Time{}
		} else {
			if errors.Is(err, errHomeListPartial) {
				// The household outgrew the list: an older full list no longer names every device either.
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
	if entry == nil || entry.read.IsZero() || time.Since(entry.read) > maxAge {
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

// update stores the state a command left behind, on a copy of the list it was planned on.
func (c *homeDirectoryCache) update(key string, done []homeCommand) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if entry == nil || len(done) == 0 {
		return
	}
	devices := append([]homeDevice(nil), entry.devices...)
	for _, command := range done {
		for i := range devices {
			if devices[i].EntityID != command.device.EntityID {
				continue
			}
			switch command.action {
			case "light.turn_on":
				devices[i].State = "on"
			case "light.turn_off":
				devices[i].State = "off"
			case "light.brightness":
				devices[i].State = "on"
				level := *command.brightnessPct
				devices[i].BrightnessPct = &level
			}
		}
	}
	entry.devices = devices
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

// runDirectTool executes a spoken smart-home command from Native Voice Agent
// without requiring one-shot Assist mode or sharing Assist turn supersession.
// Independent parallel Native tool calls cancel only via their own ctx.
func (h *homeDirect) runDirectTool(ctx context.Context, utterance, locale string) (string, bool, error) {
	if h == nil {
		return "", false, nil
	}
	if err := ctx.Err(); err != nil {
		return "", true, err
	}
	start := time.Now()
	timing := map[string]int64{}
	german, ok := homeLanguage(locale)
	if !ok {
		german = false
	}
	intent, ok := parseHomeIntent(utterance)
	if !ok {
		return "", false, nil
	}
	devices, ok := homeDirectories.devices(ctx, h.key, homeListMaxAge(intent), homeDirectoryWait, h.readDevices)
	if err := ctx.Err(); err != nil {
		return "", true, err
	}
	if !ok || len(devices) == 0 {
		return "", false, nil
	}
	resolution, ok := resolveHomeIntentInArea(intent, devices, h.cfg.RoomName, h.cfg.AreaID)
	if !ok || resolution.plan == nil || len(resolution.question) > 0 {
		return "", false, nil
	}
	return h.executePlan(ctx, 0, false, resolution.plan, german, nil, start, timing, "native_tool")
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
	// "Licht an im" parses as "Licht an" (the parser skips such words), but the person is still naming the room.
	words := homeWords(utterance)
	if len(words) == 0 || homeOpenEnd[words[len(words)-1]] {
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

// answer runs a spoken home command; handled is false when the turn belongs to the agent. say speaks a sentence
// ahead of the answer (nil when the caller cannot). err ends a handled turn that was cancelled or overtaken before it
// acted.
func (h *homeDirect) answer(ctx context.Context, utterance, locale string, say func(string) error) (string, bool, error) {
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
				return h.finish(ctx, turn, plan, german, say, start, timing, "answered_question")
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
	return h.finish(ctx, turn, resolution.plan, german, say, start, timing, "executed")
}

// finish runs an Assist turn plan's commands together and returns the spoken confirmation. A turn cancelled before its
// commands are sent sends none; once sent they run to their end, and a turn cancelled meanwhile says nothing more.
func (h *homeDirect) finish(ctx context.Context, turn uint64, plan *homePlan, german bool, say func(string) error,
	start time.Time, timing map[string]int64, outcome string) (string, bool, error) {
	return h.executePlan(ctx, turn, true, plan, german, say, start, timing, outcome)
}

func (h *homeDirect) executePlan(ctx context.Context, turn uint64, trackTurn bool, plan *homePlan, german bool, say func(string) error,
	start time.Time, timing map[string]int64, outcome string) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", true, err
	}
	if trackTurn {
		h.mu.Lock()
		superseded := h.turn != turn
		h.mu.Unlock()
		if superseded {
			return "", true, errHomeSuperseded
		}
	}
	type result struct {
		command homeCommand
		err     error
	}
	results := make(chan result, len(plan.commands))
	commandStart := time.Now()
	for _, command := range plan.commands {
		go func() { results <- result{command: command, err: h.runCommand(ctx, command)} }()
	}
	var done []homeCommand
	failed, uncertain := 0, 0
	holdOn := time.NewTimer(homeHoldOn)
	defer holdOn.Stop()
	for received := 0; received < len(plan.commands); {
		select {
		case r := <-results:
			received++
			switch {
			case r.err == nil:
				done = append(done, r.command)
			case homeOutcomeUncertain(r.err):
				uncertain++
			default:
				failed++
			}
		case <-holdOn.C:
			if say != nil && ctx.Err() == nil {
				_ = say(homeHoldOnText(german))
			}
		case <-ctx.Done():
			// The commands still running keep the device list current when they end.
			go func(pending int) {
				for ; pending > 0; pending-- {
					if r := <-results; r.err == nil {
						homeDirectories.update(h.key, []homeCommand{r.command})
					}
				}
			}(len(plan.commands) - received)
			homeDirectories.update(h.key, done)
			return "", true, ctx.Err()
		}
	}
	timing["home_command_ms"] = time.Since(commandStart).Milliseconds()
	timing["home_total_ms"] = time.Since(start).Milliseconds()
	homeDirectories.update(h.key, done)
	if trackTurn {
		h.mu.Lock()
		if h.turn == turn {
			h.answered = true
			h.timing = timing
		}
		h.mu.Unlock()
	}
	switch {
	case failed == 0 && uncertain == 0:
		h.log(outcome, "", timing)
		return homeConfirmation(plan, german), true, nil
	case len(done) > 0:
		h.log(outcome, "partial", timing)
		return homeText(german, "Das hat nur teilweise geklappt.", "That only partly worked."), true, nil
	case uncertain > 0:
		h.log(outcome, "uncertain", timing)
		return homeText(german, "Ich bin nicht sicher, ob das geklappt hat.", "I'm not sure that worked."), true, nil
	default:
		h.log(outcome, "failed", timing)
		return homeText(german, "Das hat nicht geklappt.", "That didn't work."), true, nil
	}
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
		Devices   []homeDevice `json:"devices"`
		Truncated bool         `json:"truncated"`
	}
	if err := h.call(ctx, map[string]any{"op": "state"}, &state); err != nil {
		return nil, err
	}
	if state.Truncated {
		return nil, errHomeListPartial
	}
	return state.Devices, nil
}

func (h *homeDirect) runCommand(ctx context.Context, command homeCommand) error {
	// A command the person gave runs to its end even when they speak again meanwhile.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), homeCommandTimeout)
	defer cancel()
	body := map[string]any{"op": "command", "entity_id": command.device.EntityID, "action_type": command.action}
	if command.brightnessPct != nil {
		body["brightness_pct"] = *command.brightnessPct
	}
	return h.call(ctx, body, nil)
}

// call sends one request to the voice home route with a fresh single-use turn proof bound to its body.
func (h *homeDirect) call(ctx context.Context, payload map[string]any, into any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return errHomeNotSent
	}
	// The delegation's request binding covers the path it is sent to: sign for the home endpoint.
	signed := h.cfg
	signed.AgentEndpoint = h.cfg.HomeEndpoint
	headers, err := registeredAgentHeaders(signed, h.secret)(ctx, a2a.RequestContext{
		TargetAgentID: h.cfg.AgentTargetID, SessionID: firstNonBlank(h.cfg.AISessionID, h.cfg.VoiceSessionID), RequestBody: body})
	if err != nil {
		return errors.Join(errHomeNotSent, err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, h.cfg.HomeEndpoint, bytes.NewReader(body))
	if err != nil {
		return errHomeNotSent
	}
	request.Header = headers.Clone()
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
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
	if into == nil {
		return nil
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

func homeHoldOnText(german bool) string { return homeText(german, "Einen Moment.", "One moment.") }

// homeConfirmation is the one short sentence a done command gets.
func homeConfirmation(plan *homePlan, german bool) string {
	many := len(plan.commands) > 1
	switch plan.class {
	case homeClassCover:
		subject := homeText(german, "Rollo", "The blind")
		if many {
			subject = homeText(german, "Rollos", "The blinds")
		}
		switch plan.verb {
		case homeVerbOpen:
			if many {
				return subject + homeText(german, " fahren hoch.", " are going up.")
			}
			return subject + homeText(german, " fährt hoch.", " is going up.")
		case homeVerbClose:
			if many {
				return subject + homeText(german, " fahren runter.", " are going down.")
			}
			return subject + homeText(german, " fährt runter.", " is going down.")
		default:
			return subject + homeText(german, " gestoppt.", " stopped.")
		}
	case homeClassScene:
		name := strings.TrimSpace(plan.commands[0].device.Name)
		if name == "" {
			return homeText(german, "Szene ist aktiv.", "Scene is on.")
		}
		return homeText(german, "Szene "+name+" ist aktiv.", "Scene "+name+" is on.")
	}
	subject, verb := homeText(german, "Licht", "Light"), homeText(german, " ist", " is")
	if many {
		subject, verb = homeText(german, "Lichter", "Lights"), homeText(german, " sind", " are")
	}
	switch plan.verb {
	case homeVerbOff:
		return subject + verb + homeText(german, " aus.", " off.")
	case homeVerbLevel, homeVerbBrighter, homeVerbDimmer:
		if plan.verb == homeVerbLevel && plan.level == 0 {
			return subject + verb + homeText(german, " aus.", " off.")
		}
		if many && plan.verb != homeVerbLevel {
			if plan.verb == homeVerbBrighter {
				return homeText(german, "Lichter sind heller.", "Lights are brighter.")
			}
			return homeText(german, "Lichter sind gedimmt.", "Lights are dimmed.")
		}
		return subject + homeText(german, fmt.Sprintf(" auf %d Prozent.", plan.level), fmt.Sprintf(" at %d percent.", plan.level))
	}
	return subject + verb + homeText(german, " an.", " on.")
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
	if text, ok, err := a.home.answer(ctx, input.Utterance, input.Locale, nil); ok {
		return publiccascaded.AgentOutput{Text: text}, err
	}
	return a.inner.Run(ctx, input)
}

func (a *homeDirectAgent) Stream(ctx context.Context, input publiccascaded.AgentInput, emit func(string) error) (publiccascaded.AgentOutput, error) {
	if text, ok, err := a.home.answer(ctx, input.Utterance, input.Locale, homeSay(emit)); ok {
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

// homeSay speaks a sentence of its own, ending it so it is spoken at once.
func homeSay(emit func(string) error) func(string) error {
	if emit == nil {
		return nil
	}
	return func(text string) error { return emit(text + " ") }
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
	if text, ok, err := n.home.answer(ctx, input.Utterance, input.Locale, homeSay(emit)); ok {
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
