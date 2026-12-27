package store

import (
	"fmt"
	"net"

	framework "github.com/kombifyio/SpeechKit/pkg/speechkit"
	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
)

// StoreConfig holds configuration for store backend selection.
type StoreConfig struct {
	Backend    string `toml:"backend"` // "sqlite" | "postgres" | registered name
	SQLitePath string `toml:"sqlite_path"`
	// ContentDir pins the managed audio and snapshot root (<ContentDir>/audio
	// and <ContentDir>/snapshots) when non-empty. Hosted serving processes,
	// `retention-sweep`, and `subject-rights` pass the same data root so DB
	// deletions and file cleanups always operate on the exact same directory.
	ContentDir                  string              `toml:"-"`
	PostgresDSN                 string              `toml:"postgres_dsn"`
	VoiceTurnCustodyProof       string              `toml:"-"`
	VoiceTurnAdmission          string              `toml:"-"`
	VoiceTurnAdmissionPublicKey string              `toml:"-"`
	VoiceTurnEnvironment        string              `toml:"-"`
	VoiceTurnIssuer             string              `toml:"-"`
	VoiceTurnAudience           string              `toml:"-"`
	VoiceTurnParticipant        string              `toml:"-"`
	VoiceTurnRoute              string              `toml:"-"`
	VoiceTurnSubjectReference   func(string) string `toml:"-"`
	// PostgresRuntimeRole is the runtime-role mode of the Postgres backend:
	// the server connects as a runtime role, never migrates, refuses a schema
	// below its floor (PostgresSchemaFloor) and refuses to start unless the role cannot escape row-level
	// security (assertPostgresRuntimeRole). Off, a self-hosted server migrates
	// its own database at start.
	PostgresRuntimeRole bool `toml:"postgres_runtime_role"`
	// PostgresEnforceDBContext, when true on a PostgresRuntimeRole store,
	// fails closed with ErrMissingDBContext on any transaction lacking a signed
	// database context token and disables in-process cross-tenant retention
	// and subject-rights operations on the runtime store. Default false during
	// Phase 1/2 expand rollout so absent tokens remain observable while every
	// present token is strictly verified and fails closed on invalid or
	// mismatched claims.
	PostgresEnforceDBContext bool `toml:"postgres_enforce_db_context"`
	// PostgresSystemRole opens a Postgres store as a separate, registered
	// cross-tenant system role (for out-of-band retention sweeps and data
	// subject erasure jobs). It is never read from serving TOML configuration
	// and never combined with PostgresRuntimeRole.
	PostgresSystemRole bool `toml:"-"`
	SaveAudio          bool `toml:"save_audio"`
	AudioRetentionDays int  `toml:"audio_retention_days"`
	// MeetingRetentionDays discards finished meetings older than this. Zero
	// keeps them forever, which is the default: a meeting is work, not a
	// by-product, so nothing is thrown away unless the user asks for it.
	MeetingRetentionDays int `toml:"meeting_retention_days"`
	// TranscriptRetentionDays discards dictation and Assist transcripts,
	// Voice Agent conversations and dictation recording sessions older than
	// this, with their audio. Zero keeps them forever. Pinned transcripts and
	// pinned sessions are kept either way.
	TranscriptRetentionDays int `toml:"transcript_retention_days"`
	MaxAudioStorageMB       int `toml:"max_audio_storage_mb"`
	TranscriptionModelHints map[string]string
	DefaultScope            speechstorage.Scope
	ScopePolicy             speechstorage.ScopePolicy
	// InstallScoped declares a database shared with other installs, such as
	// several desktops pointed at one team Postgres. DefaultScope must then
	// name this install. Retention and the orphan sweeps touch that scope
	// and the legacy shared rows of install:local, and audio and snapshot
	// files go to a folder of this install's own, so another install's files
	// are never mistaken for orphans. Reads, export and erasure of the
	// default scope also reach the legacy rows. New rows go to DefaultScope.
	InstallScoped bool
	// RetentionScope is the [privacy] retention scope. Under ephemeral the
	// store writes no audio and sweeps a session's raw material once its work
	// is over (see retention_sweep.go). Empty means retain.
	RetentionScope framework.RetentionScope `toml:"-"`
	// RetentionTTLDays is the [privacy] retention TTL: a hard upper bound by
	// age that pinning does not lift. Zero means no TTL.
	RetentionTTLDays int `toml:"-"`
	// OnRetentionSweep receives the counts of every sweep the retention scope
	// or the TTL performs, for the audit log. Optional; it may run on a
	// background goroutine and during store construction.
	OnRetentionSweep func(RetentionSweep) `toml:"-"`
	// PostgresDialCheck, when set, vets every address a Postgres host resolves
	// to on each connection attempt (pgx resolves again per connection), so a
	// DNS answer that changed after the privacy-scope check cannot move the
	// history database to another network.
	PostgresDialCheck func(net.IP) error `toml:"-"`
}

// BackendFactory creates a Store from config.
type BackendFactory func(cfg StoreConfig) (Store, error)

var registeredBackends = map[string]BackendFactory{}

// RegisterBackend allows external modules (e.g. kombify) to register custom backends.
// Called from init() in private modules -- SpeechKit itself never knows about kombify.
func RegisterBackend(name string, factory BackendFactory) {
	registeredBackends[name] = factory
}

// New creates a Store backend based on the config.
func New(cfg StoreConfig) (Store, error) {
	if cfg.Backend == "" {
		cfg.Backend = "sqlite"
	}

	switch cfg.Backend {
	case "sqlite":
		return NewSQLiteStore(cfg)
	case "postgres":
		return NewPostgresStore(cfg)
	default:
		if factory, ok := registeredBackends[cfg.Backend]; ok {
			return factory(cfg)
		}
		available := []string{"sqlite", "postgres"}
		for name := range registeredBackends {
			available = append(available, name)
		}
		return nil, fmt.Errorf("unknown store backend %q (available: %v)", cfg.Backend, available)
	}
}
