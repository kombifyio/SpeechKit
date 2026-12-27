package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

var _ MeetingSummaryBatchStore = (*SQLiteStore)(nil)
var _ MeetingSummaryBatchStore = (*PostgresStore)(nil)

func (s *sqlStore) UpsertMeetingSummaryBatch(ctx context.Context, batch MeetingSummaryBatch) (MeetingSummaryBatch, error) {
	batch.BatchKey = strings.TrimSpace(batch.BatchKey)
	if batch.BatchKey == "" || batch.StartSegmentID <= 0 || batch.EndSegmentID < batch.StartSegmentID {
		return MeetingSummaryBatch{}, fmt.Errorf("invalid meeting summary batch")
	}
	now := time.Now().UTC()
	var result MeetingSummaryBatch
	err := s.withQuery(ctx, false, func(q sqlExecutor) error {
		scopes, found, err := s.readScopesIn(ctx, q)
		if err != nil {
			return err
		}
		if !found {
			return sql.ErrNoRows
		}
		if err := s.ensureRecordingSessionInScopeIn(ctx, q, scopes, batch.SessionID); err != nil {
			return err
		}
		_, err = q.ExecContext(ctx, s.dialect.rebind(`
			INSERT INTO meeting_summary_batches
				(session_id, batch_key, level, start_segment_id, end_segment_id, source_fingerprint,
				 status, digest_json, provider, model, error_kind, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(batch_key) DO UPDATE SET
				status = excluded.status,
				digest_json = excluded.digest_json,
				provider = excluded.provider,
				model = excluded.model,
				error_kind = excluded.error_kind,
				updated_at = excluded.updated_at`),
			batch.SessionID, batch.BatchKey, batch.Level, batch.StartSegmentID, batch.EndSegmentID,
			batch.SourceFingerprint, string(batch.Status), batch.DigestJSON, batch.Provider,
			batch.Model, batch.ErrorKind, now)
		if err != nil {
			return fmt.Errorf("upsert meeting summary batch: %w", err)
		}
		rows, err := s.loadMeetingSummaryBatchesIn(ctx, q, batch.SessionID)
		if err != nil {
			return err
		}
		for _, stored := range rows {
			if stored.BatchKey == batch.BatchKey {
				result = stored
				return nil
			}
		}
		return fmt.Errorf("upserted meeting summary batch not found")
	})
	return result, err
}

func (s *sqlStore) ListMeetingSummaryBatches(ctx context.Context, sessionID int64) ([]MeetingSummaryBatch, error) {
	var out []MeetingSummaryBatch
	err := s.withQuery(ctx, true, func(q sqlExecutor) error {
		scopes, found, err := s.readScopesIn(ctx, q)
		if err != nil {
			return err
		}
		if !found {
			return sql.ErrNoRows
		}
		if err := s.ensureRecordingSessionInScopeIn(ctx, q, scopes, sessionID); err != nil {
			return err
		}
		out, err = s.loadMeetingSummaryBatchesIn(ctx, q, sessionID)
		return err
	})
	return out, err
}

// loadMeetingSummaryBatchesIn reads the digests of a session the caller has
// already established access to.
func (s *sqlStore) loadMeetingSummaryBatchesIn(ctx context.Context, q sqlExecutor, sessionID int64) ([]MeetingSummaryBatch, error) {
	rows, err := q.QueryContext(ctx, s.dialect.rebind(`
		SELECT id, session_id, batch_key, level, start_segment_id, end_segment_id,
		       source_fingerprint, status, digest_json, provider, model, error_kind,
		       created_at, updated_at
		FROM meeting_summary_batches
		WHERE session_id = ?
		ORDER BY level, start_segment_id, id`), sessionID)
	if err != nil {
		return nil, fmt.Errorf("list meeting summary batches: %w", err)
	}
	defer rows.Close() //nolint:errcheck // rows.Err below reports iteration failures; close error is not actionable
	out := make([]MeetingSummaryBatch, 0)
	for rows.Next() {
		var batch MeetingSummaryBatch
		var status string
		if err := rows.Scan(
			&batch.ID, &batch.SessionID, &batch.BatchKey, &batch.Level,
			&batch.StartSegmentID, &batch.EndSegmentID, &batch.SourceFingerprint,
			&status, &batch.DigestJSON, &batch.Provider, &batch.Model,
			&batch.ErrorKind, &batch.CreatedAt, &batch.UpdatedAt,
		); err != nil {
			return nil, err
		}
		batch.Status = MeetingSummaryBatchStatus(status)
		out = append(out, batch)
	}
	return out, rows.Err()
}
