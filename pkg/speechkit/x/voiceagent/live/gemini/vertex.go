package gemini

import (
	"context"
	"errors"
	"strings"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
	"google.golang.org/genai"
)

// vertexLiveAPIVersion is the Live API version on Vertex AI: the endpoint is
// wss://<location>-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1.LlmBidiService/BidiGenerateContent
// (the "eu" and "us" multi-regions are served from aiplatform.<mr>.rep.googleapis.com).
const vertexLiveAPIVersion = "v1"

// vertexScope is the OAuth scope Vertex AI accepts for Live sessions.
const vertexScope = "https://www.googleapis.com/auth/cloud-platform"

// Vertex routes Gemini Live sessions through Vertex AI in a Google Cloud
// project instead of the Gemini API (AI Studio). The project's Cloud Billing
// account pays for the sessions, and an OAuth access token authenticates them:
// the Live API on Vertex takes no API key.
type Vertex struct {
	// Project is the Google Cloud project ID that serves and pays for the
	// sessions, e.g. "my-project".
	Project string
	// Location is the Vertex AI location that serves the model, e.g. "eu"
	// (multi-region) or "europe-west4". Which models a location serves
	// differs per model and project.
	Location string
	// Model is the Live model every dialogue session connects to, e.g.
	// "gemini-3.8-live". Vertex does not serve every Gemini API Live model, so
	// a session that asks for one connects to this model instead. Empty keeps
	// the requested model. Translation sessions always keep theirs.
	Model string
	// Credentials authenticate the sessions. Nil detects Application Default
	// Credentials at every connect (the metadata server on Cloud Run, or
	// GOOGLE_APPLICATION_CREDENTIALS); share one value from
	// [DetectVertexCredentials] so all sessions reuse its cached token.
	Credentials *auth.Credentials
}

// DetectVertexCredentials returns Application Default Credentials scoped for
// Vertex AI. On Cloud Run they are the service's runtime account, which needs
// the Vertex AI User role (roles/aiplatform.user) in [Vertex.Project].
func DetectVertexCredentials() (*auth.Credentials, error) {
	return credentials.DetectDefault(&credentials.DetectOptions{Scopes: []string{vertexScope}})
}

// NewVertex creates a Gemini Live provider that connects through Vertex AI.
// It ignores [live.LiveConfig.APIKey].
func NewVertex(v Vertex) *Provider {
	p := New()
	v.Project = strings.TrimSpace(v.Project)
	v.Location = strings.TrimSpace(v.Location)
	v.Model = strings.TrimSpace(v.Model)
	p.vertex = &v
	return p
}

// Transport names the provider's connection route: "vertex" or "gemini-api".
func (g *Provider) Transport() string {
	if g.vertex != nil {
		return "vertex"
	}
	return "gemini-api"
}

// InEU reports whether the provider keeps its sessions inside the EU: on
// Vertex AI in an EU location. The Gemini API transport has no regional
// guarantee.
func (g *Provider) InEU() bool {
	return g.vertex != nil && VertexLocationInEU(g.vertex.Location)
}

// vertexEULocations are the Vertex AI locations inside the EU: the "eu"
// multi-region and the regions in EU member states. London and Zurich are
// European but outside the EU.
var vertexEULocations = map[string]bool{
	"eu": true, "europe-west1": true, "europe-west3": true, "europe-west4": true,
	"europe-west8": true, "europe-west9": true, "europe-west10": true, "europe-west12": true,
	"europe-north1": true, "europe-north2": true, "europe-central2": true, "europe-southwest1": true,
}

// VertexLocationInEU reports whether a Vertex AI location processes inside
// the EU.
func VertexLocationInEU(location string) bool {
	return vertexEULocations[strings.ToLower(strings.TrimSpace(location))]
}

// vertexLocation is the Vertex AI location sessions run in; empty on the
// Gemini API transport.
func (g *Provider) vertexLocation() string {
	if g.vertex == nil {
		return ""
	}
	return g.vertex.Location
}

func (v *Vertex) validate() error {
	if v.Project == "" || v.Location == "" {
		return errors.New("gemini live: Vertex AI needs a project and a location")
	}
	return nil
}

// servedModel returns the model a session connects to: on Vertex with a
// configured model, every dialogue model maps to it.
func (g *Provider) servedModel(model string) string {
	model = strings.TrimSpace(model)
	if g.vertex == nil || g.vertex.Model == "" || model == "" {
		return model
	}
	if geminiLiveCapabilities(model).isTranslate {
		return model
	}
	return g.vertex.Model
}

// withServedModels returns cfg with its primary and fallback models mapped to
// the models the transport serves. On Vertex with a configured model both map
// to it, so the fallback is skipped as no longer distinct.
func (g *Provider) withServedModels(cfg live.LiveConfig) live.LiveConfig {
	cfg.Model = g.servedModel(resolvedGeminiLiveModel(cfg))
	if fallback := strings.TrimSpace(cfg.FallbackModel); fallback != "" {
		cfg.FallbackModel = g.servedModel(fallback)
	}
	return cfg
}

// newClient builds the genai client for the provider's transport.
func (g *Provider) newClient(ctx context.Context, cfg live.LiveConfig) (*genai.Client, error) {
	if g.vertex == nil {
		return genai.NewClient(ctx, &genai.ClientConfig{
			APIKey:      cfg.APIKey,
			Backend:     genai.BackendGeminiAPI,
			HTTPOptions: buildGeminiLiveHTTPOptions(cfg),
		})
	}
	if err := g.vertex.validate(); err != nil {
		return nil, err
	}
	return genai.NewClient(ctx, &genai.ClientConfig{
		Backend:     genai.BackendVertexAI,
		Project:     g.vertex.Project,
		Location:    g.vertex.Location,
		Credentials: g.vertex.Credentials,
		HTTPOptions: genai.HTTPOptions{APIVersion: vertexLiveAPIVersion},
	})
}
