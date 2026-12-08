package store

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

var _ RecordingSessionStore = (*SQLiteStore)(nil)
var _ RecordingSessionStore = (*PostgresStore)(nil)

func (s *sqlStore) SaveRecordingSession(ctx context.Context, session RecordingSession) (int64, error) {
	scopeID, err := s.scopeID(ctx)
	if err != nil {
		return 0, err
	}
	owner, _ := RecordOwnerFromContext(ctx)
	session = normalizeRecordingSession(session)
	if session.NotebookID > 0 {
		if err := s.ensureNotebookInScope(ctx, session.NotebookID, scopeID); err != nil {
			return 0, err
		}
	}

	return s.dialect.insertReturningID(ctx, s.db,
		`INSERT INTO recording_sessions (
			scope_id, external_id, kind, status, capture_status, summary_status, summary_error,
			title, language, language_base, provider, model, input_source, processing_mode,
			summary, started_at, ended_at, capture_started_at, capture_paused_at,
			capture_stopped_at, summary_updated_at, owner_user_id, owner_org_id, owner_source,
			notebook_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		scopeID,
		session.ExternalID,
		string(session.Kind),
		string(session.Status),
		string(session.CaptureStatus),
		string(session.SummaryStatus),
		session.SummaryError,
		session.Title,
		session.Language,
		normalizeDictionaryLanguage(session.Language),
		session.Provider,
		session.Model,
		session.InputSource,
		session.ProcessingMode,
		session.Summary,
		session.StartedAt,
		nullableRecordingTime(session.EndedAt),
		nullableRecordingTime(session.CaptureStartedAt),
		nullableRecordingTime(session.CapturePausedAt),
		nullableRecordingTime(session.CaptureStoppedAt),
		nullableRecordingTime(session.SummaryUpdatedAt),
		owner.UserID,
		owner.OrgID,
		owner.Source,
		nullableInt64(session.NotebookID),
	)
}

func (s *sqlStore) UpdateRecordingSessionSummary(ctx context.Context, id int64, summary string) error {
	scopes, err := s.scopes(ctx)
	if err != nil {
		return err
	}
	inScope, scopeArgs := scopes.where("scope_id")
	now := time.Now().UTC()
	result, err := s.db.ExecContext(ctx, s.dialect.rebind(fmt.Sprintf(
		`UPDATE recording_sessions
		 SET summary = ?, summary_status = ?, summary_error = '', summary_updated_at = ?, updated_at = %s
		 WHERE id = ? AND `, s.dialect.now())+inScope),
		scopedArgs(scopeArgs, strings.TrimSpace(summary), string(RecordingSessionSummaryReady), now, id)...,
	)
	if err != nil {
		return fmt.Errorf("update recording session summary: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *sqlStore) UpdateRecordingSessionCaptureStatus(ctx context.Context, id int64, status RecordingSessionCaptureStatus, at time.Time) error {
	scopes, err := s.scopes(ctx)
	if err != nil {
		return err
	}
	inScope, scopeArgs := scopes.where("scope_id")
	status = normalizeRecordingSessionCaptureStatus(status)
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	setParts := []string{"capture_status = ?"}
	args := []any{string(status)}
	switch status {
	case RecordingSessionCaptureRecording:
		setParts = append(setParts,
			"capture_started_at = COALESCE(capture_started_at, ?)",
			"capture_stopped_at = NULL",
		)
		args = append(args, at)
	case RecordingSessionCapturePaused:
		setParts = append(setParts, "capture_paused_at = ?")
		args = append(args, at)
	case RecordingSessionCaptureStopped:
		setParts = append(setParts, "capture_stopped_at = ?")
		args = append(args, at)
	case RecordingSessionCaptureIdle:
		setParts = append(setParts,
			"capture_started_at = NULL",
			"capture_paused_at = NULL",
			"capture_stopped_at = NULL",
		)
	}
	query := fmt.Sprintf(
		`UPDATE recording_sessions SET %s, updated_at = %s WHERE id = ? AND `,
		strings.Join(setParts, ", "),
		s.dialect.now(),
	) + inScope
	args = append(args, id)
	args = append(args, scopeArgs...)
	result, err := s.db.ExecContext(ctx, s.dialect.rebind(query), args...)
	if err != nil {
		return fmt.Errorf("update recording session capture status: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *sqlStore) UpdateRecordingSessionSummaryStatus(ctx context.Context, id int64, status RecordingSessionSummaryStatus, message string, at time.Time) error {
	scopes, err := s.scopes(ctx)
	if err != nil {
		return err
	}
	inScope, scopeArgs := scopes.where("scope_id")
	status = normalizeRecordingSessionSummaryStatus(status)
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	result, err := s.db.ExecContext(ctx, s.dialect.rebind(fmt.Sprintf(
		`UPDATE recording_sessions
		 SET summary_status = ?, summary_error = ?, summary_updated_at = ?, updated_at = %s
		 WHERE id = ? AND `, s.dialect.now())+inScope),
		scopedArgs(scopeArgs, string(status), strings.TrimSpace(message), at, id)...,
	)
	if err != nil {
		return fmt.Errorf("update recording session summary status: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *sqlStore) FinishRecordingSession(ctx context.Context, id int64, summary string, endedAt time.Time) error {
	scopes, err := s.scopes(ctx)
	if err != nil {
		return err
	}
	inScope, scopeArgs := scopes.where("scope_id")
	if endedAt.IsZero() {
		endedAt = time.Now().UTC()
	}
	// An empty summary must not erase one that already exists: the finish
	// hook always passes "" for meetings (notes arrive later via the
	// enhancement job), and blindly overwriting would wipe a summary the
	// user already generated. Without a new summary the summary columns are
	// left untouched.
	summary = strings.TrimSpace(summary)
	var (
		result sql.Result
		err2   error
	)
	if summary == "" {
		result, err2 = s.db.ExecContext(ctx, s.dialect.rebind(fmt.Sprintf(
			`UPDATE recording_sessions
			 SET status = ?, capture_status = ?, capture_stopped_at = COALESCE(capture_stopped_at, ?),
			     ended_at = ?, updated_at = %s
			 WHERE id = ? AND `, s.dialect.now())+inScope),
			scopedArgs(scopeArgs,
				string(RecordingSessionStatusFinished),
				string(RecordingSessionCaptureStopped),
				endedAt.UTC(),
				endedAt.UTC(),
				id,
			)...,
		)
	} else {
		result, err2 = s.db.ExecContext(ctx, s.dialect.rebind(fmt.Sprintf(
			`UPDATE recording_sessions
			 SET status = ?, capture_status = ?, capture_stopped_at = COALESCE(capture_stopped_at, ?),
			     summary = ?, summary_status = ?, summary_error = '', summary_updated_at = ?,
			     ended_at = ?, updated_at = %s
			 WHERE id = ? AND `, s.dialect.now())+inScope),
			scopedArgs(scopeArgs,
				string(RecordingSessionStatusFinished),
				string(RecordingSessionCaptureStopped),
				endedAt.UTC(),
				summary,
				string(RecordingSessionSummaryReady),
				endedAt.UTC(),
				endedAt.UTC(),
				id,
			)...,
		)
	}
	if err2 != nil {
		return fmt.Errorf("finish recording session: %w", err2)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *sqlStore) DeleteRecordingSession(ctx context.Context, id int64) error {
	scopes, err := s.scopes(ctx)
	if err != nil {
		return err
	}
	inScope, scopeArgs := scopes.where("scope_id")
	rsScope, rsArgs := scopes.where("rs.scope_id")
	snapshotFiles := s.snapshotFilesForSessionDelete(ctx, `rs.id = ? AND `+rsScope, scopedArgs(rsArgs, id)...)
	result, err := s.db.ExecContext(ctx, s.dialect.rebind(`DELETE FROM recording_sessions WHERE id = ? AND `+inScope), scopedArgs(scopeArgs, id)...)
	if err != nil {
		return fmt.Errorf("delete recording session: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return sql.ErrNoRows
	}
	s.removeSnapshotFiles(ctx, snapshotFiles)
	return nil
}

// enforceMeetingRetention discards finished meetings past the retention window.
//
// Only meetings, and only finished ones: a dictation session is a different
// thing with its own lifetime, and a meeting still being recorded is not a
// candidate no matter how long it has run. Pinned meetings are always kept —
// retention exists so a machine does not accumulate transcripts of every call,
// not to delete the one meeting someone needed.
//
// The children (segments, notes, write-ups) go with the session through the
// foreign keys, which is why nothing here deletes them one by one. Snapshot
// image files live outside the database, so their paths are collected before
// the rows cascade away and the files are removed afterwards.
func (s *sqlStore) enforceMeetingRetention() {
	days := s.policySnapshot().meetingRetentionDays
	if days <= 0 {
		return
	}
	ctx := context.Background()
	scopeSQL, scopeArgs, err := s.installScopeSQL(ctx, "scope_id")
	if err != nil {
		slog.Warn("store: meeting retention scope", "err", err)
		return
	}
	rsScopeSQL, rsScopeArgs, err := s.installScopeSQL(ctx, "rs.scope_id")
	if err != nil {
		slog.Warn("store: meeting retention scope", "err", err)
		return
	}
	cutoff := s.dialect.timeArg(time.Now().Add(-time.Duration(days) * 24 * time.Hour))
	snapshotFiles := s.snapshotFilesForSessionDelete(ctx, //nolint:contextcheck // background goroutine should not be bound to a request context
		`rs.kind = ? AND rs.status = ? AND rs.retention_pinned = ? AND rs.ended_at IS NOT NULL AND rs.ended_at < ?`+rsScopeSQL,
		append([]any{
			string(RecordingSessionKindMeeting),
			string(RecordingSessionStatusFinished),
			false,
			cutoff,
		}, rsScopeArgs...)...,
	)
	result, err := s.db.ExecContext(ctx, s.dialect.rebind( //nolint:contextcheck // background goroutine should not be bound to a request context
		`DELETE FROM recording_sessions
		 WHERE kind = ? AND status = ? AND retention_pinned = ? AND ended_at IS NOT NULL AND ended_at < ?`+scopeSQL),
		append([]any{
			string(RecordingSessionKindMeeting),
			string(RecordingSessionStatusFinished),
			false,
			cutoff,
		}, scopeArgs...)...,
	)
	if err != nil {
		slog.Warn("store: meeting retention sweep", "err", err)
		return
	}
	if removed, _ := result.RowsAffected(); removed > 0 {
		s.removeSnapshotFiles(ctx, snapshotFiles)
		slog.Info("store: meetings discarded by retention", "count", removed, "days", days)
	}
}

// SetRecordingSessionPinned keeps one meeting out of the retention sweep.
func (s *sqlStore) SetRecordingSessionPinned(ctx context.Context, id int64, pinned bool) error {
	scopes, err := s.scopes(ctx)
	if err != nil {
		return err
	}
	inScope, scopeArgs := scopes.where("scope_id")
	result, err := s.db.ExecContext(ctx, s.dialect.rebind(fmt.Sprintf(
		`UPDATE recording_sessions SET retention_pinned = ?, updated_at = %s WHERE id = ? AND `,
		s.dialect.now())+inScope),
		scopedArgs(scopeArgs, pinned, id)...,
	)
	if err != nil {
		return fmt.Errorf("pin recording session: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return sql.ErrNoRows
	}
	return nil
}
