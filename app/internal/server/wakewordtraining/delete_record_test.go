//go:build linux

package wakewordtraining

// A user's own delete of a wake-word clip leaves no record behind once the
// clip is gone, and no record ever holds the account or organisation id that
// the clip's path <org>/<user>/<id>.wav embeds.

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/SpeechKit/app/internal/server/middleware"
	"github.com/kombifyio/SpeechKit/app/internal/store"
)

func deleteSetup(t *testing.T) (*Handler, *store.SQLiteStore, string, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "w.db")
	s, err := store.NewSQLiteStore(store.StoreConfig{SQLitePath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	dir := t.TempDir()
	h, err := New(Options{Store: s, AudioDir: dir, AcceptUploads: true})
	if err != nil {
		t.Fatal(err)
	}
	rel := filepath.Join("org-secret", "user-secret", "act-1.wav")
	if err := os.MkdirAll(filepath.Join(dir, "org-secret", "user-secret"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, rel), []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := s.SaveWakewordActivation(context.Background(), store.WakewordActivation{
		ID: "act-1", OwnerUserID: "user-secret", OwnerOrgID: "org-secret", PhraseID: "p", Phrase: "hey", Backend: "b",
		CapturedAt: now, UploadedAt: now, AudioPath: rel, AudioBytes: 5,
	}); err != nil {
		t.Fatal(err)
	}
	return h, s, dbPath, dir
}

func records(t *testing.T, dbPath string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT subject_ref || ' ' || kind || ' ' || path FROM subject_erasure_pending_files`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func deleteAs(h *Handler) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/", nil)
	r = r.WithContext(middleware.InjectIdentityForTest(r.Context(), middleware.Identity{UserID: "user-secret", OrgID: "org-secret"}))
	h.delete(w, r, "act-1")
	return w
}

func TestUserDeleteLeavesNoRecordOnceTheClipIsGone(t *testing.T) {
	h, _, dbPath, dir := deleteSetup(t)
	if w := deleteAs(h); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "org-secret", "user-secret", "act-1.wav")); !os.IsNotExist(err) {
		t.Fatalf("clip remains: %v", err)
	}
	if got := records(t, dbPath); len(got) != 0 {
		t.Fatalf("a completed user delete must leave no record: %v", got)
	}
}

func TestUserDeleteWithAClipThatStaysKeepsOnlyTheHandle(t *testing.T) {
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	h, _, dbPath, dir := deleteSetup(t)
	held := filepath.Join(dir, "org-secret", "user-secret")
	if runtime.GOOS == "windows" {
		lockFile, err := os.Open(filepath.Join(held, "act-1.wav"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lockFile.Close() })
	} else {
		if err := os.Chmod(held, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(held, 0o700) })
	}
	if w := deleteAs(h); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", w.Code)
	}
	got := records(t, dbPath)
	if len(got) != 1 || !strings.HasSuffix(got[0], " wakeword "+store.FileHandle(filepath.Join("org-secret", "user-secret", "act-1.wav"))) {
		t.Fatalf("the clip that stayed must stay recorded by its handle: %v", got)
	}
	for _, r := range got {
		if strings.Contains(r, "user-secret") || strings.Contains(r, "org-secret") {
			t.Fatalf("a record holds a raw id: %q", r)
		}
	}
}
