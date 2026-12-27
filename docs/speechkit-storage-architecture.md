# SpeechKit Storage Architecture

**Status:** Storage 3.0 local-first OSS contract

## Current Contract

SpeechKit ships with a local-first storage layer that is usable without accounts, tenants, or cloud infrastructure:

- `sqlite` is the default production-ready local backend.
- `postgres` is supported when a DSN is configured.
- Host applications can register additional backends without changing the OSS core.
- A hosted backend is always an external, registered backend, never a dependency of the default framework.

The public framework contract lives in `pkg/speechkit/storage`. It defines `Scope`, context helpers, scope policies, backend capabilities, and backend registration primitives. The internal app store keeps its existing facade, but all user-owned records resolve a scope from `context.Context`.

The product boundary: SQLite, scope resolution, scoped
history/settings-adjacent records, audio metadata links, and per-scope stats are
release surface. Any additional backend is registered by the host and must not
be required by local usage.

## Scope Model

Storage 3.0 standardizes multi-user and multi-tenant support without forcing a SaaS product model into local apps.

- No scope in context maps to the local default scope: `install:local`.
- Host apps can provide `InstallID`, `DeviceID`, `UserID`, `TenantID`, and labels.
- SQLite and Postgres persist scopes in `storage_scopes`.
- User data tables store `scope_id` and filter all list, detail, stats, and dictionary queries by that scope.
- Backends can require a user or tenant with `ScopePolicy`, while the OSS desktop default stays no-config.

Persona, role, and sequence catalog tables remain global/admin-authored in this step. Persona multi-tenancy needs a separate product model and is intentionally not mixed into Storage 3.0.

## Data Model

Scoped tables:

- `transcriptions`
- `quick_notes`
- `user_dictionary_entries`
- `voice_agent_sessions`
- `audio_assets`
- `store_stats`

Words And Replacements replaced the narrow dictionary data model in v0.44.
`user_dictionary_entries` remains only as an old-data migration table
where needed. The migration projects each dictionary row into a `Word` plus a
`Replacement{substitution}` while preserving scoped data ownership. See
[words-and-replacements-standard.md](words-and-replacements-standard.md).

Audio is represented through `audio_assets` plus owner link tables:

- `transcription_audio_assets`
- `quick_note_audio_assets`

`Transcription.AudioPath` and `QuickNote.AudioPath` remain Go compatibility fields, but new writes derive them from the linked `audio_assets` row instead of persisting path data in the owner table.

Voice Agent sessions use light list rows and detail rows:

- `/api/v1/voice-sessions` returns session metadata and scalar summary fields.
- `/api/v1/voice-sessions/{id}` returns transcript, turns, raw summary, and summary items.

## Performance Notes

Storage 3.0 removes the hot-path OR/function language filters by persisting `language_base` on history rows. Scoped list indexes cover the default history and quick-note reads.

Stats are maintained per scope in `store_stats`; `Stats()` reads that aggregate instead of repeatedly scanning all history rows. Startup migrations can recalculate the table from the base records.

## Backend Guidance

SQLite remains the simplest OSS path and should be the documented default. Postgres is the BYO database path for hosts that need shared infrastructure or stronger operational controls.

### Postgres runtime role & verified tenant context

A shared Postgres deployment can separate the serving role from both the
schema-owning migration role and the cross-tenant maintenance/erasure system
role. Rollout follows a 4-phase expand-then-contract sequence (see
`docs/runbooks/hosted-postgres-runtime-role.md` for Phases 1–4):

With `store.postgres_runtime_role = true` the server:

- never runs DDL: it checks that every migration up to its schema floor
  (`store.PostgresSchemaFloor`, `postgres:045_tenant_rls_enforcement` in
  Phase 4) is recorded in `schema_migrations` and none of them is left
  incomplete, and refuses to start on a schema below the floor. A newer schema
  (versions the binary does not know, or migrations above the floor not
  recorded yet) passes, so the binary and the schema roll out in any order.
  `/healthz` reports `schema: {floor, embedded_max, applied_max}`;
- refuses to start unless its login role is NOSUPERUSER and NOBYPASSRLS, has no
  CREATEROLE, CREATEDB or REPLICATION, owns no database, schema, table,
  sequence, view or function, has no CREATE on the database or a schema, is a
  member of no role (no SET ROLE), has no TRUNCATE or TRIGGER on any table,
  cannot read `kombify_ctx.keys`, cannot write `kombify_ctx.role_class`, is not
  classified as `system`, and has no `app.service_scope` escape policy, holds zero
  effective table or column privileges on `subject_erasure_fences` (direct,
  inherited, or via `PUBLIC`), and every one of the 25 tenant tables and 2
  erasure protocol tables enforces `FORCE ROW LEVEL SECURITY` after
  `045_tenant_rls_enforcement.sql` (verified at boot against `session_user`,
  while legitimate separate `speechkit_system` and single-role self-hosted
  access remain unaffected);
- binds and verifies every present signed database context token
  (`v1.<kid>.<b64url json>.<b64url hmac>`) inside its Postgres transaction via
  `kombify_ctx.verified_context()`, always failing closed on malformed, forged,
  expired, wrong-audience, or identity-mismatched tokens. During Phase 1/2
  expand rollout (`store.postgres_enforce_db_context = false`, default),
  requests without a token remain observable (`DBContextStats`) and hosted
  retention/subject-rights continue on `app.Store`; enabling
  `store.postgres_enforce_db_context = true` in Phase 3 fails closed on absent
  tokens and moves cross-tenant retention and subject erasure exclusively to
  the dedicated `speechkit_system` role.

`speechkit-server migrate -runtime-role <role> -system-role <system_role>`,
with the migration role's DSN in `SPEECHKIT_MIGRATION_POSTGRES_DSN`, applies
the schema chain (through `045_tenant_rls_enforcement.sql`), grants the
runtime role least-privilege row access + `kombify_ctx` verification functions
(excluding `kombify_ctx.keys`), and grants the optional dedicated system role
cross-tenant maintenance and erasure privileges + `kombify_ctx` `EXECUTE`
grants (classified `system` in `kombify_ctx.role_class`, refusing silent class
flips and never permitted to open a runtime serving store). Out-of-band
system-role retention sweeps are available via `speechkit-server
retention-sweep [--config path]` using `SPEECHKIT_SYSTEM_POSTGRES_DSN`. With
`postgres_runtime_role` off (the default) a single-role Postgres server that
owns its database keeps migrating at start and retains full owner access.
`app/internal/store/postgres_runtime_role_test.go` verifies these invariants.

Use separate environment files for serving, migrations, voice operations and
system commands. The serving process refuses a mounted migration, system,
journal or voice-turn rights login and any database context signing key.
Run `subject-rights` and `retention-sweep` with the system login alone. Both
refuse a serving login, any of the other privileged logins or a signing key
for database contexts. The automatic local maintenance policy is unchanged.

Additional cloud backends should:

- honor the public `storage.Scope` contract
- declare scope requirements through `ScopePolicy`
- keep tenant/user enforcement in the backend layer
- avoid adding private cloud assumptions to desktop-local code paths

## Export And Import

Exports should include scope metadata alongside scoped records. Imports can either preserve the source scope, map records to the local default scope, or be rejected by the host backend policy when required scope data is missing.

## Data location (desktop)

The reference desktop client keeps user content (the SQLite database with its
WAL and SHM files, `audio/`, `snapshots/`, `wakeword-activations/`) under one
data root and everything else (configuration, install state, secrets) in the
roaming profile directory.

| Install | Data root |
|---|---|
| Windows installed | `%LOCALAPPDATA%\SpeechKit` (earlier releases: `%APPDATA%\SpeechKit`) |
| Windows portable | `<exe>\data` |
| macOS | `~/Library/Application Support/SpeechKit` |
| `[store] data_root` set | that folder; a network path (UNC or mapped drive) is refused and the default is used |

Roaming profiles, FSLogix and UE-V copy Roaming AppData to file servers, which
is why content moved out of it. `sqlite_path`, when set, still names the
database file and wins for it; audio and snapshots stay beside the database.

Migration (`app/internal/datalocation`) runs at start on Windows installs. When
the old roaming root holds content, the database set is copied through a
staging directory and committed by renaming the database file last, the
directories are renamed (same volume) or copied through a `.part` sibling, and
the old copies are removed only after everything is in place. It never runs
twice at once (lock file in the new root), skips a database another process
holds open (the old root stays in use, the reason is logged as
`desktop.startup.data_root`), rolls back on any failure, and leaves
`data-moved.txt` in the old root. Stored absolute paths under the old root
(`sqlite_path`, `[feedback] db_path`) are rewritten in `config.toml`.

At start the client reports whether the volume under the data root is
BitLocker protected as `bitlocker` (`protected`, `unprotected`, `unknown`) in
`GET /features` and in the `desktop.startup.bitlocker` log line. It is
read through the `System.Volume.BitLockerProtection` shell property, which a
standard user may read; nothing is enforced yet. macOS reports `unknown`.
