package tts

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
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

func TestDeepgramReadsEachLanguageWithItsOwnVoice(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ configured, named, locale, want string }{
		{"aura-2-thalia-en", "", "de-DE", "aura-2-viktoria-de"},
		{"aura-2-apollo-en", "", "de", "aura-2-julius-de"},
		{"aura-2-thalia-en", "", "fr", "aura-2-agathe-fr"},
		{"aura-2-lara-de", "", "de", "aura-2-lara-de"},
		{"aura-2-thalia-en", "", "", "aura-2-thalia-en"},
		{"aura-2-thalia-en", "aura-2-julius-de", "en", "aura-2-julius-de"},
		{"", "flux-kit-en", "es", "aura-2-celeste-es"},
		{"aura-2-thalia-en", "", "ar", ""},
	} {
		voice, _, err := NewDeepgram(DeepgramOpts{APIKey: "test-key", Model: c.configured}).resolve(SynthesizeOpts{Locale: c.locale, Voice: c.named})
		if voice != c.want || errors.Is(err, ErrLanguageUnsupported) != (c.want == "") {
			t.Errorf("%+v: voice %q, err %v", c, voice, err)
		}
	}

	next := &voiceRecorder{}
	router := NewRouter(StrategyCloudFirst, NewDeepgram(DeepgramOpts{APIKey: "test-key"}), next)
	if _, err := router.Synthesize(context.Background(), "test", SynthesizeOpts{Locale: "hi", Voice: "flux-kit-en"}); err != nil || next.asked != "hi/" {
		t.Errorf("next provider asked %q, err %v; want the language without the Deepgram voice", next.asked, err)
	}
	if _, err := router.Synthesize(context.Background(), "你好", SynthesizeOpts{Locale: "zh-Hans"}); err != nil || next.asked != "zh-Hans/" {
		t.Errorf("zh-Hans fallback asked %q, err %v; want zh-Hans/", next.asked, err)
	}
}

func TestOpenAIRefusesUnsupportedLanguageAndRouterPreservesRealErrors(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("fake-mp3"))
	}))
	defer srv.Close()

	oa := NewOpenAI(OpenAIOpts{APIKey: "test-key", Voice: "coral"})
	oa.BaseURL = srv.URL
	oa.Validation = netsec.ValidationOptions{AllowLoopback: true, AllowHTTP: true}

	// All seven supported languages succeed without error.
	for _, locale := range []string{"de", "de-DE", "es", "fr", "ar", "hi", "zh-Hans", "en", "", "auto"} {
		res, err := oa.Synthesize(context.Background(), "hello", SynthesizeOpts{Locale: locale})
		if err != nil || res == nil || res.Voice != "coral" {
			t.Errorf("openai locale %q: res=%v err=%v, want coral/nil", locale, res, err)
		}
	}

	// Unsupported language is refused with ErrLanguageUnsupported before calling upstream.
	if _, err := oa.Synthesize(context.Background(), "Qapla", SynthesizeOpts{Locale: "tlh"}); !errors.Is(err, ErrLanguageUnsupported) {
		t.Errorf("openai unsupported locale tlh: err=%v, want ErrLanguageUnsupported", err)
	}

	// Explicit voice override still wins.
	if res, err := oa.Synthesize(context.Background(), "Qapla", SynthesizeOpts{Locale: "tlh", Voice: "nova"}); err != nil || res.Voice != "nova" {
		t.Errorf("openai explicit voice override: res=%v err=%v, want nova/nil", res, err)
	}

	// Router across [deepgram, openai] refuses tlh with ErrLanguageUnsupported.
	router := NewRouter(StrategyCloudFirst, NewDeepgram(DeepgramOpts{APIKey: "test-key", Model: "aura-2-thalia-en"}), oa)
	if _, err := router.Synthesize(context.Background(), "Qapla", SynthesizeOpts{Locale: "tlh"}); !errors.Is(err, ErrLanguageUnsupported) {
		t.Errorf("router [deepgram, openai] tlh: err=%v, want ErrLanguageUnsupported", err)
	}

	// DefaultVoice stays for its own language, adapts on mismatch, and clears on fallback.
	dg := NewDeepgram(DeepgramOpts{APIKey: "test-key", Model: "aura-2-thalia-en"})
	if v, _, err := dg.resolve(SynthesizeOpts{Locale: "en", DefaultVoice: "aura-2-apollo-en"}); err != nil || v != "aura-2-apollo-en" {
		t.Errorf("deepgram DefaultVoice on en: v=%q err=%v, want aura-2-apollo-en", v, err)
	}
	if v, _, err := dg.resolve(SynthesizeOpts{Locale: "de", DefaultVoice: "aura-2-apollo-en"}); err != nil || v != "aura-2-julius-de" {
		t.Errorf("deepgram DefaultVoice on de: v=%q err=%v, want aura-2-julius-de", v, err)
	}
	if res, err := router.Synthesize(context.Background(), "مرحبا", SynthesizeOpts{Locale: "ar", DefaultVoice: "aura-2-apollo-en"}); err != nil || res.Provider != "openai" || res.Voice != "coral" {
		t.Errorf("router [deepgram, openai] ar with Deepgram DefaultVoice: res=%+v err=%v, want openai/coral", res, err)
	}
	if res, err := oa.Synthesize(context.Background(), "Hallo", SynthesizeOpts{Locale: "de", DefaultVoice: "ash"}); err != nil || res.Voice != "ash" {
		t.Errorf("openai DefaultVoice on supported de: res=%+v err=%v, want ash", res, err)
	}
	if _, err := oa.Synthesize(context.Background(), "Qapla", SynthesizeOpts{Locale: "tlh", DefaultVoice: "ash"}); !errors.Is(err, ErrLanguageUnsupported) {
		t.Errorf("openai DefaultVoice on unsupported tlh: err=%v, want ErrLanguageUnsupported", err)
	}

	// Router does not mask a transient failure with a later provider's ErrLanguageUnsupported.
	transient := errors.New("upstream 500")
	mixed := NewRouter(StrategyCloudFirst, &failingProvider{err: transient}, NewDeepgram(DeepgramOpts{APIKey: "test-key"}))
	if _, err := mixed.Synthesize(context.Background(), "مرحبا", SynthesizeOpts{Locale: "ar"}); !errors.Is(err, transient) || errors.Is(err, ErrLanguageUnsupported) {
		t.Errorf("router [failing, deepgram] ar: err=%v, want transient error (not ErrLanguageUnsupported)", err)
	}
}

type failingProvider struct{ err error }

func (f *failingProvider) Synthesize(context.Context, string, SynthesizeOpts) (*Result, error) {
	return nil, f.err
}
func (*failingProvider) Name() string                 { return "failing" }
func (*failingProvider) Kind() ProviderKind           { return ProviderKindDirectProvider }
func (*failingProvider) Health(context.Context) error { return nil }

type voiceRecorder struct{ asked string }

func (v *voiceRecorder) Synthesize(_ context.Context, _ string, opts SynthesizeOpts) (*Result, error) {
	v.asked = opts.Locale + "/" + opts.Voice
	return &Result{}, nil
}
func (*voiceRecorder) Name() string                 { return "next" }
func (*voiceRecorder) Kind() ProviderKind           { return ProviderKindDirectProvider }
func (*voiceRecorder) Health(context.Context) error { return nil }
