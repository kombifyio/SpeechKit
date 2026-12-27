//go:build linux

package voiceagent

// Two-stage wake word check. Devices run their wake word detector at a low
// cutoff and nominate a candidate; the start frame carries it and the device
// sends its pre-roll plus the following speech once the server reports state
// "verifying". The server transcribes the first seconds (no provider
// retention) and looks for the phrase.
//
// A candidate the device already cued (its chime, its light) always goes on;
// the check then only cuts the phrase off the request. A silent candidate
// was not cued: the device chimes when wake_verified arrives, and a candidate
// without the phrase ends unnoticed (wake_rejected).

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/coder/websocket"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/cascaded"
)

const (
	wakePCMBytesPerSecond = 16000 * 2
	// The first look takes 2 s: the pre-roll with the phrase and the first
	// words after it. Devices send their buffer at once, so it arrives
	// quickly. Without a match the last look takes 3 s.
	wakeVerifyFirstBytes = 2 * wakePCMBytesPerSecond
	wakeVerifyAudioBytes = 3 * wakePCMBytesPerSecond
	wakeVerifyMinBytes   = wakePCMBytesPerSecond / 2
	wakeCollectTimeout   = 6 * time.Second
	wakeVerifyTimeout    = 4 * time.Second
	// wakeLeadMarginBytes is the audio kept before the phrase when it is
	// recognised with the request (cascaded.WakeStart.Lead): word times are good
	// to about 100 ms.
	wakeLeadMarginBytes = 3 * wakePCMBytesPerSecond / 10
)

// WakeVerifier decides whether pcm (16 kHz S16LE mono) starts with the
// candidate phrase.
type WakeVerifier interface {
	VerifyWake(ctx context.Context, pcm []byte, phrase, locale string) (WakeVerdict, error)
}

// WakeVerdict is the second-stage decision.
type WakeVerdict struct {
	Accepted bool
	// Phrase is the canonical phrase id that matched.
	Phrase string
	// TrimBytes is the audio up to the end of the phrase. It is not replayed
	// to the provider, so the agent hears the request, not the wake word.
	TrimBytes int
	// PhraseBytes is where the phrase begins, when TrimBytes is set.
	PhraseBytes int
	// Stage names the verifier that decided ("local" or "cloud"); empty for
	// a verifier that does not say.
	Stage string
	// Weak marks an accept that rests on a weak word alone (see
	// WakePhrase.Weak). A verifier with a second stage treats it as
	// undecided.
	Weak bool
	// Undecided asks the adapter to collect the full window and call the
	// verifier's VerifyWakeCloud: the first pass could not decide.
	Undecided bool
	// through counts the transcript's words up to the end of the matched
	// phrase (stripWakeWords).
	through int
}

// wakeStripper is a WakeVerifier that removes the phrase it verified from a
// transcript: a request is recognised with the phrase in front, and the agent
// gets it without.
type wakeStripper interface {
	StripWake(text, phrase string) string
}

// wakeStripLeadWords bounds where the phrase may begin in a transcript: its
// audio starts shortly before the phrase, so the phrase leads it, and a later
// word that only resembles it stays in the request.
const wakeStripLeadWords = 2

// stripWakeWords removes the words up to the end of the phrase rule matches
// near the start of text; text without the phrase comes back unchanged.
func stripWakeWords(text, id string, rule wakeRule) string {
	rule.leadWords = wakeStripLeadWords
	match := matchWake(id, rule, &stt.Result{Text: text})
	if !match.Accepted || match.through <= 0 {
		return text
	}
	fields := strings.Fields(text)
	if match.through >= len(fields) {
		return ""
	}
	return strings.TrimLeftFunc(strings.Join(fields[match.through:], " "), func(r rune) bool {
		return unicode.IsPunct(r) || unicode.IsSpace(r)
	})
}

// StripWake removes the verified phrase from a transcript (wakeStripper).
func (v *sttWakeVerifier) StripWake(text, phrase string) string {
	id, spec := v.phraseFor(phrase)
	if len(spec.Cores) == 0 {
		return text
	}
	return stripWakeWords(text, id, wakeRule{cores: spec.Cores, heard: spec.Heard, fuzzy: true})
}

// Heard reports a decided match.
func (v WakeVerdict) Heard() bool { return v.Accepted && !v.Undecided }

// wakeStaged is a verifier whose first pass may hand over to a second one
// that needs more audio. WakeWindowBytes is asked when the audio is
// collected, so a first pass that is known to be unavailable asks for the
// second pass's window at once.
type wakeStaged interface {
	WakeWindowBytes() int
	VerifyWakeCloud(ctx context.Context, pcm []byte, phrase, locale string) (WakeVerdict, error)
}

// wakeTranscriber is the batch STT the verifier needs (Deepgram in
// production, a fake in tests).
type wakeTranscriber interface {
	Transcribe(ctx context.Context, audio []byte, opts stt.TranscribeOpts) (*stt.Result, error)
}

type sttWakeVerifier struct {
	stt      wakeTranscriber
	phrases  map[string]WakePhrase
	keyterms []string
}

// NewSTTWakeVerifier verifies wake candidates with batch transcriptions of
// the first seconds and a tolerant phrase match. The transcriber must not
// retain audio (Deepgram: the training opt-out on every request). keyterms bias the recognition towards
// the deployment's wake words.
func NewSTTWakeVerifier(t wakeTranscriber, phrases map[string]WakePhrase, keyterms []string) WakeVerifier {
	if t == nil {
		return nil
	}
	norm := make(map[string]WakePhrase, len(phrases))
	for id, p := range phrases {
		n := WakePhrase{Codes: p.Codes, Weak: p.Weak, Heard: p.Heard}
		for _, c := range p.Cores {
			n.Cores = append(n.Cores, normalizeWakeWord(c))
		}
		norm[strings.ToLower(strings.TrimSpace(id))] = n
	}
	return &sttWakeVerifier{stt: t, phrases: norm, keyterms: keyterms}
}

// WakePhrase describes how the second stage recognises one phrase. The
// deployment supplies its phrases ([voice_agent.wake] in the server config);
// a phrase id without an entry falls back to its last word as the core.
//
// Cores is the distinctive word as recognition writes it with keyterm
// bias. The greeting is not checked: German recognition turns "Hey" into
// "Herr" or "Hee", and stage one already heard the whole phrase. Words of
// five letters or fewer must match exactly; longer ones may differ by
// about one letter in four.
//
// Heard lists how recognition writes a coined name when the room is noisy or
// the speaker is far away: "Kombi frei", "Combi 5" or "Comdifi" for
// "kombify", "Hey Curry" for "Hey Kubi". Each pattern must cover one to three
// whole words among the first six (normalized, joined by a space). The device
// already heard the phrase in the same audio, so the patterns may be wide;
// they must leave everyday sentences ("Der Kombi fährt wieder") alone.
//
// Codes are Cologne phonetic codes accepted like a core, for a recognition
// that spells the word freely (the on-box Parakeet path takes no bias, so it
// writes "kombify" as "Combify", "Compify" or "Kombi Fi"). A code matches
// single words and joins of up to 9 letters, not longer joins: "come buy
// five" reaches the same code as "kombify" and must not pass.
type WakePhrase struct {
	Cores []string
	Heard []*regexp.Regexp
	Codes []string
	// Weak words match only as the very first word of the audio. Recognition
	// often drops the unstressed end of a coined name ("Kombify" heard as
	// "Combi"); a real word like "Kombi" is common, so it passes only where
	// the phrase leads the audio, not anywhere in the first words.
	Weak []string
}

// CompileWakeHeard compiles a deployment's heard_as patterns. Each pattern is
// anchored to whole words here; an invalid one is reported and left out, so a
// typo never switches the wake check off.
func CompileWakeHeard(phrase string, patterns []string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range patterns {
		re, err := regexp.Compile("^(?:" + p + ")$")
		if err != nil {
			slog.Error("voiceagent: wake pattern ignored", "phrase", phrase, "pattern", p, "err", err)
			continue
		}
		out = append(out, re)
	}
	return out
}

// wakeLanguages transcribes in the session language and in Deepgram's
// code-switching "multi" model at the same time; either match counts.
// English phrases inside German speech (and the reverse) need both.
func wakeLanguages(locale string) []string {
	lang := strings.ToLower(strings.TrimSpace(locale))
	if i := strings.IndexAny(lang, "-_"); i > 0 {
		lang = lang[:i]
	}
	if lang == "" || lang == "multi" {
		lang = "de"
	}
	return []string{lang, "multi"}
}

func (v *sttWakeVerifier) phraseFor(phrase string) (string, WakePhrase) {
	id := strings.ToLower(strings.TrimSpace(phrase))
	if p, ok := v.phrases[id]; ok && len(p.Cores) > 0 {
		return id, p
	}
	fields := strings.Fields(strings.ReplaceAll(id, "_", " "))
	if len(fields) == 0 {
		return id, WakePhrase{}
	}
	return id, WakePhrase{Cores: []string{normalizeWakeWord(fields[len(fields)-1])}}
}

// wakeStageCloud marks a verdict of the cloud recognition.
const wakeStageCloud = "cloud"

// WakeWindowBytes is the audio of the first look.
func (v *sttWakeVerifier) WakeWindowBytes() int { return wakeVerifyFirstBytes }

// VerifyWake looks for the phrase in the audio collected so far. Without a
// match on less than the full window it is undecided.
func (v *sttWakeVerifier) VerifyWake(ctx context.Context, pcm []byte, phrase, locale string) (WakeVerdict, error) {
	verdict, err := v.VerifyWakeCloud(ctx, pcm, phrase, locale)
	if err == nil && !verdict.Accepted && len(pcm) < wakeVerifyAudioBytes {
		verdict.Undecided = true
	}
	return verdict, err
}

// VerifyWakeCloud decides on the audio it is given: both recognitions run at
// the same time and the first match counts.
func (v *sttWakeVerifier) VerifyWakeCloud(ctx context.Context, pcm []byte, phrase, locale string) (WakeVerdict, error) {
	if len(pcm) > wakeVerifyAudioBytes {
		pcm = pcm[:wakeVerifyAudioBytes]
	}
	id, spec := v.phraseFor(phrase)
	personal := personalWakeFrom(ctx)
	if len(spec.Cores) == 0 && personal.empty() {
		return WakeVerdict{Phrase: id}, nil
	}
	rule := personal.extend(wakeRule{cores: spec.Cores, heard: spec.Heard, fuzzy: true})
	type result struct {
		match WakeVerdict
		err   error
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	languages := wakeLanguages(locale)
	results := make(chan result, len(languages))
	for _, lang := range languages {
		go func() {
			res, err := v.stt.Transcribe(ctx, pcm, stt.TranscribeOpts{Language: lang, Keyterms: v.keyterms})
			if err == nil && res == nil {
				err = errors.New("voiceagent: empty wake transcription")
			}
			if err != nil {
				results <- result{err: err}
				return
			}
			results <- result{match: matchWake(id, rule, res)}
		}()
	}
	var firstErr error
	for range languages {
		r := <-results
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			continue
		}
		if r.match.Accepted {
			r.match.Stage = wakeStageCloud
			return r.match, nil
		}
	}
	// Without a match, one failed pass leaves the question open: the other
	// language may be the one that was spoken.
	if firstErr != nil {
		return WakeVerdict{}, firstErr
	}
	return WakeVerdict{Phrase: id, Stage: wakeStageCloud}, nil
}

// normalizeWakeWord lowercases, folds umlauts and drops everything but
// letters and digits.
func normalizeWakeWord(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch r {
		case 'ä':
			b.WriteString("ae")
		case 'ö':
			b.WriteString("oe")
		case 'ü':
			b.WriteString("ue")
		case 'ß':
			b.WriteString("ss")
		default:
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// wakeSimilar is a normalized Levenshtein similarity of two letter strings.
func wakeSimilar(a, b string) float64 {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 || len(rb) == 0 {
		return 0
	}
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	longest := max(len(ra), len(rb))
	return 1 - float64(prev[len(rb)])/float64(longest)
}

const (
	wakeMatchThreshold = 0.75
	wakeExactMaxLen    = 5
)

// wakeCoreMatches compares a candidate with the cores. Only a single word
// may differ from a core; words joined across a split must match exactly,
// otherwise a short word plus the next word passes for a longer core.
func wakeCoreMatches(candidate string, cores []string, joined, fuzzy bool) bool {
	for _, core := range cores {
		if candidate == core {
			return true
		}
		if fuzzy && !joined && len(core) > wakeExactMaxLen && wakeSimilar(candidate, core) >= wakeMatchThreshold {
			return true
		}
	}
	return false
}

// wakeCodeMaxLetters bounds the letters a phonetic code may match.
const wakeCodeMaxLetters = 9

func wakeCodeMatches(candidate string, codes []string, minLetters int) bool {
	if n := len([]rune(candidate)); len(codes) == 0 || n > wakeCodeMaxLetters || n < minLetters {
		return false
	}
	code := colognePhonetic(candidate)
	for _, c := range codes {
		if code == c {
			return true
		}
	}
	return false
}

// colognePhonetic is the Kölner Phonetik code of a normalized word (letters
// a-z after normalizeWakeWord): adjacent duplicates collapse and zeros are
// dropped except at the start, which is then trimmed too.
func colognePhonetic(w string) string {
	r := []rune(w)
	var out []byte
	at := func(i int) rune {
		if i < 0 || i >= len(r) {
			return 0
		}
		return r[i]
	}
	for i, c := range r {
		prev, next := at(i-1), at(i+1)
		var d byte
		switch c {
		case 'a', 'e', 'i', 'j', 'o', 'u', 'y':
			d = '0'
		case 'h':
			continue
		case 'b':
			d = '1'
		case 'p':
			d = '1'
			if next == 'h' {
				d = '3'
			}
		case 'd', 't':
			d = '2'
			if strings.ContainsRune("csz", next) {
				d = '8'
			}
		case 'f', 'v', 'w':
			d = '3'
		case 'g', 'k', 'q':
			d = '4'
		case 'c':
			switch {
			case i == 0 && strings.ContainsRune("ahkloqrux", next):
				d = '4'
			case i > 0 && strings.ContainsRune("ahkoqux", next) && !strings.ContainsRune("sz", prev):
				d = '4'
			default:
				d = '8'
			}
		case 'x':
			if strings.ContainsRune("ckq", prev) {
				d = '8'
			} else {
				out = append(out, '4')
				d = '8'
			}
		case 'l':
			d = '5'
		case 'm', 'n':
			d = '6'
		case 'r':
			d = '7'
		case 's', 'z':
			d = '8'
		default:
			continue
		}
		if len(out) > 0 && out[len(out)-1] == d {
			continue
		}
		out = append(out, d)
	}
	var b strings.Builder
	for _, d := range out {
		if d != '0' {
			b.WriteByte(d)
		}
	}
	return b.String()
}

// wakeRule is what matchWake looks for. fuzzy admits cores that differ by
// about a letter in four; the local path lists the spellings it accepts and
// matches them exactly, because near words like "Kombinat" sit within that
// distance of a long spelling such as "kombifai".
type wakeRule struct {
	cores, codes, weak []string
	heard              []*regexp.Regexp
	// personal are the session owner's own spellings (personalWake),
	// matched by equality of the normalized words among the first five.
	personal []string
	fuzzy    bool
	// leadWords bounds where the phrase may begin (0: the first six words).
	leadWords int
	// codeMinLetters is the shortest word a code may match. The local rule sets
	// 6: "Kampf" has the same Cologne code (4613) as "kombify".
	codeMinLetters int
	// singleWordCodes matches codes against one word only. The local rule
	// sets it: "Kombi wie" joins to "kombiwie", which has the code of
	// "kombify" (4613).
	singleWordCodes bool
}

func wakeHeardMatches(words string, patterns []*regexp.Regexp) bool {
	for _, re := range patterns {
		if re.MatchString(words) {
			return true
		}
	}
	return false
}

// wakePCMBytes is the audio up to ms, 0 for a word without times.
func wakePCMBytes(ms int64) int {
	return int(max(0, ms)*wakePCMBytesPerSecond/1000) &^ 1
}

// matchWake looks for one of the rule's cores among the first words of the
// transcript, also split over up to three words.
func matchWake(id string, rule wakeRule, res *stt.Result) WakeVerdict {
	cores, codes, weak := rule.cores, rule.codes, rule.weak
	type word struct {
		text           string
		startMs, endMs int64
		field          int // index of the word in res.Words or in the fields of res.Text
	}
	var words []word
	if len(res.Words) > 0 {
		for i, w := range res.Words {
			if t := normalizeWakeWord(w.Text); t != "" {
				words = append(words, word{text: t, startMs: w.StartMs, endMs: w.EndMs, field: i})
			}
		}
	} else {
		for i, f := range strings.Fields(res.Text) {
			if t := normalizeWakeWord(f); t != "" {
				words = append(words, word{text: t, endMs: -1, field: i})
			}
		}
	}
	// The phrase sits at the start of the audio, after the pre-roll; a few
	// leading words of background speech are tolerated.
	const heardWords = 5
	searchWords := 6
	if rule.leadWords > 0 {
		searchWords = rule.leadWords
	}
	for start := 0; start < len(words) && start < searchWords; start++ {
		var joined strings.Builder
		spaced := ""
		for n := 1; n <= 3 && start+n <= len(words); n++ {
			text := words[start+n-1].text
			joined.WriteString(text)
			spaced = strings.TrimSpace(spaced + " " + text)
			codeMatch := (n == 1 || !rule.singleWordCodes) && wakeCodeMatches(joined.String(), codes, rule.codeMinLetters)
			if !wakeCoreMatches(joined.String(), cores, n > 1, rule.fuzzy) && !codeMatch &&
				(start >= heardWords || (!wakeHeardMatches(spaced, rule.heard) && !wakePersonalMatches(spaced, rule.personal))) {
				continue
			}
			return WakeVerdict{Accepted: true, Phrase: id, TrimBytes: wakePCMBytes(words[start+n-1].endMs), PhraseBytes: wakePCMBytes(words[start].startMs), through: words[start+n-1].field + 1}
		}
	}
	if len(words) > 0 {
		for _, w := range weak {
			if words[0].text != w {
				continue
			}
			return WakeVerdict{Accepted: true, Phrase: id, TrimBytes: wakePCMBytes(words[0].endMs), PhraseBytes: wakePCMBytes(words[0].startMs), Weak: true, through: words[0].field + 1}
		}
	}
	return WakeVerdict{Phrase: id}
}

// wakeStarter is a provider that takes a verified wake turn as one: with the
// phrase's audio beside it and the device's pre-roll told apart (cascaded
// StartWake).
type wakeStarter interface {
	StartWake(start cascaded.WakeStart) bool
}

// wakeUplink is the candidate's audio: what the check has taken from the
// session's hold. It never leaves the server before the verdict except to the
// verifier. ended is set once the device committed the utterance: no more
// audio follows, and the provider must be told after the replay. stopped means
// the client ended the session.
type wakeUplink struct {
	pcm            []byte
	ended, stopped bool
}

// window is the first n bytes of the candidate.
func (in *wakeUplink) window(n int) []byte { return in.pcm[:min(n, len(in.pcm))] }

// collectWakeAudio takes uplink frames from the session's hold until it has
// target bytes or the device committed or ended the turn.
func (a *Adapter) collectWakeAudio(ctx context.Context, in *wakeUplink, target int) error {
	ctx, cancel := context.WithTimeout(ctx, wakeCollectTimeout)
	defer cancel()
	for len(in.pcm) < target && !in.ended && !in.stopped {
		frame, ok := a.uplinkHold.take(ctx)
		if !ok {
			if err := ctx.Err(); err != nil {
				return err
			}
			return errWakeUplinkClosed
		}
		if frame.typ == websocket.MessageBinary {
			in.pcm = append(in.pcm, frame.data...)
			continue
		}
		var env envelope
		if json.Unmarshal(frame.data, &env) == nil {
			in.ended = env.Type == MsgAudioEnd
			in.stopped = env.Type == MsgStop
		}
	}
	return nil
}

var errWakeTurnRefused = errors.New("voiceagent: the provider did not take the wake turn")

var errWakeUplinkClosed = errors.New("voiceagent: the device ended the session during the wake check")

// decideWake runs one verifier pass. It returns when the verifier's time is up
// or the device is gone, also when the verifier ignores its context: the
// session goes on without the pass and drops its late answer.
func (a *Adapter) decideWake(ctx context.Context, pcm []byte, decide func(context.Context, []byte) (WakeVerdict, error)) (WakeVerdict, error) {
	ctx, cancel := context.WithTimeout(ctx, wakeVerifyTimeout)
	defer cancel()
	type outcome struct {
		verdict WakeVerdict
		err     error
	}
	got := make(chan outcome, 1)
	go func() {
		verdict, err := decide(ctx, pcm)
		got <- outcome{verdict, err}
	}()
	select {
	case o := <-got:
		return o.verdict, o.err
	case <-ctx.Done():
		return WakeVerdict{}, ctx.Err()
	case <-a.uplinkHold.gone:
		return WakeVerdict{}, errWakeUplinkClosed
	}
}

// verifyWake runs the second stage and returns the audio to replay to the
// provider after Connect. ok is false when the session must end: the client
// stopped, its socket broke, or a silent candidate does not carry the phrase.
func (a *Adapter) verifyWake(ctx context.Context, start StartFrame) wakeCheckResult {
	in := &wakeUplink{pcm: make([]byte, 0, wakeVerifyAudioBytes+4096)}
	a.sendJSON(ctx, StateFrame{Type: MsgState, State: "verifying"})
	window := wakeVerifyAudioBytes
	staged, hasStages := a.WakeVerifier.(wakeStaged)
	if hasStages && staged.WakeWindowBytes() > 0 {
		window = staged.WakeWindowBytes()
	}
	if err := a.collectWakeAudio(ctx, in, window); err != nil || in.stopped {
		return wakeCheckResult{reason: "client"}
	}
	began := time.Now()
	// The owner's own calibration rides with the verifier's context only.
	personal := a.lookupPersonalWake(start.Wake.Phrase)
	verdict := WakeVerdict{Phrase: start.Wake.Phrase}
	var err error
	checked := false
	if first := in.window(window); len(first) >= wakeVerifyMinBytes {
		verdict, err = a.decideWake(ctx, first, func(ctx context.Context, pcm []byte) (WakeVerdict, error) {
			return a.WakeVerifier.VerifyWake(withPersonalWake(ctx, personal), pcm, start.Wake.Phrase, start.Locale)
		})
		if err == nil && verdict.Undecided && hasStages {
			// The first look could not decide: the last one gets the full
			// window. The same recognition on the same audio says the same.
			if readErr := a.collectWakeAudio(ctx, in, wakeVerifyAudioBytes); readErr != nil || in.stopped {
				return wakeCheckResult{reason: "client"}
			}
			if last := in.window(wakeVerifyAudioBytes); len(last) > len(first) || verdict.Stage != wakeStageCloud {
				verdict, err = a.decideWake(ctx, last, func(ctx context.Context, pcm []byte) (WakeVerdict, error) {
					return staged.VerifyWakeCloud(withPersonalWake(ctx, personal), pcm, start.Wake.Phrase, start.Locale)
				})
			}
		}
		if ctx.Err() != nil || a.uplinkHold.clientGone() {
			// Nobody is left to answer: the candidate ends here, never on the
			// verifier's fail-open path.
			return wakeCheckResult{reason: "client"}
		}
		if err != nil {
			slog.Warn("voiceagent: wake verification unavailable, the turn goes on without cutting the phrase", "phrase", start.Wake.Phrase, "ms", time.Since(began).Milliseconds(), "err", err)
			verdict = WakeVerdict{}
		} else {
			checked = true
		}
	}
	if verdict.Phrase == "" {
		verdict.Phrase = start.Wake.Phrase
	}
	matched := verdict.Heard()
	// Reject unmatched candidates whenever the verifier ran cleanly:
	// - silent candidates (devices that wait for wake_verified before chiming), and
	// - non-silent low/mid-confidence candidates (0 < score < 0.85, e.g. older
	//   firmware or barge-in candidates nominated near 0.50–0.79) once an actual
	//   verification check ran (checked == true) so unchecked short audio and
	//   verifier errors still fail open (D-2026-12-09-02).
	const wakeHighConfidenceScore = 0.85
	rejected := !matched && err == nil && (start.Wake.Silent || (checked && start.Wake.Score > 0 && start.Wake.Score < wakeHighConfidenceScore))
	slog.Info("voiceagent: wake candidate", "phrase", verdict.Phrase, "score", start.Wake.Score, "silent", start.Wake.Silent, "matched", matched, "rejected", rejected,
		"ms", time.Since(began).Milliseconds(), "audio_ms", len(in.pcm)*1000/wakePCMBytesPerSecond, "stage", verdict.Stage)
	if rejected {
		a.sendJSON(ctx, WakeResultFrame{Type: MsgWakeRejected, Phrase: verdict.Phrase})
		return wakeCheckResult{reason: "wake_rejected"}
	}
	// Multi-device wake arbitration: prefer the edge-signed session DeviceID
	// when present, falling back to client-reported device_id.
	deviceID := ""
	if a.Session != nil {
		deviceID = strings.TrimSpace(a.Session.Owner.DeviceID)
	}
	if deviceID == "" {
		deviceID = strings.TrimSpace(start.DeviceID)
	}
	if deviceID == "" && start.Wake != nil {
		deviceID = strings.TrimSpace(start.Wake.DeviceID)
	}
	areaID := firstNonBlank(sanitizeDeviceLabel(start.AreaID), sanitizeDeviceLabel(start.RoomName))
	if a.Session != nil && deviceID != "" {
		won := globalWakeArbiter.Arbitrate(
			ctx,
			a.Session.Owner.UserID,
			a.Session.Owner.OrgID,
			deviceID,
			areaID,
			verdict.Phrase,
			start.Wake.Score,
			start.Wake.RMSDB,
			start.Wake.SNRDB,
		)
		if !won {
			slog.Info("voiceagent: wake candidate arbitrated to closer device", "phrase", verdict.Phrase, "device_id", deviceID)
			a.sendJSON(ctx, WakeResultFrame{
				Type:   MsgWakeRejected,
				Phrase: verdict.Phrase,
				Reason: "arbitrated_to_closer_device",
			})
			return wakeCheckResult{reason: "wake_arbitrated"}
		}
	}
	a.sendJSON(ctx, WakeResultFrame{Type: MsgWakeVerified, Phrase: verdict.Phrase, Matched: &matched})
	result := wakeCheckResult{audio: in.pcm, ended: in.ended, ok: true}
	result.start.PrerollBytes = (max(0, start.Wake.PrerollMs) * wakePCMBytesPerSecond / 1000) &^ 1
	if trim := verdict.TrimBytes; matched && trim > 0 && trim < len(in.pcm) {
		result.audio = in.pcm[trim:]
		result.start.Lead = in.pcm[max(0, min(verdict.PhraseBytes, trim)-wakeLeadMarginBytes):trim]
		result.start.PrerollBytes = max(0, result.start.PrerollBytes-trim)
	}
	if stripper, ok := a.WakeVerifier.(wakeStripper); ok {
		phrase := verdict.Phrase
		result.start.Strip = func(text string) string { return stripper.StripWake(text, phrase) }
	}
	if !personal.empty() {
		// The owner's own spelling of the phrase comes off the request too.
		base, id := result.start.Strip, strings.ToLower(strings.TrimSpace(verdict.Phrase))
		result.start.Strip = func(text string) string {
			if base != nil {
				if s := base(text); s != text {
					return s
				}
			}
			return stripWakeWords(text, id, personal.extend(wakeRule{}))
		}
	}
	return result
}

// wakeCheckResult is what verifyWake returned, handed from its goroutine to
// the session that connects the provider meanwhile (see Adapter.Run).
type wakeCheckResult struct {
	audio []byte
	// ended: the device committed the utterance while the check read it.
	ended  bool
	ok     bool
	reason string
	// start describes audio to a provider that knows wake turns (wakeStarter):
	// the phrase before it, the pre-roll in it and how to take the phrase out
	// of a transcript.
	start cascaded.WakeStart
}
