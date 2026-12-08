//go:build !production

package safepath

// releaseBuild is false outside a `production` build: tests, `go run` and
// development bundles.
const releaseBuild = false
