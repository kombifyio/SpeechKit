package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/auravoice"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
)

const (
	openAITTSBaseURL     = "https://api.openai.com"
	openAITTSPath        = "v1/audio/speech"
	openAIDefaultModel   = "gpt-4o-mini-tts"
	openAIDefaultVoice   = "nova"
	openAIDefaultFormat  = "mp3"
	openAISampleRateMP3  = 24000
	openAISampleRateOpus = 24000
)

// OpenAI implements Provider using the OpenAI TTS API.
//
// BaseURL is configurable for testing. It is validated against Validation
// on every request. Default Validation is strict (public https only).
type OpenAI struct {
	apiKey            string
	model             string
	voice             string
	skipLanguageCheck bool
	BaseURL           string
	Validation        netsec.ValidationOptions
	client            *http.Client
}

// openAISupportedLanguages lists the primary ISO-639-1 language subtags
// documented for OpenAI's multilingual TTS models (Whisper-aligned set,
// covering de, es, fr, ar, hi, zh, en and other supported languages). Any
// language outside this set is refused with ErrLanguageUnsupported instead of
// being spoken in a wrong voice.
var openAISupportedLanguages = map[string]bool{
	"af": true, "ar": true, "hy": true, "az": true, "be": true, "bs": true,
	"bg": true, "ca": true, "zh": true, "cmn": true, "yue": true, "hr": true,
	"cs": true, "da": true, "nl": true, "en": true, "et": true, "fi": true,
	"fr": true, "gl": true, "de": true, "el": true, "he": true, "iw": true,
	"hi": true, "hu": true, "is": true, "id": true, "in": true, "it": true,
	"ja": true, "kn": true, "kk": true, "ko": true, "lv": true, "lt": true,
	"mk": true, "ms": true, "mr": true, "mi": true, "ne": true, "no": true,
	"nb": true, "nn": true, "fa": true, "pl": true, "pt": true, "ro": true,
	"ru": true, "sr": true, "sk": true, "sl": true, "es": true, "sw": true,
	"sv": true, "tl": true, "fil": true, "ta": true, "th": true, "tr": true,
	"uk": true, "ur": true, "vi": true, "cy": true,
}

// OpenAIOpts configures the OpenAI TTS provider.
type OpenAIOpts struct {
	APIKey string
	Model  string // "gpt-4o-mini-tts" (default); legacy "tts-1"/"tts-1-hd" still dial
	Voice  string // alloy, ash, ballad, coral, echo, fable, onyx, nova, sage, shimmer, verse, marin, cedar
}

// NewOpenAI creates an OpenAI TTS provider.
func NewOpenAI(opts OpenAIOpts) *OpenAI {
	model := opts.Model
	if model == "" {
		model = openAIDefaultModel
	}
	voice := opts.Voice
	if voice == "" {
		voice = openAIDefaultVoice
	}
	p := &OpenAI{
		apiKey:  opts.APIKey,
		model:   model,
		voice:   voice,
		BaseURL: openAITTSBaseURL,
		// Validation zero-value = strict: public https only.
	}
	p.client = netsec.NewSafeHTTPClient(netsec.ClientOptions{Timeout: 30 * time.Second, DialValidation: &p.Validation})
	return p
}

type openAIRequest struct {
	Model          string  `json:"model"`
	Input          string  `json:"input"`
	Voice          string  `json:"voice"`
	ResponseFormat string  `json:"response_format,omitempty"`
	Speed          float64 `json:"speed,omitempty"`
}

// Synthesize posts to /v1/audio/speech with the configured model, the
// resolved voice (default "nova"), the resolved format (wav, mp3, opus or
// pcm; anything else becomes mp3) and the speed clamped to 0.25–4.0. It fails
// on empty text, an endpoint that fails validation, a transport error, or a
// non-200 response. The reported sample rate is 24 kHz.
func (o *OpenAI) Synthesize(ctx context.Context, text string, opts SynthesizeOpts) (*Result, error) {
	if text == "" {
		return nil, fmt.Errorf("openai tts: empty text")
	}

	base := o.BaseURL
	if base == "" {
		base = openAITTSBaseURL
	}
	endpoint, err := netsec.BuildEndpoint(base, openAITTSPath, o.Validation)
	if err != nil {
		return nil, fmt.Errorf("openai tts: endpoint: %w", err)
	}

	resolved := ResolveSynthesizeOptions("openai", "", opts, provideropts.Values{
		provideropts.OptionVoice:       o.voice,
		provideropts.OptionSpeed:       1.0,
		provideropts.OptionAudioFormat: openAIDefaultFormat,
	}, nil)

	if !o.skipLanguageCheck && strings.TrimSpace(opts.Voice) == "" {
		if lang := auravoice.Language(resolved.Locale); lang != "" && !openAISupportedLanguages[lang] {
			return nil, fmt.Errorf("openai tts: %q: %w", resolved.Locale, ErrLanguageUnsupported)
		}
	}

	voice := resolved.Voice

	format := resolved.Format
	if format == "" {
		format = openAIDefaultFormat
	}
	// Map generic formats to OpenAI-supported values.
	var responseFormat string
	switch format {
	case "wav":
		responseFormat = "wav"
	case "mp3":
		responseFormat = "mp3"
	case "opus":
		responseFormat = "opus"
	case "pcm":
		responseFormat = "pcm"
	default:
		responseFormat = "mp3"
		format = "mp3"
	}

	speed := resolved.Speed
	if speed <= 0 {
		speed = 1.0
	}
	if speed < 0.25 {
		speed = 0.25
	}
	if speed > 4.0 {
		speed = 4.0
	}

	reqBody := openAIRequest{
		Model:          o.model,
		Input:          text,
		Voice:          voice,
		ResponseFormat: responseFormat,
		Speed:          speed,
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("openai tts: marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("openai tts: create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+o.apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := o.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("openai tts: request failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // response body close error is not actionable

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, netsec.ProviderStatusError("openai tts", resp.StatusCode, errBody)
	}

	const maxAudioSize = 50 * 1024 * 1024 // 50 MB
	audio, err := io.ReadAll(io.LimitReader(resp.Body, maxAudioSize))
	if err != nil {
		return nil, fmt.Errorf("openai tts: read response: %w", err)
	}

	sampleRate := openAISampleRateMP3
	if format == "pcm" {
		sampleRate = 24000
	}

	return &Result{
		Audio:      audio,
		Format:     format,
		SampleRate: sampleRate,
		Provider:   "openai",
		Voice:      voice,
	}, nil
}

// Name returns "openai".
func (o *OpenAI) Name() string { return "openai" }

// Kind reports [ProviderKindDirectProvider]: OpenAI's own API.
func (o *OpenAI) Kind() ProviderKind { return ProviderKindDirectProvider }

// CloseIdleConnections drops idle keep-alive connections in the provider's
// HTTP client. It is safe on a nil receiver.
func (o *OpenAI) CloseIdleConnections() {
	if o != nil && o.client != nil {
		o.client.CloseIdleConnections()
	}
}

// Health synthesizes a one-word mp3 clip, which is a billable request; it
// fails fast when no API key is configured.
func (o *OpenAI) Health(ctx context.Context) error {
	if o.apiKey == "" {
		return fmt.Errorf("openai tts: no API key configured")
	}
	// Lightweight check: synthesize a tiny text.
	_, err := o.Synthesize(ctx, "ok", SynthesizeOpts{Format: "mp3"})
	if err != nil {
		return fmt.Errorf("openai tts: health check failed: %w", err)
	}
	return nil
}
