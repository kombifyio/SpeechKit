//go:build linux

package voiceagent

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
	"github.com/kombifyio/SpeechKit/app/internal/store"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/a2a"
)

// Adapter bridges a live WebSocket conversation to the Framework kernel's
// voiceagent session. One Adapter instance handles exactly one session,
// which matches the manager's concurrency model.
//
// The adapter owns three joined goroutines:
//
//	readPump:  WebSocket → kernel (control + audio frames from client)
//	providerReadPump: kernel → bounded provider-event handoff
//	writePump: handoff → paced WebSocket (audio + transcript + tool-call frames)
//
// When either pump errors or the provider reports session_end, the adapter
// closes the socket, calls OnClose, and returns from Run.
type Adapter struct {
	Session *ManagedSession
	Conn    *websocket.Conn
	// WakeVerifier checks start frames that carry a wake candidate before any
	// provider connects (wake_verify.go). Nil skips the stage.
	WakeVerifier WakeVerifier
	// PersonalWake returns the session owner's own wake calibration for the
	// verifier (wake_personal.go). Nil uses none.
	PersonalWake PersonalWakeLookup
	// Vocabulary resolves the session's recognition keyterms. Nil sends none.
	Vocabulary          VocabularyResolver
	normalizeTranscript func(string) string
	// Provider, when set, is used directly (tests pre-inject a fake). In
	// production it is nil and the provider is chosen per session from
	// Providers[StartFrame.Provider || DefaultProvider] after the start frame
	// is read — this is what makes the backend switchable per session.
	Provider        LiveProviderAdapter
	Providers       map[string]ProviderFactory
	DefaultProvider string
	// FailoverProvider names the provider that takes over a session whose
	// realtime provider fails at connect or mid-turn, so the person still gets
	// an answer in the same session (D-2026-12-09-02). Empty disables
	// in-session failover; a name without a factory here is skipped.
	FailoverProvider string
	// SecondFailover takes over from FailoverProvider itself.
	SecondFailover string
	// euOnly is set for a session under the EU data profile: only EU-qualified
	// providers serve it and take it over (adapter_session.go euProvider).
	euOnly  bool
	Persona PersonaResolver
	// heardTurn is the caller's current turn, heardEnd whether it closes the
	// dialogue, rounds the answered turns (dialog_end.go). Output pump only.
	heardTurn string
	heardEnd  dialogEnd
	// heardReply: reply output started since the caller's last final segment.
	heardReply bool
	rounds     int
	// replyText follows the current reply for its expects_reply
	// classification; only the ordered output path touches it.
	replyText strings.Builder
	// StartStandby shortens the bounded wait for the start frame; zero or a
	// longer value uses maxStartStandby.
	StartStandby time.Duration
	native       *nativeVoiceSessions
	// MediaBridge starts an optional LiveKit media bridge for sessions that
	// keep this WebSocket as control transport and move audio through LiveKit.
	MediaBridge MediaBridgeFactory
	// IdleTimeout terminates a session whose readPump and writePump have
	// both been silent for the duration. Zero disables the server-side
	// idle watchdog. Defaults to 15 minutes when set by the WS handler.
	IdleTimeout time.Duration
	// MaxDuration terminates a session after this wall-clock duration even
	// when it remains active. Zero disables the hard cap.
	MaxDuration time.Duration
	// Heartbeat is the WebSocket ping period of a running conversation; a
	// socket without any traffic (frame or pong read, frame written) for
	// three periods is gone and its session ends (adapter_liveness.go). Zero
	// uses defaultHeartbeat; a negative value disables it.
	Heartbeat time.Duration
	// ConnectTimeout bounds provider and media readiness. Zero uses 15 seconds.
	ConnectTimeout time.Duration
	// OnClose runs after both pumps have returned. Typically removes the
	// session from the manager.
	OnClose func()
	// OnEnd receives the reason the conversation ended, just before OnClose runs.
	OnEnd func(reason string)
	// OnOutcome receives the session's classified outcome once, when the
	// session ends (SessionOutcome). It must not block.
	OnOutcome func(SessionOutcome)
	// NoticeTTS speaks the failure notice (speakFailureNotice) as downlink
	// PCM; nil speaks none.
	NoticeTTS CascadedTTS
	// OnStart claims active conversation capacity before provider admission.
	// A pre-dialed socket waiting for start remains a prepared session.
	OnStart func() error
	// ActivateVoiceBudget activates a prepared (deferred) Voice reservation
	// when the conversation actually starts: after the start frame, active
	// admission and wake verification, immediately before provider media. A
	// prepared session that never starts holds no minutes. Nil refuses every
	// deferred reservation.
	ActivateVoiceBudget func(context.Context, wssession.Identity, wssession.VoiceBudget) (VoiceBudgetGrant, error)
	// OnUsage receives the provider-connected duration exactly once. It is
	// registered only after Connect succeeds, so pending tickets and failed
	// provider handshakes are never billed.
	OnUsage func(VoiceUsage)
	// SetVoiceBudgetRenewer, when set, publishes the live renewer of a
	// reserved session (nil withdraws it). Renewal settles the previous
	// reservation through OnUsage before the deadline moves.
	SetVoiceBudgetRenewer func(func(wssession.VoiceBudget) error)
	Clock                 func() time.Time

	writeMu          sync.Mutex
	providerClose    sync.Once
	mediaClose       sync.Once
	closed           atomicBool
	terminal         bool               // guarded by writeMu; a terminal frame seals all downlink
	noticeSpoken     atomic.Bool        // the failure notice is spoken at most once
	sessionReady     atomic.Bool        // the ready frame is out; a switch is reported from then on
	locale           string             // the session's resolved locale; set before the pumps start
	failureEndReason string             // guarded by writeMu; fatal error determines subsequent terminal reason
	graceOnce        sync.Once          // the prepared hold is settled at zero once when a check fails open
	stopAdmission    context.CancelFunc // set before pumps start; fatal writes cancel upstream first
	idle             *idleWatchdog
	live             clientLiveness
	uplink           *uplinkWatch // nil-safe; armed only while client audio streams
	flow             *SequenceRunner

	// replyActive tracks whether an agent reply is currently streaming from
	// the provider (set by writePump on downlink audio/transcript, cleared at
	// turn boundaries). A client `cancel` arms suppression only while a reply
	// is actually in flight — a cancel while idle stays a pure ack and must
	// never mute the NEXT reply.
	replyActive atomicBool
	// suppressDownlink drops the CURRENT reply's downlink audio after a
	// client `cancel`; cleared at Done, or at the existing quiet cadence for
	// continuous-duplex providers. Transcript frames keep flowing so the client can still
	// render text for the cancelled reply.
	suppressDownlink atomicBool
	// Continuous-duplex output has no Done event. A cadence gap settles only
	// local cancellation state; it never invents a provider turn boundary.
	continuousDuplex bool      // selected once before pumps start
	replyActivityAt  time.Time // guarded by writeMu; includes paced delivery
	// Provider receipt and playback advance independently. Epochs keep a
	// queued, cancelled tail muted even after its ordered Done is delivered.
	receiveEpoch uint64 // guarded by writeMu; initialized before pumps start
	outputEpoch  uint64 // guarded by writeMu; currently relayed reply
	mutedThrough uint64 // guarded by writeMu; cancelled reply epochs
	// voiceStopMuteUntil silences any brief provider reply generated to a
	// spoken "Stopp"/"Stop" interrupt command itself without advancing
	// mutedThrough when idle; cleared on the next non-stop caller transcript.
	voiceStopMuteUntil time.Time       // guarded by writeMu
	lastVoiceStopAt    time.Time       // writePump only; deduplicates stop frames
	inputDraft         strings.Builder // writePump only; accumulates partial input deltas before final stop check

	// serverTools is the set of server tool names (server_tools.go) of this
	// session, keyed by name. Written once before the pumps start; read-only
	// afterwards, so no lock is needed.
	serverTools map[string]ToolDefinitionFrame
	// modeSlot is the cascaded agent slot of a session reasoning in its owner's
	// default mode; it is bound to the session's mode reasoner before Connect.
	modeSlot *ModeAgentSlot
	// toolSem bounds concurrent server-side tool executions; toolWG lets Run
	// wait for in-flight executions before tearing the provider down.
	toolSem chan struct{}
	toolWG  sync.WaitGroup

	// uplinkHold carries a wake turn's client frames between the early
	// listening acknowledgement and the ready provider (wake_uplink.go). Nil
	// on every other session: the read pump dispatches directly. Set before
	// the read pump starts and read-only afterwards.
	uplinkHold *clientHold
	// mediaTransportNow is the session's live audio transport. It is set before
	// the pumps start and, at most once, by a failover that ends LiveKit media
	// (providerSwitched); readPump reads it per frame, so it is an atomic.
	mediaTransportNow atomic.Value // string
	mediaBridge       MediaBridge
	// Immutable before the LiveKit control pump starts.
	bridgeAutomatic bool
	// mediaBridgeDone marks the bridge closed. A failover that ends LiveKit
	// media mid-session moves the session to its WebSocket audio, so the
	// pumps read the bridge through activeMediaBridge and never write into a
	// closed transport.
	mediaBridgeDone atomic.Bool
	conversation    *a2a.ConversationSession
	front           *frontDoor  // opt-in transcript routing on a plain session (front_door.go)
	dialog          dialogStats // per-turn and session-end log counters (dialog_log.go)
}

// voiceSegmentUsage may run on a renewal goroutine, so it reads only the
// immutable session record and the segment, never the adapter's provider.
// The turn/task ID snapshot comes from the mutex-guarded turn tracker and is
// a copy, so it is safe from any goroutine; the IDs join this ledger row to
// the per-turn delivery records without changing the reported minutes.
func (a *Adapter) voiceSegmentUsage(segment wssession.VoiceBudgetSegment) VoiceUsage {
	a.dialog.turnRecords.bind(a.Session.ID)
	// Each settlement carries only its own segment's delta turn/task IDs:
	// a renewal reports the turns since the last settled segment, and the
	// final settlement only the turns after it — never cumulative totals.
	turnIDs, taskIDs, pairings, late := a.dialog.turnRecords.deltaReport()
	return VoiceUsage{SessionID: a.Session.ID, AISessionID: a.Session.AISessionID, Provider: segment.Provider,
		Duration: segment.Duration, OwnerUserID: a.Session.Owner.UserID, OwnerOrgID: a.Session.Owner.OrgID,
		ReservationID: segment.Budget.ReservationID, ReceiptToken: segment.Budget.ReceiptToken, Segment: segment.Segment,
		Overage: segment.Budget.Grace, TurnIDs: turnIDs, TaskIDs: taskIDs, TurnTasks: pairings, LateTurnTasks: late}
}

// activateVoiceBudget holds the minutes of a prepared reservation from now and
// moves the live deadline onto the validated grant. A reservation the budget
// authority cannot verify never refuses the conversation (D-2026-12-09-02):
// the prepared hold settles at zero, the session continues on the 60-minute
// grace window, and the minutes it produces settle afterwards as overage.
func (a *Adapter) activateVoiceBudget(ctx context.Context, lease *wssession.VoiceBudgetLease) {
	activationCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if a.ActivateVoiceBudget == nil {
		a.failOpenVoiceBudget(lease, ErrVoiceActivationUnavailable)
		return
	}
	grant, err := a.ActivateVoiceBudget(activationCtx, a.Session.Owner, a.Session.VoiceBudget)
	if err == nil {
		now := a.now()
		activated, activateErr := activatedVoiceBudget(a.Session.VoiceBudget, grant, now)
		if activateErr == nil && lease != nil && lease.Activate(activated, now) == nil {
			return
		}
		if activateErr != nil {
			err = activateErr
		}
	}
	a.failOpenVoiceBudget(lease, err)
}

// failOpenVoiceBudget keeps a speaking session alive when its Voice reservation
// cannot be verified, on the 60-minute grace window of D-2026-12-09-02. The
// prepared hold is settled at zero so Cloud releases it, and the connected
// minutes that follow are recorded as overage for post-hoc settlement.
func (a *Adapter) failOpenVoiceBudget(lease *wssession.VoiceBudgetLease, cause error) {
	if a.Session == nil {
		return
	}
	code := "voice_budget_unavailable"
	if errors.Is(cause, ErrVoiceActivationExhausted) {
		code = "credits_exhausted"
	}
	a.graceOnce.Do(func() {
		if a.OnUsage != nil && a.Session.VoiceBudget.ReservationID != "" {
			// The prepared hold keeps no minutes for this conversation.
			a.OnUsage(a.voiceSegmentUsage(wssession.VoiceBudgetSegment{Budget: a.Session.VoiceBudget}))
		}
	})
	now := a.now()
	if lease != nil {
		if err := lease.Grace(wssession.GraceBudget(now), now); err != nil {
			slog.Warn("voiceagent: Voice grace window not installed", "session_id", a.Session.ID, "code", code) // #nosec G706 -- IDs are structured attributes.
			return
		}
	}
	slog.Warn("voiceagent: Voice budget could not be verified; continuing on the 60-minute grace window",
		"session_id", a.Session.ID, "code", code, "grace_seconds", int64(wssession.SoftQuotaGrace/time.Second)) // #nosec G706 -- IDs are structured attributes.
}

// Run blocks until the session ends. The first frame from the client MUST be
// a StartFrame; if it isn't, the adapter closes with an error.
func (a *Adapter) Run(parent context.Context) {
	defer a.closeSocket()
	if a.OnClose != nil {
		defer a.OnClose()
	}

	a.euOnly = netsec.DataProfileEU(parent)
	ctx, cancel := context.WithCancel(parent)
	a.stopAdmission = cancel
	defer cancel()
	endReason := "error"
	var connectedAt time.Time
	var budget *wssession.VoiceBudgetLease
	// Reserved sessions settle through a trusted final receipt even when
	// provider admission fails. Local sessions meter only successful connects.
	defer func() {
		endedAt := a.now()
		if budget != nil {
			// A grace-only session still owns a timer, even when it never
			// connected or has no usage reporter.
			segment := budget.Finish(endedAt)
			if a.OnUsage != nil && (!connectedAt.IsZero() || segment.Budget.ReservationID != "") {
				a.OnUsage(a.voiceSegmentUsage(segment))
			}
			return
		}
		if a.OnUsage == nil || a.Session == nil || connectedAt.IsZero() {
			return
		}
		duration := time.Duration(0)
		if !connectedAt.IsZero() && endedAt.After(connectedAt) {
			duration = endedAt.Sub(connectedAt)
		}
		provider := ""
		if a.Provider != nil {
			provider = normalizeProviderName(a.Provider.Name())
		}
		a.OnUsage(a.voiceSegmentUsage(wssession.VoiceBudgetSegment{Budget: a.Session.VoiceBudget, Provider: provider, Duration: duration}))
	}()
	defer func() {
		if a.OnEnd != nil {
			a.OnEnd(a.endReason(endReason))
		}
		a.sendSessionEnd(context.WithoutCancel(parent), endReason)
	}()
	mediaOnly := a.mediaOnly()
	if !mediaOnly && a.Session != nil && (a.Session.VoiceBudget.ReservationID != "" || a.Session.VoiceBudget.Grace) {
		var expire context.CancelCauseFunc
		ctx, expire = context.WithCancelCause(ctx)
		// Install the settlement callback before arming a possibly short deadline.
		var settle func(wssession.VoiceBudgetSegment)
		if a.OnUsage != nil {
			settle = func(segment wssession.VoiceBudgetSegment) { a.OnUsage(a.voiceSegmentUsage(segment)) }
		}
		budget = wssession.NewVoiceBudgetLease(a.Session.VoiceBudget, func() { expire(errVoiceBudgetExpired) }, settle)
		defer expire(nil)
		// The budget reservation and the delegated authorization are two
		// independent lifetimes. A registered-agent or own-endpoint session
		// ends with its authorization (see authorizationExpiry below), but its
		// reserved media window is renewable on its own terms: the renewal
		// replaces the Cloud reservation and moves the budget deadline
		// forward, and the authorization deadline is untouched by it. So the
		// renewer is installed for every reserved, non-anonymous session.
		// Withholding it here used to answer a legitimate renewal with 409
		// `voice_budget_not_renewable`, even when the caller's fresh token
		// had reserved a later budget window.
		if !a.Session.AnonymousGuide && a.SetVoiceBudgetRenewer != nil {
			a.SetVoiceBudgetRenewer(func(next wssession.VoiceBudget) error {
				previous, err := budget.Renew(next, a.now())
				if err == nil && a.OnUsage != nil {
					a.OnUsage(a.voiceSegmentUsage(previous))
				}
				return err
			})
			defer a.SetVoiceBudgetRenewer(nil)
		}
	}
	budgetEnded := budget.Ended
	var authorizationExpiry time.Time
	var renewableEnded func() bool
	if a.Session != nil && (a.Session.VoiceAgentBinding.TargetAgentID != "" || a.Session.VoiceAgentBinding.DirectEndpoint != nil || a.Session.VoiceAgentBinding.ModeBinding != "") {
		var err error
		binding := a.Session.VoiceAgentBinding
		authorizationExpiry, err = voiceAuthorizationExpiry(LiveConfigFrame{AgentTargetID: binding.TargetAgentID, ModeBinding: binding.ModeBinding, ModeSignature: binding.ModeSignature, ModeEndpoint: binding.ModeEndpoint, ModeExpiresAt: binding.ModeExpiresAt, CapabilityLease: a.Session.VoiceAgentBinding.Lease, OboSubjectToken: a.Session.DelegatedCredential,
			CredentialExpiresAt: a.Session.VoiceAgentBinding.CredentialExpiresAt, DirectEndpoint: a.Session.VoiceAgentBinding.DirectEndpoint,
			EndpointBinding: a.Session.VoiceAgentBinding.EndpointBinding, EndpointSignature: a.Session.VoiceAgentBinding.EndpointSignature, Agent: a.Session.AgentAuthority})
		if err != nil || !time.Now().Before(authorizationExpiry) {
			a.sendFatalError(parent, "auth_expired", "Start a new authorized voice session.")
			endReason = "authorization_expired"
			return
		}
		// A session reasoning in its owner's mode lives as long as its renewable binding, and a registered-agent
		// session as long as its renewable delegation: the watch follows every Gateway renewal instead of cutting
		// the session at the mint expiry. A refused renewal leaves the current deadline in force.
		var watch func(end func()) (stop func())
		var currentExpiry func() int64
		if modeAuthority := a.Session.ModeAuthority; modeAuthority != nil && binding.TargetAgentID == "" && binding.DirectEndpoint == nil {
			watch = modeAuthority.WatchExpiry
			currentExpiry = func() int64 {
				_, _, _, expiresAt := modeAuthority.Current()
				return expiresAt
			}
		} else if agentAuthority := a.Session.AgentAuthority; agentAuthority != nil && binding.TargetAgentID != "" && binding.DirectEndpoint == nil {
			watch = agentAuthority.WatchExpiry
			currentExpiry = func() int64 { return agentAuthority.Current().ExpiresAt }
		}
		if watch != nil {
			var cancelCause context.CancelCauseFunc
			ctx, cancelCause = context.WithCancelCause(ctx)
			defer cancelCause(nil)
			stop := watch(func() { cancelCause(errAuthorizationExpired) })
			defer stop()
			renewableEnded = func() bool { return !time.Now().Before(time.Unix(currentExpiry(), 0)) }
		} else {
			var deadlineCancel context.CancelFunc
			ctx, deadlineCancel = context.WithDeadlineCause(ctx, authorizationExpiry, errAuthorizationExpired)
			defer deadlineCancel()
		}
	}
	authorizationEnded := func() bool {
		if renewableEnded != nil {
			return errors.Is(context.Cause(ctx), errAuthorizationExpired) || renewableEnded()
		}
		return !authorizationExpiry.IsZero() &&
			(errors.Is(context.Cause(ctx), errAuthorizationExpired) || !time.Now().Before(authorizationExpiry))
	}

	start, err := a.waitForStart(ctx)
	a.dialog.startedAtMs.Store(time.Now().UnixMilli())
	if err != nil || ctx.Err() != nil || authorizationEnded() {
		if budgetEnded() {
			endReason = "grace_exhausted"
		} else if authorizationEnded() {
			endReason = "authorization_expired"
			a.sendFatalError(parent, "auth_expired", "Start a new authorized voice session.")
		} else if ctx.Err() != nil {
			endReason = "shutdown"
		} else {
			a.sendFatalError(parent, "start_required", "Send a valid start frame before starting voice media.")
		}
		return
	}
	a.dialog.startAccepted.Store(true)
	// Fill provider/persona fields the client omitted from the user's
	// edge-resolved voice preferences captured at session mint. Explicit
	// start-frame values always win; unsatisfiable preferences fall back to
	// the server defaults instead of failing the session.
	if a.Session != nil && a.Session.AnonymousGuide {
		// Public callers cannot select a private persona, model, endpoint,
		// tools, instructions, recognition profile or media transport.
		start = StartFrame{Type: MsgStart, Provider: "anonymous-guide", Locale: a.Session.AnonymousLocale, MediaTransport: MediaTransportWebSocket}
	}
	if mediaOnly {
		// Prepared tickets and standby sockets use no provider minutes.
		// Start the single, non-renewable hour only on the accepted start.
		var expire context.CancelCauseFunc
		ctx, expire = context.WithCancelCause(ctx)
		defer expire(nil)
		budget = wssession.NewVoiceBudgetLease(wssession.GraceBudget(time.Now()), func() { expire(errVoiceBudgetExpired) }, nil)
		budgetEnded = budget.Ended
		// Installed clients can still request agent-specific capabilities.
		// Only language and media preferences carry into the standalone voice session.
		var safeWake *WakeCandidate
		if start.Wake != nil {
			safeWake = &WakeCandidate{
				Phrase:    start.Wake.Phrase,
				Score:     start.Wake.Score,
				PrerollMs: start.Wake.PrerollMs,
				Silent:    start.Wake.Silent,
			}
		}
		start = StartFrame{Type: MsgStart, Locale: start.Locale, Timezone: start.Timezone, Voice: start.Voice,
			MediaTransport: start.MediaTransport, Wake: safeWake}
	}
	personaFromPref := a.applyVoicePrefDefaults(&start)
	// Select the realtime backend for this session. Tests pre-set a.Provider;
	// production picks from the factory map by the client-requested provider
	// (falling back to the server default) so backends are switchable per
	// session without a redeploy.
	if a.Provider == nil {
		requested := start.Provider
		if mediaOnly {
			requested = a.standaloneProvider()
			if requested == "" {
				a.sendFatalError(ctx, "provider_unavailable", "No standalone voice provider is configured.")
				return
			}
		}
		mediaProvider := normalizeProviderName(start.MediaProvider)
		if mediaProvider == "" && a.native != nil && a.Session != nil && a.Session.VoiceAgentBinding.TargetAgentID != "" && a.Session.VoiceAgentBinding.DirectEndpoint == nil && a.Session.VoiceBudget.ReservationID != "" && a.Session.VoiceAgentBinding.ConsentVerified && a.Session.VoiceAgentBinding.CloudProcessing {
			candidate := normalizeProviderName(requested)
			if candidate == "kombify-agent" && assistWakeEntry(start) && a.Providers["kombify-agent"] != nil {
				// A wake word opens Assist: one answer, then the device stops. It runs on the
				// Companion route that hears the whole request and runs a spoken home command
				// itself (home_direct.go). The account's Voice Agent model serves the
				// conversation a tap opens, not this turn. A server without that route keeps
				// the native one.
				candidate = "cascaded"
			} else if candidate == "kombify-agent" {
				candidate = voiceAgentProviderForModel(a.Session.VoicePrefs.VAModel)
				if candidate == "" && a.Session.VoiceRoutePin != nil {
					candidate = pinProviderName(a.Session.VoiceRoutePin)
				}
				if candidate != "cascaded" {
					if _, ok := a.Providers[candidate]; !ok || !delegatedNativeProvider(candidate) {
						candidate = normalizeProviderName(a.DefaultProvider)
					}
				}
			}
			if candidate == "cascaded" {
				requested = "kombify-agent"
			}
			if candidate == "assemblyai" && (!a.Session.VoiceAgentBinding.VoiceAgentRecording || !validRecordingStamp(a.Session.VoiceAgentBinding.VoiceAgentRecordingUpdatedAt)) {
				candidate = ""
			}
			if factory, ok := a.Providers[candidate]; ok && factory != nil && delegatedNativeProvider(candidate) {
				mediaProvider = candidate
			}
		}
		if a.euOnly {
			// Under the EU data profile an EU-qualified provider serves the session in
			// place of any other choice. A session with no EU route is refused and is
			// never sent to a provider outside the EU; neither is EU with zero
			// retention.
			agentMedia := a.native != nil && a.Session != nil && a.Session.VoiceAgentBinding.TargetAgentID != "" && a.Session.VoiceAgentBinding.DirectEndpoint == nil && a.Session.VoiceBudget.ReservationID != "" && a.Session.VoiceAgentBinding.ConsentVerified && a.Session.VoiceAgentBinding.CloudProcessing
			ok := netsec.EUVoiceProfileError(ctx) == nil
			if ok {
				mediaProvider, requested, ok = a.euRoute(mediaProvider, requested, agentMedia)
			}
			if !ok {
				a.sendFatalError(ctx, "eu_voice_unavailable", "Voice under the EU data profile needs an EU voice provider, and this server has none configured.")
				return
			}
		}
		if mediaProvider != "" {
			if a.Session == nil || (a.Session.VoiceAgentBinding.TargetAgentID == "" && a.Session.VoiceAgentBinding.DirectEndpoint == nil) || a.Session.VoiceBudget.ReservationID == "" || (mediaProvider != "assemblyai" && mediaProvider != "deepgram" && !delegatedNativeProvider(mediaProvider)) || a.native == nil {
				a.sendFatalError(ctx, "native_voice_binding_required", "Reserve Voice quota and bind a registered agent before selecting native voice media.")
				return
			}
			requested = mediaProvider
		}
		if a.Session != nil && a.Session.VoiceAgentBinding.DirectEndpoint != nil && mediaProvider == "" {
			a.sendFatalError(ctx, "native_voice_binding_required", "Own endpoint Voice requires the selected native speech provider.")
			return
		}
		var modeBinding wssession.VoiceAgentBinding
		if a.Session != nil {
			modeBinding = a.Session.VoiceAgentBinding
		}
		modeOnly := a.Session != nil && mediaProvider == "" && modeBinding.ModeBinding != "" && modeBinding.TargetAgentID == "" && modeBinding.DirectEndpoint == nil
		modeMedia := ""
		if modeOnly {
			effective := normalizeProviderName(requested)
			if effective == "" {
				effective = normalizeProviderName(a.DefaultProvider)
			}
			switch {
			case effective == "cascaded":
			case delegatedNativeProvider(effective):
				modeMedia, requested = effective, effective
			default:
				a.sendFatalError(ctx, "provider_unavailable", "The selected voice provider cannot reason in your model mode.")
				return
			}
		}
		provider, resolved, err := a.selectProvider(requested)
		if err != nil {
			a.sendFatalError(ctx, "provider_unavailable", "The selected voice provider is unavailable.")
			return
		}
		provider = a.withProviderFailover(provider, resolved)
		a.Provider = provider
		if modeOnly && modeMedia == "" {
			if cascadedMode, ok := provider.(*CascadedProvider); ok && cascadedMode.slot != nil {
				a.modeSlot = cascadedMode.slot
			} else {
				a.sendFatalError(ctx, "provider_unavailable", "The selected voice provider cannot reason in your model mode.")
				return
			}
		}
		if mediaProvider != "" {
			a.Provider = &registeredNativeProvider{LiveProviderAdapter: provider, sessions: a.native, provider: mediaProvider,
				onDelegatedTask: func(taskID, turnID string) {
					if taskID != "" {
						a.dialog.turnRecords.bind(a.logSessionID())
						a.stampTurnContext()
						a.dialog.turnRecords.bindTask(taskID, turnID)
					}
				}}
		}
		// Normalise so the persona resolver (which picks the API key + model
		// per provider) and the sequence runner see the resolved backend.
		start.Provider = resolved
	}
	defer a.closeProvider()
	if mode := live.TranscriptionMode(start.TranscriptionMode); !mode.Valid() || (mode != "" && normalizeProviderName(start.Provider) != "assemblyai") {
		a.sendFatalError(ctx, "transcription_mode_unsupported", "The selected speech recognition profile requires AssemblyAI native Voice.")
		return
	}
	thinkMode, thinkCode, thinkMessage := normalizeThinkMode(start.ThinkMode, normalizeProviderName(start.Provider), start.TurnReceipts)
	if thinkCode != "" {
		a.sendFatalError(ctx, thinkCode, thinkMessage)
		return
	}
	transport, err := normalizeMediaTransport(start.MediaTransport)
	if err != nil {
		a.sendFatalError(ctx, "invalid_media_transport", err.Error())
		return
	}
	a.setAudioTransport(transport)
	if transport == MediaTransportLiveKit {
		if !providerSupportsLiveKitTransport(a.Provider) {
			a.sendFatalError(ctx, "media_transport_unsupported", "media_transport=livekit requires a native realtime PCM provider")
			return
		}
		if a.MediaBridge == nil {
			a.sendFatalError(ctx, "media_transport_unavailable", "LiveKit media bridge is not configured")
			return
		}
	}
	// A Box or default persona may name an Aura voice. When the session runs
	// on another realtime provider, that provider must never receive a Deepgram
	// voice ID it does not know: Gemini Live speaks with its prebuilt voice of
	// the same gender, the others with their own default voice.
	start.Voice = sanitizeProviderVoice(start.Provider, start.Voice)
	cfg, err := a.resolvePersonaConfig(&start, personaFromPref)
	if err != nil {
		a.sendFatalError(ctx, "persona_unresolved", "The voice persona could not be resolved.")
		return
	}
	cfg.Voice = sanitizeProviderVoice(start.Provider, cfg.Voice)
	cfg.TranscriptionMode = start.TranscriptionMode
	cfg.ThinkMode = thinkMode
	cfg.DeviceCapabilities = start.DeviceCapabilities
	signedDeviceID := ""
	if a.Session != nil && !mediaOnly {
		signedDeviceID = strings.TrimSpace(a.Session.Owner.DeviceID)
	}
	cfg.DeviceID = firstNonBlank(signedDeviceID, sanitizeDeviceLabel(start.DeviceID))
	cfg.AreaID = sanitizeDeviceLabel(start.AreaID)
	cfg.RoomName = sanitizeDeviceLabel(start.RoomName)
	a.locale = cfg.Locale
	if a.Session != nil && !mediaOnly {
		binding := a.Session.VoiceAgentBinding
		credential := a.Session.DelegatedCredential
		cfg.KnowledgeBriefing, cfg.KnowledgeKeyterms = binding.KnowledgeBriefing, binding.KnowledgeKeyterms
		cfg.WikiEndpoint, cfg.DefaultSpaceSlug, cfg.HomeEndpoint, cfg.NotesEndpoint = binding.WikiEndpoint, binding.DefaultSpaceSlug, binding.HomeEndpoint, binding.NotesEndpoint
		if agentAuthority := a.Session.AgentAuthority; agentAuthority != nil && binding.TargetAgentID != "" {
			// The conversation starts on the session's current delegation, which a renewal may already have replaced.
			current := agentAuthority.Current()
			binding.Lease, binding.CredentialExpiresAt, binding.InstanceAuth, credential = current.Lease, current.CredentialExpiresAt, current.InstanceAuth, current.Credential
			cfg.Agent = agentAuthority
		}
		cfg.AgentTargetID = binding.TargetAgentID
		cfg.AgentEndpoint = binding.Endpoint
		cfg.AgentInstanceAuth = binding.InstanceAuth
		cfg.CapabilityLease = binding.Lease
		cfg.CredentialExpiresAt = binding.CredentialExpiresAt
		cfg.NativeConsent = NativeVoiceConsent{Verified: binding.ConsentVerified, CloudProcessing: binding.CloudProcessing, RecordingAllowed: binding.VoiceAgentRecording, RecordingUpdatedAt: binding.VoiceAgentRecordingUpdatedAt, ExpiresAt: binding.CredentialExpiresAt}
		cfg.VoiceSessionID = a.Session.ID
		cfg.AISessionID = a.Session.AISessionID
		cfg.OwnerUserID = a.Session.Owner.UserID
		cfg.OwnerOrgID = a.Session.Owner.OrgID
		cfg.OwnerPlan = a.Session.Owner.Plan
		cfg.OboSubjectToken = credential
		cfg.AnonymousGrant = a.Session.AnonymousGrant
		cfg.DirectEndpoint = binding.DirectEndpoint
		cfg.EndpointBinding, cfg.EndpointSignature = binding.EndpointBinding, binding.EndpointSignature
		cfg.ModeBinding, cfg.ModeSignature, cfg.ModeEndpoint, cfg.ModeExpiresAt = binding.ModeBinding, binding.ModeSignature, binding.ModeEndpoint, binding.ModeExpiresAt
		cfg.Mode = a.Session.ModeAuthority
		cfg.ModeAdmission = binding.ModeAdmission
		if cfg.DirectEndpoint != nil {
			cfg.SystemPrompt, cfg.RefinementPrompt = "", ""
		}
		if a.Session.Vocabulary != nil || a.Vocabulary != nil {
			var vocab SessionVocabulary
			if a.Session.Vocabulary != nil {
				// Use the mint-time vocabulary snapshot so the ticketed,
				// long-lived WebSocket never issues unauthenticated or
				// expired-token Postgres reads.
				if cfg.Locale != "" && a.Session.Vocabulary.Locale != "" && !strings.EqualFold(a.Session.Vocabulary.Locale, cfg.Locale) {
					slog.Warn("voiceagent: start locale differs from mint-time vocabulary snapshot locale",
						"session_id", a.Session.ID,
						"mint_locale", a.Session.Vocabulary.Locale,
						"start_locale", cfg.Locale)
				}
				vocab = SessionVocabulary{
					Keyterms:  append([]string(nil), a.Session.Vocabulary.Keyterms...),
					Prompt:    a.Session.Vocabulary.Prompt,
					Hint:      a.Session.Vocabulary.Hint,
					Normalize: a.Session.Vocabulary.Normalize,
				}
			} else {
				var vocabErr error
				vocab, vocabErr = a.Vocabulary(ctx, a.Session.Owner.UserID, a.Session.Owner.OrgID, a.Session.VoicePrefs, cfg.Locale)
				if vocabErr != nil {
					slog.Warn("voiceagent: fallback vocabulary resolution failed", "session_id", a.Session.ID, "err", vocabErr)
				}
			}
			cfg.Keyterms = vocab.Keyterms
			cfg.VocabularyPrompt = vocab.Prompt
			cfg.VocabularyHint = vocab.Hint
			cfg.NormalizeTranscript = vocab.Normalize
			// Cascaded providers apply NormalizeTranscript inside cascaded/provider_turn.go;
			// store it on Adapter only for native providers so replacements run once.
			if _, isCascaded := a.Provider.(*CascadedProvider); !isCascaded {
				if _, isRegCascaded := a.Provider.(*RegisteredAgentProvider); !isRegCascaded {
					a.normalizeTranscript = vocab.Normalize
				}
			}
		}
		if cfg.DirectEndpoint == nil {
			if cfg.KnowledgeBriefing != "" {
				cfg.SystemPrompt = strings.TrimSpace(cfg.SystemPrompt + "\n\n" + cfg.KnowledgeBriefing)
			}
			// The person's own names lead: each provider keeps as many terms as
			// its model takes, from the front (provideropts.KeytermLimits).
			seen := make(map[string]bool)
			terms := make([]string, 0, len(cfg.KnowledgeKeyterms)+len(cfg.Keyterms))
			for _, term := range slices.Concat(cfg.KnowledgeKeyterms, cfg.Keyterms) {
				if key := strings.ToLower(strings.TrimSpace(term)); key != "" && !seen[key] {
					seen[key] = true
					terms = append(terms, term)
				}
			}
			cfg.Keyterms = terms
		}
	}
	if start.TurnReceipts {
		_, native := a.Provider.(*registeredNativeProvider)
		_, cascaded := a.Provider.(*RegisteredAgentProvider)
		if (!native && !cascaded) || a.Session == nil || a.Session.Owner.UserID == "" || cfg.AnonymousGrant != "" || cfg.AgentTargetID == "" || cfg.DirectEndpoint != nil || cfg.modeOnly() || a.native == nil || a.native.turnReceipts == nil {
			a.sendFatalError(ctx, "turn_receipts_unavailable", "Turn receipts are unavailable for this session.")
			return
		}
		user, org, session := a.Session.Owner.UserID, a.Session.Owner.OrgID, a.Session.ID
		if err := a.native.turnReceipts.VoiceTurnAdmissionReady(ctx); err != nil {
			a.sendFatalError(ctx, "turn_receipts_unavailable", "Turn receipt storage is unavailable for this session.")
			return
		}
		cfg.TurnReceiptStart = func(turnCtx context.Context, turnID string) error {
			receipt := store.VoiceTurnReceipt{SessionID: session, TurnID: turnID, Status: "unknown"}
			if err := a.native.turnReceipts.BeginVoiceTurn(turnCtx, user, org, receipt); err != nil {
				return err
			}
			return a.writeFrameChecked(turnCtx, EventFrame{Type: MsgEvent, EventFrameFields: EventFrameFields{EventType: "turn_receipt"}, Turn: &receipt})
		}
		cfg.TurnReceiptDone = func(turnID string) {
			// The receipt is written after the turn ended, so it runs on a
			// context detached from the session's cancellation.
			finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			receipt := store.VoiceTurnReceipt{SessionID: session, TurnID: turnID, Status: "completed"}
			if err := a.native.turnReceipts.CompleteVoiceTurn(finishCtx, user, org, receipt); err == nil {
				// Only a successfully completed receipt is verification
				// evidence — and only after CompleteVoiceTurn succeeded,
				// never before. Late evidence reconciles the matching
				// completed telemetry record by authoritative turn ID.
				a.dialog.turnRecords.bind(session)
				a.dialog.turnRecords.noteVerified(turnID, "turn_receipt_completed")
				a.sendJSON(finishCtx, EventFrame{Type: MsgEvent, EventFrameFields: EventFrameFields{EventType: "turn_receipt"}, Turn: &receipt})
			} else {
				slog.Warn("voiceagent: complete turn receipt failed", "session_id", session, "turn_id", turnID, "err", err)
			}
		}
		cfg.TurnReceiptDispatched = func(turnID string) {
			// The receipt is written after the turn ended, so it runs on a
			// context detached from the session's cancellation.
			updateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			receipt := store.VoiceTurnReceipt{SessionID: session, TurnID: turnID, Status: "dispatched"}
			if err := a.native.turnReceipts.MarkVoiceTurnDispatched(updateCtx, user, org, receipt); err == nil {
				a.sendJSON(updateCtx, EventFrame{Type: MsgEvent, EventFrameFields: EventFrameFields{EventType: "turn_receipt"}, Turn: &receipt})
			} else {
				slog.Warn("voiceagent: mark turn receipt dispatched failed", "session_id", session, "turn_id", turnID, "err", err)
			}
		}
	}
	if mediaOnly {
		// A provider may still emit a tool call even with an empty catalogue.
		// The message pump enforces the same boundary in both directions.
		cfg.Tools = nil
		cfg.OnDeviceAction, cfg.OnDeviceActionAlive = nil, nil
	} else {
		cfg.OnDeviceActionAlive = func() bool {
			return ctx.Err() == nil
		}
		cfg.OnDeviceAction = func(action string, payload map[string]any) bool {
			if strings.TrimSpace(action) == "" || ctx.Err() != nil {
				return false
			}
			return a.sendJSON(ctx, EventFrame{
				Type:             MsgEvent,
				EventFrameFields: EventFrameFields{EventType: EventDeviceAction},
				DeviceAction:     &DeviceActionReceipt{Action: action, Payload: payload},
			})
		}
	}
	a.configureFrontDoor(start, &cfg)
	if err := a.configureConversation(start, &cfg); err != nil {
		a.sendFatalError(ctx, "conversation_control_unsupported", "Conversation control requires a capable client and an authorized Companion session.")
		return
	}
	if a.OnStart != nil {
		if err := a.OnStart(); err != nil {
			// A device cap never ends a speaking conversation
			// (D-2026-12-09-02); only the server's own capacity does.
			if !errors.Is(err, ErrIdentityLimitExceeded) || (a.Session != nil && a.Session.AnonymousGuide) {
				code := "session_unavailable"
				message := "No active voice conversation slot is available. Try again when the current conversation ends."
				if errors.Is(err, ErrGlobalLimitExceeded) {
					code = "global_limit_exceeded"
					message = serviceCapacityMessage(start.Locale)
				}
				a.sendFatalError(ctx, code, message)
				return
			}
			slog.Warn("voiceagent: per-device conversation cap reached; continuing on the soft quota")
		}
	}
	// Merge the front door's server-executed control tools into the
	// provider config before Connect.
	if !mediaOnly && cfg.DirectEndpoint == nil {
		a.mergeServerTools(&cfg)
	}
	// Server-prompted sessions learn the local time and, without tools, that
	// they must not promise checks or actions they cannot perform. Agents and
	// providers that bring their own prompt and tools keep theirs untouched.
	if self, ok := a.Provider.(LiveSelfToolProvider); cfg.DirectEndpoint == nil && cfg.AgentTargetID == "" && (!ok || !self.HandlesOwnTools()) {
		cfg.SystemPrompt = appendSessionContext(cfg.SystemPrompt, a.now(), start.Timezone, cfg.Locale, toolsExcludingHandoff(cfg.Tools) > 0)
	}
	if cfg.DirectEndpoint == nil && cfg.AgentTargetID != "" {
		cfg.Timezone, cfg.SessionClock = sessionTimezone(start.Timezone).String(), sessionClock(a.now(), start.Timezone)
	}
	if a.Session != nil && cfg.modeOnly() {
		cfg.ServerToolRunner = a.runModeServerTool
		if a.modeSlot != nil {
			// The cascaded pipeline has no tool support: its mode reasoner offers none.
			agent, modeErr := newModeChatAgent(cfg, nil, nil)
			if modeErr != nil {
				a.sendFatalError(ctx, "provider_unavailable", "The selected voice provider cannot reason in your model mode.")
				return
			}
			a.modeSlot.Bind(agent)
		}
	}
	// Second-stage wake word check (verifyWake). The person is still speaking
	// the request while it reads the candidate's audio, so budget activation
	// and the provider connect run alongside it, never after it: the media leg
	// is ready by the time the request is. The read pump starts with the check
	// and holds every frame (wake_uplink.go); the check takes the candidate's
	// audio from that hold, and the relayer takes the rest once the provider
	// is ready.
	//
	// Until the candidate is verified, has won its arbitration and the budget
	// authority has answered, its audio goes to the verifier and nowhere else:
	// the provider connects without it. A false wake is speech of the room that
	// nobody meant for us.
	var wakeDone chan wakeCheckResult
	// Wake turn phases for the "voiceagent: wake turn ready" line: when the check began, the verdict came and the
	// provider connect returned. Diagnostics only.
	var wakeBegan, wakeVerdictAt, wakeConnectedAt time.Time
	results := make(chan providerReceiveResult, 1)
	done := make(chan struct{}, 5)
	var clientGone atomic.Bool
	var wg sync.WaitGroup
	if start.Wake != nil && a.WakeVerifier != nil && transport != MediaTransportLiveKit {
		wakeBegan = time.Now()
		wakeDone = make(chan wakeCheckResult, 1)
		// The client-side bookkeeping the read pump touches exists before it
		// starts.
		a.uplinkHold = newClientHold()
		a.idle = newIdleWatchdog(a.IdleTimeout)
		defer a.idle.Stop()
		a.uplink = newUplinkWatch(a.IdleTimeout)
		defer a.uplink.stop()
		if duplex, ok := a.Provider.(live.ContinuousDuplexProvider); ok {
			a.continuousDuplex = duplex.ContinuousDuplex()
		}
		wg.Add(2)
		// Every way out of Run waits for the read pump and the check, also a
		// rejected candidate: the terminal frame goes out, then the closed
		// socket ends the pump's read.
		defer func() {
			cancel()
			a.sendSessionEnd(context.WithoutCancel(parent), endReason)
			a.closeProvider()
			a.closeSocket()
			wg.Wait()
		}()
		go func() {
			defer wg.Done()
			defer a.guardPump("read", done)
			defer a.uplinkHold.stopReading()
			a.readPump(ctx, done)
		}()
		go func() {
			defer wg.Done()
			wakeDone <- a.verifyWake(ctx, start)
		}()
	}
	var budgetDone chan struct{}
	if a.Session != nil && a.Session.VoiceBudget.Deferred {
		// Activate the prepared minute hold concurrently with Provider.Connect
		// and verifyWake so cold-connect latency never pays two serial RTTs.
		// activateVoiceBudget fails open to soft grace on error (D-2026-12-09-02).
		budgetDone = make(chan struct{})
		go func() {
			defer close(budgetDone)
			a.activateVoiceBudget(ctx, budget)
		}()
	}
	waitBudget := func() {
		if budgetDone != nil {
			<-budgetDone
			budgetDone = nil
		}
	}
	defer waitBudget()
	connectTimeout := a.ConnectTimeout
	if connectTimeout <= 0 {
		connectTimeout = 15 * time.Second
	}
	// Cancel the session only if readiness stalls. Stopping this timer after
	// success preserves the context used by provider background work.
	connectTimer := time.AfterFunc(connectTimeout, cancel)
	defer connectTimer.Stop()
	if ctx.Err() != nil {
		waitBudget()
		if budgetEnded() {
			endReason = "grace_exhausted"
		} else if authorizationEnded() {
			endReason = "authorization_expired"
			a.sendFatalError(parent, "auth_expired", "Start a new authorized voice session.")
		}
		return
	}
	// The provider connect. A wake turn runs it beside the candidate
	// verification and acknowledges listening as soon as the candidate is
	// verified (wake_uplink.go holds the frames that arrive meanwhile); every
	// other session still completes the connect before it is told to listen.
	connectFailed := func(err error) {
		a.noteProviderFailure("provider_connect_failed")
		cancel()
		waitBudget()
		a.closeProvider()
		if budgetEnded() {
			endReason = "grace_exhausted"
		} else if authorizationEnded() {
			endReason = "authorization_expired"
			a.sendFatalError(parent, "auth_expired", "Start a new authorized voice session.")
		} else if errors.Is(err, errNativeConsentDenied) {
			a.sendFatalError(parent, "voice_consent_required", "Review cloud voice and recording consent in voice settings before starting a new session.")
		} else {
			slog.Warn("voiceagent: provider connect failed", "err", err)
			a.sendFatalError(parent, "provider_connect_failed", "The voice provider could not connect.")
		}
	}
	var wake wakeCheckResult
	var wakeReady chan struct{}
	if wakeDone == nil {
		if err := a.Provider.Connect(ctx, cfg); err != nil {
			connectFailed(err)
			return
		}
	} else {
		// The connect runs beside the verification, and the verdict gates the
		// listening acknowledgement: a rejected, arbitrated or withdrawn
		// candidate ends the turn exactly as before, whether or not the
		// provider connected meanwhile — a false activation never ends on
		// provider_connect_failed.
		connectDone := make(chan error, 1)
		go func() { connectDone <- a.Provider.Connect(ctx, cfg) }()
		wake = <-wakeDone
		wakeVerdictAt = time.Now()
		if !wake.ok {
			// The connect still in flight is ended and awaited before the
			// provider closes, so a late connect never leaves a provider
			// connection open behind a rejected candidate.
			cancel()
			<-connectDone
			waitBudget()
			a.closeProvider()
			endReason = wake.reason
			return
		}
		// Verified and admitted: acknowledge listening now, while the provider
		// connect finishes beside it. The read pump holds the frames that
		// arrive (wake_uplink.go); the relayer feeds them to the provider in
		// order once the connect is consumed below.
		wakeReady = make(chan struct{})
		a.sendListeningAck(ctx, start)
		if err := <-connectDone; err != nil {
			connectFailed(err)
			return
		}
		wakeConnectedAt = time.Now()
	}
	waitBudget()
	connectedAt = a.now()
	a.dialog.providerConnected.Store(true)
	if budget != nil {
		budget.MarkConnected(connectedAt, normalizeProviderName(a.Provider.Name()))
	}
	if transport == MediaTransportLiveKit {
		bridge, err := a.MediaBridge.Start(ctx, MediaBridgeRequest{
			SessionID: a.Session.ID,
			Owner:     a.Session.Owner,
			Provider:  a.Provider,
		})
		if err != nil {
			a.sendFatalError(parent, "media_bridge_failed", "The voice media transport could not connect.")
			return
		}
		a.mediaBridge = bridge
		a.bridgeAutomatic = cfg.Automatic
		defer a.closeMediaBridge()
	}
	connectTimer.Stop()
	if ctx.Err() != nil {
		if budgetEnded() {
			endReason = "grace_exhausted"
		} else if authorizationEnded() {
			endReason = "authorization_expired"
		}
		return
	}

	// The verified wake audio (request after the phrase) goes to the provider
	// first; frames the device sent meanwhile follow through the hold relayer
	// (a wake turn) or the read pump (every other session). It is the first
	// audio the provider gets: the verdict, the arbitration and the budget
	// answer all lie behind.
	if wakeDone != nil && !a.uplinkHold.clientGone() {
		if starter, ok := a.Provider.(wakeStarter); ok && !starter.StartWake(wake.start) {
			// It cannot take the turn (its authorization ran out during the
			// check): it gets no audio, and the session ends as after a failed
			// connect.
			connectFailed(errWakeTurnRefused)
			return
		}
	}
	for off := 0; off < len(wake.audio); off += 3200 {
		if a.uplinkHold.clientGone() {
			break
		}
		if err := a.Provider.SendAudio(wake.audio[off:min(off+3200, len(wake.audio))]); err != nil {
			slog.Warn("voiceagent: wake audio replay failed", "err", err)
			break
		}
	}
	if wakeDone != nil && a.uplinkHold.clientGone() {
		// The client stopped or its socket broke: nobody is left to answer.
		endReason = "client"
		return
	}
	if wake.ended {
		if err := a.Provider.SendAudioStreamEnd(); err != nil {
			slog.Warn("voiceagent: wake audio end failed", "err", err)
		}
	}
	if wakeDone == nil {
		a.sendListeningAck(ctx, start)
	}
	if stepResolver, ok := a.Persona.(StepResolver); ok {
		a.flow = NewSequenceRunner(start, cfg, stepResolver)
	} else {
		a.flow = NewSequenceRunner(start, cfg, nil)
	}
	if entered := a.flow.InitialEnteredFrame(); entered != nil {
		a.sendJSON(ctx, *entered)
	}
	if wakeReady != nil {
		// The hold relayer becomes the session's uplink: it drains the frames
		// read while the provider connected and keeps dispatching in arrival
		// order for the rest of the session. It starts after the flow runner
		// exists, so a control frame the device sent while the provider
		// connected never reaches an uninitialized session.
		heldFrames, heldBytes := a.uplinkHold.size()
		now := time.Now()
		slog.Info("voiceagent: wake turn ready",
			"verify_ms", wakeVerdictAt.Sub(wakeBegan).Milliseconds(),
			"connect_after_verdict_ms", max(0, wakeConnectedAt.Sub(wakeVerdictAt).Milliseconds()),
			"relay_after_verdict_ms", now.Sub(wakeVerdictAt).Milliseconds(),
			"wake_audio_ms", len(wake.audio)*1000/wakePCMBytesPerSecond,
			"wake_lead_ms", len(wake.start.Lead)*1000/wakePCMBytesPerSecond,
			"held_frames", heldFrames,
			"held_ms", heldBytes*1000/wakePCMBytesPerSecond)
		wg.Add(1)
		go func() { defer wg.Done(); a.relayHeldFrames(ctx, wakeReady, done) }()
		close(wakeReady)
	}

	a.toolSem = make(chan struct{}, maxConcurrentServerToolCalls)
	if wakeDone == nil {
		if duplex, ok := a.Provider.(live.ContinuousDuplexProvider); ok {
			a.continuousDuplex = duplex.ContinuousDuplex()
		}
		a.idle = newIdleWatchdog(a.IdleTimeout)
		defer a.idle.Stop()
		a.uplink = newUplinkWatch(a.IdleTimeout)
		defer a.uplink.stop()
	}
	var maxDuration <-chan time.Time
	var maxTimer *time.Timer
	if a.MaxDuration > 0 {
		maxTimer = time.NewTimer(a.MaxDuration)
		maxDuration = maxTimer.C
		defer maxTimer.Stop()
	}

	a.receiveEpoch = 1
	if wakeDone == nil {
		wg.Add(1)
		go func() { defer wg.Done(); defer a.guardPump("read", done); a.readPump(ctx, done) }()
	}
	wg.Add(3)
	go func() { defer wg.Done(); defer a.guardPump("heartbeat", done); a.heartbeat(ctx, done, &clientGone) }()
	go func() { defer wg.Done(); defer a.guardPump("provider", done); a.providerReadPump(ctx, results) }()
	go func() { defer wg.Done(); defer a.guardPump("write", done); a.writePump(ctx, done, results) }()

	select {
	case <-done:
		// One of the pumps returned: a client disconnect, provider EOF,
		// GoAway, or explicit MsgStop. The other pumps exit naturally
		// when ctx cancels below. A client that sent stop or closed its
		// socket ended the session itself ("client", the reason the stop
		// frame already carries); a fatal error frame sent before still
		// wins (Adapter.endReason).
		if budgetEnded() {
			endReason = "grace_exhausted"
		} else if authorizationEnded() {
			endReason = "authorization_expired"
		} else if parent.Err() != nil {
			endReason = "shutdown"
		} else if clientGone.Load() {
			endReason = "client_gone"
		} else if a.dialog.clientClosed.Load() {
			endReason = "client"
		}
	case <-ctx.Done():
		if budgetEnded() {
			endReason = "grace_exhausted"
		} else if authorizationEnded() {
			endReason = "authorization_expired"
		} else {
			endReason = "shutdown"
		}
	case <-a.idle.Fired():
		slog.Info("voiceagent: session idle timeout reached; closing",
			"session_id", a.Session.ID,
			"timeout", a.IdleTimeout,
		)
		endReason = "idle"
	case <-a.uplink.fired():
		// The client was streaming input audio and then delivered nothing
		// (a stalled device uplink). Close instead of waiting for the
		// client's own teardown or the general idle timeout.
		slog.Info("voiceagent: client audio uplink stalled mid-input; closing",
			"session_id", a.Session.ID,
			"timeout", min(uplinkStallTimeout, a.IdleTimeout),
		)
		endReason = "idle"
	case <-maxDuration:
		slog.Info("voiceagent: session max duration reached; closing",
			"session_id", a.Session.ID,
			"max_duration", a.MaxDuration,
		)
		endReason = "max_duration"
	}
	cancel()
	a.sendSessionEnd(context.WithoutCancel(parent), endReason)
	// Close before joining pumps: providers whose send API has no context
	// parameter can otherwise stay blocked on network writes after cancellation.
	a.closeProvider()
	a.closeMediaBridge()
	a.closeSocket()
	wg.Wait()
	// Wait for in-flight server-side tool executions before the deferred
	// provider Close runs; ctx is cancelled so they abort promptly.
	a.toolWG.Wait()
}

func (a *Adapter) closeProvider() {
	if a.Provider != nil {
		a.providerClose.Do(func() { _ = a.Provider.Close() })
	}
}

func (a *Adapter) closeMediaBridge() {
	if a.mediaBridge != nil {
		a.mediaClose.Do(func() {
			// Retire the queue under the same fence as SendAudio. Network
			// teardown can block and must run outside that fence.
			a.writeMu.Lock()
			a.mediaBridgeDone.Store(true)
			a.writeMu.Unlock()
			_ = a.mediaBridge.Close()
		})
	}
}

// activeMediaBridge is the session's media bridge, or nil once it is closed.
func (a *Adapter) activeMediaBridge() MediaBridge {
	if a.mediaBridge == nil || a.mediaBridgeDone.Load() {
		return nil
	}
	return a.mediaBridge
}

// audioTransport is the session's live audio transport (see mediaTransportNow).
func (a *Adapter) audioTransport() string {
	if transport, ok := a.mediaTransportNow.Load().(string); ok && transport != "" {
		return transport
	}
	return MediaTransportWebSocket
}

func (a *Adapter) setAudioTransport(transport string) {
	a.mediaTransportNow.Store(transport)
}

func (a *Adapter) now() time.Time {
	if a.Clock != nil {
		return a.Clock()
	}
	return time.Now()
}

// sendListeningAck reports the session ready to listen: the backend and
// transport that actually serve it on the session_ready frame (the
// start.provider → voice-pref → default precedence already ran). Clients need
// this to distinguish e.g. native Deepgram from the cascaded pipeline and to
// gate `cancel` support on servers that ship it. A wake turn sends it before
// its provider connect has finished (Adapter.Run); every other session after
// the connect succeeded.
func (a *Adapter) sendListeningAck(ctx context.Context, start StartFrame) {
	providerName := normalizeProviderName(start.Provider)
	if providerName == "" && a.Provider != nil {
		// Pre-injected provider (tests) with no client-requested name.
		providerName = normalizeProviderName(a.Provider.Name())
	}
	if serving, ok := a.Provider.(interface{ ServingProvider() string }); ok {
		// A session whose provider already failed over answers on its
		// failover provider, and the client must be told which backend serves
		// it rather than the one the start frame selected.
		if name := serving.ServingProvider(); name != "" {
			providerName = name
		}
	}
	a.sendJSON(ctx, StateFrame{
		Type:             MsgState,
		EventFrameFields: a.eventFrameFields(nil, EventSessionReady),
		State:            "listening",
		Provider:         providerName,
		MediaTransport:   a.audioTransport(),
	})
	a.sessionReady.Store(true)
}

// guardPump converts a panic in a spawned session pump into a clean session
// teardown. The read/write pumps run in goroutines that the HTTP Recover
// middleware cannot reach, so an unrecovered panic here would crash the whole
// server process instead of ending a single session. Signalling done mirrors
// the pumps' normal exit path so the session shuts down gracefully.
func (a *Adapter) guardPump(name string, done chan<- struct{}) {
	rec := recover()
	if rec == nil {
		return
	}
	slog.Error("voiceagent: session pump panic recovered",
		"session_id", a.Session.ID,
		"pump", name,
		"stack", string(debug.Stack()),
	)
	select {
	case done <- struct{}{}:
	default:
	}
}
