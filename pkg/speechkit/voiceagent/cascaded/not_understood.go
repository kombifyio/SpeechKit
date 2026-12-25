package cascaded

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/logutil"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/localization"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
)

// NextSTT is an optional [STT] extension: RouteNext has the audio recognised by
// another recogniser than asked, the one that has just heard it
// ([stt.Result].Provider), and fails when there is none ([stt.Router] returns
// [stt.ErrNoNextProvider]). The provider asks for it once when somebody clearly
// spoke and the recogniser found no words.
type NextSTT interface {
	RouteNext(ctx context.Context, asked string, audio []byte, opts stt.TranscribeOpts) (*stt.Result, error)
}

const (
	// clearOverRoom is how far a voice stands above the room before a turn without words is worth an answer (10 dB):
	// more than any turn needs (voiceOverRoom), because this one has nothing else to show for itself.
	clearOverRoom = 3.2
	// clearVoiceMs is how much of a turn must be such a voice. One short word has it, a cough does not.
	clearVoiceMs = 200
	// nextRecognitionTimeout bounds the second recogniser: the person is waiting, and being asked again after a few
	// seconds beats a transcript after ten.
	nextRecognitionTimeout = 5 * time.Second
	// sureEnough is the confidence below which the second recogniser only guesses. Where the first found no words, the
	// second makes some up, in any language, rather than return none: its correct transcripts of muffled speech came
	// with 0.68 and more, those of speech played backwards with 0.61 and less in 17 of 19 cases. Asking again beats an
	// answer to something nobody said.
	sureEnough = 0.65
	// maxNotUnderstood is how often in a row the person is told that they were not understood. A sound that passes for
	// a voice (music, a device that hears its own reply) must not keep the agent talking.
	maxNotUnderstood = 2
)

// heardTurn is what the provider knows about the sound of a turn when it takes it.
type heardTurn struct {
	pcm  []byte  // the turn without the room kept before it
	room float64 // the level of the room it was spoken in
}

// answerWithoutWords handles a turn in which the recogniser found no words. A turn that is only noise ends in silence.
// Where somebody clearly spoke, the next recogniser gets the audio, and its transcript is returned; without one, or
// with a mere guess, the person hears that they were not understood and can ask again. nil: the turn is over.
func (p *Provider) answerWithoutWords(parent, ctx context.Context, turnSeq uint64, audio []byte, turn heardTurn, opts stt.TranscribeOpts, empty *stt.Result) *stt.Result {
	asked, next, outcome := "", "", "noise"
	if empty != nil {
		asked = empty.Provider
	}
	loudest, voiced := clearVoice(turn.pcm, turn.room*clearOverRoom)
	defer func() {
		// Never the audio or a word of it: how long, how loud, who listened and what came of it.
		logutil.Resolve(p.logger).Info("cascaded: the recogniser found no words in a turn",
			"audio_ms", PCMDurationMs(turn.pcm),
			"over_room_db", int(math.Round(20*math.Log10(max(loudest, mutedLevel)/turn.room))),
			"voice", voiced,
			"recognizer", asked,
			"next_recognizer", next,
			"outcome", outcome)
	}()
	if !voiced {
		return nil
	}
	if router, ok := p.stt.(NextSTT); ok {
		nextCtx, cancel := context.WithTimeout(ctx, nextRecognitionTimeout)
		result, err := router.RouteNext(nextCtx, asked, audio, opts)
		cancel()
		switch {
		case ctx.Err() != nil: // below
		case errors.Is(err, stt.ErrNoNextProvider):
		case err != nil:
			next = "failed" // the router has logged which one and why
		case result != nil:
			next = result.Provider
			guessed := result.Confidence > 0 && result.Confidence < sureEnough // 0: the recogniser does not say
			if strings.TrimSpace(result.Text) != "" && !guessed {
				outcome = "recognized"
				return result
			}
		}
	}
	if ctx.Err() != nil {
		outcome = "cancelled"
		return nil
	}
	if p.speaksAgain() {
		outcome = "speaks_again"
		return nil
	}
	if p.notUnderstood >= maxNotUnderstood {
		outcome = "told_before"
		return nil
	}
	p.notUnderstood++
	outcome = "told"
	locale, _, _ := p.currentInstructionSnapshot()
	reply := notUnderstoodReply(localization.Text(locale, localization.VoiceAgentTurnNotUnderstood))
	if err := p.runTurn(parent, ctx, turnSeq, reply, "", true); err != nil && ctx.Err() == nil && parent.Err() == nil {
		outcome = "reply_failed"
		p.emitError(turnFailureCode(err))
	}
	return nil
}

// speaksAgain reports whether the person has gone on talking since the turn was taken: what they say now is answered,
// and a sentence about the turn before would only talk over it.
func (p *Provider) speaksAgain() bool {
	p.mu.Lock()
	if p.lastSoundAt.IsZero() {
		p.mu.Unlock()
		return false
	}
	pcm, room := p.buffer[min(p.heardFrom, len(p.buffer)):], p.room.reference(p.cfg.SilenceRMSThreshold)
	p.mu.Unlock()
	_, voiced := clearVoice(pcm, room*clearOverRoom) // the buffer only ever grows behind pcm
	return voiced
}

// notUnderstoodReply answers a turn without words. It is an [Agent] so that the sentence takes the way of every reply:
// spoken, shown, and ended by a voice over it.
type notUnderstoodReply string

func (r notUnderstoodReply) Run(context.Context, AgentInput) (AgentOutput, error) {
	return AgentOutput{Text: string(r), Action: "display"}, nil
}

func (r notUnderstoodReply) Stream(ctx context.Context, input AgentInput, emit func(delta string) error) (AgentOutput, error) {
	if err := emit(string(r)); err != nil {
		return AgentOutput{}, err
	}
	return r.Run(ctx, input)
}

const (
	pitchRate      = 8000 // enough for the pitch of a voice, at a quarter of the work
	pitchHop       = pitchRate * 20 / 1000
	pitchWindow    = pitchRate * 30 / 1000
	pitchLongest   = pitchRate / 75  // the lowest voice, in samples per period
	pitchShortest  = pitchRate / 500 // the highest
	pitchClearness = 0.6             // how much of a voiced sound repeats itself from one period to the next
	pitchHeld      = 0.006           // how little a held note moves within a hop (a tenth of a semitone)
	pitchGlides    = 0.12            // how much a voice moves within a hop; more is another sound
)

// clearVoice returns the loudest 20 ms of a turn and whether somebody clearly speaks in it, louder than level.
// Loud alone is not enough: a door, steps or a tap have no pitch, and the chime of a device, music or a motor hold
// theirs. The pitch of somebody who speaks glides nearly all the time.
func clearVoice(pcm []byte, level float64) (loudest float64, voiced bool) {
	samples := make([]float64, len(pcm)/4)
	for i := range samples {
		a := int16(uint16(pcm[4*i]) | uint16(pcm[4*i+1])<<8)   //nolint:gosec // reinterprets the bits of a sample
		b := int16(uint16(pcm[4*i+2]) | uint16(pcm[4*i+3])<<8) //nolint:gosec // reinterprets the bits of a sample
		samples[i] = (float64(a) + float64(b)) / 2 / 32768
	}
	glides, held, last := 0, 0, 0.0
	for at := 0; at+pitchHop <= len(samples); at += pitchHop {
		rms := ChunkRMS(pcm[4*at : 4*(at+pitchHop)])
		loudest = max(loudest, rms)
		period := 0.0
		if rms > level && at+pitchWindow+pitchLongest < len(samples) {
			period = pitchPeriod(samples[at:])
		}
		if period > 0 && last > 0 {
			switch moved := math.Abs(math.Log(period / last)); {
			case moved < pitchHeld:
				held++
			case moved < pitchGlides:
				glides++
			}
		}
		last = period
	}
	return loudest, glides > held && glides*pitchHop*1000/pitchRate >= clearVoiceMs
}

// pitchPeriod returns after how many samples the sound at the start of x repeats itself, 0 when it does not or does
// so faster than a voice.
func pitchPeriod(x []float64) float64 {
	var fits [pitchLongest + 2]float64
	best := 0.0
	for lag := 1; lag < len(fits); lag++ {
		var product, here, there float64
		for i := range pitchWindow {
			product += x[i] * x[i+lag]
			here += x[i] * x[i]
			there += x[i+lag] * x[i+lag]
		}
		if here > 0 && there > 0 {
			fits[lag] = product / math.Sqrt(here*there)
		}
		if lag >= pitchShortest {
			best = max(best, fits[lag])
		}
	}
	if best < pitchClearness {
		return 0
	}
	// Every sound fits itself after a sample or two, and again after two, three and more periods. Its period is the
	// first good fit past the first bad one.
	lag := 1
	for lag <= pitchLongest && fits[lag] > best/2 {
		lag++
	}
	for lag <= pitchLongest && (fits[lag] < best*0.9 || fits[lag+1] > fits[lag]) {
		lag++
	}
	if lag < pitchShortest || lag > pitchLongest {
		return 0
	}
	before, peak, after := fits[lag-1], fits[lag], fits[lag+1]
	if bend := before - 2*peak + after; bend < 0 { // between the samples lies the top of a parabola
		return float64(lag) + max(-0.5, min(0.5, (before-after)/(2*bend)))
	}
	return float64(lag)
}
