package store

import (
	"context"
	"database/sql"
	"strings"
)

func (s *sqlStore) ListRecordingSessions(ctx context.Context, opts ListOpts) ([]RecordingSession, error) {
	sessions := []RecordingSession{}
	err := s.withQuery(ctx, true, func(q sqlExecutor) error {
		scopes, found, err := s.readScopesIn(ctx, q)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		sessions, err = s.listRecordingSessionsIn(ctx, q, scopes, opts)
		return err
	})
	return sessions, err
}

func (s *sqlStore) GetRecordingSession(ctx context.Context, id int64) (*RecordingSession, error) {
	var session *RecordingSession
	err := s.withQuery(ctx, true, func(q sqlExecutor) error {
		scopes, found, err := s.readScopesIn(ctx, q)
		if err != nil {
			return err
		}
		if !found {
			return sql.ErrNoRows
		}
		inScope, scopeArgs := scopes.where("scope_id")
		row := q.QueryRowContext(ctx, s.dialect.rebind(recordingSessionSelectSQL+` WHERE id = ? AND `+inScope), scopedArgs(scopeArgs, id)...)
		session, err = scanRecordingSession(row)
		if err != nil {
			return err
		}
		if session.Segments, err = s.listRecordingSessionSegmentsIn(ctx, q, session.ID); err != nil {
			return err
		}
		if session.Notes, err = s.loadRecordingSessionNotesIn(ctx, q, session.ID); err != nil {
			return err
		}
		if session.Snapshots, err = s.loadRecordingSessionSnapshotsIn(ctx, q, session.ID); err != nil {
			return err
		}
		return nil
	})
	return session, err
}

const recordingSessionSelectSQL = `SELECT id, external_id, kind, status, capture_status, summary_status, summary_error,
		title, language, provider, model, input_source, processing_mode, summary,
		started_at, ended_at, capture_started_at, capture_paused_at, capture_stopped_at,
		summary_updated_at, created_at, updated_at,
		COALESCE(owner_user_id, ''), COALESCE(owner_org_id, ''), COALESCE(owner_source, ''),
		retention_pinned, notebook_id
	FROM recording_sessions`

type recordingSessionRow interface {
	Scan(dest ...any) error
}

func scanRecordingSession(row recordingSessionRow) (*RecordingSession, error) {
	var session RecordingSession
	var endedAt, captureStartedAt, capturePausedAt, captureStoppedAt, summaryUpdatedAt sql.NullTime
	var kind, status, captureStatus, summaryStatus string
	var retentionPinned boolValue
	var notebookID sql.NullInt64
	if err := row.Scan(
		&session.ID,
		&session.ExternalID,
		&kind,
		&status,
		&captureStatus,
		&summaryStatus,
		&session.SummaryError,
		&session.Title,
		&session.Language,
		&session.Provider,
		&session.Model,
		&session.InputSource,
		&session.ProcessingMode,
		&session.Summary,
		&session.StartedAt,
		&endedAt,
		&captureStartedAt,
		&capturePausedAt,
		&captureStoppedAt,
		&summaryUpdatedAt,
		&session.CreatedAt,
		&session.UpdatedAt,
		&session.OwnerUserID,
		&session.OwnerOrgID,
		&session.OwnerSource,
		&retentionPinned,
		&notebookID,
	); err != nil {
		return nil, err
	}
	if endedAt.Valid {
		session.EndedAt = endedAt.Time
	}
	if captureStartedAt.Valid {
		session.CaptureStartedAt = captureStartedAt.Time
	}
	if capturePausedAt.Valid {
		session.CapturePausedAt = capturePausedAt.Time
	}
	if captureStoppedAt.Valid {
		session.CaptureStoppedAt = captureStoppedAt.Time
	}
	if summaryUpdatedAt.Valid {
		session.SummaryUpdatedAt = summaryUpdatedAt.Time
	}
	session.RetentionPinned = bool(retentionPinned)
	session.NotebookID = notebookID.Int64
	session.Kind = RecordingSessionKind(kind)
	session.Status = RecordingSessionStatus(status)
	session.CaptureStatus = normalizeRecordingSessionCaptureStatus(RecordingSessionCaptureStatus(captureStatus))
	session.SummaryStatus = normalizeRecordingSessionSummaryStatus(RecordingSessionSummaryStatus(summaryStatus))
	return &session, nil
}

func (s *sqlStore) ensureRecordingSessionInScopeIn(ctx context.Context, q sqlExecutor, scopes scopeSet, id int64) error {
	inScope, scopeArgs := scopes.where("scope_id")
	var found int64
	return q.QueryRowContext(ctx, s.dialect.rebind(`SELECT id FROM recording_sessions WHERE id = ? AND `+inScope), scopedArgs(scopeArgs, id)...).Scan(&found)
}

func (s *sqlStore) listRecordingSessionsByScopeIDIn(ctx context.Context, q sqlExecutor, scopeID int64, opts ...ListOpts) ([]RecordingSession, error) {
	return s.listRecordingSessionsIn(ctx, q, scopeSet{own: scopeID, ids: []int64{scopeID}}, opts...)
}

func (s *sqlStore) listRecordingSessionsIn(ctx context.Context, q sqlExecutor, scopes scopeSet, opts ...ListOpts) ([]RecordingSession, error) {
	inScope, args := scopes.where("scope_id")
	query := recordingSessionSelectSQL + ` WHERE ` + inScope
	if len(opts) > 0 {
		if kind := strings.ToLower(strings.TrimSpace(opts[0].Kind)); kind != "" {
			query += ` AND kind = ?`
			args = append(args, kind)
		}
	}
	query += ` ORDER BY created_at DESC, id DESC`
	if len(opts) > 0 {
		limit := opts[0].Limit
		if limit > 0 {
			query += ` LIMIT ?`
			args = append(args, limit)
		}
	}
	rows, err := q.QueryContext(ctx, s.dialect.rebind(query), args...)
	if err != nil {
		return nil, err
	}
	sessions := []RecordingSession{}
	for rows.Next() {
		session, err := scanRecordingSession(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		sessions = append(sessions, *session)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	// Load segments after closing the outer cursor so a single transaction
	// connection (pgx) never holds two active result sets at once.
	for i := range sessions {
		sessions[i].Segments, err = s.listRecordingSessionSegmentsIn(ctx, q, sessions[i].ID)
		if err != nil {
			return nil, err
		}
	}
	return sessions, nil
}
