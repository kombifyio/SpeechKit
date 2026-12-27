//go:build linux

package wyoming

import (
	"bufio"
	"bytes"
	"context"
	"testing"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/tts"
)

type captureTTSProvider struct {
	got tts.SynthesizeOpts
}

func (c *captureTTSProvider) Synthesize(_ context.Context, _ string, opts tts.SynthesizeOpts) (*tts.Result, error) {
	c.got = opts
	return &tts.Result{Audio: []byte{0, 0}, Format: "pcm", SampleRate: 16000, Provider: "capture", Voice: "v"}, nil
}
func (*captureTTSProvider) Name() string                 { return "capture" }
func (*captureTTSProvider) Kind() tts.ProviderKind       { return tts.ProviderKindLocalProvider }
func (*captureTTSProvider) Health(context.Context) error { return nil }

func TestSynthesizePassesDefaultVoiceSeparatelyFromExplicitVoice(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name             string
		syn              Synthesize
		wantVoice        string
		wantDefaultVoice string
		wantLocale       string
	}{
		{
			name:             "language without voice keeps DefaultVoice non-explicit",
			syn:              Synthesize{Text: "Hallo", Voice: &SynthVoice{Language: "de"}},
			wantVoice:        "",
			wantDefaultVoice: "aura-2-apollo-en",
			wantLocale:       "de",
		},
		{
			name:             "echoed advertised DefaultVoice stays non-explicit",
			syn:              Synthesize{Text: "Hallo", Voice: &SynthVoice{Name: "aura-2-apollo-en", Language: "de"}},
			wantVoice:        "",
			wantDefaultVoice: "aura-2-apollo-en",
			wantLocale:       "de",
		},
		{
			name:             "explicit non-default voice wins",
			syn:              Synthesize{Text: "Hallo", Voice: &SynthVoice{Name: "aura-2-thalia-en", Language: "de"}},
			wantVoice:        "aura-2-thalia-en",
			wantDefaultVoice: "aura-2-apollo-en",
			wantLocale:       "de",
		},
		{
			name:             "empty voice object keeps DefaultVoice",
			syn:              Synthesize{Text: "Hello"},
			wantVoice:        "",
			wantDefaultVoice: "aura-2-apollo-en",
			wantLocale:       "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := &captureTTSProvider{}
			srv := &Server{opts: Options{
				TTS:          tts.NewRouter(tts.StrategyLocalFirst, cap),
				DefaultVoice: "aura-2-apollo-en",
			}}
			var out bytes.Buffer
			if ok := srv.synthesize(context.Background(), bufio.NewWriter(&out), tc.syn); !ok {
				t.Fatalf("synthesize returned false")
			}
			if cap.got.Voice != tc.wantVoice || cap.got.DefaultVoice != tc.wantDefaultVoice || cap.got.Locale != tc.wantLocale {
				t.Errorf("got Voice=%q DefaultVoice=%q Locale=%q, want %q / %q / %q",
					cap.got.Voice, cap.got.DefaultVoice, cap.got.Locale,
					tc.wantVoice, tc.wantDefaultVoice, tc.wantLocale)
			}
		})
	}
}
