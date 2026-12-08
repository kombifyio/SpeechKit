package safepath

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func mustWrite(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveExactRemovesTheFileAndAFinalLinkAsALink(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "keep.wav")
	mustWrite(t, outside)
	file := filepath.Join(root, "sub", "a.wav")
	mustWrite(t, file)
	gone, unlinked, err := RemoveExact(file, root)
	if err != nil || !gone || !unlinked {
		t.Fatalf("RemoveExact(file) = %v %v %v", gone, unlinked, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	link := filepath.Join(root, "sub", "link.wav")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	gone, unlinked, err = RemoveExact(link, root)
	if err != nil || !gone || !unlinked {
		t.Fatalf("RemoveExact(link) = %v %v %v", gone, unlinked, err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("link target was removed: %v", err)
	}
}

// A directory swapped for an escaping link after the path checks must not
// redirect the removal outside the root.
func TestRemoveExactRefusesAnIntermediateSwapToAnEscapingLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink swap needs unprivileged symlinks")
	}
	root := t.TempDir()
	outsideDir := t.TempDir()
	victim := filepath.Join(outsideDir, "a.wav")
	mustWrite(t, victim)
	mustWrite(t, filepath.Join(root, "sub", "a.wav"))
	beforeRootOpen = func() {
		if err := os.RemoveAll(filepath.Join(root, "sub")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(root, "sub")); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { beforeRootOpen = nil })
	gone, unlinked, err := RemoveExact(filepath.Join(root, "sub", "a.wav"), root)
	if err == nil || gone || unlinked {
		t.Fatalf("RemoveExact after swap = %v %v %v, want an error and not gone", gone, unlinked, err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("file outside the root was removed: %v", err)
	}
}

func TestRemoveExactWithoutRootsIsNeverGone(t *testing.T) {
	gone, _, err := RemoveExact(filepath.Join(t.TempDir(), "a.wav"), "", "  ")
	if gone || !errors.Is(err, ErrNoAllowedRoots) {
		t.Fatalf("RemoveExact without roots = %v %v", gone, err)
	}
}

// TestWindowsLocalAbsoluteAcceptsOnlyPlainDrivePaths covers WIN-3's Windows
// path allowlist. It lives in this file because this is the package's only
// declared test-boundary file (.kombify/test-boundaries.json); the classifier
// is plain string logic, so it runs on every OS.
func TestWindowsLocalAbsoluteAcceptsOnlyPlainDrivePaths(t *testing.T) {
	cases := []struct {
		path string
		ok   bool
	}{
		{`C:\Users\me\AppData\Local\SpeechKit\models`, true},
		{`d:/SpeechKit/models/ggml-small.bin`, true},
		{`C:\Program Files (x86)\SpeechKit\piper.exe`, true},
		{`C:\models\..\models\ggml-small.bin`, true},
		{`\\host\share\models`, false},
		{`//host/share/models`, false},
		{`\\?\C:\models`, false},
		{`//?/C:/models`, false},
		{`\\.\C:\models`, false},
		{`\\?\UNC\host\share\models`, false},
		{`\??\C:\models`, false},
		{`/??/C:/models`, false},
		{`\\?\Volume{0b1f0000-0000-0000-0000-000000000000}\models`, false},
		{`C:models`, false},
		{`\models`, false},
		{`models\ggml-small.bin`, false},
		{`1:\models`, false},
		{`C:\models\ggml-small.bin:payload`, false},
		{`C:\models\NUL`, false},
		{`C:\models\nul.txt`, false},
		{`C:\CON\models`, false},
		{`C:\models\COM1.bin`, false},
		{`C:\models\LPT9`, false},
		{`C:\models\COM¹`, false},
		{`C:\models\CONIN$`, false},
		{`C:\models\piper.exe.`, false},
		{`C:\models\piper.exe `, false},
		{`C:\models\ggml-*.bin`, false},
		{`C:\models\CONSOLE.bin`, true},
		{`C:\models\COM10.bin`, true},
	}
	for _, tc := range cases {
		err := windowsLocalAbsoluteError(tc.path)
		if (err == nil) != tc.ok {
			t.Errorf("windowsLocalAbsoluteError(%q) = %v, want ok=%v", tc.path, err, tc.ok)
		}
	}
}
