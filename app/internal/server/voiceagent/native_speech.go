//go:build linux

package voiceagent

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/cascaded"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
)

// Only provider events identify speech. Completed OpenAI transcriptions
// can arrive out of order. Neither a superseded item nor a replay can
// replace the words that authorize the current operation.
func (p *registeredNativeProvider) filterCallerItem(message *LiveMessage) {
	if message.Interrupted {
		p.heardItemID, _ = message.ProviderMetadata["item_id"].(string)
	}
	if !message.InputTranscriptDone && message.InputTranscript == "" {
		return
	}
	id, _ := message.ProviderMetadata["item_id"].(string)
	if id == "" {
		return
	}
	if p.heardItemID != "" && p.heardItemID != id {
		message.InputTranscript, message.InputTranscriptDone = "", false
		return
	}
	if message.InputTranscriptDone {
		// Keep the most recent speech-start ID through its reply. A final
		// for the interrupted item can arrive even after this one.
		p.delegMu.Lock()
		_, replay := p.delegByItem[id]
		p.delegMu.Unlock()
		if replay {
			message.InputTranscript, message.InputTranscriptDone = "", false
		}
	}
}

// A tool can arrive before the first transcript event, so
// wake all its waiters on a meaningful change. Audio frames don't allocate.
func (p *registeredNativeProvider) signalHeardLocked() {
	if p.heardChanged != nil {
		close(p.heardChanged)
		p.heardChanged = nil
	}
}

func (p *registeredNativeProvider) resetHeardLocked() {
	p.heard, p.heardTurnID = "", ""
	p.heardDone, p.heardTaken = false, false
	p.heardEpoch++
	p.speechWork = nil
	p.signalHeardLocked()
}

func fullCallerFinal(provider string) bool {
	return provider == "openai" || provider == "assemblyai" || provider == "deepgram"
}

func (p *registeredNativeProvider) captureHeardLocked(message *LiveMessage) {
	if message.InputTranscript == "" && !message.InputTranscriptDone {
		return
	}
	// Until the provider starts a new turn, delayed fragments after a
	// quiet-period take still belong to the same execution. They cannot
	// open a second slot, even if the vendor delegates a second time.
	if p.heardTaken && !p.heardDone && p.speechWork != nil {
		return
	}
	// A complete item supersedes the last, even if both say "yes".
	if p.heardDone || p.heardTaken {
		p.resetHeardLocked()
	}
	switch {
	case fullCallerFinal(p.provider):
		// The final contains the entire corrected text. Deltas remain
		// visible to clients, but never authorize a tool.
		if !message.InputTranscriptDone {
			return
		}
		p.heard = message.InputTranscript
	case message.InputTranscript != "":
		if full, ok := message.ProviderMetadata["transcript"].(string); ok {
			p.heard = full
		} else {
			// A delta can also complete a word.
			p.heard += message.InputTranscript
		}
		p.heardAt = time.Now()
	}
	// Gemini's adapter can synthesize an empty final on a function call.
	// The caller may still be correcting a word when that call arrives.
	toolBoundary := p.provider == "gemini" && len(message.ToolCalls) != 0 && message.InputTranscript == ""
	p.heardDone = message.InputTranscriptDone && !toolBoundary
	p.signalHeardLocked()
}

// takeHeard waits for this utterance only. A timeout is never evidence
// that a partial transcript is safe to act on. Only delta-only transports
// need a quiet interval in place of a provider end marker.
func (p *registeredNativeProvider) takeHeard(ctx context.Context, epoch uint64, work *nativeSpeechWork) string {
	deadline := time.Now().Add(nativeHeardWait)
	for {
		p.heardMu.Lock()
		if ctx.Err() != nil || p.heardEpoch != epoch || p.heardTaken || p.speechWork != work {
			p.heardMu.Unlock()
			return ""
		}
		now, wake := time.Now(), deadline
		ready := p.heardDone
		if !ready && p.heard != "" && (p.provider == "gpt-live" || p.provider == "xai" || p.provider == "gemini") {
			quiet := p.heardAt.Add(nativeHeardQuiet)
			ready = !now.Before(quiet)
			if quiet.Before(wake) {
				wake = quiet
			}
		}
		if ready {
			heard := p.heard
			p.heardTaken = true
			p.signalHeardLocked()
			p.heardMu.Unlock()
			return p.normalizeCallerText(heard)
		}
		if !now.Before(deadline) {
			p.heardMu.Unlock()
			return ""
		}
		if p.heardChanged == nil {
			p.heardChanged = make(chan struct{})
		}
		changed := p.heardChanged
		p.heardMu.Unlock()

		timer := time.NewTimer(time.Until(wake))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ""
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Native utilities and Companion delegation each interpret the entire
// host-observed utterance. They share one execution, including a possible
// fallback. Independent reads (e.g. wiki tools) do not use this slot.
type nativeSpeechWork struct {
	name        string
	done        chan struct{}
	result      map[string]any
	failure     string
	interrupted bool
}

type nativeSpeechCall struct {
	p      *registeredNativeProvider
	call   ToolCall
	ctx    context.Context
	cancel context.CancelFunc
	epoch  uint64
	work   *nativeSpeechWork
	owner  bool
}

func (p *registeredNativeProvider) speechPendingLocked() bool {
	if p.speechWork == nil {
		return false
	}
	select {
	case <-p.speechWork.done:
		return false
	default:
		return true
	}
}

// Reserve before launching the goroutine. An immediate barge-in or tool
// cancellation must find it even if the worker has not been scheduled yet.
func (p *registeredNativeProvider) speechCall(call ToolCall, epoch uint64) nativeSpeechCall {
	p.heardMu.Lock()
	defer p.heardMu.Unlock()
	if call.ID != "" {
		// A replayed call ID must not take the next person's words or
		// overwrite the first worker's cancellation handle.
		if _, seen := p.speechCallIDs[call.ID]; seen {
			return nativeSpeechCall{}
		}
		if p.speechCallIDs == nil {
			p.speechCallIDs = make(map[string]struct{})
		}
		p.speechCallIDs[call.ID] = struct{}{}
	}
	ctx, cancel := context.WithCancel(p.ctx)
	p.registerDelegationCancel(call.ID, cancel)
	c := nativeSpeechCall{p: p, call: call, ctx: ctx, cancel: cancel, epoch: epoch, work: p.speechWork}
	if epoch != p.heardEpoch {
		cancel()
		return c
	}
	if c.work == nil {
		c.work = &nativeSpeechWork{name: call.Name, done: make(chan struct{})}
		c.owner = true
		p.speechWork = c.work
	}
	return c
}

func (c nativeSpeechCall) run() {
	p := c.p
	if p == nil {
		return
	}
	defer c.cancel()
	defer p.unregisterDelegationCancel(c.call.ID)
	if c.ctx.Err() != nil && !c.owner {
		c.send(&nativeSpeechWork{interrupted: true})
		return
	}
	if c.owner {
		observed := c.take()
		if observed != "" && c.call.Name == nativeBackgroundTool {
			// A running task outlives the spoken turn. The acknowledgement
			// and delivery are both owned by the background path.
			close(c.work.done)
			c.startBackgroundTask(observed)
			return
		}
		if observed != "" {
			c.execute(observed)
		}
		close(c.work.done)
	} else {
		// A second standalone delegation may not replay a consumed utterance.
		if c.work.name == nativeBackgroundTool || c.call.Name == nativeBackgroundTool ||
			(!utilityTool(c.work.name) && !utilityTool(c.call.Name)) ||
			(utilityTool(c.work.name) && utilityTool(c.call.Name) && c.call.Name != c.work.name) {
			c.send(&nativeSpeechWork{failure: "caller_speech_not_captured"})
			return
		}
		select {
		case <-c.work.done:
		case <-c.ctx.Done():
			c.send(&nativeSpeechWork{interrupted: true})
			return
		}
	}
	c.send(c.work)
}

func utilityTool(name string) bool {
	return name == nativeVoiceHomeTool || name == nativeVoiceMediaTool || name == nativeVoiceTimerTool
}

func (c nativeSpeechCall) take() string {
	p, work := c.p, c.work
	observed := p.takeHeard(c.ctx, c.epoch, work)
	if observed == "" {
		// No speech was consumed on a timeout. Let a later real tool
		// claim the next transcript without inheriting this failure.
		p.heardMu.Lock()
		if p.speechWork == work && !p.heardTaken {
			p.speechWork = nil
		}
		p.heardMu.Unlock()
		work.interrupted = c.ctx.Err() != nil
		work.failure = "caller_speech_not_captured"
	}
	return observed
}

func (c nativeSpeechCall) execute(observed string) {
	p, work := c.p, c.work
	p.mu.Lock()
	cfg, home, callback, turns, closed := p.binding, p.homeDirect, p.callback, p.turns, p.closed
	p.mu.Unlock()
	if closed || c.ctx.Err() != nil {
		work.interrupted = true
		return
	}
	if utilityTool(c.call.Name) {
		work.result = runNativeUtility(c.ctx, cfg, home, c.call, observed)
		if work.result != nil {
			return
		}
	}
	// A model may choose ask_companion even for "kitchen light on".
	// Only the same signed native home endpoint may handle it, without
	// entering an agent turn or delaying an unrelated request. Keep
	// receipt-tracked turns and Assist's own clarification flow intact.
	if c.call.Name == nativeCompanionTool && home != nil && cfg.TurnReceiptStart == nil && !p.mode &&
		!home.oneShot() && !isUtteranceMutationBlocked(observed) {
		if result := runVoiceHomeTool(c.ctx, home, cfg.Locale, observed, true); result != nil {
			if text, ok := result["confirmation"].(string); ok {
				result["result"] = text
			}
			work.result = result
			return
		}
	}
	if callback == nil || turns == nil || c.ctx.Err() != nil {
		work.failure = "agent_turn_failed"
		return
	}
	p.bindDelegatedTurn(turns, observed, c.call.ID)
	answer, err := callback.Answer(c.ctx, observed)
	switch {
	case errors.Is(err, context.Canceled) || c.ctx.Err() != nil:
		work.interrupted = true
	case err != nil:
		work.failure = "agent_turn_failed"
		var coded cascaded.CodedError
		if errors.As(err, &coded) {
			work.failure = cascaded.SafeFailureCode(coded.Code())
		}
	case strings.TrimSpace(answer) == "":
		work.failure = "agent_turn_failed"
	case utilityTool(c.call.Name):
		work.result = map[string]any{"ok": true, "escalated": "companion", "result": answer}
	default:
		work.result = map[string]any{"result": answer}
	}
}

// A canceled follower never speaks the owner's result. The host supplies
// the only permitted sentence for failures.
func (c nativeSpeechCall) send(work *nativeSpeechWork) {
	p := c.p
	p.mu.Lock()
	closed, locale := p.closed, p.binding.Locale
	p.mu.Unlock()
	responder, ok := p.LiveProviderAdapter.(LiveToolResponder)
	if closed || p.ctx.Err() != nil || !ok {
		return
	}
	frame := ToolResponseFrame{ID: c.call.ID, Name: c.call.Name, Response: work.result}
	if !c.owner {
		// Fulfil every distinct tool ID without requesting another spoken reply.
		frame.Scheduling = string(live.ToolResponseSchedulingSilent)
	} else if p.provider == "gemini" {
		frame.Scheduling = string(live.ToolResponseSchedulingWhenIdle)
	}
	switch {
	case work.interrupted || c.ctx.Err() != nil:
		frame.Response = map[string]any{"result": nativeInterruptedResult}
		if p.provider != "gemini" {
			frame.Scheduling = string(live.ToolResponseSchedulingSilent)
		} else {
			frame.Scheduling = ""
		}
	case work.failure != "":
		line := nativeFailureLine(locale, work.failure)
		frame.Response = map[string]any{"error": work.failure, "result": line}
		frame.FollowUpInstructions = "Say exactly this sentence and nothing else: " + line
	case work.result["confirmation"] != nil:
		if text, ok := work.result["confirmation"].(string); ok {
			frame.FollowUpInstructions = "Say exactly this sentence and nothing else: " + text
		}
	case work.result["error"] != nil:
		// A refusal ends the request. Do not let the model try another
		// utility or retry the same words through ask_companion.
		line := nativeFailureLine(locale, "agent_turn_failed")
		frame.FollowUpInstructions = "Say exactly this sentence and nothing else: " + line
	}
	_ = responder.SendToolResponse(frame)
}
