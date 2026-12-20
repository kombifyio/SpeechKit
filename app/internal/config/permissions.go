package config

// checkConfigFilePermissions is the stable internal entry point. The
// OS-specific implementation lives in checkConfigFilePermissionsOS
// (permissions_windows.go for NTFS DACLs, permissions_other.go for POSIX).
// Do not collapse this into a direct call without preserving build-tag dispatch.
func checkConfigFilePermissions(path string) (string, error) {
	return checkConfigFilePermissionsOS(path)
}
