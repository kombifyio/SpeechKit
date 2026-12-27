package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/kombifyio/SpeechKit/app/internal/safepath"
)

// SubjectRightsEffect is emitted only after an acknowledged store operation.
type SubjectRightsEffect string

const (
	SubjectRightsLookup      SubjectRightsEffect = "subject_lookup"
	SubjectRightsRead        SubjectRightsEffect = "export_inventory_read"
	SubjectRightsDeleted     SubjectRightsEffect = "deleted"
	SubjectRightsFileDeleted SubjectRightsEffect = "file_deleted"
)

type subjectRightsEffectsKey struct{}

// WithSubjectRightsEffects attaches a request-local observer to store work.
func WithSubjectRightsEffects(ctx context.Context, confirmed func(SubjectRightsEffect)) context.Context {
	return context.WithValue(ctx, subjectRightsEffectsKey{}, confirmed)
}
func confirmSubjectRightsEffect(ctx context.Context, effect SubjectRightsEffect) {
	if confirmed, ok := ctx.Value(subjectRightsEffectsKey{}).(func(SubjectRightsEffect)); ok {
		confirmed(effect)
	}
}

// SubjectRightsBinding reports the backend and every possible host from the live
// driver's configuration. Pool fallbacks must agree on processor placement.
func (s *sqlStore) SubjectRightsBinding(ctx context.Context) (string, []string, error) {
	if s.dialect == dialectSQLite {
		return "sqlite", nil, nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return "", nil, err
	}
	defer conn.Close() //nolint:errcheck // returns the connection to its pool
	var hosts []string
	err = conn.Raw(func(raw any) error {
		pg, ok := raw.(*stdlib.Conn)
		if !ok {
			return driver.ErrBadConn
		}
		cfg := pg.Conn().Config()
		hosts = append(hosts, cfg.Host)
		for _, fallback := range cfg.Fallbacks {
			if fallback != nil {
				hosts = append(hosts, fallback.Host)
			}
		}
		return nil
	})
	return "postgres", hosts, err
}

// SubjectRightsStore is the optional extension a hosted deployment uses to
// export and erase everything one account (identified by the subject string
// the server stored as owner_user_id and scope user_id) holds. It complements
// ScopePrivacyStore, which addresses one storage scope, not one account.
type SubjectRightsStore interface {
	// SubjectIDs lists every non-empty account subject the store holds data for.
	SubjectIDs(ctx context.Context) ([]string, error)
	// CountSubject reports the rows held per table for the subject, by owner
	// column and by storage scope: the rows ExportSubject reads.
	CountSubject(ctx context.Context, subject string) (map[string]int64, error)
	// DeleteSubject removes every row of the subject and returns the file paths
	// the rows referenced. Managed audio and snapshot files are removed here;
	// WakewordAudioPaths are relative to the wake-word audio directory, which
	// only the caller knows. First the subject is fenced: from then on inserts
	// of its owner rows and storage scopes are refused. Then one transaction
	// deletes every row and records each file path a deleted row named as
	// pending under the subject's reference (SubjectReference), from the delete
	// itself. A mark is dropped only once its file is positively gone, so a
	// failed or interrupted cleanup survives the deletion of the rows.
	DeleteSubject(ctx context.Context, subject string) (SubjectDeleteResult, error)
	// PendingErasure reports whether files of an erasure are still pending for
	// the reference after its rows are gone.
	PendingErasure(ctx context.Context, subjectRef string) (bool, error)
	// ResumeErasure removes the managed files still pending for the reference
	// and returns the pending wake-word paths for the caller to remove.
	ResumeErasure(ctx context.Context, subjectRef string) (SubjectDeleteResult, error)
	// ClearPendingWakeword drops the pending marks of wake-word files the
	// caller has removed.
	ClearPendingWakeword(ctx context.Context, subjectRef string, paths []string) error
	// FinishErasure lifts the erasure fence of the reference once no file is
	// pending; it fails while one is.
	FinishErasure(ctx context.Context, subjectRef string) error
}

// Pending-file kinds of subject_erasure_pending_files.
const (
	pendingManaged  = "managed"
	pendingWakeword = "wakeword"
)

// SubjectDeleteResult reports an account erasure.
type SubjectDeleteResult struct {
	Rows               map[string]int64
	WakewordAudioPaths []string
}

// ErrFileOutsideManagedDirs: a recorded file lies outside this store's
// managed directories as written. The server cannot tell another
// installation's file (a desktop's on a shared database) from its own moved,
// misconfigured or unmounted content directory, so the record stays and the
// erasure answers blocked until the file is proven gone: fix the
// configuration, or remove the file at its real location (the installation
// that owns it clears its own record), then retry.
var ErrFileOutsideManagedDirs = errors.New("store: recorded file outside the managed directories")

// Cloud Run replicas have separate ephemeral filesystems. ENOENT on one
// replica cannot prove that a different replica or an earlier host removed
// a recording. This is decided by the host, never by a subject request.
func cloudRunSubjectFilesUnavailable() bool {
	return os.Getenv("K_SERVICE") != "" || os.Getenv("K_REVISION") != "" || os.Getenv("CLOUD_RUN_JOB") != ""
}

// ErrSubjectFilesUnavailable means this process cannot prove removal of a
// recorded file. Keep the erasure fence and file records for recovery.
var ErrSubjectFilesUnavailable = errors.New("store: subject files unavailable on this host")

var _ SubjectRightsStore = (*SQLiteStore)(nil)
var _ SubjectRightsStore = (*PostgresStore)(nil)

// subjectTable is one owner-attributed table. Where is evaluated with the
// subject bound once per `?`.
type subjectTable struct {
	name  string
	where string
}

const (
	ownedTranscriptions = `(SELECT id FROM transcriptions WHERE owner_user_id = ?)`
	ownedVoiceSessions  = `(SELECT id FROM voice_agent_sessions WHERE owner_user_id = ?)`
	ownedRecordings     = `(SELECT id FROM recording_sessions WHERE owner_user_id = ?)`
)

// subjectTables lists the rows attributable to an account through the owner
// columns, children first so every delete respects foreign keys. Rows kept in
// a per-user storage scope are handled through DeleteScope.
var subjectTables = []subjectTable{
	{"voice_turn_receipts", `owner_user_id = ?`},
	{"transcription_audio_assets", `transcription_id IN ` + ownedTranscriptions},
	{"audio_assets", `owner_kind = 'transcription' AND owner_id IN ` + ownedTranscriptions},
	{"voice_agent_session_turns", `session_id IN ` + ownedVoiceSessions},
	{"voice_agent_session_summary_items", `session_id IN ` + ownedVoiceSessions},
	{"recording_session_segments", `session_id IN ` + ownedRecordings},
	{"recording_session_notes", `session_id IN ` + ownedRecordings},
	{"recording_session_snapshots", `session_id IN ` + ownedRecordings},
	{"recording_session_enhancements", `session_id IN ` + ownedRecordings},
	{"meeting_summary_batches", `session_id IN ` + ownedRecordings},
	{"recording_session_imports", `session_id IN ` + ownedRecordings},
	{"recording_session_exports", `session_id IN ` + ownedRecordings},
	{"recording_sessions", `owner_user_id = ?`},
	{"voice_agent_sessions", `owner_user_id = ?`},
	{"transcriptions", `owner_user_id = ?`},
	{"wakeword_activations", `owner_user_id = ?`},
}

func countPlaceholders(where string) int { return strings.Count(where, "?") }

func repeatArg(subject string, n int) []any {
	args := make([]any, n)
	for i := range args {
		args[i] = subject
	}
	return args
}

func (s *sqlStore) requireNonRuntimeForSubjectRights(op string) error {
	if s.dialect == dialectPostgres && s.postgresRuntimeRole && s.postgresEnforceDBContext {
		return fmt.Errorf("%w: cross-tenant subject rights (%s) require the dedicated system role", ErrPostgresRuntimeRole, op)
	}
	return nil
}

func (s *sqlStore) SubjectIDs(ctx context.Context) ([]string, error) {
	if err := s.requireNonRuntimeForSubjectRights("SubjectIDs"); err != nil {
		return nil, err
	}
	if err := s.unhandledVoiceTurnSubjects(ctx); err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	for _, q := range []string{
		`SELECT DISTINCT owner_user_id FROM transcriptions WHERE owner_user_id <> ''`,
		`SELECT DISTINCT owner_user_id FROM voice_agent_sessions WHERE owner_user_id <> ''`,
		`SELECT DISTINCT owner_user_id FROM recording_sessions WHERE owner_user_id <> ''`,
		`SELECT DISTINCT owner_user_id FROM wakeword_activations WHERE owner_user_id <> ''`,
		`SELECT DISTINCT user_id FROM storage_scopes WHERE user_id <> ''`,
	} {
		rows, err := s.db.QueryContext(ctx, q)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			seen[id] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		confirmSubjectRightsEffect(ctx, SubjectRightsLookup)
	}
	if s.dialect == dialectSQLite {
		rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT owner_user_id FROM voice_turn_receipts WHERE owner_user_id <> ''`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			seen[id] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		confirmSubjectRightsEffect(ctx, SubjectRightsLookup)
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// requireSubjectFileCustody checks both the original rows and earlier cleanup
// attempts. Only fixed inventory predicates and column names enter the SQL.
// Do not fetch paths, visit local directories, or infer deletion from ENOENT.
// An empty subject checks just the persistent marks (also made by triggers).
func (s *sqlStore) requireSubjectFileCustody(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, subject, ref string) error {
	if !s.subjectFilesUnavailable {
		return nil
	}
	checks := []string{"SELECT 1 FROM subject_erasure_pending_files WHERE subject_ref = ?"}
	args := []any{ref}
	if subject != "" {
		for _, t := range s.heldTables() {
			if file, ok := subjectFileColumns[t.name]; ok {
				checks = append(checks, "SELECT 1 FROM "+t.name+" WHERE ("+t.where+") AND "+file.path+" <> ''")
				args = append(args, repeatArg(subject, countPlaceholders(t.where))...)
			}
		}
	}
	var held bool
	query := "SELECT EXISTS (" + strings.Join(checks, " UNION ALL ") + ")"
	if err := q.QueryRowContext(ctx, s.dialect.rebind(query), args...).Scan(&held); err != nil {
		return fmt.Errorf("check subject file custody: %w", err)
	}
	confirmSubjectRightsEffect(ctx, SubjectRightsLookup)
	if held {
		return ErrSubjectFilesUnavailable
	}
	return nil
}

func (s *sqlStore) CountSubject(ctx context.Context, subject string) (map[string]int64, error) {
	if err := s.requireNonRuntimeForSubjectRights("CountSubject"); err != nil {
		return nil, err
	}
	if err := s.unhandledVoiceTurnSubjects(ctx); err != nil {
		return nil, err
	}
	tx, err := s.beginSubjectSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // read-only snapshot
	if err := s.requireSubjectFileCustody(ctx, tx, subject, SubjectReference(subject)); err != nil {
		return nil, err
	}
	counts := map[string]int64{}
	for _, t := range s.heldTables() {
		n, err := s.countHeld(ctx, tx, t, subject)
		if err != nil {
			return nil, fmt.Errorf("count %s: %w", t.name, err)
		}
		confirmSubjectRightsEffect(ctx, SubjectRightsRead)
		counts[t.name] = n
	}
	return counts, nil
}

func (s *sqlStore) DeleteSubject(ctx context.Context, subject string) (SubjectDeleteResult, error) {
	result := SubjectDeleteResult{Rows: map[string]int64{}}
	if err := s.requireNonRuntimeForSubjectRights("DeleteSubject"); err != nil {
		return result, err
	}
	if err := s.unhandledVoiceTurnSubjects(ctx); err != nil {
		return result, err
	}
	ref := SubjectReference(subject)
	// 1. The fence commits first: every later insert of the subject's owner rows
	// or scopes is refused (triggers of migrations sqlite:036, postgres:040).
	if _, err := s.db.ExecContext(ctx, s.dialect.rebind(`INSERT INTO subject_erasure_fences (subject, subject_ref, created_at) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`), subject, ref, time.Now().Unix()); err != nil {
		return result, fmt.Errorf("fence subject: %w", err)
	}

	// 2. One transaction deletes the rows and records the paths they named.
	tx, err := s.beginErasureTx(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is harmless
	if err := s.requireSubjectFileCustody(ctx, tx, subject, ref); err != nil {
		return result, err
	}
	scopeIDs, err := s.subjectScopeIDsInTx(ctx, tx, subject)
	if err != nil {
		return result, err
	}
	// Each deleted row's file is recorded by the delete triggers (postgres:040,
	// sqlite:037 to 039) in this transaction, attributed to the account's reference;
	// the statements below only delete and count.
	for _, t := range subjectTables {
		if s.dialect == dialectPostgres && t.name == "voice_turn_receipts" {
			continue
		}
		q := `DELETE FROM ` + t.name + ` WHERE ` + t.where
		args := repeatArg(subject, countPlaceholders(t.where))
		res, err := tx.ExecContext(ctx, s.dialect.rebind(q), args...)
		if err != nil {
			return result, fmt.Errorf("delete %s: %w", t.name, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return result, err
		}
		result.Rows[t.name] += n
	}
	// Rows kept in a per-user storage scope, in the same transaction.
	for _, scopeID := range scopeIDs {
		n, err := s.deleteScopeInTx(ctx, tx, scopeID, func(scopeFileKind, string) {})
		if err != nil {
			return result, err
		}
		result.Rows["scoped_rows"] += int64(n)
	}
	// The scope rows carry the account id itself; drop them with their data.
	if len(scopeIDs) > 0 {
		res, err := tx.ExecContext(ctx, s.dialect.rebind(`DELETE FROM storage_scopes WHERE user_id = ?`), subject)
		if err != nil {
			return result, fmt.Errorf("delete storage scopes: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			result.Rows["storage_scopes"] += n
		}
	}
	// Recheck before commit. Even a newly captured file that the inventory
	// missed must roll back all deletes. The independent write fence stays.
	if err := s.requireSubjectFileCustody(ctx, tx, "", ref); err != nil {
		return SubjectDeleteResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	for _, n := range result.Rows {
		if n > 0 {
			confirmSubjectRightsEffect(ctx, SubjectRightsDeleted)
			break
		}
	}

	// 3. Files, from the marks (this attempt's and any earlier one's).
	resumed, err := s.ResumeErasure(ctx, ref)
	result.WakewordAudioPaths = resumed.WakewordAudioPaths
	return result, err
}

// deleteReturningInTx runs one DELETE ... RETURNING <path column> and returns
// the paths of exactly the rows it deleted (empty paths included as such).
func deleteReturningInTx(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	var out []string
	for rows.Next() {
		var p sql.NullString
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p.String)
	}
	return out, rows.Err()
}

// subjectScopeIDsInTx reads the subject's storage scope ids inside the
// erasure transaction (never through another connection, which SQLite would
// refuse against this transaction's snapshot).
func (s *sqlStore) subjectScopeIDsInTx(ctx context.Context, tx *sql.Tx, subject string) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, s.dialect.rebind(`SELECT id FROM storage_scopes WHERE user_id = ? ORDER BY id`), subject)
	if err != nil {
		return nil, fmt.Errorf("read subject scopes: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// The subject erasure protocol (store migrations postgres:040, sqlite:036 to 039):
//
//   - Postgres: every INSERT, UPDATE or DELETE statement on a SpeechKit table
//     first takes the shared write lock (a statement trigger, before any row of
//     the statement is locked) and must run under READ COMMITTED. The erasure
//     takes that lock exclusively as its first action: it waits for writers
//     already past it and holds no row lock while it waits; while it holds the
//     lock no other transaction holds a row lock on a SpeechKit table, so its
//     deletes never wait on a writer (no deadlock). Later writers wait, then
//     meet the fence with a fresh snapshot or a deleted parent.
//   - SQLite: one writer at a time; the erasure transaction's first statement
//     is a write, so it reads the latest commit and nothing interleaves.
//
// The erasure lock is bounded: a waiting exclusive request queues every new
// shared request behind it, so the erasure gives up after erasureLockTimeout
// (the request answers blocked and is retried) and its statements after
// erasureStatementTimeout, instead of stalling every writer behind a slow one.
const subjectWriteLockKey = "speechkit-subject-erasure"

const (
	erasureLockTimeout      = "2s"
	erasureStatementTimeout = "20s"
)

// beginErasureTx opens a transaction that holds the erasure lock (exclusive).
func (s *sqlStore) beginErasureTx(ctx context.Context) (*sql.Tx, error) {
	if s.dialect == dialectPostgres {
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `SELECT set_config('lock_timeout', $1, true), set_config('statement_timeout', $2, true)`, erasureLockTimeout, erasureStatementTimeout); err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("erasure lock bounds: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, subjectWriteLockKey); err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("erasure lock: %w", err)
		}
		return tx, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	// A write first: SQLite's write lock before any read.
	if _, err := tx.ExecContext(ctx, `UPDATE subject_erasure_fences SET created_at = created_at WHERE 0`); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("erasure lock: %w", err)
	}
	return tx, nil
}

// subjectRootTables are the tables whose rows name an account, with the column
// that names it; every one is fenced (migrations postgres:040, sqlite:036).
var subjectRootTables = map[string]string{
	"transcriptions":       "owner_user_id",
	"recording_sessions":   "owner_user_id",
	"voice_agent_sessions": "owner_user_id",
	"wakeword_activations": "owner_user_id",
	"voice_turn_receipts":  "owner_user_id",
	"storage_scopes":       "user_id",
}

func (s *sqlStore) pendingFiles(ctx context.Context, ref, kind string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, s.dialect.rebind(`SELECT path FROM subject_erasure_pending_files WHERE subject_ref = ? AND kind = ? ORDER BY path`), ref, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *sqlStore) clearPending(ctx context.Context, ref, kind, path string) error {
	_, err := s.db.ExecContext(ctx, s.dialect.rebind(`DELETE FROM subject_erasure_pending_files WHERE subject_ref = ? AND kind = ? AND path = ?`), ref, kind, path)
	return err
}

func (s *sqlStore) PendingErasure(ctx context.Context, subjectRef string) (bool, error) {
	if err := s.requireNonRuntimeForSubjectRights("PendingErasure"); err != nil {
		return false, err
	}
	var n int64
	if err := s.db.QueryRowContext(ctx, s.dialect.rebind(`SELECT COUNT(*) FROM subject_erasure_pending_files WHERE subject_ref = ?`), subjectRef).Scan(&n); err != nil {
		return false, err
	}
	confirmSubjectRightsEffect(ctx, SubjectRightsLookup)
	return n > 0, nil
}

// ResumeErasure removes the pending managed files of the reference; a mark is
// dropped only once its file is gone. A file that cannot be removed fails the
// erasure and keeps its mark, so the caller reports it and the next attempt
// tries again instead of claiming completion.
func (s *sqlStore) ResumeErasure(ctx context.Context, subjectRef string) (SubjectDeleteResult, error) {
	result := SubjectDeleteResult{Rows: map[string]int64{}}
	if err := s.requireNonRuntimeForSubjectRights("ResumeErasure"); err != nil {
		return result, err
	}
	if s.subjectFilesUnavailable {
		return result, s.requireSubjectFileCustody(ctx, s.db, "", subjectRef)
	}
	managed, err := s.pendingFiles(ctx, subjectRef, pendingManaged)
	if err != nil {
		return result, fmt.Errorf("read pending files: %w", err)
	}
	var failed, outside int
	for _, p := range managed {
		gone, err := s.removeRecordedFile(ctx, p)
		if errors.Is(err, safepath.ErrOutsideAllowed) {
			// Never cleared without proof: the record stays (see
			// ErrFileOutsideManagedDirs).
			outside++
			failed++
			continue
		}
		if err != nil || !gone {
			// Not positively gone: the mark stays and the erasure is incomplete.
			failed++
			continue
		}
		if err := s.clearPending(ctx, subjectRef, pendingManaged, p); err != nil {
			return result, fmt.Errorf("clear pending file: %w", err)
		}
	}
	result.WakewordAudioPaths, err = s.pendingFiles(ctx, subjectRef, pendingWakeword)
	if err != nil {
		return result, fmt.Errorf("read pending files: %w", err)
	}
	if outside > 0 {
		return result, fmt.Errorf("%w: %d of %d pending files", ErrFileOutsideManagedDirs, outside, failed)
	}
	if failed > 0 {
		return result, fmt.Errorf("store: %d managed files could not be removed", failed)
	}
	return result, nil
}

func (s *sqlStore) ClearPendingWakeword(ctx context.Context, subjectRef string, paths []string) error {
	if err := s.requireNonRuntimeForSubjectRights("ClearPendingWakeword"); err != nil {
		return err
	}
	if s.subjectFilesUnavailable {
		return ErrSubjectFilesUnavailable
	}
	for _, p := range paths {
		if err := s.clearPending(ctx, subjectRef, pendingWakeword, p); err != nil {
			return fmt.Errorf("clear pending file: %w", err)
		}
	}
	return nil
}

// removeRecordedFile removes one recorded managed file and reports whether it
// is positively gone (safepath.RemoveExact: the exact recorded name, below a
// managed directory, the parent resolved before an absence counts). Anything
// else is not gone: the caller keeps the mark.
func (s *sqlStore) removeRecordedFile(ctx context.Context, path string) (bool, error) {
	gone, unlinked, err := safepath.RemoveExact(path, s.managedRemovalRoots(path)...)
	if errors.Is(err, safepath.ErrResolvesOutside) || errors.Is(err, safepath.ErrOutsideAllowed) {
		slog.Warn("subject erase: recorded file outside the store directories; kept pending")
	}
	if unlinked {
		confirmSubjectRightsEffect(ctx, SubjectRightsFileDeleted)
	}
	return gone, err
}

// FinishErasure lifts the fences of the reference's subject, under the erasure
// lock, only when the erasure is complete: no file pending and no row of the
// subject left. The decision is the state, not who asks, so an overlapping
// request can never lift the fence of an erasure still in progress, and a
// fence whose erasure crashed is lifted by the next request that finds it done.
func (s *sqlStore) FinishErasure(ctx context.Context, subjectRef string) error {
	if err := s.requireNonRuntimeForSubjectRights("FinishErasure"); err != nil {
		return err
	}
	tx, err := s.beginErasureTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is harmless
	rows, err := tx.QueryContext(ctx, s.dialect.rebind(`SELECT subject FROM subject_erasure_fences WHERE subject_ref = ?`), subjectRef)
	if err != nil {
		return err
	}
	var subjects []string
	for rows.Next() {
		var subj string
		if err := rows.Scan(&subj); err != nil {
			_ = rows.Close()
			return err
		}
		subjects = append(subjects, subj)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if len(subjects) == 0 {
		return nil
	}
	var pending int64
	if err := tx.QueryRowContext(ctx, s.dialect.rebind(`SELECT COUNT(*) FROM subject_erasure_pending_files WHERE subject_ref = ?`), subjectRef).Scan(&pending); err != nil {
		return err
	}
	if pending > 0 {
		return errors.New("store: erasure files still pending")
	}
	for _, subj := range subjects {
		for table, column := range subjectRootTables {
			if s.dialect == dialectPostgres && table == "voice_turn_receipts" {
				continue // erased by its own participant under row-level security
			}
			var held bool
			if err := tx.QueryRowContext(ctx, s.dialect.rebind(`SELECT EXISTS (SELECT 1 FROM `+table+` WHERE `+column+` = ?)`), subj).Scan(&held); err != nil {
				return err
			}
			if held {
				return fmt.Errorf("store: erasure incomplete: %s still holds the subject", table)
			}
		}
		if _, err := tx.ExecContext(ctx, s.dialect.rebind(`DELETE FROM subject_erasure_fences WHERE subject = ?`), subj); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type migrationRuntimeRoleKey struct{}

// withMigrationRuntimeRole carries the runtime role a migration run grants to
// (the same name grantPostgresRuntimeRole uses: the operator's configured role,
// "" for a single-role installation) to the steps that need it.
func withMigrationRuntimeRole(ctx context.Context, role string) context.Context {
	return context.WithValue(ctx, migrationRuntimeRoleKey{}, role)
}

func migrationRuntimeRole(ctx context.Context) string {
	role, _ := ctx.Value(migrationRuntimeRoleKey{}).(string)
	return role
}

// subjectErasureProtocolStep installs the subject erasure protocol (migration
// 040) inside the ledger transaction: bounded by its own lock and statement
// timeouts, and on any failure nothing of it is left (no operation row), so
// the next boot or publication simply retries it. The functions are SECURITY
// DEFINER with search_path pg_catalog, pg_temp and reference every table
// qualified with the migration schema, so neither a pg_temp table nor the
// caller's search_path can stand in for a real table. Then exactly one role,
// the configured runtime role of this migration run, gets what the server
// needs on the erasure's own tables; every other grant on them is revoked,
// so no other role can drop records or lift fences.
// schemaQualifiedStep executes statement with __SCHEMA__ replaced by the
// quoted migration schema.
func schemaQualifiedStep(statement string) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		var schema string
		if err := tx.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, strings.ReplaceAll(statement, "__SCHEMA__", `"`+strings.ReplaceAll(schema, `"`, `""`)+`"`))
		return err
	}
}

func subjectErasureProtocolStep(statement string) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		var schema, owner string
		if err := tx.QueryRowContext(ctx, `SELECT current_schema(), current_user`).Scan(&schema, &owner); err != nil {
			return err
		}
		quote := func(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
		if _, err := tx.ExecContext(ctx, strings.ReplaceAll(statement, "__SCHEMA__", quote(schema))); err != nil {
			return err
		}
		role := migrationRuntimeRole(ctx)
		if role != "" && !runtimeRolePattern.MatchString(role) {
			return fmt.Errorf("store: runtime role %q is not a plain lower-case role name", role)
		}
		if role != "" && role != owner {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = $1)`, role).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("store: configured runtime role %q does not exist; create it (LOGIN NOSUPERUSER NOBYPASSRLS, owning nothing) first", role)
			}
		}
		for _, table := range []string{"subject_erasure_pending_files", "subject_erasure_fences"} {
			// Every grantee but the owner, PUBLIC included, by role name.
			rows, err := tx.QueryContext(ctx, `SELECT DISTINCT COALESCE(r.rolname, 'PUBLIC') FROM pg_catalog.pg_class c
				CROSS JOIN LATERAL aclexplode(c.relacl) a LEFT JOIN pg_catalog.pg_roles r ON r.oid = a.grantee
				WHERE c.oid = to_regclass(format('%I.%I', $1::text, $2::text)) AND a.grantee <> c.relowner`, schema, table)
			if err != nil {
				return err
			}
			var grantees []string
			for rows.Next() {
				var g string
				if err := rows.Scan(&g); err != nil {
					_ = rows.Close()
					return err
				}
				grantees = append(grantees, g)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			_ = rows.Close()
			for _, g := range grantees {
				target := quote(g)
				if g == "PUBLIC" {
					target = "PUBLIC"
				}
				if _, err := tx.ExecContext(ctx, `REVOKE ALL ON TABLE `+quote(schema)+`.`+quote(table)+` FROM `+target); err != nil { // #nosec G202 -- quoted identifiers read from the catalog.
					return err
				}
			}
		}
		if role == "" || role == owner {
			return nil
		}
		for _, stmt := range []string{
			`GRANT SELECT, DELETE ON TABLE ` + quote(schema) + `.subject_erasure_pending_files TO ` + quote(role),
			`GRANT SELECT, INSERT, DELETE ON TABLE ` + quote(schema) + `.subject_erasure_fences TO ` + quote(role),
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil { // #nosec G202 -- quoted identifiers; the role matches a strict pattern.
				return err
			}
		}
		return nil
	}
}
