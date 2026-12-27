package store

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	edgeauth "github.com/kombifyio/SpeechKit/internal/edgeauthv1"
	speechcustomize "github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
)

// app/internal/testutil is not on the public internal surface (check-public-surface.sh),
// and this file is exported with the store. Same rule as SkipOrFailExplicitMissingConfig:
// skip unless the run explicitly requires external configuration.
func skipWithoutRuntimeRoleDSN(t *testing.T) {
	t.Helper()
	message := "missing required test configuration: SPEECHKIT_POSTGRES_TEST_DSN. Set it to a role that may create roles and databases to run the runtime-role tests."
	required := false
	for _, value := range []string{os.Getenv("E2E_REQUIRE_CONFIG"), os.Getenv("SPEECHKIT_REQUIRE_LIVE_TEST_CONFIG")} {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "1", "true", "yes", "y", "on":
			required = true
		}
	}
	if required {
		t.Fatal(message)
	}
	t.Skip(message)
}

// A runtime-role server: the migration step alone changes the schema, the
// serving process never runs DDL, and it refuses to start on a role that
// could escape row-level security. SPEECHKIT_POSTGRES_TEST_DSN must name a role that may
// create roles and databases; each test makes its own database and roles.

func runtimeRoleAdmin(t *testing.T) (adminDSN string, exec func(string)) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("SPEECHKIT_POSTGRES_TEST_DSN"))
	if dsn == "" {
		skipWithoutRuntimeRoleDSN(t)
	}
	root, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	name := fmt.Sprintf("sk_runtime_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := root.Exec(`CREATE DATABASE ` + name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	adminDSN = u.String()
	admin, err := sql.Open("pgx", adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	return adminDSN, func(stmt string) {
		t.Helper()
		if _, err := admin.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

func dsnAs(t *testing.T, dsn, role string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, "runtime")
	return u.String()
}

func freshRole(prefix string) string {
	return fmt.Sprintf("%s_%d_%d", prefix, os.Getpid(), time.Now().UnixNano()%1_000_000_000)
}

func openRuntime(t *testing.T, dsn string) error {
	t.Helper()
	t.Setenv("APPDATA", t.TempDir())
	s, err := NewPostgresStore(StoreConfig{Backend: "postgres", PostgresDSN: dsn, PostgresRuntimeRole: true})
	if err == nil {
		_ = s.Close()
	}
	return err
}

func TestRuntimeRoleServerNeverMigrates(t *testing.T) {
	admin, exec := runtimeRoleAdmin(t)
	role := freshRole("sk_app")
	exec(`CREATE ROLE ` + role + ` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS`)

	err := openRuntime(t, dsnAs(t, admin, role))
	if err == nil || !strings.Contains(err.Error(), "speechkit-server migrate") {
		t.Fatalf("a runtime-role server started on an unmigrated database or did not name the migration: %v", err)
	}
	db, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var ledger sql.NullString
	if err := db.QueryRow(`SELECT to_regclass('schema_migrations')::text`).Scan(&ledger); err != nil || ledger.Valid {
		t.Fatalf("the serving process ran DDL: %v %v", ledger, err)
	}
}

func TestRuntimeRoleServerStartsOnlyAsASafeRole(t *testing.T) {
	ctx := context.Background()
	admin, exec := runtimeRoleAdmin(t)
	role := freshRole("sk_app")
	exec(`CREATE ROLE ` + role + ` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`)
	migratePostgresForRuntimeTest(t, ctx, admin, role, "", "sk-safe-role-k1", "safe-role-secret-0123456789abcdef0123456789")
	if err := openRuntime(t, dsnAs(t, admin, role)); err != nil {
		t.Fatalf("the migrated runtime role was refused: %v", err)
	}

	owner, member, truncater := freshRole("sk_owner"), freshRole("sk_member"), freshRole("sk_trunc")
	for _, r := range []string{owner, member, truncater} {
		exec(`CREATE ROLE ` + r + ` LOGIN PASSWORD 'runtime'`)
		exec(`GRANT USAGE ON SCHEMA public TO ` + r)
		exec(`GRANT SELECT ON schema_migrations TO ` + r)
	}
	exec(`ALTER TABLE transcriptions OWNER TO ` + owner)
	exec(`GRANT ` + role + ` TO ` + member)
	exec(`GRANT TRUNCATE ON quick_notes TO ` + truncater)
	for name, dsn := range map[string]string{
		"migration role (owner of everything)": admin,
		"table owner":                          dsnAs(t, admin, owner),
		"member of another role":               dsnAs(t, admin, member),
		"TRUNCATE grantee":                     dsnAs(t, admin, truncater),
	} {
		if err := openRuntime(t, dsn); !errors.Is(err, ErrPostgresRuntimeRole) {
			t.Errorf("%s: started or failed for another reason: %v", name, err)
		}
	}

	// The runtime role reads and writes rows but cannot change the schema,
	// truncate, or change role.
	db, err := sql.Open("pgx", dsnAs(t, admin, role))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`SELECT count(*) FROM quick_notes`); err != nil {
		t.Fatalf("the runtime role cannot read its rows: %v", err)
	}
	replica, err := sql.Open("pgx", dsnAs(t, admin, role))
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	for index, pool := range []*sql.DB{db, replica} {
		guard, err := edgeauth.NewSQLReplayGuard(pool, "speechkit_edge_nonces", 10*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if guard.Seen(context.Background(), "primary", "shared-nonce") != (index == 1) {
			t.Fatalf("unexpected nonce admission on replica %d", index)
		}
	}
	for _, stmt := range []string{
		`CREATE TABLE escape (id int)`,
		`TRUNCATE quick_notes CASCADE`,
		`ALTER TABLE quick_notes ADD COLUMN escape int`,
		`DELETE FROM schema_migrations`,
		`SET ROLE ` + owner,
	} {
		if _, err := db.Exec(stmt); err == nil {
			t.Errorf("the runtime role may run %q", stmt)
		}
	}
}

// The privacy-scope check resolves the Postgres host once; pgx resolves it
// again for every connection. The dial check must see those later answers and
// literal IP dials, or a changed DNS record moves the history database to
// another network.
func TestPostgresDialCheckVetsAddressesResolvedOnConnect(t *testing.T) {
	refused := errors.New("address outside the privacy scope")
	for _, dsn := range []string{
		"host=localhost port=1 dbname=sk user=sk sslmode=disable connect_timeout=2",
		"host=127.0.0.1 port=1 dbname=sk user=sk sslmode=disable connect_timeout=2",
	} {
		_, err := NewPostgresStore(StoreConfig{
			PostgresDSN:       dsn,
			PostgresDialCheck: func(net.IP) error { return refused },
		})
		if !errors.Is(err, refused) {
			t.Fatalf("dsn %q: connect err = %v, want the dial check's refusal", dsn, err)
		}
	}
}

// ── Phase 1 Expand-Safe kombify_ctx & Runtime-Role Boundary Tests ────────────

func TestPostgresRLSTableInventoryComplete(t *testing.T) {
	dir := filepath.Join("migrations", "postgres")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read postgres migrations dir: %v", err)
	}
	createTableRe := regexp.MustCompile(`(?i)CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?(?:__SCHEMA__\.)?(?:"?([a-z0-9_]+)"?\.)?"?([a-z0-9_]+)"?`)
	discoveredMain := map[string]bool{
		"schema_migrations":              true,
		"schema_migration_operations":    true,
		"speechkit_edge_nonces":          true,
		"voice_agent_provider_resources": true,
	}
	discoveredCtx := map[string]bool{}

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		for _, m := range createTableRe.FindAllStringSubmatch(string(raw), -1) {
			schema := strings.ToLower(strings.TrimSpace(m[1]))
			table := strings.ToLower(strings.TrimSpace(m[2]))
			if table == "" {
				continue
			}
			if schema == "kombify_ctx" {
				discoveredCtx[table] = true
				continue
			}
			discoveredMain[table] = true
		}
	}

	for _, want := range []string{"keys", "role_class"} {
		if !discoveredCtx[want] {
			t.Errorf("expected kombify_ctx.%s to be created by postgres migrations", want)
		}
	}

	groups := []struct {
		name   string
		tables []string
	}{
		{"PostgresTenantTables", PostgresTenantTables},
		{"PostgresErasureProtocolTables", PostgresErasureProtocolTables},
		{"PostgresVoiceJournalTables", PostgresVoiceJournalTables},
		{"PostgresNonTenantTables", PostgresNonTenantTables},
	}

	classified := map[string]string{}
	for _, g := range groups {
		for _, tbl := range g.tables {
			if prev, dup := classified[tbl]; dup {
				t.Errorf("table %q classified in both %s and %s", tbl, prev, g.name)
			}
			classified[tbl] = g.name
			if !discoveredMain[tbl] {
				t.Errorf("table %q listed in %s was not found in Postgres migrations", tbl, g.name)
			}
		}
	}

	var missing []string
	for tbl := range discoveredMain {
		if _, ok := classified[tbl]; !ok {
			missing = append(missing, tbl)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("unclassified Postgres tables: %v", missing)
	}
	if len(discoveredMain) != 40 {
		t.Errorf("discovered main-schema tables = %d, want 40", len(discoveredMain))
	}
	if len(discoveredCtx) != 2 {
		t.Errorf("discovered kombify_ctx tables = %d, want 2", len(discoveredCtx))
	}
	if len(PostgresTenantTables) != 25 || len(PostgresErasureProtocolTables) != 2 || len(PostgresVoiceJournalTables) != 4 || len(PostgresNonTenantTables) != 9 {
		t.Errorf("unexpected partition counts: tenant=%d erasure=%d voice=%d nonTenant=%d",
			len(PostgresTenantTables), len(PostgresErasureProtocolTables), len(PostgresVoiceJournalTables), len(PostgresNonTenantTables))
	}
}

func TestPostgresMigration043KombifyCtxContract(t *testing.T) {
	sqlText := postgresMigration043
	for _, want := range []string{
		"SET LOCAL lock_timeout",
		"SET LOCAL statement_timeout",
		"CREATE SCHEMA IF NOT EXISTS kombify_ctx",
		"CREATE TABLE IF NOT EXISTS kombify_ctx.keys",
		"audiences  text[] NOT NULL",
		"key_audiences IS NULL",
		"CREATE TABLE IF NOT EXISTS kombify_ctx.role_class",
		"CREATE OR REPLACE FUNCTION kombify_ctx.verified_context()",
		"CREATE OR REPLACE FUNCTION kombify_ctx.subject()",
		"CREATE OR REPLACE FUNCTION kombify_ctx.org_id()",
		"CREATE OR REPLACE FUNCTION kombify_ctx.is_system_role()",
		"REVOKE ALL ON SCHEMA kombify_ctx FROM PUBLIC",
		"REVOKE ALL ON TABLE kombify_ctx.keys FROM PUBLIC",
		"REVOKE ALL ON TABLE kombify_ctx.role_class FROM PUBLIC",
	} {
		if !strings.Contains(sqlText, want) {
			t.Errorf("043_kombify_ctx_v1.sql missing required clause %q", want)
		}
	}
	uncommented := regexp.MustCompile(`(?m)--[^\n]*`).ReplaceAllString(sqlText, "")
	if regexp.MustCompile(`(?i)GRANT\s+[^;]*\bTO\s+PUBLIC\b`).MatchString(uncommented) {
		t.Errorf("043_kombify_ctx_v1.sql must never GRANT anything TO PUBLIC")
	}
}

func TestPostgresSchemaFloorPhase4ForcedRLS(t *testing.T) {
	// Phase 4 (B3 / D-2026-11-02-01): PostgresSchemaFloor moves to
	// postgres:045_tenant_rls_enforcement so a runtime-role server refuses a
	// schema below 045 (the FORCE RLS contract migration). Roll out only after
	// Phase 2 Cloud Run ships and the attended 045 migration succeeds on Prod.
	if PostgresSchemaFloor != "postgres:045_tenant_rls_enforcement" {
		t.Fatalf("PostgresSchemaFloor = %q, want postgres:045_tenant_rls_enforcement", PostgresSchemaFloor)
	}
	chain := postgresMigrations()
	if len(chain) == 0 {
		t.Fatal("postgresMigrations is empty")
	}
	last := chain[len(chain)-1]
	if last.version != "postgres:045_tenant_rls_enforcement" {
		t.Errorf("last migration = %q, want postgres:045_tenant_rls_enforcement", last.version)
	}
	if last.txRun == nil {
		t.Errorf("postgres:045_tenant_rls_enforcement must be registered via postgresLedgerTxMigration (txRun != nil)")
	}
	if PostgresSchemaFloor != last.version {
		t.Errorf("PostgresSchemaFloor %q != registered last migration %q", PostgresSchemaFloor, last.version)
	}
}

func TestPostgresMigration045TenantRLSContract(t *testing.T) {
	sqlText := postgresMigration045
	// migration-expand-lint requires a line-1 contract declaration naming the
	// 27 covered tables (PostgresForcedRLSTables).
	firstLine, _, _ := strings.Cut(sqlText, "\n")
	if !strings.HasPrefix(firstLine, "-- kombify:contract objects=") {
		t.Errorf("045_tenant_rls_enforcement.sql line 1 must declare -- kombify:contract objects=..., got %q", firstLine)
	}
	for _, tbl := range PostgresForcedRLSTables {
		if !strings.Contains(firstLine, tbl) {
			t.Errorf("045_tenant_rls_enforcement.sql contract header missing table %q", tbl)
		}
	}

	uncommented := regexp.MustCompile(`(?m)--[^\n]*`).ReplaceAllString(sqlText, "")

	for _, want := range []string{
		"SET LOCAL lock_timeout = '2000ms';",
		"SET LOCAL statement_timeout = '60000ms';",
		"IN ACCESS EXCLUSIVE MODE NOWAIT;",
		"REVOKE ALL ON TABLE %I.%I FROM PUBLIC",
	} {
		if !strings.Contains(uncommented, want) {
			t.Errorf("045_tenant_rls_enforcement.sql missing required clause %q", want)
		}
	}
	// M3: never use blanket REVOKE ALL ON ALL TABLES.
	if regexp.MustCompile(`(?i)REVOKE\s+ALL\s+ON\s+ALL\s+TABLES`).MatchString(uncommented) {
		t.Errorf("045_tenant_rls_enforcement.sql must revoke PUBLIC only on the 27 covered tables, not ALL TABLES")
	}
	if regexp.MustCompile(`(?i)GRANT\s+[^;]*\bTO\s+PUBLIC\b`).MatchString(uncommented) {
		t.Errorf("045_tenant_rls_enforcement.sql must never GRANT anything TO PUBLIC")
	}
	if regexp.MustCompile(`(?i)current_setting\s*\(`).MatchString(uncommented) {
		t.Errorf("045_tenant_rls_enforcement.sql must never call current_setting() directly")
	}
	if regexp.MustCompile(`(?i)app\.service_scope`).MatchString(uncommented) {
		t.Errorf("045_tenant_rls_enforcement.sql must never reference app.service_scope")
	}

	// M1: upfront LOCK TABLE ... IN ACCESS EXCLUSIVE MODE NOWAIT precedes all
	// REVOKE/ALTER/CREATE POLICY statements and locks all 27 covered tables in
	// deterministic parent-before-child FK-canonical order.
	lockMatch := regexp.MustCompile(`(?is)LOCK\s+TABLE\s+(.*?)\s+IN\s+ACCESS\s+EXCLUSIVE\s+MODE\s+NOWAIT\s*;`).FindStringSubmatchIndex(uncommented)
	if lockMatch == nil {
		t.Fatal("045_tenant_rls_enforcement.sql missing upfront LOCK TABLE ... IN ACCESS EXCLUSIVE MODE NOWAIT")
	}
	firstDDL := regexp.MustCompile(`(?i)\b(REVOKE|ALTER\s+TABLE|CREATE\s+POLICY)\b`).FindStringIndex(uncommented)
	if firstDDL == nil || lockMatch[1] > firstDDL[0] {
		t.Errorf("LOCK TABLE ... NOWAIT must appear before any REVOKE/ALTER TABLE/CREATE POLICY")
	}
	lockBody := uncommented[lockMatch[2]:lockMatch[3]]
	lockTables := []string{}
	lockIndex := map[string]int{}
	for _, raw := range strings.Split(lockBody, ",") {
		name := strings.TrimSpace(raw)
		name = strings.TrimPrefix(name, "__SCHEMA__.")
		if name == "" {
			continue
		}
		if _, dup := lockIndex[name]; dup {
			t.Errorf("duplicate table %q in LOCK TABLE", name)
		}
		lockIndex[name] = len(lockTables)
		lockTables = append(lockTables, name)
	}
	all27 := append(append([]string(nil), PostgresTenantTables...), PostgresErasureProtocolTables...)
	if len(lockTables) != len(all27) {
		t.Fatalf("LOCK TABLE lists %d tables, want %d", len(lockTables), len(all27))
	}
	for _, tbl := range all27 {
		if _, ok := lockIndex[tbl]; !ok {
			t.Errorf("LOCK TABLE missing covered table %q", tbl)
		}
	}
	// Verify every FK parent precedes its children in LOCK TABLE order.
	fkEdges := [][2]string{
		{"storage_scopes", "store_stats"},
		{"storage_scopes", "transcriptions"},
		{"storage_scopes", "quick_notes"},
		{"storage_scopes", "audio_assets"},
		{"storage_scopes", "user_dictionary_entries"},
		{"storage_scopes", "voice_agent_sessions"},
		{"storage_scopes", "notebooks"},
		{"storage_scopes", "customization_words"},
		{"storage_scopes", "customization_replacements"},
		{"storage_scopes", "customization_lexicons"},
		{"storage_scopes", "customization_rulesets"},
		{"storage_scopes", "recording_sessions"},
		{"notebooks", "recording_sessions"},
		{"transcriptions", "transcription_audio_assets"},
		{"audio_assets", "transcription_audio_assets"},
		{"quick_notes", "quick_note_audio_assets"},
		{"audio_assets", "quick_note_audio_assets"},
		{"voice_agent_sessions", "voice_agent_session_turns"},
		{"voice_agent_sessions", "voice_agent_session_summary_items"},
		{"recording_sessions", "recording_session_segments"},
		{"transcriptions", "recording_session_segments"},
		{"recording_sessions", "recording_session_notes"},
		{"recording_sessions", "recording_session_enhancements"},
		{"recording_sessions", "meeting_summary_batches"},
		{"recording_sessions", "recording_session_snapshots"},
		{"recording_sessions", "recording_session_imports"},
		{"recording_sessions", "recording_session_exports"},
	}
	for _, edge := range fkEdges {
		parentIdx, okP := lockIndex[edge[0]]
		childIdx, okC := lockIndex[edge[1]]
		if !okP || !okC || parentIdx >= childIdx {
			t.Errorf("FK lock order violation: parent %q (idx=%d) must precede child %q (idx=%d)", edge[0], parentIdx, edge[1], childIdx)
		}
	}

	// Verify all 27 tables are in the REVOKE PUBLIC block AND receive ENABLE+FORCE RLS.
	revokeMatch := regexp.MustCompile(`(?is)DO\s+\$revoke_public\$(.*?)\$revoke_public\$`).FindStringSubmatch(uncommented)
	if revokeMatch == nil {
		t.Fatal("missing $revoke_public$ block")
	}
	for _, tbl := range all27 {
		if !strings.Contains(revokeMatch[1], "'"+tbl+"'") {
			t.Errorf("$revoke_public$ block missing table %q", tbl)
		}
	}

	// Verify 0 of the 4 voice journal, 9 non-tenant, and kombify_ctx tables are
	// touched by LOCK/REVOKE/ALTER/CREATE POLICY in 045.
	untouched := append(append([]string(nil), PostgresVoiceJournalTables...), PostgresNonTenantTables...)
	untouched = append(untouched, "kombify_ctx.keys", "kombify_ctx.role_class")
	for _, tbl := range untouched {
		re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(tbl) + `\b`)
		if re.MatchString(uncommented) {
			t.Errorf("045_tenant_rls_enforcement.sql must leave exempted table %q completely untouched", tbl)
		}
	}

	// Verify direct + DO-loop ENABLE/FORCE RLS coverage across all 27 tables.
	directTables := []string{
		"storage_scopes",
		"audio_assets",
		"wakeword_activations",
		"subject_erasure_pending_files",
		"subject_erasure_fences",
	}
	for _, tbl := range directTables {
		for _, clause := range []string{
			"ALTER TABLE __SCHEMA__." + tbl + " ENABLE ROW LEVEL SECURITY;",
			"ALTER TABLE __SCHEMA__." + tbl + " FORCE ROW LEVEL SECURITY;",
		} {
			if !strings.Contains(uncommented, clause) {
				t.Errorf("045_tenant_rls_enforcement.sql missing %q", clause)
			}
		}
	}
	for _, tbl := range all27 {
		if !strings.Contains(uncommented, "__SCHEMA__."+tbl) && !strings.Contains(uncommented, "'"+tbl+"'") {
			t.Errorf("045_tenant_rls_enforcement.sql does not reference table %q", tbl)
		}
	}

	if strings.Contains(uncommented, `ESCAPE '\'`) {
		t.Errorf("045_tenant_rls_enforcement.sql must not rely on ESCAPE '\\' (standard_conforming_strings assumption); use left(..., 4) = 'org_' instead")
	}

	// B2: Verify storage_scopes 4-branch read + Group 3a/3b split.
	for _, want := range []string{
		"install:local|label:customization_key=default|label:customization_scope=builtin",
		"install:local|label:customization_key=default|label:customization_scope=app",
		`'{"customization_scope":"builtin","customization_key":"default"}'::jsonb`,
		`'{"customization_scope":"app","customization_key":"default"}'::jsonb`,
		`left(tenant_id, 4) = 'org_'`,
		`left(s.tenant_id, 4) = 'org_'`,
		"DO $scoped_private$",
		"DO $scoped_customization$",
		"_tenant_read",
		"_tenant_write",
		"_tenant_update",
		"_tenant_delete",
	} {
		if !strings.Contains(uncommented, want) {
			t.Errorf("045_tenant_rls_enforcement.sql missing B2 policy clause %q", want)
		}
	}
	privateMatch := regexp.MustCompile(`(?is)DO\s+\$scoped_private\$(.*?)\$scoped_private\$`).FindStringSubmatch(uncommented)
	customMatch := regexp.MustCompile(`(?is)DO\s+\$scoped_customization\$(.*?)\$scoped_customization\$`).FindStringSubmatch(uncommented)
	if privateMatch == nil || customMatch == nil {
		t.Fatal("missing $scoped_private$ or $scoped_customization$ block")
	}
	for _, tbl := range []string{"store_stats", "quick_notes", "user_dictionary_entries", "notebooks"} {
		if !strings.Contains(privateMatch[1], "'"+tbl+"'") {
			t.Errorf("Group 3a ($scoped_private$) missing %q", tbl)
		}
		if strings.Contains(customMatch[1], "'"+tbl+"'") {
			t.Errorf("Group 3b ($scoped_customization$) must not include private table %q", tbl)
		}
	}
	for _, tbl := range []string{"customization_words", "customization_replacements", "customization_lexicons", "customization_rulesets"} {
		if !strings.Contains(customMatch[1], "'"+tbl+"'") {
			t.Errorf("Group 3b ($scoped_customization$) missing %q", tbl)
		}
		if strings.Contains(privateMatch[1], "'"+tbl+"'") {
			t.Errorf("Group 3a ($scoped_private$) must not include customization table %q", tbl)
		}
	}

	// LOW: audio_assets drops redundant scope_id = 1 branch while preserving
	// parent EXISTS (transcriptions/quick_notes) + storage_scopes EXISTS.
	audioPolicyMatch := regexp.MustCompile(`(?is)CREATE\s+POLICY\s+audio_assets_tenant_rls(.*?);`).FindStringSubmatch(uncommented)
	if audioPolicyMatch == nil {
		t.Fatal("missing audio_assets_tenant_rls policy")
	}
	if strings.Contains(audioPolicyMatch[1], "scope_id = 1") {
		t.Errorf("audio_assets_tenant_rls must drop the redundant scope_id = 1 branch")
	}
	for _, want := range []string{
		"owner_kind = 'transcription'",
		"owner_kind = 'quick_note'",
		"EXISTS (SELECT 1 FROM __SCHEMA__.storage_scopes s WHERE s.id = audio_assets.scope_id)",
	} {
		if !strings.Contains(audioPolicyMatch[1], want) {
			t.Errorf("audio_assets_tenant_rls missing %q", want)
		}
	}

	// Verify EVERY kombify_ctx.{subject,org_id,is_system_role}() call is wrapped
	// in a scalar-subquery InitPlan `(SELECT kombify_ctx.<fn>())`.
	allCalls := regexp.MustCompile(`kombify_ctx\.(?:subject|org_id|is_system_role)\(\)`).FindAllStringIndex(uncommented, -1)
	if len(allCalls) == 0 {
		t.Fatal("expected kombify_ctx helper calls in 045_tenant_rls_enforcement.sql")
	}
	for _, loc := range allCalls {
		prefixStart := max(0, loc[0]-len("(SELECT "))
		prefix := uncommented[prefixStart:loc[0]]
		suffixEnd := min(len(uncommented), loc[1]+1)
		suffix := uncommented[loc[1]:suffixEnd]
		if prefix != "(SELECT " || suffix != ")" {
			t.Errorf("kombify_ctx call at offset %d not wrapped in scalar-subquery InitPlan: %q",
				loc[0], uncommented[prefixStart:suffixEnd])
		}
	}
}

func TestTenantRLSEnforcementStepOffline(t *testing.T) {
	ctx := context.Background()

	t.Run("self-hosted single-role owner skips key check and avoids self-revoke", func(t *testing.T) {
		var execs []string
		roleClasses := map[string]string{}
		sawPGJoin := false
		db := sql.OpenDB(&fakePGConnector{
			queryFn: func(query string, args []driver.NamedValue) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(query, "SELECT current_schema(), current_user"):
					return []string{"schema", "owner"}, [][]driver.Value{{"public", "selfhost_owner"}}, nil
				case strings.Contains(query, "to_regclass('kombify_ctx.role_class')"):
					return []string{"has_ctx", "current_user"}, [][]driver.Value{{true, "selfhost_owner"}}, nil
				case strings.Contains(query, "SELECT class FROM kombify_ctx.role_class"):
					return []string{"class"}, [][]driver.Value{{roleClasses[args[0].Value.(string)]}}, nil
				case strings.Contains(query, "FROM kombify_ctx.role_class rc"):
					if !strings.Contains(query, "JOIN pg_roles r ON r.rolname = rc.role_name") {
						return nil, nil, fmt.Errorf("role_class query missing pg_roles join: %s", query)
					}
					sawPGJoin = true
					return []string{"role_name"}, nil, nil
				default:
					return nil, nil, fmt.Errorf("unexpected query: %s", query)
				}
			},
			execFn: func(query string, args []driver.NamedValue) error {
				execs = append(execs, query)
				if strings.Contains(query, "INSERT INTO kombify_ctx.role_class") {
					roleClasses[args[0].Value.(string)] = args[1].Value.(string)
				}
				return nil
			},
		})
		defer func() { _ = db.Close() }()

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()

		if err := tenantRLSEnforcementStep("-- 045 SQL __SCHEMA__")(ctx, tx); err != nil {
			t.Fatalf("tenantRLSEnforcementStep(self-hosted): %v", err)
		}
		if !sawPGJoin {
			t.Fatal("expected live runtime-role lookup joining pg_roles")
		}
		if roleClasses["selfhost_owner"] != "system" {
			t.Fatalf("owner role_class = %q, want system", roleClasses["selfhost_owner"])
		}
		sawSQL := false
		for _, stmt := range execs {
			if strings.HasPrefix(stmt, "REVOKE ") {
				t.Errorf("self-hosted owner step emitted unexpected REVOKE: %q", stmt)
			}
			if stmt == `-- 045 SQL "public"` {
				sawSQL = true
			}
		}
		if !sawSQL {
			t.Fatalf("045 SQL was not executed: %v", execs)
		}
	})

	t.Run("custom runtime role fails if only speechkit_app is in audiences and passes once covered", func(t *testing.T) {
		const customRole = "sk_app_123"
		activeAudiences := map[string]bool{"speechkit_app": true}

		runStep := func() (error, []string, bool) {
			var execs []string
			var sawSQL bool
			roleClasses := map[string]string{}
			db := sql.OpenDB(&fakePGConnector{
				queryFn: func(query string, args []driver.NamedValue) ([]string, [][]driver.Value, error) {
					switch {
					case strings.Contains(query, "SELECT current_schema(), current_user"):
						return []string{"schema", "owner"}, [][]driver.Value{{"public", "speechkit_migrator"}}, nil
					case strings.Contains(query, "to_regclass('kombify_ctx.role_class')"):
						return []string{"has_ctx", "current_user"}, [][]driver.Value{{true, "speechkit_migrator"}}, nil
					case strings.Contains(query, "SELECT class FROM kombify_ctx.role_class"):
						return []string{"class"}, [][]driver.Value{{roleClasses[args[0].Value.(string)]}}, nil
					case strings.Contains(query, "FROM kombify_ctx.role_class rc"):
						if !strings.Contains(query, "JOIN pg_roles r ON r.rolname = rc.role_name") {
							return nil, nil, fmt.Errorf("role_class query missing pg_roles join: %s", query)
						}
						return []string{"role_name"}, [][]driver.Value{{customRole}}, nil
					case strings.Contains(query, "FROM kombify_ctx.keys"):
						if len(args) != 1 {
							return nil, nil, fmt.Errorf("expected role parameter in kombify_ctx.keys query, got %d args", len(args))
						}
						roleArg, _ := args[0].Value.(string)
						return []string{"exists"}, [][]driver.Value{{activeAudiences[roleArg]}}, nil
					default:
						return nil, nil, fmt.Errorf("unexpected query: %s", query)
					}
				},
				execFn: func(query string, args []driver.NamedValue) error {
					execs = append(execs, query)
					if strings.Contains(query, "INSERT INTO kombify_ctx.role_class") {
						roleClasses[args[0].Value.(string)] = args[1].Value.(string)
					}
					if strings.Contains(query, "045 SQL") {
						sawSQL = true
					}
					return nil
				},
			})
			defer func() { _ = db.Close() }()

			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()

			err = tenantRLSEnforcementStep("-- 045 SQL __SCHEMA__")(withMigrationRuntimeRole(ctx, customRole), tx)
			return err, execs, sawSQL
		}

		// Only 'speechkit_app' covered -> custom runtime role sk_app_123 MUST fail.
		err, _, sawSQL := runStep()
		if err == nil || !strings.Contains(err.Error(), customRole) || !strings.Contains(err.Error(), "sk-schema context-key --apply") {
			t.Fatalf("expected H2 refusal naming %s and sk-schema context-key --apply, got %v", customRole, err)
		}
		if sawSQL {
			t.Fatal("045 SQL must not execute when H2 prerequisite guard refuses")
		}

		// Once sk_app_123 is covered -> 045 succeeds and revokes subject_erasure_fences from sk_app_123.
		activeAudiences[customRole] = true
		err, execs, sawSQL := runStep()
		if err != nil {
			t.Fatalf("tenantRLSEnforcementStep after covering %s: %v", customRole, err)
		}
		if !sawSQL {
			t.Fatal("045 SQL was not executed after covering custom runtime role")
		}
		wantRevoke := `REVOKE ALL ON TABLE "public".subject_erasure_fences FROM "sk_app_123"`
		sawRevoke := false
		for _, stmt := range execs {
			if stmt == wantRevoke {
				sawRevoke = true
			}
		}
		if !sawRevoke {
			t.Fatalf("expected %q in execs, got %v", wantRevoke, execs)
		}
	})

	t.Run("hosted mode requires keys covering every live runtime role and revokes all of them", func(t *testing.T) {
		activeAudiences := map[string]bool{"speechkit_app": true}

		runMulti := func() (error, []string) {
			var execs []string
			roleClasses := map[string]string{}
			db := sql.OpenDB(&fakePGConnector{
				queryFn: func(query string, args []driver.NamedValue) ([]string, [][]driver.Value, error) {
					switch {
					case strings.Contains(query, "SELECT current_schema(), current_user"):
						return []string{"schema", "owner"}, [][]driver.Value{{"public", "speechkit_migrator"}}, nil
					case strings.Contains(query, "to_regclass('kombify_ctx.role_class')"):
						return []string{"has_ctx", "current_user"}, [][]driver.Value{{true, "speechkit_migrator"}}, nil
					case strings.Contains(query, "SELECT class FROM kombify_ctx.role_class"):
						return []string{"class"}, [][]driver.Value{{roleClasses[args[0].Value.(string)]}}, nil
					case strings.Contains(query, "FROM kombify_ctx.role_class rc"):
						return []string{"role_name"}, [][]driver.Value{{"sk_app_extra"}, {"speechkit_app"}}, nil
					case strings.Contains(query, "FROM kombify_ctx.keys"):
						roleArg, _ := args[0].Value.(string)
						return []string{"exists"}, [][]driver.Value{{activeAudiences[roleArg]}}, nil
					default:
						return nil, nil, fmt.Errorf("unexpected query: %s", query)
					}
				},
				execFn: func(query string, args []driver.NamedValue) error {
					execs = append(execs, query)
					if strings.Contains(query, "INSERT INTO kombify_ctx.role_class") {
						roleClasses[args[0].Value.(string)] = args[1].Value.(string)
					}
					return nil
				},
			})
			defer func() { _ = db.Close() }()

			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()

			err = tenantRLSEnforcementStep("-- 045 SQL __SCHEMA__")(withMigrationRuntimeRole(ctx, "speechkit_app"), tx)
			return err, execs
		}

		if err, _ := runMulti(); err == nil || !strings.Contains(err.Error(), "sk_app_extra") {
			t.Fatalf("expected H2 refusal naming uncovered live role sk_app_extra, got %v", err)
		}
		activeAudiences["sk_app_extra"] = true
		err, execs := runMulti()
		if err != nil {
			t.Fatalf("tenantRLSEnforcementStep with all live runtime roles covered: %v", err)
		}
		for _, want := range []string{
			`REVOKE ALL ON TABLE "public".subject_erasure_fences FROM "speechkit_app"`,
			`REVOKE ALL ON TABLE "public".subject_erasure_fences FROM "sk_app_extra"`,
		} {
			found := false
			for _, stmt := range execs {
				if stmt == want {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("expected %q in execs, got %v", want, execs)
			}
		}
	})
}

func TestDBContextTokenContextHelpers(t *testing.T) {
	ctx := context.Background()
	if got := DBContextTokenFromContext(ctx); got != "" {
		t.Fatalf("empty context returned token %q", got)
	}
	if DBContextTokenMalformed(ctx) {
		t.Fatal("empty context marked malformed")
	}
	ctx = WithDBContextToken(ctx, "  v1.k1.payload.sig  ")
	if got := DBContextTokenFromContext(ctx); got != "v1.k1.payload.sig" || DBContextTokenMalformed(ctx) {
		t.Fatalf("token = %q malformed=%v, want v1.k1.payload.sig / false", got, DBContextTokenMalformed(ctx))
	}
	overCtx := WithDBContextToken(context.Background(), strings.Repeat("a", maxDBContextTokenLen+1))
	if got := DBContextTokenFromContext(overCtx); got != "" || !DBContextTokenMalformed(overCtx) {
		t.Fatalf("oversized token = %q malformed=%v, want empty / true", got, DBContextTokenMalformed(overCtx))
	}
	malCtx := WithMalformedDBContextToken(context.Background())
	if got := DBContextTokenFromContext(malCtx); got != "" || !DBContextTokenMalformed(malCtx) {
		t.Fatalf("malformed marker = %q malformed=%v, want empty / true", got, DBContextTokenMalformed(malCtx))
	}

	alicePersonal := VerifiedDBContext{Subject: "alice", OrgID: "usr:alice"}
	for _, scope := range []speechstorage.Scope{
		{UserID: "alice"},
		{UserID: "alice", TenantID: "default"},
		{UserID: "alice", TenantID: "usr:alice"},
	} {
		sctx := speechstorage.WithScope(context.Background(), scope)
		if err := matchContextIdentity(sctx, alicePersonal); err != nil {
			t.Errorf("personal scope %+v rejected unexpectedly: %v", scope, err)
		}
	}

	aliceOrgA := VerifiedDBContext{Subject: "alice", OrgID: "org_a"}
	if err := matchContextIdentity(speechstorage.WithScope(context.Background(), speechstorage.Scope{UserID: "alice", TenantID: "org_a"}), aliceOrgA); err != nil {
		t.Errorf("matching org scope rejected: %v", err)
	}
	if err := matchContextIdentity(speechstorage.WithScope(context.Background(), speechstorage.Scope{UserID: "bob", TenantID: "org_a"}), aliceOrgA); !errors.Is(err, ErrDBContextMismatch) {
		t.Errorf("subject mismatch: got %v, want ErrDBContextMismatch", err)
	}
	if err := matchContextIdentity(speechstorage.WithScope(context.Background(), speechstorage.Scope{UserID: "alice", TenantID: "org_b"}), aliceOrgA); !errors.Is(err, ErrDBContextMismatch) {
		t.Errorf("org mismatch: got %v, want ErrDBContextMismatch", err)
	}
	if err := matchContextIdentity(speechstorage.WithScope(context.Background(), speechstorage.Scope{UserID: "alice", TenantID: "org_b"}), alicePersonal); !errors.Is(err, ErrDBContextMismatch) {
		t.Errorf("personal token vs explicit org scope: got %v, want ErrDBContextMismatch", err)
	}
}

func TestRuntimeRolePhase1ExpandVsEnforcedOffline(t *testing.T) {
	ctx := context.Background()

	// A second login is a boundary violation even if the primary DSN is safe.
	for _, name := range []string{"POSTGRES_DSN", "SPEECHKIT_POSTGRES_DSN", "SPEECHKIT_SYSTEM_POSTGRES_DSN",
		"SPEECHKIT_MIGRATION_POSTGRES_DSN", "SPEECHKIT_JOURNAL_POSTGRES_DSN", "SPEECHKIT_TURN_RIGHTS_DATABASE_DSN",
		"SPEECHKIT_DB_CONTEXT_KEY", "SPEECHKIT_DB_CONTEXT_SEED"} {
		t.Setenv(name, "")
	}
	for _, tc := range []struct {
		name              string
		serveOK, systemOK bool
	}{
		{"POSTGRES_DSN", true, false},
		{"SPEECHKIT_POSTGRES_DSN", true, false},
		{"SPEECHKIT_SYSTEM_POSTGRES_DSN", false, true},
		{"SPEECHKIT_MIGRATION_POSTGRES_DSN", false, false},
		{"SPEECHKIT_JOURNAL_POSTGRES_DSN", false, false},
		{"SPEECHKIT_TURN_RIGHTS_DATABASE_DSN", false, false},
		{"SPEECHKIT_DB_CONTEXT_KEY", false, false},
		{"SPEECHKIT_DB_CONTEXT_SEED", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const marker = "unexpected-mount-marker"
			t.Setenv(tc.name, marker)
			check := func(err, want error, allowed bool) {
				t.Helper()
				if (err == nil) != allowed || err != nil && (!errors.Is(err, want) ||
					!strings.Contains(err.Error(), tc.name) || strings.Contains(err.Error(), marker)) {
					t.Fatal("wrong process admission or unsafe diagnostic")
				}
			}
			check(CheckServingPostgresEnvironment(), ErrPostgresRuntimeRole, tc.serveOK)
			check(CheckSystemPostgresEnvironment(), ErrPostgresSystemRole, tc.systemOK)
		})
	}

	// Single-role self-hosted Postgres never requires DB context.
	selfHosted := &PostgresStore{sqlStore: &sqlStore{dialect: dialectPostgres}}
	if selfHosted.supportsDBContext() || selfHosted.shouldBindDBContext(ctx) {
		t.Fatal("single-role self-hosted Postgres must not require DB context")
	}
	if err := selfHosted.RunRetentionPass(); !errors.Is(err, ErrPostgresSystemRole) {
		t.Fatal("explicit cross-tenant retention needs the registered system role")
	}

	// Phase 1 expand-safe runtime role (PostgresEnforceDBContext == false):
	// - RunRetentionPass stays refused on runtime role;
	// - subject-rights guard does NOT block Phase 1 app.Store erasure;
	// - malformed present token STILL fails closed immediately;
	// - absent token is permitted and counted for Phase 2 observability.
	p1 := &PostgresStore{sqlStore: &sqlStore{dialect: dialectPostgres, postgresRuntimeRole: true, postgresEnforceDBContext: false}}
	if err := p1.RunRetentionPass(); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Errorf("Phase 1 RunRetentionPass on runtime role: got %v, want ErrPostgresRuntimeRole", err)
	}
	if err := p1.requireNonRuntimeForSubjectRights("DeleteSubject"); err != nil {
		t.Errorf("Phase 1 subject rights must remain enabled on runtime role: got %v", err)
	}
	if err := p1.withQuery(WithMalformedDBContextToken(ctx), true, func(sqlExecutor) error { return nil }); !errors.Is(err, ErrDBContextRejected) {
		t.Errorf("Phase 1 malformed token: got %v, want ErrDBContextRejected", err)
	}
	if err := p1.withQuery(ctx, true, func(sqlExecutor) error { return nil }); err != nil {
		t.Errorf("Phase 1 absent token must be allowed during expand rollout: got %v", err)
	}
	if stats := p1.DBContextStats(); stats.Absent != 1 || stats.Rejected != 1 || stats.Verified != 0 {
		t.Errorf("Phase 1 DBContextStats = %+v, want Absent=1 Rejected=1 Verified=0", stats)
	}

	// Phase 3 enforced runtime role (PostgresEnforceDBContext == true):
	// - absent token fails closed with ErrMissingDBContext;
	// - cross-tenant subject rights fail closed with ErrPostgresRuntimeRole;
	// - CloseStaleRecordingSessions is a no-op returning (0, nil).
	p3 := &PostgresStore{sqlStore: &sqlStore{dialect: dialectPostgres, postgresRuntimeRole: true, postgresEnforceDBContext: true}}
	if err := p3.withQuery(ctx, true, func(sqlExecutor) error { return nil }); !errors.Is(err, ErrMissingDBContext) {
		t.Errorf("Phase 3 absent token: got %v, want ErrMissingDBContext", err)
	}
	if _, err := p3.SubjectIDs(ctx); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Errorf("Phase 3 SubjectIDs: got %v, want ErrPostgresRuntimeRole", err)
	}
	if _, err := p3.CountSubject(ctx, "alice"); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Errorf("Phase 3 CountSubject: got %v, want ErrPostgresRuntimeRole", err)
	}
	if _, err := p3.DeleteSubject(ctx, "alice"); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Errorf("Phase 3 DeleteSubject: got %v, want ErrPostgresRuntimeRole", err)
	}
	if _, err := p3.PendingErasure(ctx, SubjectReference("alice")); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Errorf("Phase 3 PendingErasure: got %v, want ErrPostgresRuntimeRole", err)
	}
	if _, err := p3.ResumeErasure(ctx, SubjectReference("alice")); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Errorf("Phase 3 ResumeErasure: got %v, want ErrPostgresRuntimeRole", err)
	}
	if err := p3.ClearPendingWakeword(ctx, SubjectReference("alice"), []string{"a"}); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Errorf("Phase 3 ClearPendingWakeword: got %v, want ErrPostgresRuntimeRole", err)
	}
	if err := p3.FinishErasure(ctx, SubjectReference("alice")); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Errorf("Phase 3 FinishErasure: got %v, want ErrPostgresRuntimeRole", err)
	}
	if closed, err := p3.CloseStaleRecordingSessions(ctx, time.Now()); err != nil || closed != 0 {
		t.Errorf("Phase 3 CloseStaleRecordingSessions = (%d, %v), want (0, nil)", closed, err)
	}
}

// signTestDBContextToken signs a canonical v1 DB context token matching
// kombify-go-common/tenantdb and 043_kombify_ctx_v1.sql:
//
//	v1.<kid>.<base64url(json)>.<base64url(hmac-sha256)>
func signTestDBContextToken(keyID, secret, aud, sub, org string, ttl time.Duration) string {
	now := time.Now().Unix()
	payload := map[string]any{
		"sub": sub,
		"org": org,
		"aud": []string{aud},
		"iat": now,
		"exp": now + int64(ttl.Seconds()),
	}
	raw, _ := json.Marshal(payload)
	enc := base64.RawURLEncoding.EncodeToString(raw)
	unsigned := "v1." + keyID + "." + enc
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(unsigned))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return unsigned + "." + sig
}

func TestPostgresKombifyCtxPhase1VerificationAndRoles(t *testing.T) {
	ctx := context.Background()
	adminDSN, exec := runtimeRoleAdmin(t)
	appRole := freshRole("sk_app")
	sysRole := freshRole("sk_sys")
	exec(`CREATE ROLE ` + appRole + ` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`)
	exec(`CREATE ROLE ` + sysRole + ` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`)

	if err := migratePostgresForRuntimeTestErr(ctx, adminDSN, appRole, sysRole, "sk-p1-h2-k1", "phase1-h2-secret-0123456789abcdef0123456789"); err != nil {
		t.Fatalf("migratePostgresForRuntimeTest: %v", err)
	}

	adminDB, err := sql.Open("pgx", adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = adminDB.Close() }()

	// 0. Migration owner is registered as class = 'system' in kombify_ctx.role_class
	//    so legacy replay DML and post-045 backfill migrations satisfy FORCE RLS,
	//    while both AssertPostgresRuntimeRole and AssertPostgresSystemRole still
	//    reject the migration owner.
	var ownerRole, ownerClass string
	if err := adminDB.QueryRowContext(ctx, `SELECT current_user, COALESCE((SELECT class FROM kombify_ctx.role_class WHERE role_name = current_user), '')`).Scan(&ownerRole, &ownerClass); err != nil {
		t.Fatalf("read migration owner role_class: %v", err)
	}
	if ownerClass != "system" {
		t.Errorf("migration owner %q role_class = %q, want %q", ownerRole, ownerClass, "system")
	}
	if err := MigratePostgresWithRoles(ctx, adminDSN, appRole, sysRole); err != nil {
		t.Fatalf("idempotent re-run MigratePostgresWithRoles: %v", err)
	}

	// 1. kombify_ctx.keys rejects NULL or empty audiences.
	if _, err := adminDB.ExecContext(ctx, `INSERT INTO kombify_ctx.keys (key_id, secret, audiences) VALUES ('bad-null', convert_to('0123456789abcdef0123456789abcdef', 'UTF8'), NULL)`); err == nil {
		t.Error("kombify_ctx.keys accepted NULL audiences")
	}
	if _, err := adminDB.ExecContext(ctx, `INSERT INTO kombify_ctx.keys (key_id, secret, audiences) VALUES ('bad-empty', convert_to('0123456789abcdef0123456789abcdef', 'UTF8'), ARRAY[]::text[])`); err == nil {
		t.Error("kombify_ctx.keys accepted empty audiences")
	}

	// 2. Both runtime and system roles have EXECUTE on all 4 kombify_ctx functions
	//    and zero SELECT on kombify_ctx.keys.
	for _, role := range []string{appRole, sysRole} {
		var canReadKeys bool
		if err := adminDB.QueryRowContext(ctx, `SELECT has_table_privilege($1, 'kombify_ctx.keys', 'SELECT')`, role).Scan(&canReadKeys); err != nil {
			t.Fatal(err)
		}
		if canReadKeys {
			t.Errorf("role %s must NOT be able to read kombify_ctx.keys", role)
		}
		for _, fn := range []string{
			"kombify_ctx.verified_context()",
			"kombify_ctx.subject()",
			"kombify_ctx.org_id()",
			"kombify_ctx.is_system_role()",
		} {
			var canExec bool
			if err := adminDB.QueryRowContext(ctx, `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fn).Scan(&canExec); err != nil {
				t.Fatal(err)
			}
			if !canExec {
				t.Errorf("role %s missing EXECUTE on %s", role, fn)
			}
		}
	}

	// 3. grantKombifyCtxInTx refuses to silently flip an existing role's class.
	tx, err := adminDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := grantKombifyCtxInTx(ctx, tx, appRole, "system"); err == nil {
		t.Error("grantKombifyCtxInTx silently flipped runtime role to system")
	}
	_ = tx.Rollback()

	// 4. Register signing key and test Phase 1 runtime store + system store.
	const keyID = "sk-test-k1"
	const keySecret = "test-secret-0123456789abcdef0123456789abcdef"
	if err := RegisterPostgresContextKey(ctx, adminDB, keyID, []byte(keySecret), time.Now().UTC().Add(-time.Minute), time.Time{}, []string{appRole}); err != nil {
		t.Fatalf("RegisterPostgresContextKey: %v", err)
	}

	t.Setenv("APPDATA", t.TempDir())
	runtimeDSN := dsnAs(t, adminDSN, appRole)
	systemDSN := dsnAs(t, adminDSN, sysRole)

	runtimeStore, err := NewPostgresStore(StoreConfig{
		Backend:             "postgres",
		PostgresDSN:         runtimeDSN,
		PostgresRuntimeRole: true,
	})
	if err != nil {
		t.Fatalf("NewPostgresStore(runtime): %v", err)
	}
	defer func() { _ = runtimeStore.Close() }()

	// Absent token allowed in Phase 1 (PostgresEnforceDBContext == false) and counted.
	if _, err := runtimeStore.ListTranscriptions(ctx, ListOpts{}); err != nil {
		t.Fatalf("Phase 1 absent token query failed: %v", err)
	}
	// Valid 4-part token verified in Postgres.
	validTok := signTestDBContextToken(keyID, keySecret, appRole, "alice", "org_a", 5*time.Minute)
	aliceCtx := WithDBContextToken(speechstorage.WithScope(ctx, speechstorage.Scope{UserID: "alice", TenantID: "org_a"}), validTok)
	if _, err := runtimeStore.CreateTranscription(aliceCtx, "hello phase1", "en", "whisper", "base", 1000, 100, nil); err != nil {
		t.Fatalf("CreateTranscription with valid token: %v", err)
	}
	// Present forged, expired, wrong-audience, and mismatched tokens ALWAYS fail closed.
	for name, tok := range map[string]string{
		"forged":   signTestDBContextToken(keyID, "wrong-secret", appRole, "alice", "org_a", 5*time.Minute),
		"expired":  signTestDBContextToken(keyID, keySecret, appRole, "alice", "org_a", -2*time.Minute),
		"wrongAud": signTestDBContextToken(keyID, keySecret, "other_role", "alice", "org_a", 5*time.Minute),
	} {
		badCtx := WithDBContextToken(speechstorage.WithScope(ctx, speechstorage.Scope{UserID: "alice", TenantID: "org_a"}), tok)
		if _, err := runtimeStore.ListTranscriptions(badCtx, ListOpts{}); !errors.Is(err, ErrDBContextRejected) {
			t.Errorf("%s token: got %v, want ErrDBContextRejected", name, err)
		}
	}
	spoofCtx := speechstorage.WithScope(aliceCtx, speechstorage.Scope{UserID: "bob", TenantID: "org_b"})
	if _, err := runtimeStore.ListTranscriptions(spoofCtx, ListOpts{}); !errors.Is(err, ErrDBContextMismatch) {
		t.Errorf("mismatched scope: got %v, want ErrDBContextMismatch", err)
	}
	if stats := runtimeStore.DBContextStats(); stats.Verified < 1 || stats.Absent < 1 || stats.Rejected < 4 {
		t.Errorf("unexpected DBContextStats = %+v", stats)
	}

	// System store opens under system role, refuses runtime & owner; runtime store refuses system role.
	dataRoot := t.TempDir()
	systemStore, err := NewPostgresSystemStore(StoreConfig{Backend: "postgres", PostgresDSN: systemDSN, PostgresSystemRole: true, ContentDir: dataRoot})
	if err != nil {
		t.Fatalf("NewPostgresSystemStore: %v", err)
	}
	defer func() { _ = systemStore.Close() }()
	if roots := systemStore.ManagedFileRoots(); len(roots) != 2 || roots[0] != filepath.Join(dataRoot, "audio") || roots[1] != filepath.Join(dataRoot, "snapshots") {
		t.Errorf("systemStore ManagedFileRoots = %v, want audio/snapshots under %s", roots, dataRoot)
	}
	if err := AssertPostgresSystemRole(ctx, systemStore.DB()); err != nil {
		t.Errorf("AssertPostgresSystemRole on systemStore: %v", err)
	}
	if err := AssertPostgresSystemRole(ctx, runtimeStore.DB()); !errors.Is(err, ErrPostgresSystemRole) {
		t.Errorf("AssertPostgresSystemRole accepted runtimeStore: %v", err)
	}
	if err := AssertPostgresSystemRole(ctx, adminDB); !errors.Is(err, ErrPostgresSystemRole) {
		t.Errorf("AssertPostgresSystemRole accepted adminDB: %v", err)
	}
	if err := systemStore.RunRetentionPass(); err != nil {
		t.Fatalf("system RunRetentionPass: %v", err)
	}
	if err := openRuntime(t, systemDSN); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Errorf("runtime store accepted system role: %v", err)
	}
	if _, err := NewPostgresSystemStore(StoreConfig{Backend: "postgres", PostgresDSN: runtimeDSN, PostgresSystemRole: true}); !errors.Is(err, ErrPostgresSystemRole) {
		t.Errorf("system store accepted runtime role: %v", err)
	}
	if _, err := NewPostgresSystemStore(StoreConfig{Backend: "postgres", PostgresDSN: adminDSN, PostgresSystemRole: true}); !errors.Is(err, ErrPostgresSystemRole) {
		t.Errorf("system store accepted owner role: %v", err)
	}

	// Once a turn was really admitted, the used marker makes the system store
	// prove custody under its own read-only grants; the work path stays app-only.
	var databaseID string
	if err := adminDB.QueryRowContext(ctx, `SELECT id::text FROM voice_turn_database_identity`).Scan(&databaseID); err != nil {
		t.Fatal(err)
	}
	proofKey, proofSigner, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	prove := func(purpose, database string, age time.Duration) string {
		issued := time.Now().Add(-age).Unix()
		payload, err := json.Marshal(voiceTurnAdmission{
			Purpose: purpose, Issuer: "issuer", Audience: "audience", Environment: "test", Participant: "participant",
			Route: "https://participant.invalid", Schema: "postgres:031_voice_turn_receipts", DatabaseID: database,
			IssuedAt: issued, ExpiresAt: issued + 3600,
		})
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(proofSigner, payload))
	}
	// Custody outlives its admission window; work does not.
	custodyProof := prove("voice-turn-custody", databaseID, 48*time.Hour)
	voiceCfg := StoreConfig{
		Backend: "postgres", ContentDir: dataRoot,
		VoiceTurnCustodyProof: custodyProof, VoiceTurnAdmission: prove("voice-turn-work", databaseID, time.Minute),
		VoiceTurnAdmissionPublicKey: base64.RawURLEncoding.EncodeToString(proofKey),
		VoiceTurnEnvironment:        "test", VoiceTurnIssuer: "issuer", VoiceTurnAudience: "audience",
		VoiceTurnParticipant: "participant", VoiceTurnRoute: "https://participant.invalid",
		VoiceTurnSubjectReference: SubjectReference,
	}
	runtimeCfg, systemCfg := voiceCfg, voiceCfg
	runtimeCfg.PostgresDSN, runtimeCfg.PostgresRuntimeRole = runtimeDSN, true
	systemCfg.PostgresDSN = systemDSN
	systemCfg.VoiceTurnAdmission = "" // Custody must work without an active work admission.
	voiceRuntime, err := NewPostgresStore(runtimeCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = voiceRuntime.Close() }()
	voiceSystem, err := NewPostgresSystemStore(systemCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = voiceSystem.Close() }()
	if err := voiceRuntime.BeginVoiceTurn(ctx, "alice", "org_a", VoiceTurnReceipt{SessionID: "voice-1", TurnID: "voice-1:1", Status: "unknown"}); err != nil {
		t.Fatalf("BeginVoiceTurn as runtime: %v", err)
	}
	if _, err := voiceRuntime.CountSubject(ctx, "alice"); err != nil {
		t.Errorf("runtime custody with a used marker: %v", err)
	}
	if ids, err := voiceSystem.SubjectIDs(ctx); err != nil || len(ids) != 1 || ids[0] != "alice" {
		t.Errorf("system SubjectIDs with a used marker = %v, %v", ids, err)
	}
	if counts, err := voiceSystem.CountSubject(ctx, "alice"); err != nil || counts["transcriptions"] != 1 {
		t.Errorf("system CountSubject with a used marker = %v, %v", counts, err)
	}
	if export, err := voiceSystem.ExportSubject(ctx, "alice", 1<<20); err != nil || len(export.Tables) == 0 {
		t.Errorf("system ExportSubject with a used marker = %d tables, %v", len(export.Tables), err)
	}
	voiceSystem.voiceTurnAdmission = voiceCfg.VoiceTurnAdmission
	if err := voiceSystem.VoiceTurnAdmissionReady(ctx); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Errorf("system role admitted voice turn work: %v", err)
	}
	voiceSystem.voiceTurnAdmission = ""
	if _, err := voiceSystem.ListVoiceTurns(ctx, "alice", "org_a", "voice-1"); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Errorf("system role read voice turn receipts: %v", err)
	}

	// The store's configured mode never stands in for its connection's role.
	for name, c := range map[string]struct {
		db     *sql.DB
		system bool
		want   error
	}{
		"system mode on the runtime role": {voiceRuntime.db, true, ErrPostgresSystemRole},
		"system mode on the owner":        {adminDB, true, ErrPostgresSystemRole},
		"runtime mode on the system role": {voiceSystem.db, false, ErrPostgresRuntimeRole},
		"runtime mode on the owner":       {adminDB, false, ErrPostgresRuntimeRole},
	} {
		crossed := &sqlStore{
			db: c.db, dialect: dialectPostgres, postgresSystemRole: c.system, voiceTurnCustodyProof: custodyProof,
			voiceTurnAdmissionPublicKey: voiceCfg.VoiceTurnAdmissionPublicKey, voiceTurnEnvironment: "test", voiceTurnIssuer: "issuer",
			voiceTurnAudience: "audience", voiceTurnParticipant: "participant", voiceTurnRoute: "https://participant.invalid",
		}
		if err := crossed.unhandledVoiceTurnSubjects(ctx); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", name, err, c.want)
		}
	}

	for name, proof := range map[string]string{
		"missing":        "",
		"work purpose":   voiceCfg.VoiceTurnAdmission,
		"other database": prove("voice-turn-custody", "00000000-0000-0000-0000-000000000000", time.Minute),
		"broken":         custodyProof[:len(custodyProof)-8] + "AAAAAAAA",
	} {
		voiceSystem.voiceTurnCustodyProof = proof
		if _, err := voiceSystem.DeleteSubject(ctx, "alice"); err == nil {
			t.Errorf("system erasure accepted a %s custody proof", name)
		}
	}
	voiceSystem.voiceTurnCustodyProof = custodyProof
	for _, drift := range []struct{ apply, undo string }{
		{"GRANT INSERT ON voice_turn_feature_used TO " + sysRole, "REVOKE INSERT ON voice_turn_feature_used FROM " + sysRole},
		{"GRANT INSERT (id) ON voice_turn_feature_used TO " + sysRole, "REVOKE INSERT (id) ON voice_turn_feature_used FROM " + sysRole},
		{"GRANT UPDATE (id) ON voice_turn_feature_used TO " + sysRole, "REVOKE UPDATE (id) ON voice_turn_feature_used FROM " + sysRole},
		{"GRANT REFERENCES (id) ON voice_turn_feature_used TO " + sysRole, "REVOKE REFERENCES (id) ON voice_turn_feature_used FROM " + sysRole},
		{"GRANT DELETE ON voice_turn_feature_used TO " + sysRole, "REVOKE DELETE ON voice_turn_feature_used FROM " + sysRole},
		{"GRANT INSERT (id) ON voice_turn_database_identity TO " + sysRole, "REVOKE INSERT (id) ON voice_turn_database_identity FROM " + sysRole},
		{"GRANT UPDATE (id) ON voice_turn_database_identity TO " + sysRole, "REVOKE UPDATE (id) ON voice_turn_database_identity FROM " + sysRole},
		{"GRANT REFERENCES (id) ON voice_turn_database_identity TO " + sysRole, "REVOKE REFERENCES (id) ON voice_turn_database_identity FROM " + sysRole},
		{"GRANT SELECT ON voice_turn_receipts TO " + sysRole, "REVOKE SELECT ON voice_turn_receipts FROM " + sysRole},
		{"GRANT SELECT (owner_user_id) ON voice_turn_receipts TO " + sysRole, "REVOKE SELECT (owner_user_id) ON voice_turn_receipts FROM " + sysRole},
		{"ALTER TABLE voice_turn_receipts NO FORCE ROW LEVEL SECURITY", "ALTER TABLE voice_turn_receipts FORCE ROW LEVEL SECURITY"},
		{"CREATE POLICY extra ON voice_turn_receipts FOR SELECT USING (true)", "DROP POLICY extra ON voice_turn_receipts"},
	} {
		exec(drift.apply)
		if _, err := voiceSystem.CountSubject(ctx, "alice"); err == nil {
			t.Errorf("system custody accepted drift: %s", drift.apply)
		}
		exec(drift.undo)
	}
	// A column grant can add effective rights without a table-level grant.
	for _, privilege := range []string{
		"UPDATE (id) ON voice_turn_feature_used",
		"REFERENCES (id) ON voice_turn_feature_used",
		"INSERT (id) ON voice_turn_database_identity",
		"UPDATE (id) ON voice_turn_database_identity",
		"REFERENCES (id) ON voice_turn_database_identity",
	} {
		exec("GRANT " + privilege + " TO " + appRole)
		if err := voiceRuntime.VoiceTurnAdmissionReady(ctx); err == nil {
			t.Errorf("runtime work accepted an extra privilege: %s", privilege)
		}
		exec("REVOKE " + privilege + " FROM " + appRole)
	}
	// The app's own check still requires its INSERT on the marker.
	exec("REVOKE INSERT ON voice_turn_feature_used FROM " + appRole)
	if err := voiceRuntime.VoiceTurnAdmissionReady(ctx); err == nil {
		t.Error("runtime admitted voice turn work without INSERT on the marker")
	}
	exec("GRANT INSERT ON voice_turn_feature_used TO " + appRole)
	if err := voiceRuntime.VoiceTurnAdmissionReady(ctx); err != nil {
		t.Errorf("runtime voice turn work after restoring its grant: %v", err)
	}
	if result, err := voiceSystem.DeleteSubject(ctx, "alice"); err != nil || result.Rows["transcriptions"]+result.Rows["scoped_rows"] == 0 {
		t.Errorf("system DeleteSubject with a used marker = %+v, %v", result, err)
	}
	// The receipt stays with its own participant.
	var receipts int
	if err := adminDB.QueryRowContext(ctx, `SELECT count(*) FROM voice_turn_receipts`).Scan(&receipts); err != nil || receipts != 1 {
		t.Errorf("voice turn receipts after the system erasure = %d, %v, want 1", receipts, err)
	}

	// A missing or unreadable class must not authorize a serving connection.
	exec("REVOKE SELECT ON kombify_ctx.role_class FROM " + appRole)
	if err := AssertPostgresRuntimeRole(ctx, runtimeStore.DB()); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Fatalf("runtime with unreadable class: %v", err)
	}
	exec("GRANT SELECT ON kombify_ctx.role_class TO " + appRole)
	if _, err := adminDB.ExecContext(ctx, "DELETE FROM kombify_ctx.role_class WHERE role_name = $1", appRole); err != nil {
		t.Fatal(err)
	}
	if err := AssertPostgresRuntimeRole(ctx, runtimeStore.DB()); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Fatalf("unregistered runtime: %v", err)
	}
	if _, err := adminDB.ExecContext(ctx, "INSERT INTO kombify_ctx.role_class (role_name, class) VALUES ($1, 'runtime')", appRole); err != nil {
		t.Fatal(err)
	}
	// Exercise column grants, which table-only privilege checks miss.
	for _, privilege := range []string{"UPDATE (class) ON kombify_ctx.role_class", "INSERT (key_id) ON kombify_ctx.keys", "DELETE ON kombify_ctx.keys"} {
		exec("GRANT " + privilege + " TO " + appRole)
		if err := AssertPostgresRuntimeRole(ctx, runtimeStore.DB()); !errors.Is(err, ErrPostgresRuntimeRole) {
			t.Fatalf("runtime with %s: %v", privilege, err)
		}
		exec("REVOKE " + privilege + " FROM " + appRole)
		if err := AssertPostgresRuntimeRole(ctx, runtimeStore.DB()); err != nil {
			t.Fatalf("runtime after revoking %s: %v", privilege, err)
		}
	}
	exec("GRANT SELECT (owner_user_id) ON voice_execution_attempts TO " + sysRole)
	if err := AssertPostgresSystemRole(ctx, systemStore.DB()); !errors.Is(err, ErrPostgresSystemRole) {
		t.Fatalf("system role with isolated journal column: %v", err)
	}
	exec("REVOKE SELECT (owner_user_id) ON voice_execution_attempts FROM " + sysRole)
	if err := AssertPostgresSystemRole(ctx, systemStore.DB()); err != nil {
		t.Fatalf("system role after revoking journal access: %v", err)
	}

	// 5. Phase 4 boot guarantee: hosted runtime role holds zero effective
	//    privileges on subject_erasure_fences (table, PG18 MAINTAIN, column,
	//    and PUBLIC grants), re-accepts after revoke, while speechkit_system
	//    retains legitimate DSAR erasure access throughout.
	if err := openRuntime(t, runtimeDSN); err != nil {
		t.Fatalf("runtime store refused clean post-045 role: %v", err)
	}
	for _, tc := range []struct {
		name   string
		grant  string
		revoke string
	}{
		{
			name:   "direct table SELECT",
			grant:  `GRANT SELECT ON TABLE subject_erasure_fences TO ` + appRole,
			revoke: `REVOKE SELECT ON TABLE subject_erasure_fences FROM ` + appRole,
		},
		{
			name:   "direct PG18 table MAINTAIN",
			grant:  `GRANT MAINTAIN ON TABLE subject_erasure_fences TO ` + appRole,
			revoke: `REVOKE MAINTAIN ON TABLE subject_erasure_fences FROM ` + appRole,
		},
		{
			name:   "direct column SELECT",
			grant:  `GRANT SELECT (subject) ON TABLE subject_erasure_fences TO ` + appRole,
			revoke: `REVOKE SELECT (subject) ON TABLE subject_erasure_fences FROM ` + appRole,
		},
		{
			name:   "direct column UPDATE",
			grant:  `GRANT UPDATE (created_at) ON TABLE subject_erasure_fences TO ` + appRole,
			revoke: `REVOKE UPDATE (created_at) ON TABLE subject_erasure_fences FROM ` + appRole,
		},
		{
			name:   "PUBLIC table REFERENCES",
			grant:  `GRANT REFERENCES ON TABLE subject_erasure_fences TO PUBLIC`,
			revoke: `REVOKE REFERENCES ON TABLE subject_erasure_fences FROM PUBLIC`,
		},
		{
			name:   "PUBLIC column SELECT",
			grant:  `GRANT SELECT (subject_ref) ON TABLE subject_erasure_fences TO PUBLIC`,
			revoke: `REVOKE SELECT (subject_ref) ON TABLE subject_erasure_fences FROM PUBLIC`,
		},
	} {
		t.Run("erasure_fence_privilege/"+tc.name, func(t *testing.T) {
			if _, err := adminDB.ExecContext(ctx, tc.grant); err != nil {
				t.Fatalf("grant %s: %v", tc.name, err)
			}
			revoked := false
			t.Cleanup(func() {
				if revoked {
					return
				}
				if _, err := adminDB.ExecContext(ctx, tc.revoke); err != nil {
					t.Errorf("cleanup revoke %s: %v", tc.name, err)
				}
			})

			err := openRuntime(t, runtimeDSN)
			if !errors.Is(err, ErrPostgresRuntimeRole) || !strings.Contains(err.Error(), "subject_erasure_fences") {
				t.Fatalf("openRuntime after %s: got %v, want ErrPostgresRuntimeRole naming subject_erasure_fences", tc.name, err)
			}
			if err := AssertPostgresSystemRole(ctx, systemStore.DB()); err != nil {
				t.Fatalf("AssertPostgresSystemRole affected by %s: %v", tc.name, err)
			}
			if _, err := adminDB.ExecContext(ctx, tc.revoke); err != nil {
				t.Fatalf("revoke %s: %v", tc.name, err)
			}
			revoked = true
			if err := openRuntime(t, runtimeDSN); err != nil {
				t.Fatalf("openRuntime after revoking %s: %v", tc.name, err)
			}
			if err := AssertPostgresSystemRole(ctx, systemStore.DB()); err != nil {
				t.Fatalf("AssertPostgresSystemRole after revoking %s: %v", tc.name, err)
			}
		})
	}
}

type runtimeRoleWrapperStub struct {
	runtime bool
}

func (r runtimeRoleWrapperStub) IsPostgresRuntimeRole() bool { return r.runtime }

func TestDBContextHelpersAndStoreClassification(t *testing.T) {
	for _, err := range []error{
		ErrMissingDBContext,
		ErrDBContextRejected,
		ErrDBContextMismatch,
		fmt.Errorf("wrapped: %w", ErrDBContextRejected),
	} {
		if !IsDBContextError(err) {
			t.Errorf("IsDBContextError(%v) = false, want true", err)
		}
	}
	if IsDBContextError(nil) || IsDBContextError(errors.New("disk full")) {
		t.Errorf("IsDBContextError returned true for non-context error")
	}
	if IsPostgresRuntimeStore(nil) {
		t.Errorf("IsPostgresRuntimeStore(nil) = true, want false")
	}
	runtimeFake := &PostgresStore{sqlStore: &sqlStore{postgresRuntimeRole: true}}
	systemFake := &PostgresStore{sqlStore: &sqlStore{postgresSystemRole: true}}
	if !IsPostgresRuntimeStore(runtimeFake) {
		t.Errorf("IsPostgresRuntimeStore(runtime) = false, want true")
	}
	if IsPostgresRuntimeStore(systemFake) {
		t.Errorf("IsPostgresRuntimeStore(system) = true, want false")
	}
	if !IsPostgresRuntimeStore(runtimeRoleWrapperStub{runtime: true}) {
		t.Errorf("IsPostgresRuntimeStore(wrapper true) = false, want true")
	}
	if IsPostgresRuntimeStore(runtimeRoleWrapperStub{runtime: false}) {
		t.Errorf("IsPostgresRuntimeStore(wrapper false) = true, want false")
	}
}

type recordingExecContexter struct {
	scopeIDs []int64
}

func (r *recordingExecContexter) ExecContext(_ context.Context, _ string, args ...any) (sql.Result, error) {
	if len(args) > 0 {
		if id, ok := args[0].(int64); ok {
			r.scopeIDs = append(r.scopeIDs, id)
		}
	}
	return nil, nil
}

func TestKombifyCtxGrantStatementsOwnerSelfRevokeGuard(t *testing.T) {
	ownerStmts := kombifyCtxGrantStatements("sk_owner", "system", true)
	for _, stmt := range ownerStmts {
		if strings.HasPrefix(stmt, "REVOKE ") {
			t.Errorf("owner system grants must never emit self-revoke: %q", stmt)
		}
	}
	wantOwnerGrants := []string{
		`GRANT USAGE ON SCHEMA kombify_ctx TO "sk_owner"`,
		`GRANT SELECT ON TABLE kombify_ctx.role_class TO "sk_owner"`,
		`GRANT EXECUTE ON FUNCTION kombify_ctx.is_system_role() TO "sk_owner"`,
		`GRANT EXECUTE ON FUNCTION kombify_ctx.verified_context() TO "sk_owner"`,
		`GRANT EXECUTE ON FUNCTION kombify_ctx.subject() TO "sk_owner"`,
		`GRANT EXECUTE ON FUNCTION kombify_ctx.org_id() TO "sk_owner"`,
	}
	if len(ownerStmts) != len(wantOwnerGrants) {
		t.Fatalf("owner system statements = %d, want %d: %v", len(ownerStmts), len(wantOwnerGrants), ownerStmts)
	}
	for i, want := range wantOwnerGrants {
		if ownerStmts[i] != want {
			t.Errorf("ownerStmts[%d] = %q, want %q", i, ownerStmts[i], want)
		}
	}

	for _, tc := range []struct {
		name    string
		role    string
		class   string
		isOwner bool
	}{
		{"runtime role", "sk_app", "runtime", false},
		{"separate system role", "sk_sys", "system", false},
		{"owner with non-system class", "sk_owner", "runtime", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stmts := kombifyCtxGrantStatements(tc.role, tc.class, tc.isOwner)
			quoted := quotePGIdent(tc.role)
			if len(stmts) != 8 {
				t.Fatalf("statements = %d, want 8: %v", len(stmts), stmts)
			}
			if stmts[0] != `REVOKE ALL ON TABLE kombify_ctx.keys FROM `+quoted {
				t.Errorf("stmts[0] = %q, want keys revoke", stmts[0])
			}
			if stmts[1] != `REVOKE ALL ON TABLE kombify_ctx.role_class FROM `+quoted {
				t.Errorf("stmts[1] = %q, want role_class revoke", stmts[1])
			}
		})
	}
}

func TestPre045ExpandSafeScopeLookupAndStatsSkip(t *testing.T) {
	ctx := context.Background()

	// 1. ensurePostgresScopeID resolves an existing read-only install:local row
	//    via SELECT first without executing INSERT ... ON CONFLICT DO UPDATE on
	//    storage_scopes or writing store_stats.
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory db: %v", err)
	}
	defer func() { _ = db.Close() }()
	for _, ddl := range []string{
		`CREATE TABLE storage_scopes (id INTEGER PRIMARY KEY, scope_key TEXT UNIQUE NOT NULL)`,
		`INSERT INTO storage_scopes (id, scope_key) VALUES (1, 'install:local')`,
		`CREATE TRIGGER deny_scope_insert BEFORE INSERT ON storage_scopes BEGIN SELECT RAISE(ABORT, 'storage_scopes is read-only'); END`,
		`CREATE TRIGGER deny_scope_update BEFORE UPDATE ON storage_scopes BEGIN SELECT RAISE(ABORT, 'storage_scopes is read-only'); END`,
	} {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("setup %q: %v", ddl, err)
		}
	}
	gotID, err := ensurePostgresScopeID(ctx, db, legacySharedScope)
	if err != nil {
		t.Fatalf("ensurePostgresScopeID(install:local) failed on read-only sentinel: %v", err)
	}
	if gotID != 1 {
		t.Fatalf("ensurePostgresScopeID(install:local) = %d, want 1", gotID)
	}

	// 2. refreshScopeStats skips sentinel scope_id = 1 under runtime-role Postgres
	//    while still refreshing tenant scopes and preserving id = 1 refreshes for
	//    system-role, self-hosted owner Postgres, and SQLite stores.
	runtimeStore := &sqlStore{dialect: dialectPostgres, postgresRuntimeRole: true}
	rec := &recordingExecContexter{}
	if err := runtimeStore.refreshScopeStats(ctx, rec, scopeSet{own: 7, ids: []int64{7, 1}}); err != nil {
		t.Fatalf("runtime refreshScopeStats({7,1}): %v", err)
	}
	if len(rec.scopeIDs) != 1 || rec.scopeIDs[0] != 7 {
		t.Fatalf("runtime refreshScopeStats({7,1}) refreshed %v, want [7]", rec.scopeIDs)
	}
	rec = &recordingExecContexter{}
	if err := runtimeStore.refreshScopeStats(ctx, rec, scopeSet{own: 1, ids: []int64{1}}); err != nil {
		t.Fatalf("runtime refreshScopeStats({1}): %v", err)
	}
	if len(rec.scopeIDs) != 0 {
		t.Fatalf("runtime refreshScopeStats({1}) refreshed %v, want []", rec.scopeIDs)
	}

	for _, tc := range []struct {
		name  string
		store *sqlStore
	}{
		{"system-role postgres", &sqlStore{dialect: dialectPostgres, postgresSystemRole: true}},
		{"self-hosted owner postgres", &sqlStore{dialect: dialectPostgres}},
		{"sqlite", &sqlStore{dialect: dialectSQLite}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &recordingExecContexter{}
			if err := tc.store.refreshScopeStats(ctx, r, scopeSet{own: 1, ids: []int64{1}}); err != nil {
				t.Fatalf("refreshScopeStats({1}): %v", err)
			}
			if len(r.scopeIDs) != 1 || r.scopeIDs[0] != 1 {
				t.Fatalf("refreshScopeStats({1}) refreshed %v, want [1]", r.scopeIDs)
			}
		})
	}
}

type fakePGQueryFunc func(query string, args []driver.NamedValue) ([]string, [][]driver.Value, error)
type fakePGExecFunc func(query string, args []driver.NamedValue) error

type fakePGConnector struct {
	queryFn fakePGQueryFunc
	execFn  fakePGExecFunc
}

func (c *fakePGConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakePGConn{queryFn: c.queryFn, execFn: c.execFn}, nil
}

func (c *fakePGConnector) Driver() driver.Driver { return fakePGDriver{} }

type fakePGDriver struct{}

func (fakePGDriver) Open(string) (driver.Conn, error) { return nil, errors.New("use OpenDB") }

type fakePGConn struct {
	queryFn fakePGQueryFunc
	execFn  fakePGExecFunc
}

func (c *fakePGConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not implemented") }
func (c *fakePGConn) Close() error                        { return nil }
func (c *fakePGConn) Begin() (driver.Tx, error)           { return fakePGTx{}, nil }
func (c *fakePGConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return fakePGTx{}, nil
}

func (c *fakePGConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.execFn != nil {
		if err := c.execFn(query, args); err != nil {
			return nil, err
		}
	}
	return driver.RowsAffected(1), nil
}

func (c *fakePGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.queryFn == nil {
		return &fakePGRows{}, nil
	}
	cols, rows, err := c.queryFn(query, args)
	if err != nil {
		return nil, err
	}
	return &fakePGRows{cols: cols, rows: rows}, nil
}

type fakePGTx struct{}

func (fakePGTx) Commit() error   { return nil }
func (fakePGTx) Rollback() error { return nil }

type fakePGRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *fakePGRows) Columns() []string { return r.cols }
func (r *fakePGRows) Close() error      { return nil }
func (r *fakePGRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

// forcedRLSCompliantRows returns the 27 forced-RLS rows (one per
// PostgresForcedRLSTables table) in the compliant state: present, RLS enabled,
// FORCE RLS enabled, and owned by a role other than the connected one. Column
// order matches checkPostgresForcedRLS: name, present, rls, force, owned.
func forcedRLSCompliantRows() [][]driver.Value {
	rows := make([][]driver.Value, 0, len(PostgresForcedRLSTables))
	for _, name := range PostgresForcedRLSTables {
		rows = append(rows, []driver.Value{name, true, true, true, false})
	}
	return rows
}

// forcedRLSOverrideRows returns compliant rows except for table, whose row is
// replaced with the given (present, rls, force, owned) tuple. It fails the test
// if table is not one of the 27 forced-RLS tables.
func forcedRLSOverrideRows(t *testing.T, table string, present, rls, force, owned bool) [][]driver.Value {
	t.Helper()
	found := false
	rows := make([][]driver.Value, 0, len(PostgresForcedRLSTables))
	for _, name := range PostgresForcedRLSTables {
		if name == table {
			found = true
			rows = append(rows, []driver.Value{name, present, rls, force, owned})
			continue
		}
		rows = append(rows, []driver.Value{name, true, true, true, false})
	}
	if !found {
		t.Fatalf("override table %q is not in PostgresForcedRLSTables", table)
	}
	return rows
}

func TestMigrationOwnerSystemRoleRegistrationOffline(t *testing.T) {
	ctx := context.Background()

	t.Run("pre-043 database is a no-op", func(t *testing.T) {
		var execs []string
		db := sql.OpenDB(&fakePGConnector{
			queryFn: func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
				if strings.Contains(query, "to_regclass('kombify_ctx.role_class')") {
					return []string{"has_ctx", "current_user"}, [][]driver.Value{{false, "speechkit_migrator"}}, nil
				}
				return nil, nil, fmt.Errorf("unexpected query: %s", query)
			},
			execFn: func(query string, _ []driver.NamedValue) error {
				execs = append(execs, query)
				return nil
			},
		})
		defer func() { _ = db.Close() }()

		if err := ensurePostgresMigrationOwnerSystemRole(ctx, db); err != nil {
			t.Fatalf("ensurePostgresMigrationOwnerSystemRole(pre-043): %v", err)
		}
		if len(execs) != 0 {
			t.Fatalf("pre-043 executed unexpected statements: %v", execs)
		}
	})

	t.Run("post-043 registers migration owner as system without self-revoke", func(t *testing.T) {
		var mu sync.Mutex
		var execs []string
		roleClasses := map[string]string{}
		db := sql.OpenDB(&fakePGConnector{
			queryFn: func(query string, args []driver.NamedValue) ([]string, [][]driver.Value, error) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.Contains(query, "to_regclass('kombify_ctx.role_class')"):
					return []string{"has_ctx", "current_user"}, [][]driver.Value{{true, "speechkit_migrator"}}, nil
				case strings.Contains(query, "SELECT class FROM kombify_ctx.role_class"):
					role := args[0].Value.(string)
					return []string{"class"}, [][]driver.Value{{roleClasses[role]}}, nil
				default:
					return nil, nil, fmt.Errorf("unexpected query: %s", query)
				}
			},
			execFn: func(query string, args []driver.NamedValue) error {
				mu.Lock()
				defer mu.Unlock()
				execs = append(execs, query)
				if strings.Contains(query, "INSERT INTO kombify_ctx.role_class") {
					role := args[0].Value.(string)
					class := args[1].Value.(string)
					if _, exists := roleClasses[role]; !exists {
						roleClasses[role] = class
					}
				}
				return nil
			},
		})
		defer func() { _ = db.Close() }()

		if err := ensurePostgresMigrationOwnerSystemRole(ctx, db); err != nil {
			t.Fatalf("ensurePostgresMigrationOwnerSystemRole: %v", err)
		}
		if got := roleClasses["speechkit_migrator"]; got != "system" {
			t.Fatalf("registered role_class[speechkit_migrator] = %q, want %q", got, "system")
		}
		wantGrants := kombifyCtxGrantStatements("speechkit_migrator", "system", true)
		if len(execs) != len(wantGrants)+1 {
			t.Fatalf("exec count = %d, want %d: %v", len(execs), len(wantGrants)+1, execs)
		}
		for i, want := range wantGrants {
			if execs[i] != want {
				t.Errorf("exec[%d] = %q, want %q", i, execs[i], want)
			}
			if strings.HasPrefix(execs[i], "REVOKE ") {
				t.Errorf("migration owner registration emitted self-revoke: %q", execs[i])
			}
		}
	})

	t.Run("kombifyCtxStep registers migration owner as system and runtime role as runtime", func(t *testing.T) {
		var mu sync.Mutex
		var execs []string
		roleClasses := map[string]string{}
		db := sql.OpenDB(&fakePGConnector{
			queryFn: func(query string, args []driver.NamedValue) ([]string, [][]driver.Value, error) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.TrimSpace(query) == "SELECT current_user":
					return []string{"current_user"}, [][]driver.Value{{"speechkit_migrator"}}, nil
				case strings.Contains(query, "to_regclass('kombify_ctx.role_class')"):
					return []string{"has_ctx", "current_user"}, [][]driver.Value{{true, "speechkit_migrator"}}, nil
				case strings.Contains(query, "FROM pg_catalog.pg_roles"):
					return []string{"exists"}, [][]driver.Value{{true}}, nil
				case strings.Contains(query, "SELECT class FROM kombify_ctx.role_class"):
					role := args[0].Value.(string)
					return []string{"class"}, [][]driver.Value{{roleClasses[role]}}, nil
				default:
					return nil, nil, fmt.Errorf("unexpected query: %s", query)
				}
			},
			execFn: func(query string, args []driver.NamedValue) error {
				mu.Lock()
				defer mu.Unlock()
				execs = append(execs, query)
				if strings.Contains(query, "INSERT INTO kombify_ctx.role_class") {
					role := args[0].Value.(string)
					class := args[1].Value.(string)
					if _, exists := roleClasses[role]; !exists {
						roleClasses[role] = class
					}
				}
				return nil
			},
		})
		defer func() { _ = db.Close() }()

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()

		step := kombifyCtxStep("-- 043 stub")
		if err := step(withMigrationRuntimeRole(ctx, "speechkit_app"), tx); err != nil {
			t.Fatalf("kombifyCtxStep: %v", err)
		}
		if roleClasses["speechkit_migrator"] != "system" {
			t.Errorf("role_class[speechkit_migrator] = %q, want system", roleClasses["speechkit_migrator"])
		}
		if roleClasses["speechkit_app"] != "runtime" {
			t.Errorf("role_class[speechkit_app] = %q, want runtime", roleClasses["speechkit_app"])
		}
		for _, stmt := range execs {
			if strings.HasPrefix(stmt, "REVOKE ") && strings.Contains(stmt, `"speechkit_migrator"`) {
				t.Errorf("kombifyCtxStep emitted self-revoke for migration owner: %q", stmt)
			}
		}
	})

	t.Run("refuses to flip migration owner from runtime to system", func(t *testing.T) {
		db := sql.OpenDB(&fakePGConnector{
			queryFn: func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(query, "to_regclass('kombify_ctx.role_class')"):
					return []string{"has_ctx", "current_user"}, [][]driver.Value{{true, "speechkit_migrator"}}, nil
				case strings.Contains(query, "SELECT class FROM kombify_ctx.role_class"):
					return []string{"class"}, [][]driver.Value{{"runtime"}}, nil
				default:
					return nil, nil, fmt.Errorf("unexpected query: %s", query)
				}
			},
		})
		defer func() { _ = db.Close() }()

		err := ensurePostgresMigrationOwnerSystemRole(ctx, db)
		if err == nil || !strings.Contains(err.Error(), "refusing to change") {
			t.Fatalf("expected class-flip refusal, got %v", err)
		}
	})
}

func TestAssertPostgresSystemRoleStillRejectsTableOwnerRegisteredAsSystem(t *testing.T) {
	ctx := context.Background()

	type roleFixture struct {
		roleName               string
		roleClass              string
		canReadKeys            bool
		canWriteRoleClass      bool
		canAccessErasureFences bool
		ownedObjects           []string
		createSchemas          []string
		truncTriggerTbls       []string
		voiceForbidden         []string
	}

	openFixture := func(f roleFixture) *sql.DB {
		return sql.OpenDB(&fakePGConnector{
			queryFn: func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
				switch {
				case strings.Contains(query, "WITH ctx_ns AS"):
					return []string{
						"current_user", "session_user", "rolsuper", "rolbypassrls",
						"rolcreaterole", "rolcreatedb", "rolreplication", "owns_db",
						"db_create", "has_keys", "has_rc", "can_use_ctx",
						"can_read_rc", "can_read_keys", "can_write_keys", "can_write_rc",
						"can_access_erasure_fences",
					}, [][]driver.Value{{
						f.roleName, f.roleName, false, false,
						false, false, false, false,
						false, true, true, true,
						true, f.canReadKeys, false, f.canWriteRoleClass,
						f.canAccessErasureFences,
					}}, nil
				case strings.Contains(query, "FROM pg_auth_members"):
					return []string{"rolname"}, nil, nil
				case strings.Contains(query, "pg_has_role(session_user, o.owner"):
					rows := make([][]driver.Value, 0, len(f.ownedObjects))
					for _, o := range f.ownedObjects {
						rows = append(rows, []driver.Value{o})
					}
					return []string{"label"}, rows, nil
				case strings.Contains(query, "has_schema_privilege(session_user, n.oid, 'CREATE')"):
					rows := make([][]driver.Value, 0, len(f.createSchemas))
					for _, s := range f.createSchemas {
						rows = append(rows, []driver.Value{s})
					}
					return []string{"nspname"}, rows, nil
				case strings.Contains(query, "has_table_privilege(session_user, c.oid, 'TRUNCATE')"):
					rows := make([][]driver.Value, 0, len(f.truncTriggerTbls))
					for _, tbl := range f.truncTriggerTbls {
						rows = append(rows, []driver.Value{tbl})
					}
					return []string{"tbl"}, rows, nil
				case strings.Contains(query, "FROM pg_policies"):
					return []string{"policy"}, nil, nil
				case strings.Contains(query, "SELECT class FROM kombify_ctx.role_class"):
					if f.roleClass == "" {
						return []string{"class"}, nil, nil
					}
					return []string{"class"}, [][]driver.Value{{f.roleClass}}, nil
				case strings.Contains(query, "voice_execution_attempts"):
					rows := make([][]driver.Value, 0, len(f.voiceForbidden))
					for _, tbl := range f.voiceForbidden {
						rows = append(rows, []driver.Value{tbl})
					}
					return []string{"tbl"}, rows, nil
				case strings.Contains(query, "relforcerowsecurity"):
					return []string{"name", "present", "rls", "force", "owned"}, forcedRLSCompliantRows(), nil
				default:
					return nil, nil, fmt.Errorf("unexpected query: %s", query)
				}
			},
		})
	}

	// 1. Migration owner registered as class='system' in kombify_ctx.role_class
	//    is STILL rejected by both assertPostgresSystemRole and
	//    assertPostgresRuntimeRole.
	migratorDB := openFixture(roleFixture{
		roleName:          "speechkit_migrator",
		roleClass:         "system",
		canReadKeys:       true,
		canWriteRoleClass: true,
		ownedObjects:      []string{"table public.transcriptions", "table kombify_ctx.keys"},
		createSchemas:     []string{"public"},
		truncTriggerTbls:  []string{"public.transcriptions"},
		voiceForbidden:    []string{"public.voice_execution_attempts"},
	})
	defer func() { _ = migratorDB.Close() }()

	sysErr := assertPostgresSystemRole(ctx, migratorDB)
	if !errors.Is(sysErr, ErrPostgresSystemRole) {
		t.Fatalf("assertPostgresSystemRole(migration owner) = %v, want ErrPostgresSystemRole", sysErr)
	}
	for _, want := range []string{
		"can read kombify_ctx.keys",
		"can modify kombify_ctx.role_class",
		"owns table public.transcriptions",
		"has direct privilege on isolated voice journal/receipt tables",
	} {
		if !strings.Contains(sysErr.Error(), want) {
			t.Errorf("assertPostgresSystemRole(migration owner) error %q missing %q", sysErr.Error(), want)
		}
	}
	if rtErr := assertPostgresRuntimeRole(ctx, migratorDB); !errors.Is(rtErr, ErrPostgresRuntimeRole) {
		t.Fatalf("assertPostgresRuntimeRole(migration owner) = %v, want ErrPostgresRuntimeRole", rtErr)
	}

	// 2. Even a role that ONLY owns a single table (with no keys/role_class
	//    privileges) is still rejected by assertPostgresSystemRole despite
	//    being registered as class='system'.
	tableOwnerDB := openFixture(roleFixture{
		roleName:     "sk_table_owner",
		roleClass:    "system",
		ownedObjects: []string{"table public.transcriptions"},
	})
	defer func() { _ = tableOwnerDB.Close() }()

	if err := assertPostgresSystemRole(ctx, tableOwnerDB); !errors.Is(err, ErrPostgresSystemRole) || !strings.Contains(err.Error(), "owns table public.transcriptions") {
		t.Fatalf("assertPostgresSystemRole(table owner) = %v, want ErrPostgresSystemRole citing table ownership", err)
	}

	// 3. Dedicated least-privilege speechkit_system (including its legitimate
	//    subject_erasure_fences access) passes assertPostgresSystemRole and is
	//    rejected by assertPostgresRuntimeRole.
	cleanSysDB := openFixture(roleFixture{
		roleName:               "speechkit_system",
		roleClass:              "system",
		canAccessErasureFences: true,
	})
	defer func() { _ = cleanSysDB.Close() }()

	if err := assertPostgresSystemRole(ctx, cleanSysDB); err != nil {
		t.Fatalf("assertPostgresSystemRole(clean speechkit_system) = %v, want nil", err)
	}
	if err := assertPostgresRuntimeRole(ctx, cleanSysDB); !errors.Is(err, ErrPostgresRuntimeRole) || !strings.Contains(err.Error(), "cross-tenant system role") {
		t.Fatalf("assertPostgresRuntimeRole(clean speechkit_system) = %v, want ErrPostgresRuntimeRole", err)
	}
}

// ── Phase 4 Boot-time FORCE RLS Contract Tests (offline, mock DB) ───────────

// TestCheckPostgresForcedRLSOffline proves the Phase 4 FORCE RLS verification
// helper: it covers exactly the 25 tenant + 2 erasure = 27 tables, never reads
// kombify_ctx.keys, passes when all 27 report relrowsecurity + relforcerowsecurity
// and a non-owner, and reports each non-compliant state with its exact category.
func TestCheckPostgresForcedRLSOffline(t *testing.T) {
	ctx := context.Background()

	newDB := func(t *testing.T, rows [][]driver.Value) (*sql.DB, *[]string) {
		t.Helper()
		var queries []string
		db := sql.OpenDB(&fakePGConnector{
			queryFn: func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
				queries = append(queries, query)
				if !strings.Contains(query, "relforcerowsecurity") {
					return nil, nil, fmt.Errorf("unexpected forced-RLS query: %s", query)
				}
				return []string{"name", "present", "rls", "force", "owned"}, rows, nil
			},
		})
		return db, &queries
	}

	// c. Exact union: 25 tenant + 2 erasure = 27, never kombify_ctx.
	if len(PostgresTenantTables) != 25 || len(PostgresErasureProtocolTables) != 2 {
		t.Fatalf("partition counts changed: tenant=%d erasure=%d, want 25/2", len(PostgresTenantTables), len(PostgresErasureProtocolTables))
	}
	union := map[string]bool{}
	for _, name := range PostgresTenantTables {
		union[name] = true
	}
	for _, name := range PostgresErasureProtocolTables {
		union[name] = true
	}
	if len(union) != 27 || len(PostgresForcedRLSTables) != 27 {
		t.Fatalf("PostgresForcedRLSTables len=%d union=%d, want 27/27", len(PostgresForcedRLSTables), len(union))
	}
	for _, name := range PostgresForcedRLSTables {
		if !union[name] {
			t.Fatalf("PostgresForcedRLSTables contains %q outside the tenant+erasure union", name)
		}
	}

	// a. PASS when all 27 tables report rls=true, force=true, non-owner.
	db, queries := newDB(t, forcedRLSCompliantRows())
	violations, err := checkPostgresForcedRLS(ctx, db)
	if err != nil || len(violations) != 0 {
		t.Fatalf("compliant checkPostgresForcedRLS = (%v, %v), want (nil, nil)", violations, err)
	}
	_ = db.Close()

	// The query covers all 27 tables and never touches kombify_ctx or keys.
	if len(*queries) != 1 {
		t.Fatalf("expected exactly 1 forced-RLS query, got %d", len(*queries))
	}
	q := (*queries)[0]
	for _, name := range PostgresForcedRLSTables {
		if !strings.Contains(q, "'"+name+"'") {
			t.Errorf("forced-RLS query missing table %q", name)
		}
	}
	if strings.Contains(q, "kombify_ctx") || strings.Contains(q, "keys") {
		t.Errorf("forced-RLS query must never touch kombify_ctx or keys: %s", q)
	}
	if !strings.Contains(q, "r.rolname = session_user") || strings.Contains(q, "current_user") {
		t.Errorf("forced-RLS query must use session_user consistently (not current_user): %s", q)
	}

	// b. FAIL CLOSED: a single non-compliant table yields exactly its category.
	for _, tc := range []struct {
		name, table, wantSub       string
		present, rls, force, owned bool
	}{
		{"missing", "transcriptions", "missing:transcriptions", false, false, false, false},
		{"rls_disabled", "quick_notes", "rls_disabled:quick_notes", true, false, true, false},
		{"force_rls_disabled", "audio_assets", "force_rls_disabled:audio_assets", true, true, false, false},
		{"owned_by_role", "notebooks", "owned_by_role:notebooks", true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := forcedRLSOverrideRows(t, tc.table, tc.present, tc.rls, tc.force, tc.owned)
			db, _ := newDB(t, rows)
			defer func() { _ = db.Close() }()
			violations, err := checkPostgresForcedRLS(ctx, db)
			if err != nil {
				t.Fatalf("checkPostgresForcedRLS error: %v", err)
			}
			if len(violations) != 1 || violations[0] != "forced RLS table "+tc.wantSub {
				t.Fatalf("violations = %v, want exactly [forced RLS table %s]", violations, tc.wantSub)
			}
		})
	}
}

// TestAssertRolesEnforceForcedRLS proves the hosted boot assertions
// (assertPostgresRuntimeRole and assertPostgresSystemRole) PASS with all 27
// tables compliant, FAIL CLOSED when any one table is non-compliant, and
// enforce zero effective subject_erasure_fences privileges for runtime roles
// while leaving legitimate system-role access unaffected.
func TestAssertRolesEnforceForcedRLS(t *testing.T) {
	ctx := context.Background()

	openRoleDB := func(t *testing.T, roleClass string, canAccessErasureFences bool, rows [][]driver.Value) (*sql.DB, *[]string) {
		t.Helper()
		var queries []string
		db := sql.OpenDB(&fakePGConnector{
			queryFn: func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
				queries = append(queries, query)
				switch {
				case strings.Contains(query, "WITH ctx_ns AS"):
					return []string{
						"current_user", "session_user", "rolsuper", "rolbypassrls",
						"rolcreaterole", "rolcreatedb", "rolreplication", "owns_db",
						"db_create", "has_keys", "has_rc", "can_use_ctx",
						"can_read_rc", "can_read_keys", "can_write_keys", "can_write_rc",
						"can_access_erasure_fences",
					}, [][]driver.Value{{
						"speechkit_app", "speechkit_app", false, false,
						false, false, false, false,
						false, true, true, true,
						true, false, false, false,
						canAccessErasureFences,
					}}, nil
				case strings.Contains(query, "FROM pg_auth_members"):
					return []string{"rolname"}, nil, nil
				case strings.Contains(query, "pg_has_role(session_user, o.owner"):
					return []string{"label"}, nil, nil
				case strings.Contains(query, "has_schema_privilege(session_user, n.oid, 'CREATE')"):
					return []string{"nspname"}, nil, nil
				case strings.Contains(query, "has_table_privilege(session_user, c.oid, 'TRUNCATE')"):
					return []string{"tbl"}, nil, nil
				case strings.Contains(query, "FROM pg_policies"):
					return []string{"policy"}, nil, nil
				case strings.Contains(query, "SELECT class FROM kombify_ctx.role_class"):
					if roleClass == "" {
						return []string{"class"}, nil, nil
					}
					return []string{"class"}, [][]driver.Value{{roleClass}}, nil
				case strings.Contains(query, "voice_execution_attempts"):
					return []string{"tbl"}, nil, nil
				case strings.Contains(query, "relforcerowsecurity"):
					return []string{"name", "present", "rls", "force", "owned"}, rows, nil
				default:
					return nil, nil, fmt.Errorf("unexpected query: %s", query)
				}
			},
		})
		return db, &queries
	}

	// a. PASS: hosted runtime (no fence privileges) and system (with legitimate
	//    fence privileges) roles pass when all 27 tables are compliant.
	compliant := forcedRLSCompliantRows()
	runtimeDB, rtQueries := openRoleDB(t, "runtime", false, compliant)
	if err := assertPostgresRuntimeRole(ctx, runtimeDB); err != nil {
		t.Fatalf("assertPostgresRuntimeRole(compliant) = %v, want nil", err)
	}
	_ = runtimeDB.Close()

	var sawFenceQuery bool
	for _, q := range *rtQueries {
		if strings.Contains(q, "WITH ctx_ns AS") {
			sawFenceQuery = true
			for _, want := range []string{
				"subject_erasure_fences",
				"has_table_privilege(session_user, oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER, MAINTAIN')",
				"has_any_column_privilege(session_user, oid, 'SELECT, INSERT, UPDATE, REFERENCES')",
			} {
				if !strings.Contains(q, want) {
					t.Errorf("runtime role check query missing %q", want)
				}
			}
		}
	}
	if !sawFenceQuery {
		t.Fatal("assertPostgresRuntimeRole never queried subject_erasure_fences effective privileges")
	}

	systemDB, _ := openRoleDB(t, "system", true, compliant)
	if err := assertPostgresSystemRole(ctx, systemDB); err != nil {
		t.Fatalf("assertPostgresSystemRole(compliant with fence access) = %v, want nil", err)
	}
	_ = systemDB.Close()

	// a2. FAIL CLOSED: runtime role holding any effective subject_erasure_fences
	//     privilege is rejected even when all 27 tables have FORCE RLS.
	fenceRuntimeDB, _ := openRoleDB(t, "runtime", true, compliant)
	fenceErr := assertPostgresRuntimeRole(ctx, fenceRuntimeDB)
	_ = fenceRuntimeDB.Close()
	if !errors.Is(fenceErr, ErrPostgresRuntimeRole) || !strings.Contains(fenceErr.Error(), "subject_erasure_fences") {
		t.Fatalf("assertPostgresRuntimeRole(fence privilege) = %v, want ErrPostgresRuntimeRole naming subject_erasure_fences", fenceErr)
	}

	// b. FAIL CLOSED: either assertion refuses when any single table is non-compliant.
	for _, tc := range []struct {
		name, table, wantSub       string
		present, rls, force, owned bool
	}{
		{"missing", "storage_scopes", "missing:storage_scopes", false, false, false, false},
		{"rls_disabled", "transcriptions", "rls_disabled:transcriptions", true, false, true, false},
		{"force_rls_disabled", "recording_sessions", "force_rls_disabled:recording_sessions", true, true, false, false},
		{"owned_by_role", "subject_erasure_fences", "owned_by_role:subject_erasure_fences", true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := forcedRLSOverrideRows(t, tc.table, tc.present, tc.rls, tc.force, tc.owned)

			rtDB, _ := openRoleDB(t, "runtime", false, rows)
			rtErr := assertPostgresRuntimeRole(ctx, rtDB)
			_ = rtDB.Close()
			if !errors.Is(rtErr, ErrPostgresRuntimeRole) || !strings.Contains(rtErr.Error(), tc.wantSub) {
				t.Fatalf("assertPostgresRuntimeRole(%s) = %v, want ErrPostgresRuntimeRole naming %s", tc.name, rtErr, tc.wantSub)
			}

			sysDB, _ := openRoleDB(t, "system", true, rows)
			sysErr := assertPostgresSystemRole(ctx, sysDB)
			_ = sysDB.Close()
			if !errors.Is(sysErr, ErrPostgresSystemRole) || !strings.Contains(sysErr.Error(), tc.wantSub) {
				t.Fatalf("assertPostgresSystemRole(%s) = %v, want ErrPostgresSystemRole naming %s", tc.name, sysErr, tc.wantSub)
			}
		})
	}
}

func TestListUserDictionaryEntriesRuntimeRoleUserOnlyAndRawFallback(t *testing.T) {
	st, err := NewSQLiteStore(StoreConfig{
		Backend:    "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "runtime-dict.db"),
	})
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Seed install:local, app/builtin catalogs, org_acme, Bob, and Alice.
	if err := st.ReplaceUserDictionaryEntries(context.Background(), "en", []UserDictionaryEntry{
		{Spoken: "legacy", Canonical: "LegacyInstallEntry", Language: "en", Enabled: true},
	}); err != nil {
		t.Fatalf("seed install:local: %v", err)
	}
	for _, cat := range []struct {
		kind string
		term string
	}{
		{"app", "AppCatalogEntry"},
		{"builtin", "BuiltinCatalogEntry"},
	} {
		catCtx := speechstorage.WithScope(context.Background(), speechstorage.Scope{
			InstallID: speechstorage.LocalInstallID,
			Labels:    map[string]string{"customization_scope": cat.kind, "customization_key": "default"},
		})
		if err := st.ReplaceWords(catCtx, "en", []speechcustomize.Word{{Term: cat.term, Enabled: true}}); err != nil {
			t.Fatalf("seed %s catalog: %v", cat.kind, err)
		}
	}
	orgCtx := speechstorage.WithScope(context.Background(), speechstorage.Scope{InstallID: speechstorage.LocalInstallID, TenantID: "org_acme"})
	if err := st.ReplaceWords(orgCtx, "en", []speechcustomize.Word{{Term: "OrgEntry", Enabled: true}}); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	bobCtx := speechstorage.WithScope(context.Background(), speechstorage.Scope{InstallID: speechstorage.LocalInstallID, TenantID: "org_beta", UserID: "auth0|bob"})
	if err := st.ReplaceUserDictionaryEntries(bobCtx, "en", []UserDictionaryEntry{
		{Spoken: "bob", Canonical: "BobEntry", Language: "en", Enabled: true},
	}); err != nil {
		t.Fatalf("seed bob: %v", err)
	}
	aliceCtx := speechstorage.WithScope(context.Background(), speechstorage.Scope{InstallID: speechstorage.LocalInstallID, TenantID: "org_acme", UserID: "auth0|alice"})
	if err := st.ReplaceUserDictionaryEntries(aliceCtx, "en", []UserDictionaryEntry{
		{Spoken: "alice", Canonical: "AliceEntry", Language: "en", Enabled: true},
	}); err != nil {
		t.Fatalf("seed alice: %v", err)
	}

	// Activate runtime-role mode directly on sqlStore (without any context marker).
	st.sqlStore.postgresRuntimeRole = true
	st.sqlStore.postgresSystemRole = false

	// 1. Projected read for Alice returns only AliceEntry.
	projected, err := st.ListUserDictionaryEntries(aliceCtx, "en")
	if err != nil {
		t.Fatalf("runtime projected ListUserDictionaryEntries(alice): %v", err)
	}
	if len(projected) != 1 || projected[0].Canonical != "AliceEntry" {
		t.Fatalf("runtime projected entries = %+v, want only AliceEntry", projected)
	}

	// 2. Clear Alice's customization projection -> raw user_dictionary_entries fallback returns only AliceEntry.
	if err := st.ReplaceWords(aliceCtx, "en", nil); err != nil {
		t.Fatalf("clear alice projected words: %v", err)
	}
	if err := st.ReplaceReplacements(aliceCtx, "en", nil); err != nil {
		t.Fatalf("clear alice projected replacements: %v", err)
	}
	rawFallback, err := st.ListUserDictionaryEntries(aliceCtx, "en")
	if err != nil {
		t.Fatalf("runtime raw-fallback ListUserDictionaryEntries(alice): %v", err)
	}
	if len(rawFallback) != 1 || rawFallback[0].Canonical != "AliceEntry" {
		t.Fatalf("runtime raw-fallback entries = %+v, want only AliceEntry", rawFallback)
	}

	// 3. No verified user in context on runtime-role store never broadens to install:local or catalogs.
	noUser, err := st.ListUserDictionaryEntries(context.Background(), "en")
	if err != nil {
		t.Fatalf("runtime ListUserDictionaryEntries(no user): %v", err)
	}
	if len(noUser) != 0 {
		t.Fatalf("runtime ListUserDictionaryEntries(no user) = %+v, want empty", noUser)
	}

	// 4. Non-runtime (local/standalone) and system-role stores keep device/local behavior.
	st.sqlStore.postgresRuntimeRole = false
	localEntries, err := st.ListUserDictionaryEntries(context.Background(), "en")
	if err != nil {
		t.Fatalf("local ListUserDictionaryEntries: %v", err)
	}
	if len(localEntries) < 3 {
		t.Fatalf("local ListUserDictionaryEntries = %+v, want install:local + catalogs", localEntries)
	}
	sysStore := &sqlStore{postgresSystemRole: true}
	if sysStore.isUserOnlyDictionaryRead(context.Background()) {
		t.Fatal("system-role store must not force user-only dictionary read without marker")
	}
}

// ── Phase 3 Live-Postgres Forced RLS Tests (B1, B2, H2, M2) ────────────────

func isPGPermissionDenied(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42501"
}

func migratePostgresUpTo044(ctx context.Context, db *sql.DB, appRole string) error {
	if err := ensureSchemaMigrations(ctx, db, "postgres"); err != nil {
		return err
	}
	rctx := withMigrationRuntimeRole(ctx, appRole)
	for _, m := range postgresMigrations() {
		if m.version == "postgres:045_tenant_rls_enforcement" {
			break
		}
		if err := applyMigration(rctx, db, "postgres", m); err != nil {
			return fmt.Errorf("migrate %s: %w", m.version, err)
		}
	}
	return nil
}

func migratePostgresForRuntimeTestErr(ctx context.Context, adminDSN, appRole, sysRole, keyID, keySecret string) error {
	adminDB, err := sql.Open("pgx", adminDSN)
	if err != nil {
		return err
	}
	defer func() { _ = adminDB.Close() }()
	if err := migratePostgresUpTo044(ctx, adminDB, appRole); err != nil {
		return err
	}
	audiences := []string{"speechkit_app"}
	if appRole != "" && appRole != "speechkit_app" {
		audiences = append(audiences, appRole)
	}
	if err := RegisterPostgresContextKey(ctx, adminDB, keyID, []byte(keySecret), time.Now().UTC().Add(-time.Minute), time.Time{}, audiences); err != nil {
		return err
	}
	return MigratePostgresWithRoles(ctx, adminDSN, appRole, sysRole)
}

func migratePostgresForRuntimeTest(t *testing.T, ctx context.Context, adminDSN, appRole, sysRole, keyID, keySecret string) {
	t.Helper()
	if err := migratePostgresForRuntimeTestErr(ctx, adminDSN, appRole, sysRole, keyID, keySecret); err != nil {
		t.Fatalf("migratePostgresForRuntimeTest: %v", err)
	}
}

// TestPostgresPhase3NonSuperuserSingleRoleOwnerB1 proves B1 on real PostgreSQL:
// a non-superuser single-role self-hosted database owner applies 045 cleanly
// (no kombify_ctx.keys required, zero self-revoke), reruns MigratePostgres
// twice without permission denied, and executes full CRUD under FORCE RLS.
func TestPostgresPhase3NonSuperuserSingleRoleOwnerB1(t *testing.T) {
	ctx := context.Background()
	dsn := strings.TrimSpace(os.Getenv("SPEECHKIT_POSTGRES_TEST_DSN"))
	if dsn == "" {
		skipWithoutRuntimeRoleDSN(t)
	}
	root, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	ownerRole := freshRole("sk_selfhost")
	dbName := fmt.Sprintf("sk_selfhost_db_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := root.ExecContext(ctx, `CREATE ROLE `+ownerRole+` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`); err != nil {
		t.Fatalf("create non-superuser owner role: %v", err)
	}
	if _, err := root.ExecContext(ctx, `CREATE DATABASE `+dbName+` OWNER `+ownerRole); err != nil {
		t.Fatalf("create database owned by non-superuser: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + dbName
	u.User = url.UserPassword(ownerRole, "runtime")
	ownerDSN := u.String()

	// 1. First MigratePostgres applies 001..045 as non-superuser owner without keys.
	if err := MigratePostgres(ctx, ownerDSN, ""); err != nil {
		t.Fatalf("first MigratePostgres (non-superuser single-role owner): %v", err)
	}
	// 2. Second MigratePostgres succeeds idempotently without permission denied.
	if err := MigratePostgres(ctx, ownerDSN, ""); err != nil {
		t.Fatalf("second MigratePostgres (non-superuser single-role owner): %v", err)
	}

	ownerDB, err := sql.Open("pgx", ownerDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ownerDB.Close() }()

	var isSuper, isBypass bool
	var ownerClass string
	if err := ownerDB.QueryRowContext(ctx, `
		SELECT r.rolsuper, r.rolbypassrls,
		       COALESCE((SELECT class FROM kombify_ctx.role_class WHERE role_name = current_user), '')
		FROM pg_roles r WHERE r.rolname = current_user`).Scan(&isSuper, &isBypass, &ownerClass); err != nil {
		t.Fatalf("inspect non-superuser owner: %v", err)
	}
	if isSuper || isBypass || ownerClass != "system" {
		t.Fatalf("owner state super=%v bypass=%v class=%q, want false/false/system", isSuper, isBypass, ownerClass)
	}
	var forced bool
	if err := ownerDB.QueryRowContext(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE relname = 'transcriptions' AND relnamespace = current_schema()::regnamespace`).Scan(&forced); err != nil || !forced {
		t.Fatalf("transcriptions relforcerowsecurity = %v (%v), want true", forced, err)
	}

	// 3. Full self-hosted store CRUD succeeds as non-superuser owner under FORCE RLS.
	t.Setenv("APPDATA", t.TempDir())
	s, err := NewPostgresStore(StoreConfig{Backend: "postgres", PostgresDSN: ownerDSN})
	if err != nil {
		t.Fatalf("NewPostgresStore (self-hosted non-superuser): %v", err)
	}
	defer func() { _ = s.Close() }()

	txID, err := s.CreateTranscription(ctx, "self-hosted non-superuser transcript", "en", "whisper", "base", 900, 50, nil)
	if err != nil {
		t.Fatalf("CreateTranscription: %v", err)
	}
	got, err := s.GetTranscription(ctx, txID)
	if err != nil || got.Text != "self-hosted non-superuser transcript" {
		t.Fatalf("GetTranscription = (%+v, %v)", got, err)
	}
	if _, err := s.SaveQuickNote(ctx, "self-hosted note", "en", "whisper", 300, 10, nil); err != nil {
		t.Fatalf("SaveQuickNote: %v", err)
	}
	if err := s.ReplaceWords(ctx, "en", []speechcustomize.Word{{ID: "w1", Term: "Kombify", Language: "en", Enabled: true}}); err != nil {
		t.Fatalf("ReplaceWords: %v", err)
	}
	words, err := s.ListWords(ctx, CustomizationListOpts{Language: "en"})
	if err != nil || len(words) != 1 {
		t.Fatalf("ListWords = (%+v, %v), want 1 word", words, err)
	}
	if err := s.DeleteTranscription(ctx, txID); err != nil {
		t.Fatalf("DeleteTranscription: %v", err)
	}
}

// TestPostgresPhase3H2ContextKeyPrerequisiteGuard proves H2 on real PostgreSQL:
// 045 refuses when a live 'runtime' role (including custom role names such as
// sk_app_*) lacks an active unexpired key covering it in kombify_ctx.keys
// (even when another audience such as 'speechkit_app' is active), ignores
// dropped stale runtime roles in kombify_ctx.role_class, and succeeds once an
// active unexpired key covers the actual runtime role.
func TestPostgresPhase3H2ContextKeyPrerequisiteGuard(t *testing.T) {
	ctx := context.Background()
	adminDSN, exec := runtimeRoleAdmin(t)
	appRole := freshRole("sk_app")
	droppedRole := freshRole("sk_dropped")
	exec(`CREATE ROLE ` + appRole + ` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`)
	exec(`CREATE ROLE ` + droppedRole + ` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`)

	adminDB, err := sql.Open("pgx", adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = adminDB.Close() }()

	if err := migratePostgresUpTo044(ctx, adminDB, appRole); err != nil {
		t.Fatalf("migratePostgresUpTo044: %v", err)
	}
	// Register a stale runtime role in kombify_ctx.role_class and then DROP ROLE
	// to prove 045's pg_roles join ignores dropped stale roles in both H2 and REVOKE.
	if _, err := adminDB.ExecContext(ctx, `INSERT INTO kombify_ctx.role_class (role_name, class) VALUES ($1, 'runtime') ON CONFLICT (role_name) DO NOTHING`, droppedRole); err != nil {
		t.Fatalf("insert stale role_class row: %v", err)
	}
	exec(`DROP ROLE ` + droppedRole)

	// 1. Zero keys in kombify_ctx.keys -> 045 MUST refuse naming appRole and leave FORCE RLS off.
	if err := MigratePostgres(ctx, adminDSN, appRole); err == nil || !strings.Contains(err.Error(), appRole) {
		t.Fatalf("045 with 0 keys: got %v, want H2 refusal naming %s", err, appRole)
	}
	var recorded045, forced bool
	if err := adminDB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = 'postgres:045_tenant_rls_enforcement')`).Scan(&recorded045); err != nil || recorded045 {
		t.Fatalf("045 recorded after H2 refusal: recorded=%v err=%v", recorded045, err)
	}
	if err := adminDB.QueryRowContext(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE relname = 'transcriptions' AND relnamespace = current_schema()::regnamespace`).Scan(&forced); err != nil || forced {
		t.Fatalf("transcriptions forced RLS after H2 refusal: forced=%v err=%v", forced, err)
	}

	// 2. Expired appRole key + active key with ONLY 'speechkit_app' (missing custom appRole) -> MUST still refuse.
	if err := RegisterPostgresContextKey(ctx, adminDB, "sk-h2-expired", []byte("expired-secret-0123456789abcdef0123456789ab"), time.Now().UTC().Add(-2*time.Hour), time.Now().UTC().Add(-time.Hour), []string{appRole}); err != nil {
		t.Fatalf("insert expired key: %v", err)
	}
	if err := RegisterPostgresContextKey(ctx, adminDB, "sk-h2-speechkit-only", []byte("other-aud-secret-0123456789abcdef0123456789"), time.Now().UTC().Add(-time.Minute), time.Time{}, []string{"speechkit_app"}); err != nil {
		t.Fatalf("insert speechkit_app-only key: %v", err)
	}
	if err := MigratePostgres(ctx, adminDSN, appRole); err == nil || !strings.Contains(err.Error(), appRole) {
		t.Fatalf("045 with only expired/%q-missing keys: got %v, want H2 refusal naming %s", appRole, err, appRole)
	}

	// 3. Active unexpired key covering custom appRole -> 045 SUCCEEDS (and ignores droppedRole).
	if err := RegisterPostgresContextKey(ctx, adminDB, "sk-h2-active", []byte("active-secret-0123456789abcdef0123456789abc"), time.Now().UTC().Add(-time.Minute), time.Time{}, []string{appRole}); err != nil {
		t.Fatalf("insert active appRole key: %v", err)
	}
	if err := MigratePostgres(ctx, adminDSN, appRole); err != nil {
		t.Fatalf("MigratePostgres after active %s key: %v", appRole, err)
	}
	if err := adminDB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = 'postgres:045_tenant_rls_enforcement')`).Scan(&recorded045); err != nil || !recorded045 {
		t.Fatalf("045 not recorded after success: recorded=%v err=%v", recorded045, err)
	}
	if err := adminDB.QueryRowContext(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE relname = 'transcriptions' AND relnamespace = current_schema()::regnamespace`).Scan(&forced); err != nil || !forced {
		t.Fatalf("transcriptions forced RLS after success: forced=%v err=%v", forced, err)
	}
}

// TestPostgresPhase3ForcedRLSEnforcementB2AndM2 proves Phase 3 forced RLS
// invariants on real PostgreSQL (B2 + M2):
//  1. All 27 covered tables have ENABLE+FORCE RLS, policies, and 0 PUBLIC grants;
//     the 9 non-tenant tables stay untouched; runtime has 0 direct privileges on
//     subject_erasure_fences.
//  2. B2: org_*, unkeyed builtin, and unkeyed app customization scopes are
//     readable by matching authenticated runtime callers, writes are denied with
//     42501, cross-org org_other and keyed builtin/app are denied, and Group 3a
//     tables (store_stats, quick_notes, notebooks, user_dictionary_entries) stay
//     strictly user-only.
//  3. M2: forged GUC, no-context, cross-tenant, cross-org, personal aliases
//     (”, 'default', 'usr:<sub>'), tightened audio_assets, RunRetentionPass
//     under speechkit_system, DSAR fence trigger under zero direct fence grants,
//     and EXPLAIN (ANALYZE, BUFFERS) InitPlan verification on BOTH transcriptions
//     AND nested-EXISTS child tables (customization_words and audio_assets).
func TestPostgresPhase3ForcedRLSEnforcementB2AndM2(t *testing.T) {
	ctx := context.Background()
	adminDSN, exec := runtimeRoleAdmin(t)
	appRole := freshRole("sk_app")
	sysRole := freshRole("sk_sys")
	exec(`CREATE ROLE ` + appRole + ` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`)
	exec(`CREATE ROLE ` + sysRole + ` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`)

	const keyID = "sk-rls-045-k1"
	const keySecret = "rls-045-secret-0123456789abcdef0123456789abcdef"
	migratePostgresForRuntimeTest(t, ctx, adminDSN, appRole, sysRole, keyID, keySecret)

	adminDB, err := sql.Open("pgx", adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = adminDB.Close() }()

	// 1. Verify all 27 covered tables have ENABLE+FORCE RLS, >=1 policy, 0 PUBLIC grants.
	all27 := append(append([]string(nil), PostgresTenantTables...), PostgresErasureProtocolTables...)
	for _, tbl := range all27 {
		var rls, force bool
		var policies, publicGrants int
		if err := adminDB.QueryRowContext(ctx, `
			SELECT c.relrowsecurity, c.relforcerowsecurity,
			       (SELECT COUNT(*) FROM pg_policy p WHERE p.polrelid = c.oid),
			       (SELECT COUNT(*) FROM aclexplode(COALESCE(c.relacl, ARRAY[]::aclitem[])) a WHERE a.grantee = 0)
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = current_schema() AND c.relname = $1`, tbl).Scan(&rls, &force, &policies, &publicGrants); err != nil {
			t.Fatalf("inspect %s: %v", tbl, err)
		}
		if !rls || !force || policies == 0 || publicGrants != 0 {
			t.Fatalf("table %s: rls=%v force=%v policies=%d publicGrants=%d", tbl, rls, force, policies, publicGrants)
		}
	}
	// Non-tenant tables remain untouched (relrowsecurity = false).
	for _, tbl := range PostgresNonTenantTables {
		var rls bool
		if err := adminDB.QueryRowContext(ctx, `
			SELECT COALESCE((SELECT c.relrowsecurity FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			                 WHERE n.nspname = current_schema() AND c.relname = $1), false)`, tbl).Scan(&rls); err != nil {
			t.Fatalf("inspect non-tenant %s: %v", tbl, err)
		}
		if rls {
			t.Fatalf("non-tenant table %s unexpectedly has RLS enabled", tbl)
		}
	}

	t.Setenv("APPDATA", t.TempDir())
	runtimeDSN := dsnAs(t, adminDSN, appRole)
	systemDSN := dsnAs(t, adminDSN, sysRole)
	s, err := NewPostgresStore(StoreConfig{
		Backend:                  "postgres",
		PostgresDSN:              runtimeDSN,
		PostgresRuntimeRole:      true,
		PostgresEnforceDBContext: true,
	})
	if err != nil {
		t.Fatalf("NewPostgresStore(enforced): %v", err)
	}
	defer func() { _ = s.Close() }()
	s.db.SetMaxOpenConns(1) // prove pooled connections never leak kombify.ctx_token

	sysStore, err := NewPostgresSystemStore(StoreConfig{
		Backend:            "postgres",
		PostgresDSN:        systemDSN,
		PostgresSystemRole: true,
	})
	if err != nil {
		t.Fatalf("NewPostgresSystemStore: %v", err)
	}
	defer func() { _ = sysStore.Close() }()

	ctxFor := func(sub, org string, withUserScope bool) context.Context {
		tok := signTestDBContextToken(keyID, keySecret, appRole, sub, org, 5*time.Minute)
		c := WithDBContextToken(ctx, tok)
		c = WithRecordOwner(c, RecordOwner{UserID: sub, OrgID: org})
		if withUserScope {
			c = speechstorage.WithScope(c, speechstorage.Scope{UserID: sub, TenantID: org})
		}
		return c
	}
	aliceOrgACtx := ctxFor("alice", "org_a", true)
	aliceLocalCtx := ctxFor("alice", "org_a", false)
	aliceOrgBCtx := ctxFor("alice", "org_b", true)
	alicePersonalCtx := ctxFor("alice", "", true)
	aliceUsrAliasCtx := ctxFor("alice", "usr:alice", true)
	bobOrgBCtx := ctxFor("bob", "org_b", true)
	bobLocalCtx := ctxFor("bob", "org_b", false)

	// 2. B2: Seed shared customization scopes (builtin, app, keyed builtin/app, org_a, org_other)
	//    and Group 3a private rows under install:local, org_a, Alice, and Bob.
	seedScope := func(sc speechstorage.Scope) int64 {
		id, err := ensurePostgresScopeID(ctx, adminDB, sc)
		if err != nil {
			t.Fatalf("seedScope(%+v): %v", sc, err)
		}
		return id
	}
	builtinDefaultScope := speechstorage.Scope{
		InstallID: speechstorage.LocalInstallID,
		Labels:    map[string]string{"customization_scope": "builtin", "customization_key": "default"},
	}
	appDefaultScope := speechstorage.Scope{
		InstallID: speechstorage.LocalInstallID,
		Labels:    map[string]string{"customization_scope": "app", "customization_key": "default"},
	}
	builtinKeyedScope := speechstorage.Scope{
		InstallID: speechstorage.LocalInstallID,
		Labels:    map[string]string{"customization_scope": "builtin", "customization_key": "admin_only"},
	}
	appKeyedScope := speechstorage.Scope{
		InstallID: speechstorage.LocalInstallID,
		Labels:    map[string]string{"customization_scope": "app", "customization_key": "admin_only"},
	}
	orgAScope := speechstorage.Scope{InstallID: speechstorage.LocalInstallID, TenantID: "org_a"}
	orgOtherScope := speechstorage.Scope{InstallID: speechstorage.LocalInstallID, TenantID: "org_other"}

	builtinDefaultID := seedScope(builtinDefaultScope)
	appDefaultID := seedScope(appDefaultScope)
	builtinKeyedID := seedScope(builtinKeyedScope)
	appKeyedID := seedScope(appKeyedScope)
	orgAID := seedScope(orgAScope)
	orgOtherID := seedScope(orgOtherScope)
	aliceOrgAScopeID := seedScope(speechstorage.Scope{UserID: "alice", TenantID: "org_a"})
	bobOrgBScopeID := seedScope(speechstorage.Scope{UserID: "bob", TenantID: "org_b"})

	for _, seed := range []struct {
		scopeID int64
		tag     string
	}{
		{builtinDefaultID, "builtin-default"},
		{appDefaultID, "app-default"},
		{builtinKeyedID, "builtin-keyed"},
		{appKeyedID, "app-keyed"},
		{orgAID, "org-a"},
		{orgOtherID, "org-other"},
		{aliceOrgAScopeID, "alice-own"},
	} {
		if _, err := adminDB.ExecContext(ctx, `
			INSERT INTO customization_words (scope_id, id, term, language, source, enabled)
			VALUES ($1, $2, $3, 'en', 'settings', true)`, seed.scopeID, "w-"+seed.tag, "Term-"+seed.tag); err != nil {
			t.Fatalf("seed word %s: %v", seed.tag, err)
		}
		if _, err := adminDB.ExecContext(ctx, `
			INSERT INTO customization_replacements (scope_id, id, kind, match_pattern, output_text, language, stage, source, enabled)
			VALUES ($1, $2, 'substitution', $3, $4, 'en', 'post_stt', 'settings', true)`, seed.scopeID, "r-"+seed.tag, "from-"+seed.tag, "to-"+seed.tag); err != nil {
			t.Fatalf("seed replacement %s: %v", seed.tag, err)
		}
		if _, err := adminDB.ExecContext(ctx, `
			INSERT INTO customization_lexicons (scope_id, id, name, language, source, enabled)
			VALUES ($1, $2, $3, 'en', 'settings', true)`, seed.scopeID, "l-"+seed.tag, "Lex-"+seed.tag); err != nil {
			t.Fatalf("seed lexicon %s: %v", seed.tag, err)
		}
		if _, err := adminDB.ExecContext(ctx, `
			INSERT INTO customization_rulesets (scope_id, id, name, language, source, enabled)
			VALUES ($1, $2, $3, 'en', 'settings', true)`, seed.scopeID, "rs-"+seed.tag, "Rules-"+seed.tag); err != nil {
			t.Fatalf("seed ruleset %s: %v", seed.tag, err)
		}
	}

	// Seed Group 3a private rows under install:local (1), org_a, Alice, and Bob.
	for _, scID := range []int64{1, orgAID, aliceOrgAScopeID, bobOrgBScopeID} {
		if _, err := adminDB.ExecContext(ctx, `INSERT INTO quick_notes (scope_id, text, language, provider) VALUES ($1, $2, 'en', 'whisper')`, scID, fmt.Sprintf("note-%d", scID)); err != nil {
			t.Fatalf("seed quick_notes scope %d: %v", scID, err)
		}
		if _, err := adminDB.ExecContext(ctx, `INSERT INTO notebooks (scope_id, display_name) VALUES ($1, $2)`, scID, fmt.Sprintf("nb-%d", scID)); err != nil {
			t.Fatalf("seed notebooks scope %d: %v", scID, err)
		}
		if _, err := adminDB.ExecContext(ctx, `INSERT INTO user_dictionary_entries (scope_id, spoken, canonical, language) VALUES ($1, $2, $3, 'en')`, scID, fmt.Sprintf("sp-%d", scID), fmt.Sprintf("can-%d", scID)); err != nil {
			t.Fatalf("seed user_dictionary_entries scope %d: %v", scID, err)
		}
	}

	// B2 read assertions for Alice (org_a):
	// - CAN read unkeyed builtin, unkeyed app, org_a, and Alice's own scope across all 4 Group 3b tables.
	// - CANNOT read org_other, keyed builtin, or keyed app.
	if err := s.withTx(aliceOrgACtx, &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
		for _, tbl := range []string{"customization_words", "customization_replacements", "customization_lexicons", "customization_rulesets"} {
			for _, tc := range []struct {
				name    string
				scopeID int64
				want    int
			}{
				{"unkeyed builtin", builtinDefaultID, 1},
				{"unkeyed app", appDefaultID, 1},
				{"matching org_a", orgAID, 1},
				{"alice own", aliceOrgAScopeID, 1},
				{"cross-org org_other", orgOtherID, 0},
				{"keyed builtin", builtinKeyedID, 0},
				{"keyed app", appKeyedID, 0},
			} {
				var n int
				if err := tx.QueryRowContext(aliceOrgACtx, `SELECT COUNT(*) FROM `+tbl+` WHERE scope_id = $1`, tc.scopeID).Scan(&n); err != nil {
					return fmt.Errorf("%s (%s): %w", tbl, tc.name, err)
				}
				if n != tc.want {
					return fmt.Errorf("%s (%s): count = %d, want %d", tbl, tc.name, n, tc.want)
				}
			}
		}
		// Group 3a tables stay strictly user-only (never install:local, org_a, or Bob).
		for _, tbl := range []string{"store_stats", "quick_notes", "notebooks", "user_dictionary_entries"} {
			var ownCount, nonOwnCount int
			if err := tx.QueryRowContext(aliceOrgACtx, `SELECT COUNT(*) FROM `+tbl+` WHERE scope_id = $1`, aliceOrgAScopeID).Scan(&ownCount); err != nil {
				return fmt.Errorf("group3a %s own: %w", tbl, err)
			}
			if err := tx.QueryRowContext(aliceOrgACtx, `SELECT COUNT(*) FROM `+tbl+` WHERE scope_id <> $1`, aliceOrgAScopeID).Scan(&nonOwnCount); err != nil {
				return fmt.Errorf("group3a %s non-own: %w", tbl, err)
			}
			if ownCount < 1 || nonOwnCount != 0 {
				return fmt.Errorf("group3a %s: own=%d nonOwn=%d (want >=1, 0)", tbl, ownCount, nonOwnCount)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("B2 read assertions: %v", err)
	}

	// Alice in personal mode (no org_a claim) cannot read org_a customization scope.
	if err := s.withTx(alicePersonalCtx, &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(alicePersonalCtx, `SELECT COUNT(*) FROM customization_words WHERE scope_id = $1`, orgAID).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			return fmt.Errorf("personal caller read %d org_a customization_words, want 0", n)
		}
		return nil
	}); err != nil {
		t.Fatalf("B2 personal-vs-org check: %v", err)
	}

	// B2 write denials (42501) on shared scopes (org_a, builtin, app) and Group 3a tables:
	for _, sc := range []struct {
		name string
		id   int64
	}{
		{"org_a", orgAID},
		{"unkeyed builtin", builtinDefaultID},
		{"unkeyed app", appDefaultID},
	} {
		for _, stmt := range []struct {
			name string
			sql  string
		}{
			{"customization_words", `INSERT INTO customization_words (scope_id, id, term, language, source, enabled) VALUES ($1, 'deny-w', 'x', 'en', 'settings', true)`},
			{"customization_replacements", `INSERT INTO customization_replacements (scope_id, id, kind, match_pattern, output_text, language, stage, source, enabled) VALUES ($1, 'deny-r', 'substitution', 'a', 'b', 'en', 'post_stt', 'settings', true)`},
			{"customization_lexicons", `INSERT INTO customization_lexicons (scope_id, id, name, language, source, enabled) VALUES ($1, 'deny-l', 'x', 'en', 'settings', true)`},
			{"customization_rulesets", `INSERT INTO customization_rulesets (scope_id, id, name, language, source, enabled) VALUES ($1, 'deny-rs', 'x', 'en', 'settings', true)`},
			{"quick_notes", `INSERT INTO quick_notes (scope_id, text, language, provider) VALUES ($1, 'deny', 'en', 'whisper')`},
			{"notebooks", `INSERT INTO notebooks (scope_id, display_name) VALUES ($1, 'deny')`},
			{"user_dictionary_entries", `INSERT INTO user_dictionary_entries (scope_id, spoken, canonical, language) VALUES ($1, 'deny', 'deny', 'en')`},
		} {
			err := s.withTx(aliceOrgACtx, nil, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(aliceOrgACtx, stmt.sql, sc.id)
				return err
			})
			if !isPGPermissionDenied(err) {
				t.Fatalf("runtime INSERT into %s on %s scope: got %v, want SQLSTATE 42501", stmt.name, sc.name, err)
			}
		}
		// UPDATE / DELETE on shared customization rows affects 0 rows.
		if err := s.withTx(aliceOrgACtx, nil, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(aliceOrgACtx, `DELETE FROM customization_words WHERE scope_id = $1`, sc.id)
			if err != nil {
				return err
			}
			if aff, _ := res.RowsAffected(); aff != 0 {
				return fmt.Errorf("DELETE on %s affected %d rows, want 0", sc.name, aff)
			}
			return nil
		}); err != nil {
			t.Fatalf("runtime DELETE check on %s: %v", sc.name, err)
		}
	}
	// Runtime INSERT of a shared org_a scope row into storage_scopes fails with 42501.
	if err := s.withTx(aliceOrgACtx, nil, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(aliceOrgACtx, `
			INSERT INTO storage_scopes (scope_key, install_id, device_id, user_id, tenant_id, labels_json)
			VALUES ('tenant:org_a|install:forged', 'local', '', '', 'org_a', '{}'::jsonb)`)
		return err
	}); !isPGPermissionDenied(err) {
		t.Fatalf("runtime INSERT of shared org scope into storage_scopes: got %v, want SQLSTATE 42501", err)
	}

	// 3. Seed tenant data for Alice (org_a, personal aliases '', 'default', 'usr:alice') and Bob (org_b).
	aliceTxID, err := s.CreateTranscription(aliceOrgACtx, "alice org_a secret", "en", "whisper", "base", 1200, 100, nil)
	if err != nil {
		t.Fatalf("alice CreateTranscription (user scope): %v", err)
	}
	aliceLocalTxID, err := s.CreateTranscription(aliceLocalCtx, "alice install:local secret", "en", "whisper", "base", 900, 80, nil)
	if err != nil {
		t.Fatalf("alice CreateTranscription (install:local): %v", err)
	}
	// Seed personal-alias rows ('', 'default', 'usr:alice') for Alice.
	for _, alias := range []string{"", "default", "usr:alice"} {
		if _, err := adminDB.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id, owner_org_id) VALUES ($1, 'whisper', 'alice', $2)`, "alice-personal-"+alias, alias); err != nil {
			t.Fatalf("seed personal alias %q: %v", alias, err)
		}
	}
	bobTxID, err := s.CreateTranscription(bobOrgBCtx, "bob org_b secret", "en", "whisper", "base", 1100, 90, nil)
	if err != nil {
		t.Fatalf("bob CreateTranscription: %v", err)
	}
	if _, err := s.CreateTranscription(bobLocalCtx, "bob install:local secret", "en", "whisper", "base", 800, 70, nil); err != nil {
		t.Fatalf("bob CreateTranscription (install:local): %v", err)
	}

	// Verify personal aliases ('', 'default', 'usr:alice') match both personal token shapes
	// and never leak into Alice(org_a) or Bob.
	for _, pctx := range []context.Context{alicePersonalCtx, aliceUsrAliasCtx} {
		if err := s.withTx(pctx, &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
			var n int
			if err := tx.QueryRowContext(pctx, `SELECT COUNT(*) FROM transcriptions WHERE text LIKE 'alice-personal-%'`).Scan(&n); err != nil {
				return err
			}
			if n != 3 {
				return fmt.Errorf("personal alias visibility = %d, want 3", n)
			}
			return nil
		}); err != nil {
			t.Fatalf("personal alias check: %v", err)
		}
	}
	if err := s.withTx(aliceOrgACtx, &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(aliceOrgACtx, `SELECT COUNT(*) FROM transcriptions WHERE text LIKE 'alice-personal-%'`).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			return fmt.Errorf("org_a caller saw %d personal rows, want 0", n)
		}
		return nil
	}); err != nil {
		t.Fatalf("org_a isolation from personal rows: %v", err)
	}

	// Seed audio_assets for Alice's transcription (scope_id = 1, exercising dropped scope_id = 1 branch).
	sharedAudioDir := t.TempDir()
	s.audioDir = sharedAudioDir
	sysStore.audioDir = sharedAudioDir
	aliceAudioPath := filepath.Join(sharedAudioDir, "alice-audio.wav")
	if err := os.WriteFile(aliceAudioPath, []byte("alice-audio!"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.withTx(aliceOrgACtx, nil, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(aliceOrgACtx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
			VALUES (1, 'transcription', $1, 'local_file', $2, 'audio/wav', 12, 500)`, aliceTxID, aliceAudioPath)
		return err
	}); err != nil {
		t.Fatalf("alice audio_assets insert: %v", err)
	}
	recID, err := s.SaveRecordingSession(aliceOrgACtx, RecordingSession{
		Title: "alice meeting",
		Kind:  RecordingSessionKindMeeting,
	})
	if err != nil {
		t.Fatalf("alice SaveRecordingSession: %v", err)
	}
	if _, err := s.AppendRecordingSessionSegment(aliceOrgACtx, recID, RecordingSessionSegment{
		Text: "alice confidential segment",
	}); err != nil {
		t.Fatalf("alice AppendRecordingSessionSegment: %v", err)
	}
	if _, err := s.SaveWakewordActivation(aliceOrgACtx, WakewordActivation{
		ID:          "ww-alice-1",
		OwnerUserID: "alice",
		OwnerOrgID:  "org_a",
		PhraseID:    "hey-kubi",
		Phrase:      "hey kubi",
		Backend:     "sherpa",
		AudioPath:   "alice-wake.wav",
	}); err != nil {
		t.Fatalf("alice SaveWakewordActivation: %v", err)
	}

	// 4. M2: No-context AND forged-GUC queries on raw appRole connection return 0 rows
	//    on all 25 tenant tables + subject_erasure_pending_files, 42501 on
	//    subject_erasure_fences, and deny writes.
	rawAppDB, err := sql.Open("pgx", runtimeDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawAppDB.Close() }()
	for _, tbl := range append(append([]string(nil), PostgresTenantTables...), "subject_erasure_pending_files") {
		var n int
		if err := rawAppDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+tbl).Scan(&n); err != nil || n != 0 {
			t.Fatalf("unset context read %s: count=%d err=%v (want 0, nil)", tbl, n, err)
		}
	}
	var fenceCount int
	if err := rawAppDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM subject_erasure_fences`).Scan(&fenceCount); !isPGPermissionDenied(err) {
		t.Fatalf("runtime role on subject_erasure_fences: count=%d err=%v, want SQLSTATE 42501", fenceCount, err)
	}
	if _, err := rawAppDB.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('unauth', 'p', 'alice')`); !isPGPermissionDenied(err) {
		t.Fatalf("unset context INSERT into transcriptions: got %v, want SQLSTATE 42501", err)
	}
	// Forged GUC directly set via set_config MUST yield 0 rows and deny writes.
	forgedTx, err := rawAppDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := forgedTx.ExecContext(ctx, `SELECT set_config('kombify.ctx_token', $1, true)`, signTestDBContextToken(keyID, "wrong-secret-0123456789abcdef0123456789", appRole, "alice", "org_a", 5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	var forgedCount int
	if err := forgedTx.QueryRowContext(ctx, `SELECT COUNT(*) FROM transcriptions`).Scan(&forgedCount); err != nil || forgedCount != 0 {
		t.Fatalf("forged GUC read transcriptions: count=%d err=%v (want 0, nil)", forgedCount, err)
	}
	if _, err := forgedTx.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id, owner_org_id) VALUES ('forged', 'p', 'alice', 'org_a')`); !isPGPermissionDenied(err) {
		t.Fatalf("forged GUC INSERT transcriptions: got %v, want SQLSTATE 42501", err)
	}
	_ = forgedTx.Rollback()

	// 5. Cross-tenant, cross-org, personal-vs-org, tightened audio_assets, and 1-conn non-leakage.
	if _, err := s.GetTranscription(bobOrgBCtx, aliceTxID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("bob read alice user-scope transcription: got %v, want ErrNoRows", err)
	}
	if _, err := s.GetTranscription(bobLocalCtx, aliceLocalTxID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("bob read alice install:local transcription: got %v, want ErrNoRows", err)
	}
	if _, err := s.GetTranscription(aliceOrgBCtx, aliceTxID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("alice(org_b) read alice(org_a) transcription: got %v, want ErrNoRows", err)
	}
	if _, err := s.GetTranscription(alicePersonalCtx, aliceTxID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("alice(personal) read alice(org_a) transcription: got %v, want ErrNoRows", err)
	}
	if err := s.withTx(bobOrgBCtx, &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(bobOrgBCtx, `SELECT COUNT(*) FROM audio_assets WHERE owner_id = $1`, aliceTxID).Scan(&n); err != nil || n != 0 {
			return fmt.Errorf("bob saw %d of alice audio_assets (err=%v)", n, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("tightened audio_assets read check: %v", err)
	}
	if err := s.withTx(bobOrgBCtx, nil, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(bobOrgBCtx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
			VALUES (1, 'transcription', $1, 'local_file', 'spoof.wav', 'audio/wav', 1, 1)`, aliceTxID)
		return err
	}); !isPGPermissionDenied(err) {
		t.Fatalf("bob inserted audio_asset targeting alice transcription: got %v, want SQLSTATE 42501", err)
	}
	var leaked int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM transcriptions`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("pooled connection leaked kombify.ctx_token: count=%d err=%v", leaked, err)
	}

	// 6. DeleteRecordingSession + DeleteTranscription work cleanly under forced RLS with zero orphans.
	if err := s.DeleteRecordingSession(aliceOrgACtx, recID); err != nil {
		t.Fatalf("alice DeleteRecordingSession under FORCE RLS: %v", err)
	}
	if err := s.DeleteTranscription(aliceOrgACtx, aliceTxID); err != nil {
		t.Fatalf("alice DeleteTranscription under FORCE RLS: %v", err)
	}
	var orphanAssets int
	if err := adminDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets WHERE owner_id = $1`, aliceTxID).Scan(&orphanAssets); err != nil || orphanAssets != 0 {
		t.Fatalf("DeleteTranscription left %d orphan audio_assets (err=%v)", orphanAssets, err)
	}

	// 7. RunRetentionPass under speechkit_system succeeds (refused on runtime role) and DSAR erasure works.
	if err := s.RunRetentionPass(); !errors.Is(err, ErrPostgresRuntimeRole) {
		t.Fatalf("RunRetentionPass on runtime store: got %v, want ErrPostgresRuntimeRole", err)
	}
	if err := sysStore.RunRetentionPass(); err != nil {
		t.Fatalf("sysStore.RunRetentionPass under FORCE RLS: %v", err)
	}
	erased, err := sysStore.DeleteSubject(ctx, "alice")
	if err != nil {
		t.Fatalf("sysStore DeleteSubject(alice): %v", err)
	}
	if _, err := s.CreateTranscription(aliceOrgACtx, "blocked while fenced", "en", "whisper", "base", 100, 10, nil); err == nil {
		t.Fatal("runtime insert for fenced subject alice succeeded; SECURITY DEFINER fence trigger failed under FORCE RLS")
	}
	if len(erased.WakewordAudioPaths) > 0 {
		if err := sysStore.ClearPendingWakeword(ctx, SubjectReference("alice"), erased.WakewordAudioPaths); err != nil {
			t.Fatalf("sysStore ClearPendingWakeword(alice): %v", err)
		}
	}
	if err := sysStore.FinishErasure(ctx, SubjectReference("alice")); err != nil {
		t.Fatalf("sysStore FinishErasure(alice): %v", err)
	}
	if got, err := s.GetTranscription(bobOrgBCtx, bobTxID); err != nil || got.Text != "bob org_b secret" {
		t.Fatalf("bob data affected by alice erasure: got=%+v err=%v", got, err)
	}
	for _, forbidden := range []string{"voice_turn_receipts", "voice_execution_attempts", "voice_execution_keys", "voice_execution_pending", "kombify_ctx.keys"} {
		var n int
		if err := sysStore.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+forbidden).Scan(&n); err == nil {
			t.Fatalf("system role must not read %s", forbidden)
		}
	}

	// 8. M2: EXPLAIN (ANALYZE, BUFFERS) InitPlan check on BOTH transcriptions AND
	//    nested-EXISTS child tables (customization_words and audio_assets).
	for i := 0; i < 50; i++ {
		if _, err := s.CreateTranscription(bobOrgBCtx, fmt.Sprintf("bench-row-%02d", i), "en", "whisper", "base", 500, 20, nil); err != nil {
			t.Fatalf("seed bench row %d: %v", i, err)
		}
	}
	bobAudioPath := filepath.Join(sharedAudioDir, "bob-bench.wav")
	if err := os.WriteFile(bobAudioPath, []byte("bob-audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.withTx(bobOrgBCtx, nil, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(bobOrgBCtx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
			VALUES (1, 'transcription', $1, 'local_file', $2, 'audio/wav', 9, 100)`, bobTxID, bobAudioPath)
		return err
	}); err != nil {
		t.Fatalf("seed bob audio_asset for EXPLAIN: %v", err)
	}
	for _, check := range []struct {
		name  string
		query string
	}{
		{"transcriptions", `EXPLAIN (ANALYZE, BUFFERS) SELECT id, text FROM transcriptions ORDER BY id DESC LIMIT 20`},
		{"customization_words (nested EXISTS)", `EXPLAIN (ANALYZE, BUFFERS) SELECT id, term FROM customization_words ORDER BY id LIMIT 20`},
		{"audio_assets (nested EXISTS)", `EXPLAIN (ANALYZE, BUFFERS) SELECT id, path FROM audio_assets ORDER BY id LIMIT 20`},
	} {
		if err := s.withTx(bobOrgBCtx, &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(bobOrgBCtx, check.query)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			var lines []string
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					return err
				}
				lines = append(lines, line)
			}
			plan := strings.Join(lines, "\n")
			t.Logf("EXPLAIN (ANALYZE, BUFFERS) %s:\n%s", check.name, plan)
			if !strings.Contains(plan, "InitPlan") {
				return fmt.Errorf("%s: expected PostgreSQL InitPlan caching for kombify_ctx scalar subqueries, got plan:\n%s", check.name, plan)
			}
			return rows.Err()
		}); err != nil {
			t.Fatalf("EXPLAIN InitPlan check (%s): %v", check.name, err)
		}
	}
}
