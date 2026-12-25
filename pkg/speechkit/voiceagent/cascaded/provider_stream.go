package cascaded

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/tts"
)

// StreamingAgent is an optional [Agent] extension. An agent that implements it
// hands over its answer while it is still being produced, and the provider
// speaks the answer sentence by sentence: the first audio no longer waits for
// the whole reply or for the synthesis of the whole reply. emit receives each
// answer delta in order; returning an error from emit aborts the turn. The
// returned [AgentOutput] carries the complete answer.
type StreamingAgent interface {
	Agent
	Stream(ctx context.Context, input AgentInput, emit func(delta string) error) (AgentOutput, error)
}

const (
	// speechLookahead bounds how many sentences are synthesized but not yet
	// played, so a long answer never piles up its whole audio in memory.
	speechLookahead = 3
	// minFirstClauseRunes lets the first spoken piece of a turn end at a clause
	// boundary (comma, semicolon, colon) once it is this long, which starts the
	// first audio earlier than waiting for a full sentence.
	minFirstClauseRunes = 28
	// minSegmentRunes keeps a very short sentence ("Ja.") joined to the next one.
	minSegmentRunes = 12
	// minFirstSegmentRunes is the shorter bound for the first piece of a turn ("Gerne!", "Hallo!", "Klar."): the first
	// audio should not wait for the second sentence only because the opening word is short.
	minFirstSegmentRunes = 5
	// maxSegmentRunes forces a split of a sentence that never ends.
	maxSegmentRunes = 220
	// sentenceIdleFlush is how long a sentence whose full stop ends the buffer waits for the next delta. A
	// streaming model sends its next token well within it, so "am 3." still waits for "Mai"; an agent that has
	// finished speaking but not yet closed its stream (guards, memory, timings) no longer holds the sentence
	// until the stream ends, which cost a one-sentence answer 0.6 to 1.8 s before its first audio.
	sentenceIdleFlush = 300 * time.Millisecond
	// segmentAudioChunks bounds the streamed audio buffered per sentence that is synthesized ahead of playback.
	segmentAudioChunks = 256
	// ttsPreconnectTimeout bounds the connection the turn opens to the speech provider while the agent thinks.
	ttsPreconnectTimeout = 10 * time.Second
)

// spokenSegment is one sentence on its way to the speaker: its text is already
// out as a transcript, its audio arrives on audio.
type spokenSegment struct {
	text  string
	audio chan segmentAudio
}

type segmentAudio struct {
	pcm []byte
	err error
}

// runStreamedTurn runs one agent turn with a streaming agent: transcript text
// leaves per sentence as it is complete, synthesis of the next sentences runs
// while the previous one plays, and audio frames follow in order.
func (p *Provider) runStreamedTurn(ctx context.Context, turnSeq uint64, agent StreamingAgent, userText string, input AgentInput, locale, voice string, timing *turnTiming) error {
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The agent thinks for seconds before its first text; the speech provider's connection opens meanwhile, so the
	// first sentence does not pay TCP and TLS setup (330 to 400 ms to Aura) before its audio.
	if pre, ok := p.tts.(tts.Preconnector); ok {
		go func() {
			defer p.recoverGoroutine("ttsPreconnect")
			warmCtx, stop := context.WithTimeout(turnCtx, ttsPreconnectTimeout)
			defer stop()
			pre.Preconnect(warmCtx)
		}()
	}

	segments := make(chan *spokenSegment, speechLookahead+1)
	slots := make(chan struct{}, speechLookahead)
	played := make(chan error, 1)
	go func() { played <- p.playSegments(turnCtx, turnSeq, segments, slots, timing) }()

	var spoken strings.Builder
	splitter := &sentenceSplitter{}
	// mu serialises the splitter and submit between the agent's deltas and the idle flush.
	var (
		mu         sync.Mutex
		idle       *time.Timer
		generation uint64
		flushErr   error
		submitted  bool
		// spec is the first sentence, synthesized while its full stop waits for the idle flush: its audio is ready
		// when the sentence is confirmed instead of starting only then. A continuation drops it unplayed.
		spec       *spokenSegment
		specStop   context.CancelFunc
		adoptedEnd context.CancelFunc
	)
	defer func() {
		if specStop != nil {
			specStop()
		}
		if adoptedEnd != nil {
			adoptedEnd()
		}
	}()
	dropSpeculation := func() {
		if specStop != nil {
			specStop()
		}
		spec, specStop = nil, nil
	}
	speculate := func(text string) {
		if spec != nil && spec.text == text {
			return
		}
		dropSpeculation()
		specCtx, stop := context.WithCancel(turnCtx)
		spec, specStop = &spokenSegment{text: text, audio: make(chan segmentAudio, segmentAudioChunks)}, stop
		go p.synthesizeSegment(specCtx, spec, locale, voice)
	}
	var submit func(text string) error
	armIdleFlush := func() {
		if idle != nil {
			idle.Stop()
		}
		if !splitter.EndsWithSentence() {
			dropSpeculation()
			return
		}
		if !submitted {
			speculate(splitter.Ended())
		}
		armed := generation
		idle = time.AfterFunc(sentenceIdleFlush, func() {
			mu.Lock()
			defer mu.Unlock()
			if armed != generation || flushErr != nil {
				return
			}
			if piece := splitter.TakeEnded(); piece != "" {
				flushErr = submit(piece)
			}
		})
	}
	submit = func(text string) error {
		text = strings.TrimSpace(text)
		if text == "" {
			return nil
		}
		select {
		case slots <- struct{}{}:
		case <-turnCtx.Done():
			return turnCtx.Err()
		}
		timing.mark("agent_first_delta_ms")
		var seg *spokenSegment
		if spec != nil && spec.text == text {
			seg, adoptedEnd = spec, specStop
			spec, specStop = nil, nil
		} else {
			dropSpeculation()
			seg = &spokenSegment{text: text, audio: make(chan segmentAudio, segmentAudioChunks)}
			go p.synthesizeSegment(turnCtx, seg, locale, voice)
		}
		submitted = true
		select {
		case segments <- seg:
		case <-turnCtx.Done():
			return turnCtx.Err()
		}
		if spoken.Len() > 0 {
			spoken.WriteByte(' ')
		}
		spoken.WriteString(text)
		// The text leaves with the sentence, ahead of its audio.
		select {
		case p.messages <- &Message{OutputTranscript: text, OutputTranscriptDone: true}:
		case <-p.closedCh:
			return ErrClosed
		case <-turnCtx.Done():
			return turnCtx.Err()
		}
		return nil
	}

	out, agentErr := agent.Stream(turnCtx, input, func(delta string) error {
		mu.Lock()
		defer mu.Unlock()
		generation++
		if flushErr != nil {
			return flushErr
		}
		if strings.TrimSpace(delta) != "" {
			timing.mark("first_text_ms")
		}
		for _, sentence := range splitter.Push(delta) {
			if err := submit(sentence); err != nil {
				return err
			}
		}
		armIdleFlush()
		return nil
	})
	mu.Lock()
	generation++
	if idle != nil {
		idle.Stop()
	}
	if agentErr == nil {
		agentErr = flushErr
	}
	if agentErr == nil {
		agentErr = submit(splitter.Flush())
	}
	dropSpeculation()
	mu.Unlock()
	timing.mark("agent_ms")
	close(segments)
	// Wait for anything already handed to the speaker to finish playing out.
	playErr := <-played
	if agentErr != nil {
		return fmt.Errorf("agent: %w", agentErr)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	answer := strings.TrimSpace(out.Text)
	if answer == "" {
		answer = spoken.String()
	}
	if answer != "" {
		p.appendHistory(userText, answer)
	}
	return playErr
}

func (p *Provider) synthesizeSegment(ctx context.Context, seg *spokenSegment, locale, voice string) {
	defer close(seg.audio)
	opts := tts.SynthesizeOpts{
		Locale: locale,
		Voice:  voice,
		Speed:  p.cfg.TTSSpeed,
		Format: p.cfg.TTSFormat,
	}
	if streamer, ok := p.tts.(pcmStreamTTS); ok {
		// The sentence plays while the provider is still synthesizing it: about 0.6 s to the first audio instead of
		// the 1.3 s a whole Aura sentence takes to arrive.
		streamed, err := streamer.streamPCM(ctx, seg.text, opts, func(pcm []byte) error {
			select {
			case seg.audio <- segmentAudio{pcm: pcm}:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		if err != nil {
			select {
			case seg.audio <- segmentAudio{err: err}:
			case <-ctx.Done():
			}
		}
		if streamed || err != nil {
			return
		}
	}
	result, err := p.tts.Synthesize(ctx, seg.text, opts)
	if err != nil {
		seg.audio <- segmentAudio{err: err}
		return
	}
	if result == nil {
		return
	}
	seg.audio <- segmentAudio{pcm: result.Audio}
}

// playSegments emits the audio of each segment in order, a streamed segment
// chunk by chunk as it arrives. It drains the queue after a failure so no
// submit is left blocked.
func (p *Provider) playSegments(ctx context.Context, turnSeq uint64, segments <-chan *spokenSegment, slots <-chan struct{}, timing *turnTiming) error {
	var failure error
	for seg := range segments {
		if failure != nil {
			<-slots
			continue
		}
		released := false
		release := func() {
			if !released {
				released = true
				<-slots
			}
		}
		for failure == nil {
			var audio segmentAudio
			var open bool
			select {
			case audio, open = <-seg.audio:
			case <-ctx.Done():
				failure = ctx.Err()
			}
			// The sentence left the lookahead once its audio started (or ended): the next one may synthesize.
			release()
			if failure != nil || !open {
				break
			}
			if audio.err != nil {
				failure = fmt.Errorf("tts: %w", audio.err)
				break
			}
			for _, frag := range ChunkAudio(audio.pcm, 8192) {
				if len(frag) == 0 {
					continue
				}
				timing.mark("first_audio_ms")
				if err := p.enqueueAudio(ctx, &Message{Audio: frag, turnSeq: turnSeq}); err != nil {
					if err == ErrClosed {
						return nil
					}
					failure = err
					break
				}
			}
		}
		release()
	}
	return failure
}

// sentenceSplitter cuts a stream of answer deltas into speakable pieces. A
// piece ends at a sentence terminator followed by whitespace; the first piece
// of a turn may also end at a clause boundary so speech starts sooner. A
// terminator at the very end of the buffer waits for the next delta, because
// "3." or "z." may continue.
type sentenceSplitter struct {
	buf     []rune
	emitted bool
}

// Push adds a delta and returns the pieces that are complete.
func (s *sentenceSplitter) Push(delta string) []string {
	s.buf = append(s.buf, []rune(delta)...)
	var out []string
	for {
		cut := s.boundary()
		if cut <= 0 {
			return out
		}
		piece := strings.TrimSpace(string(s.buf[:cut]))
		s.buf = s.buf[cut:]
		if piece == "" {
			continue
		}
		out = append(out, piece)
		s.emitted = true
	}
}

// EndsWithSentence reports whether the buffer holds one speakable piece that a full stop ends, which
// [sentenceSplitter.Push] keeps back because the next delta could still continue it ("3." before "Mai").
func (s *sentenceSplitter) EndsWithSentence() bool {
	last := len(s.buf) - 1
	return last >= 0 && s.buf[last] == '.' && !s.abbreviation(last) && s.speakable(last)
}

// Ended returns the piece [sentenceSplitter.TakeEnded] would return, without taking it.
func (s *sentenceSplitter) Ended() string {
	if !s.EndsWithSentence() {
		return ""
	}
	return strings.TrimSpace(string(s.buf))
}

// TakeEnded returns the piece [sentenceSplitter.EndsWithSentence] reported, once no delta continued it.
func (s *sentenceSplitter) TakeEnded() string {
	if !s.EndsWithSentence() {
		return ""
	}
	s.emitted = true
	return s.Flush()
}

// Flush returns what is left at the end of the answer.
func (s *sentenceSplitter) Flush() string {
	rest := strings.TrimSpace(string(s.buf))
	s.buf = nil
	return rest
}

// boundary returns the rune index after which the buffer can be cut, or 0.
func (s *sentenceSplitter) boundary() int {
	for i := 0; i < len(s.buf); i++ {
		r := s.buf[i]
		switch {
		case r == '\n':
			if s.speakable(i) {
				return i + 1
			}
		case r == '.' || r == '!' || r == '?' || r == '…':
			if i+1 >= len(s.buf) {
				// A full stop at the very end of the buffer may continue ("3.", "z."), so it waits for the next delta.
				// "!", "?" and "…" cannot, so a speakable piece leaves at once instead of waiting for the next delta
				// or for the end of the answer.
				if r != '.' && s.speakable(i) {
					return i + 1
				}
				continue
			}
			if !unicode.IsSpace(s.buf[i+1]) {
				continue
			}
			if r == '.' && s.abbreviation(i) {
				continue
			}
			if s.speakable(i) {
				return i + 1
			}
		case !s.emitted && (r == ',' || r == ';' || r == ':'):
			if i+1 < len(s.buf) && unicode.IsSpace(s.buf[i+1]) && i+1 >= minFirstClauseRunes {
				return i + 1
			}
		}
	}
	if len(s.buf) >= maxSegmentRunes {
		cut := len(s.buf)
		for i := len(s.buf) - 1; i > maxSegmentRunes/2; i-- {
			if unicode.IsSpace(s.buf[i]) {
				cut = i + 1
				break
			}
		}
		return cut
	}
	return 0
}

// speakable reports whether the text up to index end is long enough to stand
// as its own spoken piece.
func (s *sentenceSplitter) speakable(end int) bool {
	threshold := minSegmentRunes
	if !s.emitted {
		threshold = minFirstSegmentRunes
	}
	return utf8.RuneCountInString(strings.TrimSpace(string(s.buf[:end+1]))) >= threshold
}

var spokenAbbreviations = map[string]struct{}{
	"z": {}, "b": {}, "d": {}, "h": {}, "u": {}, "a": {}, "e": {}, "g": {}, "i": {}, "o": {},
	"ca": {}, "bzw": {}, "usw": {}, "etc": {}, "vgl": {}, "evtl": {}, "ggf": {}, "inkl": {}, "max": {}, "min": {},
	"nr": {}, "tel": {}, "dr": {}, "prof": {}, "hr": {}, "fr": {}, "mr": {}, "mrs": {}, "ms": {}, "st": {}, "vs": {},
}

// abbreviation reports whether the full stop at index dot ends an
// abbreviation or an ordinal number rather than a sentence.
func (s *sentenceSplitter) abbreviation(dot int) bool {
	start := dot
	for start > 0 && !unicode.IsSpace(s.buf[start-1]) {
		start--
	}
	token := strings.ToLower(string(s.buf[start:dot]))
	if token == "" {
		return false
	}
	if _, ok := spokenAbbreviations[token]; ok {
		return true
	}
	// An ordinal or a short number before the stop: "am 3. Mai", "Punkt 2.".
	digits := 0
	for _, r := range token {
		if !unicode.IsDigit(r) {
			return false
		}
		digits++
	}
	return digits <= 2
}
