//go:build linux

package dictation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	internalcustomize "github.com/kombifyio/SpeechKit/app/internal/customize"
	"github.com/kombifyio/SpeechKit/app/internal/server/audio"
	"github.com/kombifyio/SpeechKit/app/internal/server/httpx"
	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
	"github.com/kombifyio/SpeechKit/app/internal/store"
	dataprofile "github.com/kombifyio/SpeechKit/internal/dataprofilev1"
	"github.com/kombifyio/SpeechKit/pkg/speechkit"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/provideropts"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/speaker"
	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
)

// defaultStreamWSReadLimitBytes mirrors the Voice Agent per-frame cap: raw
// PCM chunks are well under 4 KB in practice; 64 KiB leaves ample headroom
// without a memory amplification vector.
const defaultStreamWSReadLimitBytes int64 = 64 * 1024

// StreamRouter is the minimal surface the streaming handler needs from the
// STT router. The production implementation is `stt.Router` from
// pkg/speechkit/stt;
// tests provide a fake.
type StreamRouter interface {
	StartDictationStream(ctx context.Context, opts speechkit.DictationStreamOptions, format speaker.AudioFormat) (speechkit.DictationStream, error)
	HasDictationStreaming() bool
}

// StreamHandlerOptions configures the streaming Dictation WebSocket surface.
type StreamHandlerOptions struct {
	Manager *wssession.SessionManager
	Router  StreamRouter
	// Customization uses the same resolver as the batch handler.
	Store                     store.Store
	ActiveTemplateIDs         []string
	VocabularyHints           customize.RecognitionHints
	RecognitionOptions        provideropts.Values
	ProviderOptionsByProvider map[string]provideropts.Values
	// Batch fallback uses the same recording limits as the batch endpoint.
	MaxUploadMB            int
	MaxDecodedAudioSeconds int
	// PublicURL overrides request-derived scheme/host in returned ws_url
	// values (Docker/proxy deployments).
	PublicURL         string
	AllowedOrigins    []string
	TrustedProxyCIDRs []string
	// IdleTimeout terminates a session without any client- or provider-side
	// activity. Zero defaults to 5 minutes; negative disables.
	IdleTimeout time.Duration
	// MaxSessionDuration hard-caps a session's wall-clock lifetime. Zero
	// disables the cap.
	MaxSessionDuration time.Duration
	// MaxStreamAudio caps the cumulative PCM a session may upload, expressed
	// as decoded audio duration. Zero disables the budget.
	MaxStreamAudio time.Duration
	// ReadLimit caps per-frame bytes; zero or negative falls back to 64 KiB.
	ReadLimit int64
}

// StreamHandler exposes the session-creation endpoint and the WS upgrade
// endpoint under /v1/dictation/stream/*.
type StreamHandler struct {
	manager            *wssession.SessionManager
	router             StreamRouter
	customization      *Handler
	publicURL          string
	allowedOrigins     []string
	idleTimeout        time.Duration
	maxSessionDuration time.Duration
	maxStreamAudio     time.Duration
	readLimit          int64
	trustedProxies     httpx.TrustedProxies
}

// NewStreamHandler constructs the streaming handler.
func NewStreamHandler(opts StreamHandlerOptions) (*StreamHandler, error) {
	if opts.Manager == nil {
		return nil, errors.New("dictation: stream Manager is required")
	}
	if opts.Router == nil {
		return nil, errors.New("dictation: stream Router is required")
	}
	idle := opts.IdleTimeout
	if idle == 0 {
		idle = 5 * time.Minute
	} else if idle < 0 {
		idle = 0
	}
	maxSessionDuration := opts.MaxSessionDuration
	if maxSessionDuration < 0 {
		maxSessionDuration = 0
	}
	maxStreamAudio := opts.MaxStreamAudio
	if maxStreamAudio < 0 {
		maxStreamAudio = 0
	}
	readLimit := opts.ReadLimit
	if readLimit <= 0 {
		readLimit = defaultStreamWSReadLimitBytes
	}
	trustedProxies, _ := httpx.NewTrustedProxies(opts.TrustedProxyCIDRs)
	maxCaptureBytes := int64(25) << 20
	if opts.MaxUploadMB > 0 {
		maxCaptureBytes = int64(opts.MaxUploadMB) << 20
	}
	return &StreamHandler{
		manager:            opts.Manager,
		router:             opts.Router,
		customization:      &Handler{store: opts.Store, maxBytes: maxCaptureBytes, activeTemplates: append([]string(nil), opts.ActiveTemplateIDs...), vocabularyHints: opts.VocabularyHints, recognitionOptions: opts.RecognitionOptions.Clone(), providerOptionsByProvider: opts.ProviderOptionsByProvider, decodeLimits: audio.DecodeLimits{MaxDecodedAudioSeconds: opts.MaxDecodedAudioSeconds}},
		publicURL:          strings.TrimSpace(opts.PublicURL),
		allowedOrigins:     wssession.NormalizeAllowedOrigins(opts.AllowedOrigins),
		idleTimeout:        idle,
		maxSessionDuration: maxSessionDuration,
		maxStreamAudio:     maxStreamAudio,
		readLimit:          readLimit,
		trustedProxies:     trustedProxies,
	}, nil
}

// Mount wires the streaming endpoints onto mux:
//
//	POST   /v1/dictation/stream/sessions          — create session + mint ticket
//	DELETE /v1/dictation/stream/sessions/{id}     — force close a session
//	GET    /v1/dictation/stream/sessions/{id}/ws  — upgrade to WebSocket with Sec-WebSocket-Protocol: ticket.<ticket>
func (h *StreamHandler) Mount(mux *http.ServeMux) {
	mux.HandleFunc("/v1/dictation/stream/sessions", h.collectionHandler)
	mux.HandleFunc("/v1/dictation/stream/sessions/", h.itemHandler)
}

// streamCapabilities tells the client, at session-create time, whether live
// provider streaming is actually available so it can fall back to the batch
// endpoint without a doomed WS round trip. Emulation is reserved ("off" in
// v1; a config-gated chunked-batch mode may fill it later).
type streamCapabilities struct {
	Streaming bool   `json:"streaming"`
	Emulation string `json:"emulation"`
}

type createStreamSessionResponse struct {
	SessionID     string             `json:"session_id"`
	WSURL         string             `json:"ws_url"`
	WSSubprotocol string             `json:"ws_subprotocol,omitempty"`
	Ticket        string             `json:"ticket"`
	ExpiresAt     string             `json:"expires_at"`
	Capabilities  streamCapabilities `json:"capabilities"`
	// BudgetExpiresAt is the deadline of the Voice quota the edge reserved
	// for this recording. It is empty when the edge reserved nothing, which
	// is the case for an unmetered local caller.
	BudgetExpiresAt string `json:"budget_expires_at,omitempty"`
}

func (h *StreamHandler) collectionHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		h.createSession(w, r)
	default:
		w.Header().Set("Allow", "POST")
		httpx.WriteError(w, http.StatusMethodNotAllowed, "method_not_allowed",
			"only POST is accepted at this endpoint")
	}
}

func (h *StreamHandler) itemHandler(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1/dictation/stream/sessions/")
	var (
		sessionID   string
		subresource string
	)
	if slash := strings.Index(path, "/"); slash >= 0 {
		sessionID = path[:slash]
		subresource = path[slash+1:]
	} else {
		sessionID = path
	}
	if strings.TrimSpace(sessionID) == "" {
		httpx.WriteError(w, http.StatusNotFound, "not_found", "session id missing from path")
		return
	}

	switch {
	case subresource == "ws" && r.Method == http.MethodGet:
		h.upgradeWS(w, r, sessionID)
	case subresource == "renew" && r.Method == http.MethodPost:
		h.renewSession(w, r, sessionID)
	case subresource == "" && r.Method == http.MethodDelete:
		h.deleteSession(w, r, sessionID)
	default:
		w.Header().Set("Allow", "GET (ws), POST (renew), DELETE")
		httpx.WriteError(w, http.StatusMethodNotAllowed, "method_not_allowed",
			"unsupported method for this sub-resource")
	}
}

// renewSession adopts a Gateway-reserved Voice budget for a live recording.
// It mirrors the voice session's renewal: the middleware already verified the
// edge identity and the budget HMAC over that identity's subject and org,
// and the manager requires the same owner. A recording whose reservation has
// been spent, or that was never reserved, is refused rather than extended.
func (h *StreamHandler) renewSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	id := middleware.IdentityFromContext(r.Context())
	if id.UserID == "" {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthenticated", "identity not available on context")
		return
	}
	budget := wssession.VoiceBudget(middleware.VoiceBudgetFromContext(r.Context()))
	if id.Source != "edge_hmac" || id.UserID == "" || budget.ReservationID == "" {
		httpx.WriteError(w, http.StatusForbidden, "voice_budget_required", "Reserve Voice quota through the edge before renewing a recording.")
		return
	}
	err := h.manager.RenewVoiceBudget(sessionID, wssession.Identity{UserID: id.UserID, OrgID: id.OrgID}, budget)
	if errors.Is(err, wssession.ErrVoiceBudgetUnavailable) {
		// A reservation that cannot be verified never refuses the recording
		// (D-2026-12-09-02): it continues on the 60-minute grace window, and
		// the minutes it produces settle afterwards as overage.
		budget = wssession.GraceBudget(time.Now())
		err = h.manager.RenewVoiceBudget(sessionID, wssession.Identity{UserID: id.UserID, OrgID: id.OrgID}, budget)
	}
	if err != nil {
		switch {
		case errors.Is(err, wssession.ErrVoiceBudgetNotRenewable):
			httpx.WriteError(w, http.StatusConflict, "voice_budget_not_renewable", "This recording cannot be extended; start a new one.")
		case errors.Is(err, wssession.ErrSessionOwnerMismatch):
			httpx.WriteError(w, http.StatusForbidden, "forbidden", "you do not own this recording")
		case errors.Is(err, wssession.ErrSessionNotFound):
			httpx.WriteError(w, http.StatusNotFound, "session_not_found", "recording not found")
		default:
			httpx.WriteError(w, http.StatusInternalServerError, "renew_failed", err.Error())
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(createStreamSessionResponse{
		SessionID:       sessionID,
		BudgetExpiresAt: time.Unix(budget.ExpiresAt, 0).UTC().Format(time.RFC3339),
	})
}

func (h *StreamHandler) createSession(w http.ResponseWriter, r *http.Request) {
	id := middleware.IdentityFromContext(r.Context())
	if id.UserID == "" {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthenticated", "identity not available on context")
		return
	}
	// The edge may have reserved Voice quota for this recording. The
	// reservation is claimed with the session, so a replayed grant admits no
	// media, and it bounds the recording the same way it bounds a voice
	// session. An unmetered local caller carries no reservation and is
	// admitted as before.
	budget := wssession.VoiceBudget(middleware.VoiceBudgetFromContext(r.Context()))
	if budget.Deferred {
		// A recording has no conversation start to activate a prepared hold at.
		httpx.WriteError(w, http.StatusForbidden, "voice_budget_activation_unsupported", "A recording needs an immediate Voice reservation.")
		return
	}
	owner := wssession.Identity{
		UserID: id.UserID,
		OrgID:  id.OrgID,
		Plan:   id.Plan,
		Role:   id.Role,
		// Only a verified v3 edge envelope sets it; admission counts per device.
		DeviceID:     id.DeviceID,
		VoiceInDoubt: id.VoiceInDoubt,
	}
	session, ticket, err := h.manager.CreateWithVoiceBudget(owner, "", budget, nil)
	if wssession.SoftQuotaFailOpen(err) {
		// A budget that cannot be verified, or a device cap already reached,
		// never refuses a recording (D-2026-12-09-02): it starts on the
		// 60-minute grace window and its minutes settle afterwards as overage.
		budget = wssession.GraceBudget(time.Now())
		session, ticket, err = h.manager.CreateWithVoiceBudget(owner, "", budget, nil)
	}
	if err == nil {
		// Capture the edge-resolved voice preferences at mint time: the WS
		// upgrade authenticates via ticket and never sees the edge headers.
		// The middleware attaches them only under a verified edge HMAC, so a
		// plain bearer/browser caller cannot inject a preference. Non-secret
		// provider names; used as the segment default when a `start` frame
		// omits provider_profile_id.
		session.VoicePrefs = wssession.VoicePrefs(middleware.VoicePrefsFromContext(r.Context()))
		// So are the names of the person's household (people, rooms, devices).
		session.VoiceAgentBinding.KnowledgeKeyterms = middleware.VoiceAgentBindingFromContext(r.Context()).KnowledgeKeyterms
		if profile, ok := dataprofile.FromContext(r.Context()); ok {
			session.DataProfile = &profile
		}
		// Resolve customization at HTTP session-mint time while the verified
		// database context token is valid. The subsequent ticket-authenticated
		// WebSocket upgrade carries no DB context token and may outlive its TTL.
		if h.customization != nil && !owner.VoiceInDoubt {
			mintCtx := r.Context()
			scope := speechstorage.ScopeFromContext(mintCtx)
			scope.UserID = id.UserID
			scope.TenantID = id.OrgID
			mintCtx = speechstorage.WithScope(mintCtx, scope)
			mintCtx = internalcustomize.WithVocabularyRef(mintCtx, session.VoicePrefs.Vocabulary)
			snap, snapErr := h.customization.snapshotDictationCustomization(mintCtx)
			if store.IsDBContextError(snapErr) {
				h.manager.Remove(session.ID)
				failure := dbContextTranscribeFailure(snapErr)
				httpx.WriteError(w, failure.status, failure.code, failure.message)
				return
			}
			session.DictationCustomization = snap
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, wssession.ErrGlobalLimitExceeded):
			w.Header().Set("Retry-After", "30")
			httpx.WriteError(w, http.StatusServiceUnavailable, "global_limit_exceeded", "The streaming service is at its overall capacity. Try again in a moment.")
		default:
			httpx.WriteError(w, http.StatusInternalServerError, "create_failed", err.Error())
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	budgetExpiresAt := ""
	if session.VoiceBudget.ReservationID != "" {
		budgetExpiresAt = time.Unix(session.VoiceBudget.ExpiresAt, 0).UTC().Format(time.RFC3339)
	}
	_ = json.NewEncoder(w).Encode(createStreamSessionResponse{
		SessionID:       session.ID,
		WSURL:           h.webSocketURL(r, session.ID),
		WSSubprotocol:   wssession.TicketSubprotocol(ticket),
		Ticket:          ticket,
		ExpiresAt:       h.manager.TicketExpiresAt().Format(time.RFC3339),
		BudgetExpiresAt: budgetExpiresAt,
		Capabilities: streamCapabilities{
			Streaming: h.router.HasDictationStreaming(),
			Emulation: "off",
		},
	})
}

func (h *StreamHandler) deleteSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	id := middleware.IdentityFromContext(r.Context())
	if id.UserID == "" {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthenticated", "identity not available on context")
		return
	}
	s, err := h.manager.Get(sessionID)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "session_not_found", err.Error())
		return
	}
	if s.Owner.UserID != id.UserID && id.Role != "admin" {
		httpx.WriteError(w, http.StatusForbidden, "forbidden", "you do not own this session")
		return
	}
	h.manager.Remove(sessionID)
	w.WriteHeader(http.StatusNoContent)
}

func (h *StreamHandler) upgradeWS(w http.ResponseWriter, r *http.Request, sessionID string) {
	if !wssession.UpgradeOriginAllowed(r, h.allowedOrigins) {
		// The rejected client holds a valid ticket for a pending session that
		// will never attach. Release it now so the per-identity limit does not
		// block the retry until the ticket expires. Requiring a valid ticket
		// keeps unauthenticated callers from closing sessions they do not own.
		ticket, _ := wssession.ExtractTicket(r)
		if h.manager.VerifyTicket(sessionID, ticket) == nil {
			h.manager.Remove(sessionID)
		}
		httpx.WriteError(w, http.StatusForbidden, "origin_not_allowed", "websocket origin is not allowed")
		return
	}

	ticket, ticketSubproto := wssession.ExtractTicket(r)
	if err := h.manager.VerifyTicket(sessionID, ticket); err != nil {
		switch {
		case errors.Is(err, wssession.ErrSessionExpired):
			httpx.WriteError(w, http.StatusGone, "ticket_expired", err.Error())
		default:
			httpx.WriteError(w, http.StatusUnauthorized, "invalid_ticket", err.Error())
		}
		return
	}
	session, err := h.manager.Get(sessionID)
	if err != nil {
		httpx.WriteError(w, http.StatusNotFound, "session_not_found", err.Error())
		return
	}
	ctx := r.Context()
	current, hasCurrent := dataprofile.FromContext(ctx)
	if session.DataProfile != nil || hasCurrent {
		id := middleware.IdentityFromContext(ctx)
		if !hasCurrent || id.UserID != session.Owner.UserID || id.OrgID != session.Owner.OrgID {
			httpx.WriteError(w, http.StatusForbidden, dataprofile.ReasonUnresolvable, "A current verified data protection profile is required to resume this recording.")
			return
		}
		if session.DataProfile != nil {
			current, err = dataprofile.Meet(*session.DataProfile, current)
		}
		if err != nil || current.Zero() || current.Local() {
			httpx.WriteError(w, http.StatusForbidden, dataprofile.ReasonCapabilityDenied, "Streaming dictation is not qualified for these data protection settings.")
			return
		}
		ctx = dataprofile.WithProfile(ctx, current)
	}
	if err := h.manager.Attach(sessionID); err != nil {
		switch {
		case errors.Is(err, wssession.ErrSessionAlreadyActive):
			httpx.WriteError(w, http.StatusConflict, "already_active", err.Error())
		default:
			httpx.WriteError(w, http.StatusInternalServerError, "attach_failed", err.Error())
		}
		return
	}

	// A ticket alone never consumes a streaming provider slot. Count the
	// attached recording before any PCM reaches STT.
	if err := h.manager.StartVoiceMedia(sessionID); err != nil {
		h.manager.Remove(sessionID)
		switch {
		case errors.Is(err, wssession.ErrGlobalLimitExceeded):
			w.Header().Set("Retry-After", "1")
			httpx.WriteError(w, http.StatusServiceUnavailable, "global_limit_exceeded", "No streaming capacity is available. Try again in a moment.")
		case errors.Is(err, wssession.ErrSessionNotFound):
			httpx.WriteError(w, http.StatusNotFound, "session_not_found", "Recording not found.")
		case errors.Is(err, wssession.ErrSessionAlreadyActive):
			httpx.WriteError(w, http.StatusConflict, "already_active", "Recording already active.")
		default:
			w.Header().Set("Retry-After", "1")
			httpx.WriteError(w, http.StatusServiceUnavailable, "stream_unavailable", "Recording is temporarily unavailable.")
		}
		return
	}

	acceptOpts := &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Origin was checked explicitly above.
	}
	if ticketSubproto != "" {
		// Echo the negotiated subprotocol per RFC 6455 §4.2.2 so the browser
		// accepts the handshake.
		acceptOpts.Subprotocols = []string{ticketSubproto}
	}
	conn, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		h.manager.Remove(sessionID)
		return
	}
	conn.SetReadLimit(h.readLimit)

	adapter := &StreamAdapter{
		Session:        session,
		Conn:           conn,
		Router:         h.router,
		Customization:  h.customization,
		IdleTimeout:    h.idleTimeout,
		MaxDuration:    h.maxSessionDuration,
		MaxStreamAudio: h.maxStreamAudio,
		// The recording publishes the renewer of its reserved Voice window,
		// so the edge can move the deadline forward while the recording runs.
		SetVoiceBudgetRenewer: func(renew func(wssession.VoiceBudget) error) {
			h.manager.SetVoiceBudgetRenewer(sessionID, renew)
		},
		OnClose: func() {
			h.manager.Remove(sessionID)
		},
	}
	// Run the pumps; returns only when the session ends or the client
	// disconnects. Not run in a goroutine: the HTTP handler owns the
	// connection for its lifetime, which keeps observability correct.
	adapter.Run(ctx)
}

func (h *StreamHandler) webSocketURL(r *http.Request, sessionID string) string {
	return wssession.WebSocketURL(r.Host, r.Header.Get(httpx.APIPrefixHeader), h.publicURL,
		h.trustedProxies.RequestIsHTTPS(r), "/dictation/stream/sessions/"+sessionID+"/ws")
}
