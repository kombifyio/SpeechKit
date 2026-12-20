//go:build !windows

package config

import (
	"fmt"
	"os"
)

// insecureConfigPermissionBits is the POSIX mode mask that flags a config
// file as readable or writable by users other than the owner. config.toml
// may hold provider API keys, DSNs, or secret references, so it must be
// owner-only on multi-user systems. On Windows the equivalent check uses
// the NTFS DACL (see permissions_windows.go).
const insecureConfigPermissionBits os.FileMode = 0o077

// checkConfigFilePermissionsOS checks file permissions using POSIX mode bits.
// The Windows equivalent walks the NTFS DACL (see permissions_windows.go).
func checkConfigFilePermissionsOS(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	return configPermissionWarning(path, info.Mode().Perm()), nil
}

func configPermissionWarning(path string, perm os.FileMode) string {
	if perm&insecureConfigPermissionBits == 0 {
		return ""
	}
	return fmt.Sprintf(
		"config file %s has insecure permissions %#o (group/world accessible); "+
			"recommend running: chmod 600 %s",
		path, perm, path,
	)
}
