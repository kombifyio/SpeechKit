//go:build linux

package middleware

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"runtime/debug"

	"go.opentelemetry.io/otel/propagation"
)

// Recover turns panics in downstream handlers into 500 responses with a JSON
// error envelope, logging the stack trace for post-mortem debugging. Without
// this, a single buggy handler crashes the whole process.
func Recover() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				rec := recover()
				if rec == nil {
					return
				}
				// Recover surrounds RequestID. Extract just the W3C trace so
				// a recovered panic can still be correlated with the inbound call.
				ctx := propagation.TraceContext{}.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
				slog.ErrorContext(ctx, "handler panic", // #nosec G706 -- slog writes panic details as structured attributes, not interpolated log text.
					"err", rec,
					"method", r.Method,
					"path", r.URL.Path,
					"stack", string(debug.Stack()),
				)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    "internal",
						"message": "internal server error",
					},
				})
			}()
			next.ServeHTTP(w, r)
		})
	}
}
