package cascaded

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/logutil"
)

// RecognitionStreamer opens live speech recognition for one spoken turn. It is
// the optional streaming counterpart of [STT]: audio is recognised while the
// user is still speaking, so the turn's transcript is ready the moment the
// user stops instead of after a batch upload of the whole utterance.
type RecognitionStreamer interface {
	OpenRecognition(ctx context.Context, opts RecognitionOptions, onFinal func()) (Recognition, error)
}

// RecognitionOptions configures one turn's live recognition.
type RecognitionOptions struct {
	Locale string
	// Keyterms bias recognition towards the session's vocabulary (product
	// names and other coined words), the same terms batch recognition gets.
	Keyterms []string
	// Prompt carries a transcript-style vocabulary hint for prompt-biased
	// streaming recognizers.
	Prompt string
	// Complete is optional and concerns a recognition that can flush
	// ([RecognitionFlusher]): the recogniser passes it the words of the turn
	// heard so far each time it answers a flush. What the answer ends is the
	// provider's business: the recogniser calls onFinal only for utterances it
	// committed itself, as without Complete. Complete answers at once, without
	// I/O.
	Complete func(text string) bool
}

// Recognition is one live recognition of a single turn. onFinal (given to
// OpenRecognition) runs, on any goroutine, whenever the recogniser has
// committed an utterance (it heard the speaker stop on its own). That is the
// signal the provider uses to end a turn before the plain silence timer.
type Recognition interface {
	// SendPCM adds 16 kHz mono signed 16-bit little-endian audio.
	SendPCM(ctx context.Context, pcm []byte) error
	// Finish ends the audio and returns the text of everything recognised for
	// the turn. It returns once the recogniser has flushed its tail or ctx ends.
	Finish(ctx context.Context) (string, error)
	// Close releases the recognition without waiting for a result.
	Close() error
}

// RecognitionFlusher is an optional [Recognition] extension. Flush asks the
// recogniser to recognise the audio it has received so far at once, without
// ending the recognition: the words go to RecognitionOptions.Complete, and
// later audio continues the utterance. The
// provider asks for it when a session judges words (Deps.CompleteUtterance)
// and the speaker has paused, so a complete command is known well before the
// recogniser would end the utterance on its own.
type RecognitionFlusher interface {
	Flush(ctx context.Context) error
}

const (
	// recognitionPreRollMs is the audio kept ahead of the first voiced chunk, so
	// the start of the first word is not clipped.
	recognitionPreRollMs = 400
	// recognitionFinishTimeout bounds how long the end of a turn waits for the
	// recogniser's tail before the batch recogniser takes over.
	recognitionFinishTimeout = 1500 * time.Millisecond
	// recognitionBehindMs is the unheard audio from which the end of a turn goes to the batch recogniser at once. A
	// turn can reach the recogniser in one burst (the speech a device held while the session opened), and a
	// streaming recogniser hears hardly faster than people speak: nova-3 works through 1.2 s of audio per second
	// (measured: 3 s at once and 3 s live, finished 1.9 s after the end; 5 s and 1 s, 3.9 s; all live, 0.25 s). The
	// batch recogniser has the whole turn in about 1 s, so waiting for a stream this far behind only adds the wait.
	recognitionBehindMs = 1000
	// recognitionQueueChunks bounds the audio queued for a recognition that is
	// still connecting or slow; an overflow gives the turn to the batch path.
	recognitionQueueChunks = 1024
	// earlyCommitSilenceMs is the silence that, together with the recogniser's own
	// end-of-utterance signal or words the session calls complete
	// (Deps.CompleteUtterance), ends a turn before the plain silence timer.
	earlyCommitSilenceMs = 300
	// recognitionFlushSilenceMs is the silence after which a turn whose words the
	// session judges asks the recogniser for the words so far
	// ([RecognitionFlusher]): a recogniser answers in about 150 ms, so a complete
	// command ends the turn soon after earlyCommitSilenceMs.
	recognitionFlushSilenceMs = 250
	// speechStartSilence is the silence that must precede a voiced chunk for it to count as the start of speech.
	speechStartSilence = time.Second
)

// liveChunk is one item of a live turn's queue: audio, or a request to flush
// the audio sent before it.
type liveChunk struct {
	pcm   []byte
	flush bool
}

// liveTurn is the streaming recognition of the turn being spoken. Its chunk
// queue is written only with Provider.mu held and closed once, by the turn's
// owner, with the same lock.
type liveTurn struct {
	chunks    chan liveChunk
	worker    chan struct{} // closed when the worker returned
	cancel    context.CancelFunc
	judged    bool // the session judges the turn's words (RecognitionOptions.Complete)
	mu        sync.Mutex
	rec       Recognition
	failed    bool
	endHeard  bool // the recogniser committed an utterance, or heard a complete one, after the last voiced chunk
	flushed   bool // the turn's flush was queued after the last voiced chunk
	flushedAt int  // buffer length when the flush was queued
	flushes   int  // flushes queued in the turn: at most one
	// said is the text of a turn that was judged complete on the answer to its flush, with nothing voiced since:
	// it holds every word of the turn, so the turn ends without waiting for the recogniser to close.
	said string
	// For a judged turn: the audio queued so far (bytes), and when the recogniser has caught up with the audio that
	// was queued while it opened. That backlog reaches it in one burst, and a flush before it has worked through the
	// burst comes back cut: Deepgram finalises only what it has processed, and the cut words are lost (nova-3,
	// measured: a flush 260-300 ms after a 550-860 ms burst returned "List" or nothing for "Licht an"; 420 ms or more
	// after it, the whole utterance). A streaming recogniser works through a burst at least as fast as it lasts.
	queued   int
	caughtUp time.Time
	fed      int       // all audio given to the recognition (bytes)
	opened   time.Time // when the recogniser began to hear it
}

// behindMs is about how much of the turn's audio the recogniser has not heard yet.
func (t *liveTurn) behindMs() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.opened.IsZero() {
		return int64(t.fed / 32) // 32 bytes per millisecond
	}
	return int64(t.fed/32) - time.Since(t.opened).Milliseconds()*6/5
}

func (t *liveTurn) fail() {
	t.mu.Lock()
	t.failed = true
	t.mu.Unlock()
}

// startLiveTurnLocked opens the streaming recognition at the first voiced chunk
// of a turn. It never blocks the audio path: the connection is made by a worker
// that feeds the queued audio once it is open.
func (p *Provider) startLiveTurnLocked(ctx context.Context, preRoll []byte) {
	turnCtx, cancel := context.WithCancel(ctx)
	turn := &liveTurn{chunks: make(chan liveChunk, recognitionQueueChunks), worker: make(chan struct{}), cancel: cancel}
	if len(preRoll) > 0 {
		turn.chunks <- liveChunk{pcm: preRoll}
		turn.queued, turn.fed = len(preRoll), len(preRoll)
	}
	opts := RecognitionOptions{Locale: p.locale, Keyterms: p.keyterms, Prompt: p.prompt}
	if complete := p.complete; complete != nil {
		turn.judged = true
		// The judge sees the words as the turn will (normalised) in the turn's language, and only words recognised
		// after the speaker paused: words of an earlier pause, before the speaker went on, end nothing.
		// A turn is flushed once, so every flush answer answers that flush (a recogniser cannot say which request
		// it answers), and a judgment counts only while nothing was voiced after it. A speaker who goes on after the
		// pause gets the plain silence timer.
		locale, normalize := p.locale, p.normalizeTranscript
		opts.Complete = func(heard string) bool {
			turn.mu.Lock()
			flushed := turn.flushed && turn.flushes == 1
			turn.mu.Unlock()
			if !flushed || heard == "" {
				return false
			}
			if !complete(normalizedWords(normalize, heard), locale) {
				return false
			}
			turn.mu.Lock()
			defer turn.mu.Unlock()
			if !turn.flushed || turn.flushes != 1 {
				return false
			}
			turn.endHeard, turn.said = true, heard
			return true
		}
	}
	p.liveTurn = turn
	go func() {
		defer close(turn.worker)
		defer p.recoverGoroutine("liveRecognition")
		rec, err := p.recognizer.OpenRecognition(turnCtx, opts, func() {
			turn.mu.Lock()
			turn.endHeard = true
			turn.mu.Unlock()
		})
		if err != nil {
			logutil.Resolve(p.logger).Warn("cascaded: streaming recognition unavailable; using batch recognition", "code", turnFailureCode(err))
			turn.fail()
			for range turn.chunks { // keep the audio path unblocked until the owner closes the queue
			}
			return
		}
		flusher, _ := rec.(RecognitionFlusher)
		turn.mu.Lock()
		turn.rec, turn.opened = rec, time.Now()
		if flusher != nil {
			turn.caughtUp = time.Now().Add(time.Duration(turn.queued/32) * time.Millisecond) // 32 bytes per millisecond
		}
		turn.mu.Unlock()
		for chunk := range turn.chunks {
			if chunk.flush {
				if err := flusher.Flush(turnCtx); err != nil {
					logutil.Resolve(p.logger).Warn("cascaded: streaming recognition flush failed; using batch recognition", "code", turnFailureCode(err))
					turn.fail()
					for range turn.chunks {
					}
					return
				}
				continue
			}
			if err := rec.SendPCM(turnCtx, chunk.pcm); err != nil {
				logutil.Resolve(p.logger).Warn("cascaded: streaming recognition audio failed; using batch recognition", "code", turnFailureCode(err))
				turn.fail()
				for range turn.chunks {
				}
				return
			}
		}
		if turnCtx.Err() != nil {
			_ = rec.Close() // the turn gave up waiting for this recognition while it was still opening
		}
	}()
}

// feedLiveTurnLocked adds a chunk to the turn's recognition, starting it at the
// first voiced chunk. Called with p.mu held, after the chunk joined p.buffer.
func (p *Provider) feedLiveTurnLocked(ctx context.Context, chunk []byte, voiced bool) {
	if p.recognizer == nil || p.wake != nil || p.speaker.WantsDiarization() || p.speaker.Enabled {
		return
	}
	if p.liveTurn == nil {
		if !voiced {
			return
		}
		keep := recognitionPreRollMs * 32 // 16 kHz mono signed 16-bit: 32 bytes per millisecond
		start := max(0, min(len(p.buffer)-len(chunk), p.heardFrom)-keep)
		p.liveFrom = start
		p.startLiveTurnLocked(ctx, append([]byte(nil), p.buffer[start:]...))
		return
	}
	p.liveTurn.mu.Lock()
	p.liveTurn.fed += len(chunk)
	if voiced || p.liveTurn.judged {
		if voiced {
			p.liveTurn.endHeard, p.liveTurn.flushed, p.liveTurn.said = false, false, ""
		}
		p.liveTurn.queued += len(chunk) // counted before the worker can take it, for the catch-up time
	}
	p.liveTurn.mu.Unlock()
	select {
	case p.liveTurn.chunks <- liveChunk{pcm: append([]byte(nil), chunk...)}:
	default:
		p.liveTurn.fail() // the recognition cannot keep up; the turn falls back to batch recognition
	}
}

// flushLiveTurnLocked asks the recogniser of a turn whose words the session
// judges for the words so far, once per turn, after a pause of
// recognitionFlushSilenceMs and once the recogniser has caught up with the
// audio it received when it opened. Called with p.mu held.
func (p *Provider) flushLiveTurnLocked(silentFor int64) {
	turn := p.liveTurn
	if turn == nil || !turn.judged || silentFor < recognitionFlushSilenceMs || p.awaitingVoiceConfirmLocked() {
		return
	}
	turn.mu.Lock()
	if turn.flushes > 0 || turn.failed || turn.caughtUp.IsZero() || time.Now().Before(turn.caughtUp) {
		turn.mu.Unlock()
		return
	}
	turn.flushed = true
	turn.flushedAt = len(p.buffer)
	turn.flushes++
	turn.mu.Unlock()
	select {
	case turn.chunks <- liveChunk{flush: true}:
	default:
		// The queue is full: undo, so the next chunk asks again.
		turn.mu.Lock()
		turn.flushed = false
		turn.flushes--
		turn.mu.Unlock()
	}
}

// liveTurnEndedLocked reports whether the recogniser heard the speaker stop and
// the silence since the last voiced chunk is long enough to commit the turn.
func (p *Provider) liveTurnEndedLocked(silentFor int64) bool {
	turn := p.liveTurn
	if turn == nil || silentFor < earlyCommitSilenceMs || p.awaitingVoiceConfirmLocked() {
		return false
	}
	turn.mu.Lock()
	ended, said, flushedAt := turn.endHeard && !turn.failed, turn.said != "", turn.flushedAt
	turn.mu.Unlock()
	if !ended || !p.endingSettledLocked() {
		return false
	}
	if said {
		return p.pendingUntil <= flushedAt
	}
	// Finish reads the whole stream. Count the early pause from the
	// quiet ending so a short decay does not cost a full silence timeout.
	return silentFor >= earlyCommitSilenceMs+p.quietEndingMsLocked()
}

// takeLiveTurnLocked hands the turn's recognition to the caller and closes its
// queue. Called with p.mu held.
func (p *Provider) takeLiveTurnLocked() *liveTurn {
	turn := p.liveTurn
	p.liveTurn = nil
	if turn != nil {
		if p.pendingUntil > 0 {
			turn.mu.Lock()
			if p.pendingUntil > turn.flushedAt {
				turn.said = ""
			}
			turn.mu.Unlock()
		}
		close(turn.chunks)
	}
	return turn
}

// recognized finishes the turn's streaming recognition and returns its text. A
// non-empty reason means the batch recogniser must take over: the stream failed,
// did not or cannot finish in time, or recognised nothing.
func (t *liveTurn) recognized(ctx context.Context) (text, reason string) {
	defer t.cancel()
	t.mu.Lock()
	known := t.said != ""
	t.mu.Unlock()
	if !known && t.behindMs() > recognitionBehindMs {
		t.abandon()
		return "", "recogniser_behind"
	}
	waitCtx, cancel := context.WithTimeout(ctx, recognitionFinishTimeout)
	defer cancel()
	select {
	case <-t.worker:
	case <-waitCtx.Done():
		return "", "audio_not_delivered_in_time"
	}
	t.mu.Lock()
	rec, failed, said := t.rec, t.failed, strings.TrimSpace(t.said)
	t.mu.Unlock()
	if rec == nil || failed {
		if rec != nil {
			_ = rec.Close()
		}
		return "", "stream_unavailable"
	}
	if said != "" {
		go func() { _ = rec.Close() }() // the words are known: the turn does not wait for the recogniser to close
		return said, ""
	}
	text, err := rec.Finish(waitCtx)
	_ = rec.Close()
	text = strings.TrimSpace(text)
	switch {
	case err != nil:
		return "", "finish_failed"
	case text == "":
		return "", "nothing_recognised"
	}
	return text, ""
}

// abandonLiveTurn drops a turn's recognition without using its result.
func (t *liveTurn) abandon() {
	t.cancel()
	go func() {
		<-t.worker
		t.mu.Lock()
		rec := t.rec
		t.mu.Unlock()
		if rec != nil {
			_ = rec.Close()
		}
	}()
}
