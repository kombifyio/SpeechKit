//go:build !windows

package codex

import (
	"path/filepath"
)

// localFinalPath returns the final path of the file path names: the path
// with every symbolic link resolved.
//
// A link that points at a UNC-style path keeps that path, so the caller can
// refuse it. A mount point (NFS, SMB) is a directory like any other on this
// platform and cannot be told apart from a local one by the path alone; the
// caller refuses the UNC form, which is the portable signal.
func localFinalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}
