//go:build production

package config

// developerSecretSourceCLIAllowed is false in the shipped desktop client
// (the `production` build tag): the developer secret-source CLI is one more
// program from a user-writable location (PATH, its own path override)
// started on every secret-lookup miss. The server, CLI and development
// builds keep it. credentials.go names the source.
const developerSecretSourceCLIAllowed = false
