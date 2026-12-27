package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/SpeechKit/app/internal/safepath"
	speechstorage "github.com/kombifyio/SpeechKit/pkg/speechkit/storage"
)

// blockFileRemoval prevents removing file until the returned unblock function
// is called (or the test finishes). On POSIX a read-only parent directory
// refuses unlink; on Windows NTFS ignores directory mode bits, so hold an open
// handle on the file until unblock.
func blockFileRemoval(t *testing.T, dir, file string) func() {
	t.Helper()
	if runtime.GOOS == "windows" {
		lockFile, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		closed := false
		unblock := func() {
			if closed {
				return
			}
			closed = true
			if err := lockFile.Close(); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() {
			if !closed {
				closed = true
				_ = lockFile.Close()
			}
		})
		return unblock
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	restored := false
	unblock := func() {
		if restored {
			return
		}
		restored = true
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if !restored {
			restored = true
			_ = os.Chmod(dir, 0o700)
		}
	})
	return unblock
}

// A managed audio file that cannot be removed keeps its pending mark after the
// rows that named it are deleted, and a resumed erasure removes it later.
func TestDeleteSubjectKeepsManagedFileMarkUntilRemoved(t *testing.T) {
	ctx := context.Background()
	s, err := NewSQLiteStore(StoreConfig{SQLitePath: filepath.Join(t.TempDir(), "rights.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := os.MkdirAll(s.audioDir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(s.audioDir, "alice-1.wav")
	if err := os.WriteFile(file, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice')`)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
		VALUES (1, 'transcription', ?, 'local_file', ?, 'audio/wav', 5, 0)`, id, file); err != nil {
		t.Fatal(err)
	}
	ref := SubjectReference("alice")

	// Removal fails until unblocked.
	unblock := blockFileRemoval(t, s.audioDir, file)
	if _, err := s.DeleteSubject(ctx, "alice"); err == nil {
		t.Fatal("a file that cannot be removed must fail the erasure")
	}
	ids, err := s.SubjectIDs(ctx)
	if err != nil || len(ids) != 0 {
		t.Fatalf("the rows are deleted even though the file stayed: ids=%v err=%v", ids, err)
	}
	if pending, err := s.PendingErasure(ctx, ref); err != nil || !pending {
		t.Fatalf("the file must stay marked pending: pending=%v err=%v", pending, err)
	}
	if _, err := s.ResumeErasure(ctx, ref); err == nil {
		t.Fatal("resume must fail while the file still cannot be removed")
	}

	unblock()
	if _, err := s.ResumeErasure(ctx, ref); err != nil {
		t.Fatalf("resume after the cause is fixed: %v", err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("file remains: %v", err)
	}
	if pending, err := s.PendingErasure(ctx, ref); err != nil || pending {
		t.Fatalf("mark remains: pending=%v err=%v", pending, err)
	}
}

func TestErasureWithoutSharedFiles(t *testing.T) {
	ctx := context.Background()
	t.Setenv("K_SERVICE", "speechkit-subject-rights")
	s, _ := newErasureStore(t)
	// The named files deliberately do not exist on this machine.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id, audio_path) VALUES ('t','p','alice',?), ('t','p','bob','')`, filepath.Join(s.audioDir, "absent.wav")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO wakeword_activations (id, owner_user_id, owner_org_id, phrase_id, phrase, backend, score, captured_at, uploaded_at, label, audio_path, audio_bytes)
		VALUES ('w1', 'carol', 'o', 'p', 'p', 'b', 0, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '', 'c.wav', 1)`); err != nil {
		t.Fatal(err)
	}
	scopeID, err := s.scopeIDForScope(ctx, speechstorage.Scope{UserID: "dave"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO quick_notes (scope_id, text, provider, audio_path) VALUES (?, 't', 'p', ?)`, scopeID, filepath.Join(s.audioDir, "note.wav")); err != nil {
		t.Fatal(err)
	}

	for _, sub := range []string{"alice", "carol", "dave"} {
		if _, err := s.CountSubject(ctx, sub); !errors.Is(err, ErrSubjectFilesUnavailable) {
			t.Fatalf("inventory %s: %v", sub, err)
		}
		for attempt := 0; attempt < 2; attempt++ {
			if _, err := s.DeleteSubject(ctx, sub); !errors.Is(err, ErrSubjectFilesUnavailable) {
				t.Fatalf("delete %s, attempt %d: %v", sub, attempt, err)
			}
			if err := s.FinishErasure(ctx, SubjectReference(sub)); err == nil {
				t.Fatalf("released erasure fence for %s", sub)
			}
		}
	}
	for _, table := range []string{"transcriptions", "wakeword_activations", "quick_notes"} {
		if countRows(t, s, "SELECT COUNT(*) FROM "+table) == 0 {
			t.Fatalf("%s rows were removed", table)
		}
	}
	// A different subject with database-only data can still be erased.
	if out, err := s.DeleteSubject(ctx, "bob"); err != nil || out.Rows["transcriptions"] != 1 {
		t.Fatalf("database-only erasure: %v, %v", out, err)
	}
	if err := s.FinishErasure(ctx, SubjectReference("bob")); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, "SELECT COUNT(*) FROM transcriptions WHERE owner_user_id = 'alice'") != 1 {
		t.Fatal("lost the recorded file owner")
	}

	// An earlier host may have already deleted the original row. A retry
	// cannot discover, delete or clear either kind of recorded file.
	for _, kind := range []string{pendingManaged, pendingWakeword} {
		ref := SubjectReference("old-" + kind)
		path := filepath.Join(s.audioDir, "invisible.wav")
		if _, err := s.db.ExecContext(ctx, `INSERT INTO subject_erasure_pending_files (subject_ref, kind, path, created_at) VALUES (?, ?, ?, 0)`, ref, kind, path); err != nil {
			t.Fatal(err)
		}
		for attempt := 0; attempt < 2; attempt++ {
			if res, err := s.ResumeErasure(ctx, ref); !errors.Is(err, ErrSubjectFilesUnavailable) || len(res.WakewordAudioPaths) != 0 {
				t.Fatalf("resumed %s cleanup, attempt %d: %v", kind, attempt, err)
			}
			if err := s.ClearPendingWakeword(ctx, ref, []string{path}); !errors.Is(err, ErrSubjectFilesUnavailable) {
				t.Fatalf("accepted cleanup without file custody: %v", err)
			}
			if pending, err := s.PendingErasure(ctx, ref); err != nil || !pending {
				t.Fatalf("lost pending %s file: %v", kind, err)
			}
		}
	}
}

func TestHostedRowDeletesKeepPendingFiles(t *testing.T) {
	t.Setenv("K_SERVICE", "speechkit-server")
	ctx := context.Background()
	s, _ := newErasureStore(t)
	ref := SubjectReference("alice")
	scope := speechstorage.Scope{UserID: "alice"}
	scopeID, err := s.scopeIDForScope(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"absent.wav", "here.wav"} {
		path := filepath.Join(s.audioDir, name)
		if i == 1 {
			writeAudio(t, path)
		}
		// Native writes (and the migration of older audio_path columns) use
		// audio_assets. The delete triggers record these before any cleanup.
		res, err := s.db.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, scope_id) VALUES ('t', 'p', ?)`, scopeID)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
			VALUES (?, 'transcription', ?, 'local-file', ?, 'audio/wav', 5, 0)`, scopeID, id, path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DeleteScope(ctx, scope); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM subject_erasure_pending_files WHERE kind = 'managed' AND subject_ref = ?`, ref); n != 2 {
		t.Fatalf("scope delete recorded %d of 2 marks", n)
	}
	for _, name := range []string{"absent.wav", "here.wav"} {
		path := filepath.Join(s.audioDir, name)
		if gone, err := RemoveManagedFile(ctx, s, path); !gone || err != nil {
			t.Errorf("%s: local removal failed: %v %v", name, gone, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("local copy was not removed: %v", err)
		}
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM subject_erasure_pending_files WHERE kind = 'managed' AND subject_ref = ?`, ref); n != 2 {
		t.Errorf("managed cleanup kept %d of 2 marks", n)
	}

	rel := "org-b/bob/clip.wav"
	if _, err := s.db.ExecContext(ctx, `INSERT INTO wakeword_activations (id, owner_user_id, owner_org_id, phrase_id, phrase, backend, score, captured_at, uploaded_at, label, audio_path, audio_bytes)
		VALUES ('w1', 'bob', 'org-b', 'p', 'p', 'b', 0, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '', ?, 1)`, rel); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteWakewordActivation(ctx, "w1", "bob", "org-b"); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearWakewordFileRecord(ctx, "bob", rel); !errors.Is(err, ErrSubjectFilesUnavailable) {
		t.Errorf("wrong wake-word deletion proof: %v", err)
	}
	for _, owner := range []string{"alice", "bob"} {
		if _, err := s.ResumeErasure(ctx, SubjectReference(owner)); !errors.Is(err, ErrSubjectFilesUnavailable) {
			t.Errorf("retry for %s cleared records from another instance: %v", owner, err)
		}
	}
}

func TestCloudRunSubjectFilesUnavailable(t *testing.T) {
	for _, name := range []string{"K_SERVICE", "K_REVISION", "CLOUD_RUN_JOB"} {
		t.Setenv(name, "")
	}
	if cloudRunSubjectFilesUnavailable() {
		t.Fatal("local storage disabled")
	}
	for _, name := range []string{"K_SERVICE", "K_REVISION", "CLOUD_RUN_JOB"} {
		t.Setenv(name, "hosted")
		if !cloudRunSubjectFilesUnavailable() {
			t.Fatalf("trusted the local filesystem under %s", name)
		}
		t.Setenv(name, "")
	}
}

func newErasureStore(t *testing.T) (*SQLiteStore, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "rights.db")
	s, err := NewSQLiteStore(StoreConfig{SQLitePath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := os.MkdirAll(s.audioDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return s, dbPath
}

func writeAudio(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func countRows(t *testing.T, s *SQLiteStore, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A writer that adds a row with audio for the subject while the erasure starts
// is either deleted with its path recorded (it committed first) or refused (it
// came after the fence); a writer attaching audio to an erased transcription is
// refused. Never: a deleted row without its path, or new audio after the fence.
func TestDeleteSubjectConcurrentWriterIsCapturedOrRefused(t *testing.T) {
	ctx := context.Background()
	s, dbPath := newErasureStore(t)
	writer, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	file := filepath.Join(s.audioDir, "late.wav")
	writeAudio(t, file)

	// The writer holds SQLite's write lock with an uncommitted transcription and
	// its audio asset when the erasure begins.
	wtx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := wtx.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice')`)
	if err != nil {
		t.Fatal(err)
	}
	lateID, _ := res.LastInsertId()
	if _, err := wtx.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
		VALUES (1, 'transcription', ?, 'local_file', ?, 'audio/wav', 5, 0)`, lateID, file); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := s.DeleteSubject(ctx, "alice"); done <- err }()
	time.Sleep(300 * time.Millisecond)
	if err := wtx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("erasure after the writer committed: %v", err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the writer's audio must be erased with its row: %v", err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM audio_assets`); n != 0 {
		t.Fatalf("audio rows remain: %d", n)
	}

	// The fence holds until the erasure is finished: new rows of the subject and
	// audio for the erased transcription are refused.
	fenced := func(err error, what string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "subject erasure in progress") {
			t.Fatalf("%s: want the erasure fence, got %v", what, err)
		}
	}
	_, err = writer.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t2', 'p', 'alice')`)
	fenced(err, "new row of the subject")
	if _, err := writer.ExecContext(ctx, `INSERT INTO wakeword_activations (id, owner_user_id, owner_org_id, phrase_id, phrase, backend, score, captured_at, uploaded_at, label, audio_path, audio_bytes)
		VALUES ('w', 'alice', 'o', 'p', 'p', 'b', 0, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '', 'x.wav', 1)`); err == nil || !strings.Contains(err.Error(), "subject erasure in progress") {
		t.Fatalf("new wake-word audio of the subject: want the erasure fence, got %v", err)
	}
	_, err = writer.ExecContext(ctx, `INSERT INTO storage_scopes (scope_key, user_id) VALUES ('user:alice', 'alice')`)
	fenced(err, "new scope of the subject")
	if _, err := writer.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
		VALUES (1, 'transcription', ?, 'local_file', ?, 'audio/wav', 5, 0)`, lateID, filepath.Join(s.audioDir, "orphan.wav")); err == nil || !strings.Contains(err.Error(), "audio asset owner does not exist") {
		t.Fatalf("audio for an erased transcription: want the owner check, got %v", err)
	}
	if _, err := writer.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('b', 'p', 'bob')`); err != nil {
		t.Fatalf("another subject's writer must not be fenced: %v", err)
	}

	ref := SubjectReference("alice")
	if err := s.FinishErasure(ctx, ref); err != nil {
		t.Fatalf("finish with nothing pending: %v", err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM subject_erasure_fences`); n != 0 {
		t.Fatalf("the fence (which names the account) must be gone after completion: %d", n)
	}
	if _, err := writer.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t3', 'p', 'alice')`); err != nil {
		t.Fatalf("after completion the subject may write again (a new incarnation): %v", err)
	}
}

// A recorded file whose parent cannot be read is not positively gone: the mark
// stays, the erasure fails, and the fence cannot be lifted.
func TestDeleteSubjectUnreadableParentKeepsTheMark(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows NTFS ignores POSIX directory mode 0000")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	ctx := context.Background()
	s, _ := newErasureStore(t)
	dir := filepath.Join(s.audioDir, "locked")
	file := filepath.Join(dir, "alice.wav")
	writeAudio(t, file)
	res, err := s.db.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice')`)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
		VALUES (1, 'transcription', ?, 'local_file', ?, 'audio/wav', 5, 0)`, id, file); err != nil {
		t.Fatal(err)
	}
	ref := SubjectReference("alice")
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := s.DeleteSubject(ctx, "alice"); err == nil {
		t.Fatal("an unreadable parent must fail the erasure, never count as gone")
	}
	if pending, err := s.PendingErasure(ctx, ref); err != nil || !pending {
		t.Fatalf("the mark must stay: pending=%v err=%v", pending, err)
	}
	if err := s.FinishErasure(ctx, ref); err == nil {
		t.Fatal("the fence must not lift while a file is pending")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("the audio is still there: %v", err)
	}
	if _, err := s.ResumeErasure(ctx, ref); err != nil {
		t.Fatalf("resume once readable: %v", err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("file remains: %v", err)
	}
	if err := s.FinishErasure(ctx, ref); err != nil {
		t.Fatal(err)
	}
}

// A file recorded outside the managed directories as written (another
// installation's on a shared database, or this server's moved content
// directory: the server cannot tell them apart) is never touched and never
// counted as gone: the record stays and the erasure names the cause.
func TestResumeErasureKeepsAFileOutsideTheManagedDirectories(t *testing.T) {
	ctx := context.Background()
	s, _ := newErasureStore(t)
	outside := filepath.Join(t.TempDir(), "elsewhere.wav")
	writeAudio(t, outside)
	ref := SubjectReference("alice")
	if _, err := s.db.ExecContext(ctx, `INSERT INTO subject_erasure_pending_files (subject_ref, kind, path, created_at) VALUES (?, 'managed', ?, 0)`, ref, outside); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // a retry changes nothing
		if _, err := s.ResumeErasure(ctx, ref); !errors.Is(err, ErrFileOutsideManagedDirs) {
			t.Fatalf("attempt %d: want ErrFileOutsideManagedDirs, got %v", i, err)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("the file outside must be left alone: %v", err)
	}
	if pending, _ := s.PendingErasure(ctx, ref); !pending {
		t.Fatal("its record must stay")
	}
}

// Scoped SQLite erasure with existing audio: the scope ids are read inside the
// erasure transaction, so the commit succeeds and the scope's file is erased.
func TestDeleteSubjectScopedSQLiteWithAudio(t *testing.T) {
	ctx := context.Background()
	s, _ := newErasureStore(t)
	scopeID, err := s.scopeIDForScope(ctx, speechstorage.Scope{UserID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(s.audioDir, "scoped.wav")
	writeAudio(t, file)
	res, err := s.db.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, scope_id) VALUES ('t', 'p', ?)`, scopeID)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
		VALUES (?, 'transcription', ?, 'local_file', ?, 'audio/wav', 5, 0)`, scopeID, id, file); err != nil {
		t.Fatal(err)
	}
	out, err := s.DeleteSubject(ctx, "alice")
	if err != nil {
		t.Fatalf("scoped erasure with audio: %v", err)
	}
	if out.Rows["scoped_rows"] == 0 || out.Rows["storage_scopes"] != 1 {
		t.Fatalf("scoped rows and the scope must be deleted: %v", out.Rows)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("scoped audio remains: %v", err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM storage_scopes WHERE user_id = 'alice'`); n != 0 {
		t.Fatalf("scope row remains: %d", n)
	}
	if pending, err := s.PendingErasure(ctx, SubjectReference("alice")); err != nil || pending {
		t.Fatalf("nothing may stay pending: %v %v", pending, err)
	}
}

// Every table whose rows name an account (a column owner_user_id or user_id)
// is fenced, and subjectRootTables lists exactly those tables: a future table
// that names an account fails here until it is fenced and listed.
func TestEveryAccountTableIsFencedSQLite(t *testing.T) {
	s, _ := newErasureStore(t)
	rows, err := s.db.Query(`SELECT m.name, p.name FROM sqlite_master m JOIN pragma_table_info(m.name) p
		WHERE m.type = 'table' AND p.name IN ('owner_user_id', 'user_id')`)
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
	if len(found) != len(subjectRootTables) {
		t.Fatalf("account tables %v, subjectRootTables %v", found, subjectRootTables)
	}
	for table, column := range found {
		if subjectRootTables[table] != column {
			t.Errorf("%s.%s is not in subjectRootTables", table, column)
		}
		for _, trigger := range []string{table + "_subject_erasure_fence", table + "_subject_erasure_fence_owner"} {
			if countRows(t, s, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name = ? AND tbl_name = ?`, trigger, table) != 1 {
				t.Errorf("%s has no trigger %s", table, trigger)
			}
		}
	}
}

// Overlapping requests: while an erasure's file is still pending, or while the
// subject still holds rows, no other request can lift the fence, and a writer
// stays refused.
func TestFenceIsNotLiftedByAnOverlappingRequest(t *testing.T) {
	ctx := context.Background()
	s, _ := newErasureStore(t)
	ref := SubjectReference("alice")
	dir := filepath.Join(s.audioDir, "held")
	file := filepath.Join(dir, "a.wav")
	writeAudio(t, file)
	res, err := s.db.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice')`)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
		VALUES (1, 'transcription', ?, 'local_file', ?, 'audio/wav', 5, 0)`, id, file); err != nil {
		t.Fatal(err)
	}
	unblock := blockFileRemoval(t, dir, file)
	if _, err := s.DeleteSubject(ctx, "alice"); err == nil {
		t.Fatal("erasure A must stay incomplete while its file cannot be removed")
	}
	// Request B finds no rows and asks to finish: refused, the fence stays.
	if err := s.FinishErasure(ctx, ref); err == nil {
		t.Fatal("an overlapping request lifted the fence of an erasure with a pending file")
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('w', 'p', 'alice')`); err == nil || !strings.Contains(err.Error(), "subject erasure in progress") {
		t.Fatalf("a writer during the pending cleanup: want the fence, got %v", err)
	}
	unblock()
	if _, err := s.ResumeErasure(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishErasure(ctx, ref); err != nil {
		t.Fatalf("complete erasure: %v", err)
	}

	// A fence of an erasure that has not deleted yet: the subject still holds
	// rows, so a request that finds no pending file cannot lift it either.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO wakeword_activations (id, owner_user_id, owner_org_id, phrase_id, phrase, backend, score, captured_at, uploaded_at, label, audio_path, audio_bytes)
		VALUES ('w1', 'carol', 'o', 'p', 'p', 'b', 0, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '', 'c.wav', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO subject_erasure_fences (subject, subject_ref, created_at) VALUES ('carol', ?, 0)`, SubjectReference("carol")); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishErasure(ctx, SubjectReference("carol")); err == nil || !strings.Contains(err.Error(), "still holds the subject") {
		t.Fatalf("a fence over remaining rows must not be lifted: %v", err)
	}
}

// The exact recorded name is removed: an existing file whose name ends in a
// space is not mistaken for an absent trimmed name.
func TestErasureKeepsExactFileNames(t *testing.T) {
	ctx := context.Background()
	s, _ := newErasureStore(t)
	file := filepath.Join(s.audioDir, "synthetic.wav ")
	writeAudio(t, file)
	res, err := s.db.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice')`)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
		VALUES (1, 'transcription', ?, 'local_file', ?, 'audio/wav', 5, 0)`, id, file); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteSubject(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the file named with a trailing space remains: %v", err)
	}
	if pending, _ := s.PendingErasure(ctx, SubjectReference("alice")); pending {
		t.Fatal("mark remains")
	}
}

// Symlinks: a recorded file below a directory link that leaves the managed
// directories is never removed and keeps its mark; a recorded file that is
// itself a link is removed as the link, its target untouched.
func TestErasureSymlinksNeverEscape(t *testing.T) {
	ctx := context.Background()
	s, _ := newErasureStore(t)
	outside := t.TempDir()
	target := filepath.Join(outside, "victim.wav")
	writeAudio(t, target)
	if err := os.Symlink(outside, filepath.Join(s.audioDir, "out")); err != nil {
		t.Fatal(err)
	}
	ref := SubjectReference("alice")
	escaping := filepath.Join(s.audioDir, "out", "victim.wav")
	link := filepath.Join(s.audioDir, "link.wav")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{escaping, link} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO subject_erasure_pending_files (subject_ref, kind, path, created_at) VALUES (?, 'managed', ?, 0)`, ref, p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ResumeErasure(ctx, ref); err == nil {
		t.Fatal("a path resolving outside the managed directories must keep the erasure incomplete")
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("the file outside must survive: %v", err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("the recorded link must be removed: %v", err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM subject_erasure_pending_files WHERE path = ?`, escaping); n != 1 {
		t.Fatalf("the escaping path must keep its mark: %d", n)
	}
}

// Every deletion of a row that names a file records it, attributed to the
// owner's reference, in the deleting transaction, whatever path deletes it
// (here plain SQL, as a retention sweep or a cascade would): the record stays
// until the file is gone, so the erasure sees it.
func TestEveryFileDeletionIsRecordedSQLite(t *testing.T) {
	ctx := context.Background()
	s, _ := newErasureStore(t)
	ref := SubjectReference("alice")
	file := filepath.Join(s.audioDir, "kept.wav")
	writeAudio(t, file)
	res, err := s.db.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice')`)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
		VALUES (1, 'transcription', ?, 'local_file', ?, 'audio/wav', 5, 0)`, id, file); err != nil {
		t.Fatal(err)
	}
	// The transcription goes first (its audio row would otherwise lose the owner).
	if _, err := s.db.ExecContext(ctx, `DELETE FROM transcriptions WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM subject_erasure_pending_files WHERE subject_ref = ? AND path = ?`, ref, file); n != 1 {
		t.Fatalf("the deleted transcription's audio must be recorded under the owner's reference: %d", n)
	}
	// A later removal through the store's remover drops the record once the
	// file is gone.
	if err := s.removeManagedFile(ctx, file); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM subject_erasure_pending_files WHERE path = ?`, file); n != 0 {
		t.Fatalf("the record must be dropped once the file is gone: %d", n)
	}
	// Owner indexes for the erasure's deletes.
	for _, index := range []string{"idx_transcriptions_owner_user", "idx_recording_sessions_owner_user", "idx_voice_agent_sessions_owner_user", "idx_storage_scopes_user"} {
		if countRows(t, s, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, index) != 1 {
			t.Errorf("missing index %s", index)
		}
	}
}

// Retention evicts several assets: the rows go in one transaction with no file
// I/O, the files after the commit, and every record is dropped once its file
// is gone (no SQLITE_BUSY, no orphaned row, no stale record).
func TestRetentionEvictsSeveralAssetsCleanlySQLite(t *testing.T) {
	ctx := context.Background()
	s, _ := newErasureStore(t)
	var files []string
	for i := 0; i < 3; i++ {
		file := filepath.Join(s.audioDir, "old-"+string(rune('a'+i))+".wav")
		writeAudio(t, file)
		files = append(files, file)
		res, err := s.db.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, owner_user_id) VALUES ('t', 'p', 'alice')`)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		if _, err := s.db.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
			VALUES (1, 'transcription', ?, 'local_file', ?, 'audio/wav', 5, 0)`, id, file); err != nil {
			t.Fatal(err)
		}
	}
	if removed := s.removeAudioCreatedBefore(time.Now().Add(time.Hour)); removed != 3 {
		t.Fatalf("removed %d of 3", removed)
	}
	for _, f := range files {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("%s remains: %v", filepath.Base(f), err)
		}
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM audio_assets`); n != 0 {
		t.Fatalf("audio rows remain: %d", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM subject_erasure_pending_files`); n != 0 {
		t.Fatalf("stale records remain: %d", n)
	}
}

// A parent directory that cannot be verified (a dangling link, or a link that
// leaves the managed directories, whose target is missing) never counts as
// gone: the mark stays.
func TestUnverifiableParentKeepsTheMark(t *testing.T) {
	ctx := context.Background()
	s, _ := newErasureStore(t)
	outside := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "unmounted"), filepath.Join(s.audioDir, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(s.audioDir, "escape")); err != nil {
		t.Fatal(err)
	}
	ref := SubjectReference("alice")
	paths := []string{
		filepath.Join(s.audioDir, "dangling", "a.wav"),
		filepath.Join(s.audioDir, "escape", "missing", "b.wav"),
	}
	for _, p := range paths {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO subject_erasure_pending_files (subject_ref, kind, path, created_at) VALUES (?, 'managed', ?, 0)`, ref, p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ResumeErasure(ctx, ref); err == nil {
		t.Fatal("unverifiable parents must keep the erasure incomplete")
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM subject_erasure_pending_files WHERE subject_ref = ?`, ref); n != 2 {
		t.Fatalf("both marks must stay: %d", n)
	}
}

// Deleting a per-user scope cascades its recording sessions and their
// snapshots: the scope records their files with the scope user's attribution
// first.
func TestScopeDeleteKeepsCascadedFileAttribution(t *testing.T) {
	ctx := context.Background()
	s, _ := newErasureStore(t)
	scopeID, err := s.scopeIDForScope(ctx, speechstorage.Scope{UserID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO recording_sessions (scope_id) VALUES (?)`, scopeID)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := res.LastInsertId()
	snap := filepath.Join(s.snapshotDir, "meeting-1.png")
	if _, err := s.db.ExecContext(ctx, `INSERT INTO recording_session_snapshots (session_id, path) VALUES (?, ?)`, session, snap); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM store_stats WHERE scope_id = ?`, scopeID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM storage_scopes WHERE id = ?`, scopeID); err != nil {
		t.Fatalf("scope delete: %v", err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM subject_erasure_pending_files WHERE subject_ref = ? AND path = ?`, SubjectReference("alice"), snap); n != 1 {
		t.Fatalf("the cascaded snapshot must be recorded under the scope user's reference: %d", n)
	}
}

// The desktop privacy delete: DeleteScope, then the store's remover for each
// file, leaves no record of the removed files.
func TestScopeDeleteThenStoreRemoverLeavesNoRecord(t *testing.T) {
	ctx := context.Background()
	s, _ := newErasureStore(t)
	scope := speechstorage.Scope{UserID: "alice"}
	scopeID, err := s.scopeIDForScope(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(s.audioDir, "desk.wav")
	writeAudio(t, file)
	res, err := s.db.ExecContext(ctx, `INSERT INTO transcriptions (text, provider, scope_id) VALUES ('t', 'p', ?)`, scopeID)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO audio_assets (scope_id, owner_kind, owner_id, storage_kind, path, mime_type, size_bytes, duration_ms)
		VALUES (?, 'transcription', ?, 'local_file', ?, 'audio/wav', 5, 0)`, scopeID, id, file); err != nil {
		t.Fatal(err)
	}
	result, err := s.DeleteScope(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range result.AudioFilePaths {
		if gone, err := RemoveManagedFile(ctx, s, p); err != nil || !gone {
			t.Fatalf("remove %v %v", gone, err)
		}
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM subject_erasure_pending_files`); n != 0 {
		t.Fatalf("records left after the desktop delete: %d", n)
	}
}

// A managed directory that does not exist yet: a recorded file below it is
// positively absent (the root resolved as Contained does), not outside.
func TestRecordBelowANotYetExistingRootIsGone(t *testing.T) {
	ctx := context.Background()
	s, err := NewSQLiteStore(StoreConfig{SQLitePath: filepath.Join(t.TempDir(), "fresh", "rights.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_ = os.RemoveAll(s.audioDir)
	ref := SubjectReference("alice")
	if _, err := s.db.ExecContext(ctx, `INSERT INTO subject_erasure_pending_files (subject_ref, kind, path, created_at) VALUES (?, 'managed', ?, 0)`, ref, filepath.Join(s.audioDir, "never.wav")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResumeErasure(ctx, ref); err != nil {
		t.Fatalf("absent below a not-yet-existing root: %v", err)
	}
	if pending, _ := s.PendingErasure(ctx, ref); pending {
		t.Fatal("the record of an absent file must be cleared")
	}
}

// SQLite steps replay on every open: reopening a store keeps recorded
// wake-word handles exactly (no step rewrites or deletes them on replay).
func TestReopenKeepsScopedWakewordRecords(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "rights.db")
	open := func() *SQLiteStore {
		s, err := NewSQLiteStore(StoreConfig{SQLitePath: dbPath})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	rel := "org-a/alice/clip-1.wav"
	if _, err := s.db.ExecContext(ctx, `INSERT INTO wakeword_activations (id, owner_user_id, owner_org_id, phrase_id, phrase, backend, score, captured_at, uploaded_at, label, audio_path, audio_bytes)
		VALUES ('w1', 'alice', 'org-a', 'p', 'p', 'b', 0, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '', ?, 1)`, rel); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteWakewordActivation(ctx, "w1", "alice", "org-a"); err != nil {
		t.Fatal(err)
	}
	want := FileHandle(rel)
	read := func(st *SQLiteStore) []string {
		rows, err := st.db.QueryContext(ctx, `SELECT path FROM subject_erasure_pending_files WHERE kind = 'wakeword' ORDER BY path`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var p string
			_ = rows.Scan(&p)
			out = append(out, p)
		}
		return out
	}
	if got := read(s); len(got) != 1 || got[0] != want {
		t.Fatalf("before reopen: %v, want [%s]", got, want)
	}
	_ = s.Close()
	for i := 0; i < 2; i++ {
		s = open()
		if got := read(s); len(got) != 1 || got[0] != want {
			t.Fatalf("after reopen %d: %v, want [%s]", i+1, got, want)
		}
		_ = s.Close()
	}
}

// A retry after a partial failure: the removable file goes and its record is
// cleared, the other stays recorded until it is proven gone.
func TestRetryAfterPartialFailure(t *testing.T) {
	ctx := context.Background()
	s, _ := newErasureStore(t)
	ref := SubjectReference("alice")
	free := filepath.Join(s.audioDir, "free.wav")
	held := filepath.Join(s.audioDir, "held", "held.wav")
	writeAudio(t, free)
	writeAudio(t, held)
	for _, p := range []string{free, held} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO subject_erasure_pending_files (subject_ref, kind, path, created_at) VALUES (?, 'managed', ?, 0)`, ref, p); err != nil {
			t.Fatal(err)
		}
	}
	unblock := blockFileRemoval(t, filepath.Dir(held), held)
	if _, err := s.ResumeErasure(ctx, ref); err == nil {
		t.Fatal("the held file must keep the erasure incomplete")
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM subject_erasure_pending_files WHERE path = ?`, free); n != 0 {
		t.Fatalf("the removed file's record must be cleared: %d", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM subject_erasure_pending_files WHERE path = ?`, held); n != 1 {
		t.Fatalf("the held file's record must stay: %d", n)
	}
	unblock()
	if _, err := s.ResumeErasure(ctx, ref); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if pending, _ := s.PendingErasure(ctx, ref); pending {
		t.Fatal("nothing may stay pending after the retry")
	}
}

// An unmounted content directory (its link dangles) and a store without
// roots: nothing is proven gone, the records stay.
func TestUnmountedRootAndEmptyRootsBlock(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	s, err := NewSQLiteStore(StoreConfig{SQLitePath: filepath.Join(base, "db", "rights.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_ = os.RemoveAll(s.audioDir)
	if err := os.Symlink(filepath.Join(base, "volume-not-mounted"), s.audioDir); err != nil {
		t.Fatal(err)
	}
	ref := SubjectReference("alice")
	if _, err := s.db.ExecContext(ctx, `INSERT INTO subject_erasure_pending_files (subject_ref, kind, path, created_at) VALUES (?, 'managed', ?, 0)`, ref, filepath.Join(s.audioDir, "x.wav")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResumeErasure(ctx, ref); err == nil {
		t.Fatal("a file below an unmounted (dangling) root must not count as gone")
	}
	if pending, _ := s.PendingErasure(ctx, ref); !pending {
		t.Fatal("its record must stay")
	}
	for _, roots := range [][]string{nil, {""}, {"  "}} {
		gone, _, err := safepath.RemoveExact(filepath.Join(base, "x.wav"), roots...)
		if gone || !errors.Is(err, safepath.ErrNoAllowedRoots) {
			t.Fatalf("roots %q: gone=%v err=%v, want ErrNoAllowedRoots", roots, gone, err)
		}
	}
}

// FileHandle cleans the directory before hashing; ".." or a missing name is
// unclean (the remover refuses it).
func TestFileHandleCleaning(t *testing.T) {
	if FileHandle("./org/alice/x.wav") != FileHandle("org/alice/x.wav") || FileHandle("org//alice/./x.wav") != FileHandle("org/alice/x.wav") ||
		FileHandle(`org\alice\x.wav`) != FileHandle("org/alice/x.wav") {
		t.Fatal("equivalent paths must give one handle")
	}
	if FileHandle("org/alice/x.wav") != DirectoryHash("org/alice")+"/x.wav" || FileHandle("./x.wav") != "x.wav" {
		t.Fatal("handle shape")
	}
	for _, p := range []string{"org/../alice/x.wav", "org/alice/", "org/alice/..", ".."} {
		if !strings.HasPrefix(FileHandle(p), UncleanHandlePrefix) {
			t.Errorf("%q must be unclean, got %q", p, FileHandle(p))
		}
	}
}

// The replayed 038 rebuild is one transaction: a failure after its DROP leaves
// the recording trigger in place, so no delete runs while it is gone.
func TestReplayedTriggerRebuildIsAtomic(t *testing.T) {
	s, _ := newErasureStore(t)
	ctx := context.Background()
	trigger := `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name = 'wakeword_activations_record_deleted_file'`
	if countRows(t, s, trigger) != 1 {
		t.Fatal("038 trigger missing after open")
	}
	broken := sqliteTxMigration("sqlite:038_subject_erasure_file_handles",
		`DROP TRIGGER IF EXISTS wakeword_activations_record_deleted_file; SELECT no_such_function();`)
	if err := broken.run(ctx, s.db); err == nil {
		t.Fatal("broken rebuild succeeded")
	}
	if countRows(t, s, trigger) != 1 {
		t.Fatal("a failed rebuild left the delete trigger dropped")
	}
	if err := sqliteTxMigration("sqlite:038_subject_erasure_file_handles", sqliteMigration038).run(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, trigger) != 1 {
		t.Fatal("rebuild lost the trigger")
	}
}

// The run-once step commits its check, its statement and its ledger row
// together: a failure leaves neither data nor ledger row, two processes on one
// database convert once.
func TestRunOnceStepIsTransactional(t *testing.T) {
	s, dbPath := newErasureStore(t)
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE once_probe (n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	failing := sqliteOnceMigration("sqlite:900_once_probe", `INSERT INTO once_probe (n) VALUES (1); SELECT no_such_function();`)
	if err := failing.run(ctx, s.db); err == nil {
		t.Fatal("failing once step succeeded")
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM once_probe`); n != 0 {
		t.Fatalf("failed once step left %d rows", n)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM schema_migrations WHERE version = 'sqlite:900_once_probe'`); n != 0 {
		t.Fatal("failed once step left its ledger row")
	}

	other, err := NewSQLiteStore(StoreConfig{SQLitePath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	step := sqliteOnceMigration("sqlite:900_once_probe", `INSERT INTO once_probe (n) VALUES (1)`)
	errs := make(chan error, 2)
	for _, db := range []*sql.DB{s.db, other.db} {
		go func(db *sql.DB) { errs <- step.run(ctx, db) }(db)
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if err := step.run(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM once_probe`); n != 1 {
		t.Fatalf("once step ran %d times", n)
	}
}
