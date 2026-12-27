//go:build linux

package voiceagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/app/internal/server/httpx"
	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/server/transcripts"
	"github.com/kombifyio/SpeechKit/app/internal/server/wssession"
	"github.com/kombifyio/SpeechKit/app/internal/store"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/responses"
)

// ── HTTP endpoints ──────────────────────────────────────────────────────────

type createSessionResponse struct {
	SessionID       string `json:"session_id"`
	AISessionID     string `json:"ai_session_id,omitempty"`
	MediaOnly       bool   `json:"media_only,omitempty"`
	WSURL           string `json:"ws_url"`
	WSSubprotocol   string `json:"ws_subprotocol,omitempty"`
	Ticket          string `json:"ticket"`
	ExpiresAt       string `json:"expires_at"`
	BudgetExpiresAt string `json:"budget_expires_at,omitempty"`
	// SessionExpiresAt is a registered-agent session's effective deadline: the earlier of its budget and its
	// delegation. A client renews before it, not only before budget_expires_at.
	SessionExpiresAt string           `json:"session_expires_at,omitempty"`
	LiveKit          *LiveKitJoinInfo `json:"livekit,omitempty"`
}

type createSessionRequest struct {
	CloudProcessingConsent bool               `json:"cloud_processing_consent,omitempty"`
	Locale                 string             `json:"locale,omitempty"`
	AISessionID            string             `json:"ai_session_id,omitempty"`
	Provider               string             `json:"provider,omitempty"`
	TargetAgentID          string             `json:"target_agent_id,omitempty"`
	DirectEndpoint         *responses.Context `json:"direct_endpoint,omitempty"`
}

type listSessionsResponse struct {
	Sessions []listedSession `json:"sessions"`
	Metrics  SessionStats    `json:"metrics"`
}

type listedSession struct {
	SessionID   string `json:"session_id"`
	State       string `json:"state"`
	CreatedAt   string `json:"created_at"`
	HasWSClient bool   `json:"has_ws_client"`
}

func (h *Handler) collectionHandler(w http.ResponseWriter, r *http.Request) {
	if h.anonymous && r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodPost:
		h.createSession(w, r)
	case http.MethodGet:
		h.listSessions(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		httpx.WriteError(w, http.StatusMethodNotAllowed, "method_not_allowed",
			"only GET and POST are accepted at this endpoint")
	}
}

func (h *Handler) itemHandler(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1/voiceagent/sessions/")
	// Expect "{id}", "{id}/ws", "{id}/livekit-token", "{id}/transcript", or "{id}/summary".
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
	case subresource == "llm/chat/completions" && r.Method == http.MethodPost:
		h.native.serveCallback(w, r, sessionID)
	case subresource == "renew" && r.Method == http.MethodPost:
		h.renewSession(w, r, sessionID)
	case subresource == "ws" && r.Method == http.MethodGet:
		h.upgradeWS(w, r, sessionID)
	case subresource == "livekit-token" && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		h.liveKitToken(w, r, sessionID)
	case subresource == "turns" && r.Method == http.MethodGet:
		h.listTurnReceipts(w, r, sessionID)
	case strings.HasPrefix(subresource, "turns/") && r.Method == http.MethodGet:
		h.turnReceipt(w, r, sessionID, strings.TrimPrefix(subresource, "turns/"))
	case subresource == "" && r.Method == http.MethodDelete:
		h.deleteSession(w, r, sessionID)
	case (subresource == "transcript" || subresource == "summary") && r.Method == http.MethodGet:
		transcripts.New(h.store).ServeVoiceAgentSession(w, r)
	default:
		w.Header().Set("Allow", "GET (ws/transcript/summary), DELETE")
		httpx.WriteError(w, http.StatusMethodNotAllowed, "method_not_allowed",
			"unsupported method for this sub-resource")
	}
}

func (h *Handler) listTurnReceipts(w http.ResponseWriter, r *http.Request, sessionID string) {
	id := middleware.IdentityFromContext(r.Context())
	if id.UserID == "" || id.Source == "" || id.Source == "none" {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication is required")
		return
	}
	ledger, ok := h.store.(store.VoiceTurnReceiptStore)
	if !ok || ledger == nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, "turn_receipts_unavailable", "turn receipt storage is unavailable")
		return
	}
	receipts, err := ledger.ListVoiceTurns(r.Context(), id.UserID, id.OrgID, sessionID)
	if err != nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, "turn_receipts_unavailable", "turn receipts could not be read")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"session_id": sessionID, "turns": receipts})
}

func (h *Handler) turnReceipt(w http.ResponseWriter, r *http.Request, sessionID, turnID string) {
	id := middleware.IdentityFromContext(r.Context())
	if id.UserID == "" || id.Source == "" || id.Source == "none" {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication is required")
		return
	}
	if turnID == "" || strings.Contains(turnID, "/") || len(turnID) > 256 || !strings.HasPrefix(turnID, sessionID+":") {
		http.NotFound(w, r)
		return
	}
	ledger, ok := h.store.(store.VoiceTurnReceiptStore)
	if !ok || ledger == nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, "turn_receipts_unavailable", "turn receipt storage is unavailable")
		return
	}
	receipt, err := ledger.GetVoiceTurn(r.Context(), id.UserID, id.OrgID, sessionID, turnID)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, "turn_receipts_unavailable", "turn receipt could not be read")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(receipt)
}

func (h *Handler) createSession(w http.ResponseWriter, r *http.Request) {
	id := middleware.IdentityFromContext(r.Context())
	if id.UserID == "" {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthenticated", "identity not available on context")
		return
	}
	var input createSessionRequest
	var requestBytes []byte
	if r.Body != nil {
		var err error
		requestBytes, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 192<<10))
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_request", "Voice context is too large")
			return
		}
		decoder := json.NewDecoder(bytes.NewReader(requestBytes))
		if err := decoder.Decode(&input); err != nil && !errors.Is(err, io.EOF) {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_request", "request body must be valid JSON")
			return
		}
	}
	input.AISessionID = strings.TrimSpace(input.AISessionID)
	if input.AISessionID != "" && !opaqueVoiceID.MatchString(input.AISessionID) {
		// The AI session hint is untrusted free text until proven opaque;
		// it must never reach telemetry/PostHog raw (platform-9ph400.1.5).
		httpx.WriteError(w, http.StatusBadRequest, "invalid_request", "ai_session_id must be an opaque identifier")
		return
	}
	input.Provider = normalizeProviderName(input.Provider)
	input.TargetAgentID = strings.TrimSpace(input.TargetAgentID)
	if id.VoiceInDoubt {
		// Answer through the server's ordinary voice provider without
		// reopening a private chat, bound model or external endpoint.
		input = createSessionRequest{Locale: input.Locale}
	}
	if h.anonymous {
		budget := middleware.VoiceBudgetFromContext(r.Context())
		if !middleware.IsAnonymousEdge(id) || !input.CloudProcessingConsent || input.Provider != "anonymous-guide" || input.AISessionID != "" || input.TargetAgentID != "" || input.DirectEndpoint != nil ||
			budget.ReservationID == "" || budget.ExpiresAt <= time.Now().Unix() || budget.ExpiresAt > time.Now().Unix()+60 || len(input.Locale) > 35 ||
			strings.TrimSpace(r.Header.Get(anonymousGrantHeader)) == "" {
			httpx.WriteError(w, http.StatusForbidden, "anonymous_voice_admission_required", "Start a consented, bounded public voice session through Gateway.")
			return
		}
		if h.providers["anonymous-guide"] == nil {
			httpx.WriteError(w, http.StatusServiceUnavailable, "provider_unavailable", "Public voice is not configured.")
			return
		}
	} else if input.Provider == "anonymous-guide" {
		httpx.WriteError(w, http.StatusForbidden, "anonymous_voice_route_required", "Use the public voice route.")
		return
	}
	binding := middleware.VoiceAgentBindingFromContext(r.Context())
	if binding.DirectEndpoint != nil || input.DirectEndpoint != nil || input.Provider == "kombify-endpoint" {
		digest := sha256.Sum256(requestBytes)
		if binding.DirectEndpoint == nil || input.DirectEndpoint == nil || input.Provider != "kombify-endpoint" || input.AISessionID != "" || input.TargetAgentID != "" ||
			hex.EncodeToString(digest[:]) != binding.RequestDigest || input.DirectEndpoint.Connection != binding.DirectEndpoint.Connection || input.DirectEndpoint.Surface != binding.DirectEndpoint.Surface ||
			input.DirectEndpoint.ConversationID != binding.DirectEndpoint.ConversationID || responses.ValidateContext(input.DirectEndpoint.Messages) != nil {
			httpx.WriteError(w, http.StatusForbidden, "voice_endpoint_binding_mismatch", "Own endpoint request does not match the authorized direct conversation")
			return
		}
		directEndpoint := *input.DirectEndpoint
		directEndpoint.Messages = append([]responses.Message(nil), directEndpoint.Messages...)
		binding.DirectEndpoint = &directEndpoint
	}
	if binding.TargetAgentID != "" && (input.Provider != "kombify-agent" || input.TargetAgentID != binding.TargetAgentID || (binding.AISessionID != "" && input.AISessionID != binding.AISessionID)) {
		httpx.WriteError(w, http.StatusForbidden, "voice_agent_binding_mismatch", "registered agent request does not match the edge-authorized target")
		return
	}
	// A registered session holds a renewable delegation: renewals swap it for the same agent, route and chat.
	var agentDelegation wssession.AgentDelegation
	if binding.TargetAgentID != "" && !h.anonymous {
		delegation, delegationErr := newAgentDelegation(binding.Lease, middleware.EdgeOboSubjectTokenFromContext(r.Context()), binding.CredentialExpiresAt, binding.InstanceAuth)
		if delegationErr != nil || delegation.ExpiresAt <= time.Now().Unix() {
			httpx.WriteError(w, http.StatusForbidden, "voice_agent_binding_invalid", "The voice session's agent delegation is not valid. Start a new session.")
			return
		}
		agentDelegation = delegation
	}
	budget := wssession.VoiceBudget(middleware.VoiceBudgetFromContext(r.Context()))
	if h.requireVoiceBudget && !id.VoiceInDoubt && (id.Source != "edge_hmac" || budget.ReservationID == "" || !h.acceptsMinutesBudget(budget)) {
		httpx.WriteError(w, http.StatusForbidden, "voice_budget_required", "Reserve voice minutes before starting a voice session.")
		return
	}
	if binding.ModeBinding != "" && !h.anonymous && binding.ModeReservationID != budget.ReservationID {
		// The Gateway signed the binding for the reservation it made in this same request.
		httpx.WriteError(w, http.StatusForbidden, "voice_mode_binding_invalid", "The voice session's model mode binding is not valid.")
		return
	}
	// The settlement outlives the request that created the session, so it
	// runs on a context detached from that cancellation.
	settlement := context.WithoutCancel(r.Context())
	create := func(budget wssession.VoiceBudget) (*wssession.ManagedSession, string, error) {
		return h.manager.CreateWithVoiceBudget(Identity{
			UserID: id.UserID,
			OrgID:  id.OrgID,
			Plan:   id.Plan,
			Role:   id.Role,
			// Only a verified v3 edge envelope sets it; admission counts per device.
			DeviceID:     id.DeviceID,
			VoiceInDoubt: id.VoiceInDoubt,
		}, input.AISessionID, budget, func(s *wssession.ManagedSession) {
			h.reportUnstartedSession(settlement, s)
		})
	}
	session, ticket, err := create(budget)
	if wssession.SoftQuotaFailOpen(err) {
		// A budget or device cap that cannot be verified never refuses a voice
		// session (D-2026-12-09-02): it is admitted on the 60-minute grace
		// window, and the minutes it produces settle afterwards as overage.
		budget = wssession.GraceBudget(time.Now())
		session, ticket, err = create(budget)
	}
	if err == nil {
		session.AnonymousGuide, session.AnonymousLocale = h.anonymous, input.Locale
		if h.anonymous {
			session.AnonymousGrant = r.Header.Get(anonymousGrantHeader)
		}
		// Capture the optional per-session delegated credential the edge
		// forwarded with this request (a registered agent's A2A turns and the
		// usage report carry it). The middleware only attaches it when
		// edge-HMAC auth succeeded, so a plain bearer/browser caller cannot
		// inject one. Memory-only secret: it is stored on the session record
		// exclusively — never in the ticket, the JSON response, or logs.
		session.DelegatedCredential = middleware.EdgeOboSubjectTokenFromContext(r.Context())
		// Same trust boundary, non-secret payload: the edge-resolved voice
		// preferences (provider/persona names) captured at mint time. The WS
		// upgrade authenticates via ticket and never sees the edge headers,
		// so the session record is the only carrier. Used by the adapter as
		// defaults when the start frame omits provider or persona_id.
		session.VoicePrefs = wssession.VoicePrefs(middleware.VoicePrefsFromContext(r.Context()))
		// The mint-time voice-route pin (verified in middleware, beside the
		// mode binding): stored immutably on the session. A renewal carries
		// no pin and never replaces it, so rolling the policy revision back
		// preserves this session's ongoing turns.
		if pin := middleware.VoiceRoutePinFromContext(r.Context()); pin != nil {
			session.VoiceRoutePin = sessionVoiceRoutePin(pin)
		}
		session.VoiceAgentBinding = wssession.VoiceAgentBinding(binding)
		// Only a delegation signed for its chat is renewable; one without (an edge that does not sign the chat yet)
		// keeps its mint delegation and deadline exactly as before.
		if binding.TargetAgentID != "" && binding.AISessionID != "" && !h.anonymous {
			// Set before the client sees the session id, so no renewal or socket can race it.
			authority, agentErr := wssession.NewAgentAuthority(binding.TargetAgentID, binding.Endpoint, binding.AISessionID, agentDelegation)
			if agentErr != nil {
				h.manager.Remove(session.ID)
				httpx.WriteError(w, http.StatusForbidden, "voice_agent_binding_invalid", "The voice session's agent delegation is not valid. Start a new session.")
				return
			}
			if !h.manager.AttachAgentAuthority(session.ID, authority) {
				httpx.WriteError(w, http.StatusServiceUnavailable, "server_restarting", "The voice service is restarting. Try again in a moment.")
				return
			}
		}
		if binding.ModeBinding != "" && !h.anonymous {
			// The renewable platform-mode binding of this session: renewals keep its nonce and only move it forward.
			if authority, modeErr := wssession.NewModeAuthority(binding.ModeBinding, binding.ModeSignature, binding.ModeEndpoint, binding.ModeExpiresAt); modeErr != nil {
				err = modeErr
			} else if !h.manager.AttachModeAuthority(session.ID, Identity{UserID: id.UserID, OrgID: id.OrgID}, authority) {
				// The session ended while it was being minted; the end was reported with its binding.
				httpx.WriteError(w, http.StatusServiceUnavailable, "server_restarting", "The voice service is restarting. Try again in a moment.")
				return
			}
		}
		if err != nil {
			h.manager.Remove(session.ID)
			httpx.WriteError(w, http.StatusForbidden, "voice_mode_binding_invalid", "The voice session's model mode binding is not valid.")
			return
		}
		if h.anonymous {
			session.DelegatedCredential = ""
			session.VoicePrefs = wssession.VoicePrefs{}
			session.VoiceRoutePin = nil
			session.VoiceAgentBinding = wssession.VoiceAgentBinding{}
		} else if !id.VoiceInDoubt && h.vocabulary != nil {
			// Resolve the owner's recognition vocabulary at HTTP session-mint
			// time while the verified database context token is valid. The
			// ticketed WebSocket upgrade carries no DB context token and may
			// outlive its TTL.
			mintLocale := strings.TrimSpace(input.Locale)
			if strings.EqualFold(mintLocale, "auto") {
				mintLocale = ""
			}
			vocab, vocabErr := h.vocabulary(r.Context(), id.UserID, id.OrgID, session.VoicePrefs, mintLocale)
			if store.IsDBContextError(vocabErr) {
				h.manager.Remove(session.ID)
				writeVoiceAgentDBContextError(r.Context(), w, vocabErr)
				return
			}
			session.Vocabulary = &wssession.VocabularySnapshot{
				Locale:    mintLocale,
				Keyterms:  append([]string(nil), vocab.Keyterms...),
				Prompt:    vocab.Prompt,
				Hint:      vocab.Hint,
				Normalize: vocab.Normalize,
			}
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, wssession.ErrAccountDeviceLimitExceeded):
			httpx.WriteError(w, http.StatusConflict, "account_device_limit_exceeded", "This account already holds voice sessions on its maximum number of devices. End a session on another device, then start again.")
		case errors.Is(err, wssession.ErrDraining):
			w.Header().Set("Retry-After", "1")
			httpx.WriteError(w, http.StatusServiceUnavailable, "server_restarting", "The voice service is restarting. Try again in a moment.")
		case errors.Is(err, ErrGlobalLimitExceeded):
			w.Header().Set("Retry-After", globalLimitRetryAfter)
			httpx.WriteError(w, http.StatusServiceUnavailable, "global_limit_exceeded", serviceCapacityMessage(""))
		default:
			httpx.WriteError(w, http.StatusInternalServerError, "create_failed", err.Error())
		}
		return
	}

	wsURL := h.webSocketURL(r, session.ID)
	wsSubprotocol := wsTicketSubprotocol(ticket)
	expires := h.manager.TicketExpiresAt().Format(time.RFC3339)
	var liveKit *LiveKitJoinInfo
	if h.liveKit != nil && h.liveKit.Enabled() {
		info, err := h.issueSessionLiveKitToken(r.Context(), session)
		if err != nil {
			h.manager.Remove(session.ID)
			httpx.WriteError(w, http.StatusServiceUnavailable, "livekit_token_unavailable", err.Error())
			return
		}
		liveKit = &info
	}

	budgetExpiresAt := ""
	if budget.ReservationID != "" {
		budgetExpiresAt = time.Unix(budget.ExpiresAt, 0).UTC().Format(time.RFC3339)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(createSessionResponse{
		SessionID:        session.ID,
		AISessionID:      session.AISessionID,
		MediaOnly:        session.Owner.VoiceInDoubt,
		WSURL:            wsURL,
		WSSubprotocol:    wsSubprotocol,
		Ticket:           ticket,
		ExpiresAt:        expires,
		BudgetExpiresAt:  budgetExpiresAt,
		SessionExpiresAt: sessionDeadline(h.manager.AgentAuthorityOf(session.ID), budget.ExpiresAt),
		LiveKit:          liveKit,
	})
}

type renewSessionResponse struct {
	SessionID        string `json:"session_id"`
	BudgetExpiresAt  string `json:"budget_expires_at"`
	SessionExpiresAt string `json:"session_expires_at,omitempty"`
}

// sessionDeadline is the effective deadline of a registered-agent session (the earlier of its budget and its
// current delegation) in RFC 3339, or empty for a session without a delegation.
func sessionDeadline(agent *wssession.AgentAuthority, budgetExpiresAt int64) string {
	if agent == nil {
		return ""
	}
	deadline := agent.Current().ExpiresAt
	if budgetExpiresAt > 0 && budgetExpiresAt < deadline {
		deadline = budgetExpiresAt
	}
	return time.Unix(deadline, 0).UTC().Format(time.RFC3339)
}

// renewSession adopts a Gateway-reserved Voice budget for a live session, with
// the session's renewed platform-mode binding and, for a registered agent, its
// re-issued delegation. The middleware already verified the edge identity and
// the budget, mode and agent HMACs over that identity's subject and org; the
// manager requires the same owner. A verified reservation this session does not
// adopt is settled at zero so Cloud never keeps an orphan hold.
func (h *Handler) renewSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	if session, err := h.manager.Get(sessionID); err == nil && session.AnonymousGuide {
		httpx.WriteError(w, http.StatusForbidden, "voice_budget_not_renewable", "Public voice sessions cannot be extended.")
		return
	}
	id := middleware.IdentityFromContext(r.Context())
	budget := wssession.VoiceBudget(middleware.VoiceBudgetFromContext(r.Context()))
	if !h.acceptsMinutesBudget(budget) {
		httpx.WriteError(w, http.StatusForbidden, "voice_budget_required", "A voice minutes reservation is required before voice can continue.")
		return
	}
	if id.Source != "edge_hmac" || id.UserID == "" || budget.ReservationID == "" {
		httpx.WriteError(w, http.StatusForbidden, "voice_budget_required", "Reserve voice minutes through the edge before renewing a voice session.")
		return
	}
	if budget.Deferred {
		httpx.WriteError(w, http.StatusConflict, "voice_budget_not_renewable", "Deferred voice reservations cannot renew an active session.")
		return
	}
	binding := middleware.VoiceAgentBindingFromContext(r.Context())
	// The settlement outlives the request that refuses the renewal, so it
	// runs on a context detached from that cancellation.
	settlement := context.WithoutCancel(r.Context())
	refuse := func() {
		h.reportVoiceUsage(settlement, "", VoiceUsage{SessionID: "renewal-" + budget.ReservationID, ReservationID: budget.ReservationID,
			ReceiptToken: budget.ReceiptToken,
			OwnerUserID:  id.UserID, OwnerOrgID: id.OrgID})
		httpx.WriteError(w, http.StatusConflict, "voice_budget_not_renewable", "This voice session cannot be extended; start a new session.")
	}
	// A session reasoning in its owner's default mode renews its Gateway-signed binding with its budget:
	// the same session nonce and route, a later expiry. Without a valid renewed pair it is not renewable.
	var renewMode func() error
	if authority := h.manager.ModeAuthorityOf(sessionID); authority != nil {
		if binding.ModeBinding == "" || binding.ModeReservationID != budget.ReservationID || authority.CheckRenewal(binding.ModeBinding, binding.ModeSignature, binding.ModeEndpoint, binding.ModeExpiresAt) != nil {
			refuse()
			return
		}
		renewMode = func() error {
			return authority.Renew(binding.ModeBinding, binding.ModeSignature, binding.ModeEndpoint, binding.ModeExpiresAt)
		}
	}
	// A registered-agent session renews its delegation with them: the Gateway re-issued it with the caller's fresh
	// token (a new credential and lease, signed for the same agent, route and chat it took from its live session
	// registry). Without a valid, later delegation for exactly that agent, route and chat the session is not
	// renewable and keeps its current delegation and deadline; the owner is checked by the budget adoption below.
	var renewAgent func() error
	if agent := h.manager.AgentAuthorityOf(sessionID); agent != nil {
		// One renewal of this session at a time, from its checks to its swap: a checked renewal still holds when it
		// commits, and the expiry watch and a renewal never both win (AgentAuthority refuses an expired session).
		unlock := agent.LockRenewal()
		defer unlock()
		next, delegationErr := newAgentDelegation(binding.Lease, middleware.EdgeOboSubjectTokenFromContext(r.Context()), binding.CredentialExpiresAt, binding.InstanceAuth)
		if delegationErr != nil || binding.TargetAgentID == "" || binding.DirectEndpoint != nil || !binding.ConsentVerified || !binding.CloudProcessing ||
			agent.CheckRenewal(binding.TargetAgentID, binding.Endpoint, binding.AISessionID, next) != nil {
			refuse()
			return
		}
		renewAgent = func() error {
			return agent.Renew(binding.TargetAgentID, binding.Endpoint, binding.AISessionID, next)
		}
	} else if binding.TargetAgentID != "" {
		// A delegation for a session that holds none is never adopted.
		refuse()
		return
	}
	err := h.manager.RenewVoiceBudget(sessionID, Identity{UserID: id.UserID, OrgID: id.OrgID}, budget)
	if errors.Is(err, wssession.ErrVoiceBudgetUnavailable) {
		// The reservation this renewal presented cannot be verified or adopted.
		// Voice is never refused for it (D-2026-12-09-02): the hold is settled
		// at zero so Cloud releases it, and the live session continues on the
		// 60-minute grace window, so the renewal answers with that deadline
		// instead of a refusal.
		h.reportVoiceUsage(settlement, "", VoiceUsage{SessionID: "renewal-" + budget.ReservationID, ReservationID: budget.ReservationID,
			ReceiptToken: budget.ReceiptToken,
			OwnerUserID:  id.UserID, OwnerOrgID: id.OrgID})
		budget = wssession.GraceBudget(time.Now())
		// The same owner and live renewer must accept this deadline. A
		// failed swap never becomes a successful renewal.
		err = h.manager.RenewVoiceBudget(sessionID, Identity{UserID: id.UserID, OrgID: id.OrgID}, budget)
	}
	if err == nil {
		// The session adopted the renewed reservation and settles it itself; a swap that fails now (the session's
		// authorization lapsed while the budget switched) answers 503, so the edge keeps the hold, never zero.
		var modeErr, agentErr error
		if renewMode != nil {
			modeErr = renewMode()
		}
		if renewAgent != nil {
			agentErr = renewAgent()
		}
		if modeErr != nil || agentErr != nil {
			httpx.WriteError(w, http.StatusServiceUnavailable, "voice_renewal_incomplete", "This voice session could not be extended; start a new session.")
			return
		}
	}
	if err == nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(renewSessionResponse{SessionID: sessionID,
			BudgetExpiresAt:  time.Unix(budget.ExpiresAt, 0).UTC().Format(time.RFC3339),
			SessionExpiresAt: sessionDeadline(h.manager.AgentAuthorityOf(sessionID), budget.ExpiresAt)})
		return
	}
	if !budget.Grace {
		h.reportVoiceUsage(settlement, "", VoiceUsage{SessionID: "renewal-" + budget.ReservationID, ReservationID: budget.ReservationID,
			ReceiptToken: budget.ReceiptToken,
			OwnerUserID:  id.UserID, OwnerOrgID: id.OrgID})
	}
	switch {
	case errors.Is(err, wssession.ErrSessionNotFound):
		httpx.WriteError(w, http.StatusNotFound, "session_not_found", "No live voice session matches this renewal.")
	case errors.Is(err, wssession.ErrSessionOwnerMismatch):
		httpx.WriteError(w, http.StatusForbidden, "voice_session_owner_mismatch", "The renewing identity does not own this voice session.")
	default:
		httpx.WriteError(w, http.StatusConflict, "voice_budget_not_renewable", "This voice session cannot be extended; start a new session.")
	}
}

func (h *Handler) listSessions(w http.ResponseWriter, r *http.Request) {
	id := middleware.IdentityFromContext(r.Context())
	if id.UserID == "" {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthenticated", "identity not available on context")
		return
	}
	sessions := h.manager.List(id.UserID)
	resp := listSessionsResponse{
		Sessions: make([]listedSession, 0, len(sessions)),
		Metrics:  h.manager.Stats(id.UserID),
	}
	for _, s := range sessions {
		resp.Sessions = append(resp.Sessions, listedSession{
			SessionID:   s.ID,
			State:       string(s.State),
			CreatedAt:   s.CreatedAt.Format(time.RFC3339),
			HasWSClient: s.HasWSClient,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *Handler) deleteSession(w http.ResponseWriter, r *http.Request, sessionID string) {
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

func (h *Handler) liveKitToken(w http.ResponseWriter, r *http.Request, sessionID string) {
	if h.liveKit == nil || !h.liveKit.Enabled() {
		httpx.WriteError(w, http.StatusServiceUnavailable, "livekit_disabled", "LiveKit token minting is not configured")
		return
	}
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
	info, err := h.issueSessionLiveKitToken(r.Context(), s)
	if err != nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, "livekit_token_unavailable", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(info)
}

func (h *Handler) issueSessionLiveKitToken(ctx context.Context, session *ManagedSession) (LiveKitJoinInfo, error) {
	// A missing reservation no longer withholds media: the session runs on the
	// 60-minute grace window and reconciles afterwards (D-2026-12-09-02).
	if session.VoiceBudget.ReservationID != "" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Unix(session.VoiceBudget.ExpiresAt, 0))
		defer cancel()
	}
	return h.liveKit.IssueJoinToken(ctx, session.ID, session.Owner)
}

// VoiceBudgetKind names the reservation this server admits voice sessions on. /healthz
// declares it, and the Gateway release refuses to publish an edge that enforces another
// kind (platform-mf1b4z), so the edge and this server cannot drift apart again.
const VoiceBudgetKind = "speechkit.minutes"

func writeVoiceAgentDBContextError(ctx context.Context, w http.ResponseWriter, err error) {
	slog.ErrorContext(ctx, "voiceagent: session mint vocabulary rejected by database context", "db_context_error", true, "err", err)
	if errors.Is(err, store.ErrMissingDBContext) {
		httpx.WriteError(w, http.StatusServiceUnavailable, "db_context_required",
			"verified database context token is required for this request")
		return
	}
	httpx.WriteError(w, http.StatusForbidden, "db_context_rejected",
		"database context token was rejected or does not match the authenticated caller")
}

// All SpeechKit voice modes (dictation, assist and voice agent) settle 1:1 against
// Cloud voice minutes (D-2026-12-20-02). Any legacy credit-settlement reporter still
// enforces its receipt format.
func (h *Handler) acceptsMinutesBudget(budget wssession.VoiceBudget) bool {
	reporter, hosted := h.usage.(*ServiceHTTPUsageReporter)
	return !hosted || !reporter.CreditSettlement || (!budget.Deferred && strings.HasPrefix(budget.ReceiptToken, "vc1."))
}
