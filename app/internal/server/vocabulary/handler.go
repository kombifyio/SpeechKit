//go:build linux

package vocabulary

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/kombifyio/SpeechKit/app/internal/server/httpx"
	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/server/storageauth"
	"github.com/kombifyio/SpeechKit/app/internal/store"
	speechcustomize "github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
)

type Handler struct {
	store store.UserDictionaryStore
}

func New(dictionaryStore store.UserDictionaryStore) *Handler {
	return &Handler{store: dictionaryStore}
}

func (h *Handler) Mount(mux *http.ServeMux) {
	mux.HandleFunc("/v1/vocabulary/dictionary", h.dictionary)
}

type replaceRequest struct {
	Language string                      `json:"language"`
	Entries  []store.UserDictionaryEntry `json:"entries"`
}

func (h *Handler) dictionary(w http.ResponseWriter, r *http.Request) {
	if h.store == nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, "store_unavailable", "vocabulary storage is not configured")
		return
	}
	switch r.Method {
	case http.MethodGet:
		ctx, scopeErr := storageauth.ResolveCustomizationScopeContext(r.Context(), r, speechcustomize.ScopeRef{}, h.store, storageauth.ScopeTargetDictionary, false)
		if scopeErr != nil {
			httpx.WriteError(w, scopeErr.Status, scopeErr.Code, scopeErr.Message)
			return
		}
		language := strings.TrimSpace(r.URL.Query().Get("language"))
		entries, err := h.store.ListUserDictionaryEntries(ctx, language)
		if err != nil {
			storageauth.WriteStoreError(w, http.StatusInternalServerError, "dictionary_read_failed", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
	case http.MethodPost:
		if middleware.IdentityFromContext(r.Context()).Role != "admin" {
			httpx.WriteError(w, http.StatusForbidden, "admin_required", "dictionary writes require an admin identity")
			return
		}
		var body replaceRequest
		if !decodeJSON(w, r, &body) {
			return
		}
		if body.Language == "" {
			body.Language = strings.TrimSpace(r.URL.Query().Get("language"))
		}
		ctx, scopeErr := storageauth.ResolveCustomizationScopeContext(r.Context(), r, speechcustomize.ScopeRef{}, h.store, storageauth.ScopeTargetDictionary, true)
		if scopeErr != nil {
			httpx.WriteError(w, scopeErr.Status, scopeErr.Code, scopeErr.Message)
			return
		}
		if err := h.store.ReplaceUserDictionaryEntries(ctx, body.Language, body.Entries); err != nil {
			storageauth.WriteStoreError(w, http.StatusInternalServerError, "dictionary_write_failed", err)
			return
		}
		entries, err := h.store.ListUserDictionaryEntries(ctx, body.Language)
		if err != nil {
			storageauth.WriteStoreError(w, http.StatusInternalServerError, "dictionary_read_failed", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
	default:
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodPost)
		httpx.WriteError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed on this resource")
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer func() { _ = r.Body.Close() }()
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(dst); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
