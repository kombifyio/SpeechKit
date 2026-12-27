package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
)

// Postgres: the erasure of a subject waits for a writer of that subject that is
// already inside its transaction, deletes and records what that writer
// committed, and refuses every writer after the fence, as the runtime role the
// server runs as while cross-tenant erasure runs under the dedicated system
// role. SPEECHKIT_POSTGRES_TEST_DSN as for the runtime-role tests.
func TestPostgresSubjectErasureFenceAndCapture(t *testing.T) {
	ctx := context.Background()
	f := postgresRuntimeStore(t)
	writer, err := sql.Open("pgx", f.appDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	early := filepath.Join(f.system.audioDir, "early.wav")
	late := filepath.Join(f.system.audioDir, "late.wav")
	for _, path := range []string{early, late} {
		if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	insertAudio := func(q interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}, owner int64, path string) error {
		_, err := q.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
			VALUES (1, 'transcription', $1, 'local_file', $2, 'audio/wav', 5, 0)`, owner, path)
		return err
	}
	etx := f.beginAs(t, ctx, writer, "alice", "", nil)
	var earlyID int64
	if err := etx.QueryRowContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice') RETURNING id`).Scan(&earlyID); err != nil {
		_ = etx.Rollback()
		t.Fatal(err)
	}
	if err := insertAudio(etx, earlyID, early); err != nil {
		_ = etx.Rollback()
		t.Fatal(err)
	}
	if err := etx.Commit(); err != nil {
		t.Fatal(err)
	}

	// A writer of alice is inside its transaction (past the fence check) when
	// the erasure starts; it adds audio while the erasure waits, then commits.
	wtx := f.beginAs(t, ctx, writer, "alice", "", nil)
	var lateID int64
	if err := wtx.QueryRowContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t2', 'p', 'alice') RETURNING id`).Scan(&lateID); err != nil {
		_ = wtx.Rollback()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := f.system.DeleteSubject(ctx, "alice"); done <- err }()
	time.Sleep(500 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("the erasure must wait for the writer already past the fence: %v", err)
	default:
	}
	if err := insertAudio(wtx, lateID, late); err != nil {
		_ = wtx.Rollback()
		t.Fatal(err)
	}
	if err := wtx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("erasure: %v", err)
	}
	for _, path := range []string{early, late} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s remains: %v", filepath.Base(path), err)
		}
	}
	var n int
	if err := f.system.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_assets`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("audio rows remain: %d %v", n, err)
	}

	// After the fence: refused, as the runtime role under verified DB context.
	ftx := f.beginAs(t, ctx, writer, "alice", "", nil)
	_, err = ftx.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t3', 'p', 'alice')`)
	_ = ftx.Rollback()
	if err == nil || !strings.Contains(err.Error(), "subject erasure in progress") {
		t.Fatalf("a writer after the fence: want refused, got %v", err)
	}
	atx := f.beginAs(t, ctx, writer, "alice", "", nil)
	err = insertAudio(atx, lateID, filepath.Join(f.system.audioDir, "orphan.wav"))
	_ = atx.Rollback()
	if err == nil || !strings.Contains(err.Error(), "audio asset owner does not exist") {
		t.Fatalf("audio for an erased transcription: want refused, got %v", err)
	}
	ref := SubjectReference("alice")
	if err := f.system.FinishErasure(ctx, ref); err != nil {
		t.Fatal(err)
	}
	ptx := f.beginAs(t, ctx, writer, "alice", "", nil)
	if _, err := ptx.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t4', 'p', 'alice')`); err != nil {
		_ = ptx.Rollback()
		t.Fatalf("after completion the subject may write again: %v", err)
	}
	if err := ptx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// Postgres scoped erasure with audio: runtime writes under verified DB context,
// cross-tenant erasure under the dedicated system role.
func TestPostgresScopedSubjectErasureWithAudio(t *testing.T) {
	ctx := context.Background()
	f := postgresRuntimeStore(t)
	aliceCtx := f.ctxFor(ctx, "alice", "")
	scopeID, err := f.runtime.scopeIDForScope(aliceCtx, speechstorage.Scope{UserID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(f.system.audioDir, "scoped.wav")
	if err := os.WriteFile(file, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.withTx(aliceCtx, nil, func(tx *sql.Tx) error {
		var id int64
		if err := tx.QueryRowContext(aliceCtx, `INSERT INTO transcriptions (text, provider, scope_id) VALUES ('t', 'p', $1) RETURNING id`, scopeID).Scan(&id); err != nil {
			return err
		}
		_, err := tx.ExecContext(aliceCtx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
			VALUES ($1, 'transcription', $2, 'local_file', $3, 'audio/wav', 5, 0)`, scopeID, id, file)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// The same scoped rows remain intact for the original host when a
	// participant without access to the writer's storage reaches them first.
	t.Run("hosted participant blocks before removal", func(t *testing.T) {
		t.Setenv("K_SERVICE", "speechkit-subject-rights")
		replica, err := NewPostgresSystemStore(StoreConfig{Backend: "postgres", PostgresDSN: f.sysDSN, PostgresSystemRole: true})
		if err != nil {
			t.Fatal(err)
		}
		defer replica.Close()
		replica.audioDir = t.TempDir()
		if _, err := replica.CountSubject(ctx, "alice"); !errors.Is(err, ErrSubjectFilesUnavailable) {
			t.Fatalf("hosted inventory: %v", err)
		}
		if _, err := replica.DeleteSubject(ctx, "alice"); !errors.Is(err, ErrSubjectFilesUnavailable) {
			t.Fatalf("hosted erasure: %v", err)
		}
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("writer lost the recorded file: %v", err)
		}
	})
	out, err := f.system.DeleteSubject(ctx, "alice")
	if err != nil {
		t.Fatalf("scoped erasure: %v", err)
	}
	if out.Rows["storage_scopes"] != 1 {
		t.Fatalf("scope not deleted: %v", out.Rows)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("scoped audio remains: %v", err)
	}
}

type postgresErasureFixture struct {
	runtime *PostgresStore
	system  *PostgresStore
	admin   string
	appDSN  string
	sysDSN  string
	appRole string
	keyID   string
	secret  string
}

func (f postgresErasureFixture) token(sub, org string) string {
	return signTestDBContextToken(f.keyID, f.secret, f.appRole, sub, org, 5*time.Minute)
}

func (f postgresErasureFixture) ctxFor(ctx context.Context, sub, org string) context.Context {
	return WithDBContextToken(ctx, f.token(sub, org))
}

func (f postgresErasureFixture) beginAs(t *testing.T, ctx context.Context, db *sql.DB, sub, org string, opts *sql.TxOptions) *sql.Tx {
	t.Helper()
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_catalog.set_config('kombify.ctx_token', $1, true)`, f.token(sub, org)); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	return tx
}

func postgresRuntimeStore(t *testing.T) postgresErasureFixture {
	t.Helper()
	ctx := context.Background()
	admin, exec := runtimeRoleAdmin(t)
	appRole := freshRole("sk_app")
	sysRole := freshRole("sk_sys")
	exec(`CREATE ROLE ` + appRole + ` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`)
	exec(`CREATE ROLE ` + sysRole + ` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`)
	const keyID = "sk-erasure-test-k1"
	const keySecret = "erasure-test-secret-0123456789abcdef0123456789"
	migratePostgresForRuntimeTest(t, ctx, admin, appRole, sysRole, keyID, keySecret)
	t.Setenv("APPDATA", t.TempDir())
	audioDir := t.TempDir()
	appDSN := dsnAs(t, admin, appRole)
	runtime, err := NewPostgresStore(StoreConfig{Backend: "postgres", PostgresDSN: appDSN, PostgresRuntimeRole: true})
	if err != nil {
		t.Fatalf("runtime store: %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	runtime.audioDir = audioDir
	sysDSN := dsnAs(t, admin, sysRole)
	system, err := NewPostgresSystemStore(StoreConfig{Backend: "postgres", PostgresDSN: sysDSN, PostgresSystemRole: true})
	if err != nil {
		t.Fatalf("system store: %v", err)
	}
	t.Cleanup(func() { _ = system.Close() })
	system.audioDir = audioDir
	return postgresErasureFixture{
		runtime: runtime,
		system:  system,
		admin:   admin,
		appDSN:  appDSN,
		sysDSN:  sysDSN,
		appRole: appRole,
		keyID:   keyID,
		secret:  keySecret,
	}
}

// An instance that ran the ORIGINAL 032 (pending files only) upgrades through
// the hosted route: 034..044 arrive first, the active DB-context key is
// registered in kombify_ctx.keys, then MigrateHostedPostgres completes through
// 045 idempotently and authenticated runtime owner inserts keep working.
func TestPostgresUpgradeFromOriginal032(t *testing.T) {
	ctx := context.Background()
	admin, exec := runtimeRoleAdmin(t)
	role := freshRole("sk_app")
	exec(`CREATE ROLE ` + role + ` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`)
	db, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := ensureSchemaMigrations(ctx, db, "postgres"); err != nil {
		t.Fatal(err)
	}
	for _, m := range postgresMigrations() {
		if err := applyMigration(ctx, db, "postgres", m); err != nil {
			t.Fatalf("%s: %v", m.version, err)
		}
		if m.version == "postgres:032_subject_erasure_pending_files" {
			break
		}
	}
	var fences sql.NullString
	if err := db.QueryRow(`SELECT to_regclass('subject_erasure_fences')::text`).Scan(&fences); err != nil || fences.Valid {
		t.Fatalf("the original 032 must not create the fence table: %v %v", fences, err)
	}
	var prefixTo044 []string
	after032 := false
	for _, m := range PostgresSchemaMigrations() {
		if m.ID == "032_subject_erasure_pending_files" {
			after032 = true
			continue
		}
		if !after032 {
			continue
		}
		if m.ID == "045_tenant_rls_enforcement" {
			break
		}
		prefixTo044 = append(prefixTo044, m.ID)
	}
	if _, err := ApplyPostgresSchemaPrefix(ctx, db, prefixTo044, nil, role); err != nil {
		t.Fatalf("hosted upgrade 034..044: %v", err)
	}
	const upgradeKeyID = "sk-upgrade-032-k1"
	const upgradeKeySecret = "upgrade-032-secret-0123456789abcdef0123456789"
	if err := RegisterPostgresContextKey(ctx, db, upgradeKeyID, []byte(upgradeKeySecret), time.Now().UTC().Add(-time.Minute), time.Time{}, []string{role}); err != nil {
		t.Fatalf("register context key before 045: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := MigrateHostedPostgres(ctx, admin, role, nil); err != nil {
			t.Fatalf("hosted pass %d: %v", i, err)
		}
	}
	runtime, err := sql.Open("pgx", dsnAs(t, admin, role))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	rtx, err := runtime.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rtx.ExecContext(ctx, `SELECT pg_catalog.set_config('kombify.ctx_token', $1, true)`, signTestDBContextToken(upgradeKeyID, upgradeKeySecret, role, "alice", "", 5*time.Minute)); err != nil {
		_ = rtx.Rollback()
		t.Fatal(err)
	}
	if _, err := rtx.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice')`); err != nil {
		_ = rtx.Rollback()
		t.Fatalf("owner insert after the upgrade: %v", err)
	}
	if err := rtx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := openRuntime(t, dsnAs(t, admin, role)); err != nil {
		t.Fatalf("runtime role after the upgrade: %v", err)
	}
}

// Account tables are fenced. Subject data takes the write lock first, while
// service-wide replay protection must stay available during erasure.
func TestPostgresEveryAccountTableIsFencedAndLocked(t *testing.T) {
	f := postgresRuntimeStore(t)
	s := f.runtime
	rows, err := s.db.Query(`SELECT c.table_name, c.column_name FROM information_schema.columns c
		JOIN pg_tables p ON p.tablename = c.table_name AND p.schemaname = c.table_schema
		WHERE c.table_schema = current_schema() AND c.column_name IN ('owner_user_id', 'user_id')`)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			t.Fatal(err)
		}
		found[table] = column
	}
	_ = rows.Close()
	// Account tables this participant does not erase, each with its reason. A
	// new account table fails here until it is erased or listed.
	notErasedHere := map[string]string{
		"voice_execution_attempts": "remote voice execution journal: pseudonymised by the voice-turn participant (postgres:041)",
		"voice_execution_keys":     "remote voice execution journal: pseudonymised by the voice-turn participant (postgres:041)",
		"voice_execution_pending":  "remote voice recovery routing: blocks the voice-turn participant while present (postgres:041)",
	}
	for table, column := range found {
		if subjectRootTables[table] != column && notErasedHere[table] == "" {
			t.Errorf("%s.%s names an account but is neither erased (subjectRootTables) nor listed with a reason", table, column)
		}
	}
	for table := range subjectRootTables {
		if _, ok := found[table]; !ok {
			t.Errorf("subjectRootTables lists %s, which names no account", table)
		}
	}
	has := func(table, trigger string) bool {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM pg_trigger WHERE tgname = $1 AND tgrelid = to_regclass($2)`, trigger, table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	for table := range found {
		if !has(table, table+"_subject_erasure_fence") {
			t.Errorf("%s is not fenced", table)
		}
	}
	tables, err := s.db.Query(`SELECT tablename FROM pg_tables WHERE schemaname = current_schema()
		AND tablename NOT IN ('schema_migrations', 'schema_migration_operations', 'subject_erasure_pending_files', 'subject_erasure_fences')`)
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for tables.Next() {
		var table string
		if err := tables.Scan(&table); err != nil {
			t.Fatal(err)
		}
		all = append(all, table)
	}
	_ = tables.Close()
	for _, table := range all {
		if table == "speechkit_edge_nonces" {
			if has(table, table+"_subject_write_lock") {
				t.Error("subject erasure must not block service-wide edge nonce claims")
			}
			continue
		}
		if !has(table, table+"_subject_write_lock") {
			t.Errorf("%s does not take the write lock", table)
		}
	}
}

// UpdateTranscriptionAudio's statement order (update the transcription, then
// insert its audio, whose scope foreign key needs the scope row) racing an
// erasure: the writer took the write lock at its first statement, the erasure
// waits for it, no deadlock, and the writer's audio is erased with its path.
func TestPostgresAudioUpdateDuringErasureNoDeadlock(t *testing.T) {
	ctx := context.Background()
	f := postgresRuntimeStore(t)
	writer, err := sql.Open("pgx", f.appDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	aliceCtx := f.ctxFor(ctx, "alice", "")
	scopeID, err := f.runtime.scopeIDForScope(aliceCtx, speechstorage.Scope{UserID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	stx := f.beginAs(t, ctx, writer, "alice", "", nil)
	var id int64
	if err := stx.QueryRowContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id, scope_id) VALUES ('t', 'p', 'alice', $1) RETURNING id`, scopeID).Scan(&id); err != nil {
		_ = stx.Rollback()
		t.Fatal(err)
	}
	if err := stx.Commit(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(f.system.audioDir, "updated.wav")
	if err := os.WriteFile(file, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	wtx := f.beginAs(t, ctx, writer, "alice", "", nil)
	if _, err := wtx.ExecContext(ctx, `UPDATE transcriptions SET text = 'u' WHERE id = $1`, id); err != nil {
		_ = wtx.Rollback()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := f.system.DeleteSubject(ctx, "alice"); done <- err }()
	time.Sleep(500 * time.Millisecond)
	if _, err := wtx.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
		VALUES ($1, 'transcription', $2, 'local_file', $3, 'audio/wav', 5, 0)`, scopeID, id, file); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("writer audio insert: %v", err)
	}
	if err := wtx.Commit(); err != nil {
		t.Fatalf("writer commit: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("erasure: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("erasure did not finish")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the updated audio remains: %v", err)
	}
}

// A writer outside READ COMMITTED cannot write at all, so a repeatable-read
// snapshot that predates a fence can never admit new owner data.
func TestPostgresRepeatableReadWriterRefused(t *testing.T) {
	ctx := context.Background()
	f := postgresRuntimeStore(t)
	writer, err := sql.Open("pgx", f.appDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	rr := f.beginAs(t, ctx, writer, "alice", "", &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	defer rr.Rollback() //nolint:errcheck
	var one int
	if err := rr.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		t.Fatal(err)
	}
	if _, err := f.system.DeleteSubject(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	_, err = rr.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice')`)
	if err == nil || !strings.Contains(err.Error(), "READ COMMITTED") {
		t.Fatalf("a repeatable-read writer: want refused, got %v", err)
	}
}

// Overlapping requests on Postgres: a pending file keeps the fence against a
// request that finds nothing, and the writer stays refused.
func TestPostgresOverlappingErasureKeepsFence(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	ctx := context.Background()
	f := postgresRuntimeStore(t)
	writer, err := sql.Open("pgx", f.appDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	dir := filepath.Join(f.system.audioDir, "held")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "a.wav")
	if err := os.WriteFile(file, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	stx := f.beginAs(t, ctx, writer, "alice", "", nil)
	var id int64
	if err := stx.QueryRowContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice') RETURNING id`).Scan(&id); err != nil {
		_ = stx.Rollback()
		t.Fatal(err)
	}
	if _, err := stx.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
		VALUES (1, 'transcription', $1, 'local_file', $2, 'audio/wav', 5, 0)`, id, file); err != nil {
		_ = stx.Rollback()
		t.Fatal(err)
	}
	if err := stx.Commit(); err != nil {
		t.Fatal(err)
	}
	unblock := blockFileRemoval(t, dir, file)
	if _, err := f.system.DeleteSubject(ctx, "alice"); err == nil {
		t.Fatal("erasure must stay incomplete")
	}
	ref := SubjectReference("alice")
	if err := f.system.FinishErasure(ctx, ref); err == nil {
		t.Fatal("an overlapping request lifted the fence")
	}
	ftx := f.beginAs(t, ctx, writer, "alice", "", nil)
	_, err = ftx.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('w', 'p', 'alice')`)
	_ = ftx.Rollback()
	if err == nil || !strings.Contains(err.Error(), "subject erasure in progress") {
		t.Fatalf("writer during the pending cleanup: want the fence, got %v", err)
	}
	unblock()
	if _, err := f.system.ResumeErasure(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if err := f.system.FinishErasure(ctx, ref); err != nil {
		t.Fatal(err)
	}
}

// pg_temp cannot stand in for a real table: the trigger functions name every
// table with its schema and run with search_path pg_catalog, pg_temp. A
// runtime-role session that creates temporary look-alikes, or runs with an
// empty search_path, still meets the real fence and owner check.
func TestPostgresTempShadowingRefused(t *testing.T) {
	ctx := context.Background()
	f := postgresRuntimeStore(t)
	adminDB, err := sql.Open("pgx", f.admin)
	if err != nil {
		t.Fatal(err)
	}
	defer adminDB.Close()
	if _, err := adminDB.ExecContext(ctx, `INSERT INTO subject_erasure_fences (subject, subject_ref, created_at) VALUES ('alice', $1, 0)`, SubjectReference("alice")); err != nil {
		t.Fatal(err)
	}
	conn, err := sql.Open("pgx", f.appDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetMaxOpenConns(1)
	var schema string
	if err := conn.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TEMP TABLE subject_erasure_fences (subject TEXT, subject_ref TEXT, created_at BIGINT)`,
		`CREATE TEMP TABLE transcriptions (id BIGINT)`,
		`CREATE TEMP TABLE quick_notes (id BIGINT)`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	atx := f.beginAs(t, ctx, conn, "alice", "", nil)
	_, err = atx.ExecContext(ctx, `INSERT INTO `+schema+`.transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice')`)
	_ = atx.Rollback()
	if err == nil || !strings.Contains(err.Error(), "subject erasure in progress") {
		t.Fatalf("a temporary fence table must not hide the real fence: %v", err)
	}
	otx := f.beginAs(t, ctx, conn, "alice", "", nil)
	_, err = otx.ExecContext(ctx, `INSERT INTO `+schema+`.audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
		VALUES (1, 'transcription', 999999, 'local_file', '/x', 'audio/wav', 1, 0)`)
	_ = otx.Rollback()
	if err == nil || !strings.Contains(err.Error(), "audio asset owner does not exist") {
		t.Fatalf("a temporary transcriptions table must not satisfy the owner check: %v", err)
	}
	if _, err := conn.ExecContext(ctx, `SET search_path = ''`); err != nil {
		t.Fatal(err)
	}
	btx := f.beginAs(t, ctx, conn, "bob", "", nil)
	if _, err := btx.ExecContext(ctx, `INSERT INTO `+schema+`.transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'bob')`); err != nil {
		_ = btx.Rollback()
		t.Fatalf("an empty search_path must not break writes (42P01): %v", err)
	}
	if err := btx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// The deploy window: the protocol is installed while the runtime role holds
// only its grants from before (no grant on the erasure tables yet). Its writes
// and deletes still pass, because the trigger functions run as their owner:
// no 42501.
func TestPostgresDeployWindowNo42501(t *testing.T) {
	ctx := context.Background()
	admin, exec := runtimeRoleAdmin(t)
	role := freshRole("sk_app")
	exec(`CREATE ROLE ` + role + ` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`)
	db, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := ensureSchemaMigrations(ctx, db, "postgres"); err != nil {
		t.Fatal(err)
	}
	chain := postgresMigrations()
	i := 0
	for ; i < len(chain); i++ {
		if chain[i].version == "postgres:032_subject_erasure_pending_files" {
			break
		}
		if err := applyMigration(ctx, db, "postgres", chain[i]); err != nil {
			t.Fatalf("%s: %v", chain[i].version, err)
		}
	}
	if err := grantPostgresRuntimeRole(ctx, db, role); err != nil {
		t.Fatal(err)
	}
	for ; i < len(chain); i++ {
		if chain[i].version == "postgres:045_tenant_rls_enforcement" {
			break
		}
		if err := applyMigration(ctx, db, "postgres", chain[i]); err != nil {
			t.Fatalf("%s: %v", chain[i].version, err)
		}
	}
	runtime, err := sql.Open("pgx", dsnAs(t, admin, role))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	var id int64
	if err := runtime.QueryRowContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice') RETURNING id`).Scan(&id); err != nil {
		t.Fatalf("runtime insert in the deploy window: %v", err)
	}
	if _, err := runtime.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
		VALUES (1, 'transcription', $1, 'local_file', '/w.wav', 'audio/wav', 1, 0)`, id); err != nil {
		t.Fatalf("runtime audio insert in the deploy window: %v", err)
	}
	if _, err := runtime.ExecContext(ctx, `DELETE FROM transcriptions WHERE id = $1`, id); err != nil {
		t.Fatalf("runtime delete in the deploy window (records the file as the owner): %v", err)
	}
	var recorded int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM subject_erasure_pending_files WHERE subject_ref = $1 AND path = '/w.wav'`, SubjectReference("alice")).Scan(&recorded); err != nil || recorded != 1 {
		t.Fatalf("the deletion must be recorded with the same reference as SubjectReference: %d %v", recorded, err)
	}
}

// A writer that is slow or idle inside its transaction holds the shared lock:
// the erasure gives up after its lock timeout instead of stalling every writer,
// and a writer arriving after that is not blocked.
func TestPostgresErasureLockTimeoutIsBounded(t *testing.T) {
	ctx := context.Background()
	f := postgresRuntimeStore(t)
	idle, err := sql.Open("pgx", f.appDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	itx := f.beginAs(t, ctx, idle, "bob", "", nil)
	defer itx.Rollback() //nolint:errcheck
	if _, err := itx.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'bob')`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = f.system.DeleteSubject(ctx, "alice")
	took := time.Since(start)
	if err == nil {
		t.Fatal("the erasure must give up while a writer holds the lock")
	}
	if took > 10*time.Second {
		t.Fatalf("the erasure waited %s; it must be bounded", took)
	}
	t.Logf("erasure gave up after %s: %v", took.Round(time.Millisecond), err)
	other, err := sql.Open("pgx", f.appDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	otx := f.beginAs(t, wctx, other, "carol", "", nil)
	if _, err := otx.ExecContext(wctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'carol')`); err != nil {
		_ = otx.Rollback()
		t.Fatalf("a writer after the erasure gave up must not be stalled: %v", err)
	}
	if err := otx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// A writer that row-locks with SELECT ... FOR UPDATE takes the shared write
// lock first (as remotevoice does): racing an erasure it neither deadlocks nor
// loses its row to an unrecorded cascade.
func TestPostgresForUpdateWriterNoDeadlock(t *testing.T) {
	ctx := context.Background()
	f := postgresRuntimeStore(t)
	writer, err := sql.Open("pgx", f.appDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	stx := f.beginAs(t, ctx, writer, "alice", "", nil)
	var id int64
	if err := stx.QueryRowContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice') RETURNING id`).Scan(&id); err != nil {
		_ = stx.Rollback()
		t.Fatal(err)
	}
	if err := stx.Commit(); err != nil {
		t.Fatal(err)
	}
	wtx := f.beginAs(t, ctx, writer, "alice", "", &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if _, err := wtx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('speechkit-subject-erasure', 0))`); err != nil {
		_ = wtx.Rollback()
		t.Fatal(err)
	}
	var text string
	if err := wtx.QueryRowContext(ctx, `SELECT text FROM transcriptions WHERE id = $1 FOR UPDATE`, id).Scan(&text); err != nil {
		_ = wtx.Rollback()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := f.system.DeleteSubject(ctx, "alice"); done <- err }()
	time.Sleep(300 * time.Millisecond)
	if _, err := wtx.ExecContext(ctx, `UPDATE transcriptions SET text = 'u' WHERE id = $1`, id); err != nil {
		_ = wtx.Rollback()
		t.Fatalf("writer update: %v", err)
	}
	if err := wtx.Commit(); err != nil {
		t.Fatalf("writer commit: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("erasure: %v", err)
	}
}

// The erasure's lock hold: the deleting transaction for one account among
// others, with owner indexes. Logged as a measurement.
func TestPostgresErasureLockHoldTime(t *testing.T) {
	ctx := context.Background()
	f := postgresRuntimeStore(t)
	adminDB, err := sql.Open("pgx", f.admin)
	if err != nil {
		t.Fatal(err)
	}
	defer adminDB.Close()
	for _, owner := range []string{"alice", "bob"} {
		if _, err := adminDB.ExecContext(ctx, `
			WITH t AS (INSERT INTO transcriptions (text, provider, owner_user_id)
			           SELECT 'x', 'p', $1 FROM generate_series(1, 2000) RETURNING id)
			INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
			SELECT 1, 'transcription', id, 'local_file', $2 || '/' || $1 || id || '.wav', 'audio/wav', 1, 0 FROM t`, owner, f.system.audioDir); err != nil {
			t.Fatal(err)
		}
	}
	for _, index := range []string{"idx_transcriptions_owner_user", "idx_recording_sessions_owner_user", "idx_voice_agent_sessions_owner_user", "idx_storage_scopes_user"} {
		var n int
		if err := adminDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_indexes WHERE indexname = $1`, index).Scan(&n); err != nil || n != 1 {
			t.Errorf("missing index %s", index)
		}
	}
	tx, err := f.system.beginErasureTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()
	// A writer of another account issued while the erasure runs: how long it
	// waits is the stall the erasure lock causes.
	stalled := make(chan time.Duration, 1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		w := time.Now()
		_, _ = adminDB.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('w', 'p', 'carol')`)
		stalled <- time.Since(w)
	}()
	start := time.Now()
	if _, err := f.system.DeleteSubject(ctx, "alice"); err != nil {
		t.Fatalf("erasure: %v", err)
	}
	t.Logf("a concurrent writer of another account waited %s", (<-stalled).Round(time.Millisecond))
	// An upper bound of the lock hold: it includes the 2000 file checks that
	// run after the commit, outside the lock.
	t.Logf("DeleteSubject for 2000 transcriptions and 2000 audio rows among 4000 (upper bound of the lock hold): %s", time.Since(start).Round(time.Millisecond))
	var left int
	if err := adminDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM transcriptions WHERE owner_user_id = 'alice'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("rows left: %d %v", left, err)
	}
}

// Retention on Postgres, under the dedicated cross-tenant system role: several
// assets evicted, rows first and files after the commit, no record left behind.
func TestPostgresRetentionEvictsSeveralAssetsCleanly(t *testing.T) {
	ctx := context.Background()
	f := postgresRuntimeStore(t)
	adminDB, err := sql.Open("pgx", f.admin)
	if err != nil {
		t.Fatal(err)
	}
	defer adminDB.Close()
	var files []string
	for i := 0; i < 3; i++ {
		file := filepath.Join(f.system.audioDir, fmt.Sprintf("old-%d.wav", i))
		if err := os.WriteFile(file, []byte("audio"), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
		if _, err := adminDB.ExecContext(ctx, `WITH t AS (INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice') RETURNING id)
			INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
			SELECT 1, 'transcription', id, 'local_file', $1, 'audio/wav', 5, 0 FROM t`, file); err != nil {
			t.Fatal(err)
		}
	}
	if removed := f.system.removeAudioCreatedBefore(time.Now().Add(time.Hour)); removed != 3 {
		t.Fatalf("removed %d of 3", removed)
	}
	for _, path := range files {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s remains: %v", filepath.Base(path), err)
		}
	}
	var assets, recorded int
	if err := adminDB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM audio_assets), (SELECT COUNT(*) FROM subject_erasure_pending_files)`).Scan(&assets, &recorded); err != nil {
		t.Fatal(err)
	}
	if assets != 0 || recorded != 0 {
		t.Fatalf("audio rows %d, stale records %d", assets, recorded)
	}
}

// The runtime role's privileges on the erasure tables are exactly what the
// server uses, from the migration (deploy window, no grant step) and from the
// grant step alike; the store's remover works in the deploy window.
func TestPostgresRuntimeRoleMinimalErasureGrants(t *testing.T) {
	ctx := context.Background()
	admin, exec := runtimeRoleAdmin(t)
	role := freshRole("sk_app")
	exec(`CREATE ROLE ` + role + ` LOGIN PASSWORD 'runtime' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`)
	db, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := ensureSchemaMigrations(ctx, db, "postgres"); err != nil {
		t.Fatal(err)
	}
	chain := postgresMigrations()
	i := 0
	for ; chain[i].version != "postgres:032_subject_erasure_pending_files"; i++ {
		if err := applyMigration(ctx, db, "postgres", chain[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := grantPostgresRuntimeRole(ctx, db, role); err != nil {
		t.Fatal(err)
	}
	// An unrelated role that may insert transcriptions (an ETL job), holding
	// grants an earlier unreleased step handed out by discovery.
	etl := freshRole("sk_etl")
	exec(`CREATE ROLE ` + etl + ` LOGIN PASSWORD 'etl' NOSUPERUSER NOBYPASSRLS`)
	exec(`GRANT INSERT ON transcriptions TO ` + etl)
	rctx := withMigrationRuntimeRole(ctx, role)
	const minGrantKeyID = "sk-min-grants-k1"
	const minGrantSecret = "min-grants-secret-0123456789abcdef0123456789"
	for ; i < len(chain); i++ {
		if chain[i].version == "postgres:040_subject_erasure_clean_handles" {
			exec(`GRANT DELETE ON subject_erasure_pending_files TO ` + etl)
			exec(`GRANT INSERT, DELETE ON subject_erasure_fences TO ` + etl)
			exec(`GRANT SELECT ON subject_erasure_pending_files TO PUBLIC`)
		}
		if chain[i].version == "postgres:045_tenant_rls_enforcement" {
			// Satisfy H2 in-DB prerequisite guard before enforcing 045 FORCE RLS.
			if err := RegisterPostgresContextKey(ctx, db, minGrantKeyID, []byte(minGrantSecret), time.Now().UTC().Add(-time.Minute), time.Time{}, []string{"speechkit_app", role}); err != nil {
				t.Fatalf("register context key before 045: %v", err)
			}
		}
		if err := applyMigration(rctx, db, "postgres", chain[i]); err != nil {
			t.Fatal(err)
		}
	}
	var publicGrants int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_class c, aclexplode(c.relacl) a WHERE c.relname IN ('subject_erasure_pending_files', 'subject_erasure_fences') AND a.grantee = 0`).Scan(&publicGrants); err != nil || publicGrants != 0 {
		t.Errorf("PUBLIC keeps %d grants on the erasure tables (%v)", publicGrants, err)
	}
	for _, priv := range []string{"subject_erasure_pending_files:DELETE", "subject_erasure_fences:INSERT", "subject_erasure_fences:DELETE"} {
		parts := strings.SplitN(priv, ":", 2)
		var has bool
		if err := db.QueryRowContext(ctx, `SELECT has_table_privilege($1, $2, $3)`, etl, parts[0], parts[1]).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if has {
			t.Errorf("an unrelated role keeps %s %s on the erasure tables", parts[0], parts[1])
		}
	}
	want := map[string]bool{
		"subject_erasure_pending_files:SELECT": true, "subject_erasure_pending_files:DELETE": true,
		"subject_erasure_pending_files:INSERT": false, "subject_erasure_pending_files:UPDATE": false,
		"subject_erasure_fences:SELECT": false, "subject_erasure_fences:INSERT": false, "subject_erasure_fences:DELETE": false,
		"subject_erasure_fences:UPDATE": false,
	}
	check := func(stage string) {
		for key, expected := range want {
			parts := strings.SplitN(key, ":", 2)
			var has bool
			if err := db.QueryRowContext(ctx, `SELECT has_table_privilege($1, $2, $3)`, role, parts[0], parts[1]).Scan(&has); err != nil {
				t.Fatal(err)
			}
			if has != expected {
				t.Errorf("%s: %s %s = %v, want %v", stage, parts[0], parts[1], has, expected)
			}
		}
	}
	check("deploy window (migration only)")
	t.Setenv("APPDATA", t.TempDir())
	s, err := NewPostgresStore(StoreConfig{Backend: "postgres", PostgresDSN: dsnAs(t, admin, role), PostgresRuntimeRole: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.audioDir = t.TempDir()
	file := filepath.Join(s.audioDir, "w.wav")
	if err := os.WriteFile(file, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	aliceTok := signTestDBContextToken(minGrantKeyID, minGrantSecret, role, "alice", "", 5*time.Minute)
	aliceCtx := WithDBContextToken(ctx, aliceTok)
	if _, err := db.ExecContext(ctx, `INSERT INTO subject_erasure_pending_files (subject_ref, kind, path, created_at) VALUES ($1, 'managed', $2, 0)`, SubjectReference("alice"), file); err != nil {
		t.Fatal(err)
	}
	if err := s.removeManagedFile(aliceCtx, file); err != nil {
		t.Fatalf("the store's remover in the deploy window: %v", err)
	}
	var left int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM subject_erasure_pending_files`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("record left: %d %v", left, err)
	}
	if err := grantPostgresRuntimeRole(ctx, db, role); err != nil {
		t.Fatal(err)
	}
	check("after the grant step")
}

// Postgres records a deleted wake-word clip by its handle only: the
// <org>/<user>/<id>.wav path's ids never reach the record.
func TestPostgresWakewordRecordKeepsNoRawIds(t *testing.T) {
	ctx := context.Background()
	f := postgresRuntimeStore(t)
	adminDB, err := sql.Open("pgx", f.admin)
	if err != nil {
		t.Fatal(err)
	}
	defer adminDB.Close()
	if _, err := adminDB.ExecContext(ctx, `INSERT INTO wakeword_activations (id, owner_user_id, owner_org_id, phrase_id, phrase, backend, score, captured_at, uploaded_at, label, audio_path, audio_bytes)
		VALUES ('act-1', 'user-secret', 'org-secret', 'p', 'p', 'b', 0, now(), now(), '', 'org-secret/user-secret/act-1.wav', 1)`); err != nil {
		t.Fatal(err)
	}
	userCtx := f.ctxFor(ctx, "user-secret", "org-secret")
	if _, err := f.runtime.DeleteWakewordActivation(userCtx, "act-1", "user-secret", "org-secret"); err != nil {
		t.Fatal(err)
	}
	var ref, path string
	if err := adminDB.QueryRowContext(ctx, `SELECT subject_ref, path FROM subject_erasure_pending_files WHERE kind = 'wakeword'`).Scan(&ref, &path); err != nil {
		t.Fatal(err)
	}
	if path != FileHandle("org-secret/user-secret/act-1.wav") || ref != SubjectReference("user-secret") || strings.Contains(path, "secret") {
		t.Fatalf("record (%s, %s): want the handle under the owner's reference", ref, path)
	}
	if err := f.runtime.ClearWakewordFileRecord(userCtx, "user-secret", "org-secret/user-secret/act-1.wav"); err != nil {
		t.Fatalf("clear as the runtime role: %v", err)
	}
}

// The SQL handle function equals store.FileHandle, cleaning included.
func TestPostgresFileHandleEqualsGo(t *testing.T) {
	ctx := context.Background()
	f := postgresRuntimeStore(t)
	db, err := sql.Open("pgx", f.admin)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, p := range []string{"x.wav", "org-a/alice/x.wav", "./org-a/alice/x.wav", "org-a//alice/./x.wav", `org-a\alice\x.wav`,
		"a/b/c/d.wav", "org/../alice/x.wav", "org/alice/", "..", ".", "/abs/x.wav"} {
		var got string
		if err := db.QueryRowContext(ctx, `SELECT speechkit_file_handle($1)`, p).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != FileHandle(p) {
			t.Errorf("%q: SQL %q, Go %q", p, got, FileHandle(p))
		}
	}
}

// A configured runtime role that does not exist fails the migration instead
// of committing a protocol nobody may use.
func TestPostgresMissingRuntimeRoleFailsTheMigration(t *testing.T) {
	admin, _ := runtimeRoleAdmin(t)
	err := MigratePostgres(context.Background(), admin, freshRole("sk_missing"))
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("want a refusal for the missing role, got %v", err)
	}
}
