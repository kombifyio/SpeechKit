//go:build production

package safepath

// releaseBuild is true in a binary built with the `production` tag, which the
// release scripts set for the shipped desktop client (scripts/build.ps1,
// scripts/build-macos.sh).
const releaseBuild = true
