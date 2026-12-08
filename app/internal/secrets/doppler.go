package secrets

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/kombifyio/SpeechKit/app/internal/safepath"
)

// DefaultDopplerSecretLookup runs the Doppler CLI to retrieve a single secret value.
// It hides the console window on Windows to avoid terminal flashes in GUI mode.
func DefaultDopplerSecretLookup(dopplerPath, key, project, cfg string) (string, error) {
	// Absolute, local (no \\host\share), a regular file named doppler(.exe):
	// a relative name would be resolved against PATH or the working directory.
	if err := safepath.Executable(dopplerPath, "doppler", "doppler.exe"); err != nil {
		return "", fmt.Errorf("doppler executable: %w", err)
	}
	//nolint:noctx // no context parameter exists in this public lookup hook.
	cmd := exec.Command( // #nosec G204 -- dopplerPath passed safepath.Executable before launch.
		dopplerPath, "secrets", "get", key,
		"--plain",
		"--project", project,
		"--config", cfg,
		"--no-read-env",
	)
	// Suppress console window in Wails/GUI context.
	configureDopplerCommand(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// FindDopplerExecutable locates the doppler CLI binary.
// lookPath is injected so callers (and tests) can substitute exec.LookPath.
// Checks DOPPLER_PATH env override, PATH, and common Windows installation directories.
func FindDopplerExecutable(lookPath func(string) (string, error)) string {
	if custom := strings.TrimSpace(os.Getenv("DOPPLER_PATH")); custom != "" && dopplerFileExists(custom) {
		return custom
	}

	if resolved, err := lookPath("doppler"); err == nil && strings.TrimSpace(resolved) != "" {
		return resolved
	}

	candidates := []string{
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Microsoft", "WinGet", "Links", "doppler.exe"),
		filepath.Join(os.Getenv("USERPROFILE"), "AppData", "Local", "Microsoft", "WinGet", "Links", "doppler.exe"),
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Doppler", "doppler.exe"),
		filepath.Join(os.Getenv("ProgramFiles"), "Doppler", "doppler.exe"),
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "Doppler", "doppler.exe"),
	}

	for _, candidate := range candidates {
		if dopplerFileExists(candidate) {
			return candidate
		}
	}

	return ""
}

// dopplerFileExists admits only a local absolute regular file named
// doppler(.exe). An os.Stat alone would probe \\host\share\doppler.exe over
// SMB for any value the environment or a settings file supplies.
func dopplerFileExists(path string) bool {
	return safepath.Executable(path, "doppler", "doppler.exe") == nil
}
