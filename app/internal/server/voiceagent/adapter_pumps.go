//go:build linux

package voiceagent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/cascaded"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
)

func (a *Adapter) readPump(ctx context.Context, done chan<- struct{}) {
	var sender audioSender
	defer sender.close()
	defer func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}()

	for {
		// Canceling coder/websocket's Read context closes the socket immediately.
		// Keep transport reads alive until Run has written the terminal frame;
		// the session context still gates every admitted upstream operation.
		a.live.handling.Store(false)
		typ, data, err := a.Conn.Read(context.WithoutCancel(ctx))
		if err != nil {
			if ctx.Err() == nil {
				a.dialog.clientClosed.Store(true)
			}
			return
		}
		if ctx.Err() != nil {
			return
		}
		// While this frame is handled no pong can be read (heartbeat).
		a.live.handling.Store(true)
		a.live.touch()
		a.idle.Reset()
		switch typ {
		case websocket.MessageBinary:
			if a.audioTransport() == MediaTransportLiveKit {
				a.sendError(ctx, "audio_transport_mismatch", "binary audio frames are disabled when media_transport=livekit")
				continue
			}
			a.uplink.audio(len(data))
		}
		if !a.dispatchClientFrame(ctx, &sender, typ, data) {
			return
		}
	}
}

// dispatchClientFrame sends one read client frame on its way to the provider.
// A wake turn's frames join the provider hold instead (wake_uplink.go): the
// listening acknowledgement is already out while the provider connects, and
// the hold relayer feeds every frame to the provider in arrival order once it
// is ready. Without a hold the provider is connected and the frame is
// dispatched directly. It reports whether the caller goes on reading.
func (a *Adapter) dispatchClientFrame(ctx context.Context, sender *audioSender, typ websocket.MessageType, data []byte) bool {
	if a.uplinkHold != nil {
		return a.uplinkHold.push(ctx, heldClientFrame{typ: typ, data: data})
	}
	return a.forwardClientFrame(ctx, sender, typ, data)
}

// forwardClientFrame is the uplink dispatch the read pump has always run: one
// read client frame on its way to the provider. It reports whether the caller
// goes on (false: the frame ended the session, or a provider send failed
// fatally).
func (a *Adapter) forwardClientFrame(ctx context.Context, sender *audioSender, typ websocket.MessageType, data []byte) bool {
	switch typ {
	case websocket.MessageBinary:
		// A stuck provider leg must end the session with
		// audio_upstream_failed instead of blocking this pump silently.
		if err := sender.send(ctx, a.Provider, data, false); err != nil {
			if ctx.Err() == nil {
				a.sendProviderError(ctx, "audio_upstream_failed", err, true)
			}
			return false
		}
	case websocket.MessageText:
		var env envelope
		if err := json.Unmarshal(data, &env); err != nil {
			a.sendError(ctx, "invalid_frame", err.Error())
			return true
		}
		if a.mediaOnly() {
			switch env.Type {
			case MsgToolResponse, MsgAdvanceStep, MsgConversationMode:
				return true
			}
		}
		switch env.Type {
		case MsgAudioEnd:
			// A WebSocket marker can overtake microphone packets still in
			// the RTC jitter buffer. With automatic detection the decoder's
			// writer closes the stream in media order. Keep explicit manual
			// commits for push-to-talk.
			if a.audioTransport() == MediaTransportLiveKit && a.bridgeAutomatic {
				return true
			}
			a.uplink.turnBoundary()
			if err := sender.send(ctx, a.Provider, nil, true); err != nil {
				if ctx.Err() == nil {
					a.sendProviderError(ctx, "audio_upstream_failed", err, true)
				}
				return false
			}
		case MsgText:
			var tx TextFrame
			if err := json.Unmarshal(data, &tx); err == nil {
				if err := a.Provider.SendText(tx.Text); err != nil {
					a.sendProviderError(ctx, "text_upstream_failed", err, true)
					return false
				}
			}
		case MsgToolResponse:
			var tr ToolResponseFrame
			if err := json.Unmarshal(data, &tr); err != nil {
				a.sendError(ctx, "invalid_frame", err.Error())
				return true
			}
			responder, ok := a.Provider.(LiveToolResponder)
			if !ok {
				a.sendError(ctx, "tool_response_unsupported", "provider does not accept tool responses")
				return true
			}
			if err := responder.SendToolResponse(tr); err != nil {
				a.sendProviderError(ctx, "tool_response_failed", err, false)
			}
		case MsgCancel:
			a.logClientControl("cancel")
			a.handleCancel(ctx)
		case MsgPing:
			a.sendJSON(ctx, PongFrame{Type: MsgPong})
		case MsgStop:
			a.logClientControl("stop")
			a.dialog.clientClosed.Store(true)
			a.sendJSON(ctx, SessionEndFrame{
				Type:             MsgSessionEnd,
				EventFrameFields: a.eventFrameFields(nil, EventSessionEnd),
				Reason:           "client",
			})
			return false
		case MsgAdvanceStep:
			var advance AdvanceStepFrame
			if err := json.Unmarshal(data, &advance); err != nil {
				a.sendError(ctx, "invalid_frame", err.Error())
				return true
			}
			if advance.Reason == "" {
				advance.Reason = "client"
			}
			if err := a.advanceWorkflowStep(ctx, advance); err != nil {
				slog.Warn("voiceagent: advance_step failed", "err", err)
				a.sendError(ctx, "advance_step_failed", err.Error())
			}
		case MsgConversationMode:
			var request ConversationModeFrame
			if err := json.Unmarshal(data, &request); err != nil {
				a.sendError(ctx, "invalid_frame", "Invalid conversation mode request.")
				return true
			}
			a.requestConversationMode(ctx, request)
		default:
			// Unknown frames are tolerated (forward-compat); we log
			// and ignore so a newer client doesn't break older servers.
			slog.Debug("voiceagent: unknown client frame", "type", env.Type)
		}
	}
	return true
}

// logClientControl records a client cancel or stop with the reply state it
// met, so a session that ends without an answer shows whether the device cut
// or left a reply that was already playing. reply_audio_ms is how long ago
// the first reply audio went out (-1 before any).
func (a *Adapter) logClientControl(frame string) {
	sessionID := ""
	if a.Session != nil {
		sessionID = a.Session.ID
	}
	replyAudioMs := int64(-1)
	if first := a.dialog.firstAudioAtMs.Load(); first > 0 {
		replyAudioMs = time.Now().UnixMilli() - first
	}
	slog.Info("voiceagent: client "+frame, "session_id", sessionID, "reply_active", a.replyActive.get(),
		"reply_audio_ms", replyAudioMs, "turns", a.dialog.turns.Load(), "user_turns", a.dialog.userTurns.Load())
}

// handleCancel implements the client `cancel` frame (see MsgCancel):
// idempotently stop relaying the CURRENT agent reply's downlink audio, ask
// the provider to abort generation where its protocol supports it, and always
// ack with an `interrupted` event frame so client playback state converges.
// When generation is done, discard any audio still queued for playout
// without arming suppression for the next reply.
func (a *Adapter) handleCancel(ctx context.Context) {
	// One atomic fence: settle, read replyActive, arm suppression and
	// advance the mute epoch all under writeMu — never unlock/relock between
	// them, or a reply starting in the gap could be muted (or an interrupted
	// one escape) by the epoch split.
	a.writeMu.Lock()
	a.settleDuplexReplyLocked(time.Now())
	active := a.replyActive.get()
	// Record the deliberate interruption on the tracker BEFORE releasing
	// writeMu: a concurrent Done on the output pump must never finish the
	// turn as completed ahead of this cancellation. A tap-to-interrupt
	// while a reply is playing is deliberate; an idle cancel is only an ack.
	a.dialog.turnRecords.noteInterruption(active)
	if active {
		a.suppressDownlink.set(true)
		a.mutedThrough = max(a.mutedThrough, a.outputEpoch)
	}
	a.clearPlayoutLocked()
	fields := a.eventFrameFields(nil, EventInterrupted)
	fields.ProviderMetadata = map[string]any{"reason": "client_cancel"}
	a.writeJSONLocked(ctx, InterruptedFrame{
		Type:             MsgInterrupted,
		EventFrameFields: fields,
	})
	a.writeMu.Unlock()
	pending := false
	if response, ok := a.Provider.(LivePendingResponse); ok {
		pending = response.ResponsePending()
	}
	if active || pending {
		if canceller, ok := a.Provider.(LiveResponseCanceller); ok {
			if err := canceller.CancelResponse(); err != nil {
				slog.Warn("voiceagent: provider response cancel failed; suppressing downlink until turn end",
					"session_id", a.Session.ID)
			}
		}
	}
}

// A provider Done retires replyActive even when the LiveKit track still
// has unplayed audio. Flush the local queue under the same write fence.
func (a *Adapter) clearPlayoutLocked() {
	if bridge := a.activeMediaBridge(); bridge != nil {
		bridge.ClearQueue()
	}
}

// handleVoiceStop interrupts an active or imminent reply when the caller speaks
// a confirmed short stop command ("Stopp", "Stop", "Abbrechen", "Halt", "Aufhören").
func (a *Adapter) handleVoiceStop(ctx context.Context, pending *providerOutputQueue) {
	now := time.Now()
	emitFrame := a.lastVoiceStopAt.IsZero() || now.Sub(a.lastVoiceStopAt) > 500*time.Millisecond
	a.lastVoiceStopAt = now
	a.writeMu.Lock()
	a.settleDuplexReplyLocked(now)
	active := a.replyActive.get() || pending.receivedReplyActive
	a.dialog.turnRecords.noteInterruption(active)
	if pending.receivedReplyActive {
		muteEpoch := a.receiveEpoch
		pending.muteThrough(muteEpoch)
		a.mutedThrough = max(a.mutedThrough, muteEpoch)
		a.suppressDownlink.set(true)
	} else if a.replyActive.get() {
		// Previous reply already received Done (receiveEpoch advanced), so mute
		// only the still-playing outputEpoch tail — never the next epoch.
		muteEpoch := a.outputEpoch
		pending.muteThrough(muteEpoch)
		a.mutedThrough = max(a.mutedThrough, muteEpoch)
		a.suppressDownlink.set(true)
	}
	a.clearPlayoutLocked()
	a.voiceStopMuteUntil = now.Add(3 * time.Second)
	if emitFrame {
		fields := a.eventFrameFields(nil, EventInterrupted)
		fields.ProviderMetadata = map[string]any{"reason": "voice_stop"}
		a.writeJSONLocked(ctx, InterruptedFrame{
			Type:             MsgInterrupted,
			EventFrameFields: fields,
		})
	}
	a.writeMu.Unlock()
	if canceller, ok := a.Provider.(LiveResponseCanceller); ok {
		if err := canceller.CancelResponse(); err != nil {
			slog.Warn("voiceagent: provider cancel on voice stop failed; suppressing downlink",
				"session_id", a.logSessionID())
		}
	}
	a.heardEnd = dialogEndsTalk
	a.closeEndedTalk(ctx)
}

type providerReceiveResult struct {
	msg *LiveMessage
	err error
}

// Receive has one owner. The existing Adapter interprets every provider event;
// this capacity-one handoff only separates network reads from PCM scheduling.
func (a *Adapter) providerReadPump(ctx context.Context, results chan<- providerReceiveResult) {
	for {
		if ctx.Err() != nil {
			return
		}
		msg, err := a.Provider.Receive(ctx)
		select {
		case results <- providerReceiveResult{msg: msg, err: err}:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

func (a *Adapter) writePump(ctx context.Context, done chan<- struct{}, results <-chan providerReceiveResult) {
	var pending providerOutputQueue
	defer func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}()
	for {
		if ctx.Err() != nil {
			return
		}
		a.writeMu.Lock()
		muted := a.mutedThrough
		a.writeMu.Unlock()
		if (len(pending.items) > 0 && pending.items[0].epoch <= muted && len(pending.items[0].msg.Audio) > 0) ||
			(pending.waiting != nil && pending.waiting.epoch <= muted && len(pending.waiting.msg.Audio) > 0) {
			pending.muteThrough(muted)
		}
		pending.admitWaiting()
		// Pace the provider instead of the queue: once the playhead has all the
		// audio it needs, no further provider event is read, so a provider that
		// synthesizes a long answer faster than a device plays it is held at
		// the playhead. Its blocking Receive is the only backpressure its
		// contract offers, and a held reader is still woken for control as soon
		// as playback needs the next fragment.
		ahead := pending.waiting != nil || pending.unplayedBytes() >= maxPendingOutputAheadBytes
		if !ahead {
			// Prioritize an already-received control over another PCM fragment.
			select {
			case result := <-results:
				if !a.admitProviderOutput(ctx, result, &pending) {
					return
				}
				continue
			default:
			}
		}
		var tick <-chan time.Time
		var timer *time.Timer
		// A held admission keeps the capacity-one handoff blocked. Continue
		// draining output with the normal pacing and bounded transport writes;
		// cancellation mutes both queued and waiting audio on the next wake.
		// No extra goroutine or growing overflow buffer is needed.
		var incoming <-chan providerReceiveResult
		if !ahead {
			incoming = results
		}
		if len(pending.items) > 0 {
			item := pending.items[0]
			// A zero playhead is immediately writable. time.Until(zero)
			// saturates at MinInt64; subtracting the lead would wrap positive.
			var wait time.Duration
			if !pending.head.IsZero() {
				wait = time.Until(pending.head) - outputPCMLead
			}
			if len(item.msg.Audio) <= item.offset || wait <= 0 || a.activeMediaBridge() != nil {
				if !a.relayQueuedOutput(ctx, &pending) {
					return
				}
				continue
			}
			// Client cancel uses the independent write fence; provider results wake
			// this select immediately instead of waiting for an audio deadline.
			timer = time.NewTimer(min(wait, 20*time.Millisecond))
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case result := <-incoming:
			if timer != nil {
				timer.Stop()
			}
			if !a.admitProviderOutput(ctx, result, &pending) {
				return
			}
		case <-tick:
		}
	}
}

func (a *Adapter) admitProviderOutput(ctx context.Context, result providerReceiveResult, pending *providerOutputQueue) bool {
	msg := result.msg
	if result.err != nil {
		if ctx.Err() == nil {
			if errors.Is(result.err, io.EOF) {
				// The provider closed its leg (its own idle limit): an end, not a failure.
				a.dialog.providerEnded.Store(true)
			}
			a.sendProviderError(ctx, "provider_receive_failed", result.err, true)
		}
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	if msg == nil {
		return true
	}
	a.idle.Reset()
	if providerConcludesInput(msg) {
		a.uplink.turnBoundary()
	}
	if msg.InputTranscript != "" || msg.InputTranscriptDone {
		if !msg.InputTranscriptDone {
			if msg.InputTranscript != "" {
				a.inputDraft.WriteString(msg.InputTranscript)
			}
		} else {
			fullInput := strings.TrimSpace(msg.InputTranscript)
			// An authoritative final can correct or withdraw an earlier
			// draft. Only fragment-based providers need it reassembled.
			if draft := strings.TrimSpace(a.inputDraft.String()); draft != "" &&
				(a.Provider == nil || !fullCallerFinal(normalizeProviderName(a.Provider.Name()))) {
				if fullInput == "" {
					fullInput = draft
				} else if !strings.Contains(strings.ToLower(fullInput), strings.ToLower(draft)) {
					fullInput = strings.TrimSpace(draft + " " + fullInput)
				}
			}
			a.inputDraft.Reset()
			if fullInput != "" {
				if a.normalizeTranscript != nil {
					if normalized := strings.TrimSpace(a.normalizeTranscript(fullInput)); normalized != "" {
						fullInput = normalized
						msg.InputTranscript = normalized
					}
				}
				if a.isStopCommand(fullInput) {
					a.handleVoiceStop(ctx, pending)
				} else {
					a.writeMu.Lock()
					a.voiceStopMuteUntil = time.Time{}
					a.writeMu.Unlock()
				}
			}
		}
	} else if msg.Interrupted {
		a.inputDraft.Reset()
	}
	stopSilenced := false
	a.writeMu.Lock()
	if !msg.Interrupted && (len(msg.Audio) > 0 || msg.OutputTranscript != "") {
		if !a.voiceStopMuteUntil.IsZero() && time.Now().Before(a.voiceStopMuteUntil) {
			stopSilenced = true
		} else {
			pending.receivedReplyActive = true
			if a.settleDuplexReplyLocked(time.Now()) {
				pending.head = time.Time{}
			}
			if a.continuousDuplex {
				a.replyActivityAt = time.Now()
			}
			if a.front != nil {
				a.front.replySeen.Store(true)
			}
			if !a.replyActive.get() {
				// Cancellation also applies before the first admitted fragment is
				// audible; scheduling must not turn a queued reply into an idle ack.
				a.replyActive.set(true)
				a.outputEpoch = a.receiveEpoch
				// A route_switch went out before this reply started: the device
				// continues elsewhere, so this reply is muted as it starts.
				if a.front != nil && a.front.muteNextUntilMs.Swap(0) > time.Now().UnixMilli() {
					a.mutedThrough = max(a.mutedThrough, a.receiveEpoch)
				}
			}
		}
	}
	epoch := a.receiveEpoch
	interruptEpoch := epoch
	if !pending.receivedReplyActive && interruptEpoch > 0 {
		// Speech-start while idle must not mute the next provider reply. A
		// previously received Done may still have an older paced tail to flush.
		interruptEpoch--
	}
	if msg.Done || msg.ErrorCode != "" {
		pending.receivedReplyActive = false
		a.receiveEpoch++
	}
	a.writeMu.Unlock()
	if msg.ErrorCode != "" {
		// A failed reply has no queued tool effects or stale Done left to
		// execute after the error has already been delivered.
		pending.discardThrough(epoch)
		a.writeMu.Lock()
		a.mutedThrough = max(a.mutedThrough, epoch)
		a.clearPlayoutLocked()
		a.replyActive.set(false)
		a.suppressDownlink.set(false)
		a.writeMu.Unlock()
		code := cascaded.SafeFailureCode(msg.ErrorCode)
		a.noteProviderFailure(code)
		fatal := cascaded.IsTerminalFailure(code) || (a.Session != nil && a.Session.AnonymousGuide && code == "quota_exhausted")
		a.sendErrorWithFatal(ctx, code, cascaded.FailureMessage(code), fatal)
		if fatal {
			if code == "auth_expired" {
				a.sendSessionEnd(ctx, "authorization_expired")
			}
			return false
		}
		return true
	}
	if msg.GoAway {
		a.sendSessionEnd(ctx, "go_away")
		return false
	}
	if msg.Interrupted {
		pending.muteThrough(interruptEpoch)
		a.writeMu.Lock()
		a.mutedThrough = max(a.mutedThrough, interruptEpoch)
		a.clearPlayoutLocked()
		if a.replyActive.get() {
			a.suppressDownlink.set(true)
		}
		a.writeJSONLocked(ctx, InterruptedFrame{Type: MsgInterrupted, EventFrameFields: a.eventFrameFields(msg, EventInterrupted)})
		a.writeMu.Unlock()
		interrupted := *msg
		interrupted.Audio = nil
		msg = &interrupted
	}
	if stopSilenced {
		if len(msg.Audio) > 0 {
			suppressed := *msg
			suppressed.Audio = nil
			msg = &suppressed
		}
		if canceller, ok := a.Provider.(LiveResponseCanceller); ok && !msg.Done {
			_ = canceller.CancelResponse()
		}
	}
	if len(msg.Audio)%2 != 0 || len(msg.Audio) > maxPendingOutputBytes {
		a.sendFatalError(ctx, "audio_downstream_failed", "The voice provider returned invalid audio.")
		return false
	}
	if !pending.enqueue(msg, epoch) {
		// Only an individually invalid or oversized message is fatal. Queue
		// pressure holds admission while the write pump makes room.
		a.sendFatalError(ctx, "audio_downstream_failed", "The voice provider returned invalid or oversized output.")
		return false
	}
	return true
}

// Nonterminal fields follow their audio, including the real ordered Done.
// Interrupted/error/GoAway are interpreted immediately at receipt instead.
// Delivery ordering: reply text is prepared (buffered) before the frames go
// out, but noteText/logDialogTurn/finish are recorded ONLY AFTER the
// transcript (and any standalone) write actually succeeds — a failed write
// never produces a completed text reply.
func (a *Adapter) forwardProviderOutput(ctx context.Context, msg *LiveMessage, standalone string) {
	if msg.Interrupted && a.heardReply {
		// The person speaks into the reply to their last turn: that turn is
		// answered, and what they say now decides whether they are done.
		a.nextHeardTurn()
	}
	prepared := a.prepareReply(msg)
	if msg.Done && !msg.Interrupted && !msg.NotUnderstood {
		a.closeEndedTalk(ctx)
	}
	writesOK := true
	if msg.InputTranscript != "" || msg.InputTranscriptDone {
		eventType := EventInputPartial
		if msg.InputTranscriptDone {
			eventType = EventInputFinal
		}
		if a.sendJSON(ctx, TranscriptFrame{
			Type:              MsgInputTranscript,
			EventFrameFields:  a.eventFrameFields(msg, eventType),
			Text:              msg.InputTranscript,
			Done:              msg.InputTranscriptDone,
			SpeakerLabel:      msg.InputSpeakerLabel,
			PersonID:          msg.InputPersonID,
			DisplayName:       msg.InputDisplayName,
			SpeakerConfidence: msg.InputSpeakerConfidence,
		}) && msg.InputTranscriptDone {
			a.noteUserFinal(msg.TurnID)
			a.recordUserTurn(ctx)
			if msg.InputTranscript != "" {
				a.noteDialogEnd(msg.InputTranscript)
				a.routeByTranscript(ctx, msg.InputTranscript)
			}
		}
	}
	if msg.Interrupted || msg.OutputTranscript != "" || len(msg.Audio) > 0 {
		a.heardReply = true
	}
	if msg.OutputTranscript != "" || msg.OutputTranscriptDone {
		fields := a.eventFrameFields(msg, EventOutputText)
		fields.ExpectsReply = prepared.expects
		if !a.sendJSON(ctx, TranscriptFrame{
			Type:             MsgOutputTranscript,
			EventFrameFields: fields,
			Text:             msg.OutputTranscript,
			Done:             msg.OutputTranscriptDone,
		}) {
			writesOK = false
		}
	}
	for _, call := range msg.ToolCalls {
		if a.mediaOnly() {
			break
		}
		a.dialog.turnRecords.noteTaskID(call.ID)
		if _, claimed := a.serverTools[call.Name]; claimed {
			// Server-executed tool: the client still receives the
			// tool_call frame for UI transparency (tagged
			// execution=server) but must not answer it — the adapter
			// runs it asynchronously (server_tools.go).
			a.dispatchServerToolCall(ctx, msg, call)
			continue
		}
		a.sendJSON(ctx, ToolCallFrame{
			Type:             MsgToolCall,
			EventFrameFields: a.eventFrameFields(msg, EventToolCall),
			ID:               call.ID,
			Name:             call.Name,
			Args:             call.Args,
		})
	}
	if msg.Done {
		a.writeMu.Lock()
		a.replyActive.set(false)
		a.suppressDownlink.set(false)
		a.writeMu.Unlock()
	}
	if standalone != "" {
		fields := a.eventFrameFields(msg, standalone)
		fields.ExpectsReply = prepared.expects
		if !a.sendJSON(ctx, EventFrame{Type: MsgEvent, EventFrameFields: fields}) {
			writesOK = false
		}
	}
	if msg.Done || msg.OutputTranscriptDone {
		// The agent said it looks into something and still does. Clients end a conversation nobody goes on with, so
		// they are told that an answer follows.
		if worker, ok := a.Provider.(interface{ working() bool }); ok && worker.working() {
			a.sendJSON(ctx, StateFrame{
				Type:             MsgState,
				EventFrameFields: a.eventFrameFields(nil, ""),
				State:            string(live.StateProcessing),
			})
		}
	}
	if writesOK {
		a.commitReply(msg, prepared)
	} else if msg.Done {
		// Failed write: no text delivery and no finish are recorded; drop
		// the buffered reply so it cannot leak into the next turn.
		a.replyText.Reset()
		a.nextHeardTurn()
	}
}

type preparedReply struct {
	expects      *bool
	rule         string
	fragmentText int
	// fragment is this message's trimmed reply text. It is appended to the
	// reply buffer ONLY in commitReply, after the transcript write
	// succeeds: a failed non-terminal write must not leak its fragment
	// into the buffer (and thus into the next turn's text or decision).
	fragment string
	done     bool
}

// prepareReply snapshots this message's reply fragment WITHOUT buffering it
// and, on the ending message, computes the follow-up decision over the
// buffered-plus-current text — recording NO delivery telemetry yet (that
// is commitReply, after the write). The buffer itself is appended to only
// once the write succeeds, so a failed write drops the fragment cleanly.
func (a *Adapter) prepareReply(msg *LiveMessage) preparedReply {
	a.dialog.turnRecords.bind(a.logSessionID())
	if msg.Interrupted {
		a.replyText.Reset()
		a.dialog.interrupted.Add(1)
		a.dialog.turnRecords.noteInterruption(a.replyActive.get() || a.dialog.turnRecords.replyStarted())
	}
	out := preparedReply{done: msg.Done}
	if text := strings.TrimSpace(msg.OutputTranscript); text != "" {
		out.fragment = text
		out.fragmentText = len(text)
	}
	if !msg.Done {
		return out
	}
	buffered := a.replyText.String()
	composed := buffered
	if out.fragment != "" {
		if composed != "" {
			composed += " "
		}
		composed += out.fragment
	}
	if composed == "" {
		return out
	}
	expects, rule := replyFollowUpDecision(composed)
	if msg.NotUnderstood {
		expects, rule = true, followUpRuleNotUnderstood
	} else if expects {
		if over, why := a.endsDialog(); over {
			expects, rule = false, why
		}
	}
	out.expects = &expects
	out.rule = rule
	return out
}

// commitReply records text delivery and, on Done, finishes the turn. It runs
// only after the transcript write succeeded; the fragment joins the reply
// buffer here, never earlier.
func (a *Adapter) commitReply(msg *LiveMessage, prepared preparedReply) {
	// A delayed Done for a reply that an interruption (or a newer final)
	// already superseded must not finish the successor turn that is
	// current now, nor retire its pending final: consume it as stale
	// before its fragment or finish can touch the successor.
	if msg.Done && a.dialog.turnRecords.consumeStaleDone(msg.TurnID) {
		return
	}
	if prepared.fragmentText > 0 {
		if a.replyText.Len() > 0 {
			a.replyText.WriteByte(' ')
		}
		a.replyText.WriteString(prepared.fragment)
		a.dialog.turnRecords.noteText(prepared.fragmentText)
	}
	if !msg.Done {
		return
	}
	defer a.replyText.Reset()
	a.nextHeardTurn()
	if !msg.NotUnderstood {
		a.rounds++
	}
	audio := a.dialog.turnRecords.replyStartedAudio()
	completion := a.dialog.turnRecords.completionEligible()
	if a.replyText.Len() == 0 {
		a.logDialogTurn(nil, followUpRuleNoText, 0, audio)
		completed := a.dialog.turnRecords.finish(completion)
		a.retireAnsweredNativeFinal(completed)
		return
	}
	a.logDialogTurn(prepared.expects, prepared.rule, a.replyText.Len(), audio)
	completed := a.dialog.turnRecords.finish(completion)
	a.retireAnsweredNativeFinal(completed)
}

// retireAnsweredNativeFinal drops the completed turn's unmatched pending
// final on the native provider once a direct response has concluded it, so a
// later delegation can never bind to the completed turn. Only that turn's
// entry is removed: a newer turn's pending final (bound on the read pump
// while this reply awaited delivery) stays intact.
func (a *Adapter) retireAnsweredNativeFinal(completedTurnID string) {
	if native, ok := a.Provider.(*registeredNativeProvider); ok {
		native.retireAnsweredPendingFinal(completedTurnID)
	}
}
