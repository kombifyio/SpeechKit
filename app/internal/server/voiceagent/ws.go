//go:build linux

package voiceagent

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/app/internal/server/httpx"
	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
	"github.com/kombifyio/SpeechKit/app/internal/store"
)

// defaultWSReadLimitBytes is the per-frame size cap when HandlerOptions.ReadLimit
// is unset or non-positive. Tightened from 1 MiB to 64 KiB in audit S-12 because
// raw PCM chunks are well under 4 KB in practice; 64 KiB leaves ample headroom
// without giving attackers a 1 MB memory amplification vector per frame.
const defaultWSReadLimitBytes int64 = 64 * 1024

// Origin/ticket plumbing is shared with the streaming-Dictation surface via
// app/internal/server/wssession; the aliases keep this package's names (and their
// tests) stable.
const (
	envAllowEmptyWSOriginVar  = wssession.EnvAllowEmptyOrigin
	envAllowWildcardOriginVar = wssession.EnvAllowWildcardOrigin
	wsTicketSubprotocolPrefix = wssession.TicketSubprotocolPrefix
)

// HandlerOptions configures the WebSocket handler.
type HandlerOptions struct {
	Manager *SessionManager
	// Provider is the single-provider form (back-compat): when Providers is
	// empty this factory becomes the sole, default backend.
	Provider ProviderFactory
	// Providers is the multi-provider form: a name→factory map (e.g.
	// "deepgram", "assemblyai", "cascaded") that the client selects between
	// per session via StartFrame.Provider. DefaultProvider names the entry
	// used when a session omits an explicit provider.
	Providers       map[string]ProviderFactory
	DefaultProvider string
	// FailoverProvider names the provider that takes over a session whose
	// realtime provider fails at connect or mid-turn (Adapter.FailoverProvider,
	// D-2026-12-09-02). Empty disables in-session failover; a name this handler
	// has no factory for is skipped at runtime rather than refused, so a
	// deployment without that provider still serves sessions.
	FailoverProvider string
	// SecondFailover takes over from FailoverProvider itself.
	SecondFailover      string
	Persona             PersonaResolver
	PublicURL           string
	AllowedOrigins      []string
	TrustedProxyCIDRs   []string
	MaxAllowedClockSkew time.Duration
	// IdleTimeout terminates a session that hasn't seen any activity
	// (client frame OR provider message) within the duration. Zero
	// disables the server-side idle watchdog. Defaults to 15 minutes
	// when zero is passed; pass a negative value to disable explicitly.
	IdleTimeout time.Duration
	// Heartbeat is the WebSocket ping period of a running conversation
	// (Adapter.Heartbeat): zero uses the default, a negative value disables it.
	Heartbeat time.Duration
	// MaxSessionDuration terminates a session after this wall-clock duration
	// even if it remains active. Zero disables the hard cap.
	MaxSessionDuration time.Duration
	RequireVoiceBudget bool
	Store              store.Store
	LiveKit            *LiveKitTokenIssuer
	MediaBridge        MediaBridgeFactory
	// ReadLimit caps per-frame bytes the upgraded WebSocket will read.
	// Zero or negative falls back to defaultWSReadLimitBytes (64 KiB).
	ReadLimit     int64
	Usage         UsageReporter
	AssemblyAIKey string
	// RegisteredAgentSigningSecret supplies the operator's existing delegation
	// signer. Native registered sessions fail closed when it is unavailable.
	RegisteredAgentSigningSecret func() string
	// NativeConsentReader checks current owner consent through trusted authority.
	NativeConsentReader NativeConsentReader
	// NativeCallbackHeaders ride on every native vendor's callback to this
	// server (for example the release channel the fronting proxy routes by).
	NativeCallbackHeaders map[string]string
	// WakeVerifier enables the two-stage wake word check for start frames
	// that carry a wake candidate. Nil leaves such sessions unverified.
	WakeVerifier WakeVerifier
	// PersonalWake looks up a session owner's own wake calibration. Nil uses
	// none.
	PersonalWake PersonalWakeLookup
	// Vocabulary resolves each session's recognition keyterms. Nil sends none.
	Vocabulary VocabularyResolver
	// NoticeTTS speaks a short neutral line when a provider failure ends a
	// started conversation; it must return 24 kHz S16LE mono PCM
	// (NewDownlinkTTS). Nil speaks none.
	NoticeTTS CascadedTTS
}

// Handler exposes both the HTTP session-creation endpoint and the WS
// upgrade endpoint under /v1/voiceagent/*.
type Handler struct {
	manager            *SessionManager
	providers          map[string]ProviderFactory
	defaultProvider    string
	failoverProvider   string
	secondFailover     string
	persona            PersonaResolver
	publicURL          string
	allowedOrigins     []string
	idleTimeout        time.Duration
	maxSessionDuration time.Duration
	heartbeat          time.Duration
	requireVoiceBudget bool
	store              store.Store
	liveKit            *LiveKitTokenIssuer
	mediaBridge        MediaBridgeFactory
	readLimit          int64
	trustedProxies     httpx.TrustedProxies
	usage              UsageReporter
	settlement         *usageSettlement
	native             *nativeVoiceSessions
	wakeVerifier       WakeVerifier
	personalWake       PersonalWakeLookup
	vocabulary         VocabularyResolver
	outcome            func(SessionOutcome)
	noticeTTS          CascadedTTS
	anonymous          bool
}

// New constructs a handler. All options except MaxAllowedClockSkew are
// required — the adapter cannot function without a manager, provider, and
// persona resolver.
func New(opts HandlerOptions) (*Handler, error) {
	if opts.Manager == nil {
		return nil, errors.New("voiceagent: Manager is required")
	}
	if opts.Persona == nil {
		return nil, errors.New("voiceagent: Persona resolver is required")
	}
	// Build the provider registry. Multi-provider (Providers map) takes
	// precedence; a lone Provider is accepted as the single default backend
	// so existing callers and tests keep working unchanged.
	providers := make(map[string]ProviderFactory, len(opts.Providers)+1)
	for name, f := range opts.Providers {
		n := strings.ToLower(strings.TrimSpace(name))
		if n != "" && f != nil {
			providers[n] = f
		}
	}
	defaultProvider := strings.ToLower(strings.TrimSpace(opts.DefaultProvider))
	if len(providers) == 0 {
		if opts.Provider == nil {
			return nil, errors.New("voiceagent: at least one Provider is required")
		}
		if defaultProvider == "" {
			defaultProvider = "default"
		}
		providers[defaultProvider] = opts.Provider
	}
	if defaultProvider == "" || providers[defaultProvider] == nil {
		return nil, errors.New("voiceagent: DefaultProvider must name one of the configured Providers")
	}
	idle := opts.IdleTimeout
	if idle == 0 {
		idle = 15 * time.Minute
	} else if idle < 0 {
		idle = 0
	}
	maxSessionDuration := opts.MaxSessionDuration
	if maxSessionDuration < 0 {
		maxSessionDuration = 0
	}
	mediaBridge := opts.MediaBridge
	if mediaBridge == nil && opts.LiveKit != nil && opts.LiveKit.Enabled() {
		mediaBridge = NewLiveKitMediaBridgeFactory(opts.LiveKit)
	}
	readLimit := opts.ReadLimit
	if readLimit <= 0 {
		readLimit = defaultWSReadLimitBytes
	}
	trustedProxies, _ := httpx.NewTrustedProxies(opts.TrustedProxyCIDRs)
	// Every end of a session that holds a platform-mode binding is reported to the Gateway's live registry.
	opts.Manager.SetModeEndHook(reportModeSessionEnd)
	return &Handler{
		manager:            opts.Manager,
		providers:          providers,
		defaultProvider:    defaultProvider,
		failoverProvider:   strings.ToLower(strings.TrimSpace(opts.FailoverProvider)),
		secondFailover:     strings.ToLower(strings.TrimSpace(opts.SecondFailover)),
		persona:            opts.Persona,
		publicURL:          strings.TrimSpace(opts.PublicURL),
		allowedOrigins:     normalizeAllowedOrigins(opts.AllowedOrigins),
		idleTimeout:        idle,
		maxSessionDuration: maxSessionDuration,
		heartbeat:          opts.Heartbeat,
		requireVoiceBudget: opts.RequireVoiceBudget,
		store:              opts.Store,
		liveKit:            opts.LiveKit,
		mediaBridge:        mediaBridge,
		readLimit:          readLimit,
		trustedProxies:     trustedProxies,
		usage:              opts.Usage,
		settlement:         newUsageSettlement(),
		native:             newNativeVoiceSessions(opts.PublicURL, opts.Store, opts.AssemblyAIKey, opts.RegisteredAgentSigningSecret, opts.NativeConsentReader, opts.NativeCallbackHeaders),
		wakeVerifier:       opts.WakeVerifier,
		personalWake:       opts.PersonalWake,
		vocabulary:         opts.Vocabulary,
		noticeTTS:          opts.NoticeTTS,
	}, nil
}

// Mount wires the voiceagent endpoints onto mux:
//
//	POST   /v1/voiceagent/sessions        — create session + mint ticket
//	GET    /v1/voiceagent/sessions        — list caller's active sessions
//	DELETE /v1/voiceagent/sessions/{id}   — force close a session
//	GET    /v1/voiceagent/sessions/{id}/ws — upgrade to WebSocket with Sec-WebSocket-Protocol: ticket.<ticket>
func (h *Handler) Mount(mux *http.ServeMux) {
	mux.HandleFunc("/v1/voiceagent/sessions", h.collectionHandler)
	mux.HandleFunc("/v1/voiceagent/sessions/", h.itemHandler)
}

// SetOutcome receives each session's classified outcome once at its end
// (SessionOutcome); without one the outcome is only in the session-end log.
// Call it before the handler serves.
func (h *Handler) SetOutcome(outcome func(SessionOutcome)) {
	h.outcome = outcome
}

// MountAnonymous shares the existing media pipeline and ticket manager while
// keeping the public surface free of account, storage and tool capabilities.
func (h *Handler) MountAnonymous(mux *http.ServeMux) {
	public := *h
	public.anonymous, public.requireVoiceBudget = true, true
	public.defaultProvider = "anonymous-guide"
	public.providers = map[string]ProviderFactory{"anonymous-guide": h.providers["anonymous-guide"]}
	public.persona = anonymousPersona{}
	public.store, public.usage = nil, nil
	public.liveKit, public.mediaBridge, public.native, public.wakeVerifier = nil, nil, nil, nil
	public.maxSessionDuration = 60 * time.Second
	mux.HandleFunc("/v1/anonymous/voiceagent/sessions", public.collectionHandler)
	mux.HandleFunc("/v1/anonymous/voiceagent/sessions/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v1/anonymous/voiceagent/sessions/")
		id, suffix, ok := strings.Cut(path, "/")
		if !ok || id == "" || suffix != "ws" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		session, err := public.manager.Get(id)
		if err != nil || !session.AnonymousGuide {
			http.NotFound(w, r)
			return
		}
		public.upgradeWS(w, r, id)
	})
}

type anonymousPersona struct{}

func (anonymousPersona) Resolve(start StartFrame) (LiveConfigFrame, error) {
	return LiveConfigFrame{Locale: start.Locale}, nil
}
