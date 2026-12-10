package geminitranscribe

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"cloud.google.com/go/auth"
	"google.golang.org/genai"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
)

// vertexAPIVersion is the Vertex AI API version of both paths: batch
// generateContent and the Live API.
const vertexAPIVersion = "v1"

// Vertex routes Gemini Transcribe through Vertex AI in a Google Cloud project
// instead of the Gemini API. The project's Cloud Billing account pays, and an
// OAuth access token authenticates: Vertex takes no API key.
//
// Vertex does not serve Gemini Transcribe on its Interactions endpoint, so the
// batch path calls generateContent with generationConfig.audioTranscriptionConfig
// (the same mode, language codes and custom vocabulary). Live dictation runs on
// the Vertex Live API.
type Vertex struct {
	// Project is the Google Cloud project ID that serves and pays for the
	// requests.
	Project string
	// Location is the Vertex AI location, e.g. "eu" (multi-region) or
	// "global". Which models a location serves differs per model.
	Location string
	// Credentials authenticate the requests, e.g. Application Default
	// Credentials with the cloud-platform scope (on Cloud Run the service's
	// runtime account, which needs roles/aiplatform.user in Project).
	Credentials *auth.Credentials
}

func (v *Vertex) validate() error {
	if v.Project == "" || v.Location == "" || v.Credentials == nil {
		return errors.New("gemini transcribe: Vertex AI needs a project, a location and credentials")
	}
	if !vertexLocationValid(v.Location) {
		return errors.New("gemini transcribe: Vertex AI location must be a location id such as \"eu\" or \"europe-west4\"")
	}
	return nil
}

// vertexLocationValid keeps the location a plain id: it becomes part of the
// endpoint host.
func vertexLocationValid(location string) bool {
	for _, r := range location {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return location != ""
}

// vertexBaseURL is the Vertex AI host of a location: the global endpoint, the
// "eu"/"us" multi-region hosts, or the regional host.
func vertexBaseURL(location string) string {
	switch location {
	case "", "global":
		return "https://aiplatform.googleapis.com"
	case "eu", "us":
		return "https://aiplatform." + location + ".rep.googleapis.com"
	default:
		return "https://" + location + "-aiplatform.googleapis.com"
	}
}

// vertexRequest is the generateContent body: the audio as the user turn and
// the transcription settings in generationConfig.audioTranscriptionConfig.
type vertexRequest struct {
	Contents         []vertexContent        `json:"contents"`
	GenerationConfig vertexGenerationConfig `json:"generationConfig"`
}

type vertexContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []vertexPart `json:"parts"`
}

type vertexPart struct {
	Text       string            `json:"text,omitempty"`
	InlineData *vertexInlineData `json:"inlineData,omitempty"`
}

type vertexInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type vertexGenerationConfig struct {
	AudioTranscriptionConfig *genai.AudioTranscriptionConfig `json:"audioTranscriptionConfig"`
}

type vertexResponse struct {
	Candidates []struct {
		Content      vertexContent `json:"content"`
		FinishReason string        `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
}

// transcriptionMode maps the provider mode onto the API enum.
func (p *Provider) transcriptionMode() genai.AudioTranscriptionConfigMode {
	if p.Mode == ModeVerbatim {
		return genai.AudioTranscriptionConfigModeVerbatim
	}
	return genai.AudioTranscriptionConfigModeSmart
}

// transcribeVertex is Transcribe on Vertex AI: POST
// /v1/projects/{p}/locations/{l}/publishers/google/models/{m}:generateContent
// with a bearer token from the credentials.
func (p *Provider) transcribeVertex(ctx context.Context, audio []byte, model string, resolved stt.ResolvedTranscribeOptions) (*stt.Result, error) {
	if err := p.Vertex.validate(); err != nil {
		return nil, err
	}
	baseURL := p.BaseURL
	if baseURL == "" || baseURL == defaultBaseURL {
		baseURL = vertexBaseURL(p.Vertex.Location)
	}
	path := vertexAPIVersion + "/projects/" + url.PathEscape(p.Vertex.Project) + "/locations/" + url.PathEscape(p.Vertex.Location) +
		"/publishers/google/models/" + url.PathEscape(model) + ":generateContent"
	endpoint, err := netsec.BuildEndpoint(baseURL, path, p.Validation)
	if err != nil {
		return nil, fmt.Errorf("gemini endpoint: %w", err)
	}
	body, err := json.Marshal(vertexRequest{
		Contents: []vertexContent{{Role: "user", Parts: []vertexPart{{InlineData: &vertexInlineData{
			MimeType: audioMimeTypeWAV,
			Data:     base64.StdEncoding.EncodeToString(stt.EnsureTranscriptionWAV(audio)),
		}}}}},
		GenerationConfig: vertexGenerationConfig{AudioTranscriptionConfig: &genai.AudioTranscriptionConfig{
			LanguageCodes:    languageCodes(resolved.APILanguage(), resolved.LanguageHints),
			CustomVocabulary: nonEmpty(resolved.Keyterms),
			Mode:             p.transcriptionMode(),
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal gemini request: %w", err)
	}
	token, err := p.Vertex.Credentials.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("gemini transcribe: Vertex AI token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create gemini request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token.Value)
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gemini request: %w", stt.ClassifyTransportError("gemini", err))
	}
	defer resp.Body.Close() //nolint:errcheck // response body close error is not actionable
	duration := time.Since(start)

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, stt.MaxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read gemini response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, stt.HTTPError("gemini", resp, respBody)
	}
	var result vertexResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("parse gemini response: %w", err)
	}
	if len(result.Candidates) == 0 {
		if result.PromptFeedback != nil && result.PromptFeedback.BlockReason != "" {
			return nil, fmt.Errorf("gemini request blocked (%s)", result.PromptFeedback.BlockReason)
		}
		return nil, errors.New("gemini response without candidates")
	}
	var text strings.Builder
	for _, part := range result.Candidates[0].Content.Parts {
		text.WriteString(part.Text)
	}
	return &stt.Result{
		Text:     strings.TrimSpace(text.String()),
		Language: stt.FirstNonEmptyTrimmed(resolved.APILanguage(), stt.LanguageMulti),
		Duration: duration,
		Provider: p.Name(),
		Model:    model,
	}, nil
}

// connectVertexLive opens a Live transcription session on Vertex AI.
func (p *Provider) connectVertexLive(ctx context.Context, model string, cfg *genai.LiveConnectConfig) (liveSession, error) {
	if err := p.Vertex.validate(); err != nil {
		return nil, err
	}
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		Backend:     genai.BackendVertexAI,
		Project:     p.Vertex.Project,
		Location:    p.Vertex.Location,
		Credentials: p.Vertex.Credentials,
		HTTPOptions: genai.HTTPOptions{APIVersion: vertexAPIVersion},
	})
	if err != nil {
		return nil, fmt.Errorf("gemini live transcription client: %w", err)
	}
	return client.Live.Connect(ctx, model, cfg)
}

// vertexHealth checks that the credentials mint a token; it makes no Vertex
// AI call.
func (p *Provider) vertexHealth(ctx context.Context) error {
	if err := p.Vertex.validate(); err != nil {
		return err
	}
	if _, err := p.Vertex.Credentials.Token(ctx); err != nil {
		return fmt.Errorf("gemini health: Vertex AI token: %w", err)
	}
	return nil
}
