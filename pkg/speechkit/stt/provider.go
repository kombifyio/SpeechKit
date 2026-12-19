// Package stt defines the SpeechKit speech-to-text contracts: the
// [STTProvider] interface, transcribe options and results, the [Router]
// that picks a provider per request, the AsTranscriber bridge into the
// pipeline, and the helpers the adapters share. It names no provider.
//
// The concrete adapters live in subpackages: local (whisper.cpp built-in),
// openaicompat (OpenAI, Groq, Ollama and other compatible servers), vps
// (self-hosted whisper-server), huggingface, openrouter, deepgram,
// assemblyai and azurespeech; allproviders assembles all of them and
// sttcontract is their conformance suite. Every adapter dials through
// [github.com/kombifyio/SpeechKit/pkg/speechkit/netsec].
//
// Stability: Stable — no breaking change without a minor version bump and a changelog callout.
package stt

import (
	"context"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
)

// STTProvider defines the interface for all speech-to-text backends.
//
// It is the provider-facing contract (the SPI): implement it to add a backend,
// hand it to a Router for fallback and routing, and bridge it to the kernel's
// host-facing speechkit.Transcriber with AsTranscriber. Hosts consume
// Transcriber; providers implement STTProvider.
type STTProvider interface {
	// Transcribe sends audio data to the STT backend and returns the transcription.
	Transcribe(ctx context.Context, audio []byte, opts TranscribeOpts) (*Result, error)

	// Name returns the provider identifier (e.g. "local", "vps", "huggingface").
	Name() string

	// Health checks if the provider is reachable and ready.
	Health(ctx context.Context) error
}

// ExplicitOnlyProvider is an optional interface for an opt-in provider that
// must never serve audio nobody directed at it. While ExplicitOnly reports
// true, a [Router] skips the provider in every generic selection and fallback
// loop (batch cloud routing, the dynamic strategy, the parallel race, realtime
// dictation and speaker streams) and uses it only for a request whose
// [TranscribeOpts.ProviderProfileID] (or stream equivalent) names it. A host
// that registers the provider because the user selected it reports false, and
// the provider then routes like any other cloud provider. A provider without
// this method is never explicit-only, so existing providers behave unchanged.
type ExplicitOnlyProvider interface {
	ExplicitOnly() bool
}

// EUEndpointChecker is an optional interface for a provider whose endpoint is
// configurable and whose EU qualification depends on it. Under the EU data
// profile a [Router] drops a provider whose EUEndpoint reports false; a
// provider without this method is judged by name alone.
type EUEndpointChecker interface {
	EUEndpoint() bool
}

// TranscribeOpts configures a single transcription request.
type TranscribeOpts struct {
	// VocabularyHints holds dictionary-derived bias; explicit hints remain separate.
	// ResolveTranscribeOptions honors vocabulary_bias opt-outs in every option layer.
	VocabularyHints customize.RecognitionHints
	Language        string   // "de", "en", "auto"; request override only
	Model           string   // Optional: model override
	Prompt          string   // Optional: provider-specific hint prompt for better recognition
	Keyterms        []string // Optional: provider-native vocabulary bias terms
	// ConversationContext carries the preceding dialogue turns (oldest
	// first, no speaker labels) for providers whose models condition on
	// conversational context — e.g. AssemblyAI Universal-3.5 Pro sync
	// accepts up to 100 turns / 4096 chars via conversation_context.
	// Distinct from Prompt (which describes the domain/scenario) and
	// Keyterms (explicit vocabulary). Providers without native support
	// ignore it.
	ConversationContext []string
	// ProviderProfileID prioritizes a provider for this request. Accepts a
	// full provider-profile ID (e.g. "stt.deepgram.nova-3") or a bare
	// provider ID (e.g. "deepgram"); routers move matching providers to the
	// front of their candidate list while keeping the remaining providers as
	// fallbacks. An unknown or unconfigured value changes nothing — a
	// request never hard-fails on an unsatisfiable preference. Mirrors
	// speechkit.DictationStreamOptions.ProviderProfileID for the batch path.
	ProviderProfileID         string
	Speaker                   speaker.Options                // Optional speaker diarization / attribution request
	RequestOptions            provideropts.Values            // Optional explicit request options; highest precedence
	Options                   provideropts.Values            // Optional normalized global/default voice options
	ProviderOptions           provideropts.Values            // Optional normalized overrides for the selected provider
	ProviderOptionsByProvider map[string]provideropts.Values // Optional provider-keyed overrides used by routers
}

// ForProvider returns a copy of o whose ProviderOptions are a clone of the
// original merged with the ProviderOptionsByProvider entry for provider
// (matched case-insensitively). Routers call it for the provider they picked
// so per-provider tuning applies without the caller knowing which one won.
func (o TranscribeOpts) ForProvider(provider string) TranscribeOpts {
	provider = normalizeProviderKey(provider)
	if len(o.ProviderOptionsByProvider) == 0 {
		o.ProviderOptions = o.ProviderOptions.Clone()
		return o
	}
	values := o.ProviderOptions.Clone()
	values = values.Merge(o.ProviderOptionsByProvider[provider])
	o.ProviderOptions = values
	return o
}

func normalizeProviderKey(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

// WordConfidence is a single recognized word with the provider's per-word
// acoustic confidence in [0,1]. It is populated only by providers that expose
// word-level confidence (Deepgram, AssemblyAI); it stays nil for providers
// that do not (Google v1, OpenAI/Groq/HuggingFace Whisper, local whisper.cpp).
// Confidence here is acoustic (how sure the model is it heard this word), not
// semantic — a low value flags a likely mis-recognition or dropped word.
//
// It is an alias of the kernel type so provider results and Transcripts share
// one word type; hosts never convert between the two.
type WordConfidence = speechkit.WordConfidence

// Result holds the output of a transcription.
type Result struct {
	Text       string
	Language   string
	Duration   time.Duration
	Provider   string
	Model      string
	Confidence float64 // If available from the provider
	// Words carries per-word acoustic confidence when the provider exposes it.
	// nil for providers without word-level confidence. Offsets are NOT tracked
	// because downstream vocabulary/punctuation rewriting invalidates them;
	// consumers match on the word text instead.
	Words    []WordConfidence
	Speakers *speaker.DiarizationResult
}
