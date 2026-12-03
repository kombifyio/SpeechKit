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
	c.wakeDropLatched = false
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
		if c.sessionID == sessionID && c.recording && !c.stopping {
			cb := opts.OnIdleTimeoutCallback
			c.replaceIdleWatcherLocked(sessionID, collector, opts.IdleTimeout, 0, func(uint64, uint64) { cb() }, false)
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
	if !c.recording || c.stopping || c.collector == nil {
		return false
	}
	return c.replaceIdleWatcherLocked(c.sessionID, c.collector, timeout, 0, onTimeout, false)
}

// LatchWakeDrop switches an active hold-to-talk recording into silence-ended
// recovery when the keyboard drops all chord keys early after waking from
// sleep. It replaces the long stuck-key safety timeout with timeout (measured
// from now so pre-drop pauses do not trip immediately), caps the recovery
// duration to maxRecovery (when > 0) so ambient noise cannot hold the
// microphone open until the full recording cap, and returns true when an
// active session with a silence observer adopted it. Callers pass the
// callback's (sessionID, watcherGen) to StopIfWatcher so a superseded watcher
// can never stop a reattached hold or later take.
func (c *RecordingController) LatchWakeDrop(timeout, maxRecovery time.Duration, onTimeout func(sessionID, watcherGen uint64)) bool {
	if c == nil || timeout <= 0 || onTimeout == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.recording || c.stopping || c.collector == nil {
		return false
	}
	if !c.replaceIdleWatcherLocked(c.sessionID, c.collector, timeout, maxRecovery, onTimeout, true) {
		return false
	}
	c.wakeDropLatched = true
	return true
}

// ReattachHold cancels wake-drop recovery on the active recording and restores
// the normal hold-to-talk safety timeout when the user presses the hotkey
// again while the take is still open. Returns false when no recording is
// currently latched in wake-drop recovery.
func (c *RecordingController) ReattachHold(timeout time.Duration, onTimeout func(sessionID, watcherGen uint64)) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.recording || c.stopping || !c.wakeDropLatched {
		return false
	}
	c.wakeDropLatched = false
	c.watcherGen++
	if c.idleWatcherCh != nil {
		close(c.idleWatcherCh)
		c.idleWatcherCh = nil
	}
	if timeout > 0 && onTimeout != nil && c.collector != nil {
		c.replaceIdleWatcherLocked(c.sessionID, c.collector, timeout, 0, onTimeout, false)
	}
	return true
}

// replaceIdleWatcherLocked tears down any active idle watcher and arms a new
// one for sessionID while holding c.mu. When rebaseSilence is true, silence
// accumulated before this call does not count against timeout until speech
// occurs or timeout of fresh silence elapses. When maxDuration > 0, the
// watcher also bounds total elapsed time in this watcher state.
func (c *RecordingController) replaceIdleWatcherLocked(sessionID uint64, collector speechkit.SegmentCollector, timeout, maxDuration time.Duration, callback func(sessionID, watcherGen uint64), rebaseSilence bool) bool {
	c.watcherGen++
	if c.idleWatcherCh != nil {
		close(c.idleWatcherCh)
		c.idleWatcherCh = nil
	}
	if collector == nil || timeout <= 0 || callback == nil {
		return false
	}
	gen := c.watcherGen
	interval := c.idleWatchInterval
	if interval <= 0 {
		interval = defaultIdleWatchInterval
	}
	if rebaseSilence && interval > 250*time.Millisecond {
		interval = 250 * time.Millisecond
	}
	switch observer := collector.(type) {
	case speechkit.AudioIdleObserver:
		done := make(chan struct{})
		c.idleWatcherCh = done
		c.spawnAudioIdleWatcher(done, sessionID, gen, observer, timeout, maxDuration, interval, callback, rebaseSilence)
		return true
	case speechkit.IdleObserver:
		done := make(chan struct{})
		c.idleWatcherCh = done
		c.spawnIdleWatcher(done, sessionID, gen, observer, timeout, maxDuration, interval, callback, rebaseSilence)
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
// interval and fires callback once the gap to time.Now exceeds timeout. The
// watcher exits when done is closed or when it has already fired.
func (c *RecordingController) spawnIdleWatcher(done chan struct{}, sessionID, gen uint64, observer speechkit.IdleObserver, timeout, maxDuration, interval time.Duration, callback func(sessionID, watcherGen uint64), rebaseSilence bool) {
	transitionAt := c.clockNow()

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
				fire := false
				reason := ""
				if maxDuration > 0 && now.Sub(transitionAt) >= maxDuration {
					reason = fmt.Sprintf("Wake-drop recovery limit reached (%.0fs) — auto-stopping dictate.", maxDuration.Seconds())
					fire = true
				} else {
					idleSince := observer.IdleSince()
					if idleSince.IsZero() {
						continue
					}
					if rebaseSilence && idleSince.Before(transitionAt) {
						idleSince = transitionAt
					}
					if now.Sub(idleSince) >= timeout {
						reason = fmt.Sprintf("Silence timeout reached (%.1fs) — auto-stopping dictate.", timeout.Seconds())
						fire = true
					}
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
				c.onLog(reason, "info")
				callback(sessionID, gen)
				return
			}
		}
	}()
}

// spawnAudioIdleWatcher is the audio-anchored variant of spawnIdleWatcher:
// it polls observer.IdleAudio() and fires callback once the *processed
// audio* has been silent for timeout. Because silence only accumulates
// while frames actually flow, a CPU-starvation delivery stall freezes the
// countdown instead of auto-stopping mid-dictation. A dead-capture
// backstop still terminates the session when no frames arrive at all for
// max(timeout, deadCaptureBackstopFloor).
func (c *RecordingController) spawnAudioIdleWatcher(done chan struct{}, sessionID, gen uint64, observer speechkit.AudioIdleObserver, timeout, maxDuration, interval time.Duration, callback func(sessionID, watcherGen uint64), rebaseSilence bool) {
	backstop := timeout
	if backstop < deadCaptureBackstopFloor {
		backstop = deadCaptureBackstopFloor
	}
	watcherStart := c.clockNow()
	var baseline time.Duration
	if rebaseSilence {
		if resetter, ok := observer.(interface{ ResetIdleSilence() }); ok {
			resetter.ResetIdleSilence()
		} else {
			baseline, _ = observer.IdleAudio()
		}
	}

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
				if baseline > 0 && silence < baseline {
					// Speech occurred after the transition and reset audio silence.
					baseline = 0
				}
				effectiveSilence := silence - baseline
				fire := false
				reason := ""
				level := "info"
				switch {
				case maxDuration > 0 && now.Sub(watcherStart) >= maxDuration:
					reason = fmt.Sprintf("Wake-drop recovery limit reached (%.0fs) — auto-stopping dictate.", maxDuration.Seconds())
					fire = true
				case effectiveSilence >= timeout:
					reason = fmt.Sprintf("Silence timeout reached (%.1fs audio silence, limit %.1fs) — auto-stopping dictate.", effectiveSilence.Seconds(), timeout.Seconds())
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
