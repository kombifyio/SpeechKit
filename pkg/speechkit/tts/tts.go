// Package tts exposes the embeddable SpeechKit text-to-speech surface.
//
// Stability: Stable — no breaking change without a minor version bump and a changelog callout.
package tts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/logutil"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/ttsroute"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// ErrMissingRouter is returned by [NewService] and [Service.Synthesize] when
// no [Router] is configured.
var ErrMissingRouter = errors.New("speechkit tts: router is required")

// ErrLanguageUnsupported is returned when a provider has no voice for the
// requested language, instead of reading it with a voice of another one. A
// [Router] then asks its next provider, without the voice the request named:
// it belongs to the provider that does not speak the language.
var ErrLanguageUnsupported = errors.New("no voice speaks this language")

// ttsTracer instruments TTS synthesis. A no-op tracer is used when no
// OpenTelemetry provider is installed, so spans cost nothing.
var ttsTracer = otel.Tracer("github.com/kombifyio/SpeechKit/pkg/speechkit/tts")

// Provider defines the interface for text-to-speech backends.
type Provider interface {
	Synthesize(ctx context.Context, text string, opts SynthesizeOpts) (*Result, error)
	Name() string
	Kind() ProviderKind
	Health(ctx context.Context) error
}

// ProviderKind identifies whether a provider is local, cloud-routed, or a
// direct external API. Router strategies use this instead of provider names.
type ProviderKind string

// Provider kinds, from most to least local. The Router's "-only" strategies
// count the first two as local.
const (
	// ProviderKindLocalBuiltIn runs on the device under SpeechKit's control
	// (the Piper subprocess) and needs no network at all.
	ProviderKindLocalBuiltIn ProviderKind = "local_built_in"
	// ProviderKindLocalProvider is a service the user runs on their own machine
	// or network, such as an OpenAI-compatible Kokoro/openedai-speech server.
	ProviderKindLocalProvider ProviderKind = "local_provider"
	// ProviderKindCloudProvider is a hosted inference platform that routes to
	// models (Hugging Face Inference) rather than a vendor's own API.
	ProviderKindCloudProvider ProviderKind = "cloud_provider"
	// ProviderKindDirectProvider is a vendor's own hosted API (OpenAI, Deepgram
	// Aura, Microsoft Foundry).
	ProviderKindDirectProvider ProviderKind = "direct_provider"
)

// SynthesizeOpts configures a single TTS request.
type SynthesizeOpts struct {
	Locale string
	// Voice is an explicit voice requested by the caller; it wins over
	// language-based selection.
	Voice string
	// DefaultVoice is a server-configured default voice (for example the
	// Wyoming server's advertised voice). Providers keep it when it speaks
	// Locale and pick a voice of Locale otherwise, without treating it as an
	// explicit caller override.
	DefaultVoice    string
	Speed           float64
	Format          string
	Options         provideropts.Values
	ProviderOptions provideropts.Values
	// ProviderOptionsByProvider holds provider-keyed overrides that the Router
	// applies to the selected provider via ForProvider, so one request can
	// carry per-provider tuning without the caller knowing which provider wins.
	ProviderOptionsByProvider map[string]provideropts.Values
}

// ForProvider returns a copy of opts with ProviderOptions merged from the
// provider-keyed overrides for the named provider. The Router calls this for
// the selected provider so per-provider tuning takes effect transparently.
func (o SynthesizeOpts) ForProvider(provider string) SynthesizeOpts {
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

// Result holds the output of a TTS synthesis.
type Result struct {
	Audio      []byte
	Format     string
	SampleRate int
	Duration   time.Duration
	Provider   string
	Voice      string
}

// Strategy determines how Router selects providers.
type Strategy string

// Routing strategies. The Router never reorders providers: the "-first"
// strategies admit every provider and try them in the order the host
// registered them (see [BuildRouter]); the "-only" strategies filter by
// [ProviderKind].
const (
	// StrategyCloudFirst is what [NewRouter] uses for an empty strategy; every
	// provider is eligible.
	StrategyCloudFirst Strategy = "cloud-first"
	// StrategyLocalFirst also admits every provider; local precedence has to
	// come from the host's provider order, not from the Router.
	StrategyLocalFirst Strategy = "local-first"
	// StrategyCloudOnly skips local built-in and local providers.
	StrategyCloudOnly Strategy = "cloud-only"
	// StrategyLocalOnly skips cloud and direct providers.
	StrategyLocalOnly Strategy = "local-only"
)

// Router selects and falls back between TTS providers.
type Router struct {
	mu        sync.RWMutex
	providers []Provider
	strategy  Strategy

	// Logger receives this router's diagnostics. Nil falls back to
	// slog.Default() at log time.
	Logger *slog.Logger
}

// log returns the router's logger, or the default logger when none is set.
func (r *Router) log() *slog.Logger { return logutil.Resolve(r.Logger) }

// NewRouter creates a TTS router with the given strategy and providers.
func NewRouter(strategy Strategy, providers ...Provider) *Router {
	if strategy == "" {
		strategy = StrategyCloudFirst
	}
	return &Router{providers: providers, strategy: strategy}
}

// SetProviders replaces the provider list.
func (r *Router) SetProviders(providers ...Provider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers = providers
}

// Synthesize tries each eligible provider until one succeeds. Per-provider
// option overrides (SynthesizeOpts.ProviderOptionsByProvider) are applied to
// the selected provider, and an OpenTelemetry span records strategy/provider.
func (r *Router) Synthesize(ctx context.Context, text string, opts SynthesizeOpts) (res *Result, err error) {
	ctx, span := ttsTracer.Start(ctx, "tts.synthesize", trace.WithAttributes(
		attribute.String("speechkit.tts.strategy", string(r.strategy)),
		attribute.String("speechkit.tts.format", opts.Format),
	))
	defer func() {
		switch {
		case err != nil:
			span.RecordError(err)
			span.SetStatus(codes.Error, "synthesize failed")
		case res != nil:
			span.SetAttributes(attribute.String("speechkit.tts.provider", res.Provider))
		}
		span.End()
	}()

	r.mu.RLock()
	providers := make([]Provider, len(r.providers))
	copy(providers, r.providers)
	r.mu.RUnlock()

	if len(providers) == 0 {
		return nil, fmt.Errorf("tts router: no providers configured")
	}

	var lastErr error
	var nonLanguageErr error
	for _, p := range providers {
		if !r.isAllowed(p) {
			continue
		}
		result, synthErr := p.Synthesize(ctx, text, opts.ForProvider(p.Name()))
		if synthErr != nil {
			lastErr = synthErr
			if errors.Is(synthErr, ErrLanguageUnsupported) {
				r.log().Debug("TTS router: provider does not speak this language", "provider", p.Name(), "err", synthErr)
				opts.Voice = ""
				opts.DefaultVoice = ""
			} else {
				nonLanguageErr = synthErr
				r.log().Warn("TTS router: provider failed", "provider", p.Name(), "err", synthErr)
			}
			continue
		}
		return result, nil
	}

	if nonLanguageErr != nil {
		return nil, fmt.Errorf("tts router: all providers failed, last error: %w", nonLanguageErr)
	}
	if lastErr != nil {
		return nil, fmt.Errorf("tts router: all providers failed, last error: %w", lastErr)
	}
	return nil, fmt.Errorf("tts router: no eligible providers for strategy %s", r.strategy)
}

// PCMStreamer is an optional [Provider] extension for live playback: it
// streams the speech as raw signed 16-bit little-endian mono PCM at sampleRate
// while the provider is still rendering it. streamed reports whether any audio
// was emitted; false with a nil error means this request cannot be streamed
// (another rate, an unsupported voice) and the caller uses Synthesize. Once
// audio was emitted an error fails the request: it is never retried.
type PCMStreamer interface {
	SynthesizePCMStream(ctx context.Context, text string, opts SynthesizeOpts, sampleRate int, emit func(pcm []byte) error) (streamed bool, err error)
}

// SynthesizePCMStream implements [PCMStreamer] for the provider Synthesize
// would try first. A provider that cannot stream the request, or fails before
// emitting audio, leaves the request to Synthesize and its fallback order.
func (r *Router) SynthesizePCMStream(ctx context.Context, text string, opts SynthesizeOpts, sampleRate int, emit func(pcm []byte) error) (bool, error) {
	r.mu.RLock()
	providers := make([]Provider, len(r.providers))
	copy(providers, r.providers)
	r.mu.RUnlock()
	for _, p := range providers {
		if !r.isAllowed(p) {
			continue
		}
		streamer, ok := p.(PCMStreamer)
		if !ok {
			return false, nil
		}
		streamed, err := streamer.SynthesizePCMStream(ctx, text, opts.ForProvider(p.Name()), sampleRate, emit)
		if err != nil && !streamed {
			r.log().Warn("TTS router: streaming synthesis failed; synthesizing whole", "provider", p.Name(), "err", err)
			return false, nil
		}
		return streamed, err
	}
	return false, nil
}

func (r *Router) isAllowed(p Provider) bool {
	isLocal := isLocalProviderKind(p.Kind())

	switch r.strategy {
	case StrategyCloudOnly:
		return !isLocal
	case StrategyLocalOnly:
		return isLocal
	default:
		return true
	}
}

func isLocalProviderKind(kind ProviderKind) bool {
	return kind == ProviderKindLocalBuiltIn || kind == ProviderKindLocalProvider
}

// HealthCheck returns health status for all providers.
func (r *Router) HealthCheck(ctx context.Context) map[string]error {
	r.mu.RLock()
	providers := make([]Provider, len(r.providers))
	copy(providers, r.providers)
	r.mu.RUnlock()

	results := make(map[string]error, len(providers))
	for _, p := range providers {
		results[p.Name()] = p.Health(ctx)
	}
	return results
}

// ReadyHealthCheck reports only providers eligible under the active routing
// strategy. A local-only router with cloud providers configured must not be
// advertised as ready when Synthesize would skip every one of them.
func (r *Router) ReadyHealthCheck(ctx context.Context) map[string]error {
	r.mu.RLock()
	providers := make([]Provider, len(r.providers))
	copy(providers, r.providers)
	r.mu.RUnlock()

	results := make(map[string]error, len(providers))
	for _, provider := range providers {
		if provider == nil || !r.isAllowed(provider) {
			continue
		}
		results[provider.Name()] = provider.Health(ctx)
	}
	return results
}

// Preconnector is an optional [Provider] extension for live playback: it opens
// the provider's connection ahead of the first request, so a reply's first
// sentence does not pay DNS, TCP and TLS setup before its audio. It
// synthesizes nothing and reports nothing; a failure leaves the first request
// to dial as before.
type Preconnector interface {
	Preconnect(ctx context.Context)
}

// Preconnect implements [Preconnector] for the provider a live request tries
// first, the one [Router.SynthesizePCMStream] streams from.
func (r *Router) Preconnect(ctx context.Context) {
	if r == nil {
		return
	}
	r.mu.RLock()
	providers := make([]Provider, len(r.providers))
	copy(providers, r.providers)
	r.mu.RUnlock()
	for _, p := range providers {
		if !r.isAllowed(p) {
			continue
		}
		if pre, ok := p.(Preconnector); ok {
			pre.Preconnect(ctx)
		}
		return
	}
}

// CloseIdleConnections asks HTTP-backed providers to drop idle connection pools.
func (r *Router) CloseIdleConnections() {
	if r == nil {
		return
	}
	r.mu.RLock()
	providers := make([]Provider, len(r.providers))
	copy(providers, r.providers)
	r.mu.RUnlock()

	for _, p := range providers {
		if closer, ok := p.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
}

// OrderByPreferredProvider returns providers with the matching provider first.
func OrderByPreferredProvider(providers []Provider, preferred string) []Provider {
	if preferred == "" || len(providers) <= 1 {
		return providers
	}
	out := make([]Provider, 0, len(providers))
	var pinned Provider
	for _, p := range providers {
		if p != nil && p.Name() == preferred {
			pinned = p
			continue
		}
		out = append(out, p)
	}
	if pinned == nil {
		return providers
	}
	return append([]Provider{pinned}, out...)
}

// PreferredProviderForProfileID maps a Voice-Output profile ID to Provider.Name.
// The mapping is shared with the kernel via the ttsroute leaf package.
func PreferredProviderForProfileID(profileID string) string {
	return ttsroute.PreferredProvider(profileID)
}

// Service is a small stable facade over Router. It gives embedders one
// construction point while still letting them provide their own providers.
type Service struct {
	router      *Router
	defaultOpts SynthesizeOpts
}

// ServiceOption customises a [Service] during [NewService].
type ServiceOption func(*Service)

// WithDefaultOpts sets the [SynthesizeOpts] every [Service.Synthesize] call
// starts from; per-call options are merged on top of them.
func WithDefaultOpts(opts SynthesizeOpts) ServiceOption {
	return func(s *Service) {
		s.defaultOpts = opts
	}
}

// NewService wraps router in a [Service]. It returns [ErrMissingRouter] when
// router is nil; nil options are ignored.
func NewService(router *Router, opts ...ServiceOption) (*Service, error) {
	if router == nil {
		return nil, ErrMissingRouter
	}
	service := &Service{router: router}
	for _, opt := range opts {
		if opt != nil {
			opt(service)
		}
	}
	return service, nil
}

// Synthesize renders text through the underlying [Router]. At most one opts
// value is honoured: its non-zero scalar fields replace the service defaults
// and its option maps are merged over them (provider-keyed overrides replace
// per provider). A nil Service or missing router returns [ErrMissingRouter].
func (s *Service) Synthesize(ctx context.Context, text string, opts ...SynthesizeOpts) (*Result, error) {
	if s == nil || s.router == nil {
		return nil, ErrMissingRouter
	}
	requestOpts := s.defaultOpts
	if len(opts) > 0 {
		requestOpts = mergeOpts(requestOpts, opts[0])
	}
	return s.router.Synthesize(ctx, text, requestOpts)
}

// Router returns the underlying [Router], or nil for a nil Service.
func (s *Service) Router() *Router {
	if s == nil {
		return nil
	}
	return s.router
}

func mergeOpts(base, override SynthesizeOpts) SynthesizeOpts {
	if override.Locale != "" {
		base.Locale = override.Locale
	}
	if override.Voice != "" {
		base.Voice = override.Voice
	}
	if override.Speed != 0 {
		base.Speed = override.Speed
	}
	if override.Format != "" {
		base.Format = override.Format
	}
	if len(override.Options) > 0 {
		base.Options = base.Options.Clone()
		base.Options = base.Options.Merge(override.Options)
	}
	if len(override.ProviderOptions) > 0 {
		base.ProviderOptions = base.ProviderOptions.Clone()
		base.ProviderOptions = base.ProviderOptions.Merge(override.ProviderOptions)
	}
	if len(override.ProviderOptionsByProvider) > 0 {
		merged := make(map[string]provideropts.Values, len(base.ProviderOptionsByProvider)+len(override.ProviderOptionsByProvider))
		for k, v := range base.ProviderOptionsByProvider {
			merged[k] = v
		}
		for k, v := range override.ProviderOptionsByProvider {
			merged[k] = v
		}
		base.ProviderOptionsByProvider = merged
	}
	return base
}
