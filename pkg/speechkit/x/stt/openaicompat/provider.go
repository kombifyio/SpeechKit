// Package openaicompat adapts any server that speaks the OpenAI
// /v1/audio/transcriptions API to [stt.STTProvider]: OpenAI itself, Groq,
// Microsoft Foundry's OpenAI-compatible route, Ollama, and self-hosted
// whisper-server deployments. It needs the endpoint's base URL plus an API
// key or a bearer-token source; the default network validation accepts
// public https only, so loopback and private endpoints must relax
// Provider.Validation (see [NewOllama] and the vps package).
//
// Stability: Beta — API-checked; may change with a changelog callout.
package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"

	"github.com/kombifyio/SpeechKit/pkg/speechkit"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
)

const openAICompatMaxResponse = 1 << 20

// Provider implements stt.STTProvider for any endpoint speaking
// the OpenAI /v1/audio/transcriptions API (OpenAI, Groq, VPS whisper-server, etc.).
//
// BaseURL is user-supplied configuration. It is validated against Validation
// on every request (Transcribe, Health). The default Validation is strict:
// only public https:// endpoints are accepted. Self-hosted VPS and local
// whisper-server require relaxing Validation — see pkg/speechkit/x/stt/vps.
type Provider struct {
	name    string
	BaseURL string
	APIKey  string
	// BearerToken, when set, wins over APIKey: it is called per request and
	// the token rides "Authorization: Bearer". Hosts set it when the endpoint
	// authenticates with an identity provider (Microsoft Entra on Foundry)
	// instead of a static key.
	BearerToken speechkit.BearerTokenFunc
	Model       string
	Validation  netsec.ValidationOptions
	client      *http.Client
}

// authorize attaches the credential: a freshly minted bearer token when a
// token source is configured, otherwise the static API key.
func (p *Provider) authorize(ctx context.Context, req *http.Request) error {
	if p.BearerToken != nil {
		token, err := p.BearerToken(ctx)
		if err != nil {
			return fmt.Errorf("%s: bearer token: %w", p.name, err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+p.APIKey)
	return nil
}

// Options configures [New] and the vendor constructors.
type Options struct {
	// Name is the provider name reported by Name(), for example "groq".
	Name string
	// BaseURL is the endpoint root, without the /v1/audio/transcriptions path.
	BaseURL string
	// APIKey is sent as a bearer token.
	APIKey string
	// Model is the transcription model id.
	Model string
}

// New creates a provider for any OpenAI-compatible STT
// endpoint. Default Validation is strict (public https only). Callers with a
// non-public endpoint (loopback, RFC1918) must set Validation explicitly.
func New(opts Options) *Provider {
	p := &Provider{
		name:    opts.Name,
		BaseURL: opts.BaseURL,
		APIKey:  opts.APIKey,
		Model:   opts.Model,
		// Validation zero-value = strict: public https only, no loopback, no private IPs.
	}
	p.client = netsec.NewSafeHTTPClient(netsec.ClientOptions{Timeout: 30 * time.Second, DialValidation: &p.Validation})
	return p
}

// NewOllama creates a provider for Ollama-compatible local
// transcription endpoints. Ollama runs on loopback by default and can be
// pointed at a user-managed self-hosted URL.
//
// Only BaseURL and Model are read; empty values select
// "http://localhost:11434" and "gemma4:e4b".
func NewOllama(opts Options) *Provider {
	baseURL := strings.TrimSpace(opts.BaseURL)
	if baseURL == "" {
		baseURL = "http://localhost:11434"
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = "gemma4:e4b"
	}
	p := New(Options{Name: "ollama", BaseURL: baseURL, Model: model})
	p.Validation = netsec.ValidationOptions{
		AllowLoopback: true,
		AllowPrivate:  true,
		AllowHTTP:     true,
	}
	p.client = netsec.NewSafeHTTPClient(netsec.ClientOptions{Timeout: 60 * time.Second, DialValidation: &p.Validation})
	return p
}

// NewOpenAI creates a provider for the OpenAI transcription API on its
// current file transcription model, gpt-transcribe. Empty BaseURL and Model
// select "https://api.openai.com" and [OpenAIDefaultModel]; Name is fixed.
func NewOpenAI(opts Options) *Provider {
	return New(withDefaults(opts, "openai", "https://api.openai.com", OpenAIDefaultModel))
}

// withDefaults fixes the vendor name and fills an empty BaseURL and Model.
func withDefaults(opts Options, name, baseURL, model string) Options {
	opts.Name = name
	if strings.TrimSpace(opts.BaseURL) == "" {
		opts.BaseURL = baseURL
	}
	if strings.TrimSpace(opts.Model) == "" {
		opts.Model = model
	}
	return opts
}

// OpenAIDefaultModel is the OpenAI transcription model used when none is
// configured. It replaced the deprecated whisper-1 and gpt-4o transcribe
// family (shutdown 2027-02-26).
const OpenAIDefaultModel = "gpt-transcribe"

// NewGroq creates a provider for the Groq Whisper API. Empty BaseURL and Model
// select "https://api.groq.com/openai" and "whisper-large-v3-turbo"; Name is
// fixed.
func NewGroq(opts Options) *Provider {
	return New(withDefaults(opts, "groq", "https://api.groq.com/openai", "whisper-large-v3-turbo"))
}

// Mistral AI's transcription API (Voxtral) takes the OpenAI multipart shape.
// Its default endpoint is the EU host, which is what admits the provider under
// the EU data profile (see [Provider.EUEndpoint]).
const (
	// MistralEUBaseURL is Mistral AI's EU endpoint, the default of [NewMistral].
	MistralEUBaseURL = "https://api.eu.mistral.ai"
	// MistralDefaultModel is the Voxtral transcription model used when none is
	// configured; voxtral-small-transcribe-3 is the higher-accuracy tier.
	MistralDefaultModel = "voxtral-mini-transcribe-3"

	mistralProvider = "mistral"
	mistralEUHost   = "api.eu.mistral.ai"
)

// NewMistral creates a provider for Mistral AI's Voxtral transcription API.
// Empty BaseURL and Model select [MistralEUBaseURL] and [MistralDefaultModel];
// Name is fixed. Vocabulary terms travel as repeated context_bias fields and
// never as a prompt, and the language is sent as its ISO primary subtag.
func NewMistral(opts Options) *Provider {
	return New(withDefaults(opts, mistralProvider, MistralEUBaseURL, MistralDefaultModel))
}

// EUEndpoint implements [stt.EUEndpointChecker]. Every provider this adapter
// serves reports true except Mistral AI, which is EU-qualified only on its EU
// host: a configured base URL on any other host (including a plain http one)
// is refused under the EU data profile.
func (p *Provider) EUEndpoint() bool {
	if p.name != mistralProvider {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(p.BaseURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	return strings.EqualFold(u.Hostname(), mistralEUHost)
}

// requestClient returns the HTTP client for one request. Under the EU data
// profile a Mistral request must stay on the EU host: a non-EU endpoint is
// refused and redirects away from the original host are rejected.
func (p *Provider) requestClient(ctx context.Context) (*http.Client, error) {
	if p.name != mistralProvider || !netsec.DataProfileEU(ctx) {
		return p.client, nil
	}
	if err := netsec.EUVoiceProfileError(ctx); err != nil {
		return nil, err
	}
	if !p.EUEndpoint() {
		return nil, fmt.Errorf("data_profile_processor_ineligible: mistral endpoint is not the EU host")
	}
	return netsec.EUVoiceClient(p.client), nil
}

// mistralLanguage reduces a locale ("de-DE", "en_US") to the ISO primary
// subtag the Voxtral language field accepts.
func mistralLanguage(language string) string {
	language = strings.ToLower(strings.TrimSpace(language))
	if i := strings.IndexAny(language, "-_"); i > 0 {
		language = language[:i]
	}
	return language
}

// Transcribe sends audio to the OpenAI-compatible /v1/audio/transcriptions endpoint.
func (p *Provider) Transcribe(ctx context.Context, audio []byte, opts stt.TranscribeOpts) (*stt.Result, error) {
	client, err := p.requestClient(ctx)
	if err != nil {
		return nil, err
	}
	endpoint, err := netsec.BuildEndpoint(p.BaseURL, "v1/audio/transcriptions", p.Validation)
	if err != nil {
		return nil, fmt.Errorf("%s endpoint: %w", p.name, err)
	}
	model := stt.FirstNonEmptyTrimmed(opts.Model, p.Model)
	resolved := stt.ResolveTranscribeOptionsWithManifest(p.TranscribeManifest(model), "", opts, provideropts.Values{
		provideropts.OptionLanguage: stt.LanguageMulti,
	}, nil)

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	part, err := writer.CreateFormFile("file", "audio.wav")
	if err != nil {
		return nil, fmt.Errorf("create form file: %w", err)
	}
	if _, err := part.Write(stt.EnsureTranscriptionWAV(audio)); err != nil {
		return nil, fmt.Errorf("write audio data: %w", err)
	}

	language := resolved.APILanguage()
	if p.name == mistralProvider {
		language = mistralLanguage(language)
	}
	if language != "" {
		if err := writer.WriteField("language", language); err != nil {
			return nil, fmt.Errorf("write language field: %w", err)
		}
	}

	if err := writer.WriteField("model", model); err != nil {
		return nil, fmt.Errorf("write model field: %w", err)
	}
	if resolved.Prompt != "" && p.name != mistralProvider {
		if err := writer.WriteField("prompt", resolved.Prompt); err != nil {
			return nil, fmt.Errorf("write prompt field: %w", err)
		}
	}
	if p.name == mistralProvider {
		if err := writeListField(writer, "context_bias", provideropts.CapKeyterms(resolved.Keyterms, provideropts.MistralKeytermLimits)); err != nil {
			return nil, err
		}
	}
	if p.name == "openai" && acceptsGPTTranscribeFields(model) {
		if err := writeListField(writer, "keywords[]", resolved.Keyterms); err != nil {
			return nil, err
		}
		if err := writeListField(writer, "languages[]", resolved.LanguageHints); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close multipart writer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if err := p.authorize(ctx, req); err != nil {
		return nil, err
	}

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s request: %w", p.name, stt.ClassifyTransportError(p.name, err))
	}
	defer resp.Body.Close() //nolint:errcheck // response body close error is not actionable
	duration := time.Since(start)

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, openAICompatMaxResponse))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, stt.HTTPError(p.name, resp, respBody)
	}

	var result struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}

	lang := stt.FirstNonEmptyTrimmed(resolved.Language, stt.LanguageMulti)

	return &stt.Result{
		Text:     result.Text,
		Language: lang,
		Duration: duration,
		Provider: p.Name(),
		Model:    model,
	}, nil
}

// TranscribeManifest returns the batch recognition definition for model, or
// the configured model when empty. Older OpenAI transcription models use the
// prompt channel because this adapter only sends keywords/languages to the
// gpt-transcribe family. Hosts can preview this same manifest with customize.
func (p *Provider) TranscribeManifest(model string) provideropts.ProviderOptionManifest {
	if p.name == mistralProvider {
		if manifest, ok := provideropts.FindManifest(p.name, provideropts.ModalitySTT); ok {
			return manifest
		}
	}
	if p.name == "openai" && acceptsGPTTranscribeFields(stt.FirstNonEmptyTrimmed(model, p.Model)) {
		if manifest, ok := provideropts.FindManifest(p.name, provideropts.ModalitySTT); ok {
			return manifest
		}
	}
	// Identity alone cannot select another adapter's native wire shape:
	// generic routes, including Foundry, serialize the multipart prompt.
	return provideropts.OpenAICompatibleSTTManifest(p.name)
}

// acceptsGPTTranscribeFields reports whether an OpenAI model takes the
// keywords and languages fields; only the gpt-transcribe family does.
func acceptsGPTTranscribeFields(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "gpt-transcribe")
}

func writeListField(writer *multipart.Writer, field string, values []string) error {
	for _, value := range values {
		if value = strings.TrimSpace(value); value == "" {
			continue
		}
		if err := writer.WriteField(field, value); err != nil {
			return fmt.Errorf("write %s field: %w", field, err)
		}
	}
	return nil
}

// Name returns the provider identifier.
func (p *Provider) Name() string {
	return p.name
}

// Health checks provider reachability. Tries GET /health first (whisper-server),
// then falls back to GET /v1/models (OpenAI, Groq).
func (p *Provider) Health(ctx context.Context) error {
	healthURL, err := netsec.BuildEndpoint(p.BaseURL, "health", p.Validation)
	if err != nil {
		return fmt.Errorf("%s endpoint: %w", p.name, err)
	}

	req, err := http.NewRequestWithContext(ctx, "GET", healthURL, http.NoBody)
	if err != nil {
		return err
	}
	if err := p.authorize(ctx, req); err != nil {
		return err
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s health: %w", p.name, err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		return nil
	}

	// Fallback: try /v1/models (OpenAI, Groq don't have /health).
	modelsURL, err := netsec.BuildEndpoint(p.BaseURL, "v1/models", p.Validation)
	if err != nil {
		return fmt.Errorf("%s endpoint: %w", p.name, err)
	}

	req, err = http.NewRequestWithContext(ctx, "GET", modelsURL, http.NoBody)
	if err != nil {
		return err
	}
	if err := p.authorize(ctx, req); err != nil {
		return err
	}

	resp, err = p.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s health: %w", p.name, err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return stt.HTTPError(p.name+" health", resp, nil)
	}
	return nil
}

// SetHTTPClient replaces the provider's HTTP client. Deployments a user runs
// themselves need a longer timeout than a managed API does, and the client is
// built from validation options the caller has already relaxed.
func (p *Provider) SetHTTPClient(client *http.Client) {
	if client != nil {
		p.client = client
	}
}

// Capabilities reports the speech-to-text baseline every provider satisfies.
func (p *Provider) Capabilities() []speechkit.Capability {
	if p.SupportsDictationStream() {
		return append(stt.BaseCapabilities(), speechkit.CapabilityNativeDictationStream)
	}
	return stt.BaseCapabilities()
}
