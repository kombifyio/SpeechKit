//go:build windows

package codex

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// volumeNameDOS is the GetFinalPathNameByHandle flag that asks for the path
// in the form the shell uses: a drive letter for a local volume, a UNC path
// for a network share. The public x/sys/windows package does not export the
// constant, so it is spelled out here (VOLUME_NAME_DOS = 0).
const volumeNameDOS = 0x0

// localFinalPath returns the final path of the file path names: the path
// with every symbolic link, junction and mount point resolved, as the
// kernel sees it.
//
// A file on a network share keeps its UNC form (\\server\share\...), and so
// does a file on a drive letter that Windows maps to a share (Z:\codex.exe
// on a mapped Z: resolves to \\server\share\codex.exe). A file on a local
// volume comes back as an ordinary drive path, with the \\?\ extended
// prefix removed.
//
// The file is opened for its attributes only, so a file nobody may read is
// still resolved; what matters is where it lives, not what it contains.
// The share mode is the most permissive one there is (read, write and
// delete): the kernel counts a share of reads as covering execute access as
// well, so resolving the binary while an earlier codex.exe is still running
// does not fail on a sharing violation.
func localFinalPath(path string) (string, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", &os.PathError{Op: "open", Path: path, Err: err}
	}
	handle, err := windows.CreateFile(
		name,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return "", &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer windows.CloseHandle(handle)

	buf := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), volumeNameDOS)
		if err != nil {
			return "", &os.PathError{Op: "final path", Path: path, Err: err}
		}
		if n < uint32(len(buf)) {
			break
		}
		buf = make([]uint16, n)
	}
	final := windows.UTF16ToString(buf)
	switch {
	case strings.HasPrefix(final, `\\?\UNC\`):
		// A file on a network share: keep the UNC form so the caller can
		// refuse it.
		return `\\` + strings.TrimPrefix(final, `\\?\UNC\`), nil
	case strings.HasPrefix(final, `\\?\`):
		// A file on a local volume: the extended prefix carries no meaning
		// for the caller.
		return strings.TrimPrefix(final, `\\?\`), nil
	default:
		return final, nil
	}
}
