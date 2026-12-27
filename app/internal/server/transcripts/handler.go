//go:build linux

package transcripts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/kombifyio/SpeechKit/app/internal/server/httpx"
	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/server/storageauth"
	"github.com/kombifyio/SpeechKit/app/internal/store"
)

type Handler struct {
	store store.Store
}

func New(store store.Store) *Handler {
	return &Handler{store: store}
}

func (h *Handler) Mount(mux *http.ServeMux) {
	mux.HandleFunc("/v1/transcripts", h.transcripts)
	mux.HandleFunc("/v1/transcripts/", h.transcriptItem)
}

func (h *Handler) MountVoiceAgentReads(mux *http.ServeMux) {
	mux.HandleFunc("/v1/voiceagent/sessions/", h.ServeVoiceAgentSession)
}

func requireReader(w http.ResponseWriter, r *http.Request) bool {
	if strings.TrimSpace(middleware.IdentityFromContext(r.Context()).UserID) == "" {
		httpx.WriteError(w, http.StatusUnauthorized, "unauthenticated", "authentication is required")
		return false
	}
	return true
}

func (h *Handler) transcripts(w http.ResponseWriter, r *http.Request) {
	if h.store == nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, "store_unavailable", "transcript storage is not configured")
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	limit, ok := queryLimit(r, 50)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_limit", "limit must be an integer from 1 to 200")
		return
	}
	if !requireReader(w, r) {
		return
	}
	opts := storageauth.ListOptsForIdentity(r, limit)
	ctx := storageauth.ContextWithRequestOwner(r.Context(), r)
	list, err := h.store.ListTranscriptions(ctx, opts)
	if err != nil {
		writeReadFailure(r.Context(), w, "transcripts_read_failed", "transcripts could not be read", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"transcripts": list})
}

func (h *Handler) transcriptItem(w http.ResponseWriter, r *http.Request) {
	if h.store == nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, "store_unavailable", "transcript storage is not configured")
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	id, ok := idFromPath(r.URL.Path, "/v1/transcripts/")
	if !ok {
		httpx.WriteError(w, http.StatusNotFound, "transcript_not_found", "transcript id missing")
		return
	}
	if !requireReader(w, r) {
		return
	}
	ctx := storageauth.ContextWithRequestOwner(r.Context(), r)
	got, err := h.store.GetTranscription(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httpx.WriteError(w, http.StatusNotFound, "transcript_not_found", "transcript not found")
			return
		}
		writeReadFailure(r.Context(), w, "transcript_read_failed", "transcript could not be read", err)
		return
	}
	if !storageauth.CanReadOwned(r, got.OwnerUserID, got.OwnerOrgID) {
		httpx.WriteError(w, http.StatusForbidden, "forbidden", "transcript is not owned by this caller")
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// ServeVoiceAgentSession uses the same ownership checks for persisted
// transcripts and summaries with or without the live voice agent enabled.
func (h *Handler) ServeVoiceAgentSession(w http.ResponseWriter, r *http.Request) {
	if h.store == nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, "store_unavailable", "voice agent session storage is not configured")
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	vs, ok := h.store.(store.VoiceAgentSessionStore)
	if !ok {
		httpx.WriteError(w, http.StatusServiceUnavailable, "store_unavailable", "voice agent session storage is not configured")
		return
	}
	id, tail, ok := sessionPath(r.URL.Path)
	if !ok {
		httpx.WriteError(w, http.StatusNotFound, "session_not_found", "voice agent session subresource not found")
		return
	}
	if !requireReader(w, r) {
		return
	}
	ctx := storageauth.ContextWithRequestOwner(r.Context(), r)
	session, err := vs.GetVoiceAgentSession(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httpx.WriteError(w, http.StatusNotFound, "session_not_found", "voice agent session not found")
			return
		}
		writeReadFailure(r.Context(), w, "session_read_failed", "voice agent session could not be read", err)
		return
	}
	if !storageauth.CanReadOwned(r, session.OwnerUserID, session.OwnerOrgID) {
		httpx.WriteError(w, http.StatusForbidden, "forbidden", "voice agent session is not owned by this caller")
		return
	}
	switch tail {
	case "transcript":
		writeJSON(w, http.StatusOK, map[string]any{
			"id":         session.ID,
			"transcript": session.Transcript,
			"turns":      session.Turns,
			"language":   session.Language,
			"created_at": session.CreatedAt,
		})
	case "summary":
		writeJSON(w, http.StatusOK, map[string]any{
			"id":         session.ID,
			"summary":    session.Summary,
			"language":   session.Language,
			"created_at": session.CreatedAt,
		})
	default:
		httpx.WriteError(w, http.StatusNotFound, "session_not_found", "voice agent session subresource not found")
	}
}

func sessionPath(path string) (int64, string, bool) {
	rest := strings.TrimPrefix(path, "/v1/voiceagent/sessions/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 2 || (parts[1] != "transcript" && parts[1] != "summary") {
		return 0, "", false
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		return 0, "", false
	}
	return id, parts[1], true
}

func idFromPath(path, prefix string) (int64, bool) {
	rest := strings.Trim(strings.TrimPrefix(path, prefix), "/")
	if rest == "" || strings.Contains(rest, "/") {
		return 0, false
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	return id, err == nil && id > 0
}

func queryLimit(r *http.Request, fallback int) (int, bool) {
	values, ok := r.URL.Query()["limit"]
	if !ok {
		return fallback, true
	}
	if len(values) != 1 {
		return 0, false
	}
	raw := strings.TrimSpace(values[0])
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, false
	}
	if n > 200 {
		return 0, false
	}
	return n, true
}

// writeReadFailure answers a failed store read: 503/403 when the database
// context is missing or rejected, else 500 with code. The cause is logged and
// never sent, as it can name database objects.
func writeReadFailure(ctx context.Context, w http.ResponseWriter, code, message string, err error) {
	slog.ErrorContext(ctx, "transcripts: store read failed", "code", code, "db_context_error", store.IsDBContextError(err), "err", err)
	if storageauth.WriteDBContextError(w, err) {
		return
	}
	httpx.WriteError(w, http.StatusInternalServerError, code, message)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func methodNotAllowed(w http.ResponseWriter, allowed ...string) {
	w.Header().Set("Allow", strings.Join(allowed, ", "))
	httpx.WriteError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed on this resource")
}
