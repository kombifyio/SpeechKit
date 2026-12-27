//go:build linux

package customization

import (
	"context"
	"net/http"
	"strings"

	"github.com/kombifyio/SpeechKit/app/internal/server/httpx"
	"github.com/kombifyio/SpeechKit/app/internal/server/storageauth"
	"github.com/kombifyio/SpeechKit/app/internal/store"
	speechcustomize "github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
)

func listOpts(r *http.Request) store.CustomizationListOpts {
	return store.CustomizationListOpts{
		Language:        r.URL.Query().Get("language"),
		Mode:            speechcustomize.Mode(r.URL.Query().Get("mode")),
		Stage:           speechcustomize.Stage(r.URL.Query().Get("stage")),
		IncludeDisabled: strings.EqualFold(r.URL.Query().Get("include_disabled"), "true") || r.URL.Query().Get("include_disabled") == "1",
		Source:          r.URL.Query().Get("source"),
	}
}

func (h *Handler) requestScopeContext(w http.ResponseWriter, r *http.Request, fallback speechcustomize.ScopeRef, write bool) (context.Context, bool) {
	ctx, scopeErr := storageauth.ResolveCustomizationScopeContext(r.Context(), r, fallback, h.store, storageauth.ScopeTargetCustomization, write)
	if scopeErr != nil {
		httpx.WriteError(w, scopeErr.Status, scopeErr.Code, scopeErr.Message)
		return nil, false
	}
	return ctx, true
}
