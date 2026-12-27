// Package imageversion uses the version stamped into a server binary.
// An unstamped build from a public export can read the release version
// beside the binaries. A plain source build defaults to dev.
package imageversion

import (
	"os"
	"path/filepath"
	"strings"
)

// Resolve returns the version stamped into the binary, else the content of the
// VERSION file beside it, else "dev".
func Resolve(stamped string) string {
	if version := strings.TrimSpace(stamped); version != "" {
		return version
	}
	if executable, err := os.Executable(); err == nil {
		if raw, err := os.ReadFile(filepath.Join(filepath.Dir(executable), "VERSION")); err == nil {
			if version := strings.TrimSpace(string(raw)); version != "" {
				return version
			}
		}
	}
	return "dev"
}
