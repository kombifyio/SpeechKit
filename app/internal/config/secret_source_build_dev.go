//go:build !production

package config

// developerSecretSourceCLIAllowed is true outside the shipped desktop client;
// see secret_source_build_production.go and credentials.go.
const developerSecretSourceCLIAllowed = true
