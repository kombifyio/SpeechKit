//go:build unix

package procguard

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// RootOwnedExecutable resolves path through its symlinks and accepts the
// result only when it is a regular file and it and every directory above it
// are owned by root and writable by neither group nor others: a location no
// process of the user can change. It returns the resolved path, which is
// what the caller must launch, so a symlink repointed after the check changes
// nothing.
//
// /usr/bin and a package installed with sudo pass; Homebrew's /opt/homebrew
// (owned by the user) and anything under the home directory do not.
func RootOwnedExecutable(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: %q is not an absolute path", ErrUntrustedExecutable, path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %q is not a regular file", ErrUntrustedExecutable, resolved)
	}
	for p := resolved; ; p = filepath.Dir(p) {
		if err := rootOwnedNotShared(p); err != nil {
			return "", err
		}
		if filepath.Dir(p) == p {
			return resolved, nil
		}
	}
}

func rootOwnedNotShared(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: cannot read the owner of %q", ErrUntrustedExecutable, path)
	}
	if st.Uid != 0 {
		return fmt.Errorf("%w: %q is owned by uid %d, not root", ErrUntrustedExecutable, path, st.Uid)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: %q is writable by group or others", ErrUntrustedExecutable, path)
	}
	return nil
}
