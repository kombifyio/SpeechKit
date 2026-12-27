package cascaded

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/logutil"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
)

// The turn after a wake phrase. A host checks the phrase before it gives the provider any audio, so the turn arrives as
// a backlog: everything said since the phrase at once, then the rest as it is spoken. It is recognised in batch, asked
// for as soon as the speaker pauses, so its words are there when the silence that ends the turn is over. Measured from
// the hosted region (nova-3, 2 to 3 s of speech): 42 ms for the batch recogniser, 181 ms at worst, against the 550 ms
// between the pause and the end of the turn. Unlike a live recognition it hears the whole turn every time.

const (
	// wakeEarlyLimit bounds the recognitions one turn asks for ahead of its end: one per pause of somebody who hesitates.
	wakeEarlyLimit = 4
	// wakeEarlyWait is how long the end of a turn waits for a recognition asked for at its last pause, on top of the
	// 250 to 550 ms it has had by then. A speech service that stalls longer has the turn recognised anew: turns are
	// taken one at a time, and a recognition without a limit would hold up all that follow.
	wakeEarlyWait = time.Second
	// wakeLeadGapMs is the pause after the phrase from which the request stands alone. Said in one breath with the
	// request, the phrase is recognised with it and taken out of the words: cut out of the audio, it took the first
	// word of the request along in 3 of 24 sentences (a recogniser's word times are good to about 100 ms).
	wakeLeadGapMs = 600
	// wakeCommitSilenceMs is the silence after which a complete command ends a wake turn. A live recognition says so
	// after 400 ms at the earliest, a batch one within 300 ms, and that is a pause inside a sentence: "Licht aus" ended
	// the turn of somebody who went on with "im Wohnzimmer".
	wakeCommitSilenceMs = 500
	// phraseWordSlackMs and phraseWordLeadMs tell a word of the phrase from the first word of the request where the
	// recogniser wrote the phrase its own way: the phrase's word begins well before the phrase ends and ends with it.
	phraseWordSlackMs = 100
	phraseWordLeadMs  = 250
	// quietOverRoom is how far 100 ms of the audio after an early recognition may stand above the room while it still
	// counts as silence (2 dB): the last word of a sentence can be too quiet for a voice (voiceOverRoom), and the turn
	// must not lose it. Steady noise stays below; anything else costs one more recognition, never a word.
	quietOverRoom = 1.25
)

var errNotRecognized = errors.New("cascaded: recognition did not finish")

// WakeStart describes the verified wake turn whose audio follows ([Provider.StartWake]).
type WakeStart struct {
	// Lead is the audio of the wake phrase, up to where the audio that follows begins. It is only recognised together
	// with a request said in one breath with it: it is no part of the turn, of its length or of the room. Empty when
	// the host does not know where the phrase ends; the audio that follows then has the phrase in it.
	Lead []byte
	// PrerollBytes is how much of the audio that follows the device recorded before its detection. It joins the turn,
	// never the room: a device may record it at another gain than its live capture (the Box: 6x against 14x, 7 dB
	// quieter), and a room learned from it takes the live room for a voice, so the turn does not end until the
	// pre-roll has left the room's window (measured: 4 s after the last word instead of 0.8 s).
	PrerollBytes int
	// Strip removes the phrase from the words of the turn and returns text without it unchanged.
	Strip func(string) string
}

// wakeTurn is a wake turn being spoken. Guarded by Provider.mu until processOneTurn takes it.
type wakeTurn struct {
	lead  []byte
	strip func(string) string
	early *earlyRecognition
	asked int // recognitions asked for ahead of the turn's end
}

// earlyRecognition is the recognition of a turn up to a pause. It is the turn's as long as nothing was heard since.
type earlyRecognition struct {
	upTo     int // how much of the turn's audio it has
	cancel   context.CancelFunc
	done     chan struct{} // closed when words and err are set
	words    wakeWords
	err      error
	complete bool // the session calls the words complete (Deps.CompleteUtterance); guarded by Provider.mu
}

// wakeWords is what a recogniser heard in a wake turn, without the phrase. phraseOnly: it heard nothing else, and
// result still has the phrase.
type wakeWords struct {
	result     *stt.Result
	phraseOnly bool
}

// StartWake announces that the audio that follows is a verified wake turn. It reports false when the provider cannot
// take one: not connected, or audio of another turn buffered.
func (p *Provider) StartWake(start WakeStart) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessionCtx == nil || p.sessionCtx.Err() != nil || len(p.buffer) > 0 || p.turnActive || p.wake != nil {
		return false
	}
	p.wake = &wakeTurn{lead: start.Lead, strip: start.Strip}
	p.wakePreroll = max(0, start.PrerollBytes) &^ 1
	return true
}

// forAudio settles whether the phrase belongs to the recognition of a turn whose first sound is heardFrom bytes into
// its audio. After a pause the request stands alone, and a wake word in it is one of its words.
func (w *wakeTurn) forAudio(heardFrom int) *wakeTurn {
	if len(w.lead) > 0 && heardFrom > wakeLeadGapMs*32 { // 16 kHz mono signed 16-bit: 32 bytes per millisecond
		return &wakeTurn{}
	}
	return &wakeTurn{lead: w.lead, strip: w.strip}
}

// withLead is the audio to recognise for a turn.
func (w *wakeTurn) withLead(pcm []byte) []byte {
	return append(append(make([]byte, 0, len(w.lead)+len(pcm)), w.lead...), pcm...)
}

// request takes the phrase out of a recognition of withLead's audio.
func (w *wakeTurn) request(result *stt.Result) wakeWords {
	if result == nil || w.strip == nil || strings.TrimSpace(result.Text) == "" {
		return wakeWords{result: result}
	}
	heard := strings.TrimSpace(result.Text)
	text := strings.TrimSpace(w.strip(heard))
	if text == heard {
		// The recogniser wrote the phrase in a way the host does not know: its place tells it. A word that reaches past
		// the phrase stays.
		fields, end := strings.Fields(heard), PCMDurationMs(w.lead)
		phrase := 0
		for len(fields) == len(result.Words) && phrase < len(fields) && result.Words[phrase].EndMs > 0 &&
			result.Words[phrase].EndMs <= end+phraseWordSlackMs && result.Words[phrase].StartMs <= end-phraseWordLeadMs {
			phrase++
		}
		text = strings.Join(fields[phrase:], " ")
	}
	if text == "" {
		return wakeWords{result: result, phraseOnly: true}
	}
	request := *result
	request.Text = text
	return wakeWords{result: &request}
}

// recognizeWake recognises a wake turn in batch.
func (p *Provider) recognizeWake(ctx context.Context, wake *wakeTurn, pcm []byte, opts stt.TranscribeOpts) (wakeWords, error) {
	audio := wake.withLead(pcm)
	result, err := p.stt.Route(ctx, audio, float64(PCMDurationMs(audio))/1000, opts)
	if err != nil {
		return wakeWords{}, err
	}
	return wake.request(result), nil
}

// recognizeEarlyLocked asks for the words of a wake turn when its speaker pauses, before it is known whether the pause
// ends the turn. Called with p.mu held.
func (p *Provider) recognizeEarlyLocked(silentFor int64) {
	wake := p.wake
	// Until the room is known every sound in it counts as heard, and no recognition would stay the turn's.
	if wake == nil || silentFor < recognitionFlushSilenceMs || !p.room.known() || wake.asked >= wakeEarlyLimit ||
		p.awaitingVoiceConfirmLocked() || p.earlyLocked(wake) != nil {
		return
	}
	if wake.early != nil {
		wake.early.cancel() // the speaker went on: its words are not the turn's any more
	}
	ctx, cancel := context.WithCancel(p.sessionCtx)
	upTo := len(p.buffer) &^ 1
	early := &earlyRecognition{upTo: upTo, cancel: cancel, done: make(chan struct{}), err: errNotRecognized}
	wake.early = early
	wake.asked++
	opts, heard := p.transcribeOptsLocked(), wake.forAudio(p.heardFrom)
	pcm := append([]byte(nil), p.buffer[:upTo]...)
	complete, normalize, locale := p.complete, p.normalizeTranscript, p.locale
	go func() {
		defer cancel()
		defer p.recoverGoroutine("earlyRecognition")
		defer close(early.done)
		early.words, early.err = p.recognizeWake(ctx, heard, pcm, opts)
		if early.err != nil {
			if ctx.Err() == nil {
				logutil.Resolve(p.logger).Warn("cascaded: early recognition failed; the turn is recognised at its end", "code", turnFailureCode(early.err))
			}
			return
		}
		if complete == nil || early.words.phraseOnly || early.words.result == nil || strings.TrimSpace(early.words.result.Text) == "" ||
			!complete(normalizedWords(normalize, early.words.result.Text), locale) {
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		early.complete = true
		if p.wake == wake {
			p.maybeTriggerLocked() //nolint:contextcheck // recognitions belong to the session, not to the one that just answered
		}
	}()
}

// earlyLocked is the wake turn's early recognition while it still has every word: nothing was heard since it was asked
// for. Called with p.mu held.
func (p *Provider) earlyLocked(wake *wakeTurn) *earlyRecognition {
	if wake == nil || wake.early == nil || max(p.voicedUntil, p.soundedUntil, p.pendingUntil) > wake.early.upTo {
		return nil
	}
	const block = roomBlockMs * 32 // 16 kHz mono signed 16-bit: 32 bytes per millisecond
	for since := p.buffer[wake.early.upTo:]; len(since) >= block; since = since[block:] {
		if ChunkRMS(since[:block]) > max(faintestVoice, p.room.level*quietOverRoom) {
			return nil
		}
	}
	return wake.early
}

// takeWakeLocked hands a finished turn's wake turn to the caller, with the early recognition that has all its words.
// Both are nil for any other turn. Called with p.mu held.
func (p *Provider) takeWakeLocked() (*wakeTurn, *earlyRecognition) {
	wake, early := p.wake, p.earlyLocked(p.wake)
	p.wake = nil
	if wake == nil {
		return nil, nil
	}
	if early == nil && wake.early != nil {
		wake.early.cancel()
	}
	return wake.forAudio(p.heardFrom), early
}

// wakeCompleteLocked reports whether a wake turn's words are a complete command and the speaker has been silent long
// enough to act on it. Called with p.mu held.
func (p *Provider) wakeCompleteLocked(silentFor int64) bool {
	early := p.earlyLocked(p.wake)
	return early != nil && early.complete && silentFor >= wakeCommitSilenceMs
}

// wakeWords returns the words of a finished wake turn: those recognised since its last pause, or a recognition of the
// whole turn when there are none.
func (p *Provider) wakeWords(ctx context.Context, wake *wakeTurn, early *earlyRecognition, pcm []byte, opts stt.TranscribeOpts) (wakeWords, error) {
	if early != nil {
		limit := time.NewTimer(wakeEarlyWait)
		defer limit.Stop()
		select {
		case <-early.done:
			if early.err == nil {
				return early.words, nil
			}
		case <-limit.C:
			early.cancel()
			logutil.Resolve(p.logger).Warn("cascaded: early recognition stalled; recognising the turn anew")
		case <-ctx.Done():
			early.cancel()
			return wakeWords{}, ctx.Err()
		}
	}
	return p.recognizeWake(ctx, wake, pcm, opts)
}

// normalizedWords is text as the session writes it (SessionConfig.NormalizeTranscript).
func normalizedWords(normalize func(string) string, text string) string {
	if normalize != nil {
		if normalized := strings.TrimSpace(normalize(text)); normalized != "" {
			return normalized
		}
	}
	return text
}
