//go:build linux

package ttsapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kombifyio/SpeechKit/app/internal/config"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/tts"
)

type stubTTSProvider struct {
	err error
}

func (s *stubTTSProvider) Synthesize(context.Context, string, tts.SynthesizeOpts) (*tts.Result, error) {
	return nil, s.err
}
func (*stubTTSProvider) Name() string                 { return "stub" }
func (*stubTTSProvider) Kind() tts.ProviderKind       { return tts.ProviderKindDirectProvider }
func (*stubTTSProvider) Health(context.Context) error { return nil }

func TestSynthesizeReturns422OnUnsupportedLanguageAnd503OnFailure(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"unsupported language", tts.ErrLanguageUnsupported, http.StatusUnprocessableEntity, "language_unsupported"},
		{"transient failure", errors.New("upstream 500"), http.StatusServiceUnavailable, "tts_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := New(&config.Config{}, tts.NewRouter(tts.StrategyCloudFirst, &stubTTSProvider{err: tc.err}))
			mux := http.NewServeMux()
			h.Mount(mux)

			req := httptest.NewRequest(http.MethodPost, "/v1/tts/synthesize", bytes.NewBufferString(`{"text":"Qapla","locale":"tlh"}`))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			var body struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if body.Error.Code != tc.wantCode {
				t.Errorf("code = %q, want %q", body.Error.Code, tc.wantCode)
			}
		})
	}
}

func TestVoicesOrdersDeepgramByPrimaryAndRouterFallback(t *testing.T) {
	t.Parallel()

	readVoices := func(cfg *config.Config) []map[string]any {
		t.Helper()
		h := New(cfg, nil)
		mux := http.NewServeMux()
		h.Mount(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/tts/voices", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/tts/voices status = %d", rec.Code)
		}
		var payload struct {
			Voices []map[string]any `json:"voices"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode voices: %v", err)
		}
		return payload.Voices
	}

	// Production shape: Deepgram pinned primary, OpenAI fallback.
	prod := &config.Config{}
	prod.TTS.Deepgram.Enabled = true
	prod.TTS.Deepgram.Model = "aura-2-thalia-en"
	prod.TTS.OpenAI.Enabled = true
	prod.TTS.OpenAI.Voice = "coral"
	prod.ModelSelection.TTS.PrimaryProfileID = "tts.deepgram.aura-2"
	got := readVoices(prod)
	if len(got) != 2 || got[0]["provider"] != "deepgram" || got[0]["default"] != true || got[1]["provider"] != "openai" || got[1]["default"] != false {
		t.Errorf("prod voices = %+v, want [deepgram(default), openai]", got)
	}

	// Non-primary Deepgram comes after Google (matching BuildRouter order).
	googleFirst := &config.Config{}
	googleFirst.TTS.Google.Enabled = true
	googleFirst.TTS.Deepgram.Enabled = true
	got2 := readVoices(googleFirst)
	if len(got2) != 2 || got2[0]["provider"] != "google" || got2[0]["default"] != true || got2[1]["provider"] != "deepgram" || got2[1]["default"] != false {
		t.Errorf("google+deepgram voices = %+v, want [google(default), deepgram]", got2)
	}
}
