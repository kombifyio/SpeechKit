//go:build linux

package core

import (
	"context"
	"strings"
	"sync"

	"github.com/kombifyio/SpeechKit/app/internal/config"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/stt/geminitranscribe"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/live/gemini"
)

// With [providers.google] vertex_project and vertex_location set, every Gemini
// consumer of the server (Gemini Live, Gemini TTS, Gemini Transcribe) runs on
// Vertex AI with the host's Application Default Credentials (on Cloud Run the
// service's runtime account) and none reads the Google AI API key.

// googleVertexCredentials detects the Application Default Credentials for
// Vertex AI once per process, so all Gemini consumers share one cached token.
var googleVertexCredentials = sync.OnceValues(gemini.DetectVertexCredentials)

// googleVertexToken mints a Vertex AI access token from the shared
// credentials; Gemini TTS calls it per request.
func googleVertexToken(ctx context.Context) (string, error) {
	creds, err := googleVertexCredentials()
	if err != nil {
		return "", err
	}
	token, err := creds.Token(ctx)
	if err != nil {
		return "", err
	}
	return token.Value, nil
}

// googleVertexWhere names the configured Vertex AI project and location for
// status lines, e.g. "my-project/eu".
func googleVertexWhere(cfg *config.Config) string {
	return strings.TrimSpace(cfg.Providers.Google.VertexProject) + "/" + strings.TrimSpace(cfg.Providers.Google.VertexLocation)
}

// geminiTranscribeVertex returns the Vertex AI route of Gemini Transcribe, or
// the credential detection error.
func geminiTranscribeVertex(cfg *config.Config) (*geminitranscribe.Vertex, error) {
	creds, err := googleVertexCredentials()
	if err != nil {
		return nil, err
	}
	return &geminitranscribe.Vertex{
		Project:     strings.TrimSpace(cfg.Providers.Google.VertexProject),
		Location:    strings.TrimSpace(cfg.Providers.Google.VertexLocation),
		Credentials: creds,
	}, nil
}
