package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/app/internal/runtimepath"
	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
	_ "modernc.org/sqlite" // register modernc sqlite as database/sql driver
)

//go:embed migrations/sqlite/001_init.sql
var sqliteMigration001 string

//go:embed migrations/sqlite/005_user_dictionary.sql
var sqliteMigration005 string

//go:embed migrations/sqlite/006_voice_agent_sessions.sql
var sqliteMigration006 string

//go:embed migrations/sqlite/007_personas.sql
var sqliteMigration007 string

//go:embed migrations/sqlite/010_voice_agent_normalized.sql
var sqliteMigration010 string

//go:embed migrations/sqlite/011_audio_assets.sql
var sqliteMigration011 string

//go:embed migrations/sqlite/012_indexes.sql
var sqliteMigration012 string

//go:embed migrations/sqlite/013_storage_scopes.sql
var sqliteMigration013 string

//go:embed migrations/sqlite/014_storage_v3_model.sql
var sqliteMigration014 string

//go:embed migrations/sqlite/015_wakeword_activations.sql
var sqliteMigration015 string

//go:embed migrations/sqlite/017_customization.sql
var sqliteMigration017 string

//go:embed migrations/sqlite/018_recording_sessions.sql
var sqliteMigration018 string

//go:embed migrations/sqlite/021_recording_session_notes.sql
var sqliteMigration021 string

//go:embed migrations/sqlite/022_recording_session_enhancements.sql
var sqliteMigration022 string

//go:embed migrations/sqlite/024_customization_word_identity.sql
var sqliteMigration024 string

//go:embed migrations/sqlite/026_meeting_summary_batches.sql
var sqliteMigration026 string

//go:embed migrations/sqlite/027_recording_session_snapshots.sql
var sqliteMigration027 string

//go:embed migrations/sqlite/028_transcription_pinned.sql
var sqliteMigration028 string

//go:embed migrations/sqlite/029_recording_session_imports.sql
var sqliteMigration029 string

//go:embed migrations/sqlite/031_recording_session_exports.sql
var sqliteMigration031 string

//go:embed migrations/sqlite/032_notebooks.sql
var sqliteMigration032 string

//go:embed migrations/sqlite/035_subject_erasure_pending_files.sql
var sqliteMigration035 string

//go:embed migrations/sqlite/036_subject_erasure_fences.sql
var sqliteMigration036 string

//go:embed migrations/sqlite/037_subject_erasure_protocol.sql
var sqliteMigration037 string

//go:embed migrations/sqlite/038_subject_erasure_file_handles.sql
var sqliteMigration038 string

//go:embed migrations/sqlite/039_subject_erasure_scoped_handles.sql
var sqliteMigration039 string

// SQLiteStore implements Store using a local SQLite database via
// modernc.org/sqlite (pure Go, no CGo required). All query logic lives in the
// embedded *sqlStore; this type only owns connection setup and migrations.
type SQLiteStore struct {
	*sqlStore
}

// Compile-time interface check.
var _ Store = (*SQLiteStore)(nil)

// NewSQLiteStore opens or creates a SQLite feedback database.
func NewSQLiteStore(cfg StoreConfig) (*SQLiteStore, error) {
	dbPath := cfg.SQLitePath
	if dbPath == "" {
		contentDir, err := runtimepath.ContentDir()
		if err != nil {
			return nil, err
		}
		dbPath = filepath.Join(contentDir, "feedback.db")
	}

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	restrictSQLiteDirectory(filepath.Dir(dbPath))
	restrictSQLiteFile(dbPath, true)

	db, err := sqlOpenAndMigrateSQLite(dbPath)
	if err != nil {
		return nil, err
	}
	restrictSQLiteFile(dbPath, false)
	restrictSQLiteFile(dbPath+"-wal", false)
	restrictSQLiteFile(dbPath+"-shm", false)

	store := &SQLiteStore{sqlStore: &sqlStore{
		db:                      db,
		dialect:                 dialectSQLite,
		subjectFilesUnavailable: cloudRunSubjectFilesUnavailable(),
		audioDir:                filepath.Join(filepath.Dir(dbPath), "audio"),
		snapshotDir:             filepath.Join(filepath.Dir(dbPath), "snapshots"),
		maxStorageMB:            cfg.MaxAudioStorageMB,
		saveAudio:               cfg.SaveAudio,
		audioRetentionDays:      cfg.AudioRetentionDays,
		meetingRetentionDays:    cfg.MeetingRetentionDays,
		transcriptRetentionDays: cfg.TranscriptRetentionDays,
		transcriptionModelHints: normalizeTranscriptionModelHints(cfg.TranscriptionModelHints),
		defaultScope:            speechstorage.NormalizeScope(cfg.DefaultScope),
		scopePolicy:             normalizedScopePolicy(cfg.ScopePolicy),
		retentionScope:          normalizeStoreRetentionScope(cfg.RetentionScope),
		retentionTTLDays:        max(cfg.RetentionTTLDays, 0),
		onRetentionSweep:        cfg.OnRetentionSweep,
		// SQLite keeps its audio next to the database file, and with the
		// default path that is ContentDir/audio, the same folder the Postgres
		// backend uses. A file the other backend's database references is
		// an orphan only from this store's point of view, so the sweep runs
		// only for SQLite and only while no Postgres DSN is configured. The
		// Postgres backend never sweeps a shared folder: its database may be
		// shared with other machines whose rows it cannot tell apart from
		// orphans here. An install-scoped store sweeps only its own folder
		// (applyInstallScope).
		sweepOrphanAudio: strings.TrimSpace(cfg.PostgresDSN) == "",
	}}
	if err := store.applyInstallScope(cfg); err != nil {
		_ = db.Close()
		return nil, err
	}
	store.startMaintenance()
	return store, nil
}

func sqlOpenAndMigrateSQLite(dbPath string) (*sql.DB, error) {
	// foreign_keys belongs in the DSN, not in a PRAGMA statement. SQLite scopes
	// the setting to a connection and database/sql keeps a pool, so a PRAGMA
	// executed once reached whichever connection served it and every later
	// connection ran with SQLite's default of OFF. Deleting a recording session
	// over such a connection left its segments, notes, write-ups, digests and
	// snapshot rows behind instead of cascading — including after a subject
	// erasure request.
	//
	// secure_delete overwrites the content of deleted rows instead of leaving
	// it in free pages, so a deleted meeting or an erasure does not stay
	// readable in feedback.db until SQLite happens to reuse the page.
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=secure_delete(1)&_pragma=journal_size_limit(4194304)")
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	if err := verifySQLiteForeignKeys(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := verifySQLiteJournalSizeLimit(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := runSQLiteMigrations(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// verifySQLiteForeignKeys fails startup when the driver did not apply the DSN
// pragma. Cascading deletes are how meeting children and subject erasure stay
// complete, so a silent downgrade to SQLite's OFF default must not be shipped.
func verifySQLiteForeignKeys(ctx context.Context, db *sql.DB) error {
	var enabled int
	if err := db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&enabled); err != nil {
		return fmt.Errorf("read sqlite foreign_keys pragma: %w", err)
	}
	if enabled != 1 {
		return fmt.Errorf("sqlite foreign_keys = %d, want 1", enabled)
	}
	return nil
}

// Compact rewrites the database without its free pages and truncates the
// write-ahead log. Deleted rows otherwise survive in both until SQLite
// reuses the space, which can be never for a WAL that is not checkpointed.
// It is run after a privacy erasure; it takes an exclusive lock for as long
// as the rewrite lasts, so it is not part of routine maintenance.
func (s *SQLiteStore) Compact(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
		return fmt.Errorf("sqlite vacuum: %w", err)
	}
	return walCheckpointTruncate(ctx, s.db)
}

// sqliteJournalSizeLimit is 4 MiB. Without it a checkpoint that cannot
// truncate leaves the WAL free to grow without a bound.
const sqliteJournalSizeLimit = 4194304

// ErrCheckpointIncomplete is returned when wal_checkpoint(TRUNCATE) reports
// the log still busy after repeated attempts. An erasure must not report
// the database compacted in that case: deleted pages can still sit in the WAL.
var ErrCheckpointIncomplete = errors.New("sqlite: wal checkpoint incomplete, the log is still in use")

func verifySQLiteJournalSizeLimit(ctx context.Context, db *sql.DB) error {
	var limit int64
	if err := db.QueryRowContext(ctx, `PRAGMA journal_size_limit`).Scan(&limit); err != nil {
		return fmt.Errorf("read sqlite journal_size_limit pragma: %w", err)
	}
	if limit != sqliteJournalSizeLimit {
		return fmt.Errorf("sqlite journal_size_limit = %d, want %d", limit, sqliteJournalSizeLimit)
	}
	return nil
}

// walCheckpointTruncate reads the busy, log and checkpointed columns of
// wal_checkpoint(TRUNCATE). ExecContext drops those columns, so a busy
// result used to look like success. A busy log is retried; it stays an
// error when another connection still holds it.
func walCheckpointTruncate(ctx context.Context, db *sql.DB) error {
	const attempts = 5
	for attempt := 1; ; attempt++ {
		var busy, logFrames, checkpointed int
		err := db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed)
		if err != nil {
			return fmt.Errorf("sqlite wal checkpoint: %w", err)
		}
		if busy == 0 {
			return nil
		}
		if attempt >= attempts {
			return fmt.Errorf("%w (log=%d checkpointed=%d)", ErrCheckpointIncomplete, logFrames, checkpointed)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// restrictSQLiteDirectory tightens an existing database directory to owner
// only. MkdirAll does not change a directory that already exists, and a
// shared umask may have created it world-readable. Windows keeps the
// profile ACL; mode bits are not the access check there.
func restrictSQLiteDirectory(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return
	}
	if info.Mode().Perm()&0o077 == 0 {
		return
	}
	if err := os.Chmod(dir, 0o700); err != nil { // #nosec G302 -- directory requires owner execute bit (0700) for traversal
		slog.Warn("store: sqlite directory mode", "err", err)
	}
}

// restrictSQLiteFile creates a database file at 0600 when create is set, or
// sets an existing file to exactly 0600. Masking with 0700 would leave an
// owner execute bit on a file that was 0755 or 0700. OpenFile's mode is
// still masked by the umask, so a successful create is chmod'd again.
// Windows is left to the profile ACL.
func restrictSQLiteFile(path string, create bool) {
	if runtime.GOOS == "windows" {
		return
	}
	if create {
		root, err := os.OpenRoot(filepath.Dir(path))
		if err != nil {
			slog.Warn("store: sqlite file create", "err", err)
			return
		}
		defer root.Close() //nolint:errcheck // best-effort cleanup of directory handle
		file, err := root.OpenFile(filepath.Base(path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_ = file.Chmod(0o600)
			_ = file.Close()
			return
		}
		if !errors.Is(err, fs.ErrExist) {
			slog.Warn("store: sqlite file create", "err", err)
			return
		}
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	// 0700 still has the owner execute bit. The file must be exactly 0600.
	if info.Mode().Perm() == 0o600 {
		return
	}
	if err := os.Chmod(path, 0o600); err != nil {
		slog.Warn("store: sqlite file mode", "path", path, "err", err)
	}
}
