package deepgram

import (
	"net/url"
	"testing"

	"github.com/kombifyio/SpeechKit/pkg/speechkit"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/stt"
)

// Every customer-content Deepgram STT request carries mip_opt_out=true as a
// query parameter, whether or not the no_store option was set
// (platform-lcd23d). Complete-capture uploads reuse deepgramListenEndpoint,
// so the batch assertion covers them too.
func TestDeepgramEndpointsAlwaysCarryMIPOptOut(t *testing.T) {
	t.Parallel()
	p := New(Options{APIKey: "test-key"})
	format := speaker.AudioFormat{Encoding: speaker.AudioEncodingPCM16, SampleRateHz: 16000, Channels: 1}.Normalized()

	cases := map[string]func() (string, error){
		"batch listen": func() (string, error) {
			return p.deepgramListenEndpoint("nova-3", stt.ResolvedTranscribeOptions{}, nil)
		},
		"speaker streaming": func() (string, error) {
			return p.deepgramStreamingEndpoint("nova-3", "", format)
		},
		"dictation streaming": func() (string, error) {
			return p.deepgramDictationStreamingEndpoint("nova-3", "", speechkit.DictationStreamOptions{}, format)
		},
		"flux streaming": func() (string, error) {
			return p.deepgramFluxEndpoint(DeepgramFluxModelMulti, FluxStreamOptions{}, format)
		},
	}
	for name, build := range cases {
		endpoint, err := build()
		if err != nil {
			t.Fatalf("%s: endpoint: %v", name, err)
		}
		u, err := url.Parse(endpoint)
		if err != nil {
			t.Fatalf("%s: parse endpoint %q: %v", name, endpoint, err)
		}
		if got := u.Query().Get("mip_opt_out"); got != "true" {
			t.Errorf("%s: mip_opt_out = %q, want %q (endpoint %s)", name, got, "true", endpoint)
		}
	}
}
