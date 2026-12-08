package procguard

import (
	"errors"
	"os"
	"runtime"
	"strings"
)

// On macOS every child of SpeechKit.app runs with the app's TCC grants
// (microphone, Accessibility, Input Monitoring) and is never prompted for
// them. A program the app launches from a location the user's own processes
// can write - Homebrew's /opt/homebrew, ~/Library, a PATH entry - is
// therefore a way for any of those processes to borrow the grants. The
// helpers here are what the launchers use to refuse that.

// ErrUntrustedExecutable reports an executable [RootOwnedExecutable] refused.
var ErrUntrustedExecutable = errors.New("procguard: executable is not in a root-owned location")

// DeveloperOptIn reports whether the developer escape hatch named by env
// (SPEECHKIT_ALLOW_WHISPER_PATH and its siblings) is set to "1".
//
// On macOS a release build (the `production` build tag the shipped desktop
// binary carries) ignores every such variable: any process of the user can
// set one for the whole GUI session with `launchctl setenv`, and the program
// it unlocks would inherit SpeechKit's TCC grants. Development builds, and
// every build on Windows and Linux, honour them as before.
func DeveloperOptIn(env string) bool {
	if releaseBuild && runtime.GOOS == "darwin" {
		return false
	}
	return strings.TrimSpace(os.Getenv(env)) == "1"
}
