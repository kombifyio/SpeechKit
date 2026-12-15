//go:build linux

package voiceagent

import (
	"context"
	"errors"
	"log/slog"
	"sync"
)

// Errors the wrapper returns when the provider now serving the session cannot
// do what the caller asked: the caller then falls back to its text-based route
// or reports the failure, exactly as it does for a provider that never had the
// capability.
var (
	errToolResponseUnsupported      = errors.New("voiceagent: provider does not accept tool responses")
	errInstructionUpdateUnsupported = errors.New("voiceagent: provider cannot update its instructions")
)

// maxTurnCaptureBytes bounds the caller audio one turn keeps for a failover
// replay: 4 MiB of 16 kHz S16LE mono is about two minutes of speech, far
// beyond a spoken turn, and the cap stops one long recording from growing a
// session's memory without limit.
const maxTurnCaptureBytes = 4 << 20

// failoverProviderEligible reports whether a session's resolved provider hands
// a failure over to the session's FailoverProvider. Gemini Live is the provider
// whose connect and mid-turn close failures are seen in production (a rejected
// voice id, a 1007 close, a dropped socket), so it is the one whose failure
// must not end the session.
func failoverProviderEligible(provider string) bool {
	return normalizeProviderName(provider) == "gemini"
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

	// mu guards the session state below and the decision of who owns an uplink
	// write. It is never held across a provider write.
	mu          sync.Mutex
	current     LiveProviderAdapter
	cfg         LiveConfigFrame
	sessionCtx  context.Context
	handedOver  bool
	handingOver bool
	closed      bool
	capture     turnCapture

	// sendMu serializes writes to the provider that serves the session, so the
	// caller's live audio and the replayed turn never interleave out of order.
	sendMu sync.Mutex
}

func (f *providerFailover) Connect(ctx context.Context, cfg LiveConfigFrame) error {
	f.mu.Lock()
	f.cfg = cfg
	f.sessionCtx = ctx
	if f.current == nil {
		f.current = f.primary
	}
	f.mu.Unlock()
	if err := f.primary.Connect(ctx, cfg); err != nil {
		if ctx.Err() != nil {
			return err
		}
		// Nothing was spoken yet, so the session simply starts on the successor
		// instead of failing at upgrade.
		if !f.handoff(ctx, err) {
			return err
		}
		return nil
	}
	return nil
}

func (f *providerFailover) SendAudio(chunk []byte) error {
	f.mu.Lock()
	f.capture.record(chunk)
	if f.handingOver {
		// The successor is connecting; this chunk joins the replay the handover
		// already owns instead of failing or stalling the caller's uplink.
		f.mu.Unlock()
		return nil
	}
	live := f.current
	f.mu.Unlock()

	f.sendMu.Lock()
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
	f.capture.end()
	if f.handingOver {
		f.mu.Unlock()
		return nil
	}
	live := f.current
	f.mu.Unlock()

	f.sendMu.Lock()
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
	f.mu.Lock()
	live := f.current
	f.mu.Unlock()
	f.sendMu.Lock()
	defer f.sendMu.Unlock()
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
	live := f.current
	f.mu.Unlock()
	f.sendMu.Lock()
	defer f.sendMu.Unlock()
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
	if f.handedOver || f.next == nil || f.closed {
		f.mu.Unlock()
		return false
	}
	f.handedOver, f.handingOver = true, true
	cfg := f.adapt(f.cfg)
	next := f.next()
	f.mu.Unlock()
	if next == nil {
		f.mu.Lock()
		f.handingOver = false
		f.mu.Unlock()
		return false
	}

	if err := next.Connect(ctx, cfg); err != nil {
		f.mu.Lock()
		f.handingOver = false
		f.mu.Unlock()
		_ = next.Close()
		slog.Warn("voiceagent: voice provider failover could not connect; the session keeps its failed provider",
			"provider", next.Name(), "err", err)
		return false
	}

	f.mu.Lock()
	if f.closed {
		// The session ended while the successor connected: it is not a provider
		// of this session any more, so it must not stay open.
		f.handingOver = false
		f.mu.Unlock()
		_ = next.Close()
		return false
	}
	previous := f.current
	f.current = next
	f.cfg = cfg
	f.mu.Unlock()

	// Replay the turn on the successor. While handingOver is set every uplink
	// chunk is captured instead of written, so the successor hears the caller's
	// utterance before any later chunk, in the order it was spoken, exactly
	// once. The loop drains what arrived meanwhile, so nothing is dropped.
	replayed := 0
	f.sendMu.Lock()
	for {
		f.mu.Lock()
		chunks := f.capture.drain()
		if len(chunks) == 0 {
			finished := f.capture.finished()
			f.handingOver = false
			f.mu.Unlock()
			if finished {
				_ = next.SendAudioStreamEnd()
			}
			break
		}
		f.mu.Unlock()
		replayed += len(chunks)
		var replayErr error
		for _, chunk := range chunks {
			if replayErr = next.SendAudio(chunk); replayErr != nil {
				break
			}
		}
		if replayErr != nil {
			slog.Warn("voiceagent: voice provider failover replay stopped", "provider", next.Name(), "err", replayErr)
			f.mu.Lock()
			f.handingOver = false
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
		// Close ran while the replay held the write lock and closed the provider
		// it saw then; the successor belongs to a session that already ended.
		_ = next.Close()
		return false
	}

	// Nothing writes to the failed provider any more, and the write lock
	// ordered the swap against every uplink write, so closing it cannot reach a
	// dead handle from the media bridge or the read pump.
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

// handoverInFlight reports whether a handover is connecting its successor now.
func (f *providerFailover) handoverInFlight() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.handingOver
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
// message injector — are not forwarded: the session's tool list is fixed at
// connect, so claiming them here would offer a tool the session never declares.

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

// ── adapter wiring ──────────────────────────────────────────────────────────

// withProviderFailover wraps provider so that a connect or receive failure
// hands the session to FailoverProvider instead of ending it (D-2026-12-09-02:
// a person who speaks is never refused). It wraps only a provider whose
// failures end voice sessions in production and only when the deployment
// registered a failover provider with a factory of its own.
func (a *Adapter) withProviderFailover(provider LiveProviderAdapter, resolved string) LiveProviderAdapter {
	name := normalizeProviderName(a.FailoverProvider)
	if provider == nil || name == "" || !failoverProviderEligible(resolved) {
		return provider
	}
	factory := a.Providers[name]
	if factory == nil {
		return provider
	}
	adapt := func(cfg LiveConfigFrame) LiveConfigFrame { return cfg }
	if adapter, ok := factory.(ProviderConfigAdapter); ok {
		adapt = adapter.AdaptConfig
	} else {
		slog.Warn("voiceagent: failover provider does not adapt the session config; it connects with the failed provider's",
			"provider", name)
	}
	return &providerFailover{
		primary:  provider,
		current:  provider,
		next:     factory.NewProvider,
		adapt:    adapt,
		onSwitch: a.providerSwitched,
	}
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
