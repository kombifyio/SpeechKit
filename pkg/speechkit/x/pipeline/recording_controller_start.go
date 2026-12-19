package pipeline

import (
	"fmt"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit"
)

// deadCaptureBackstopFloor is the minimum no-frames-at-all duration
// before the audio-anchored idle watcher force-stops a session. High
// enough that load-induced delivery stalls (sub-second to a few
// seconds) can never trigger it; a genuinely dead capture device still
// terminates the session.
const deadCaptureBackstopFloor = 30 * time.Second

// latchedIdleWatchInterval is the poll interval of a latched hold: the person
// waits for its text, so its end is noticed sooner than the default poll.
const latchedIdleWatchInterval = 200 * time.Millisecond

// Start begins a new session: it installs the PCM handler feeding the
// collector built by the segmenter factory (and, with opts.ProviderStream, the
// provider-native dictation stream), opens the recorder, and arms the silence
// watcher when opts.IdleTimeout and opts.OnIdleTimeoutCallback are set and
// the collector reports idle time. A stream that fails to start is logged and
// the session falls back to full capture. It reports "recording" (and
// opts.Label) to the observer on success and returns the recorder's error,
// leaving the controller idle, when the device fails to open; a nil
// controller returns an error.
func (c *RecordingController) Start(opts speechkit.RecordingStartOptions) error {
	if c == nil {
		return fmt.Errorf("speechkit: recording controller not configured")
	}

	var (
		collector speechkit.SegmentCollector
		sessionID uint64
	)

	c.mu.Lock()
	if c.recording || c.stopping {
		c.mu.Unlock()
		return fmt.Errorf("speechkit: recording is already active")
	}
	c.recording = true
	if c.streamSegments {
		opts.StreamSegments = true
	}
	c.current = opts
	c.collector = nil
	c.sessionID++
	c.watcherGen++
	sessionID = c.sessionID
	c.streamQueue.reset(sessionID)
	c.capturedPCMBytes = 0
	c.pendingStreamPCM = nil
	c.chunks.discard()
	c.chunks = nil
	if opts.ChunkAhead && c.chunkTranscriber != nil && !opts.StreamSegments {
		c.chunks = newChunkAhead(c.chunkTranscriber, opts.Language, c.onLog)
	}
	chunks := c.chunks

	if c.segmenterFactory != nil {
		collector = c.segmenterFactory()
		c.collector = collector
	}
	c.mu.Unlock()

	// Install the PCM handler before opening the microphone and before the
	// provider handshake. A live stream that is still dialing must not
	// delay capture: the hotkey loop dispatches Start synchronously, and a
	// hung websocket used to swallow the matching KeyUp so later presses
	// did nothing.
	if collector != nil || opts.ProviderStream || chunks != nil {
		handlePCM := func(pcm []byte) {
			c.pcmMu.Lock()
			c.mu.Lock()
			if c.sessionID != sessionID || !c.recording {
				c.mu.Unlock()
				c.pcmMu.Unlock()
				return
			}
			c.capturedPCMBytes += len(pcm)
			activeCollector := c.collector
			current := c.current
			nativeStream := c.nativeStream
			if current.ProviderStream && nativeStream == nil {
				c.pendingStreamPCM = append(c.pendingStreamPCM, pcm...)
			}
			c.mu.Unlock()
			if nativeStream != nil {
				nativeStream.enqueuePCM(pcm, c)
			}
			chunks.feed(pcm)
			c.pcmMu.Unlock()
			if activeCollector == nil {
				return
			}
			if err := activeCollector.FeedPCM(pcm); err != nil {
				c.onLog(fmt.Sprintf("Dictation processor fallback: %v", err), "warn")
				c.mu.Lock()
				if c.sessionID == sessionID {
					c.collector = nil
				}
				c.mu.Unlock()
				return
			}
			if current.StreamSegments && !current.ProviderStream {
				c.drainAndSubmitReadySegments(sessionID, current, activeCollector)
			}
		}
		if pooled, ok := c.recorder.(PooledPCMRecorder); ok {
			// Pool-aware path: neither enqueuePCM nor FeedPCM retains
			// the frame (both copy), so the buffer can be released as
			// soon as the handler returns.
			c.recorder.SetPCMHandler(nil)
			pooled.SetPooledPCMHandler(func(buf []byte, release func()) {
				defer release()
				handlePCM(buf)
			})
		} else {
			c.recorder.SetPCMHandler(handlePCM)
		}
	} else {
		c.clearPCMHandlers()
	}

	recorderStartAt := c.clockNow()
	if err := c.recorder.Start(); err != nil {
		c.mu.Lock()
		nativeStream := c.nativeStream
		if c.sessionID == sessionID {
			c.recording = false
			c.collector = nil
			c.startedAt = time.Time{}
			c.nativeStream = nil
			c.pendingStreamPCM = nil
			c.chunks.discard()
			c.chunks = nil
		}
		c.mu.Unlock()
		if nativeStream != nil {
			c.stopNativeDictationStream(nativeStream, true)
		}
		c.clearPCMHandlers()
		c.onLog(fmt.Sprintf("Capture error: %v", err), "error")
		c.onState("idle", "")
		return err
	}
	startedAt := c.clockNow()
	if openDur := startedAt.Sub(recorderStartAt); openDur > 300*time.Millisecond {
		// Audio spoken before the device opened is lost — make a slow open
		// visible so late-start regressions (e.g. device re-enumeration on
		// the hot path) show up in the log instead of as missing words.
		c.onLog(fmt.Sprintf("Capture device open took %dms — start of speech may be clipped", openDur.Milliseconds()), "warn")
	}
	c.mu.Lock()
	if c.sessionID == sessionID {
		c.startedAt = startedAt
	}
	c.mu.Unlock()

	c.onState("recording", c.recordingMessage)
	if opts.Label != "" {
		c.onLog(opts.Label, "info")
	}

	if opts.ProviderStream {
		nativeStream, err := c.startNativeDictationStream(sessionID, opts)
		if err != nil {
			c.mu.Lock()
			if c.sessionID == sessionID {
				c.current.ProviderStream = false
				c.pendingStreamPCM = nil
			}
			c.mu.Unlock()
			c.onLog(fmt.Sprintf("Provider-stream dictation unavailable; falling back to full capture: %v", err), "warn")
		} else {
			adopted := false
			c.pcmMu.Lock()
			c.mu.Lock()
			if c.sessionID == sessionID && c.recording && !c.stopping {
				opts.StreamSegments = false
				c.current.StreamSegments = false
				c.nativeStream = nativeStream
				adopted = true
			}
			pending := c.pendingStreamPCM
			if c.sessionID == sessionID {
				c.pendingStreamPCM = nil
			}
			c.mu.Unlock()
			if adopted {
				nativeStream.enqueuePCM(pending, c)
			}
			c.pcmMu.Unlock()
			if adopted {
				c.onLog("Provider-stream dictation started", "info")
			} else {
				nativeStream.cancel()
				_ = nativeStream.stream.Close()
			}
		}
	}

	// Arm the silence-based auto-stop watcher when both pieces are
	// present: the host provided a timeout + callback AND the collector
	// can report idle time. Wake-word/hold-to-talk paths leave the
	// timeout at zero and skip the watcher entirely.
	if opts.IdleTimeout > 0 && opts.OnIdleTimeoutCallback != nil {
		c.mu.Lock()
		if c.sessionID == sessionID && c.recording && !c.stopping && !c.holdLatched {
			cb := opts.OnIdleTimeoutCallback
			c.replaceIdleWatcherLocked(sessionID, collector, idleLimits{silence: opts.IdleTimeout}, func(uint64, uint64) { cb() })
		}
		c.mu.Unlock()
	}
	if opts.MaxDuration > 0 && opts.OnMaxDurationCallback != nil {
		c.startMaxDurationTimer(sessionID, opts.MaxDuration, opts.OnMaxDurationCallback)
	}

	return nil
}

// ArmIdleTimeout arms or replaces the active recording's silence auto-stop
// watcher with a guarded callback that receives (sessionID, watcherGen) for
// StopIfWatcher. Using ArmIdleTimeout instead of RecordingStartOptions's
// unguarded callback guarantees a superseded watcher can never stop a later
// take or a reattached hold.
func (c *RecordingController) ArmIdleTimeout(timeout time.Duration, onTimeout func(sessionID, watcherGen uint64)) bool {
	if c == nil || timeout <= 0 || onTimeout == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.recording || c.stopping || c.collector == nil || c.holdLatched {
		return false
	}
	return c.replaceIdleWatcherLocked(c.sessionID, c.collector, idleLimits{silence: timeout}, onTimeout)
}

// LatchHold keeps a hold-to-talk take running after a key-up the keyboard
// made up: a wireless keyboard that wakes from sleep reports every held key as
// released about 0.9 s into the hold, and never reports the keys again while
// the person keeps holding them. The key-up is therefore no evidence that the
// person stopped, so the take ends on what they do instead: silence after
// speech, or leadIn when they have not started speaking yet. The host ends it
// earlier when the chord returns (ReattachHold) and lets go, or when any other
// key shows that the hand has left the chord (HoldLatched). The session's
// MaxDuration still applies. onRelease receives the identity StopIfWatcher
// checks, so it can only stop this take.
//
// It returns false when nothing is recording or the take is already latched.
// A collector that cannot observe silence latches without a silence watcher.
func (c *RecordingController) LatchHold(silence, leadIn time.Duration, onRelease func(sessionID, watcherGen uint64)) bool {
	if c == nil || silence <= 0 || onRelease == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.recording || c.stopping || c.holdLatched {
		return false
	}
	c.holdLatched = true
	c.replaceIdleWatcherLocked(c.sessionID, c.collector, idleLimits{silence: silence, leadIn: max(silence, leadIn), interval: latchedIdleWatchInterval}, onRelease)
	return true
}

// HoldLatched reports whether the active take outlived a made-up key-up and
// still waits for its real end (LatchHold).
func (c *RecordingController) HoldLatched() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.recording && !c.stopping && c.holdLatched
}

// ReattachHold returns a latched take to its key when the chord is pressed
// again, restoring the hold's regular idle backstop.
func (c *RecordingController) ReattachHold(timeout time.Duration, onTimeout func(sessionID, watcherGen uint64)) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.recording || c.stopping || !c.holdLatched {
		return false
	}
	c.holdLatched = false
	c.replaceIdleWatcherLocked(c.sessionID, c.collector, idleLimits{silence: timeout}, onTimeout)
	return true
}

func (c *RecordingController) clearIdleWatcherLocked() {
	c.watcherGen++
	if c.idleWatcherCh != nil {
		close(c.idleWatcherCh)
		c.idleWatcherCh = nil
	}
}

func (c *RecordingController) clearStopWatchersLocked() {
	c.clearIdleWatcherLocked()
	c.holdLatched = false
	c.stopMaxDurationTimerLocked()
}

// idleLimits is how long an idle watcher lets a take stay silent.
type idleLimits struct {
	// silence ends the take once it has been silent this long.
	silence time.Duration
	// leadIn, when set, applies instead of silence until the watcher has seen
	// speech: a person who pauses before the first word is not finished.
	leadIn time.Duration
	// interval overrides the controller's poll interval when shorter.
	interval time.Duration
}

// at returns the limit that applies now.
func (l idleLimits) at(spoken bool) time.Duration {
	if l.leadIn > 0 && !spoken {
		return l.leadIn
	}
	return l.silence
}

// replaceIdleWatcherLocked replaces the active silence watcher while holding c.mu.
func (c *RecordingController) replaceIdleWatcherLocked(sessionID uint64, collector speechkit.SegmentCollector, limits idleLimits, callback func(sessionID, watcherGen uint64)) bool {
	c.clearIdleWatcherLocked()
	if collector == nil || limits.silence <= 0 || callback == nil {
		return false
	}
	gen := c.watcherGen
	interval := c.idleWatchInterval
	if interval <= 0 {
		interval = defaultIdleWatchInterval
	}
	if limits.interval > 0 && limits.interval < interval {
		interval = limits.interval
	}
	switch observer := collector.(type) {
	case speechkit.AudioIdleObserver:
		done := make(chan struct{})
		c.idleWatcherCh = done
		c.spawnAudioIdleWatcher(done, sessionID, gen, observer, limits, interval, callback)
		return true
	case speechkit.IdleObserver:
		done := make(chan struct{})
		c.idleWatcherCh = done
		c.spawnIdleWatcher(done, sessionID, gen, observer, limits, interval, callback)
		return true
	default:
		return false
	}
}

// startMaxDurationTimer arms the hard recording-length cap for one session.
// The callback fires at most once, and only while that same session is
// still recording and not already stopping; Stop disarms the timer.
//
// Start arms the timer after it released c.mu, so a fast Stop and a new
// Start can run in between. The session id is the generation: a timer is
// installed only while its own session is still the current, recording one,
// so an older Start can never disarm or replace a newer session's cap.
func (c *RecordingController) startMaxDurationTimer(sessionID uint64, limit time.Duration, callback func()) {
	timer := time.AfterFunc(limit, func() {
		c.mu.Lock()
		active := c.sessionID == sessionID && c.recording && !c.stopping
		c.mu.Unlock()
		if !active {
			return
		}
		c.onLog(fmt.Sprintf("Maximum recording length reached (%.0fs) — stopping.", limit.Seconds()), "warning")
		callback()
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionID != sessionID || !c.recording || c.stopping {
		timer.Stop()
		return
	}
	c.stopMaxDurationTimerLocked()
	c.maxDurationTimer = timer
}

// stopMaxDurationTimerLocked disarms the current session's length cap. The
// caller holds c.mu.
func (c *RecordingController) stopMaxDurationTimerLocked() {
	if c.maxDurationTimer != nil {
		c.maxDurationTimer.Stop()
		c.maxDurationTimer = nil
	}
}

// spawnIdleWatcher runs a goroutine that polls observer.IdleSince() every
// interval and fires callback once the gap to time.Now exceeds the limit. The
// watcher exits when done is closed or when it has already fired.
func (c *RecordingController) spawnIdleWatcher(done chan struct{}, sessionID, gen uint64, observer speechkit.IdleObserver, limits idleLimits, interval time.Duration, callback func(sessionID, watcherGen uint64)) {
	spoken := observer.IdleSince().IsZero()
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				c.mu.Lock()
				stillActive := c.sessionID == sessionID && c.recording && !c.stopping && c.watcherGen == gen && c.idleWatcherCh == done
				c.mu.Unlock()
				if !stillActive {
					return
				}
				idleSince := observer.IdleSince()
				if idleSince.IsZero() {
					spoken = true
					continue
				}
				limit := limits.at(spoken)
				if c.clockNow().Sub(idleSince) < limit {
					continue
				}
				c.mu.Lock()
				if c.sessionID != sessionID || !c.recording || c.stopping || c.watcherGen != gen || c.idleWatcherCh != done {
					c.mu.Unlock()
					return
				}
				c.idleWatcherCh = nil
				c.mu.Unlock()
				c.onLog(fmt.Sprintf("Silence timeout reached (%.1fs) — auto-stopping dictate.", limit.Seconds()), "info")
				callback(sessionID, gen)
				return
			}
		}
	}()
}

// spawnAudioIdleWatcher is the audio-anchored variant of spawnIdleWatcher:
// it polls observer.IdleAudio() and fires callback once the *processed
// audio* has been silent for the limit. Because silence only accumulates
// while frames actually flow, a CPU-starvation delivery stall freezes the
// countdown instead of auto-stopping mid-dictation. A dead-capture
// backstop still terminates the session when no frames arrive at all for
// max(silence limit, deadCaptureBackstopFloor).
func (c *RecordingController) spawnAudioIdleWatcher(done chan struct{}, sessionID, gen uint64, observer speechkit.AudioIdleObserver, limits idleLimits, interval time.Duration, callback func(sessionID, watcherGen uint64)) {
	backstop := limits.silence
	if backstop < deadCaptureBackstopFloor {
		backstop = deadCaptureBackstopFloor
	}
	watcherStart := c.clockNow()
	// Speech is seen as the silence counter at zero, or falling between two
	// polls when a short utterance fits in between. Before the first frame the
	// counter is zero as well: nothing was said yet.
	lastSilence, firstFrame := observer.IdleAudio()
	spoken := lastSilence == 0 && !firstFrame.IsZero()

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				c.mu.Lock()
				stillActive := c.sessionID == sessionID && c.recording && !c.stopping && c.watcherGen == gen && c.idleWatcherCh == done
				c.mu.Unlock()
				if !stillActive {
					return
				}
				now := c.clockNow()
				silence, lastFrame := observer.IdleAudio()
				spoken = spoken || (!lastFrame.IsZero() && (silence == 0 || silence < lastSilence))
				lastSilence = silence
				limit := limits.at(spoken)
				fire := false
				reason := ""
				level := "info"
				switch {
				case silence >= limit:
					reason = fmt.Sprintf("Silence timeout reached (%.1fs audio silence, limit %.1fs) — auto-stopping dictate.", silence.Seconds(), limit.Seconds())
					fire = true
				case lastFrame.IsZero() && now.Sub(watcherStart) >= backstop:
					// Capture never delivered a single frame — dead device.
					reason = fmt.Sprintf("Capture stalled — no audio frames since session start (%.0fs); stopping dictate.", backstop.Seconds())
					level = "warning"
					fire = true
				case !lastFrame.IsZero() && now.Sub(lastFrame) >= backstop:
					reason = fmt.Sprintf("Capture stalled — no audio frames for %.0fs; stopping dictate.", now.Sub(lastFrame).Seconds())
					level = "warning"
					fire = true
				}
				if !fire {
					continue
				}
				c.mu.Lock()
				if c.sessionID != sessionID || !c.recording || c.stopping || c.watcherGen != gen || c.idleWatcherCh != done {
					c.mu.Unlock()
					return
				}
				c.idleWatcherCh = nil
				c.mu.Unlock()
				c.onLog(reason, level)
				callback(sessionID, gen)
				return
			}
		}
	}()
}
