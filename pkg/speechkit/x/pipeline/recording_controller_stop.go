package pipeline

import (
	"fmt"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit"

	speechkitaudio "github.com/kombifyio/SpeechKit/pkg/speechkit/audio"
)

// shortNoSpeechGateSecs bounds the junk-capture gate: only captures shorter
// than this AND with all audio below the noise floor are dropped before STT
// submission. Kept short so no legitimate one-word utterance is at risk.
const shortNoSpeechGateSecs = 2.0

// noiseFloorRMS is the normalised RMS ([0,1] against int16 full scale) below
// which a capture is considered to contain no audio at all. Room silence on
// desktop mics sits around 0.005; real speech sits an order of magnitude
// higher.
const noiseFloorRMS = 0.003

// Stop ends the active session and queues its audio for transcription. After
// the optional opts.TailDelay it closes the recorder and drops captures that
// are too short, silent, or implausibly long for the wall-clock window (stale
// device buffer). A provider-native stream that committed finals completes the
// session itself, except that a session committing once (LiveCommitSession)
// accepts only a complete-capture transcript and otherwise has the recording
// transcribed; one that failed mid-session leaves the capture after its
// last committed word to a single job; otherwise one full-capture job is
// submitted (VAD segments when fragmenting or streaming is enabled) with
// opts.Label in the log. It
// returns the submitter's error and reports "processing" or "idle" to the
// observer, except after a drained provider stream: its sink's commits carry
// the session's terminal state, so Stop reports none of its own. A no-op while
// nothing is recording or a stop is in progress.
func (c *RecordingController) Stop(opts speechkit.RecordingStopOptions) error {
	_, err := c.stopInternal(opts, false, 0, 0)
	return err
}

// StopIfWatcher ends the active session only if sessionID and watcherGen still
// match the current session and watcher generation under c.mu. A superseded
// watcher (replaced by ReattachHold, Stop, Cancel, or a new Start) is a no-op
// and returns (false, nil).
func (c *RecordingController) StopIfWatcher(sessionID, watcherGen uint64, opts speechkit.RecordingStopOptions) (bool, error) {
	return c.stopInternal(opts, true, sessionID, watcherGen)
}

func (c *RecordingController) stopInternal(opts speechkit.RecordingStopOptions, guarded bool, wantSession, wantGen uint64) (bool, error) {
	if c == nil {
		return false, nil
	}

	c.mu.Lock()
	if !c.recording || c.stopping {
		c.mu.Unlock()
		return false, nil
	}
	if guarded && (c.sessionID != wantSession || c.watcherGen != wantGen) {
		c.mu.Unlock()
		return false, nil
	}
	c.stopping = true
	c.wakeDropLatched = false
	c.watcherGen++
	sessionID := c.sessionID
	// Tear down any active idle watcher so it does not fire a stale
	// callback against the next session. Closing the channel signals
	// the goroutine to exit on its next select iteration.
	if c.idleWatcherCh != nil {
		close(c.idleWatcherCh)
		c.idleWatcherCh = nil
	}
	c.stopMaxDurationTimerLocked()
	c.mu.Unlock()
	defer c.clearStopping()

	if opts.TailDelay > 0 {
		time.Sleep(opts.TailDelay)
	}

	// Stop drains the recorder's queued callbacks. Keep the session and PCM
	// handlers alive until that drain completes, including its last words.
	pcm, stopErr := c.recorder.Stop()
	c.clearPCMHandlers()
	c.pcmMu.Lock()
	c.mu.Lock()
	if c.sessionID != sessionID {
		c.mu.Unlock()
		c.pcmMu.Unlock()
		return true, nil
	}
	c.recording = false
	current := c.current
	collector := c.collector
	startedAt := c.startedAt
	streamSegments := current.StreamSegments
	streamedCount := c.streamQueue.streamedCount(sessionID)
	nativeStream := c.nativeStream
	capturedPCMBytes := c.capturedPCMBytes
	chunks := c.chunks
	c.chunks = nil
	c.collector = nil
	c.startedAt = time.Time{}
	c.nativeStream = nil
	c.pendingStreamPCM = nil
	c.mu.Unlock()
	c.pcmMu.Unlock()
	// A recording whose job does not take the chunks (too short, stale, handled
	// by a stream's finals) drops them; discard is a no-op once finish handed
	// them to the job.
	defer chunks.discard()
	if stopErr != nil {
		c.onLog(fmt.Sprintf("Capture stop warning: %v", stopErr), "warn")
	}

	dur := speechkit.PCMDurationSecs(pcm)
	c.onLog(fmt.Sprintf("%s: %.1fs audio", opts.Label, dur), "info")
	wallDuration := c.clockNow().Sub(startedAt)
	if isStaleCapturedAudio(dur, wallDuration) {
		if nativeStream != nil {
			// The buffer holds audio from before this recording, so the
			// stream finals are the only transcript of what was just said.
			nativeStream.recordingUnusable.Store(true)
			if finals := c.finishNativeDictationStream(nativeStream, nil); finals > 0 {
				c.onLog(fmt.Sprintf("Provider-stream dictation finalized with %d committed segment(s)", finals), "info")
				return true, nil
			}
		}
		c.onLog(fmt.Sprintf("Captured audio discarded: %.1fs audio exceeds the %.1fs wall-clock recording window; stale microphone buffer suspected", dur, wallDuration.Seconds()), "warn")
		c.onState("idle", "")
		return true, nil
	}

	// streamHeardSpeech marks a capture whose stream recognized speech that
	// was kept as drafts: the recording is transcribed however short it is.
	streamHeardSpeech := false
	if len(pcm) < c.minPCMBytes {
		if nativeStream != nil {
			finals := c.finishNativeDictationStream(nativeStream, pcm)
			switch {
			case finals > 0 && nativeStream.draftsOnly.Load():
				streamHeardSpeech = true
			case finals > 0:
				c.onLog(fmt.Sprintf("Provider-stream dictation finalized with %d committed segment(s)", finals), "info")
				return true, nil
			}
		}
		if !streamHeardSpeech {
			c.onLog("Too short, skipped", "error")
			c.onState("idle", "")
			c.collector = nil
			return true, nil
		}
		c.onLog("Transcribing the complete recording", "info")
		nativeStream = nil
		streamSegments = false
	}

	// Junk-capture gate: a very short capture whose audio never rises above
	// the noise floor is key chatter or an accidental tap, not dictation.
	// Submitting it anyway costs a full provider roundtrip (and, with a
	// single worker, delays every real job queued behind it). The check is
	// pure signal energy — deliberately NOT the VAD verdict, so the crude
	// level VAD can never discard a capture that contains actual audio.
	// Provider-stream sessions are exempt: their finalization below owns
	// the speech/no-speech verdict.
	if nativeStream == nil && !streamHeardSpeech && dur < shortNoSpeechGateSecs && speechkitaudio.PCMLevel(pcm) < noiseFloorRMS {
		c.onLog(fmt.Sprintf("No audio above noise floor in %.1fs capture, skipped", dur), "info")
		c.onState("idle", "")
		return true, nil
	}

	segments := FallbackDictationSegments(pcm)
	if collector != nil {
		collected, err := collector.CollectStopSegments(pcm)
		if err != nil {
			c.onLog(fmt.Sprintf("Dictation processor fallback: %v", err), "warn")
		} else {
			segments = collected
		}
	}

	// Excision diagnostic: compare the full captured duration against what the
	// VAD-segment path would have sent to STT. A large positive delta means the
	// segmenter was dropping real speech — the dropped-words root cause.
	var segTotalSecs float64
	for _, segment := range segments {
		segTotalSecs += speechkit.PCMDurationSecs(segment.PCM)
	}
	c.onLog(fmt.Sprintf("dictation audio: full=%.1fs vs %d VAD-segments totalling %.1fs (delta=%.1fs)", dur, len(segments), segTotalSecs, dur-segTotalSecs), "info")

	// A stream that died mid-session, or whose drain Stop had to cut short,
	// committed only part of the speech; the rest of the capture is
	// transcribed as one job that continues the stream's session.
	var tailOffsetMs int64
	var tailSessionID uint64
	if nativeStream != nil {
		if capturedPCMBytes != len(pcm) {
			// A recorder may drop callbacks while retaining their audio in
			// its full buffer. Unknown gap positions invalidate word offsets.
			// Recover the full capture rather than silently losing speech.
			nativeStream.failed.Store(true)
			nativeStream.replayFull.Store(true)
			c.onLog("Provider-stream capture callbacks incomplete; recovering the full recording", "warn")
		}
		// The recording is transcribed after the stream whatever the stream's
		// finish says when the stream only draws drafts: it has no use for a
		// decode of the rest of the recording (stream_finish).
		nativeStream.finishUnneeded.Store(len(pcm) >= c.minPCMBytes)
		finals := c.finishNativeDictationStream(nativeStream, pcm)
		switch {
		case nativeStream.draftsOnly.Load():
			// The stream's finals were drafts of a session that commits once;
			// the commit is the transcript of the recording below.
			c.onLog("Transcribing the complete recording", "info")
		case finals > 0 && (nativeStream.failed.Load() || nativeStream.cutShort.Load()):
			tail, offsetMs := c.uncommittedStreamAudio(nativeStream, pcm, finals)
			if tail == nil {
				return true, nil
			}
			pcm, dur = tail, speechkit.PCMDurationSecs(tail)
			tailOffsetMs, tailSessionID = offsetMs, nativeStream.sessionID
			segments = FallbackDictationSegments(tail)
		case finals > 0:
			// The stream is drained and the worker already reported the
			// committed finals' terminal state (the host latches it while the
			// mic is open and applies it after Stop). A "processing" here
			// would replace that state with one nothing ever ends.
			c.onLog(fmt.Sprintf("Provider-stream dictation finalized with %d committed segment(s)", finals), "info")
			return true, nil
		default:
			c.onLog("Provider-stream dictation produced no final transcript; falling back to full capture", "warn")
		}
		streamSegments = false
	}

	if streamSegments {
		c.streamQueue.enqueue(sessionID, segments)
		submitted, err := c.flushPendingStreamSegments(sessionID, current, "remaining dictation segment", c.clockNow().Add(5*time.Second))
		if err != nil {
			c.onLog(fmt.Sprintf("Queue error: %v", err), "error")
			c.onState("idle", "")
			return true, err
		}
		if submitted == 0 {
			if streamedCount > 0 {
				c.onLog("No remaining dictation tail after streamed segments", "info")
				c.onState("processing", "")
				return true, nil
			}
			c.onLog("No speech segments detected, skipped", "error")
			c.onState("idle", "")
			return true, nil
		}
		c.onState("processing", "")
		return true, nil
	}

	// Default (fragmentSegments=false): transcribe the FULL captured audio as a
	// single submission (job.Segments stays nil, so EffectiveSegments()
	// falls back to the full-PCM Submission). This eliminates every VAD-excision
	// word-loss path — onset clipping, low-energy word gating, short trailing
	// word drop, and multi-segment all-or-nothing failure — at no latency cost
	// for normal dictation (it was a single Deepgram call anyway).
	var jobSegments []speechkit.Submission
	if c.fragmentSegments {
		if len(segments) == 0 {
			c.onLog("No speech segments detected, skipped", "error")
			c.onState("idle", "")
			return true, nil
		}
		jobSegments = make([]speechkit.Submission, 0, len(segments))
		for _, segment := range segments {
			prefix := ""
			if segment.Paragraph {
				prefix = "\n\n"
			}
			jobSegments = append(jobSegments, speechkit.Submission{
				PCM:                segment.PCM,
				WAV:                speechkit.PCMToWAV(segment.PCM),
				DurationSecs:       speechkit.PCMDurationSecs(segment.PCM),
				Language:           current.Language,
				Prefix:             prefix,
				RecordingSessionID: current.RecordingSessionID,
				CaptureChannel:     current.CaptureChannel,
			})
		}
	}

	// Chunk-ahead: the chunks transcribed while the recording ran, and only the
	// audio after the last cut is left for the provider now.
	if jobSegments == nil && tailOffsetMs == 0 && tailSessionID == 0 {
		if chunkSegments, ok := chunks.finish(pcm, capturedPCMBytes, current.Language); ok {
			jobSegments = chunkSegments
			c.onLog(fmt.Sprintf("Chunk-ahead: %d chunk(s) transcribed while recording; transcribing the remaining %.1fs", chunks.chunkCount(), speechkit.PCMDurationSecs(pcm)-chunkedSecs(chunkSegments)), "info")
		}
	}

	capturedStartMs := elapsedCaptureMs(captureEpoch(current, startedAt), startedAt) + tailOffsetMs
	if err := c.submitter.Submit(speechkit.TranscriptionJob{
		Submission: speechkit.Submission{
			PCM:                pcm,
			WAV:                speechkit.PCMToWAV(pcm),
			DurationSecs:       dur,
			Language:           current.Language,
			QuickNote:          current.QuickNote,
			QuickNoteID:        current.QuickNoteID,
			SessionID:          tailSessionID,
			RecordingSessionID: current.RecordingSessionID,
			CaptureChannel:     current.CaptureChannel,
			CapturedStartMs:    capturedStartMs,
			CapturedEndMs:      capturedStartMs + int64(dur*1000),
		},
		Segments: jobSegments,
		Target:   current.Target,
	}); err != nil {
		c.onLog(fmt.Sprintf("Queue error: %v", err), "error")
		c.onState("idle", "")
		return true, err
	}

	// Capture has physically stopped and the job is queued. Without this the
	// UI keeps showing "recording" until the worker dequeues the job — which
	// can lag by seconds when earlier jobs are still in flight.
	c.onState("processing", "")

	return true, nil
}

// Cancel stops the active recorder and discards the captured audio. Hosts use
// this when the user switches modes mid-capture; submitting the old buffer
// would deliver stale speech through the newly selected mode.
func (c *RecordingController) Cancel(opts speechkit.RecordingCancelOptions) error {
	if c == nil {
		return nil
	}

	c.mu.Lock()
	if !c.recording {
		c.mu.Unlock()
		return nil
	}
	if c.stopping {
		c.mu.Unlock()
		return fmt.Errorf("speechkit: recording is already stopping")
	}
	c.stopping = true
	c.wakeDropLatched = false
	c.watcherGen++
	sessionID := c.sessionID
	if c.idleWatcherCh != nil {
		close(c.idleWatcherCh)
		c.idleWatcherCh = nil
	}
	c.stopMaxDurationTimerLocked()
	c.mu.Unlock()
	defer c.clearStopping()

	c.mu.Lock()
	if c.sessionID != sessionID {
		c.mu.Unlock()
		return nil
	}
	c.recording = false
	c.current = speechkit.RecordingStartOptions{}
	c.collector = nil
	c.startedAt = time.Time{}
	c.streamQueue.discard(sessionID)
	nativeStream := c.nativeStream
	c.nativeStream = nil
	c.pendingStreamPCM = nil
	chunks := c.chunks
	c.chunks = nil
	c.mu.Unlock()
	chunks.discard()
	if nativeStream != nil {
		c.stopNativeDictationStream(nativeStream, true)
	}

	c.clearPCMHandlers()
	_, stopErr := c.recorder.Stop()
	if stopErr != nil {
		c.onLog(fmt.Sprintf("Capture cancel warning: %v", stopErr), "warn")
	}

	label := opts.Label
	if label == "" {
		label = "Capture discarded"
	}
	c.onLog(label, "info")
	c.onState("idle", "")
	return stopErr
}
