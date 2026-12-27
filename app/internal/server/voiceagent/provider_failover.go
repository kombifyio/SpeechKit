//go:build linux

package voiceagent

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Errors the wrapper returns when the provider now serving the session cannot
// do what the caller asked: the caller then falls back to its text-based route
// or reports the failure, exactly as it does for a provider that never had the
// capability.
var (
	errToolResponseUnsupported      = errors.New("voiceagent: provider does not accept tool responses")
	errInstructionUpdateUnsupported = errors.New("voiceagent: provider cannot update its instructions")
	errMessageInjectionUnsupported  = errors.New("voiceagent: provider has no message queue")
)

// maxTurnCaptureBytes bounds the caller audio one turn keeps for a failover
// replay: 4 MiB of 16 kHz S16LE mono is about two minutes of speech, far
// beyond a spoken turn, and the cap stops one long recording from growing a
// session's memory without limit.
const maxTurnCaptureBytes = 4 << 20

// primaryConnectBudget bounds the first provider's connect when a successor is
// ready: a silent vendor must leave enough of the session's connect time for
// the successor to answer the person.
const primaryConnectBudget = 6 * time.Second

// failoverProviderFor names the provider that takes over from provider, or ""
// when nothing does. Every provider that runs the conversation on its own
// socket can drop it, so each one hands over to the deployment's failover
// provider, and that one to the second. The cascaded pipeline and the
// registered-agent providers have no vendor socket to lose.
func (a *Adapter) failoverProviderFor(provider string) string {
	first, second := normalizeProviderName(a.FailoverProvider), normalizeProviderName(a.SecondFailover)
	switch provider = normalizeProviderName(provider); provider {
	case "gemini", "openai", "gpt-live", "xai", "assemblyai", "deepgram":
		if a.euOnly {
			// An EU-profile session hands over only to another EU-qualified provider.
			return a.euProvider("", provider)
		}
		if a.mediaOnly() {
			// A successor cannot acquire a recording or agent grant the
			// standalone session never had, even on a mid-turn failover.
			for _, name := range []string{first, second} {
				if name != provider && standaloneVoiceProvider(name) && a.Providers[name] != nil {
					return name
				}
			}
			return ""
		}
		if provider != first {
			return first
		}
		return second
	}
	return ""
}

// turnCapture keeps the caller's audio of the current turn until the provider
// answers that turn. It is what makes a mid-turn failover lossless: the
// successor receives the utterance the failed provider dropped, and a turn that
// already produced an answer is never replayed (nothing is spoken twice).
type turnCapture struct {
	mu       sync.Mutex
	chunks   [][]byte
	bytes    int
	ended    bool
	overflow bool
}

// record keeps one uplink chunk of the current turn.
func (c *turnCapture) record(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bytes+len(chunk) > maxTurnCaptureBytes {
		// The head of the utterance is what a replay needs first; a turn past
		// the cap keeps what it already has instead of growing without bound.
		c.overflow = true
		return
	}
	c.chunks = append(c.chunks, append([]byte(nil), chunk...))
	c.bytes += len(chunk)
}

// end records that the caller finished the turn (audio_end), so a replay
// finishes it on the successor instead of leaving the successor listening.
func (c *turnCapture) end() {
	c.mu.Lock()
	c.ended = true
	c.mu.Unlock()
}

// observe drops the captured turn once the provider answered it or the turn
// resolved another way (barge-in, a failed turn, the provider's own end).
func (c *turnCapture) observe(msg *LiveMessage) {
	if msg == nil {
		return
	}
	if msg.Interrupted || msg.Done || len(msg.Audio) > 0 || msg.OutputTranscript != "" || msg.ErrorCode != "" {
		c.clear()
	}
}

// drain hands the captured chunks to the caller and forgets them, so a replay
// that runs while the caller keeps speaking picks the rest up next round, in
// the order it was spoken.
func (c *turnCapture) drain() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	chunks := c.chunks
	c.chunks, c.bytes = nil, 0
	return chunks
}

// finished reports whether the caller had finished the turn when it was
// captured, and clears the turn for the successor's first real turn.
func (c *turnCapture) finished() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	ended := c.ended
	c.chunks, c.bytes, c.ended, c.overflow = nil, 0, false, false
	return ended
}

func (c *turnCapture) clear() {
	c.mu.Lock()
	c.chunks, c.bytes, c.ended, c.overflow = nil, 0, false, false
	c.mu.Unlock()
}

// providerFailover keeps a session answering when its realtime provider fails
// at connect or mid-turn (owner rule D-2026-12-09-02: a person who speaks is
// never refused). Instead of ending the session with provider_connect_failed or
// provider_receive_failed, it connects the session's failover provider in the
// same session, replays the audio of the turn in flight and keeps serving the
// client's socket: no disconnect, no fatal error, no lost utterance and no
// second answer to a turn that was already answered.
//
// It wraps the provider itself, below the registered-agent wrapper, so every
// path that writes to the provider — the read pump's uplink, the LiveKit media
// bridge's writer, tool responses — reaches the live provider through this
// handle. A failover therefore never writes into the dead provider's leg.
type providerFailover struct {
	primary LiveProviderAdapter
	// next builds the successor. A nil builder or an unbuildable provider
	// leaves the adapter's own terminal path in charge.
	next func() LiveProviderAdapter
	// adapt gives the successor the session config it speaks (its own API key,
	// a voice its catalog holds for the locale): the config the session
	// resolved belongs to the provider that failed.
	adapt func(LiveConfigFrame) LiveConfigFrame
	// onSwitch reports a successful handover to the adapter (client state
	// frame, media bridge teardown). It runs after the swap.
	onSwitch func(ctx context.Context, from, to string)
	// serves reports whether the successor can serve this session at all; nil
	// means it can.
	serves func(LiveConfigFrame) bool
	// connectBudget overrides primaryConnectBudget.
	connectBudget time.Duration

	// mu guards the session state below and the decision of who owns an uplink
	// write. It is never held across a provider write.
	mu          sync.Mutex
	current     LiveProviderAdapter
	cfg         LiveConfigFrame
	sessionCtx  context.Context
	stopPrimary context.CancelFunc
	handedOver  bool
	handover    chan struct{} // non-nil until the one allowed handoff settles
	closed      bool
	capture     turnCapture

	// sendMu serializes writes to the provider that serves the session, so the
	// caller's live audio and the replayed turn never interleave out of order.
	sendMu sync.Mutex
}

func (f *providerFailover) Connect(ctx context.Context, cfg LiveConfigFrame) error {
	// The provider keeps this context for its background work, so only a stalled
	// connect or the session's end cancels it.
	primaryCtx, stopPrimary := context.WithCancel(ctx)
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		stopPrimary()
		return context.Canceled
	}
	f.cfg = cfg
	f.sessionCtx = ctx
	f.stopPrimary = stopPrimary
	if f.current == nil {
		f.current = f.primary
	}
	f.mu.Unlock()
	if f.serves != nil && !f.serves(cfg) {
		// Nobody takes this session over, so its provider gets all the time the
		// session has to connect.
		err := f.primary.Connect(primaryCtx, cfg)
		if err != nil {
			stopPrimary()
		}
		return err
	}
	budget := f.connectBudget
	if budget <= 0 {
		budget = primaryConnectBudget
	}
	stalled := time.AfterFunc(budget, stopPrimary)
	err := f.primary.Connect(primaryCtx, cfg)
	late := !stalled.Stop() && err == nil
	if late {
		// It connected just as its time ran out: the connection lost its context.
		err = context.DeadlineExceeded
	}
	if err == nil {
		return nil
	}
	stopPrimary()
	// Nothing was spoken yet, so the session simply starts on the successor
	// instead of failing at upgrade. The handover closes the first provider.
	if ctx.Err() == nil && f.handoff(ctx, err) {
		return nil
	}
	if late {
		_ = f.primary.Close()
	}
	return err
}

func (f *providerFailover) SendAudio(chunk []byte) error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return context.Canceled
	}
	f.capture.record(chunk)
	if f.handover != nil {
		// The successor is connecting; this chunk joins the replay the handover
		// already owns instead of failing or stalling the caller's uplink.
		f.mu.Unlock()
		return nil
	}
	live := f.current
	f.mu.Unlock()

	f.sendMu.Lock()
	if f.live() != live {
		// A handover replaced the provider after this chunk was captured, and
		// its replay carried the chunk: writing it again would repeat it, and
		// the replaced provider is closing.
		f.sendMu.Unlock()
		return nil
	}
	err := live.SendAudio(chunk)
	f.sendMu.Unlock()
	if err == nil {
		return nil
	}
	// The chunk is captured: hand over and let the replay carry it, rather than
	// ending the session with audio_upstream_failed.
	if f.handoff(f.sessionContext(), err) {
		return nil
	}
	if f.superseded(live) || f.handoverInFlight() {
		// The failed write was aimed at the provider a handover has just
		// replaced, and the chunk is captured for it: not a session failure.
		return nil
	}
	return err
}

func (f *providerFailover) SendAudioStreamEnd() error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return context.Canceled
	}
	f.capture.end()
	if f.handover != nil {
		f.mu.Unlock()
		return nil
	}
	live := f.current
	f.mu.Unlock()

	f.sendMu.Lock()
	if f.live() != live {
		// The replay ends the stream on the successor.
		f.sendMu.Unlock()
		return nil
	}
	err := live.SendAudioStreamEnd()
	f.sendMu.Unlock()
	if err == nil {
		return nil
	}
	if f.handoff(f.sessionContext(), err) {
		return nil
	}
	if f.superseded(live) || f.handoverInFlight() {
		return nil
	}
	return err
}

func (f *providerFailover) SendText(text string) error {
	// Read under the write lock: the text goes to the provider serving the
	// session, never to one a handover replaced and is closing.
	f.sendMu.Lock()
	defer f.sendMu.Unlock()
	live := f.live()
	if live == nil {
		return context.Canceled
	}
	return live.SendText(text)
}

// Receive owns the receive leg of the session. A provider error hands the
// session over and then keeps reading on the successor: the adapter above never
// sees the failure, so the turn it interrupts is answered instead of ending the
// session.
func (f *providerFailover) Receive(ctx context.Context) (*LiveMessage, error) {
	for {
		f.mu.Lock()
		live := f.current
		f.mu.Unlock()
		msg, err := live.Receive(ctx)
		if err == nil {
			f.capture.observe(msg)
			return msg, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
		if !f.handoff(ctx, err) {
			// A write may have started the handover: this read failed because
			// the failed provider is closing. Keep reading on the successor
			// once it serves the session.
			if f.awaitHandover(ctx) && f.superseded(live) {
				continue
			}
			// No successor this error could be handed to, or the successor
			// itself failed: the adapter's terminal path, with its failure
			// notice, ends the session as before.
			return nil, err
		}
	}
}

func (f *providerFailover) Close() error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.closed = true
	live, stopPrimary := f.current, f.stopPrimary
	f.mu.Unlock()
	if stopPrimary != nil {
		stopPrimary()
	}
	// The transport itself unblocks an outstanding send. Waiting for sendMu
	// here would let a stalled uplink defeat the five-second write timeout.
	return live.Close()
}

func (f *providerFailover) Name() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current.Name()
}

func (f *providerFailover) sessionContext() context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessionCtx != nil {
		return f.sessionCtx
	}
	return context.Background()
}

// handoff moves the session to the failover provider after the live one failed
// with cause, and reports whether this call is the one that installed it. It is
// attempted once per session: a successor that fails too leaves cause in the
// adapter's terminal path, which then ends the session with its own failure
// notice as before, and a later failure is never handed over again.
func (f *providerFailover) handoff(ctx context.Context, cause error) bool {
	f.mu.Lock()
	if f.handedOver || f.next == nil || f.closed || (f.serves != nil && !f.serves(f.cfg)) {
		f.mu.Unlock()
		return false
	}
	f.handedOver, f.handover = true, make(chan struct{})
	cfg := f.adapt(f.cfg)
	next := f.next()
	f.mu.Unlock()
	if next == nil {
		f.mu.Lock()
		f.finishHandoverLocked()
		f.mu.Unlock()
		return false
	}

	if err := next.Connect(ctx, cfg); err != nil {
		f.mu.Lock()
		f.finishHandoverLocked()
		f.mu.Unlock()
		_ = next.Close()
		slog.Warn("voiceagent: voice provider failover could not connect; the session keeps its failed provider",
			"provider", next.Name(), "err", err)
		return false
	}

	// Publish only while holding the write lock. While an old write is
	// blocked, Close must still see and interrupt that exact provider.
	f.sendMu.Lock()
	f.mu.Lock()
	if f.closed {
		// The session ended while the successor connected: it is not a provider
		// of this session any more, so it must not stay open.
		f.finishHandoverLocked()
		f.mu.Unlock()
		f.sendMu.Unlock()
		_ = next.Close()
		return false
	}
	previous := f.current
	f.current = next
	f.cfg = cfg
	f.mu.Unlock()

	// Replay the turn on the successor. While handover is non-nil every uplink
	// chunk is captured instead of written, so the successor hears the caller's
	// utterance before any later chunk, in the order it was spoken, exactly
	// once. The loop drains what arrived meanwhile, so nothing is dropped.
	replayed := 0
	for {
		f.mu.Lock()
		if f.closed {
			f.finishHandoverLocked()
			f.mu.Unlock()
			break
		}
		chunks := f.capture.drain()
		if len(chunks) == 0 {
			finished := f.capture.finished()
			f.finishHandoverLocked()
			f.mu.Unlock()
			if finished {
				_ = next.SendAudioStreamEnd()
			}
			break
		}
		f.mu.Unlock()
		for _, chunk := range chunks {
			replayed += len(chunk)
		}
		var replayErr error
		for _, chunk := range chunks {
			if replayErr = next.SendAudio(chunk); replayErr != nil {
				break
			}
		}
		if replayErr != nil {
			slog.Warn("voiceagent: voice provider failover replay stopped", "provider", next.Name(), "err", replayErr)
			f.mu.Lock()
			f.finishHandoverLocked()
			f.capture.clear()
			f.mu.Unlock()
			break
		}
	}
	f.sendMu.Unlock()
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	if closed {
		// Close already owns the successor. Retire only the old socket here.
		_ = previous.Close()
		return false
	}

	// Nothing writes to the failed provider any more: every uplink write checks
	// under the write lock whether its provider was replaced, so closing it
	// cannot reach a dead handle from the media bridge or the read pump.
	_ = previous.Close()
	slog.Warn("voiceagent: voice provider failed; the session continues on its failover provider",
		"from", previous.Name(), "to", next.Name(), "replayed_turn", replayed > 0, "replayed_bytes", replayed, "failed", cause)
	if f.onSwitch != nil {
		f.onSwitch(ctx, previous.Name(), next.Name())
	}
	return true
}

// superseded reports whether provider is no longer the one serving the session:
// a handover replaced it while a write to it was in flight.
func (f *providerFailover) superseded(provider LiveProviderAdapter) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return provider != f.current
}

// awaitHandover waits while a handover connects its successor and reports
// whether it finished before ctx ended.
func (f *providerFailover) awaitHandover(ctx context.Context) bool {
	f.mu.Lock()
	done := f.handover
	f.mu.Unlock()
	if done == nil {
		return true
	}
	select {
	case <-ctx.Done():
		return false
	case <-done:
		return true
	}
}

func (f *providerFailover) finishHandoverLocked() {
	close(f.handover)
	f.handover = nil
}

// handoverInFlight reports whether a handover is connecting its successor now.
func (f *providerFailover) handoverInFlight() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.handover != nil
}

// ServingProvider names the provider that actually answers the session, which
// differs from the one the start frame selected after a failover.
func (f *providerFailover) ServingProvider() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return normalizeProviderName(f.current.Name())
}

// ── forwarded provider capabilities ─────────────────────────────────────────
//
// The wrapper is the session's provider handle, so the capabilities the adapter
// and the registered-agent wrapper probe after connect are forwarded to the
// provider that currently serves the session. Capabilities whose meaning a
// handover would change mid-session — a voice that switches language, an agent
// message injector — are forwarded only for a provider that has them
// (switchingFailover): the session's tool list is fixed at connect, so claiming
// them here would offer a tool the session never declares.

func (f *providerFailover) SupportsLiveKitTransport() bool {
	f.mu.Lock()
	live := f.current
	f.mu.Unlock()
	return providerSupportsLiveKitTransport(live)
}

func (f *providerFailover) HandlesOwnTools() bool {
	f.mu.Lock()
	live := f.current
	f.mu.Unlock()
	if self, ok := live.(LiveSelfToolProvider); ok {
		return self.HandlesOwnTools()
	}
	return false
}

func (f *providerFailover) SendToolResponse(frame ToolResponseFrame) error {
	f.mu.Lock()
	live := f.current
	f.mu.Unlock()
	if responder, ok := live.(LiveToolResponder); ok {
		return responder.SendToolResponse(frame)
	}
	return errToolResponseUnsupported
}

func (f *providerFailover) UpdateInstructions(ctx context.Context, cfg LiveConfigFrame) error {
	f.mu.Lock()
	live := f.current
	f.mu.Unlock()
	if updater, ok := live.(LiveInstructionUpdater); ok {
		return updater.UpdateInstructions(ctx, cfg)
	}
	return errInstructionUpdateUnsupported
}

func (f *providerFailover) CancelResponse() error {
	f.mu.Lock()
	live := f.current
	f.mu.Unlock()
	if canceller, ok := live.(LiveResponseCanceller); ok {
		return canceller.CancelResponse()
	}
	return nil
}

func (f *providerFailover) ResponsePending() bool {
	f.mu.Lock()
	live := f.current
	f.mu.Unlock()
	if pending, ok := live.(LivePendingResponse); ok {
		return pending.ResponsePending()
	}
	return false
}

func (f *providerFailover) working() bool {
	f.mu.Lock()
	live := f.current
	f.mu.Unlock()
	worker, ok := live.(interface{ working() bool })
	return ok && worker.working()
}

func (f *providerFailover) ContinuousDuplex() bool {
	f.mu.Lock()
	live := f.current
	f.mu.Unlock()
	if duplex, ok := live.(interface{ ContinuousDuplex() bool }); ok {
		return duplex.ContinuousDuplex()
	}
	return false
}

func (f *providerFailover) NoteThinkRefusal(code string) {
	f.mu.Lock()
	live := f.current
	f.mu.Unlock()
	if noter, ok := live.(interface{ NoteThinkRefusal(code string) }); ok {
		noter.NoteThinkRefusal(code)
	}
}

// switchingFailover is the handle of a session that starts on a provider with
// one voice per language and its own message queue (Deepgram).
type switchingFailover struct{ *providerFailover }

// live is the provider that serves the session, or nil once it ended. The
// caller holds sendMu, so a handover cannot swap the provider mid-write.
func (f *providerFailover) live() LiveProviderAdapter {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	return f.current
}

// SwitchSpeakLanguage moves the voice to another language. A successor without
// the capability speaks every language with the voice it has.
func (f switchingFailover) SwitchSpeakLanguage(ctx context.Context, locale, instruction string) (string, error) {
	f.sendMu.Lock()
	defer f.sendMu.Unlock()
	live := f.live()
	if live == nil {
		return "", context.Canceled
	}
	if switcher, ok := live.(LiveSpeakLanguageSwitcher); ok {
		return switcher.SwitchSpeakLanguage(ctx, locale, instruction)
	}
	return "", nil
}

func (f switchingFailover) InjectAgentMessage(text, behavior string) error {
	f.sendMu.Lock()
	defer f.sendMu.Unlock()
	live := f.live()
	if live == nil {
		return context.Canceled
	}
	if injector, ok := live.(LiveAgentMessageInjector); ok {
		return injector.InjectAgentMessage(text, behavior)
	}
	return errMessageInjectionUnsupported
}

// ── adapter wiring ──────────────────────────────────────────────────────────

// withProviderFailover wraps provider so that a connect or receive failure
// hands the session to its failover provider (failoverProviderFor) instead of
// ending it (D-2026-12-09-02: a person who speaks is never refused). It wraps
// only when the deployment registered that provider with a factory of its own.
func (a *Adapter) withProviderFailover(provider LiveProviderAdapter, resolved string) LiveProviderAdapter {
	name := a.failoverProviderFor(resolved)
	if provider == nil || name == "" {
		return provider
	}
	factory := a.Providers[name]
	if factory == nil {
		return provider
	}
	adapter, ok := factory.(ProviderConfigAdapter)
	if !ok {
		// The session config carries the failed provider's credential and model:
		// a successor that cannot replace them would receive another vendor's key.
		slog.Warn("voiceagent: failover provider does not adapt the session config; no failover for this session",
			"provider", name)
		return provider
	}
	adapt := adapter.AdaptConfig
	failover := &providerFailover{
		primary:  provider,
		current:  provider,
		next:     factory.NewProvider,
		adapt:    adapt,
		onSwitch: a.providerSwitched,
	}
	if name != "deepgram" {
		// Only Deepgram takes the person's own model as its think step; any other
		// successor thinks with its own model. A session that runs on the
		// person's own model or endpoint never moves to such a provider.
		failover.serves = func(cfg LiveConfigFrame) bool {
			return cfg.NativeLLMBaseURL == "" && cfg.DirectEndpoint == nil
		}
	}
	if _, ok := provider.(LiveSpeakLanguageSwitcher); ok {
		return switchingFailover{failover}
	}
	return failover
}

// providerSwitched tells the client which provider now answers the session and
// ends LiveKit media when the successor cannot carry that transport
// (D-2026-12-11-02). Bridged audio reaches the provider through this session's
// stable handle, so it follows the handover and is never written into the failed
// provider's leg; a successor that cannot consume the transport ends the bridge
// and the session continues over its WebSocket audio.
func (a *Adapter) providerSwitched(ctx context.Context, from, to string) {
	sessionID := ""
	if a.Session != nil {
		sessionID = a.Session.ID
	}
	slog.Warn("voiceagent: provider failed; the session continues on its failover provider",
		"session_id", sessionID, "from", normalizeProviderName(from), "to", normalizeProviderName(to))
	// The handover is a real retry/fallback of the turn in flight: advance
	// the telemetry attempt and stamp the successor onward, never backwards.
	a.stampTurnContext()
	a.dialog.turnRecords.noteFailover(normalizeProviderName(to))
	transport := a.audioTransport()
	if a.activeMediaBridge() != nil && !providerSupportsLiveKitTransport(a.Provider) {
		a.closeMediaBridge()
		transport = MediaTransportWebSocket
		a.setAudioTransport(transport)
	}
	if !a.sessionReady.Load() {
		// The ready frame has not gone out yet: it already names the provider
		// that serves the session, so there is no switch to report.
		return
	}
	// A plain state frame, not a second session_ready: clients read the provider
	// and media_transport fields to follow the session, and a session_ready
	// event would restart their setup.
	a.sendJSON(ctx, StateFrame{
		Type:             MsgState,
		EventFrameFields: a.eventFrameFields(nil, ""),
		State:            "listening",
		Provider:         normalizeProviderName(to),
		MediaTransport:   transport,
	})
}
