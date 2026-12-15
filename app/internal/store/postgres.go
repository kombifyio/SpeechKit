package store

import (
	"context"
	_ "embed"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/kombifyio/SpeechKit/app/internal/runtimepath"
	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
)

//go:embed migrations/postgres/001_init.sql
var postgresMigration001 string

//go:embed migrations/postgres/002_voice_agent_sessions.sql
var postgresMigration002 string

//go:embed migrations/postgres/003_personas.sql
var postgresMigration003 string

//go:embed migrations/postgres/004_word_counts.sql
var postgresMigration004 string

//go:embed migrations/postgres/005_voice_agent_normalized.sql
var postgresMigration005 string

//go:embed migrations/postgres/006_audio_assets.sql
var postgresMigration006 string

//go:embed migrations/postgres/007_indexes.sql
var postgresMigration007 string

//go:embed migrations/postgres/008_storage_scopes.sql
var postgresMigration008 string

//go:embed migrations/postgres/009_storage_v3_model.sql
var postgresMigration009 string

//go:embed migrations/postgres/010_wakeword_activations.sql
var postgresMigration010 string

//go:embed migrations/postgres/011_storage_scope_sequence.sql
var postgresMigration011 string

//go:embed migrations/postgres/012_transcription_speakers.sql
var postgresMigration012 string

//go:embed migrations/postgres/013_customization.sql
var postgresMigration013 string

//go:embed migrations/postgres/014_recording_sessions.sql
var postgresMigration014 string

//go:embed migrations/postgres/015_recording_session_state.sql
var postgresMigration015 string

//go:embed migrations/postgres/016_recording_session_channels.sql
var postgresMigration016 string

//go:embed migrations/postgres/017_recording_session_notes.sql
var postgresMigration017 string

//go:embed migrations/postgres/018_recording_session_enhancements.sql
var postgresMigration018 string

//go:embed migrations/postgres/019_meeting_retention.sql
var postgresMigration019 string

//go:embed migrations/postgres/020_customization_word_identity.sql
var postgresMigration020 string

//go:embed migrations/postgres/021_meeting_enhancement_jobs.sql
var postgresMigration021 string

//go:embed migrations/postgres/022_meeting_summary_batches.sql
var postgresMigration022 string

//go:embed migrations/postgres/023_recording_session_snapshots.sql
var postgresMigration023 string

//go:embed migrations/postgres/024_transcription_pinned.sql
var postgresMigration024 string

//go:embed migrations/postgres/025_recording_session_imports.sql
var postgresMigration025 string

//go:embed migrations/postgres/027_recording_session_exports.sql
var postgresMigration027 string

//go:embed migrations/postgres/028_notebooks.sql
var postgresMigration028 string

//go:embed migrations/postgres/029_notebook_site.sql
var postgresMigration029 string

//go:embed migrations/postgres/030_voice_execution_journal.sql
var postgresMigration030 string

//go:embed migrations/postgres/031_voice_turn_receipts.sql
var postgresMigration031 string

//go:embed migrations/postgres/032_subject_erasure_pending_files.sql
var postgresMigration032 string

//go:embed migrations/postgres/034_subject_erasure_fences.sql
var postgresMigration034 string

//go:embed migrations/postgres/036_subject_erasure_owner_indexes.sql
var postgresMigration036 string

//go:embed migrations/postgres/040_subject_erasure_clean_handles.sql
var postgresMigration040 string

//go:embed migrations/postgres/041_voice_journal_subject_erasure.sql
var postgresMigration041 string

//go:embed migrations/postgres/042_edge_nonces.sql
var postgresMigration042 string

// PostgresStore implements Store using PostgreSQL for metadata and the local
// filesystem for optional raw WAV persistence. All query logic lives in the
// embedded *sqlStore; this type only owns connection setup and migrations.
type PostgresStore struct {
	*sqlStore
}

var _ Store = (*PostgresStore)(nil)

// NewPostgresStore creates a PostgreSQL-backed store.
func NewPostgresStore(cfg StoreConfig) (*PostgresStore, error) {
	if strings.TrimSpace(cfg.PostgresDSN) == "" {
		return nil, fmt.Errorf("postgres backend requires a DSN (set store.postgres_dsn in config.toml)")
	}

	db, err := openPostgres(cfg.PostgresDSN, cfg.PostgresDialCheck)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	// Bounded pool on the shared production Postgres: the connection
	// budget (workspace infra/clickhouse/pg-connection-budget.json,
	// platform-ni3mmj) allows speechkit_app 40 connections, i.e. this
	// cap of 20 for the serving process plus one overlapping replacement
	// during a deploy. database/sql otherwise defaults to unbounded.
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(2)
	if err := db.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	if cfg.PostgresRuntimeRole {
		// The serving role never runs DDL and must not be able to escape
		// row-level security; both are checked before anything is served.
		if err := verifyPostgresSchema(context.Background(), db); err != nil {
			_ = db.Close()
			return nil, err
		}
		if err := assertPostgresRuntimeRole(context.Background(), db); err != nil {
			_ = db.Close()
			return nil, err
		}
	} else if err := runPostgresMigrations(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, err
	}

	contentDir, err := runtimepath.ContentDir()
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	store := &PostgresStore{sqlStore: &sqlStore{
		db:                          db,
		voiceTurnCustodyProof:       cfg.VoiceTurnCustodyProof,
		voiceTurnAdmission:          cfg.VoiceTurnAdmission,
		voiceTurnAdmissionPublicKey: cfg.VoiceTurnAdmissionPublicKey,
		voiceTurnEnvironment:        cfg.VoiceTurnEnvironment,
		voiceTurnIssuer:             cfg.VoiceTurnIssuer,
		voiceTurnAudience:           cfg.VoiceTurnAudience,
		voiceTurnParticipant:        cfg.VoiceTurnParticipant,
		voiceTurnRoute:              cfg.VoiceTurnRoute,
		voiceTurnSubjectReference:   cfg.VoiceTurnSubjectReference,
		dialect:                     dialectPostgres,
		audioDir:                    filepath.Join(contentDir, "audio"),
		snapshotDir:                 filepath.Join(contentDir, "snapshots"),
		maxStorageMB:                cfg.MaxAudioStorageMB,
		saveAudio:                   cfg.SaveAudio,
		audioRetentionDays:          cfg.AudioRetentionDays,
		meetingRetentionDays:        cfg.MeetingRetentionDays,
		transcriptRetentionDays:     cfg.TranscriptRetentionDays,
		transcriptionModelHints:     normalizeTranscriptionModelHints(cfg.TranscriptionModelHints),
		defaultScope:                speechstorage.NormalizeScope(cfg.DefaultScope),
		scopePolicy:                 normalizedScopePolicy(cfg.ScopePolicy),
		retentionScope:              normalizeStoreRetentionScope(cfg.RetentionScope),
		retentionTTLDays:            max(cfg.RetentionTTLDays, 0),
		onRetentionSweep:            cfg.OnRetentionSweep,
	}}
	if err := store.applyInstallScope(cfg); err != nil {
		_ = db.Close()
		return nil, err
	}
	store.startMaintenance()
	return store, nil
}
