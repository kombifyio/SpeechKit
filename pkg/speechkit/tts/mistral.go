package tts

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
)

const (
	mistralTTSBaseURL    = "https://api.eu.mistral.ai"
	mistralTTSEUHost     = "api.eu.mistral.ai"
	mistralTTSPath       = "v1/audio/speech"
	mistralTTSModel      = "voxtral-mini-tts-3"
	mistralTTSVoice      = "01a0f318-4ae8-7446-a3e4-45aa092940b2" // Heidi, German
	mistralTTSSampleRate = 24000
	mistralTTSMaxAudio   = 64 << 20
)

// Mistral implements Provider using Mistral AI's Voxtral text-to-speech REST
// API (POST /v1/audio/speech). A voice is a preset voice id or slug from
// GET /v1/audio/voices; a preset voice carries its language, so the request
// has no language field. The default endpoint is Mistral's EU host.
//
// BaseURL is configurable for testing and validated against Validation on
// every request. Default Validation is strict (public https only).
type Mistral struct {
	apiKey     string
	model      string
	voice      string
	BaseURL    string
	Validation netsec.ValidationOptions
	client     *http.Client
}

// MistralOpts configures the Mistral AI TTS provider.
type MistralOpts struct {
	APIKey string
	// Model is the Voxtral TTS model; empty selects "voxtral-mini-tts-3".
	Model string
	// Voice is a preset voice id or slug; empty selects a German voice.
	Voice string
	// BaseURL overrides the EU endpoint "https://api.eu.mistral.ai".
	BaseURL string
}

// NewMistral creates a Mistral AI TTS provider.
func NewMistral(opts MistralOpts) *Mistral {
	p := &Mistral{
		apiKey:  strings.TrimSpace(opts.APIKey),
		model:   firstNonEmptyTTS(opts.Model, mistralTTSModel),
		voice:   firstNonEmptyTTS(opts.Voice, mistralTTSVoice),
		BaseURL: firstNonEmptyTTS(opts.BaseURL, mistralTTSBaseURL),
		// Validation zero-value = strict: public https only.
	}
	p.client = netsec.NewSafeHTTPClient(netsec.ClientOptions{Timeout: 60 * time.Second, DialValidation: &p.Validation})
	return p
}

type mistralTTSRequest struct {
	Model          string `json:"model"`
	Input          string `json:"input"`
	Voice          string `json:"voice"`
	ResponseFormat string `json:"response_format"`
}

// Name returns "mistral".
func (m *Mistral) Name() string { return "mistral" }

// Kind reports [ProviderKindDirectProvider]: Mistral AI's own API.
func (m *Mistral) Kind() ProviderKind { return ProviderKindDirectProvider }

// Synthesize renders text with Voxtral TTS. The voice is the resolved Voice
// option, else the configured Voice. Format selects mp3 (default), wav or pcm
// (raw signed 16-bit mono, the WAV payload without its header), all at 24 kHz;
// any other format, opus included, becomes mp3. It fails on empty text, a
// missing API key, an endpoint that fails validation, a transport error, a
// non-200 response, or an answer without audio.
func (m *Mistral) Synthesize(ctx context.Context, text string, opts SynthesizeOpts) (*Result, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, fmt.Errorf("mistral tts: empty text")
	}
	if m.apiKey == "" {
		return nil, fmt.Errorf("mistral tts: no API key configured")
	}
	endpoint, err := netsec.BuildEndpoint(firstNonEmptyTTS(m.BaseURL, mistralTTSBaseURL), mistralTTSPath, m.Validation)
	if err != nil {
		return nil, fmt.Errorf("mistral tts: endpoint: %w", err)
	}

	resolved := ResolveSynthesizeOptions("mistral", "tts.mistral.voxtral-mini-tts-3", opts, provideropts.Values{
		provideropts.OptionVoice:       m.voice,
		provideropts.OptionAudioFormat: "mp3",
	}, nil)
	voice := firstNonEmptyTTS(resolved.Voice, m.voice)
	wire, format := mistralTTSFormat(resolved.Format)

	body, err := json.Marshal(mistralTTSRequest{Model: m.model, Input: text, Voice: voice, ResponseFormat: wire})
	if err != nil {
		return nil, fmt.Errorf("mistral tts: marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("mistral tts: create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.apiKey)
	req.Header.Set("Content-Type", "application/json")

	client, err := m.requestClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("mistral tts: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mistral tts: request failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // response body close error is not actionable

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, netsec.ProviderStatusError("mistral tts", resp.StatusCode, errBody)
	}
	// The audio arrives base64-encoded inside a JSON object. Read one byte
	// past the limit so an oversized answer is an error, never truncated audio
	// returned as success.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, mistralTTSMaxAudio*4/3+4096+1))
	if err != nil {
		return nil, fmt.Errorf("mistral tts: read response: %w", err)
	}
	var parsed struct {
		AudioData string `json:"audio_data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("mistral tts: parse response: %w", err)
	}
	audio, err := base64.StdEncoding.DecodeString(parsed.AudioData)
	if err != nil {
		return nil, fmt.Errorf("mistral tts: decode audio: %w", err)
	}
	if len(audio) == 0 {
		return nil, fmt.Errorf("mistral tts: empty audio response")
	}
	if len(audio) > mistralTTSMaxAudio {
		return nil, fmt.Errorf("mistral tts: audio response exceeds the %d MiB limit", mistralTTSMaxAudio>>20)
	}

	sampleRate := mistralTTSSampleRate
	if wire == "wav" {
		sampleRate = readWAVSampleRate(audio)
		if format == "pcm" {
			pcm, ok := wavPCMData(audio)
			if !ok {
				return nil, fmt.Errorf("mistral tts: malformed WAV response")
			}
			audio = pcm
		}
	}
	return &Result{
		Audio:      audio,
		Format:     format,
		SampleRate: sampleRate,
		Provider:   "mistral",
		Voice:      voice,
	}, nil
}

// mistralTTSFormat maps a generic output format to the response_format sent
// on the wire and the format name the Result reports. PCM is requested as WAV
// and stripped of its header, so the sample layout never depends on a raw
// format Mistral does not document as 16-bit.
func mistralTTSFormat(format string) (wire, reported string) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "wav", "wave":
		return "wav", "wav"
	case "pcm", "pcm16", "linear16", "s16le":
		return "wav", "pcm"
	default:
		return "mp3", "mp3"
	}
}

// CloseIdleConnections drops idle keep-alive connections in the provider's
// HTTP client. It is safe on a nil receiver.
func (m *Mistral) CloseIdleConnections() {
	if m != nil && m.client != nil {
		m.client.CloseIdleConnections()
	}
}

// Capabilities implements [CapabilityReporter]; Mistral reports
// [speechkit.CapabilityTTS] only.
func (*Mistral) Capabilities() []speechkit.Capability { return ttsCapabilities() }

// Health reports whether a key is configured and the API accepts it. It calls
// GET /v1/audio/voices, which is free, instead of synthesizing a billable clip.
func (m *Mistral) Health(ctx context.Context) error {
	if m.apiKey == "" {
		return fmt.Errorf("mistral tts: no API key configured")
	}
	endpoint, err := netsec.BuildEndpoint(firstNonEmptyTTS(m.BaseURL, mistralTTSBaseURL), "v1/audio/voices", m.Validation)
	if err != nil {
		return fmt.Errorf("mistral tts: endpoint: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return fmt.Errorf("mistral tts: create health request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+m.apiKey)
	client, err := m.requestClient(ctx)
	if err != nil {
		return fmt.Errorf("mistral tts: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("mistral tts: health check failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // response body close error is not actionable
	if resp.StatusCode != http.StatusOK {
		return netsec.ProviderStatusError("mistral tts health", resp.StatusCode, nil)
	}
	return nil
}

// EUEndpoint reports whether the configured endpoint is Mistral AI's EU host,
// over https on the default port. Any other endpoint is refused under the EU
// data profile.
func (m *Mistral) EUEndpoint() bool {
	u, err := url.Parse(strings.TrimSpace(firstNonEmptyTTS(m.BaseURL, mistralTTSBaseURL)))
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	return strings.EqualFold(u.Hostname(), mistralTTSEUHost)
}

// requestClient returns the HTTP client for one request. Under the EU data
// profile the request must stay on the EU host: EU with zero retention and a
// non-EU endpoint are refused, and redirects away from the host are rejected.
func (m *Mistral) requestClient(ctx context.Context) (*http.Client, error) {
	if !netsec.DataProfileEU(ctx) {
		return m.client, nil
	}
	if err := netsec.EUVoiceProfileError(ctx); err != nil {
		return nil, err
	}
	if !m.EUEndpoint() {
		return nil, fmt.Errorf("data_profile_processor_ineligible: mistral endpoint is not the EU host")
	}
	return netsec.EUVoiceClient(m.client), nil
}
