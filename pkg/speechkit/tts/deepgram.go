package tts

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
)

const (
	deepgramTTSBaseURL        = "https://api.eu.deepgram.com" // EU host, beside the hosted server
	deepgramTTSPath           = "v1/speak"
	deepgramTTSDefaultModel   = "aura-2-thalia-en"
	deepgramTTSDefaultDEModel = "aura-2-viktoria-de"
	deepgramTTSSampleRate     = 24000
	deepgramTTSMaxChars       = 1900 // Aura REST hard limit is 2000 chars/request; stay under.
	deepgramTTSMaxAudio       = 64 << 20
	deepgramStreamFrameBytes  = 8192 // the live output's frame size (cascaded ChunkAudio)
)

// Deepgram implements Provider using the Deepgram Aura-2 text-to-speech REST
// API (POST /v1/speak). It reuses the Deepgram API key shared with the STT and
// Voice Agent adapters. Aura voices are selected via the model id
// (e.g. "aura-2-thalia-en"); there is no separate voice parameter.
//
// Aura REST caps a single request at 2000 characters, so longer text is split
// on sentence/word boundaries. Raw concatenation is correct for streaming
// codecs (mp3, linear16/pcm, ogg-opus). WAV is handled specially: a multi-chunk
// WAV request is fetched as linear16 PCM and the joined PCM is wrapped in a
// single RIFF header (see encodeWAV), so the result is always one valid WAV.
type Deepgram struct {
	apiKey     string
	model      string
	BaseURL    string
	Validation netsec.ValidationOptions
	client     *http.Client
}

// DeepgramOpts configures the Deepgram Aura TTS provider.
type DeepgramOpts struct {
	APIKey string
	Model  string // Aura-2 voice id, e.g. "aura-2-thalia-en"; empty => locale default
}

// NewDeepgram creates a Deepgram Aura TTS provider.
func NewDeepgram(opts DeepgramOpts) *Deepgram {
	p := &Deepgram{
		apiKey:  opts.APIKey,
		model:   strings.TrimSpace(opts.Model),
		BaseURL: deepgramTTSBaseURL,
		// Validation zero-value = strict: public https only.
	}
	p.client = netsec.NewSafeHTTPClient(netsec.ClientOptions{Timeout: 45 * time.Second, DialValidation: &p.Validation})
	return p
}

// Name returns "deepgram".
func (d *Deepgram) Name() string { return "deepgram" }

// Kind reports [ProviderKindDirectProvider]: Deepgram's own API.
func (d *Deepgram) Kind() ProviderKind { return ProviderKindDirectProvider }

// resolveModel picks the Aura voice/model for a request: an explicit per-request
// Voice override wins, then the provider's configured model, then a locale
// default (German locales map to a German Aura voice, everything else to the
// English default).
func (d *Deepgram) resolveModel(opts SynthesizeOpts) string {
	if v := strings.TrimSpace(opts.Voice); v != "" {
		return v
	}
	if d.model != "" {
		return d.model
	}
	locale := strings.ToLower(strings.TrimSpace(opts.Locale))
	if strings.HasPrefix(locale, "de") {
		return deepgramTTSDefaultDEModel
	}
	return deepgramTTSDefaultModel
}

// speakParams maps a generic output format to Deepgram /v1/speak query params
// and returns the params plus the normalized format string for the Result.
// Every request carries mip_opt_out=true: Deepgram documents it as a query
// parameter of all API requests (see the Model Improvement Partnership page),
// and customer text must never enter training data.
func speakParams(model, format string) (url.Values, string) {
	q := url.Values{}
	q.Set("model", model)
	q.Set("mip_opt_out", "true")
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "wav":
		q.Set("encoding", "linear16")
		q.Set("sample_rate", fmt.Sprintf("%d", deepgramTTSSampleRate))
		q.Set("container", "wav")
		return q, "wav"
	case "pcm", "linear16":
		q.Set("encoding", "linear16")
		q.Set("sample_rate", fmt.Sprintf("%d", deepgramTTSSampleRate))
		q.Set("container", "none")
		return q, "pcm"
	case "opus":
		q.Set("encoding", "opus")
		q.Set("container", "ogg")
		return q, "opus"
	default: // mp3 is Aura's default container.
		q.Set("encoding", "mp3")
		return q, "mp3"
	}
}

// Synthesize renders text with Aura. The voice is the resolved Voice option,
// else the configured Model, else a locale default (German locales get a
// German voice); Format selects mp3 (default), wav, pcm/linear16 or opus, all
// at 24 kHz. Text beyond the Aura per-request limit is split on sentence
// boundaries and the chunks joined; multi-chunk WAV is fetched as PCM and
// re-wrapped in one header. It fails on empty text, a missing API key, an
// endpoint that fails validation, a transport error, or a non-200 response.
func (d *Deepgram) Synthesize(ctx context.Context, text string, opts SynthesizeOpts) (*Result, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, fmt.Errorf("deepgram tts: empty text")
	}
	if d.apiKey == "" {
		return nil, fmt.Errorf("deepgram tts: no API key configured")
	}

	providerOverrides := provideropts.Values{}
	if strings.TrimSpace(d.model) != "" {
		providerOverrides[provideropts.OptionVoice] = strings.TrimSpace(d.model)
	}
	resolved := ResolveSynthesizeOptions("deepgram", "tts.deepgram.aura-2", opts, provideropts.Values{
		provideropts.OptionAudioFormat: "mp3",
	}, providerOverrides)

	model := d.resolveModel(SynthesizeOpts{Locale: resolved.Locale, Voice: resolved.Voice})
	if IsDeepgramFluxVoice(model) {
		if deepgramLocaleIsEnglish(resolved.Locale) {
			return d.synthesizeFlux(ctx, model, text, resolved)
		}
		// Flux TTS voices are English-only; any other locale keeps its
		// Aura-2 voice rather than reading German text in an English voice.
		model = deepgramLocaleAuraVoice(resolved.Locale)
	}
	_, actualFormat := speakParams(model, resolved.Format)
	chunks := splitForDeepgramTTS(text, deepgramTTSMaxChars)

	// Multi-chunk WAV needs special handling: each /v1/speak WAV response is a
	// self-contained RIFF file, so naive concatenation stacks multiple headers
	// into a malformed blob. Fetch the chunks as raw linear16 PCM instead and
	// wrap the joined PCM in one WAV header. Single-chunk WAV and all streaming
	// codecs (mp3, pcm, ogg-opus) concatenate correctly as-is.
	if actualFormat == "wav" && len(chunks) > 1 {
		pcmEndpoint, err := d.buildSpeakEndpoint(model, "pcm")
		if err != nil {
			return nil, err
		}
		var pcm []byte
		for _, chunk := range chunks {
			part, err := d.synthesizeChunk(ctx, pcmEndpoint, chunk)
			if err != nil {
				return nil, err
			}
			pcm = append(pcm, part...)
		}
		return &Result{
			Audio:      encodeAuraWAV(pcm),
			Format:     "wav",
			SampleRate: deepgramTTSSampleRate,
			Provider:   "deepgram",
			Voice:      model,
		}, nil
	}

	endpoint, err := d.buildSpeakEndpoint(model, resolved.Format)
	if err != nil {
		return nil, err
	}
	var audio []byte
	for _, chunk := range chunks {
		part, err := d.synthesizeChunk(ctx, endpoint, chunk)
		if err != nil {
			return nil, err
		}
		audio = append(audio, part...)
	}

	return &Result{
		Audio:      audio,
		Format:     actualFormat,
		SampleRate: deepgramTTSSampleRate,
		Provider:   "deepgram",
		Voice:      model,
	}, nil
}

// synthesizeFlux renders text in one Flux TTS turn over the v2 streaming leg:
// Speak, Flush, then collect linear16 audio until SpeechMetadata closes the
// turn. The result is WAV unless raw PCM was asked for; compressed formats are
// not offered on the streaming leg.
func (d *Deepgram) synthesizeFlux(ctx context.Context, voice, text string, resolved ResolvedSynthesizeOptions) (*Result, error) {
	flux := NewDeepgramFluxTTS(d.apiKey)
	flux.BaseURL = firstNonEmptyTTS(d.BaseURL, deepgramTTSBaseURL)
	flux.Validation = d.Validation
	stream, err := flux.Open(ctx, FluxSpeechOptions{Voice: voice, SampleRateHz: deepgramTTSSampleRate, Speed: resolved.Speed})
	if err != nil {
		return nil, err
	}
	defer stream.Close() //nolint:errcheck // best-effort close after the turn completed or failed
	if err := stream.Speak(ctx, text); err != nil {
		return nil, fmt.Errorf("deepgram flux tts speak: %w", err)
	}
	if err := stream.Flush(ctx); err != nil {
		return nil, fmt.Errorf("deepgram flux tts flush: %w", err)
	}
	var pcm []byte
	for {
		event, err := stream.Receive(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("deepgram flux tts receive: %w", err)
		}
		if event.IsAudio() {
			if len(pcm)+len(event.Audio) > deepgramTTSMaxAudio {
				return nil, fmt.Errorf("deepgram flux tts: audio exceeds %d bytes", deepgramTTSMaxAudio)
			}
			pcm = append(pcm, event.Audio...)
			continue
		}
		if event.Type == FluxSpeechMetadata || event.Type == FluxSpeechInterrupt {
			break
		}
	}
	if len(pcm) == 0 {
		return nil, fmt.Errorf("deepgram flux tts: no audio returned")
	}
	result := &Result{Audio: encodeAuraWAV(pcm), Format: "wav", SampleRate: stream.SampleRateHz(), Provider: "deepgram", Voice: voice}
	if f := strings.ToLower(strings.TrimSpace(resolved.Format)); f == "pcm" || f == "linear16" {
		result.Audio, result.Format = pcm, "pcm"
	}
	return result, nil
}

// deepgramLocaleIsEnglish reports whether a request locale may use an
// English-only Flux voice; an unset locale counts as English, the default.
func deepgramLocaleIsEnglish(locale string) bool {
	locale = strings.ToLower(strings.TrimSpace(locale))
	return locale == "" || locale == "en" || strings.HasPrefix(locale, "en-") || strings.HasPrefix(locale, "en_")
}

// deepgramLocaleAuraVoice returns the Aura-2 voice for a non-English locale.
func deepgramLocaleAuraVoice(locale string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "de") {
		return deepgramTTSDefaultDEModel
	}
	return deepgramTTSDefaultModel
}

// buildSpeakEndpoint resolves the /v1/speak request URL for a model + output
// format, applying the provider's endpoint validation.
func (d *Deepgram) buildSpeakEndpoint(model, format string) (string, error) {
	q, _ := speakParams(model, format)
	base := d.BaseURL
	if base == "" {
		base = deepgramTTSBaseURL
	}
	endpoint, err := netsec.BuildEndpoint(base, deepgramTTSPath, d.Validation)
	if err != nil {
		return "", fmt.Errorf("deepgram tts: endpoint: %w", err)
	}
	return endpoint + "?" + q.Encode(), nil
}

func (d *Deepgram) synthesizeChunk(ctx context.Context, endpoint, text string) ([]byte, error) {
	resp, err := d.speak(ctx, endpoint, text)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck // response body close error is not actionable
	audio, err := io.ReadAll(io.LimitReader(resp.Body, deepgramTTSMaxAudio))
	if err != nil {
		return nil, fmt.Errorf("deepgram tts: read response: %w", err)
	}
	return audio, nil
}

// speak sends one /v1/speak request and returns the 200 response for the caller to read and close.
func (d *Deepgram) speak(ctx context.Context, endpoint, text string) (*http.Response, error) {
	body, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return nil, fmt.Errorf("deepgram tts: marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("deepgram tts: create request: %w", err)
	}
	req.Header.Set("Authorization", "Token "+d.apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("deepgram tts: request failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		_ = resp.Body.Close()
		return nil, netsec.ProviderStatusError("deepgram tts", resp.StatusCode, errBody)
	}
	return resp, nil
}

// SynthesizePCMStream implements [PCMStreamer]: Aura streams raw 16-bit PCM at
// its native 24 kHz while it renders, so playback can start after the first
// bytes instead of the whole clip. Another rate, an empty text, a missing key
// and the English Flux voices (a socket protocol of their own) are not streamed.
func (d *Deepgram) SynthesizePCMStream(ctx context.Context, text string, opts SynthesizeOpts, sampleRate int, emit func(pcm []byte) error) (bool, error) {
	text = strings.TrimSpace(text)
	if text == "" || d.apiKey == "" || sampleRate != deepgramTTSSampleRate || emit == nil {
		return false, nil
	}
	providerOverrides := provideropts.Values{}
	if strings.TrimSpace(d.model) != "" {
		providerOverrides[provideropts.OptionVoice] = strings.TrimSpace(d.model)
	}
	resolved := ResolveSynthesizeOptions("deepgram", "tts.deepgram.aura-2", opts, provideropts.Values{
		provideropts.OptionAudioFormat: "mp3",
	}, providerOverrides)
	model := d.resolveModel(SynthesizeOpts{Locale: resolved.Locale, Voice: resolved.Voice})
	if IsDeepgramFluxVoice(model) {
		if deepgramLocaleIsEnglish(resolved.Locale) {
			return false, nil
		}
		model = deepgramLocaleAuraVoice(resolved.Locale)
	}
	endpoint, err := d.buildSpeakEndpoint(model, "pcm")
	if err != nil {
		return false, err
	}
	var total int64
	buf := make([]byte, 8192)
	// Frames leave at deepgramStreamFrameBytes (about 170 ms): one network read is often under 4 KB, and a
	// live output queue bounds its items, so read-sized frames would fill it on a long answer.
	// emitted reports whether any audio reached emit: only then may a caller skip its non-streaming retry.
	var pending []byte
	emitted := false
	flush := func(all bool) error {
		for len(pending) >= deepgramStreamFrameBytes || (all && len(pending) >= 2) {
			n := min(len(pending), deepgramStreamFrameBytes) &^ 1
			frame := append([]byte(nil), pending[:n]...)
			pending = pending[n:]
			if err := emit(frame); err != nil {
				return err
			}
			emitted = true
		}
		return nil
	}
	for _, chunk := range splitForDeepgramTTS(text, deepgramTTSMaxChars) {
		resp, err := d.speak(ctx, endpoint, chunk)
		if err != nil {
			return emitted, err
		}
		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				total += int64(n)
				if total > deepgramTTSMaxAudio {
					_ = resp.Body.Close()
					return emitted, fmt.Errorf("deepgram tts: audio exceeds %d bytes", deepgramTTSMaxAudio)
				}
				pending = append(pending, buf[:n]...)
				if err := flush(false); err != nil {
					_ = resp.Body.Close()
					return emitted, err
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				_ = resp.Body.Close()
				return emitted, fmt.Errorf("deepgram tts: read response: %w", readErr)
			}
		}
		_ = resp.Body.Close()
	}
	// A trailing odd byte is half a sample and is dropped.
	if err := flush(true); err != nil {
		return emitted, err
	}
	return emitted, nil
}

// Preconnect implements [Preconnector]: a HEAD request without the key opens
// the pooled HTTP/2 connection that the next /v1/speak request reuses. Aura
// answers it with 401; nothing is synthesized or billed. Measured from
// Germany, a reused connection brings a short German sentence's first audio
// from 500-630 ms down to 250-340 ms.
func (d *Deepgram) Preconnect(ctx context.Context) {
	if d == nil || d.client == nil || d.apiKey == "" {
		return
	}
	base := d.BaseURL
	if base == "" {
		base = deepgramTTSBaseURL
	}
	endpoint, err := netsec.BuildEndpoint(base, deepgramTTSPath, d.Validation)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint, nil)
	if err != nil {
		return
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

// Health synthesizes a one-word mp3 clip, which is a billable request; it
// fails fast when no API key is configured.
func (d *Deepgram) Health(ctx context.Context) error {
	if d.apiKey == "" {
		return fmt.Errorf("deepgram tts: no API key configured")
	}
	_, err := d.Synthesize(ctx, "ok", SynthesizeOpts{Format: "mp3"})
	if err != nil {
		return fmt.Errorf("deepgram tts: health check failed: %w", err)
	}
	return nil
}

// CloseIdleConnections drops idle keep-alive connections in the provider's
// HTTP client. It is safe on a nil receiver.
func (d *Deepgram) CloseIdleConnections() {
	if d != nil && d.client != nil {
		d.client.CloseIdleConnections()
	}
}

// splitForDeepgramTTS breaks text into chunks no longer than maxChars,
// preferring to break on sentence terminators and then whitespace so synthesis
// boundaries fall on natural pauses. Text already within the limit is returned
// as a single chunk.
func splitForDeepgramTTS(text string, maxChars int) []string {
	if maxChars <= 0 || len(text) <= maxChars {
		return []string{text}
	}
	var chunks []string
	remaining := text
	for len(remaining) > maxChars {
		window := remaining[:maxChars]
		cut := strings.LastIndexAny(window, ".!?")
		if cut < maxChars/2 {
			if sp := strings.LastIndex(window, " "); sp > 0 {
				cut = sp
			} else {
				cut = maxChars - 1
			}
		}
		chunk := strings.TrimSpace(remaining[:cut+1])
		if chunk != "" {
			chunks = append(chunks, chunk)
		}
		remaining = strings.TrimSpace(remaining[cut+1:])
	}
	if remaining != "" {
		chunks = append(chunks, remaining)
	}
	return chunks
}

// encodeAuraWAV wraps raw linear16 (16-bit) mono PCM from Deepgram Aura
// (deepgramTTSSampleRate Hz) in a canonical 44-byte WAV/RIFF container. Used for
// multi-chunk synthesis, where each chunk is fetched as headerless PCM and the
// joined stream is given one header. It mirrors pkg/speechkit/audio.PCMToWAV but
// targets Aura's 24 kHz rate (that helper is fixed at the 16 kHz capture rate)
// and lives here so this package keeps no dependency on the audio package.
// All header fields are untyped constants except the data length, matching the
// PCMToWAV pattern so only the length conversion needs a gosec annotation.
func encodeAuraWAV(pcm []byte) []byte {
	const (
		channels      = 1
		bitsPerSample = 16
		byteRate      = deepgramTTSSampleRate * channels * bitsPerSample / 8
		blockAlign    = channels * bitsPerSample / 8
	)
	dataSize := uint32(len(pcm)) // #nosec G115 -- Aura output is bounded by deepgramTTSMaxAudio per chunk, far below the 4 GiB WAV RIFF limit.
	out := make([]byte, 44+len(pcm))

	copy(out[0:], "RIFF")
	binary.LittleEndian.PutUint32(out[4:], 36+dataSize)
	copy(out[8:], "WAVE")

	copy(out[12:], "fmt ")
	binary.LittleEndian.PutUint32(out[16:], 16) // PCM fmt chunk size
	binary.LittleEndian.PutUint16(out[20:], 1)  // audio format: PCM
	binary.LittleEndian.PutUint16(out[22:], channels)
	binary.LittleEndian.PutUint32(out[24:], deepgramTTSSampleRate)
	binary.LittleEndian.PutUint32(out[28:], byteRate)
	binary.LittleEndian.PutUint16(out[32:], blockAlign)
	binary.LittleEndian.PutUint16(out[34:], bitsPerSample)

	copy(out[36:], "data")
	binary.LittleEndian.PutUint32(out[40:], dataSize)
	copy(out[44:], pcm)

	return out
}
