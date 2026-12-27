package store

import (
	"context"
	"log/slog"
	"os"
	"time"
)

// ── Stats ────────────────────────────────────────────────────────────────────

func (s *sqlStore) Stats(ctx context.Context) (Stats, error) {
	var stats Stats
	var totalLatency, latencyCount int64
	err := s.withQuery(ctx, true, func(q sqlExecutor) error {
		scopes, found, err := s.readScopesIn(ctx, q)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		if len(scopes.ids) == 1 {
			return q.QueryRowContext(ctx, s.dialect.rebind(`SELECT transcriptions_count, quick_notes_count, total_words,
			total_audio_duration_ms, total_latency_ms, latency_count
			FROM store_stats WHERE scope_id = ?`), scopes.ids[0]).
				Scan(&stats.Transcriptions, &stats.QuickNotes, &stats.TotalWords, &stats.TotalAudioDurationMs, &totalLatency, &latencyCount)
		}
		inScope, scopeArgs := scopes.where("scope_id")
		return q.QueryRowContext(ctx, s.dialect.rebind(`SELECT
		COALESCE(SUM(transcriptions_count), 0), COALESCE(SUM(quick_notes_count), 0),
		COALESCE(SUM(total_words), 0), COALESCE(SUM(total_audio_duration_ms), 0),
		COALESCE(SUM(total_latency_ms), 0), COALESCE(SUM(latency_count), 0)
		FROM store_stats WHERE `+inScope), scopeArgs...).
			Scan(&stats.Transcriptions, &stats.QuickNotes, &stats.TotalWords, &stats.TotalAudioDurationMs, &totalLatency, &latencyCount)
	})
	if err != nil {
		return Stats{}, err
	}
	if stats.TotalAudioDurationMs > 0 {
		stats.AverageWordsPerMinute = float64(stats.TotalWords) / (float64(stats.TotalAudioDurationMs) / float64(time.Minute/time.Millisecond))
	}
	if latencyCount > 0 {
		stats.AverageLatencyMs = totalLatency / latencyCount
	}
	return stats, nil
}

// ── Maintenance ──────────────────────────────────────────────────────────────

func (s *sqlStore) enforceStorageLimit() {
	if s.postgresRuntimeRole && s.postgresEnforceDBContext {
		return
	}
	s.enforceAudioRetention()

	maxMB := s.policySnapshot().maxStorageMB
	if maxMB <= 0 {
		return
	}
	ctx := context.Background()
	scopeSQL, scopeArgs, err := s.installScopeSQL(ctx, "scope_id")
	if err != nil {
		slog.Warn("store: storage limit scope", "err", err)
		return
	}
	entries, err := os.ReadDir(s.audioDir)
	if err != nil {
		return
	}
	var totalSize int64
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		totalSize += info.Size()
	}
	limitBytes := int64(maxMB) * 1024 * 1024
	if totalSize <= limitBytes {
		return
	}

	// Choose the oldest assets until the budget fits (a read, no transaction).
	// An install-scoped store evicts only its own rows and the legacy shared
	// ones; another install's audio is not this cap's to spend.
	rows, err := s.db.QueryContext(ctx, s.dialect.rebind( //nolint:contextcheck // background goroutine should not be bound to request context
		`SELECT owner_kind AS kind, owner_id AS id, path
		 FROM audio_assets
		 WHERE path <> ''`+scopeSQL+`
		 ORDER BY created_at ASC, id ASC`,
	), scopeArgs...)
	if err != nil {
		return
	}
	type evicted struct {
		kind, path string
		id         int64
	}
	var chosen []evicted
	for rows.Next() && totalSize > limitBytes {
		var e evicted
		if err := rows.Scan(&e.kind, &e.id, &e.path); err != nil {
			slog.Warn("store: scan cleanup row", "err", err)
			continue
		}
		if e.path == "" {
			continue
		}
		info, err := os.Stat(e.path)
		if err != nil {
			continue
		}
		totalSize -= info.Size()
		chosen = append(chosen, e)
	}
	if err := rows.Err(); err != nil {
		slog.Warn("store: cleanup rows error", "err", err)
	}
	_ = rows.Close()
	if len(chosen) == 0 {
		return
	}
	// The rows go first, in one transaction with no file I/O (the delete
	// triggers record each file); the files after the commit, through the
	// remover that drops each record once its file is gone.
	tx, err := s.db.BeginTx(context.Background(), nil) //nolint:contextcheck // background goroutine should not be bound to request context
	if err != nil {
		slog.Warn("store: begin cleanup tx", "err", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck // deferred rollback, error not actionable
	for _, e := range chosen {
		if err := deleteAudioAsset(context.Background(), tx, s.dialect.name, e.kind, e.id, e.path); err != nil { //nolint:contextcheck // background goroutine should not be bound to request context
			slog.Warn("store: delete audio asset", "kind", e.kind, "id", e.id, "err", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		slog.Warn("store: commit cleanup tx", "err", err)
		return
	}
	for _, e := range chosen {
		if err := s.removeManagedFile(context.Background(), e.path); err != nil {
			slog.Warn("store: remove audio", "err", err)
		}
	}
}

func (s *sqlStore) enforceAudioRetention() {
	days := s.policySnapshot().audioRetentionDays
	if days <= 0 {
		return
	}
	s.removeAudioCreatedBefore(time.Now().Add(-time.Duration(days) * 24 * time.Hour))
}
