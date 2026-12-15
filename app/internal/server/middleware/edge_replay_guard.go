//go:build linux

package middleware

import (
	"database/sql"

	edgeauth "github.com/kombifyio/SpeechKit/internal/edgeauthv1"
)

func PostgresEdgeReplay(db *sql.DB) (edgeauth.ReplayGuard, error) {
	return edgeauth.NewSQLReplayGuard(db, "speechkit_edge_nonces", 2*edgeHMACMaxSkew)
}

func LocalEdgeReplay() edgeauth.ReplayGuard {
	return edgeauth.NewMemoryReplayGuard(2*edgeHMACMaxSkew, 1<<17)
}
