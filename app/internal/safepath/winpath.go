package safepath

import (
	"fmt"
	"strings"
)

// Windows path classification is plain string logic so it is the same, and
// testable, on every OS; only the Windows build applies it (see
// platformLocalAbsolute in local_windows.go).
//
// It is an allowlist. Win32 accepts many spellings that reach something other
// than a file on a local disk: UNC shares (\\host\share, //host/share),
// device and extended-length paths (\\.\, \\?\, //?/, \\?\UNC\), the NT
// object namespace (\??\), alternate data streams (file.txt:stream), DOS
// device names in any directory (C:\x\NUL.txt opens the NUL device) and
// components whose trailing dots or spaces Win32 strips (C:\x\piper.exe.
// opens piper.exe). The only accepted form is a drive letter, a colon and a
// separator followed by ordinary names.

// windowsVolumeKind says what kind of volume prefix a Windows path starts
// with.
type windowsVolumeKind int

const (
	// windowsNoVolume: relative, drive-relative (C:x) or rooted on the
	// current drive (\x). None of these is absolute.
	windowsNoVolume windowsVolumeKind = iota
	// windowsDriveVolume: X: followed by a separator.
	windowsDriveVolume
	// windowsOtherVolume: UNC, device, extended-length or NT namespace.
	windowsOtherVolume
)

func classifyWindowsVolume(p string) windowsVolumeKind {
	switch {
	case len(p) >= 2 && isSeparator(p[0]) && isSeparator(p[1]):
		return windowsOtherVolume
	case len(p) >= 4 && isSeparator(p[0]) && p[1] == '?' && p[2] == '?' && isSeparator(p[3]):
		return windowsOtherVolume
	case len(p) >= 3 && isDriveLetter(p[0]) && p[1] == ':' && isSeparator(p[2]):
		return windowsDriveVolume
	default:
		return windowsNoVolume
	}
}

func isDriveLetter(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// windowsLocalAbsoluteError returns nil only for X:\name\name... where every
// name is an ordinary file name.
func windowsLocalAbsoluteError(p string) error {
	switch classifyWindowsVolume(p) {
	case windowsOtherVolume:
		return fmt.Errorf("%w: %q", ErrNetworkPath, p)
	case windowsNoVolume:
		return fmt.Errorf("%w: %q", ErrNotAbsolute, p)
	}
	for _, name := range strings.FieldsFunc(p[3:], func(r rune) bool { return r == '\\' || r == '/' }) {
		if err := windowsNameError(name); err != nil {
			return fmt.Errorf("%w: %q", err, p)
		}
	}
	return nil
}

// windowsNameError checks one path component.
func windowsNameError(name string) error {
	if name == "." || name == ".." {
		return nil
	}
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return ErrInvalidName
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || strings.IndexByte(`:<>"|?*`, c) >= 0 {
			// ':' names an alternate data stream; the rest are wildcards
			// or are not valid in Win32 file names.
			return ErrInvalidName
		}
	}
	if isWindowsDeviceName(name) {
		return ErrInvalidName
	}
	return nil
}

// isWindowsDeviceName reports a DOS device name, which Win32 resolves in any
// directory and with any extension (NUL, nul.txt, COM1.log, CONIN$).
func isWindowsDeviceName(name string) bool {
	stem := name
	if i := strings.IndexByte(stem, '.'); i >= 0 {
		stem = stem[:i]
	}
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len(stem) < 4 || (stem[:3] != "COM" && stem[:3] != "LPT") {
		return false
	}
	// COM0-9 and LPT0-9, plus the superscript digits Windows also accepts.
	switch stem[3:] {
	case "0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
		return true
	}
	return false
}
