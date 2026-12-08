//go:build windows

package safepath

import (
	"io/fs"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// isNonLocalVolume reports a volume prefix other than a plain drive letter
// (UNC, device, extended-length, NT namespace) or a drive letter that
// Windows maps to a network share.
func isNonLocalVolume(path string) bool {
	return classifyWindowsVolume(path) == windowsOtherVolume || isRemoteVolume(path)
}

// isRemoteVolume reports whether path sits on a drive letter that Windows
// maps to a network share (net use Z: \\host\share). GetDriveType takes the
// volume root with a trailing backslash.
func isRemoteVolume(path string) bool {
	vol := filepath.VolumeName(path)
	if len(vol) != 2 || vol[1] != ':' {
		return false
	}
	root, err := windows.UTF16PtrFromString(vol + `\`)
	if err != nil {
		return false
	}
	return windows.GetDriveType(root) == windows.DRIVE_REMOTE
}

// platformLocalAbsolute applies the drive-letter allowlist (winpath.go).
func platformLocalAbsolute(path string) error {
	return windowsLocalAbsoluteError(path)
}

// resolvedNameChecked: the resolved target of an executable must carry an
// expected name too. A junction or symlink named piper.exe can point at any
// program, and since Go 1.23 filepath.EvalSymlinks leaves mount points and
// junctions unresolved, so the final path from the file system is used.
const resolvedNameChecked = true

// resolvePath returns the path the file system actually opens for path:
// symlinks, junctions and mount points resolved, and a mapped network drive
// turned back into its UNC form so IsNetworkPath sees it.
func resolvePath(path string) (string, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	// No access rights are needed to read the name; backup semantics lets
	// CreateFile open directories.
	h, err := windows.CreateFile(name, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", &fs.PathError{Op: "resolve", Path: path, Err: err}
	}
	defer windows.CloseHandle(h) //nolint:errcheck // read-only query handle

	const flags = 0 // FILE_NAME_NORMALIZED | VOLUME_NAME_DOS
	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), flags)
		if err != nil {
			return "", &fs.PathError{Op: "resolve", Path: path, Err: err}
		}
		if n < uint32(len(buf)) {
			return fromFinalPath(windows.UTF16ToString(buf[:n])), nil
		}
		buf = make([]uint16, n)
	}
}

// fromFinalPath turns the \\?\ form GetFinalPathNameByHandle returns into an
// ordinary path: \\?\C:\x becomes C:\x and \\?\UNC\host\share\x becomes
// \\host\share\x, which IsNetworkPath then refuses.
func fromFinalPath(p string) string {
	switch {
	case strings.HasPrefix(p, `\\?\UNC\`):
		return `\\` + p[len(`\\?\UNC\`):]
	case strings.HasPrefix(p, `\\?\`) && classifyWindowsVolume(p[len(`\\?\`):]) == windowsDriveVolume:
		return p[len(`\\?\`):]
	default:
		// A volume without a drive letter (\\?\Volume{guid}\) stays in its
		// device form and is refused as not local.
		return p
	}
}
