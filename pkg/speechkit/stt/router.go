// router.go implements the STT routing layer. It picks the right provider
// (local, cloud, or direct) for a transcription request based on the
// configured Strategy (Dynamic, LocalOnly, CloudOnly) and current
// connectivity / readiness.
//
// The router is platform-neutral and is consumed by both the Device-Target
// (Wails client) and the Server-Target. TTS has a parallel routing layer in
// pkg/speechkit/tts; this file is STT-only. Both hosts import it directly.

package stt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/catalog"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/logutil"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// sttTracer instruments STT routing. When no OpenTelemetry provider is
// installed, otel.Tracer returns a no-op, so spans cost nothing.
var sttTracer = otel.Tracer("github.com/kombifyio/SpeechKit/pkg/speechkit/stt")

// ProviderSelectedObserver is invoked after every successful routed
// transcription with the winning provider's name and the active strategy.
// Hosts use it to record audit events; the framework itself stays free of
// host logging dependencies. Observer failures must never abort a
// user-facing transcription, so the callback has no error return.
type ProviderSelectedObserver func(ctx context.Context, providerName string, strategy Strategy)

// Strategy defines the routing strategy.
type Strategy string

// Routing strategies. An empty Strategy behaves as [StrategyDynamic].
const (
	// StrategyDynamic prefers the local provider for audio shorter than
	// PreferLocalUnderSecs and the cloud providers otherwise, each falling
	// back to the other; a failed connectivity probe flips the preference to
	// local.
	StrategyDynamic Strategy = "dynamic"
	// StrategyLocalOnly uses the local provider alone.
	StrategyLocalOnly Strategy = "local-only"
	// StrategyCloudOnly uses the ordered cloud providers alone.
	StrategyCloudOnly Strategy = "cloud-only"

	// internetCacheTTL is how long a connectivity probe result is reused.
	internetCacheTTL = 60 * time.Second
)

// Router selects the best STTProvider based on audio length, availability, and config.
type Router struct {
	mu    sync.RWMutex
	local STTProvider
	cloud []STTProvider // ordered cloud providers (tried in sequence)

	Strategy             Strategy
	PreferLocalUnderSecs float64
	ParallelCloud        bool
	ReplaceOnBetter      bool
	// ParallelTimeout bounds how long a parallel local+cloud race waits for a
	// result. Zero means 15 seconds. The wait never outlives the caller's
	// context deadline.
	ParallelTimeout time.Duration
	// LocalFallbackProfileID names the cloud profile a local-only route
	// falls back to when the local engine fails or stalls. Empty keeps
	// local-only strict (the policy pin, or no fallback chosen). The local
	// attempt then gets its own deadline (localAttemptTimeout) so the
	// fallback still has time before the caller's deadline.
	LocalFallbackProfileID string
	// ConnectivityProbe is the TCP address used to test internet connectivity.
	// Defaults to "1.1.1.1:443" when empty.
	ConnectivityProbe string

	// OnProviderSelected, when set, is called after every successful routed
	// transcription. It scopes audit reporting to this router instance.
	OnProviderSelected ProviderSelectedObserver

	// Logger receives this router's diagnostics. Nil falls back to
	// slog.Default() at log time.
	Logger *slog.Logger

	internetOnline atomic.Bool
	internetAt     atomic.Int64 // UnixNano of last check
}

// log returns the router's logger, or the default logger when none is set.
func (r *Router) log() *slog.Logger { return logutil.Resolve(r.Logger) }

// emitProviderSelected notifies the router's per-instance observer.
func (r *Router) emitProviderSelected(ctx context.Context, providerName string, strategy Strategy) {
	if r.OnProviderSelected != nil {
		r.OnProviderSelected(ctx, providerName, strategy)
	}
}

// SetLocal sets the local provider (thread-safe).
func (r *Router) SetLocal(p STTProvider) {
	r.mu.Lock()
	r.local = p
	r.mu.Unlock()
}

// AddCloud appends a cloud provider to the ordered list (thread-safe).
func (r *Router) AddCloud(p STTProvider) {
	if p == nil {
		return
	}
	r.mu.Lock()
	r.cloud = append(r.cloud, p)
	r.mu.Unlock()
}

// SetCloudProviders replaces the ordered cloud provider list.
func (r *Router) SetCloudProviders(providers []STTProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(providers) == 0 {
		r.cloud = nil
		return
	}

	next := make([]STTProvider, 0, len(providers))
	for _, provider := range providers {
		if provider != nil {
			next = append(next, provider)
		}
	}
	r.cloud = next
}

// SetCloud replaces a cloud provider by name, or appends if not found.
// Pass nil to remove the provider with that name.
func (r *Router) SetCloud(name string, p STTProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for i, existing := range r.cloud {
		if existing.Name() == name {
			if p == nil {
				r.cloud = append(r.cloud[:i], r.cloud[i+1:]...)
			} else {
				r.cloud[i] = p
			}
			return
		}
	}
	if p != nil {
		r.cloud = append(r.cloud, p)
	}
}

// PreferCloud sets/replaces a cloud provider and moves it to the front so it
// becomes the next cloud provider used by routing, while keeping remaining
// providers as fallbacks.
func (r *Router) PreferCloud(name string, p STTProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()

	next := make([]STTProvider, 0, len(r.cloud)+1)
	if p != nil {
		next = append(next, p)
	}
	for _, existing := range r.cloud {
		if existing.Name() == name {
			continue
		}
		next = append(next, existing)
	}
	r.cloud = next
}

// SetVPS sets/replaces the VPS cloud provider (backward-compatible convenience).
func (r *Router) SetVPS(p STTProvider) {
	r.SetCloud("vps", p)
}

// SetHuggingFace sets/replaces the HuggingFace cloud provider (backward-compatible convenience).
func (r *Router) SetHuggingFace(p STTProvider) {
	r.SetCloud("huggingface", p)
}

// Local returns the current local provider.
func (r *Router) Local() STTProvider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.local
}

// Cloud returns a cloud provider by name, or nil if not found.
func (r *Router) Cloud(name string) STTProvider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, p := range r.cloud {
		if p.Name() == name {
			return p
		}
	}
	return nil
}

// VPS returns the VPS cloud provider (backward-compatible convenience).
func (r *Router) VPS() STTProvider {
	return r.Cloud("vps")
}

// HuggingFace returns the HuggingFace cloud provider (backward-compatible convenience).
func (r *Router) HuggingFace() STTProvider {
	return r.Cloud("huggingface")
}

// snapshot returns a copy of local + cloud providers under one lock.
func (r *Router) snapshot() (local STTProvider, cloud []STTProvider) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	cloud = make([]STTProvider, len(r.cloud))
	copy(cloud, r.cloud)
	return r.local, cloud
}

// Providers returns a snapshot of every configured provider: the local
// provider first (when set), then the cloud providers in routing order.
// Hosts use it to register health probes without re-deriving the provider
// set from config.
func (r *Router) Providers() []STTProvider {
	local, cloud := r.snapshot()
	out := make([]STTProvider, 0, len(cloud)+1)
	if local != nil {
		out = append(out, local)
	}
	return append(out, cloud...)
}

// Route selects the appropriate provider(s) and returns the transcription result.
func (r *Router) Route(ctx context.Context, audio []byte, audioDurationSecs float64, opts TranscribeOpts) (res *Result, err error) {
	ctx, span := sttTracer.Start(ctx, "stt.transcribe", trace.WithAttributes(
		attribute.String("speechkit.stt.strategy", string(r.Strategy)),
		attribute.String("speechkit.stt.language", opts.Language),
	))
	defer func() {
		switch {
		case err != nil:
			span.RecordError(err)
			span.SetStatus(codes.Error, "transcribe failed")
		case res != nil:
			span.SetAttributes(
				attribute.String("speechkit.stt.provider", res.Provider),
				attribute.String("speechkit.stt.model", res.Model),
			)
		}
		span.End()
	}()

	if netsec.DataProfileEU(ctx) {
		if r.Strategy == StrategyLocalOnly {
			return nil, fmt.Errorf("data_profile_processor_ineligible: hosted EU dictation cannot use the local-only strategy")
		}
		return r.transcribeCloud(ctx, audio, opts)
	}
	switch r.Strategy {
	case StrategyLocalOnly:
		if r.LocalFallbackProfileID != "" {
			return r.transcribeLocalWithFallback(ctx, audio, audioDurationSecs, opts)
		}
		return r.transcribeLocal(ctx, audio, opts)
	case StrategyCloudOnly:
		return r.transcribeCloud(ctx, audio, opts)
	default:
		return r.transcribeDynamic(ctx, audio, audioDurationSecs, opts)
	}
}

// RouteNext transcribes audio with the next provider the routing strategy
// allows besides asked, the provider that has already answered it
// ([Result.Provider]): for a caller that got an empty transcript for audio
// somebody clearly spoke in. The rules of [Router.Route] stay in force (an
// [ExplicitOnlyProvider] and a provider outside the EU data profile are never
// asked), and a local-only router never leaves the device: its
// LocalFallbackProfileID is for a local engine that fails. It returns
// [ErrNoNextProvider] when there is no other provider.
func (r *Router) RouteNext(ctx context.Context, asked string, audio []byte, opts TranscribeOpts) (*Result, error) {
	local, cloud := r.snapshot()
	if r.Strategy == StrategyLocalOnly {
		cloud = nil
	}
	if r.Strategy == StrategyCloudOnly || netsec.DataProfileEU(ctx) {
		local = nil
	}
	candidates := PrioritizeProviderProfile(withoutUnrequestedExplicitOnly(cloud, opts.ProviderProfileID), opts.ProviderProfileID)
	if len(candidates) > 0 {
		var err error
		if candidates, err = euDictationCandidates(ctx, candidates, opts.ProviderProfileID, opts.Model); err != nil {
			return nil, err
		}
	}
	if local != nil {
		candidates = append(slices.Clip(candidates), local)
	}
	candidates = slices.DeleteFunc(slices.Clone(candidates), func(p STTProvider) bool { return strings.EqualFold(p.Name(), asked) })
	result, answered, errs := r.transcribeInOrder(ctx, candidates, audio, opts)
	if answered {
		return result, nil
	}
	if len(errs) > 0 {
		return nil, noProviderError(errs)
	}
	return nil, ErrNoNextProvider
}

// StartSpeakerStream selects the first configured provider that can perform
// realtime speaker attribution. The stream is an add-on path and never changes
// the normal STT routing decision for Dictation/Assist.
func (r *Router) StartSpeakerStream(ctx context.Context, opts speaker.Options, format speaker.AudioFormat) (speaker.SpeakerStream, error) {
	candidates := r.streamingCandidates(opts)
	candidates, err := euDictationCandidates(ctx, candidates, opts.ProviderProfileID, opts.Model)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, p := range candidates {
		streamer, ok := p.(speaker.StreamingProvider)
		if !ok {
			continue
		}
		stream, err := streamer.StartSpeakerStream(ctx, opts, format)
		if err == nil {
			return stream, nil
		}
		err = netsec.RedactURLError(err)
		errs = append(errs, fmt.Errorf("%s: %w", p.Name(), err))
		r.log().Warn("speaker streaming provider failed", "provider", p.Name(), "err", err)
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("no speaker streaming provider available: %w", errors.Join(errs...))
	}
	return nil, fmt.Errorf("no speaker streaming provider available")
}

// StartDictationStream selects the first configured provider that can perform
// provider-native realtime dictation. It never changes batch routing; callers
// choose this path explicitly per recording session.
func (r *Router) StartDictationStream(ctx context.Context, opts speechkit.DictationStreamOptions, format speaker.AudioFormat) (speechkit.DictationStream, error) {
	candidates := PrioritizeProviderProfile(r.dictationStreamingCandidates(opts.ProviderProfileID), opts.ProviderProfileID)
	candidates, err := euDictationCandidates(ctx, candidates, opts.ProviderProfileID, opts.Model)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, p := range candidates {
		streamer, ok := speechkit.AsDictationStreamProvider(p)
		if !ok {
			continue
		}
		stream, err := streamer.StartDictationStream(ctx, opts, format)
		if err == nil {
			return stream, nil
		}
		err = netsec.RedactURLError(err)
		errs = append(errs, fmt.Errorf("%s: %w", p.Name(), err))
		r.log().Warn("dictation streaming provider failed", "provider", p.Name(), "err", err)
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("no dictation streaming provider available: %w", errors.Join(errs...))
	}
	return nil, fmt.Errorf("no dictation streaming provider available")
}

func (r *Router) transcribeDynamic(ctx context.Context, audio []byte, durationSecs float64, opts TranscribeOpts) (*Result, error) {
	local, cloud := r.snapshot()
	cloud = withoutUnrequestedExplicitOnly(cloud, opts.ProviderProfileID)
	online := r.checkInternet(ctx)
	cloudAvailable := len(cloud) > 0
	var errs []error

	// Case 1: Internet probe failed. Try local first, but still allow cloud as fallback
	// because strict egress policies can block the probe target while provider APIs are reachable.
	if !online {
		r.log().Info("internet probe unavailable; trying providers with local preference")
		if local != nil {
			result, err := local.Transcribe(ctx, audio, opts.ForProvider(local.Name()))
			if err == nil {
				return result, nil
			}
			err = netsec.RedactURLError(err)
			r.log().Warn("local transcribe failed", "err", err)
			errs = append(errs, fmt.Errorf("local: %w", err))
		}
		if cloudAvailable {
			result, err := r.transcribeCloud(ctx, audio, opts)
			if err == nil {
				return result, nil
			}
			r.log().Warn("cloud transcribe failed after offline probe", "err", err)
			errs = append(errs, err)
		}
		return nil, noProviderError(errs)
	}

	// Case 2: Local ready and short audio -- use local, optionally parallel cloud
	if local != nil && durationSecs < r.PreferLocalUnderSecs {
		if r.ParallelCloud && cloudAvailable {
			return r.transcribeParallel(ctx, audio, opts)
		}
		result, err := local.Transcribe(ctx, audio, opts.ForProvider(local.Name()))
		if err == nil {
			return result, nil
		}
		err = netsec.RedactURLError(err)
		r.log().Warn("local transcribe failed", "err", err)
		errs = append(errs, fmt.Errorf("local: %w", err))
	}

	// Case 3: No local or long audio -- prefer cloud
	if cloudAvailable {
		result, err := r.transcribeCloud(ctx, audio, opts)
		if err == nil {
			return result, nil
		}
		r.log().Warn("cloud transcribe failed", "err", err)
		errs = append(errs, err)
	}

	// Case 4: Fallback to local via transcribeLocal so the provider-selected
	// observer fires.
	if local != nil {
		r.log().Warn("cloud providers unavailable; falling back to local STT")
		result, err := r.transcribeLocal(ctx, audio, opts)
		if err != nil && len(errs) > 0 {
			return nil, errors.Join(append(errs, fmt.Errorf("local: %w", err))...)
		}
		return result, err
	}

	return nil, noProviderError(errs)
}

// noProviderError reports that no provider produced a result, keeping every
// underlying failure reachable through errors.Is and errors.As.
func noProviderError(errs []error) error {
	if len(errs) == 0 {
		return fmt.Errorf("no STT provider available")
	}
	return fmt.Errorf("no STT provider available: %w", errors.Join(errs...))
}

func (r *Router) streamingCandidates(opts speaker.Options) []STTProvider {
	local, cloud := r.snapshot()
	var candidates []STTProvider
	switch r.Strategy {
	case StrategyLocalOnly:
		if local != nil {
			candidates = append(candidates, local)
		}
	case StrategyCloudOnly:
		candidates = append(candidates, cloud...)
	default:
		candidates = append(candidates, cloud...)
		if local != nil {
			candidates = append(candidates, local)
		}
	}
	return prioritizeSpeakerProfile(withoutUnrequestedExplicitOnly(candidates, opts.ProviderProfileID), opts.ProviderProfileID)
}

// HasDictationStreaming reports whether at least one configured provider
// (honoring the routing strategy) can serve provider-native realtime
// dictation. Server surfaces use this for capability discovery so clients can
// fall back to batch transcription without a doomed stream attempt.
func (r *Router) HasDictationStreaming() bool {
	for _, p := range r.dictationStreamingCandidates("") {
		if _, ok := speechkit.AsDictationStreamProvider(p); ok {
			return true
		}
	}
	return false
}

// dictationStreamingCandidates lists the providers a realtime dictation
// stream may use under the routing strategy; an explicit-only provider is
// listed only when profileID names it.
func (r *Router) dictationStreamingCandidates(profileID string) []STTProvider {
	local, cloud := r.snapshot()
	var candidates []STTProvider
	switch r.Strategy {
	case StrategyLocalOnly:
		if local != nil {
			candidates = append(candidates, local)
		}
	case StrategyCloudOnly:
		candidates = append(candidates, cloud...)
	default:
		candidates = append(candidates, cloud...)
		if local != nil {
			candidates = append(candidates, local)
		}
	}
	return withoutUnrequestedExplicitOnly(candidates, profileID)
}

func prioritizeSpeakerProfile(candidates []STTProvider, profileID string) []STTProvider {
	return PrioritizeProviderProfile(candidates, profileID)
}

// PrioritizeProviderProfile moves the providers matching profileID to the
// front of the candidate list, keeping the rest as fallbacks in their
// original order.
func PrioritizeProviderProfile(candidates []STTProvider, profileID string) []STTProvider {
	want := ProviderNameFromProfileID(profileID)
	if want == "" || len(candidates) < 2 {
		return candidates
	}
	out := make([]STTProvider, 0, len(candidates))
	for _, candidate := range candidates {
		if strings.EqualFold(candidate.Name(), want) {
			out = append(out, candidate)
		}
	}
	for _, candidate := range candidates {
		if !strings.EqualFold(candidate.Name(), want) {
			out = append(out, candidate)
		}
	}
	return out
}

// withoutUnrequestedExplicitOnly drops every [ExplicitOnlyProvider] that is
// still explicit-only and that profileID does not name, so an opt-in provider
// is reachable only by an explicit request and never as a generic fallback.
// The input is not modified.
func withoutUnrequestedExplicitOnly(candidates []STTProvider, profileID string) []STTProvider {
	want := ProviderNameFromProfileID(profileID)
	out := make([]STTProvider, 0, len(candidates))
	for _, candidate := range candidates {
		if explicit, ok := candidate.(ExplicitOnlyProvider); ok && explicit.ExplicitOnly() && !strings.EqualFold(candidate.Name(), want) {
			continue
		}
		out = append(out, candidate)
	}
	return out
}

// ProviderNameFromProfileID extracts the bare provider name from a
// model_selection profile id, or "" when the id names a specific model.
func ProviderNameFromProfileID(profileID string) string {
	provider := catalog.NormalizeProviderID(profileID)
	if strings.Contains(provider, ".") {
		return ""
	}
	return provider
}

// checkInternet returns cached connectivity status, refreshing if stale.
func (r *Router) checkInternet(ctx context.Context) bool {
	now := time.Now().UnixNano()
	lastCheck := r.internetAt.Load()
	if lastCheck != 0 && now-lastCheck < int64(internetCacheTTL) {
		return r.internetOnline.Load()
	}

	// First check ever: probe synchronously (short timeout) to establish a
	// baseline. Every later refresh runs in the BACKGROUND and returns the last
	// known value immediately — the probe used to run inline before every cloud
	// transcribe, so a slow or egress-filtered probe target added up to its full
	// timeout to the user's perceived dictation latency on every utterance more
	// than internetCacheTTL apart. The CAS keeps the background refresh
	// single-flight.
	if lastCheck == 0 {
		online := r.probeInternet(ctx)
		r.internetOnline.Store(online)
		r.internetAt.Store(now)
		return online
	}
	if r.internetAt.CompareAndSwap(lastCheck, now) {
		go func() {
			r.internetOnline.Store(r.probeInternet(context.WithoutCancel(ctx)))
		}()
	}
	return r.internetOnline.Load()
}

// probeInternet does a quick TCP check to detect connectivity. It dials
// through [netsec.DialContext], so the active egress policy decides whether
// the socket opens at all, and it never runs when the policy forbids public
// egress or the strategy is local-only: a probe that cannot run means
// "offline", never "assume online". Uses the ConnectivityProbe address,
// defaulting to "1.1.1.1:443".
func (r *Router) probeInternet(ctx context.Context) bool {
	if r.Strategy == StrategyLocalOnly || !netsec.CurrentPolicy().AllowsPublicEgress() {
		return false
	}
	addr := r.ConnectivityProbe
	if addr == "" {
		addr = "1.1.1.1:443"
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	conn, err := netsec.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// transcribeCloud tries cloud providers in order. Attempts Transcribe directly
// without a separate Health check to avoid double round-trips in the hot path.
// A per-request provider preference (opts.ProviderProfileID — profile ID or
// bare provider name) moves the matching provider to the front; the remaining
// providers stay as fallbacks, so an unsatisfiable preference degrades to the
// configured order instead of failing the request. An [ExplicitOnlyProvider]
// is the exception: it takes part only when the preference names it.
func (r *Router) transcribeCloud(ctx context.Context, audio []byte, opts TranscribeOpts) (*Result, error) {
	_, cloud := r.snapshot()
	cloud = PrioritizeProviderProfile(withoutUnrequestedExplicitOnly(cloud, opts.ProviderProfileID), opts.ProviderProfileID)
	cloud, err := euDictationCandidates(ctx, cloud, opts.ProviderProfileID, opts.Model)
	if err != nil {
		return nil, err
	}
	result, answered, errs := r.transcribeInOrder(ctx, cloud, audio, opts)
	if answered {
		return result, nil
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("no cloud provider available: %w", errors.Join(errs...))
	}
	return nil, fmt.Errorf("no cloud provider available")
}

// transcribeInOrder returns the result of the first provider that answers, or why each of them did not.
func (r *Router) transcribeInOrder(ctx context.Context, providers []STTProvider, audio []byte, opts TranscribeOpts) (result *Result, answered bool, errs []error) {
	for _, p := range providers {
		if ctx.Err() != nil {
			return nil, false, append(errs, ctx.Err())
		}
		result, err := p.Transcribe(ctx, audio, opts.ForProvider(p.Name()))
		if err == nil {
			r.emitProviderSelected(ctx, p.Name(), r.Strategy)
			return result, true, nil
		}
		err = netsec.RedactURLError(err)
		r.log().Warn("provider transcribe failed", "provider", p.Name(), "err", err)
		errs = append(errs, fmt.Errorf("%s: %w", p.Name(), err))
	}
	return nil, false, errs
}

func (r *Router) transcribeLocal(ctx context.Context, audio []byte, opts TranscribeOpts) (*Result, error) {
	local := r.Local()
	if local == nil {
		return nil, fmt.Errorf("local provider not configured")
	}
	result, err := local.Transcribe(ctx, audio, opts.ForProvider(local.Name()))
	if err == nil {
		r.emitProviderSelected(ctx, local.Name(), r.Strategy)
	}
	return result, err
}

// transcribeLocalWithFallback tries the local engine within
// localAttemptTimeout and hands the audio to LocalFallbackProfileID when it
// fails or stalls. A busy machine slows the local engine to many times real
// time; without its own deadline the local attempt used the caller's whole
// budget and the dictation failed with no transcript.
func (r *Router) transcribeLocalWithFallback(ctx context.Context, audio []byte, durationSecs float64, opts TranscribeOpts) (*Result, error) {
	localCtx, cancel := context.WithTimeout(ctx, localAttemptTimeout(durationSecs))
	result, err := r.transcribeLocal(localCtx, audio, opts)
	cancel()
	if err == nil {
		return result, nil
	}
	if ctx.Err() != nil {
		return nil, err
	}
	err = netsec.RedactURLError(err)
	r.log().Warn("local transcribe failed; using fallback profile", "profile", r.LocalFallbackProfileID, "err", err)
	fallbackOpts := opts
	fallbackOpts.ProviderProfileID = r.LocalFallbackProfileID
	result, cloudErr := r.transcribeCloud(ctx, audio, fallbackOpts)
	if cloudErr != nil {
		return nil, errors.Join(fmt.Errorf("local: %w", err), cloudErr)
	}
	return result, nil
}

// localAttemptTimeout bounds one local attempt before the fallback takes
// over: 5 s plus the audio length, at most 45 s. An idle machine decodes far
// faster than real time (under 2 s for 30 s of audio), so only a stalled or
// starved engine reaches it.
func localAttemptTimeout(durationSecs float64) time.Duration {
	timeout := 5*time.Second + time.Duration(max(durationSecs, 0)*float64(time.Second))
	return min(timeout, 45*time.Second)
}

// defaultParallelTimeout is the parallel race budget when ParallelTimeout is zero.
const defaultParallelTimeout = 15 * time.Second

// transcribeParallel sends to local and cloud simultaneously, returns first result.
// The losing call is cancelled once a winner is returned. If ReplaceOnBetter
// is enabled, it waits for the second result before returning. When every
// provider fails, the returned error joins each provider's failure.
func (r *Router) transcribeParallel(ctx context.Context, audio []byte, opts TranscribeOpts) (*Result, error) {
	type resultOrError struct {
		result *Result
		err    error
	}

	// Cancelling on return stops whichever call lost the race.
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	timeout := r.ParallelTimeout
	if timeout <= 0 {
		timeout = defaultParallelTimeout
	}
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < timeout {
			timeout = remaining
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	local := r.Local()
	// Buffered for every sender so a late loser never blocks or leaks.
	results := make(chan resultOrError, 2)
	expectedResults := 1

	// Local
	if local != nil {
		expectedResults = 2
		go func() {
			result, err := local.Transcribe(callCtx, audio, opts.ForProvider(local.Name()))
			if err == nil {
				r.emitProviderSelected(ctx, local.Name(), r.Strategy)
			} else {
				err = fmt.Errorf("local: %w", err)
			}
			results <- resultOrError{result, err}
		}()
	}

	// Cloud (ordered fallback)
	go func() {
		result, err := r.transcribeCloud(callCtx, audio, opts)
		results <- resultOrError{result, err}
	}()

	var firstResult *Result
	var errs []error
	for i := 0; i < expectedResults; i++ {
		select {
		case res := <-results:
			if res.err != nil {
				errs = append(errs, res.err)
				continue
			}
			if firstResult == nil {
				firstResult = res.result
				if !r.ReplaceOnBetter {
					return firstResult, nil
				}
			}
		case <-timer.C:
			if firstResult != nil {
				return firstResult, nil
			}
			return nil, errors.Join(append(errs, fmt.Errorf("all providers timed out: %w", context.DeadlineExceeded))...)
		case <-ctx.Done():
			if firstResult != nil {
				return firstResult, nil
			}
			return nil, errors.Join(append(errs, ctx.Err())...)
		}
	}

	if firstResult == nil {
		return nil, fmt.Errorf("all providers failed: %w", errors.Join(errs...))
	}
	return firstResult, nil
}

// AvailableProviders returns the names of configured providers.
func (r *Router) AvailableProviders() []string {
	local, cloud := r.snapshot()
	var names []string
	if local != nil {
		names = append(names, "local")
	}
	for _, p := range cloud {
		names = append(names, p.Name())
	}
	return names
}
