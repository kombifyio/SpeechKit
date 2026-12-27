package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"
)

// A runtime-role server (PostgresRuntimeRole) never runs DDL and refuses to
// start unless its login role cannot escape row-level security. Only the
// migration step (MigratePostgres, `speechkit-server migrate`) changes the
// schema, with the migration role. A server that owns its database keeps
// migrating at start (PostgresRuntimeRole off).

// ErrPostgresRuntimeRole is wrapped by every *PostgresRuntimeRoleError.
var ErrPostgresRuntimeRole = errors.New("store: postgres runtime role assertion failed")

// ErrPostgresSystemRole is wrapped by every *PostgresSystemRoleError.
var ErrPostgresSystemRole = errors.New("store: postgres system role assertion failed")

// CheckServingPostgresEnvironment runs before the public server initializes
// any providers. Checking the login alone cannot detect an additional
// privileged credential accidentally mounted in the same process.
func CheckServingPostgresEnvironment() error {
	return rejectPostgresCredentials(ErrPostgresRuntimeRole, "SPEECHKIT_SYSTEM_POSTGRES_DSN")
}

// CheckSystemPostgresEnvironment keeps the isolated rights and retention
// commands on their single system login, even when loading a server config.
func CheckSystemPostgresEnvironment() error {
	return rejectPostgresCredentials(ErrPostgresSystemRole, "POSTGRES_DSN", "SPEECHKIT_POSTGRES_DSN")
}

func rejectPostgresCredentials(roleError error, otherLogins ...string) error {
	for _, name := range append(otherLogins, "SPEECHKIT_MIGRATION_POSTGRES_DSN",
		"SPEECHKIT_JOURNAL_POSTGRES_DSN", "SPEECHKIT_TURN_RIGHTS_DATABASE_DSN",
		"SPEECHKIT_DB_CONTEXT_KEY", "SPEECHKIT_DB_CONTEXT_SEED") {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			return fmt.Errorf("%w: %s is not permitted in this process", roleError, name)
		}
	}
	return nil
}

// PostgresRuntimeRoleError lists every way the connected role breaks the
// runtime isolation invariant. A server that receives it must refuse to start.
type PostgresRuntimeRoleError struct {
	Role       string
	Violations []string
}

func (e *PostgresRuntimeRoleError) Error() string {
	return fmt.Sprintf("store: postgres role %q is not a safe runtime role: %s", e.Role, strings.Join(e.Violations, "; "))
}

func (e *PostgresRuntimeRoleError) Unwrap() error { return ErrPostgresRuntimeRole }

// PostgresSystemRoleError lists every way a system-role connection breaks the
// cross-tenant system role invariant.
type PostgresSystemRoleError struct {
	Role       string
	Violations []string
}

func (e *PostgresSystemRoleError) Error() string {
	return fmt.Sprintf("store: postgres role %q is not a safe system role: %s", e.Role, strings.Join(e.Violations, "; "))
}

func (e *PostgresSystemRoleError) Unwrap() error { return ErrPostgresSystemRole }

// DefaultPostgresSystemRole is the conventional login role for out-of-band
// cross-tenant retention sweeps and subject-erasure jobs.
const DefaultPostgresSystemRole = "speechkit_system"

// PostgresTenantTables lists the 25 user/tenant tables governed by verified
// kombify_ctx FORCE RLS (postgres:045). Voice execution journal and voice turn
// receipt tables (4 tables) are separately governed by postgres:030/031/041.
var PostgresTenantTables = []string{
	"storage_scopes",
	"wakeword_activations",
	"transcriptions",
	"voice_agent_sessions",
	"recording_sessions",
	"quick_notes",
	"notebooks",
	"audio_assets",
	"store_stats",
	"user_dictionary_entries",
	"customization_words",
	"customization_replacements",
	"customization_lexicons",
	"customization_rulesets",
	"transcription_audio_assets",
	"quick_note_audio_assets",
	"voice_agent_session_turns",
	"voice_agent_session_summary_items",
	"recording_session_segments",
	"recording_session_notes",
	"recording_session_enhancements",
	"meeting_summary_batches",
	"recording_session_snapshots",
	"recording_session_imports",
	"recording_session_exports",
}

// PostgresErasureProtocolTables lists the two erasure-protocol tables that
// enforce FORCE RLS in postgres:045 (pending files scoped by subject_ref for
// runtime; fences inaccessible to runtime).
var PostgresErasureProtocolTables = []string{
	"subject_erasure_pending_files",
	"subject_erasure_fences",
}

// PostgresVoiceJournalTables lists the 4 voice execution journal and turn
// receipt tables that enforce FORCE RLS from postgres:030/031/041 with their
// dedicated speechkit_subject_rights principal.
var PostgresVoiceJournalTables = []string{
	"voice_execution_attempts",
	"voice_execution_keys",
	"voice_execution_pending",
	"voice_turn_receipts",
}

// PostgresNonTenantTables is the closed allowlist of global/system/metadata
// tables in the SpeechKit schema that carry no tenant or user data and
// therefore do not carry a tenant RLS predicate. Any table outside this
// allowlist is governed by FORCE ROW LEVEL SECURITY once Phase 3 (045) is
// applied and verified at boot in Phase 4.
var PostgresNonTenantTables = []string{
	"schema_migrations",
	"schema_migration_operations",
	"speechkit_edge_nonces",
	"voice_agent_personas",
	"voice_agent_roles",
	"voice_agent_sequences",
	"voice_agent_provider_resources",
	"voice_turn_feature_used",
	"voice_turn_database_identity",
}

// PostgresForcedRLSTables is the exact union of PostgresTenantTables (25) and
// PostgresErasureProtocolTables (2): the 27 tables that
// postgres:045_tenant_rls_enforcement enables and forces row-level security on.
// Phase 4 boot-time verification (checkPostgresForcedRLS) requires every one of
// these tables to exist in current_schema() with relrowsecurity = true,
// relforcerowsecurity = true, and an owner other than the connected role.
var PostgresForcedRLSTables = append(append([]string(nil), PostgresTenantTables...), PostgresErasureProtocolTables...)

// MigratePostgres is the governed migration step: it applies the ordered
// Postgres chain with the migration role's DSN and, when runtimeRole is set,
// grants that role exactly the row privileges it serves with. Run it on the
// non-production database first, then on production.
func MigratePostgres(ctx context.Context, dsn, runtimeRole string) error {
	return migratePostgres(ctx, dsn, runtimeRole, "", false, nil)
}

// MigratePostgresWithRoles applies the ordered Postgres chain and grants least
// privileges to both the runtime role and the optional separate cross-tenant
// system role (retention/erasure), registering each in kombify_ctx.role_class.
func MigratePostgresWithRoles(ctx context.Context, dsn, runtimeRole, systemRole string) error {
	return migratePostgres(ctx, dsn, runtimeRole, systemRole, false, nil)
}

// MigrateHostedPostgres uses the same native chain for hosted publication and
// applies only unrecorded steps. Local callers retain MigratePostgres repair.
func MigrateHostedPostgres(ctx context.Context, dsn, runtimeRole string, indexReadback map[string][]string) error {
	return migratePostgres(ctx, dsn, runtimeRole, "", true, indexReadback)
}

// MigrateHostedPostgresDB uses the same native chain for hosted publication on
// an already-opened database handle (for example, an egress-mapped or
// identity-verified connection) and applies only unrecorded steps.
func MigrateHostedPostgresDB(ctx context.Context, db *sql.DB, runtimeRole string, indexReadback map[string][]string) error {
	return migratePostgresDB(ctx, db, runtimeRole, "", true, indexReadback)
}

func migratePostgres(ctx context.Context, dsn, runtimeRole, systemRole string, pendingOnly bool, indexReadback map[string][]string) error {
	if strings.TrimSpace(dsn) == "" {
		return errors.New("store: migrate needs the migration role's postgres DSN")
	}
	db, err := openPostgres(dsn, nil)
	if err != nil {
		return fmt.Errorf("open postgres: %w", err)
	}
	defer func() { _ = db.Close() }()
	return migratePostgresDB(ctx, db, runtimeRole, systemRole, pendingOnly, indexReadback)
}

func migratePostgresDB(ctx context.Context, db *sql.DB, runtimeRole, systemRole string, pendingOnly bool, indexReadback map[string][]string) error {
	if db == nil {
		return errors.New("store: migrate needs an open postgres database handle")
	}
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("connect postgres: %w", err)
	}
	if err := runPostgresMigrationChain(withMigrationRuntimeRole(ctx, runtimeRole), db, pendingOnly, indexReadback); err != nil {
		return err
	}
	if runtimeRole != "" {
		if err := grantPostgresRuntimeRole(ctx, db, runtimeRole); err != nil {
			return err
		}
	}
	if systemRole != "" {
		if err := grantPostgresSystemRole(ctx, db, systemRole, runtimeRole); err != nil {
			return err
		}
	} else if pendingOnly {
		// During hosted migration runs, if the conventional speechkit_system
		// login role is already provisioned on the instance, keep its grants
		// and role_class registration current automatically.
		var exists, isSelf bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1), $1 = current_user`, DefaultPostgresSystemRole).Scan(&exists, &isSelf); err != nil {
			return fmt.Errorf("store: check system role %q: %w", DefaultPostgresSystemRole, err)
		}
		if exists && !isSelf && DefaultPostgresSystemRole != runtimeRole {
			if err := grantPostgresSystemRole(ctx, db, DefaultPostgresSystemRole, runtimeRole); err != nil {
				return err
			}
		}
	}
	return nil
}

var runtimeRolePattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

func quotePGIdent(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

// tenantRLSEnforcementStep executes postgres:045_tenant_rls_enforcement inside
// its ledger transaction with in-DB B1/H1/H2 safety guards:
//  1. Registers current_user (migration or single-role self-hosted owner) as
//     class = 'system' in kombify_ctx.role_class via owner-safe grants (zero
//     self-revoke) BEFORE enabling FORCE ROW LEVEL SECURITY.
//  2. Collects every live 'runtime' role from kombify_ctx.role_class joined
//     with pg_roles (excluding current_user and dropped stale roles) plus any
//     configured migrationRuntimeRole(ctx). When any runtime role is present,
//     refuses to apply 045 unless kombify_ctx.keys already holds at least one
//     active unexpired key covering EVERY such runtime role in its audiences.
//     Self-hosted single-role installations with no live runtime role proceed
//     cleanly with owner registered as 'system'.
//  3. Executes 045_tenant_rls_enforcement.sql and revokes all direct privileges
//     on subject_erasure_fences from every live or configured runtime role.
func tenantRLSEnforcementStep(statement string) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		var schema, owner string
		if err := tx.QueryRowContext(ctx, `SELECT current_schema(), current_user`).Scan(&schema, &owner); err != nil {
			return err
		}
		if err := grantKombifyCtxInTx(ctx, tx, owner, "system"); err != nil {
			return err
		}
		role := migrationRuntimeRole(ctx)
		if role != "" && role != owner && !runtimeRolePattern.MatchString(role) {
			return fmt.Errorf("store: runtime role %q is not a plain lower-case role name", role)
		}
		runtimeRoles := make([]string, 0, 2)
		seen := map[string]bool{}
		if role != "" && role != owner {
			runtimeRoles = append(runtimeRoles, role)
			seen[role] = true
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT rc.role_name::text
			FROM kombify_ctx.role_class rc
			JOIN pg_roles r ON r.rolname = rc.role_name
			WHERE rc.class = 'runtime' AND rc.role_name <> $1
			ORDER BY rc.role_name`, owner)
		if err != nil {
			return fmt.Errorf("store: list live runtime roles in kombify_ctx.role_class: %w", err)
		}
		for rows.Next() {
			var r string
			if err := rows.Scan(&r); err != nil {
				_ = rows.Close()
				return err
			}
			if !seen[r] {
				seen[r] = true
				runtimeRoles = append(runtimeRoles, r)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		if len(runtimeRoles) > 0 {
			var missingKeyRoles []string
			for _, rt := range runtimeRoles {
				var hasActiveKey bool
				if err := tx.QueryRowContext(ctx, `
					SELECT EXISTS (
						SELECT 1 FROM kombify_ctx.keys
						WHERE not_before <= now()
						  AND (not_after IS NULL OR not_after > now())
						  AND $1 = ANY(audiences)
					)`, rt).Scan(&hasActiveKey); err != nil {
					return fmt.Errorf("store: check kombify_ctx.keys prerequisite for runtime role %q: %w", rt, err)
				}
				if !hasActiveKey {
					missingKeyRoles = append(missingKeyRoles, rt)
				}
			}
			if len(missingKeyRoles) > 0 {
				return fmt.Errorf("store: refusing 045_tenant_rls_enforcement: kombify_ctx.keys holds no active unexpired key covering runtime role(s) %s (register one via `sk-schema context-key --apply` first)", strings.Join(missingKeyRoles, ", "))
			}
		}
		if _, err := tx.ExecContext(ctx, strings.ReplaceAll(statement, "__SCHEMA__", quotePGIdent(schema))); err != nil {
			return err
		}
		for _, target := range runtimeRoles {
			if _, err := tx.ExecContext(ctx, `REVOKE ALL ON TABLE `+quotePGIdent(schema)+`.subject_erasure_fences FROM `+quotePGIdent(target)); err != nil { // #nosec G202 -- quoted identifiers validated or read from kombify_ctx.role_class joined with pg_roles.
				return err
			}
		}
		return nil
	}
}

func kombifyCtxStep(statement string) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		var owner string
		if err := tx.QueryRowContext(ctx, `SELECT current_user`).Scan(&owner); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
		if err := grantKombifyCtxInTx(ctx, tx, owner, "system"); err != nil {
			return err
		}
		role := migrationRuntimeRole(ctx)
		if role == "" || role == owner {
			return nil
		}
		if !runtimeRolePattern.MatchString(role) {
			return fmt.Errorf("store: runtime role %q is not a plain lower-case role name", role)
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = $1)`, role).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("store: configured runtime role %q does not exist; create it (LOGIN NOSUPERUSER NOBYPASSRLS, owning nothing) first", role)
		}
		return grantKombifyCtxInTx(ctx, tx, role, "runtime")
	}
}

// ensurePostgresMigrationOwnerSystemRole registers the active migration
// connection's current_user (the table/schema owner, such as
// speechkit_migrator or a self-hosted single-role owner) as class = 'system'
// in kombify_ctx.role_class whenever that table already exists. Because
// grantKombifyCtxInTx omits self-revokes when role == current_user && class ==
// "system", non-superuser owners retain their privileges while satisfying
// kombify_ctx.is_system_role() during replayed legacy DML steps and future
// backfill migrations under FORCE ROW LEVEL SECURITY (045+). Neither
// AssertPostgresRuntimeRole nor AssertPostgresSystemRole admits the migration
// owner: both reject roles that own schema objects or can access
// kombify_ctx.keys or kombify_ctx.role_class.
func ensurePostgresMigrationOwnerSystemRole(ctx context.Context, db *sql.DB) error {
	var hasCtx bool
	var currentUser string
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('kombify_ctx.role_class') IS NOT NULL, current_user`).Scan(&hasCtx, &currentUser); err != nil {
		return fmt.Errorf("store: check kombify_ctx.role_class: %w", err)
	}
	if !hasCtx {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin migration owner role_class registration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := grantKombifyCtxInTx(ctx, tx, currentUser, "system"); err != nil {
		return err
	}
	return tx.Commit()
}

// kombifyCtxGrantStatements builds the exact kombify_ctx privilege statements
// for role and class. For non-owner roles, kombify_ctx.keys and
// kombify_ctx.role_class are explicitly revoked before granting least
// privileges. When role is the current owner registering itself as class =
// 'system' (self-hosted single-role Postgres), the self-revokes are omitted so
// a non-superuser owner never strips its own INSERT privilege on role_class or
// breaks kombify_ctx.verified_context() reading keys.
func kombifyCtxGrantStatements(role, class string, isOwner bool) []string {
	r := quotePGIdent(role)
	stmts := make([]string, 0, 8)
	if !(isOwner && class == "system") {
		stmts = append(stmts,
			`REVOKE ALL ON TABLE kombify_ctx.keys FROM `+r,
			`REVOKE ALL ON TABLE kombify_ctx.role_class FROM `+r,
		)
	}
	return append(stmts,
		`GRANT USAGE ON SCHEMA kombify_ctx TO `+r,
		`GRANT SELECT ON TABLE kombify_ctx.role_class TO `+r,
		`GRANT EXECUTE ON FUNCTION kombify_ctx.is_system_role() TO `+r,
		`GRANT EXECUTE ON FUNCTION kombify_ctx.verified_context() TO `+r,
		`GRANT EXECUTE ON FUNCTION kombify_ctx.subject() TO `+r,
		`GRANT EXECUTE ON FUNCTION kombify_ctx.org_id() TO `+r,
	)
}

// grantKombifyCtxInTx grants role the exact kombify_ctx privileges needed for
// its class ('runtime' or 'system') and registers it in kombify_ctx.role_class.
// Both classes receive EXECUTE on verified_context(), subject(), org_id(), and
// is_system_role() so PostgreSQL expression initialization on OR'd tenant/system
// policies never hits permission denied. For non-owner roles kombify_ctx.keys
// is explicitly revoked; PUBLIC receives nothing. Refuses to flip an existing
// role's class.
func grantKombifyCtxInTx(ctx context.Context, tx *sql.Tx, role, class string) error {
	var hasCtx bool
	var currentUser string
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass('kombify_ctx.role_class') IS NOT NULL, current_user`).Scan(&hasCtx, &currentUser); err != nil {
		return err
	}
	if !hasCtx {
		return nil
	}
	isOwner := role == currentUser
	for _, stmt := range kombifyCtxGrantStatements(role, class, isOwner) {
		if _, err := tx.ExecContext(ctx, stmt); err != nil { // #nosec G202 -- role matches strict pattern and is quoted.
			return fmt.Errorf("store: kombify_ctx grants for %s: %w", role, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO kombify_ctx.role_class (role_name, class) VALUES ($1, $2) ON CONFLICT (role_name) DO NOTHING`, role, class); err != nil {
		return fmt.Errorf("store: register role_class for %s: %w", role, err)
	}
	var registeredClass string
	if err := tx.QueryRowContext(ctx, `SELECT class FROM kombify_ctx.role_class WHERE role_name = $1`, role).Scan(&registeredClass); err != nil {
		return fmt.Errorf("store: verify role_class for %s: %w", role, err)
	}
	if registeredClass != class {
		return fmt.Errorf("store: role %q is already registered as class %q in kombify_ctx.role_class; refusing to change to %q", role, registeredClass, class)
	}
	return nil
}

// grantPostgresRuntimeRole gives the runtime role row access to every table
// and sequence of the migration role's schema and nothing else: no CREATE,
// TRUNCATE, TRIGGER or REFERENCES, only SELECT on the migration ledger, no
// access to kombify_ctx.keys, and registers it as class = 'runtime' in
// kombify_ctx.role_class. Erasure table privileges remain unchanged during
// Phase 1 expand rollout (043) until Phase 2 wires subject-rights to the
// dedicated system role and Phase 3 applies 045.
func grantPostgresRuntimeRole(ctx context.Context, db *sql.DB, role string) error {
	if !runtimeRolePattern.MatchString(role) {
		return fmt.Errorf("store: runtime role %q is not a plain lower-case role name", role)
	}
	var exists, isSelf bool
	var schema string
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1), $1 = current_user, current_schema()`, role).Scan(&exists, &isSelf, &schema); err != nil {
		return fmt.Errorf("store: look up runtime role: %w", err)
	}
	if !exists {
		return fmt.Errorf("store: runtime role %q does not exist; create it (LOGIN NOSUPERUSER NOBYPASSRLS, owning nothing) first", role)
	}
	if isSelf {
		return errors.New("store: the migration role cannot be the runtime role")
	}
	s, r := quotePGIdent(schema), quotePGIdent(role)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin runtime grants: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`REVOKE CREATE ON SCHEMA ` + s + ` FROM PUBLIC`,
		`REVOKE CREATE ON SCHEMA ` + s + ` FROM ` + r,
		`GRANT USAGE ON SCHEMA ` + s + ` TO ` + r,
		`REVOKE ALL ON ALL TABLES IN SCHEMA ` + s + ` FROM ` + r,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ` + s + ` TO ` + r,
		`REVOKE INSERT, UPDATE, DELETE ON TABLE ` + s + `.schema_migrations FROM ` + r,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ` + s + ` TO ` + r,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: runtime grants: %w", err)
		}
	}
	var hostedOperations bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass('schema_migration_operations') IS NOT NULL`).Scan(&hostedOperations); err != nil {
		return err
	}
	if hostedOperations {
		if _, err := tx.ExecContext(ctx, `REVOKE INSERT, UPDATE, DELETE ON TABLE `+s+`.schema_migration_operations FROM `+r); err != nil { // #nosec G202 -- the schema and role are quoted identifiers read from the database itself; the role matches a strict pattern.
			return err
		}
	}
	for _, table := range []string{"voice_execution_attempts", "voice_execution_keys"} {
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, schema+"."+table).Scan(&present); err != nil {
			return err
		}
		if present {
			if _, err := tx.ExecContext(ctx, `REVOKE DELETE ON TABLE `+s+`.`+quotePGIdent(table)+` FROM `+r); err != nil { // #nosec G202 -- the schema, role and table are quoted identifiers read from the database itself.
				return err
			}
		}
	}
	// The erasure's own tables: pending files are read and dropped by subject
	// under FORCE RLS; runtime roles hold zero direct privileges on
	// subject_erasure_fences once Phase 3 (045) enforces forced RLS and
	// cross-tenant erasure runs under speechkit_system.
	for table, revoke := range map[string]string{
		"subject_erasure_pending_files": "INSERT, UPDATE",
		"subject_erasure_fences":        "ALL",
	} {
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, schema+"."+table).Scan(&present); err != nil {
			return err
		}
		if present {
			if _, err := tx.ExecContext(ctx, `REVOKE `+revoke+` ON TABLE `+s+`.`+quotePGIdent(table)+` FROM `+r); err != nil { // #nosec G202 -- the schema, role and table are quoted identifiers; the privileges are constants.
				return err
			}
		}
	}
	var voiceTurnMarker bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, schema+".voice_turn_feature_used").Scan(&voiceTurnMarker); err != nil {
		return err
	}
	if voiceTurnMarker {
		if _, err := tx.ExecContext(ctx, `REVOKE UPDATE, DELETE ON TABLE `+s+`.voice_turn_feature_used FROM `+r); err != nil { // #nosec G202 -- the schema and role are quoted identifiers read from the database itself.
			return err
		}
	}
	var voiceTurnIdentity bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, schema+".voice_turn_database_identity").Scan(&voiceTurnIdentity); err != nil {
		return err
	}
	if voiceTurnIdentity {
		if _, err := tx.ExecContext(ctx, `REVOKE INSERT, UPDATE, DELETE ON TABLE `+s+`.voice_turn_database_identity FROM `+r); err != nil { // #nosec G202 -- the schema and role are quoted identifiers read from the database itself.
			return err
		}
	}
	if err := grantKombifyCtxInTx(ctx, tx, role, "runtime"); err != nil {
		return err
	}
	return tx.Commit()
}

// grantPostgresSystemRole gives the separate cross-tenant system role least
// privileges for retention sweeps and subject erasure on the 25 tenant tables
// and erasure protocol tables, registers it as class = 'system' in
// kombify_ctx.role_class, and keeps kombify_ctx.keys, voice_turn_receipts, and
// voice_execution_* completely out of its reach.
func grantPostgresSystemRole(ctx context.Context, db *sql.DB, role, runtimeRole string) error {
	if !runtimeRolePattern.MatchString(role) {
		return fmt.Errorf("store: system role %q is not a plain lower-case role name", role)
	}
	if runtimeRole != "" && role == runtimeRole {
		return errors.New("store: the system role cannot be the runtime role")
	}
	var exists, isSelf bool
	var schema string
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1), $1 = current_user, current_schema()`, role).Scan(&exists, &isSelf, &schema); err != nil {
		return fmt.Errorf("store: look up system role: %w", err)
	}
	if !exists {
		return fmt.Errorf("store: system role %q does not exist; create it (LOGIN NOSUPERUSER NOBYPASSRLS, owning nothing) first", role)
	}
	if isSelf {
		return errors.New("store: the migration role cannot be the system role")
	}
	s, r := quotePGIdent(schema), quotePGIdent(role)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin system grants: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`REVOKE CREATE ON SCHEMA ` + s + ` FROM ` + r,
		`GRANT USAGE ON SCHEMA ` + s + ` TO ` + r,
		`REVOKE ALL ON ALL TABLES IN SCHEMA ` + s + ` FROM ` + r,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ` + s + ` TO ` + r,
		`GRANT SELECT ON TABLE ` + s + `.schema_migrations TO ` + r,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil { // #nosec G202 -- quoted identifiers; role matches strict pattern.
			return fmt.Errorf("store: system grants: %w", err)
		}
	}
	for _, table := range PostgresTenantTables {
		if _, err := tx.ExecContext(ctx, `GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE `+s+`.`+quotePGIdent(table)+` TO `+r); err != nil { // #nosec G202 -- constant table names and quoted identifiers.
			return fmt.Errorf("store: system grant %s: %w", table, err)
		}
	}
	for table, privs := range map[string]string{
		"subject_erasure_pending_files": "SELECT, DELETE",
		"subject_erasure_fences":        "SELECT, INSERT, DELETE",
		"schema_migration_operations":   "SELECT",
		"voice_turn_feature_used":       "SELECT",
		"voice_turn_database_identity":  "SELECT",
	} {
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, schema+"."+table).Scan(&present); err != nil {
			return err
		}
		if present {
			if _, err := tx.ExecContext(ctx, `GRANT `+privs+` ON TABLE `+s+`.`+quotePGIdent(table)+` TO `+r); err != nil { // #nosec G202 -- constant privileges and table names.
				return fmt.Errorf("store: system grant %s: %w", table, err)
			}
		}
	}
	if err := grantKombifyCtxInTx(ctx, tx, role, "system"); err != nil {
		return err
	}
	return tx.Commit()
}

// PostgresSchemaFloor is the newest Postgres migration this code needs (its
// schema floor). Raise it in the change that adds a migration the code depends
// on. A runtime-role server requires every migration of the chain up to and
// including the floor; a newer schema passes the floor check.
//
// Phase 4 (D-2026-11-02-01 expand-then-contract): the floor moves from
// postgres:043_kombify_ctx_v1 to postgres:045_tenant_rls_enforcement so a
// runtime-role server refuses to start until 045 has forced row-level security
// on all 27 tenant + erasure-protocol tables. Boot-time verification of that
// contract lives in checkPostgresForcedRLS. Roll this out only after Phase 2
// (Cloud Run) ships and the attended 045 migration succeeds on production.
const PostgresSchemaFloor = "postgres:045_tenant_rls_enforcement"

// SchemaStatus is the schema block of /healthz: the floor, the newest
// migration this binary carries and the newest recorded one, as numbers.
// AppliedMax is nil when the ledger could not be read.
type SchemaStatus struct {
	Floor       int  `json:"floor"`
	EmbeddedMax int  `json:"embedded_max"`
	AppliedMax  *int `json:"applied_max"`
}

// migrationNumber is the sequence number of a "postgres:NNN_name" version.
func migrationNumber(version string) int {
	digits := strings.TrimPrefix(version, "postgres:")
	n := 0
	for _, c := range digits {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// readPostgresLedger returns the recorded versions and the versions whose
// hosted migration operation started but never completed (dirty).
func readPostgresLedger(ctx context.Context, db *sql.DB) (recorded, dirty map[string]bool, err error) {
	rows, err := db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, nil, fmt.Errorf("store: read schema_migrations (run `speechkit-server migrate` with the migration role first): %w", err)
	}
	defer func() { _ = rows.Close() }()
	recorded = map[string]bool{}
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return nil, nil, fmt.Errorf("store: read schema_migrations: %w", err)
		}
		recorded[version] = true
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("store: read schema_migrations: %w", err)
	}
	dirty = map[string]bool{}
	var operations bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('schema_migration_operations') IS NOT NULL`).Scan(&operations); err != nil {
		return nil, nil, fmt.Errorf("store: read schema_migration_operations: %w", err)
	}
	if operations {
		opRows, err := db.QueryContext(ctx, `SELECT version FROM schema_migration_operations WHERE completed_at IS NULL`)
		if err != nil {
			return nil, nil, fmt.Errorf("store: read schema_migration_operations: %w", err)
		}
		defer func() { _ = opRows.Close() }()
		for opRows.Next() {
			var version string
			if err := opRows.Scan(&version); err != nil {
				return nil, nil, fmt.Errorf("store: read schema_migration_operations: %w", err)
			}
			dirty[version] = true
		}
		if err := opRows.Err(); err != nil {
			return nil, nil, fmt.Errorf("store: read schema_migration_operations: %w", err)
		}
	}
	return recorded, dirty, nil
}

// verifyPostgresSchema is read-only: every migration of the chain up to and
// including PostgresSchemaFloor must be recorded and none of them may be left
// incomplete. A runtime-role server refuses a schema below its floor instead
// of migrating it. Recorded versions this binary does not know and chain
// migrations above the floor that are not recorded yet pass and are only
// logged.
func verifyPostgresSchema(ctx context.Context, db *sql.DB) error {
	recorded, dirty, err := readPostgresLedger(ctx, db)
	if err != nil {
		return err
	}
	var missing, pendingAbove []string
	known := map[string]bool{}
	reachedFloor := false
	for _, migration := range postgresMigrations() {
		known[migration.version] = true
		if reachedFloor {
			if !recorded[migration.version] {
				pendingAbove = append(pendingAbove, migration.version)
			}
			continue
		}
		if !recorded[migration.version] || dirty[migration.version] {
			missing = append(missing, migration.version)
		}
		reachedFloor = migration.version == PostgresSchemaFloor
	}
	if !reachedFloor {
		return fmt.Errorf("store: schema floor %s is not in this binary's migration chain", PostgresSchemaFloor)
	}
	if len(missing) > 0 {
		return fmt.Errorf("store: postgres schema lacks %s (schema floor %s); run `speechkit-server migrate` with the migration role first", strings.Join(missing, ", "), PostgresSchemaFloor)
	}
	var unknown []string
	for version := range recorded {
		if !known[version] {
			unknown = append(unknown, version)
		}
	}
	if len(pendingAbove) > 0 || len(unknown) > 0 {
		slog.InfoContext(ctx, "store: schema floor satisfied with a different schema", "floor", PostgresSchemaFloor,
			"pending_above_floor", pendingAbove, "recorded_unknown_to_binary", unknown)
	}
	return nil
}

// SchemaStatus reports the schema block for /healthz. The ledger is read on
// each call with a short timeout; a failed read reports applied_max null.
func (s *PostgresStore) SchemaStatus(ctx context.Context) SchemaStatus {
	status := SchemaStatus{Floor: migrationNumber(PostgresSchemaFloor)}
	for _, migration := range postgresMigrations() {
		status.EmbeddedMax = max(status.EmbeddedMax, migrationNumber(migration.version))
	}
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := s.db.QueryContext(readCtx, `SELECT version FROM schema_migrations WHERE version LIKE 'postgres:%'`)
	if err != nil {
		return status
	}
	defer func() { _ = rows.Close() }()
	applied := 0
	for rows.Next() {
		var version string
		if rows.Scan(&version) != nil {
			return status
		}
		applied = max(applied, migrationNumber(version))
	}
	if rows.Err() == nil {
		status.AppliedMax = &applied
	}
	return status
}

// userSchemas filters out the catalogs, TOAST and temporary schemas.
const userSchemas = `n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'`

type postgresRuntimeQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func sqlStringLiterals(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = "'" + strings.ReplaceAll(v, "'", "''") + "'"
	}
	return strings.Join(quoted, ", ")
}

type postgresRoleCheck struct {
	session                string
	violations             []string
	roleClass              string
	hasCtx                 bool
	canAccessErasureFences bool
}

const voiceRightsRole = "speechkit_subject_rights"

// checkCommonPostgresRole collects the isolation checks shared by runtime,
// system and voice rights roles: NOSUPERUSER, NOBYPASSRLS, no CREATEROLE/CREATEDB/REPLICATION,
// no SET ROLE, owns nothing, no CREATE on DB/schema, no TRUNCATE/TRIGGER,
// no access to kombify_ctx.keys, cannot write kombify_ctx.role_class, and no
// policy reads widening settings or direct current_setting() outside the voice
// journal tables. It also reads whether session_user holds any effective table
// or column privilege on subject_erasure_fences (enforced as zero-privilege for
// runtime roles in assertPostgresRuntimeRole; permitted for dedicated system
// roles). Phase 4 boot-time FORCE RLS verification of the 27 forced-RLS tables
// lives in checkPostgresForcedRLS (invoked by both runtime and system asserts).
func checkCommonPostgresRole(ctx context.Context, db postgresRuntimeQuery) (postgresRoleCheck, error) {
	var (
		current, session                             string
		super, bypass, createRole, createDB, repl    bool
		ownsDB, dbCreate                             bool
		hasKeys, hasRoleClass                        bool
		canUseCtxSchema, canReadRoleClass            bool
		canReadKeys, canWriteKeys, canWriteRoleClass bool
		canAccessErasureFences                       bool
	)
	if err := db.QueryRowContext(ctx, `
		WITH ctx_ns AS (
			SELECT oid FROM pg_namespace WHERE nspname = 'kombify_ctx'
		),
		ctx_keys AS (
			SELECT c.oid FROM pg_class c JOIN ctx_ns n ON n.oid = c.relnamespace WHERE c.relname = 'keys'
		),
		ctx_rc AS (
			SELECT c.oid FROM pg_class c JOIN ctx_ns n ON n.oid = c.relnamespace WHERE c.relname = 'role_class'
		),
		erasure_fences AS (
			SELECT c.oid
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = current_schema() AND c.relname = 'subject_erasure_fences' AND c.relkind IN ('r', 'p')
		)
		SELECT current_user, session_user, r.rolsuper, r.rolbypassrls, r.rolcreaterole,
		       r.rolcreatedb, r.rolreplication, d.datdba = r.oid,
		       has_database_privilege(current_database(), 'CREATE'),
		       EXISTS (SELECT 1 FROM ctx_keys),
		       EXISTS (SELECT 1 FROM ctx_rc),
		       COALESCE((SELECT has_schema_privilege(session_user, oid, 'USAGE') FROM ctx_ns), false),
		       COALESCE((SELECT has_schema_privilege(session_user, n.oid, 'USAGE')
		                    AND has_table_privilege(session_user, rc.oid, 'SELECT')
		                 FROM ctx_ns n, ctx_rc rc), false),
		       COALESCE((SELECT has_any_column_privilege(session_user, oid, 'SELECT')
		                 FROM ctx_keys), false),
		       COALESCE((SELECT has_any_column_privilege(session_user, oid, 'INSERT,UPDATE,REFERENCES')
		                     OR has_table_privilege(session_user, oid, 'DELETE')
		                 FROM ctx_keys), false),
		       COALESCE((SELECT has_any_column_privilege(session_user, oid, 'INSERT,UPDATE,REFERENCES')
		                     OR has_table_privilege(session_user, oid, 'DELETE')
		                 FROM ctx_rc), false),
		       COALESCE((SELECT has_table_privilege(session_user, oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER, MAINTAIN')
		                     OR has_any_column_privilege(session_user, oid, 'SELECT, INSERT, UPDATE, REFERENCES')
		                 FROM erasure_fences), false)
		FROM pg_roles r, pg_database d
		WHERE r.rolname = session_user AND d.datname = current_database()`).Scan(
		&current, &session, &super, &bypass, &createRole, &createDB, &repl, &ownsDB, &dbCreate,
		&hasKeys, &hasRoleClass, &canUseCtxSchema, &canReadRoleClass, &canReadKeys, &canWriteKeys, &canWriteRoleClass,
		&canAccessErasureFences); err != nil {
		return postgresRoleCheck{}, fmt.Errorf("store: read postgres role attributes: %w", err)
	}
	res := postgresRoleCheck{
		session:                session,
		hasCtx:                 hasKeys && hasRoleClass,
		canAccessErasureFences: canAccessErasureFences,
	}
	flag := func(bad bool, what string) {
		if bad {
			res.violations = append(res.violations, what)
		}
	}
	flag(current != session, fmt.Sprintf("SET ROLE is active (session %s, current %s)", session, current))
	flag(super, "is SUPERUSER")
	flag(bypass, "has BYPASSRLS")
	flag(createRole, "has CREATEROLE")
	flag(createDB, "has CREATEDB")
	flag(repl, "has REPLICATION")
	flag(ownsDB, "owns the database")
	flag(dbCreate, "has CREATE on the database")
	flag(!hasKeys || !hasRoleClass, "kombify_ctx verified-context schema is not installed")
	// speechkit_subject_rights is the isolated voice-turn DSAR principal
	// (voice_turn_privileges.go) and must hold zero privileges on kombify_ctx.
	if session == voiceRightsRole {
		flag(canUseCtxSchema, "has USAGE on schema kombify_ctx")
	} else {
		flag(hasKeys && hasRoleClass && !canUseCtxSchema, "lacks USAGE on schema kombify_ctx")
	}
	flag(canReadKeys, "can read kombify_ctx.keys")
	flag(canWriteKeys, "has write or reference privileges on kombify_ctx.keys")
	flag(canWriteRoleClass, "can modify kombify_ctx.role_class")

	voiceJournalSQL := sqlStringLiterals(PostgresVoiceJournalTables)
	lists := []struct{ what, query string }{
		{"is a member of ", `
			SELECT g.rolname FROM pg_auth_members m
			JOIN pg_roles g ON g.oid = m.roleid
			JOIN pg_roles u ON u.oid = m.member
			WHERE u.rolname = session_user ORDER BY 1`},
		{"owns ", `
			SELECT o.label FROM (
				SELECT format('%s %I.%I', CASE c.relkind WHEN 'S' THEN 'sequence'
				       WHEN 'v' THEN 'view' WHEN 'm' THEN 'materialized view'
				       WHEN 'f' THEN 'foreign table' ELSE 'table' END,
				       n.nspname, c.relname) AS label, c.relowner AS owner
				FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f', 'S') AND ` + userSchemas + `
				UNION ALL
				SELECT format('schema %I', n.nspname), n.nspowner
				FROM pg_namespace n WHERE ` + userSchemas + `
				UNION ALL
				SELECT format('function %I.%I', n.nspname, p.proname), p.proowner
				FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
				WHERE ` + userSchemas + `
			) o
			WHERE pg_has_role(session_user, o.owner, 'MEMBER')
			ORDER BY 1 LIMIT 25`},
		{"has CREATE on schema ", `
			SELECT n.nspname FROM pg_namespace n
			WHERE ` + userSchemas + ` AND has_schema_privilege(session_user, n.oid, 'CREATE')
			ORDER BY 1`},
		{"has TRUNCATE or TRIGGER on ", `
			SELECT format('%I.%I', n.nspname, c.relname)
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r', 'p') AND ` + userSchemas + `
			  AND (has_table_privilege(session_user, c.oid, 'TRUNCATE')
			       OR has_table_privilege(session_user, c.oid, 'TRIGGER'))
			ORDER BY 1 LIMIT 25`},
		// Phase 4 activates boot-time FORCE ROW LEVEL SECURITY verification of the
		// 27 tenant + erasure-protocol tables (PostgresForcedRLSTables); that
		// check lives in checkPostgresForcedRLS, not in this list.
		{"RLS policies read a widening setting: ", `
			SELECT format('%I.%I/%I', schemaname, tablename, policyname) FROM pg_policies
			WHERE COALESCE(qual, '') ~* 'app\.service_scope' OR COALESCE(with_check, '') ~* 'app\.service_scope'
			ORDER BY 1 LIMIT 25`},
		{"RLS policies read current_setting directly instead of kombify_ctx: ", `
			SELECT format('%I.%I/%I', schemaname, tablename, policyname) FROM pg_policies
			WHERE schemaname = current_schema()
			  AND tablename NOT IN (` + voiceJournalSQL + `)
			  AND (COALESCE(qual, '') ~* 'current_setting' OR COALESCE(with_check, '') ~* 'current_setting')
			ORDER BY 1 LIMIT 25`},
	}
	for _, l := range lists {
		values, err := queryStringList(ctx, db, l.query)
		if err != nil {
			return res, err
		}
		if len(values) > 0 {
			res.violations = append(res.violations, l.what+strings.Join(values, ", "))
		}
	}
	if hasRoleClass && canReadRoleClass {
		var class string
		err := db.QueryRowContext(ctx, `SELECT class FROM kombify_ctx.role_class WHERE role_name = session_user`).Scan(&class)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return res, fmt.Errorf("store: read kombify_ctx.role_class: %w", err)
		}
		res.roleClass = class
	}
	return res, nil
}

// checkPostgresForcedRLS verifies the Phase 4 boot-time FORCE ROW LEVEL
// SECURITY contract (CONSTITUTION.md rule 14): every one of the 27 forced-RLS
// tables (PostgresForcedRLSTables = PostgresTenantTables + PostgresErasureProtocolTables)
// must exist in current_schema() with relrowsecurity = true,
// relforcerowsecurity = true, and an owner other than session_user. It
// reads only pg_class, pg_namespace and pg_roles, so speechkit_app and
// speechkit_system (which hold no SELECT on kombify_ctx.keys) can run it at
// boot; it never queries kombify_ctx.keys. It returns one human-readable
// violation per non-compliant table (missing / rls_disabled /
// force_rls_disabled / owned_by_role), or nil when the contract holds.
// Self-hosted single-role Migrate mode never calls it.
func checkPostgresForcedRLS(ctx context.Context, db postgresRuntimeQuery) ([]string, error) {
	tuples := make([]string, len(PostgresForcedRLSTables))
	for i, t := range PostgresForcedRLSTables {
		tuples[i] = "('" + strings.ReplaceAll(t, "'", "''") + "')"
	}
	rows, err := db.QueryContext(ctx, `
		SELECT w.name,
		       c.oid IS NOT NULL,
		       COALESCE(c.relrowsecurity, false),
		       COALESCE(c.relforcerowsecurity, false),
		       COALESCE(c.relowner = (SELECT r.oid FROM pg_roles r WHERE r.rolname = session_user), false)
		FROM (VALUES `+strings.Join(tuples, ", ")+`) AS w(name)
		LEFT JOIN pg_namespace n ON n.nspname = current_schema()
		LEFT JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = w.name AND c.relkind IN ('r', 'p')
		ORDER BY w.name`)
	if err != nil {
		return nil, fmt.Errorf("store: verify forced RLS tables: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var violations []string
	for rows.Next() {
		var name string
		var present, rls, force, owned bool
		if err := rows.Scan(&name, &present, &rls, &force, &owned); err != nil {
			return nil, fmt.Errorf("store: scan forced RLS table: %w", err)
		}
		switch {
		case !present:
			violations = append(violations, "forced RLS table missing:"+name)
		case !rls:
			violations = append(violations, "forced RLS table rls_disabled:"+name)
		case !force:
			violations = append(violations, "forced RLS table force_rls_disabled:"+name)
		case owned:
			violations = append(violations, "forced RLS table owned_by_role:"+name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: forced RLS table rows: %w", err)
	}
	return violations, nil
}

// assertPostgresRuntimeRole is the mandatory boot check of a runtime-role
// server. It enforces all role isolation and kombify_ctx custody invariants,
// zero effective table or column privileges on subject_erasure_fences, and the
// Phase 4 boot-time FORCE RLS contract (checkPostgresForcedRLS) after
// postgres:045_tenant_rls_enforcement is applied.
func assertPostgresRuntimeRole(ctx context.Context, db postgresRuntimeQuery) error {
	res, err := checkCommonPostgresRole(ctx, db)
	if err != nil {
		return err
	}
	if res.roleClass == "system" {
		res.violations = append(res.violations, "is registered as a cross-tenant system role in kombify_ctx.role_class")
	} else if res.roleClass != "runtime" {
		res.violations = append(res.violations, "is not registered as class='runtime' in kombify_ctx.role_class")
	}
	if res.canAccessErasureFences {
		res.violations = append(res.violations, "has effective privilege on subject_erasure_fences")
	}
	forced, err := checkPostgresForcedRLS(ctx, db)
	if err != nil {
		return err
	}
	res.violations = append(res.violations, forced...)
	if len(res.violations) > 0 {
		return &PostgresRuntimeRoleError{Role: res.session, Violations: res.violations}
	}
	return nil
}

// assertPostgresSystemRole verifies that the connection is authenticated as a
// dedicated, registered cross-tenant system role (class = 'system') that still
// lacks SUPERUSER, BYPASSRLS, ownership, DDL, SET ROLE, kombify_ctx.keys
// access, and voice-turn/journal access, and that the Phase 4 FORCE RLS
// contract (checkPostgresForcedRLS) holds.
func assertPostgresSystemRole(ctx context.Context, db postgresRuntimeQuery) error {
	res, err := checkCommonPostgresRole(ctx, db)
	if err != nil {
		return err
	}
	if res.roleClass != "system" {
		res.violations = append(res.violations, "is not registered as class='system' in kombify_ctx.role_class")
	}
	voiceForbidden, err := queryStringList(ctx, db, `
		SELECT format('%I.%I', n.nspname, c.relname)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = current_schema()
		  AND c.relname IN (`+sqlStringLiterals(PostgresVoiceJournalTables)+`)
		  AND (has_any_column_privilege(session_user, c.oid, 'SELECT,INSERT,UPDATE,REFERENCES')
		       OR has_table_privilege(session_user, c.oid, 'DELETE'))
		ORDER BY 1`)
	if err != nil {
		return err
	}
	if len(voiceForbidden) > 0 {
		res.violations = append(res.violations, "has direct privilege on isolated voice journal/receipt tables: "+strings.Join(voiceForbidden, ", "))
	}
	forced, err := checkPostgresForcedRLS(ctx, db)
	if err != nil {
		return err
	}
	res.violations = append(res.violations, forced...)
	if len(res.violations) > 0 {
		return &PostgresSystemRoleError{Role: res.session, Violations: res.violations}
	}
	return nil
}

func queryStringList(ctx context.Context, db postgresRuntimeQuery, query string) ([]string, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("store: role assertion query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("store: role assertion scan: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: role assertion rows: %w", err)
	}
	return out, nil
}

// AssertPostgresRuntimeRole rechecks the serving connection before admitting an
// optional storage feature. It performs no DDL and widens no privileges.
func AssertPostgresRuntimeRole(ctx context.Context, db *sql.DB) error {
	return assertPostgresRuntimeRole(ctx, db)
}

// AssertPostgresRuntimeRoleTx validates the exact transaction used by an operation.
func AssertPostgresRuntimeRoleTx(ctx context.Context, tx *sql.Tx) error {
	return assertPostgresRuntimeRole(ctx, tx)
}

// AssertPostgresVoiceRightsRoleTx verifies the isolated voice rights connection.
// The executor also checks its exact grants and policies on this transaction.
func AssertPostgresVoiceRightsRoleTx(ctx context.Context, tx *sql.Tx) error {
	res, err := checkCommonPostgresRole(ctx, tx)
	if err != nil {
		return err
	}
	if res.session != voiceRightsRole || len(res.violations) > 0 {
		return errors.New("store: expected isolated voice rights role")
	}
	return nil
}

// AssertPostgresSystemRole verifies that db is authenticated as a safe,
// registered cross-tenant system role (kombify_ctx.role_class.class = 'system').
func AssertPostgresSystemRole(ctx context.Context, db *sql.DB) error {
	return assertPostgresSystemRole(ctx, db)
}
