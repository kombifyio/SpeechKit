package live

import (
	"context"
	"errors"
	"fmt"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/logutil"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	errHostPromptRejected = errors.New("voiceagent: host prompt rejected")
	errStopCloseTimeout   = errors.New("voiceagent: provider close timed out")
)

const (
	// DefaultSpeakingSettleDelay is the existing output-cadence grace for
	// continuous-duplex providers whose protocol has no turn-done event.
	DefaultSpeakingSettleDelay = 900 * time.Millisecond
	// DefaultStopCloseTimeout bounds how long Stop waits for provider.Close.
	// Deepgram/AssemblyAI Close has no timeout of its own; holding the
	// session mutex across an unbounded close wedged every caller, including
	// the server target and SDK hosts that do not wrap Stop themselves.
	DefaultStopCloseTimeout = 3 * time.Second
)

// Session manages a Voice Agent conversation.
type Session struct {
	mu            sync.Mutex
	state         atomic.Value // State
	provider      LiveProvider
	callbacks     Callbacks
	idleTimer     *IdleTimer
	cancelFn      context.CancelFunc
	locale        string
	lastCfg       LiveConfig // Stored for reconnection
	lastIdle      IdleConfig // Stored for reconnection
	workflow      *workflowState
	hostPromptSeq atomic.Uint64
	logger        atomic.Pointer[slog.Logger]

	loopDone chan struct{} // closed when the current receiveLoop exits
	stopDone chan struct{} // non-nil while a Shutdown is in progress
	stopErr  error         // result of the last completed Shutdown

	// Track streaming transcript turns on the single receive-loop goroutine so
	// providers that end a turn with Done/Audio/Interrupted instead of an
	// explicit Finished flag still close the previous turn cleanly.
	inputTranscriptOpen  bool
	outputTranscriptOpen bool
}

// SetLogger routes this session's diagnostics to l. Nil restores the
// slog.Default() fallback. Safe to call at any time.
func (s *Session) SetLogger(l *slog.Logger) { s.logger.Store(l) }

// log returns the session's logger, or the default logger when none is set.
func (s *Session) log() *slog.Logger { return logutil.Resolve(s.logger.Load()) }

// NewSession creates a Voice Agent session with the given provider.
func NewSession(provider LiveProvider, callbacks Callbacks) *Session {
	s := &Session{
		provider:  provider,
		callbacks: callbacks,
	}
	s.state.Store(StateInactive)
	return s
}

// Start activates the Voice Agent session.
func (s *Session) Start(ctx context.Context, cfg LiveConfig, idleCfg IdleConfig) error {
	s.mu.Lock()
	if s.currentState() != StateInactive {
		s.mu.Unlock()
		return fmt.Errorf("voiceagent: session already active (state: %s)", s.currentState())
	}
	s.setState(StateConnecting)
	s.locale = cfg.Locale
	s.inputTranscriptOpen = false
	s.outputTranscriptOpen = false

	sessionCtx, cancel := context.WithCancel(ctx)
	s.cancelFn = cancel
	s.mu.Unlock()

	cfg, workflow := prepareWorkflowStart(cfg)
	if err := s.provider.Connect(sessionCtx, cfg); err != nil {
		s.setState(StateInactive)
		cancel()
		return fmt.Errorf("voiceagent: connect failed: %w", err)
	}

	// Store config for potential reconnection.
	s.mu.Lock()
	s.lastCfg = cfg
	s.lastIdle = idleCfg
	s.workflow = workflow
	s.mu.Unlock()

	// Start idle timer.
	s.mu.Lock()
	s.idleTimer = NewIdleTimer(idleCfg, s)
	s.mu.Unlock()

	// Start receive loop in background.
	loopDone := make(chan struct{})
	s.mu.Lock()
	s.loopDone = loopDone
	s.mu.Unlock()
	go func() {
		defer close(loopDone)
		s.receiveLoop(sessionCtx)
	}()

	s.setState(StateListening)
	s.idleTimer.Reset()

	s.log().Info("voice agent session started",
		"provider", s.provider.Name(),
		"model", cfg.Model,
		"endpoint", providerEndpointForLog(s.provider),
	)
	return nil
}

// LiveEndpointReporter is implemented by providers that can report the
// endpoint they dial. Connect-time observability only — the reported URL must
// never carry credentials; providerEndpointForLog additionally strips any
// query string so tokens passed as query parameters cannot leak into logs.
type LiveEndpointReporter interface {
	EndpointURL() string
}

func providerEndpointForLog(provider LiveProvider) string {
	reporter, ok := provider.(LiveEndpointReporter)
	if !ok {
		return ""
	}
	endpoint := reporter.EndpointURL()
	if idx := strings.IndexByte(endpoint, '?'); idx >= 0 {
		endpoint = endpoint[:idx]
	}
	return endpoint
}

// SendAudio forwards a PCM audio chunk to the real-time model.
func (s *Session) SendAudio(chunk []byte) error {
	if s.currentState() == StateInactive || s.currentState() == StateDeactivating {
		return nil
	}
	// Hold the lock across the Reset call to prevent a TOCTOU race with Stop(),
	// which sets idleTimer to nil under the same lock.
	s.mu.Lock()
	if s.idleTimer != nil {
		s.idleTimer.Reset()
	}
	s.mu.Unlock()
	return s.provider.SendAudio(chunk)
}

// EndAudioStream tells the live provider that the current microphone stream ended.
func (s *Session) EndAudioStream() error {
	if s.currentState() == StateInactive || s.currentState() == StateDeactivating {
		return nil
	}
	if s.provider == nil {
		return nil
	}
	// Mark Processing before the provider hears the end: a fast provider can
	// answer Done from its receive loop before SendAudioStreamEnd returns, and
	// a Processing mark landing after that Done would never be cleared.
	s.setProcessingUnlessSpeaking()
	return s.provider.SendAudioStreamEnd()
}

// SendText injects a user text turn into the live session.
func (s *Session) SendText(text string) error {
	if s.currentState() == StateInactive || s.currentState() == StateDeactivating {
		return nil
	}
	s.mu.Lock()
	if s.idleTimer != nil {
		s.idleTimer.Reset()
	}
	s.mu.Unlock()
	return s.provider.SendText(text)
}

// SendToolResponse forwards the result of a host-side tool invocation to the model.
func (s *Session) SendToolResponse(response ToolResponse) error {
	if s.currentState() == StateInactive || s.currentState() == StateDeactivating {
		return nil
	}
	return s.provider.SendToolResponse(response)
}

// SendAgentProgress delivers a trusted progress line from a long-running
// host-side tool as a host prompt. It is a no-op unless the session is
// listening: a progress line must never interrupt the user speaking or the
// model answering. Returns true when the prompt was accepted and sent.
func (s *Session) SendAgentProgress(text string) (bool, error) {
	if strings.TrimSpace(text) == "" {
		return false, nil
	}
	if s.currentState() != StateListening {
		return false, nil
	}
	if err := s.sendHostPrompt(HostPromptAgentProgress, text); err != nil {
		if errors.Is(err, errHostPromptRejected) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// sendHostPrompt opens a host-observable output generation before sending the
// trusted local prompt. The callback deliberately runs first because some
// provider implementations can produce receive-loop events immediately after
// SendText writes to the connection.
func (s *Session) sendHostPrompt(kind HostPromptKind, prompt string) error {
	id := s.hostPromptSeq.Add(1)
	if s.callbacks.OnHostPrompt != nil {
		if !s.callbacks.OnHostPrompt(HostPromptEvent{ID: id, Kind: kind, Type: HostPromptStarted}) {
			return errHostPromptRejected
		}
	}
	err := s.provider.SendText(prompt)
	if s.callbacks.OnHostPrompt != nil {
		eventType := HostPromptSent
		if err != nil {
			eventType = HostPromptSendFailed
		}
		_ = s.callbacks.OnHostPrompt(HostPromptEvent{ID: id, Kind: kind, Type: eventType})
	}
	return err
}

// AdvanceWorkflowStep moves a configured local workflow to its next step and
// updates the active provider instructions. It returns nil when no workflow is
// active or the workflow has already completed.
func (s *Session) AdvanceWorkflowStep(ctx context.Context, reason string) error {
	next, ok := s.prepareWorkflowAdvance(reason)
	if !ok {
		return nil
	}
	if updater, ok := s.provider.(LiveInstructionUpdater); ok {
		return updater.UpdateInstructions(ctx, next)
	}
	text := RenderHostInstructionUpdate(next)
	if text == "" {
		return nil
	}
	return s.provider.SendText(text)
}

// Stop deactivates the Voice Agent session. It waits at most
// DefaultStopCloseTimeout for provider.Close and for the receive loop to
// exit, so a hung websocket handshake cannot wedge the caller. Do not call
// Stop from inside a Callbacks handler that runs on the receive loop unless
// you accept the bounded wait; use a goroutine there instead.
func (s *Session) Stop() {
	s.StopWithTimeout(DefaultStopCloseTimeout)
}

// StopWithTimeout is Stop with an explicit bound covering provider.Close and
// the receive-loop exit. A zero or negative timeout waits without a deadline
// (tests and operators only).
func (s *Session) StopWithTimeout(timeout time.Duration) {
	ctx := context.Background()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if err := s.Shutdown(ctx); err != nil {
		s.log().Error("voice agent close error", "err", err)
	}
}

// Shutdown deactivates the session and waits until the provider connection is
// closed and the receive loop has exited, or ctx is done. It is idempotent and
// safe for concurrent use: every caller waits for the same teardown. It
// returns the provider close error, joined with ctx.Err() when ctx expired
// first. A session that is not active returns nil immediately.
func (s *Session) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if ch := s.stopDone; ch != nil {
		s.mu.Unlock()
		select {
		case <-ch:
			s.mu.Lock()
			err := s.stopErr
			s.mu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	switch s.currentState() {
	case StateInactive:
		s.mu.Unlock()
		return nil
	case StateDeactivating:
		// Teardown started by the receive loop's error path; it owns close.
		loopDone := s.loopDone
		s.mu.Unlock()
		return waitLoop(ctx, loopDone)
	case StateConnecting, StateListening, StateProcessing, StateSpeaking, StateRecovering:
		// Live states fall through to the shutdown below.
	}
	s.setState(StateDeactivating)
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	if s.cancelFn != nil {
		s.cancelFn()
	}
	provider := s.provider
	loopDone := s.loopDone
	s.workflow = nil
	done := make(chan struct{})
	s.stopDone = done
	s.mu.Unlock()

	var err error
	if provider != nil {
		err = closeProviderBounded(ctx, provider)
	}
	err = errors.Join(err, waitLoop(ctx, loopDone))

	s.mu.Lock()
	s.setState(StateInactive)
	s.stopErr = err
	s.stopDone = nil
	s.mu.Unlock()
	close(done)
	s.log().Info("voice agent session stopped")
	return err
}

func waitLoop(ctx context.Context, loopDone <-chan struct{}) error {
	if loopDone == nil {
		return nil
	}
	select {
	case <-loopDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func closeProviderBounded(ctx context.Context, provider LiveProvider) error {
	if provider == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() {
		done <- provider.Close()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return errors.Join(errStopCloseTimeout, ctx.Err())
	}
}

// CurrentState returns the session's current [State].
func (s *Session) CurrentState() State {
	return s.currentState()
}

// ProviderName returns the [LiveProvider.Name] of the session's provider, or
// "" for a nil session or provider.
func (s *Session) ProviderName() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.provider == nil {
		return ""
	}
	return s.provider.Name()
}

func (s *Session) currentState() State {
	return s.state.Load().(State) //nolint:errcheck // atomic.Value always stores State; type assertion is safe
}

func (s *Session) setState(state State) {
	if s.currentState() == state {
		return
	}
	s.state.Store(state)
	if s.callbacks.OnStateChange != nil {
		s.callbacks.OnStateChange(state)
	}
}

func (s *Session) setProcessingUnlessSpeaking() {
	switch s.currentState() {
	case StateSpeaking, StateDeactivating, StateInactive:
		return
	case StateConnecting, StateListening, StateProcessing, StateRecovering:
		// Active, non-speaking states proceed to the Processing transition below.
	}
	s.setState(StateProcessing)
}

// setListeningIfActive transitions back to Listening unless the session is
// already shutting down. Receive-loop messages (turn completion, barge-in)
// race with Stop(); without this guard a late Done message would briefly
// re-announce "listening" through OnStateChange mid-teardown.
func (s *Session) setListeningIfActive() bool {
	switch s.currentState() {
	case StateDeactivating, StateInactive:
		return false
	case StateConnecting, StateListening, StateProcessing, StateSpeaking, StateRecovering:
		// Active states proceed to the Listening transition below.
	}
	s.setState(StateListening)
	return true
}

func (s *Session) receiveLoop(ctx context.Context) {
	var speakingSettleTimer *time.Timer
	stopSpeakingSettleTimer := func() {
		if speakingSettleTimer != nil {
			speakingSettleTimer.Stop()
			speakingSettleTimer = nil
		}
	}
	scheduleSpeakingSettle := func() {
		stopSpeakingSettleTimer()
		speakingSettleTimer = time.AfterFunc(DefaultSpeakingSettleDelay, func() {
			// Speaking means the audio stopped without a Done. Processing
			// means a text-only turn whose transcript end only armed this
			// timer (see handleLiveMessage). Both fall back to Listening.
			if st := s.currentState(); st != StateSpeaking && st != StateProcessing {
				return
			}
			if duplex, ok := s.provider.(ContinuousDuplexProvider); ok && duplex.ContinuousDuplex() {
				s.log().Debug("voice agent full-duplex turn settled; returning to listening")
			} else {
				s.log().Warn("voice agent turn did not emit completion; returning to listening")
			}
			if s.setListeningIfActive() {
				s.resetIdleTimer()
			}
		})
	}
	defer stopSpeakingSettleTimer()

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		msg, err := s.provider.Receive(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return // Context cancelled, normal shutdown.
			}
			s.log().Error("voice agent receive error", "err", err)
			if s.callbacks.OnError != nil {
				s.callbacks.OnError(err)
			}
			// Hard cleanup: move to inactive so the session can be restarted.
			s.cleanupOnError(ctx)
			return
		}

		if msg == nil {
			if ctx.Err() != nil {
				return
			}
			s.log().Error("voice agent received nil message")
			if s.callbacks.OnError != nil {
				s.callbacks.OnError(fmt.Errorf("voiceagent: received nil message"))
			}
			s.cleanupOnError(ctx)
			return
		}

		if !s.handleLiveMessage(ctx, msg, scheduleSpeakingSettle, stopSpeakingSettleTimer) {
			return
		}
	}
}

func (s *Session) handleLiveMessage(ctx context.Context, msg *LiveMessage, scheduleSpeakingSettle, stopSpeakingSettleTimer func()) bool {
	if msg.TurnError != nil {
		stopSpeakingSettleTimer()
		if s.setListeningIfActive() {
			s.resetIdleTimer()
		}
		if s.callbacks.OnTurnError != nil {
			s.callbacks.OnTurnError(msg.TurnError)
		}
		return true
	}
	if msg.Interrupted {
		s.handleInterruption(stopSpeakingSettleTimer)
	}
	s.handleInputTranscript(ctx, msg)
	s.handleOutputTranscript(msg)
	s.handleText(msg)
	s.handleAudio(msg, scheduleSpeakingSettle)
	s.handleToolEvents(msg)
	if msg.GoAway {
		return s.handleGoAway(ctx)
	}
	if msg.Done {
		s.closeOpenInputTranscript()
		s.closeOpenOutputTranscript()
		stopSpeakingSettleTimer()
		if s.setListeningIfActive() {
			s.resetIdleTimer()
		}
	} else if msg.OutputTranscriptDone && len(msg.Audio) == 0 {
		// A transcript end is NOT a reliable turn end. Deepgram sends the
		// complete assistant text (ConversationText) before the TTS audio
		// chunks have finished streaming, so switching straight to Listening
		// cut off the last words of the answer — observed live on
		// 2026-07-09. Arm the settle timer as a fallback instead: if audio
		// follows, the speaking path takes over and Done/AgentAudioDone ends
		// the turn; if nothing follows (a text-only turn) the timer returns
		// to Listening after DefaultSpeakingSettleDelay.
		scheduleSpeakingSettle()
	}
	return true
}

func (s *Session) handleInterruption(stopSpeakingSettleTimer func()) {
	s.closeOpenInputTranscript()
	s.closeOpenOutputTranscript()
	stopSpeakingSettleTimer()
	s.setListeningIfActive()
	if s.callbacks.OnInterrupted != nil {
		s.callbacks.OnInterrupted()
	}
}

func (s *Session) closeOpenInputTranscript() {
	if !s.inputTranscriptOpen {
		return
	}
	s.inputTranscriptOpen = false
	if s.callbacks.OnInputTranscript != nil {
		s.callbacks.OnInputTranscript("", true)
	}
}

func (s *Session) closeOpenOutputTranscript() {
	if !s.outputTranscriptOpen {
		return
	}
	s.outputTranscriptOpen = false
	if s.callbacks.OnOutputTranscript != nil {
		s.callbacks.OnOutputTranscript("", true)
	}
}

func (s *Session) handleInputTranscript(ctx context.Context, msg *LiveMessage) {
	if msg.InputTranscript == "" && !msg.InputTranscriptDone {
		return
	}
	if msg.InputTranscript != "" {
		s.inputTranscriptOpen = !msg.InputTranscriptDone
	} else if msg.InputTranscriptDone {
		if !s.inputTranscriptOpen {
			return
		}
		s.inputTranscriptOpen = false
	}
	if s.callbacks.OnInputTranscript != nil {
		s.callbacks.OnInputTranscript(msg.InputTranscript, msg.InputTranscriptDone)
	}
	if msg.InputTranscriptDone {
		s.recordWorkflowUserTurn(ctx)
	}
	if msg.InputTranscriptDone && !msg.Done && len(msg.Audio) == 0 && msg.OutputTranscript == "" && msg.Text == "" {
		s.setState(StateProcessing)
	}
}

func (s *Session) handleOutputTranscript(msg *LiveMessage) {
	if msg.OutputTranscript == "" && !msg.OutputTranscriptDone {
		return
	}
	if msg.OutputTranscript != "" {
		s.closeOpenInputTranscript()
		s.outputTranscriptOpen = !msg.OutputTranscriptDone
	} else if msg.OutputTranscriptDone {
		if !s.outputTranscriptOpen {
			return
		}
		s.outputTranscriptOpen = false
	}
	if s.callbacks.OnOutputTranscript != nil {
		s.callbacks.OnOutputTranscript(msg.OutputTranscript, msg.OutputTranscriptDone)
	}
	if len(msg.Audio) == 0 && !msg.OutputTranscriptDone {
		s.setProcessingUnlessSpeaking()
	}
}

func (s *Session) handleText(msg *LiveMessage) {
	if msg.Text == "" {
		return
	}
	if s.callbacks.OnText != nil {
		s.callbacks.OnText(msg.Text)
	}
	if len(msg.Audio) == 0 {
		s.setProcessingUnlessSpeaking()
	}
}

func (s *Session) handleAudio(msg *LiveMessage, scheduleSpeakingSettle func()) {
	if len(msg.Audio) == 0 {
		return
	}
	switch s.currentState() {
	case StateDeactivating, StateInactive:
		return
	case StateConnecting, StateListening, StateProcessing, StateSpeaking, StateRecovering:
		// Audio for any active state proceeds to the Speaking transition below.
	}
	s.setState(StateSpeaking)
	if s.callbacks.OnAudio != nil {
		s.callbacks.OnAudio(msg.Audio)
	}
	scheduleSpeakingSettle()
}

func (s *Session) handleToolEvents(msg *LiveMessage) {
	if len(msg.ToolCalls) > 0 && s.callbacks.OnToolCall != nil {
		for _, call := range msg.ToolCalls {
			s.callbacks.OnToolCall(call)
		}
	}
	if len(msg.ToolCallCancellationIDs) > 0 && s.callbacks.OnToolCallCancellation != nil {
		s.callbacks.OnToolCallCancellation(msg.ToolCallCancellationIDs)
	}
}

func (s *Session) handleGoAway(ctx context.Context) bool {
	reconnector, ok := s.provider.(LiveReconnector)
	if !ok {
		s.log().Warn("voice agent: GoAway received but provider does not support reconnect")
		s.cleanupOnError(ctx)
		return false
	}
	s.log().Info("voice agent: GoAway received, attempting reconnect")
	s.setState(StateRecovering)
	if err := reconnector.Reconnect(ctx); err != nil {
		s.log().Error("voice agent reconnect failed", "err", err)
		if s.callbacks.OnError != nil {
			s.callbacks.OnError(fmt.Errorf("reconnect failed: %w", err))
		}
		s.cleanupOnError(ctx)
		return false
	}
	s.log().Info("voice agent: reconnected successfully")
	s.setState(StateListening)
	return true
}

func (s *Session) resetIdleTimer() {
	// Hold the lock across Reset to prevent a TOCTOU race with Stop().
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idleTimer != nil {
		s.idleTimer.Reset()
	}
}

// cleanupOnError transitions the session to inactive and notifies the caller.
// Called when the receive loop encounters an unrecoverable error.
func (s *Session) cleanupOnError(ctx context.Context) {
	s.mu.Lock()
	switch s.currentState() {
	case StateInactive, StateDeactivating:
		s.mu.Unlock()
		return
	case StateConnecting, StateListening, StateProcessing, StateSpeaking, StateRecovering:
		// Live states fall through to the shutdown below.
	}
	s.setState(StateDeactivating)
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	if s.cancelFn != nil {
		s.cancelFn()
	}
	s.workflow = nil
	provider := s.provider
	s.mu.Unlock()

	if provider != nil {
		closeCtx, cancelClose := context.WithTimeout(context.WithoutCancel(ctx), DefaultStopCloseTimeout)
		defer cancelClose()
		if err := closeProviderBounded(closeCtx, provider); err != nil {
			// The session is already on an error path; we still want the
			// provider close failure visible in logs for diagnosis (leaked
			// WebSocket, stuck HTTP pool, etc.) instead of silently
			// swallowed.
			s.log().Warn("voiceagent: provider close during cleanup returned error", "err", err)
		}
	}

	s.mu.Lock()
	s.setState(StateInactive)
	s.mu.Unlock()
	if s.callbacks.OnSessionEnd != nil {
		s.callbacks.OnSessionEnd()
	}
}
