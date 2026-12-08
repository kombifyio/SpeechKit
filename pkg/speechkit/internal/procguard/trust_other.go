//go:build !unix

package procguard

import (
	"fmt"
	"runtime"
)

// RootOwnedExecutable has no meaning without POSIX ownership; Windows
// launchers confine executables to admin-writable install roots instead.
func RootOwnedExecutable(path string) (string, error) {
	return "", fmt.Errorf("%w: no ownership check on %s for %q", ErrUntrustedExecutable, runtime.GOOS, path)
}
