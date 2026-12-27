//go:build linux

package voiceagent

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/coder/websocket"
)

// A wake turn acknowledges listening as soon as the candidate is verified and
// the session admitted, while its provider is still connecting (Adapter.Run).
// clientHold is the bounded server-side hold for the frames that arrive in
// that window. The read pump pushes every frame it reads; nothing is dropped
// and nothing is reordered. When the hold is full the read pump waits, so the
// client's remaining frames wait in the transport instead — a device keeps
// them in its own buffer on purpose (firmware net_ws.c). The relayer
// (relayHeldFrames) takes the frames in order and runs the uplink dispatch
// the read pump would have run, once the provider is ready.
//
// maxWakeHoldBytes bounds the audio the hold keeps: the same 30 s the
// cascaded pipeline caps a turn at (Config.MaxTurnMs), 16 kHz mono S16LE.
const maxWakeHoldBytes = 30 * 32_000

type heldClientFrame struct {
	typ  websocket.MessageType
	data []byte
}

type clientHold struct {
	mu     sync.Mutex
	frames []heldClientFrame
	bytes  int
	// wake signals the other side that the queue changed. Capacity one: a
	// missed signal only costs one extra loop check.
	wake chan struct{}
	// readerDone: the read pump stopped, nothing more arrives.
	readerDone bool
	// gone is closed when the client ended the session: its socket broke or it
	// sent stop. A wake check still running then has nobody to answer.
	gone     chan struct{}
	goneOnce sync.Once
}

func newClientHold() *clientHold {
	return &clientHold{wake: make(chan struct{}, 1), gone: make(chan struct{})}
}

func (h *clientHold) markGone() { h.goneOnce.Do(func() { close(h.gone) }) }

// clientGone reports whether the client ended the session.
func (h *clientHold) clientGone() bool {
	select {
	case <-h.gone:
		return true
	default:
		return false
	}
}

func (h *clientHold) signal() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// push appends one frame, waiting while the hold is full. It reports whether
// the caller goes on reading: false when the session context ended, in which
// case the frame is not held — the session is over.
func (h *clientHold) push(ctx context.Context, frame heldClientFrame) bool {
	if frame.typ == websocket.MessageText {
		var env envelope
		if json.Unmarshal(frame.data, &env) == nil && env.Type == MsgStop {
			h.markGone()
		}
	}
	h.mu.Lock()
	for {
		// A single frame larger than the hold passes through: the provider
		// would have received it all the same, and a full hold with an empty
		// queue must never deadlock the read pump.
		if h.bytes+len(frame.data) <= maxWakeHoldBytes || len(h.frames) == 0 {
			h.frames = append(h.frames, frame)
			h.bytes += len(frame.data)
			h.mu.Unlock()
			h.signal()
			return true
		}
		h.mu.Unlock()
		select {
		case <-h.wake:
		case <-ctx.Done():
			return false
		}
		h.mu.Lock()
	}
}

// size reports the frames and bytes held right now.
func (h *clientHold) size() (frames, bytes int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.frames), h.bytes
}

// stopReading marks the end of the read pump: a take on the drained hold
// returns at once instead of waiting.
func (h *clientHold) stopReading() {
	h.mu.Lock()
	h.readerDone = true
	h.mu.Unlock()
	h.markGone()
	h.signal()
}

// take returns the oldest held frame; ok is false when the session context
// ended or the read pump stopped, with the hold drained.
func (h *clientHold) take(ctx context.Context) (heldClientFrame, bool) {
	h.mu.Lock()
	for len(h.frames) == 0 {
		if h.readerDone {
			h.mu.Unlock()
			return heldClientFrame{}, false
		}
		h.mu.Unlock()
		select {
		case <-h.wake:
		case <-ctx.Done():
			return heldClientFrame{}, false
		}
		h.mu.Lock()
	}
	frame := h.frames[0]
	h.frames[0] = heldClientFrame{}
	h.frames = h.frames[1:]
	h.bytes -= len(frame.data)
	h.mu.Unlock()
	h.signal()
	return frame, true
}

// relayHeldFrames runs the session's uplink dispatch for a wake turn once the
// provider is ready. Run starts it after the connect succeeded and the
// verified wake audio was replayed, so every frame the hold carried reaches
// the provider behind the wake audio and in arrival order, exactly as the
// read pump would have delivered it had the provider been ready when the
// frame arrived. From then on the hold stays the session's uplink path, so a
// live frame can never cross the handover. It returns when a dispatched frame
// ended the session (the read pump's own stop and provider-failure exits) or
// when the session context ends.
func (a *Adapter) relayHeldFrames(ctx context.Context, ready <-chan struct{}, done chan<- struct{}) {
	var sender audioSender
	defer sender.close()
	defer func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		return
	}
	for {
		if ctx.Err() != nil {
			return
		}
		frame, ok := a.uplinkHold.take(ctx)
		if !ok {
			return
		}
		if frame.typ == websocket.MessageBinary && a.uplinkHold.clientGone() {
			continue // said before a stop or disconnect that is already here: only the stop itself still counts
		}
		if !a.forwardClientFrame(ctx, &sender, frame.typ, frame.data) {
			return
		}
	}
}
