//go:build linux

package voiceagent

import (
	"context"
	"encoding/json"
	"time"

	"github.com/coder/websocket"
)

const (
	outputPCMBytesPerSecond = 24_000 * 2
	outputPCMFragmentBytes  = outputPCMBytesPerSecond / 10 // 100 ms
	outputPCMLead           = 200 * time.Millisecond
	// maxPendingOutputAhead is how much audio the pump may hold ahead of the
	// playhead before it pauses reading provider events. Keep it tight (400 ms,
	// 2x outputPCMLead) so upstream Interrupted/barge-in frames are never held
	// behind seconds of buffered audio while still smoothing network jitter.
	maxPendingOutputAhead      = 400 * time.Millisecond
	maxPendingOutputAheadBytes = int(maxPendingOutputAhead/time.Millisecond) * outputPCMBytesPerSecond / 1000
	maxPendingOutputBytes      = 4 << 20
	maxPendingControlBytes     = 128 << 10
	maxPendingOutputItems      = 512
)

type queuedProviderOutput struct {
	msg        *LiveMessage
	epoch      uint64
	bytes      int
	controls   int
	offset     int
	started    bool
	hadAudio   bool
	standalone string
}

// Only writePump owns this queue. It retains native batches while the pump
// paces them to the playhead, pulling another provider event only while the
// queue is under maxPendingOutputAheadBytes. A message that fits individually
// but cannot fit beside the queued output waits in one bounded admission slot;
// writePump stops receiving until playback or cancellation makes room for it.
type providerOutputQueue struct {
	items               []*queuedProviderOutput
	waiting             *queuedProviderOutput
	bytes               int
	controls            int
	head                time.Time
	receivedReplyActive bool
}

// unplayedBytes is the audio the client has not been sent yet: the write pump
// pulls no further provider event while it holds the playback lead.
func (q *providerOutputQueue) unplayedBytes() int {
	unplayed := q.bytes
	if len(q.items) > 0 {
		// The head item's bytes count whole; only its already-relayed prefix
		// has reached the client.
		unplayed -= q.items[0].offset
	}
	return unplayed
}

// enqueue is called only when no earlier message is waiting for capacity.
func (q *providerOutputQueue) enqueue(msg *LiveMessage, epoch uint64) bool {
	retained := len(msg.InputTranscript) + len(msg.OutputTranscript) +
		len(msg.InputSpeakerLabel) + len(msg.InputPersonID) + len(msg.InputDisplayName) +
		len(msg.ErrorCode) + len(msg.ErrorMessage) + len(msg.EventType)
	for _, event := range msg.EventTypes {
		retained += len(event)
	}
	metadata, ok := encodedMetadataLen(msg.ProviderMetadata)
	if !ok {
		return false
	}
	calls, ok := encodedToolCallsLen(msg.ToolCalls)
	if !ok {
		return false
	}
	retained += metadata + calls
	if len(msg.Audio) > maxPendingOutputBytes || retained > maxPendingControlBytes {
		return false
	}
	owned := *msg
	// Cascaded chunks can be slices of a whole synthesized answer. Own only
	// this bounded message, including while it waits for queue capacity.
	owned.Audio = append([]byte(nil), msg.Audio...)
	owned.EventTypes = inferServerEventTypes(msg)
	q.waiting = &queuedProviderOutput{
		msg: &owned, epoch: epoch, bytes: len(msg.Audio), controls: retained,
		hadAudio: len(msg.Audio) > 0, standalone: standaloneEventType(msg),
	}
	q.admitWaiting()
	return true
}

// encodedMetadataLen is len(json.Marshal(metadata)); ok is false when it does
// not marshal. Audio messages mostly carry no metadata, so the nil ("null") and
// empty ("{}") maps are sized without marshaling.
func encodedMetadataLen(metadata map[string]any) (int, bool) {
	switch {
	case metadata == nil:
		return len("null"), true
	case len(metadata) == 0:
		return len("{}"), true
	}
	encoded, err := json.Marshal(metadata)
	return len(encoded), err == nil
}

// encodedToolCallsLen is len(json.Marshal(calls)); ok is false when it does
// not marshal. The nil ("null") and empty ("[]") slices are sized without
// marshaling.
func encodedToolCallsLen(calls []ToolCall) (int, bool) {
	switch {
	case calls == nil:
		return len("null"), true
	case len(calls) == 0:
		return len("[]"), true
	}
	encoded, err := json.Marshal(calls)
	return len(encoded), err == nil
}

func (q *providerOutputQueue) admitWaiting() {
	item := q.waiting
	if item == nil || len(q.items) >= maxPendingOutputItems || item.bytes > maxPendingOutputBytes-q.bytes || item.controls > maxPendingControlBytes-q.controls {
		return
	}
	q.items = append(q.items, item)
	q.bytes += item.bytes
	q.controls += item.controls
	q.waiting = nil
}

func (q *providerOutputQueue) pop() {
	q.bytes -= q.items[0].bytes
	q.controls -= q.items[0].controls
	q.items[0] = nil
	q.items = q.items[1:]
}

func (q *providerOutputQueue) muteThrough(epoch uint64) {
	if q.waiting != nil && q.waiting.epoch <= epoch {
		q.waiting.msg.Audio = nil
		q.waiting.bytes = 0
	}
	for _, item := range q.items {
		if item.epoch > epoch {
			continue
		}
		released := len(item.msg.Audio)
		item.msg.Audio = nil
		item.offset = 0
		item.bytes -= released
		q.bytes -= released
	}
	q.head = time.Time{}
}

func (q *providerOutputQueue) discardThrough(epoch uint64) {
	if q.waiting != nil && q.waiting.epoch <= epoch {
		q.waiting = nil
	}
	for len(q.items) > 0 && q.items[0].epoch <= epoch {
		q.pop()
	}
	q.head = time.Time{}
}

// The existing write fence protects cancellation epochs too. A queued
// fragment can never cross an interruption acknowledgement on the wire.
func (a *Adapter) writeOutputAudio(ctx context.Context, data []byte, epoch uint64) (sent, alive bool) {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	if a.closed.get() || a.terminal || ctx.Err() != nil {
		return false, false
	}
	if epoch <= a.mutedThrough {
		return false, true
	}
	writeCtx, cancel := context.WithTimeout(ctx, transportWriteTimeout)
	defer cancel()
	if err := a.connWrite(writeCtx, websocket.MessageBinary, data); err != nil {
		return false, false
	}
	a.noteReplyAudio()
	if a.continuousDuplex {
		a.replyActivityAt = time.Now()
	}
	return true, true
}

// Relay one fragment without waiting for the whole answer. Provider controls
// can therefore preempt the next fragment in the existing write pump.
func (a *Adapter) relayQueuedOutput(ctx context.Context, q *providerOutputQueue) bool {
	item := q.items[0]
	if !item.started {
		a.writeMu.Lock()
		if item.hadAudio || item.msg.OutputTranscript != "" {
			a.outputEpoch = item.epoch
			a.replyActive.set(true)
		}
		item.started = true
		a.writeMu.Unlock()
	}
	if len(item.msg.Audio) > item.offset {
		if bridge := a.activeMediaBridge(); bridge != nil {
			// The SDK enqueues PCM locally and paces it on its own goroutine.
			// Fence the enqueue with ClearQueue so an interrupted fragment
			// cannot slip back into the queue after the acknowledgement.
			a.writeMu.Lock()
			if a.mediaBridgeDone.Load() {
				a.writeMu.Unlock()
				return true // the next pump iteration uses the WebSocket
			}
			if item.epoch <= a.mutedThrough {
				a.writeMu.Unlock()
				q.muteThrough(item.epoch)
				return true
			}
			err := bridge.SendAudio(item.msg.Audio)
			a.writeMu.Unlock()
			if err != nil {
				a.sendProviderError(ctx, "audio_downstream_failed", err, true)
				return false
			}
			// A successful LiveKit send is observed reply audio exactly like
			// a WebSocket send (audio-only turns must not look text-failed).
			a.noteReplyAudio()
			item.offset = len(item.msg.Audio)
			return true
		}
		end := min(item.offset+outputPCMFragmentBytes, len(item.msg.Audio))
		sent, alive := a.writeOutputAudio(ctx, item.msg.Audio[item.offset:end], item.epoch)
		if !alive {
			return false
		}
		if sent {
			a.idle.Reset()
			now := time.Now()
			// The playhead advances by the audio's own duration, so a wake that
			// came late catches up instead of slowing the answer below the
			// device's pace. Only a debt past the lead the pump keeps for the
			// device (a dry gap between pieces, or a stalled pump) starts the
			// clock again from now, which bounds the catch-up burst.
			if q.head.IsZero() || q.head.Before(now.Add(-outputPCMLead)) {
				q.head = now
			}
			q.head = q.head.Add(time.Duration(end-item.offset) * time.Second / outputPCMBytesPerSecond)
			item.offset = end
		} else {
			q.muteThrough(item.epoch)
		}
		return true
	}
	a.forwardProviderOutput(ctx, item.msg, item.standalone)
	q.pop()
	return true
}
