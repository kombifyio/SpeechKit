package tts

import (
	"net/url"
	"testing"
)

// Both Deepgram TTS legs carry mip_opt_out=true as a query parameter so
// customer text never enters Deepgram's training programme (platform-lcd23d).
func TestDeepgramTTSEndpointsCarryMIPOptOut(t *testing.T) {
	t.Parallel()

	q, _ := speakParams("aura-2-thalia-en", "mp3")
	if got := q.Get("mip_opt_out"); got != "true" {
		t.Errorf("REST /v1/speak mip_opt_out = %q, want %q", got, "true")
	}

	flux := NewDeepgramFluxTTS("test-key")
	endpoint, err := flux.endpointWithExpressivity("flux-kit-en", 24000, 0, 0)
	if err != nil {
		t.Fatalf("flux endpoint: %v", err)
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		t.Fatalf("parse flux endpoint %q: %v", endpoint, err)
	}
	if got := u.Query().Get("mip_opt_out"); got != "true" {
		t.Errorf("streaming /v2/speak mip_opt_out = %q, want %q", got, "true")
	}
}
