//go:build linux

package voiceagent

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/kombifyio/SpeechKit/app/internal/server/httpx"
	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"

	"github.com/coder/websocket"
)

// ── WebSocket upgrade ───────────────────────────────────────────────────────

func (h *Handler) upgradeWS(w http.ResponseWriter, r *http.Request, sessionID string) {
	// Ticketed native clients (no Origin header) proceed to ticket
	// verification; browser requests stay subject to the Origin allowlist.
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

	ticket, ticketSubproto := extractWSTicket(r)
	if err := h.manager.VerifyTicket(sessionID, ticket); err != nil {
		switch {
		case errors.Is(err, ErrSessionExpired):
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
	if session.AnonymousGuide != h.anonymous {
		httpx.WriteError(w, http.StatusForbidden, "voice_session_route_mismatch", "Use the route that created this session.")
		return
	}
	if err := h.manager.Attach(sessionID); err != nil {
		switch {
		case errors.Is(err, ErrSessionExpired):
			// Only the one-time ticket window expires a socket here. A lapsed
			// reservation never refuses the media (D-2026-12-09-02).
			httpx.WriteError(w, http.StatusGone, "ticket_expired", "The one-time upgrade ticket has expired. Start a new voice session.")
		case errors.Is(err, ErrSessionAlreadyActive):
			httpx.WriteError(w, http.StatusConflict, "already_active", err.Error())
		default:
			httpx.WriteError(w, http.StatusInternalServerError, "attach_failed", err.Error())
		}
		return
	}

	acceptOpts := &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Origin was checked explicitly above.
	}
	if ticketSubproto != "" {
		// Echo the negotiated subprotocol per RFC 6455 §4.2.2 so the
		// browser accepts the handshake. Listing it here makes the
		// coder/websocket library emit Sec-WebSocket-Protocol on the
		// 101 response.
		acceptOpts.Subprotocols = []string{ticketSubproto}
	}
	conn, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		// Attach won admission, but Accept failed before an Adapter or provider
		// could run. This handler alone can prove a trusted zero settlement.
		h.reportUnstartedSession(context.WithoutCancel(r.Context()), session)
		h.manager.Remove(sessionID)
		slog.Warn("voiceagent: WS upgrade failed", "session_id", sessionID, "err", err) // #nosec G706 -- slog writes request/session values as structured attributes, not interpolated log text.
		return
	}
	conn.SetReadLimit(h.readLimit)
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	if err := h.manager.SetConversationStop(sessionID, stop); err != nil {
		_ = conn.CloseNow()
		h.reportUnstartedSession(context.WithoutCancel(ctx), session)
		h.manager.Remove(sessionID)
		return
	}

	adapter := &Adapter{
		Session:          session,
		Conn:             conn,
		Providers:        h.providers,
		DefaultProvider:  h.defaultProvider,
		FailoverProvider: h.failoverProvider,
		SecondFailover:   h.secondFailover,
		Persona:          h.persona,
		native:           h.native,
		MediaBridge:      h.mediaBridge,
		WakeVerifier:     h.wakeVerifier,
		Vocabulary:       h.vocabulary,
		IdleTimeout:      h.idleTimeout,
		MaxDuration:      h.maxSessionDuration,
		Heartbeat:        h.heartbeat,
		OnStart: func() error {
			return h.manager.StartConversation(sessionID)
		},
		OnUsage: func(usage VoiceUsage) {
			credential := session.DelegatedCredential
			if session.AgentAuthority != nil {
				// A renewed delegation replaces the mint credential for every later report.
				credential = session.AgentAuthority.Current().Credential
			}
			h.reportVoiceUsage(context.WithoutCancel(ctx), credential, usage)
		},
		SetVoiceBudgetRenewer: func(renew func(wssession.VoiceBudget) error) {
			h.manager.SetVoiceBudgetRenewer(sessionID, renew)
		},
		OnEnd: func(reason string) {
			h.manager.SetEndReason(sessionID, modeEndReason(reason))
		},
		OnClose: func() {
			h.manager.FinishConversation(sessionID)
		},
		OnOutcome: h.outcome,
		NoticeTTS: h.noticeTTS,
	}
	if activator, ok := h.usage.(VoiceBudgetActivator); ok {
		adapter.ActivateVoiceBudget = activator.Activate
	}
	// Run the pumps; returns only when session ends or the client
	// disconnects. We intentionally do not run this in a goroutine: the
	// HTTP handler owns the connection for its lifetime, which keeps
	// observability and tracing correct.
	adapter.Run(ctx)
}

func (h *Handler) webSocketURL(r *http.Request, sessionID string) string {
	requestIsHTTPS := h != nil && h.trustedProxies.RequestIsHTTPS(r)
	publicURL := ""
	if h != nil {
		publicURL = h.publicURL
	}
	if h.anonymous {
		return wssession.WebSocketURL(r.Host, r.Header.Get(httpx.APIPrefixHeader), publicURL,
			requestIsHTTPS, "/anonymous/voiceagent/sessions/"+sessionID+"/ws")
	}
	return wssession.WebSocketURL(r.Host, r.Header.Get(httpx.APIPrefixHeader), publicURL,
		requestIsHTTPS, "/voiceagent/sessions/"+sessionID+"/ws")
}

func wsTicketSubprotocol(ticket string) string {
	return wssession.TicketSubprotocol(ticket)
}

// extractWSTicket reads only the Sec-WebSocket-Protocol subprotocol form.
// The returned subproto string MUST be echoed back to the client via
// AcceptOptions.Subprotocols so the WS handshake completes per RFC 6455.
func extractWSTicket(r *http.Request) (ticket, subproto string) {
	return wssession.ExtractTicket(r)
}

func normalizeAllowedOrigins(origins []string) []string {
	return wssession.NormalizeAllowedOrigins(origins)
}

func originAllowedForWebSocket(origin string, allowed []string) bool {
	return wssession.OriginAllowed(origin, allowed)
}
