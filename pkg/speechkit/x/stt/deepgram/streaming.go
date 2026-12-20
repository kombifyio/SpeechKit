package deepgram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/pipeline"

	"github.com/coder/websocket"

	"github.com/kombifyio/SpeechKit/pkg/speechkit"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
)

const (
	// Deepgram's streaming default is 10ms, which finalizes on a breath.
	// 700ms is their dictation guidance; utterance_end_ms must stay ≥1000
	// because interim results arrive about once a second.
	deepgramDictationDefaultEndpointingMs = 700
	deepgramDictationUtteranceEndMs       = 1000
)

type deepgramSpeakerStream struct {
	conn      *websocket.Conn
	provider  string
	model     string
	openedAt  time.Time
	sequence  atomic.Int64
	closeOnce atomic.Bool
}

type deepgramDictationStream struct {
	conn      *websocket.Conn
	provider  string
	model     string
	language  string
	sessionID uint64
	openedAt  time.Time
	sequence  atomic.Int64
	closeOnce atomic.Bool
	flushed   atomic.Bool // Flush was asked: Receive marks the answers to Finalize (DictationStreamEvent.Flushed)
	pending   []speechkit.DictationStreamEvent
	// ended is set by Receive once Deepgram closed the session. The close frame
	// can deliver the last utterance (one that never got its speech_final), and
	// the socket is gone afterwards: the next Receive ends with io.EOF instead
	// of reading a closed connection, which a voice turn took as a failed
	// recognition and recognised again in batch.
	ended bool
}

// StartSpeakerStream implements [speaker.StreamingProvider] over the Listen
// WebSocket with diarization and utterances on. opts must ask for
// diarization; the model is opts.Model, else the configured Model, else
// "nova-3", and the provider's formatting flags, keyterms and endpointing
// apply.
func (p *Provider) StartSpeakerStream(ctx context.Context, opts speaker.Options, format speaker.AudioFormat) (speaker.SpeakerStream, error) {
	p, err := p.forRequest(ctx)
	if err != nil {
		return nil, err
	}
	opts = opts.Normalized()
	if !opts.WantsDiarization() {
		return nil, fmt.Errorf("deepgram speaker streaming requires diarization options")
	}
	format = format.Normalized()
	model := stt.FirstNonEmptyTrimmed(opts.Model, p.Model, "nova-3")
	if err := p.validateEUModel(ctx, model); err != nil {
		return nil, err
	}
	endpoint, err := p.deepgramStreamingEndpoint(model, opts.Language, format)
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	headers.Set("Authorization", "Token "+p.APIKey)
	conn, resp, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{
		HTTPClient: p.client,
		HTTPHeader: headers,
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("deepgram speaker stream dial: %w", err)
	}
	return &deepgramSpeakerStream{
		conn:     conn,
		provider: p.Name(),
		model:    model,
		openedAt: time.Now(),
	}, nil
}

// StartDictationStream implements [speechkit.DictationStreamProvider]. With
// opts.CompleteCapture the capture is uploaded to the Listen REST endpoint
// while it is recorded and the stream's only final is the transcript of the
// whole recording (see completeCaptureStream); otherwise the stream is the
// Listen WebSocket, which finalizes utterance by utterance.
func (p *Provider) StartDictationStream(ctx context.Context, opts speechkit.DictationStreamOptions, format speaker.AudioFormat) (speechkit.DictationStream, error) {
	p, err := p.forRequest(ctx)
	if err != nil {
		return nil, err
	}
	if err := p.validateEUModel(ctx, stt.FirstNonEmptyTrimmed(opts.Model, p.Model, "nova-3")); err != nil {
		return nil, err
	}
	if opts.CompleteCapture {
		return p.startCompleteCaptureStream(ctx, opts, format)
	}
	return p.startLiveDictationStream(ctx, opts, format)
}

// startLiveDictationStream opens the Listen WebSocket. The language is
// opts.Language, else the provider's LanguageOverride, else "multi";
// endpointing is opts.EndpointingMs, else the provider's, else 700 ms; interim
// results are requested only when asked for. The returned stream coalesces
// Deepgram's is_final fragments into one final event per utterance.
func (p *Provider) startLiveDictationStream(ctx context.Context, opts speechkit.DictationStreamOptions, format speaker.AudioFormat) (speechkit.DictationStream, error) {
	format = format.Normalized()
	model := stt.FirstNonEmptyTrimmed(opts.Model, p.Model, "nova-3")
	resolved := p.resolveOptions(model, stt.TranscribeOptionsFromStream(opts).ForProvider(p.Name()))
	opts = stt.ApplyResolvedDictationStreamOptions(opts, resolved)
	// Request before provider config, matching the option layering the
	// batch path resolves through (request > provider override > global
	// default > provider default). While every configured language was
	// coerced to "multi" this ordering was invisible; honouring the
	// setting made it a real conflict, in which a server config could
	// override a client that explicitly asked for another language.
	language := stt.FirstNonEmptyTrimmed(opts.Language, p.LanguageOverride, deepgramCodeSwitchingLanguage())
	endpoint, err := p.deepgramDictationStreamingEndpoint(model, language, opts, format)
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	headers.Set("Authorization", "Token "+p.APIKey)
	conn, resp, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{
		HTTPClient: p.client,
		HTTPHeader: headers,
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("deepgram dictation stream dial: %w", err)
	}
	return &deepgramDictationStream{
		conn:      conn,
		provider:  p.Name(),
		model:     model,
		language:  normalizedDeepgramLanguage(language),
		sessionID: opts.SessionID,
		openedAt:  time.Now(),
	}, nil
}

func (p *Provider) deepgramStreamingEndpoint(model, language string, format speaker.AudioFormat) (string, error) {
	endpoint, err := netsec.BuildEndpoint(stt.FirstNonEmptyTrimmed(p.BaseURL, deepgramBaseURL), "v1/listen", p.Validation)
	if err != nil {
		return "", fmt.Errorf("deepgram streaming endpoint: %w", err)
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("deepgram streaming endpoint parse: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("deepgram streaming endpoint: unsupported scheme %q", u.Scheme)
	}
	q := u.Query()
	q.Set("model", model)
	q.Set("punctuate", "true")
	if p.SmartFormat {
		q.Set("smart_format", "true")
	}
	if p.Dictation {
		q.Set("dictation", "true")
	}
	if p.FillerWords {
		q.Set("filler_words", "true")
	}
	if p.Numerals {
		q.Set("numerals", "true")
	}
	q.Set("diarize", "true")
	q.Set("utterances", "true")
	q.Set("encoding", deepgramEncoding(format.Encoding))
	q.Set("sample_rate", strconv.Itoa(format.SampleRateHz))
	q.Set("channels", strconv.Itoa(format.Channels))
	if p.EndpointingMs > 0 {
		q.Set("endpointing", strconv.Itoa(p.EndpointingMs))
	}
	// Listen defaults to English when the parameter is absent, so an unpinned
	// stream names the multilingual mode explicitly.
	q.Set("language", stt.FirstNonEmptyTrimmed(
		normalizedDeepgramLanguage(stt.FirstNonEmptyTrimmed(language, p.LanguageOverride)),
		deepgramCodeSwitchingLanguage(),
	))
	p.applyVocabularyBias(q, model, nil, p.UseVocabularyKeyterms)
	applyDeepgramNoStore(q, p.NoStore)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (p *Provider) deepgramDictationStreamingEndpoint(model, language string, opts speechkit.DictationStreamOptions, format speaker.AudioFormat) (string, error) {
	endpoint, err := netsec.BuildEndpoint(stt.FirstNonEmptyTrimmed(p.BaseURL, deepgramBaseURL), "v1/listen", p.Validation)
	if err != nil {
		return "", fmt.Errorf("deepgram dictation streaming endpoint: %w", err)
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("deepgram dictation streaming endpoint parse: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("deepgram dictation streaming endpoint: unsupported scheme %q", u.Scheme)
	}
	resolved := p.resolveOptions(model, stt.TranscribeOptionsFromStream(opts).ForProvider(p.Name()))
	q := u.Query()
	q.Set("model", model)
	q.Set("punctuate", strconv.FormatBool(resolved.Punctuation))
	if opts.InterimResults {
		q.Set("interim_results", "true")
	}
	if resolved.SmartFormat {
		q.Set("smart_format", "true")
	}
	if resolved.Dictation {
		q.Set("dictation", "true")
	}
	if resolved.FillerWords {
		q.Set("filler_words", "true")
	}
	if resolved.Numerals {
		q.Set("numerals", "true")
	}
	if opts.Diarization {
		q.Set("diarize", "true")
		q.Set("utterances", "true")
	}
	q.Set("encoding", deepgramEncoding(format.Encoding))
	q.Set("sample_rate", strconv.Itoa(format.SampleRateHz))
	q.Set("channels", strconv.Itoa(format.Channels))
	endpointingMs := opts.EndpointingMs
	if endpointingMs <= 0 {
		endpointingMs = p.EndpointingMs
	}
	if endpointingMs <= 0 {
		endpointingMs = deepgramDictationDefaultEndpointingMs
	}
	q.Set("endpointing", strconv.Itoa(endpointingMs))
	if opts.InterimResults {
		q.Set("utterance_end_ms", strconv.Itoa(deepgramDictationUtteranceEndMs))
	}
	// Never leave the parameter out: Listen would fall back to English.
	q.Set("language", stt.FirstNonEmptyTrimmed(normalizedDeepgramLanguage(language), deepgramCodeSwitchingLanguage()))
	// Dictionary opt-outs and vocabulary keyterms were resolved above into
	// resolved.Keyterms; forward the resolved keyterms rather than raw opts.
	p.applyVocabularyBias(q, model, resolved.Keyterms, resolved.UseVocabularyKeyterms)
	applyDeepgramNoStore(q, resolved.NoStore || p.NoStore)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func deepgramEncoding(encoding speaker.AudioEncoding) string { //nolint:unparam // mapping retained; future non-PCM16 deepgram encodings will return distinct values
	switch encoding {
	case speaker.AudioEncodingPCM16:
		return "linear16"
	default:
		return string(speaker.AudioEncodingLinear16)
	}
}

func (s *deepgramSpeakerStream) SendAudio(ctx context.Context, chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	return s.conn.Write(ctx, websocket.MessageBinary, chunk)
}

func (s *deepgramSpeakerStream) EndAudio(ctx context.Context) error {
	return s.conn.Write(ctx, websocket.MessageText, []byte(`{"type":"CloseStream"}`))
}

func (s *deepgramSpeakerStream) Receive(ctx context.Context) (*speaker.SpeakerFrame, error) {
	for {
		typ, payload, err := s.conn.Read(ctx)
		if err != nil {
			if stt.IsWebSocketClose(err) {
				return nil, io.EOF
			}
			return nil, err
		}
		if typ != websocket.MessageText {
			continue
		}
		event, err := decodeDeepgramStreamMessage(payload)
		if err != nil {
			return nil, fmt.Errorf("deepgram speaker stream parse: %w", err)
		}
		frame := event.speakerFrame(s.provider, s.model, s.sequence.Add(1), time.Since(s.openedAt).Milliseconds())
		if frame.Text == "" && len(frame.Words) == 0 {
			continue
		}
		return &frame, nil
	}
}

func (s *deepgramSpeakerStream) Close() error {
	if s.closeOnce.Swap(true) {
		return nil
	}
	return s.conn.Close(websocket.StatusNormalClosure, "speaker stream close")
}

func (s *deepgramDictationStream) SendPCM(ctx context.Context, pcm []byte) error {
	if len(pcm) == 0 {
		return nil
	}
	return s.conn.Write(ctx, websocket.MessageBinary, pcm)
}

// Finalize asks Deepgram to flush and end the session. CloseStream returns the
// trailing results and then closes the socket, so Receive surfaces the last
// utterance and then io.EOF. Deepgram's Finalize message flushes but keeps the
// socket open, which left the stop path waiting out its drain timeout and
// dropped a trailing is_final fragment that never got its speech_final.
func (s *deepgramDictationStream) Finalize(ctx context.Context) error {
	return s.conn.Write(ctx, websocket.MessageText, []byte(`{"type":"CloseStream"}`))
}

// Flush asks Deepgram to recognise the audio it has received so far (its
// Finalize message) and keeps the session open: Receive answers with a draft
// of the current utterance (DictationStreamEvent.Flushed), empty when nothing
// more was said, and later audio continues the utterance. A voice turn uses it to learn after a short pause
// whether the words so far are a complete command.
func (s *deepgramDictationStream) Flush(ctx context.Context) error {
	s.flushed.Store(true)
	return s.conn.Write(ctx, websocket.MessageText, []byte(`{"type":"Finalize"}`))
}

func (s *deepgramDictationStream) Receive(ctx context.Context) (speechkit.DictationStreamEvent, error) {
	for {
		if s.ended {
			return speechkit.DictationStreamEvent{}, io.EOF
		}
		typ, payload, err := s.conn.Read(ctx)
		if err != nil {
			if stt.IsWebSocketClose(err) {
				s.ended = true
				if ev, ok := s.drainPending(); ok {
					return ev, nil
				}
				return speechkit.DictationStreamEvent{}, io.EOF
			}
			return speechkit.DictationStreamEvent{}, err
		}
		if typ != websocket.MessageText {
			continue
		}
		event, err := decodeDeepgramStreamMessage(payload)
		if err != nil {
			return speechkit.DictationStreamEvent{}, fmt.Errorf("deepgram dictation stream parse: %w", err)
		}
		switch strings.ToLower(event.Type) {
		case "utteranceend":
			if ev, ok := s.drainPending(); ok {
				return ev, nil
			}
			continue
		case "", "results":
		default:
			continue
		}
		frame := event.dictationEvent(s.provider, s.model, s.language, s.sessionID, s.sequence.Add(1), time.Since(s.openedAt).Milliseconds())
		// The answer to a Flush never ends the utterance: the speaker only paused, and later audio continues it. A
		// stream that was never flushed reads every result as before.
		flushAnswer := event.FromFinalize && s.flushed.Load()
		speechFinal := event.SpeechFinal && !flushAnswer
		if frame.Text == "" && len(frame.Words) == 0 {
			if speechFinal {
				if ev, ok := s.drainPending(); ok {
					return ev, nil
				}
			}
			if flushAnswer {
				// A Flush that heard nothing more still answers, with the utterance so far.
				if len(s.pending) > 0 {
					draft := s.pendingDraft()
					draft.Flushed = true
					return draft, nil
				}
				frame.IsFinal = false
				frame.Flushed = true
				return frame, nil
			}
			continue
		}
		if speechFinal {
			s.pushPending(frame)
			if ev, ok := s.drainPending(); ok {
				return ev, nil
			}
			continue
		}
		if event.IsFinal {
			s.pushPending(frame)
			draft := s.pendingDraft()
			draft.Flushed = flushAnswer
			return draft, nil
		}
		frame.IsFinal = false
		frame.Flushed = flushAnswer
		frame.Text = pipeline.JoinTranscriptFragments(append(pendingTexts(s.pending), frame.Text)...)
		return frame, nil
	}
}

func (s *deepgramDictationStream) pushPending(frame speechkit.DictationStreamEvent) {
	frame.IsFinal = false
	s.pending = append(s.pending, frame)
}

func (s *deepgramDictationStream) pendingDraft() speechkit.DictationStreamEvent {
	if len(s.pending) == 0 {
		return speechkit.DictationStreamEvent{}
	}
	out := s.pending[len(s.pending)-1]
	out.Text = pipeline.JoinTranscriptFragments(pendingTexts(s.pending)...)
	out.IsFinal = false
	var words []speechkit.WordConfidence
	for _, part := range s.pending {
		words = append(words, part.Words...)
	}
	out.Words = words
	return out
}

func (s *deepgramDictationStream) drainPending() (speechkit.DictationStreamEvent, bool) {
	if len(s.pending) == 0 {
		return speechkit.DictationStreamEvent{}, false
	}
	out := s.pendingDraft()
	out.IsFinal = true
	s.pending = nil
	return out, true
}

func pendingTexts(parts []speechkit.DictationStreamEvent) []string {
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		out = append(out, part.Text)
	}
	return out
}

func (s *deepgramDictationStream) Close() error {
	if s.closeOnce.Swap(true) {
		return nil
	}
	return s.conn.Close(websocket.StatusNormalClosure, "dictation stream close")
}

type deepgramStreamingResponse struct {
	Type        string `json:"type"`
	IsFinal     bool   `json:"is_final"`
	SpeechFinal bool   `json:"speech_final"`
	// FromFinalize marks the answer to a Finalize message (Flush).
	FromFinalize bool            `json:"from_finalize"`
	Channel      deepgramChannel `json:"channel"`
}

// decodeDeepgramStreamMessage decodes one Listen message. Only Results carry a
// channel object; UtteranceEnd and SpeechStarted send the channel indices as
// an array ("channel":[0,1]), so for every other type only the type is read.
func decodeDeepgramStreamMessage(payload []byte) (deepgramStreamingResponse, error) {
	var envelope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return deepgramStreamingResponse{}, err
	}
	if kind := strings.TrimSpace(envelope.Type); kind != "" && !strings.EqualFold(kind, "Results") {
		return deepgramStreamingResponse{Type: kind}, nil
	}
	var event deepgramStreamingResponse
	if err := json.Unmarshal(payload, &event); err != nil {
		return deepgramStreamingResponse{}, err
	}
	event.Type = strings.TrimSpace(event.Type)
	return event, nil
}

func (r deepgramStreamingResponse) speakerFrame(provider, model string, sequence, latencyMs int64) speaker.SpeakerFrame {
	if len(r.Channel.Alternatives) == 0 {
		return speaker.SpeakerFrame{Provider: provider, Model: model, Sequence: sequence, IsFinal: r.IsFinal || r.SpeechFinal, LatencyMs: latencyMs}
	}
	alt := r.Channel.Alternatives[0]
	words := make([]speaker.SpeakerWord, 0, len(alt.Words))
	for _, word := range alt.Words {
		label := ""
		if word.Speaker != nil {
			label = speaker.NormalizeSpeakerLabel(*word.Speaker)
		}
		words = append(words, speaker.SpeakerWord{
			Text:              stt.FirstNonEmptyTrimmed(word.PunctuatedWord, word.Word),
			StartMs:           secondsToMillis(word.Start),
			EndMs:             secondsToMillis(word.End),
			Confidence:        word.Confidence,
			SpeakerLabel:      label,
			SpeakerConfidence: word.SpeakerConfidence,
		})
	}
	return speaker.FrameFromWords(provider, model, sequence, alt.Transcript, r.IsFinal || r.SpeechFinal, words, latencyMs)
}

func (r deepgramStreamingResponse) dictationEvent(provider, model, fallbackLanguage string, sessionID uint64, sequence, _ int64) speechkit.DictationStreamEvent {
	isFinal := r.IsFinal || r.SpeechFinal
	segmentID := uint64(0)
	if sequence > 0 {
		segmentID = uint64(sequence)
	}
	event := speechkit.DictationStreamEvent{
		Sequence:       sequence,
		SessionID:      sessionID,
		SegmentID:      segmentID,
		ProviderItemID: fmt.Sprintf("deepgram:%d", sequence),
		IsFinal:        isFinal,
		Language:       stt.FirstNonEmptyTrimmed(r.Channel.DetectedLanguage, fallbackLanguage, deepgramCodeSwitchingLanguage()),
		Provider:       provider,
		Model:          model,
	}
	if len(r.Channel.Alternatives) == 0 {
		return event
	}
	alt := r.Channel.Alternatives[0]
	event.Text = strings.TrimSpace(alt.Transcript)
	event.Confidence = alt.Confidence
	event.Words = make([]speechkit.WordConfidence, 0, len(alt.Words))
	for _, word := range alt.Words {
		event.Words = append(event.Words, speechkit.WordConfidence{
			Text:       stt.FirstNonEmptyTrimmed(word.PunctuatedWord, word.Word),
			Confidence: word.Confidence,
			StartMs:    secondsToMillis(word.Start),
			EndMs:      secondsToMillis(word.End),
		})
	}
	return event
}
