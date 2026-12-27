//go:build linux

package voiceagent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/kombifyio/SpeechKit/app/internal/config"
)

// applyVoicePrefDefaults fills the provider, persona and locale a client
// omitted from the start frame with the user's edge-resolved voice preferences captured at
// session-mint time (middleware.VoicePrefsFromContext → ManagedSession).
// Explicit start-frame values always win. Preferences are best-effort per the
// voice-preferences contract: a preferred provider that is not configured on
// this server is skipped (the server default applies) instead of failing the
// session, and the returned personaFromPref flag lets the caller retry
// persona resolution without the preference when the preferred persona does
// not resolve.
func (a *Adapter) applyVoicePrefDefaults(start *StartFrame) (personaFromPref bool) {
	if a.Session == nil || start == nil {
		return false
	}
	prefs := a.Session.VoicePrefs
	if binding := a.Session.VoiceAgentBinding; binding.TargetAgentID != "" && a.Provider == nil && strings.TrimSpace(start.Provider) == "" {
		start.Provider = "kombify-agent"
	}
	// Provider default only matters when production provider selection runs
	// (a.Provider == nil); tests that pre-inject a provider keep their frame.
	// The account's assistant model (catalog profile id); a model this
	// server cannot serve falls through to the server default.
	if a.Provider == nil && strings.TrimSpace(start.Provider) == "" {
		if pref := voiceAgentProviderForModel(prefs.VAModel); pref != "" {
			if _, ok := a.Providers[pref]; ok {
				start.Provider = pref
			} else {
				slog.Info("voiceagent: preferred provider not configured on this server; using default",
					"preferred_provider", pref,
					"session_id", a.Session.ID,
				)
			}
		}
	}
	// The mint-time voice-route pin (platform-9ph400.1.8) defaults the
	// provider only when neither the start frame nor the person's own
	// model preference named one: explicit selection always wins above.
	// A pinned provider this server does not configure is skipped like a
	// preferred one, never a failed session; an on-device pin names no
	// hosted provider and defaults nothing.
	if a.Provider == nil && strings.TrimSpace(start.Provider) == "" && a.Session.VoiceRoutePin != nil {
		if pref := pinProviderName(a.Session.VoiceRoutePin); pref != "" {
			if _, ok := a.Providers[pref]; ok {
				start.Provider = pref
			} else {
				slog.Info("voiceagent: pinned voice route provider not configured on this server; using default",
					"pinned_provider", pref,
					"pin_revision", a.Session.VoiceRoutePin.Revision,
					"session_id", a.Session.ID,
				)
			}
		}
	}
	if strings.TrimSpace(start.PersonaID) == "" {
		if pref := strings.TrimSpace(prefs.VAPersona); pref != "" {
			start.PersonaID = pref
			personaFromPref = true
		}
	}
	// The account's speech.language is the session locale when the client
	// named none, so STT, the agent and TTS run in the person's language
	// without every client sending it.
	if strings.TrimSpace(start.Locale) == "" {
		if locale := strings.TrimSpace(prefs.Language); validPrefLocale(locale) {
			start.Locale = locale
		}
	}
	return personaFromPref
}

// voiceAgentProviderForModel maps a catalog voice-agent profile id (v2
// x-speechkit-pref-va-model) to this server's provider name; "" when the id
// names no provider family.
func voiceAgentProviderForModel(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	if model == "realtime.builtin.pipeline" {
		return "cascaded"
	}
	return normalizeProviderName(model)
}

// assistWakeEntry reports whether a registered-agent start is an Assist turn a wake word opened: it names a
// wake candidate on WebSocket media (LiveKit media ignores the candidate) and starts the agent-owned control in
// one-shot mode. A tap starts without a candidate and asks for a conversation afterwards. The caller applies it only
// when the start named no provider of its own.
func assistWakeEntry(start StartFrame) bool {
	if transport, err := normalizeMediaTransport(start.MediaTransport); err != nil || transport != MediaTransportWebSocket {
		return false
	}
	return start.Wake != nil && start.ConversationControl != nil && start.ConversationControl.Mode == "oneshot"
}

// validPrefLocale accepts a BCP-47 shaped tag (language plus optional
// subtags, e.g. "de", "de-DE", "zh-Hans"); anything else is ignored so a
// malformed preference never reaches a provider.
// prefLocaleChar reports whether r is allowed in the locale part at index
// index: the ASCII letters everywhere, the digits only in a subtag after the
// first.
func prefLocaleChar(r rune, index int) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		return true
	case index > 0 && r >= '0' && r <= '9':
		return true
	}
	return false
}

func validPrefLocale(locale string) bool {
	if locale == "" || len(locale) > 35 {
		return false
	}
	for i, part := range strings.Split(locale, "-") {
		if part == "" || len(part) > 8 || (i == 0 && (len(part) < 2 || len(part) > 3)) {
			return false
		}
		for _, r := range part {
			if !prefLocaleChar(r, i) {
				return false
			}
		}
	}
	return true
}

// resolvePersonaConfig resolves the persona/role config for the session.
// When the persona came from a user preference (not an explicit client
// value) and does not resolve, the adapter retries with the server-default
// persona instead of failing the session — preferences fall back, explicit
// requests still error.
func (a *Adapter) resolvePersonaConfig(start *StartFrame, personaFromPref bool) (LiveConfigFrame, error) {
	cfg, err := a.Persona.Resolve(*start)
	if err != nil && personaFromPref {
		slog.Warn("voiceagent: preferred persona did not resolve; falling back to default persona",
			"preferred_persona", start.PersonaID,
			"session_id", a.Session.ID,
			"err", err,
		)
		start.PersonaID = ""
		cfg, err = a.Persona.Resolve(*start)
	}
	return cfg, err
}

func (a *Adapter) mediaOnly() bool {
	return a.Session != nil && a.Session.Owner.VoiceInDoubt
}

// standaloneProvider only considers locally configured voice routes. A
// personal agent, a private endpoint or a provider requiring extra recording
// consent cannot be the fallback. The EU qualification still runs afterwards.
func (a *Adapter) standaloneProvider() string {
	for _, raw := range []string{a.DefaultProvider, a.FailoverProvider, a.SecondFailover, "deepgram", "openai", "gemini", "gpt-live", "xai", "cascaded"} {
		if name := normalizeProviderName(raw); standaloneVoiceProvider(name) && a.Providers[name] != nil {
			return name
		}
	}
	return ""
}

func standaloneVoiceProvider(name string) bool {
	switch name {
	case "gemini", "openai", "gpt-live", "xai", "deepgram", "cascaded":
		return true
	}
	return false
}

// selectProvider resolves the client-requested provider name (or the server
// default when empty) to a fresh provider instance. Returns the resolved name
// so the caller can normalise the StartFrame for downstream resolution.
func (a *Adapter) selectProvider(requested string) (LiveProviderAdapter, string, error) {
	name := normalizeProviderName(requested)
	if name == "" {
		name = normalizeProviderName(a.DefaultProvider)
	}
	if name == "" {
		return nil, "", errors.New("no voice agent provider requested and no server default configured")
	}
	factory, ok := a.Providers[name]
	if !ok || factory == nil {
		available := make([]string, 0, len(a.Providers))
		for k := range a.Providers {
			available = append(available, k)
		}
		sort.Strings(available)
		return nil, name, errors.New("voice agent provider " + strconv.Quote(name) +
			" is not available on this server; configured: " + strings.Join(available, ", "))
	}
	return factory.NewProvider(), name, nil
}

// EUQualifier is implemented by a ProviderFactory whose sessions stay inside
// the EU when the request carries the EU data profile: its provider connects
// to EU endpoints and EU-routed models only.
type EUQualifier interface {
	EUQualified() bool
}

// euVoiceOrder is the order in which a session under the EU data profile
// picks an EU-qualified provider: Gemini Live on Vertex AI first, as the
// native speech-to-speech model, then the Deepgram Voice Agent.
var euVoiceOrder = []string{"gemini", "deepgram"}

// euQualified reports whether provider runs its sessions inside the EU.
func (a *Adapter) euQualified(provider string) bool {
	name := normalizeProviderName(provider)
	if a.mediaOnly() && !standaloneVoiceProvider(name) {
		return false
	}
	qualifier, ok := a.Providers[name].(EUQualifier)
	return ok && qualifier.EUQualified()
}

// euProvider returns provider when it is EU-qualified, otherwise the first
// EU-qualified provider of euVoiceOrder other than skip, or "" when there is
// none.
func (a *Adapter) euProvider(provider, skip string) string {
	if provider = normalizeProviderName(provider); provider != "" && provider != skip && a.euQualified(provider) {
		return provider
	}
	for _, candidate := range euVoiceOrder {
		if candidate != skip && a.euQualified(candidate) {
			return candidate
		}
	}
	return ""
}

// euRoute moves an EU-profile session to an EU-qualified provider. A native
// speech choice, or the cascaded pipeline whose speech legs have no EU
// guarantee, is replaced by the EU provider. A registered agent keeps its agent
// and gets EU native media (agentMedia: the session may carry native media for
// its agent). ok is false when the session cannot run inside the EU.
func (a *Adapter) euRoute(mediaProvider, requested string, agentMedia bool) (string, string, bool) {
	if mediaProvider == "" && agentMedia && normalizeProviderName(requested) == "kombify-agent" {
		mediaProvider = a.euProvider("", "")
		return mediaProvider, requested, mediaProvider != ""
	}
	if mediaProvider != "" {
		eu := a.euProvider(mediaProvider, "")
		return eu, requested, eu != ""
	}
	chosen := normalizeProviderName(requested)
	if chosen == "" {
		chosen = normalizeProviderName(a.DefaultProvider)
	}
	if !delegatedNativeProvider(chosen) && chosen != "cascaded" {
		return mediaProvider, requested, false
	}
	eu := a.euProvider(chosen, "")
	return mediaProvider, eu, eu != ""
}

func normalizeProviderName(provider string) string {
	// Canonical alias table lives in app/internal/config so this adapter, the
	// core serving wiring, and catalog readiness cannot drift.
	return config.NormalizeVoiceAgentProviderName(provider)
}

// maxStartStandby bounds how long an upgraded, ticket-authenticated socket may
// stand by for its `start` frame. A device pre-dials the minted session so a
// tap costs no network setup. The slot is already minted and counted, standby
// connects no provider, carries no media and meters no budget (usage starts
// at provider connect), and the caller's context still ends it at once on
// budget or authorization expiry. Protocol-level ping/pong keeps the socket
// open meanwhile; the first text frame must still be `start`.
const maxStartStandby = 75 * time.Second

func (a *Adapter) startStandby() time.Duration {
	if a.StartStandby > 0 && a.StartStandby < maxStartStandby {
		return a.StartStandby
	}
	return maxStartStandby
}

func (a *Adapter) waitForStart(ctx context.Context) (StartFrame, error) {
	readCtx, cancel := context.WithTimeout(ctx, a.startStandby())
	defer cancel()
	// coder/websocket cancels the connection when Read's context ends. Keep the
	// sole read alive until terminal delivery, then CloseNow releases it. Join
	// an already-started cancellation callback before admitting any start frame.
	finished := make(chan struct{})
	stop := context.AfterFunc(readCtx, func() {
		defer close(finished)
		reason := "error"
		if errors.Is(context.Cause(readCtx), errVoiceBudgetExpired) {
			// Only the 60-minute grace window of an unverifiable budget ends a
			// session; a spent reservation never refuses it (D-2026-12-09-02).
			reason = "grace_exhausted"
		} else if errors.Is(context.Cause(readCtx), errAuthorizationExpired) {
			reason = "authorization_expired"
			a.sendFatalError(context.WithoutCancel(ctx), "auth_expired", "Start a new authorized voice session.")
		} else if ctx.Err() != nil {
			reason = "shutdown"
		} else {
			a.sendFatalError(context.WithoutCancel(ctx), "start_required", "Send a valid start frame before starting voice media.")
		}
		a.sendSessionEnd(context.WithoutCancel(ctx), reason)
		a.closeSocket()
	})
	joined := false
	defer func() {
		if !joined && !stop() {
			<-finished
		}
	}()
	typ, data, err := a.Conn.Read(context.WithoutCancel(readCtx))
	if !stop() {
		<-finished
		joined = true
		return StartFrame{}, context.Cause(readCtx)
	}
	joined = true
	if ctx.Err() != nil {
		return StartFrame{}, context.Cause(ctx)
	}
	if err != nil {
		return StartFrame{}, err
	}
	if typ != websocket.MessageText {
		return StartFrame{}, errors.New("first frame must be text 'start'")
	}
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return StartFrame{}, err
	}
	if env.Type != MsgStart {
		return StartFrame{}, errors.New("first frame must be 'start'")
	}
	var start StartFrame
	if err := json.Unmarshal(data, &start); err != nil {
		return StartFrame{}, err
	}
	return start, nil
}
