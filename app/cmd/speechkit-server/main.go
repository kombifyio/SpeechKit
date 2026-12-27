//go:build linux

// Package main is the canonical kombify SpeechKit Linux container
// server. It exposes all three modes (Dictation, Assist, Voice Agent)
// over HTTP / WebSocket.
//
// This binary is intentionally Linux-only — the Windows desktop app
// lives under `app/cmd/speechkit` and shares the same internal packages.
// The build tag above ensures `go build ./...` on Windows skips this
// file and does not break the Wails desktop build.
//
// Usage:
//
//	speechkit-server --config /etc/speechkit/config.toml [--modes dictation,assist,voiceagent]
//	speechkit-server --discovery-only --config /etc/speechkit/config.toml
//	speechkit-server cloud-link start|status|unlink [--config path] [--json]
//	speechkit-server migrate [-runtime-role speechkit_app] [-system-role speechkit_system]
//	speechkit-server retention-sweep [--config path] [--data-root path]
//	speechkit-server pairing list|approve <code>|deny <code>|revoke <id>
//
// `--discovery-only` binds nothing but mDNS and announces the server that
// listens elsewhere (a host network sidecar of a bridge network container).
// `cloud-link` links this server to an account through the device
// authorization grant ([server.cloud_link]).
//
// `migrate` is the Postgres migration step. It reads the migration
// role's DSN from SPEECHKIT_MIGRATION_POSTGRES_DSN only, never from the
// serving configuration, applies the schema chain, grants the runtime
// role its row privileges, and (when -system-role is set) grants the
// dedicated system role its cross-tenant maintenance/erasure privileges.
// A runtime-role server (store.postgres_runtime_role) never migrates itself.
//
// `retention-sweep` runs one cross-tenant retention and maintenance pass
// using the dedicated system role DSN from SPEECHKIT_SYSTEM_POSTGRES_DSN
// only (never the serving runtime role).
//
// See docs/server/README.md for the full operator guide.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/kombifyio/SpeechKit/app/internal/config"
	"github.com/kombifyio/SpeechKit/app/internal/imageversion"
	"github.com/kombifyio/SpeechKit/app/internal/productid"
	"github.com/kombifyio/SpeechKit/app/internal/server/cli"
	"github.com/kombifyio/SpeechKit/app/internal/store"
	framework "github.com/kombifyio/SpeechKit/pkg/speechkit"
)

// version is overridden at build time via `-ldflags="-X main.version=..."`.
var version = "dev"

// sourceSHA is the exact source commit of the build, set via
// `-ldflags="-X main.sourceSHA=..."`; empty for local builds.
var sourceSHA = ""

// operatorCommands are further operator subcommands, keyed by name, that a
// distribution registers from its own source files (an init function next to
// this file). The open-source server registers none.
var operatorCommands = map[string]func(args []string) error{}

// A distribution may install a reporter for the server process only. The
// standalone build and operator subcommands keep the default logger.
var startErrorReports func(*config.Config, string) func()

func main() {
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		if err := migrate(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "speechkit-server migrate:", err)
			os.Exit(1)
		}
		return
	}
	// The server and its off-serving commands (`retention-sweep`,
	// `pairing`, `cloud-link`, plus any registered operator commands) share
	// the reference client's product identity so runtimepath.ContentDir()
	// resolves the exact same managed audio and snapshot directories across
	// every process.
	if err := productid.Register(productid.Reference); err != nil {
		fmt.Fprintln(os.Stderr, "speechkit-server:", err)
		os.Exit(1)
	}
	if len(os.Args) > 1 && os.Args[1] == "retention-sweep" {
		if err := retentionSweep(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "speechkit-server retention-sweep:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 {
		if run, ok := operatorCommands[os.Args[1]]; ok {
			if err := run(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "speechkit-server %s: %v\n", os.Args[1], err)
				os.Exit(1)
			}
			return
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "pairing" {
		os.Exit(runPairing(os.Args[2:]))
	}
	opts := cli.Options{
		Banner:            "speechkit-server",
		Version:           imageversion.Resolve(version),
		SourceRevision:    sourceSHA,
		StartErrorReports: startErrorReports,
		// Empty default → Run() leaves cfg.Server.Modes as it came
		// from config.toml, which itself defaults to nil = all three
		// modes enabled. This is the "kitchen sink" deploy.
		DefaultModes: nil,
	}
	if len(os.Args) > 1 && os.Args[1] == "cloud-link" {
		os.Exit(cli.RunCloudLink(os.Args[2:], opts))
	}
	cli.Run(opts)
}

func migrate(args []string) error {
	flags := flag.NewFlagSet("migrate", flag.ContinueOnError)
	runtimeRole := flags.String("runtime-role", "", "runtime login role to grant row privileges (empty: no grants)")
	systemRole := flags.String("system-role", "", "dedicated system login role for cross-tenant retention and erasure (empty: no grants)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return store.MigratePostgresWithRoles(ctx, os.Getenv("SPEECHKIT_MIGRATION_POSTGRES_DSN"), *runtimeRole, *systemRole)
}

func retentionSweep(args []string) error {
	flags := flag.NewFlagSet("retention-sweep", flag.ContinueOnError)
	configPath := flags.String("config", "", "optional config.toml path providing retention windows, data_root, and save_audio settings")
	dataRoot := flags.String("data-root", "", "optional managed audio/snapshot content root override (defaults to [store].data_root, SPEECHKIT_DATA_ROOT, or runtimepath.ContentDir)")
	retentionScope := flags.String("retention-scope", "", "retention scope override (retain or ephemeral)")
	retentionTTLDays := flags.Int("retention-ttl-days", 0, "hard retention TTL override in days (0 disables)")
	transcriptDays := flags.Int("transcript-retention-days", 0, "transcript retention window override in days (0 disables)")
	meetingDays := flags.Int("meeting-retention-days", 0, "meeting retention window override in days (0 disables)")
	audioDays := flags.Int("audio-retention-days", 0, "audio retention window override in days (0 disables)")
	maxStorageMB := flags.Int("max-storage-mb", 0, "maximum audio storage size override in MB (0 disables)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	if err := store.CheckSystemPostgresEnvironment(); err != nil {
		return err
	}
	dsn := strings.TrimSpace(os.Getenv("SPEECHKIT_SYSTEM_POSTGRES_DSN"))
	if dsn == "" {
		return fmt.Errorf("SPEECHKIT_SYSTEM_POSTGRES_DSN is not set")
	}
	storeCfg := store.StoreConfig{
		Backend:            "postgres",
		PostgresDSN:        dsn,
		PostgresSystemRole: true,
		ContentDir:         strings.TrimSpace(os.Getenv("SPEECHKIT_DATA_ROOT")),
	}
	if strings.TrimSpace(*configPath) != "" {
		cfg, err := config.Load(*configPath)
		if err != nil {
			return fmt.Errorf("load config %s: %w", *configPath, err)
		}
		if root := strings.TrimSpace(cfg.Store.DataRoot); root != "" && storeCfg.ContentDir == "" {
			storeCfg.ContentDir = root
		}
		storeCfg.SaveAudio = cfg.Store.SaveAudio
		storeCfg.RetentionScope = cfg.RetentionScope()
		storeCfg.RetentionTTLDays = cfg.Privacy.RetentionTTLDays
		storeCfg.TranscriptRetentionDays = cfg.Store.TranscriptRetentionDays
		storeCfg.MeetingRetentionDays = cfg.Store.MeetingRetentionDays
		storeCfg.AudioRetentionDays = cfg.Store.AudioRetentionDays
		storeCfg.MaxAudioStorageMB = cfg.Store.MaxAudioStorageMB
	}
	explicit := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	if explicit["data-root"] {
		storeCfg.ContentDir = strings.TrimSpace(*dataRoot)
	}
	if explicit["retention-scope"] {
		storeCfg.RetentionScope = framework.NormalizeRetentionScope(*retentionScope)
	}
	if explicit["retention-ttl-days"] {
		storeCfg.RetentionTTLDays = *retentionTTLDays
	}
	if explicit["transcript-retention-days"] {
		storeCfg.TranscriptRetentionDays = *transcriptDays
	}
	if explicit["meeting-retention-days"] {
		storeCfg.MeetingRetentionDays = *meetingDays
	}
	if explicit["audio-retention-days"] {
		storeCfg.AudioRetentionDays = *audioDays
	}
	if explicit["max-storage-mb"] {
		storeCfg.MaxAudioStorageMB = *maxStorageMB
	}
	st, err := store.NewPostgresSystemStore(storeCfg)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	return st.RunRetentionPass()
}
