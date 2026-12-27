package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var _ RecordingSessionSnapshotStore = (*SQLiteStore)(nil)
var _ RecordingSessionSnapshotStore = (*PostgresStore)(nil)

// SaveRecordingSessionSnapshot writes the image to the snapshot directory and
// records it against the session. Snapshots are captured locally and stay
// local: the file never leaves the machine through this package.
func (s *sqlStore) SaveRecordingSessionSnapshot(ctx context.Context, sessionID int64, input RecordingSessionSnapshotInput) (*RecordingSessionSnapshot, error) {
	if len(input.Data) == 0 {
		return nil, fmt.Errorf("save recording session snapshot: empty image")
	}
	mimeType := strings.TrimSpace(input.MimeType)
	if mimeType == "" {
		mimeType = "image/png"
	}
	if input.CapturedMs < 0 {
		input.CapturedMs = 0
	}
	var scopes scopeSet
	if err := s.withQuery(ctx, true, func(q sqlExecutor) error {
		var found bool
		var err error
		scopes, found, err = s.readScopesIn(ctx, q)
		if err != nil {
			return err
		}
		if !found {
			return sql.ErrNoRows
		}
		return s.ensureRecordingSessionInScopeIn(ctx, q, scopes, sessionID)
	}); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.snapshotDir, 0o700); err != nil {
		return nil, fmt.Errorf("create snapshot dir: %w", err)
	}
	filename := fmt.Sprintf("meeting-%d-%d%s", sessionID, time.Now().UnixNano(), extensionForImageMime(mimeType))
	path := filepath.Join(s.snapshotDir, filename)
	if err := os.WriteFile(path, input.Data, 0o600); err != nil {
		return nil, fmt.Errorf("save snapshot image: %w", err)
	}
	snapshot := RecordingSessionSnapshot{
		SessionID:  sessionID,
		CapturedMs: input.CapturedMs,
		Path:       path,
		MimeType:   mimeType,
		SizeBytes:  int64(len(input.Data)),
		Width:      input.Width,
		Height:     input.Height,
		Monitor:    strings.TrimSpace(input.Monitor),
		Note:       strings.TrimSpace(input.Note),
		CreatedAt:  time.Now().UTC(),
	}
	err := s.withTx(ctx, nil, func(tx *sql.Tx) error {
		id, err := s.dialect.insertReturningID(ctx, tx,
			`INSERT INTO recording_session_snapshots
				(session_id, captured_ms, path, mime_type, size_bytes, width, height, monitor, note, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			snapshot.SessionID,
			snapshot.CapturedMs,
			snapshot.Path,
			snapshot.MimeType,
			snapshot.SizeBytes,
			snapshot.Width,
			snapshot.Height,
			snapshot.Monitor,
			snapshot.Note,
			s.dialect.timeArg(snapshot.CreatedAt),
		)
		if err != nil {
			return fmt.Errorf("save recording session snapshot: %w", err)
		}
		snapshot.ID = id
		inScope, scopeArgs := scopes.where("scope_id")
		_, _ = tx.ExecContext(ctx, s.dialect.rebind(fmt.Sprintf(
			`UPDATE recording_sessions SET updated_at = %s WHERE id = ? AND `, s.dialect.now())+inScope),
			scopedArgs(scopeArgs, sessionID)...,
		)
		return nil
	})
	if err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	return &snapshot, nil
}

// GetRecordingSessionSnapshot returns one snapshot, path included, so callers
// can serve the image file. Missing snapshots return sql.ErrNoRows.
func (s *sqlStore) GetRecordingSessionSnapshot(ctx context.Context, id int64) (*RecordingSessionSnapshot, error) {
	var snapshot *RecordingSessionSnapshot
	err := s.withQuery(ctx, true, func(q sqlExecutor) error {
		scopes, found, err := s.readScopesIn(ctx, q)
		if err != nil {
			return err
		}
		if !found {
			return sql.ErrNoRows
		}
		inScope, scopeArgs := scopes.where("rs.scope_id")
		row := q.QueryRowContext(ctx, s.dialect.rebind(
			recordingSessionSnapshotSelectSQL+`
			 WHERE rss.id = ? AND `+inScope), scopedArgs(scopeArgs, id)...)
		snapshot, err = scanRecordingSessionSnapshot(row)
		return err
	})
	return snapshot, err
}

// ListRecordingSessionSnapshots returns the session's snapshots in timeline
// order.
func (s *sqlStore) ListRecordingSessionSnapshots(ctx context.Context, sessionID int64) ([]RecordingSessionSnapshot, error) {
	var out []RecordingSessionSnapshot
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
		out, err = s.loadRecordingSessionSnapshotsIn(ctx, q, sessionID)
		return err
	})
	return out, err
}

// loadRecordingSessionSnapshotsIn reads snapshots for a session the caller has
// already established access to.
func (s *sqlStore) loadRecordingSessionSnapshotsIn(ctx context.Context, q sqlExecutor, sessionID int64) ([]RecordingSessionSnapshot, error) {
	rows, err := q.QueryContext(ctx, s.dialect.rebind(
		recordingSessionSnapshotSelectSQL+`
		 WHERE rss.session_id = ?
		 ORDER BY rss.captured_ms ASC, rss.id ASC`), sessionID)
	if err != nil {
		return nil, fmt.Errorf("list recording session snapshots: %w", err)
	}
	defer rows.Close() //nolint:errcheck // rows.Err below reports iteration failures; close error is not actionable
	snapshots := []RecordingSessionSnapshot{}
	for rows.Next() {
		snapshot, err := scanRecordingSessionSnapshot(rows)
		if err != nil {
			return nil, err
		}
		snapshots = append(snapshots, *snapshot)
	}
	return snapshots, rows.Err()
}

// DeleteRecordingSessionSnapshot removes the row and its image file.
func (s *sqlStore) DeleteRecordingSessionSnapshot(ctx context.Context, id int64) error {
	var path string
	err := s.withTx(ctx, nil, func(tx *sql.Tx) error {
		scopes, found, err := s.readScopesIn(ctx, tx)
		if err != nil {
			return err
		}
		if !found {
			return sql.ErrNoRows
		}
		inScope, scopeArgs := scopes.where("rs.scope_id")
		err = tx.QueryRowContext(ctx, s.dialect.rebind(
			`SELECT rss.path FROM recording_session_snapshots rss
			 JOIN recording_sessions rs ON rs.id = rss.session_id
			 WHERE rss.id = ? AND `+inScope), scopedArgs(scopeArgs, id)...).Scan(&path)
		if errors.Is(err, sql.ErrNoRows) {
			return sql.ErrNoRows
		}
		if err != nil {
			return fmt.Errorf("delete recording session snapshot: %w", err)
		}
		if _, err := tx.ExecContext(ctx, s.dialect.rebind(
			`DELETE FROM recording_session_snapshots WHERE id = ?`), id); err != nil {
			return fmt.Errorf("delete recording session snapshot: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.removeSnapshotFiles(ctx, []string{path})
	return nil
}

const recordingSessionSnapshotSelectSQL = `SELECT rss.id, rss.session_id, rss.captured_ms, rss.path,
		rss.mime_type, rss.size_bytes, rss.width, rss.height, rss.monitor, rss.note, rss.description, rss.created_at
	FROM recording_session_snapshots rss
	JOIN recording_sessions rs ON rs.id = rss.session_id`

type recordingSessionSnapshotRow interface {
	Scan(dest ...any) error
}

func scanRecordingSessionSnapshot(row recordingSessionSnapshotRow) (*RecordingSessionSnapshot, error) {
	var snapshot RecordingSessionSnapshot
	if err := row.Scan(
		&snapshot.ID,
		&snapshot.SessionID,
		&snapshot.CapturedMs,
		&snapshot.Path,
		&snapshot.MimeType,
		&snapshot.SizeBytes,
		&snapshot.Width,
		&snapshot.Height,
		&snapshot.Monitor,
		&snapshot.Note,
		&snapshot.Description,
		&snapshot.CreatedAt,
	); err != nil {
		return nil, err
	}
	return &snapshot, nil
}

// snapshotFilesForSessionDelete collects the image paths that a session delete
// (or the retention sweep) would orphan, so the caller can remove the files
// after the rows cascade away.
func (s *sqlStore) snapshotFilesForSessionDelete(ctx context.Context, where string, args ...any) []string {
	return s.snapshotFilesForSessionDeleteIn(ctx, s.db, where, args...)
}

func (s *sqlStore) snapshotFilesForSessionDeleteIn(ctx context.Context, q sqlExecutor, where string, args ...any) []string {
	rows, err := q.QueryContext(ctx, s.dialect.rebind(
		`SELECT rss.path FROM recording_session_snapshots rss
		 JOIN recording_sessions rs ON rs.id = rss.session_id
		 WHERE `+where), args...)
	if err != nil {
		return nil
	}
	defer rows.Close() //nolint:errcheck // rows.Err below reports iteration failures; close error is not actionable
	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return paths
		}
		if path != "" {
			paths = append(paths, path)
		}
	}
	// Best-effort collection for post-delete cleanup: an iteration error keeps
	// the paths gathered so far, matching the Scan-failure branch above.
	if err := rows.Err(); err != nil {
		return paths
	}
	return paths
}

// removeSnapshotFiles deletes image files best-effort: the database row is
// already gone, so a failed remove must not fail the operation. Only files
// inside the store's own directories are removed (removeManagedFile).
func (s *sqlStore) removeSnapshotFiles(ctx context.Context, paths []string) {
	for _, path := range paths {
		if path == "" {
			continue
		}
		if err := s.removeManagedFile(ctx, path); err != nil {
			slog.Warn("store: snapshot file not removed", "err", err)
		}
	}
}

// orphanSnapshotNamePattern matches the names SaveRecordingSessionSnapshot
// gives image files: "meeting-<session>-<unix-nano><ext>". The sweep only
// touches that shape, so a file a person dropped into the folder stays.
var orphanSnapshotNamePattern = regexp.MustCompile(`^meeting-\d+-\d{10,}\.[A-Za-z0-9]{1,10}$`)

// sweepOrphanedSnapshots deletes snapshot files no row references and that
// are older than orphanAudioMinAge. The image is written before the row, so
// a crash between the two leaves a screen capture nothing else will find.
func (s *sqlStore) sweepOrphanedSnapshots(now time.Time) int {
	entries, err := os.ReadDir(s.snapshotDir)
	if err != nil {
		return 0
	}
	referencedPaths, err := queryStrings(context.Background(), s.db, `SELECT path FROM recording_session_snapshots WHERE path <> ''`)
	if err != nil {
		slog.Warn("store: orphan snapshot sweep skipped", "err", err)
		return 0
	}
	referenced := make(map[string]bool, len(referencedPaths))
	for _, path := range referencedPaths {
		referenced[filepath.Base(strings.TrimSpace(path))] = true
	}
	removed := 0
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !orphanSnapshotNamePattern.MatchString(name) || referenced[name] {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < orphanAudioMinAge {
			continue
		}
		if err := s.removeManagedFile(context.Background(), filepath.Join(s.snapshotDir, name)); err != nil {
			slog.Warn("store: orphaned snapshot not removed", "err", err)
			continue
		}
		removed++
	}
	if removed > 0 {
		slog.Info("store: orphaned snapshot files removed", "count", removed)
	}
	return removed
}

func extensionForImageMime(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	default:
		return ".png"
	}
}
