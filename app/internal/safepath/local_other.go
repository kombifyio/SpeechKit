//go:build !windows

package safepath

import "path/filepath"

// isNonLocalVolume has no portable equivalent outside Windows: network
// mounts there are ordinary directories, and the UNC prefix check in
// IsNetworkPath is the part that applies.
func isNonLocalVolume(string) bool { return false }

// platformLocalAbsolute adds nothing to filepath.IsAbs outside Windows.
func platformLocalAbsolute(string) error { return nil }

// resolvedNameChecked is false outside Windows: package managers link a
// command name to a differently named target (codex -> codex.js), and a
// symlink there is followed by EvalSymlinks, so the target's location is
// checked instead.
const resolvedNameChecked = false

// resolvePath follows symlinks.
func resolvePath(path string) (string, error) { return filepath.EvalSymlinks(path) }
