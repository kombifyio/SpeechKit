package codex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/procguard"
)

// errBinaryNotNative marks a codex target the bridge refuses to launch: on
// Windows anything but a native .exe (npm installs put codex.cmd/codex.ps1
// shims on PATH, and CreateProcess runs .cmd/.bat through cmd.exe, whose
// quoting rules Go's argument escaping does not cover).
var errBinaryNotNative = errors.New("codex binary is not a native executable")

// errBinaryNotLocal marks a codex target the bridge refuses to launch
// because it does not live on a local volume: a network share, a mapped
// drive or a link that points at one. Whoever controls that share runs code
// in the app's session, and the file the app would launch is not the file
// the user installed.
var errBinaryNotLocal = errors.New("codex binary is not on a local volume")

// binaryNames are the only file names agent_bridge.codex.binary_path may name.
var binaryNames = []string{"codex", "codex.exe"}

// requireRootOwned applies the macOS location rule of trustedBinary. Tests
// that drive a fixture binary from a temp directory switch it off.
var requireRootOwned = runtime.GOOS == "darwin"

// resolveBinary returns the codex binary to use: an explicitly configured
// path wins (it must be absolute); otherwise PATH lookup ("codex"). On
// Windows only a native codex.exe is accepted — a PATH hit on the npm
// codex.cmd shim is redirected to the codex.exe bundled inside the npm
// package, or refused with a speakable hint to configure binary_path. Every
// candidate is admitted before it is returned (admitLocalExecutable): the
// file has to live on a local volume. The resolved path is part of Status so
// hosts can log/audit exactly which binary is driven.
func resolveBinary(configured string) (string, error) {
	if configured = strings.TrimSpace(configured); configured != "" {
		if !filepath.IsAbs(configured) {
			return "", fmt.Errorf("agent_bridge.codex.binary_path %q must be an absolute path", configured)
		}
		if !nameAllowed(filepath.Base(configured)) {
			return "", fmt.Errorf("agent_bridge.codex.binary_path must name %s, not %q", strings.Join(binaryNames, " or "), filepath.Base(configured))
		}
		path, err := exec.LookPath(configured)
		if err != nil {
			return "", err
		}
		if err := checkNativeBinary(path); err != nil {
			return "", err
		}
		if err := admitLocalExecutable(path); err != nil {
			return "", err
		}
		return trustedBinary(path)
	}
	path, err := exec.LookPath("codex")
	if err != nil {
		return "", err
	}
	if checkNativeBinary(path) == nil {
		if err := admitLocalExecutable(path); err != nil {
			return "", err
		}
		return trustedBinary(path)
	}
	if native, ok := npmNativeBinary(path, runtime.GOARCH); ok {
		if err := admitLocalExecutable(native); err != nil {
			return "", err
		}
		return trustedBinary(native)
	}
	return "", fmt.Errorf("%w: found %s; set agent_bridge.codex.binary_path to the absolute path of codex.exe", errBinaryNotNative, filepath.Base(path))
}

// admitLocalExecutable refuses a codex target that does not live on a local
// volume. A path that names a network share (\\host\share\codex.exe, or a
// drive letter Windows maps to one) is executable over the network: whoever
// controls that share runs code in the app's session, and the bytes the app
// launches are the bytes the share serves that day. The path is followed to
// its final target first, so a symbolic link or a junction that points at a
// share is refused as well.
//
// The check is about where the file lives, not about what it contains: the
// path is returned unchanged, so the executable the bridge launches is the
// one the user installed (the npm shim stays a shim, the vendored codex.exe
// stays where the vendor layout expects it).
func admitLocalExecutable(path string) error {
	p := strings.TrimSpace(path)
	if p == "" {
		return fmt.Errorf("%w: the path is empty", errBinaryNotLocal)
	}
	if isNetworkOrDevicePath(p) {
		return fmt.Errorf("%w: %q is a network or device path", errBinaryNotLocal, p)
	}
	final, err := localFinalPath(p)
	if err != nil {
		return fmt.Errorf("%w: %q could not be resolved: %w", errBinaryNotLocal, p, err)
	}
	if isNetworkOrDevicePath(final) {
		return fmt.Errorf("%w: %q resolves to %q, which is not on a local volume", errBinaryNotLocal, p, final)
	}
	// On Windows the resolved target must carry the expected name too: a
	// codex.exe junction or symlink can point at another program, and the
	// path-based checks above only see where it lives. Unix keeps the
	// package-manager form codex -> codex.js.
	if runtime.GOOS == "windows" && !nameAllowed(filepath.Base(final)) {
		return fmt.Errorf("codex binary %q resolves to %q, which is not named %s", p, filepath.Base(final), strings.Join(binaryNames, " or "))
	}
	info, err := os.Stat(final)
	if err != nil {
		return fmt.Errorf("%w: %q could not be resolved: %w", errBinaryNotLocal, p, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %q is not a regular file", errBinaryNotLocal, p)
	}
	return nil
}

// isNetworkOrDevicePath reports whether path names something other than a
// plain local file: a UNC path (\\server\share, //server/share), a Win32
// device path (\\.\pipe\...) or an extended-length path (\\?\...), which
// reaches a share as well. Both separator styles are checked on every OS,
// so a Windows-style value is refused even when it is validated elsewhere.
func isNetworkOrDevicePath(path string) bool {
	p := strings.TrimSpace(path)
	if len(p) < 2 {
		return false
	}
	return isPathSeparator(p[0]) && isPathSeparator(p[1])
}

func isPathSeparator(c byte) bool { return c == '\\' || c == '/' }

// nameAllowed reports whether base is one of binaryNames.
func nameAllowed(base string) bool {
	for _, name := range binaryNames {
		if strings.EqualFold(base, name) {
			return true
		}
	}
	return false
}

// trustedBinary returns the path to launch. On macOS codex runs with
// SpeechKit's TCC grants (microphone, Accessibility), so it must be
// root-owned all the way up - Homebrew's /opt/homebrew and an npm prefix in
// the home directory belong to the user, and any of the user's processes
// could swap the binary there - and it is launched by its resolved path.
func trustedBinary(path string) (string, error) {
	if !requireRootOwned {
		return path, nil
	}
	resolved, err := procguard.RootOwnedExecutable(path)
	if err != nil {
		return "", fmt.Errorf("on macOS codex runs only from a root-owned location (install it with an administrator package, not Homebrew or a per-user npm prefix): %w", err)
	}
	return resolved, nil
}

// checkNativeBinary refuses targets the OS would run through a script host.
// Only Windows has that problem; other platforms execute the file directly.
func checkNativeBinary(path string) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	return windowsNativeBinary(path)
}

// windowsNativeBinary is the Windows rule: every extension except .exe is
// refused (.cmd/.bat go through cmd.exe, .ps1/.vbs/.js through their
// interpreters).
func windowsNativeBinary(path string) error {
	if !strings.EqualFold(filepath.Ext(path), ".exe") {
		return fmt.Errorf("%w: %s (only codex.exe is launched on Windows)", errBinaryNotNative, filepath.Base(path))
	}
	return nil
}

// npmNativeBinary locates the native codex.exe that `npm i -g @openai/codex`
// installs next to the codex.cmd shim: the shim lives in the npm prefix and
// the package vendors per-target binaries under
// node_modules/@openai/codex/vendor/<target-triple>/codex/codex.exe
// (optionally inside a per-platform @openai/codex-* dependency). Best effort:
// false means the caller must ask for an explicit binary_path.
func npmNativeBinary(shimPath, goarch string) (string, bool) {
	prefix := filepath.Dir(shimPath)
	pkg := filepath.Join(prefix, "node_modules", "@openai", "codex")
	triples := []string{"x86_64-pc-windows-msvc", "aarch64-pc-windows-msvc"}
	if goarch == "arm64" {
		triples[0], triples[1] = triples[1], triples[0]
	}
	var candidates []string
	for _, triple := range triples {
		candidates = append(candidates, filepath.Join(pkg, "vendor", triple, "codex", "codex.exe"))
	}
	for _, pattern := range []string{
		filepath.Join(pkg, "node_modules", "@openai", "codex-win32-*", "vendor", "*", "codex", "codex.exe"),
		filepath.Join(prefix, "node_modules", "@openai", "codex-win32-*", "vendor", "*", "codex", "codex.exe"),
	} {
		if matches, err := filepath.Glob(pattern); err == nil {
			candidates = append(candidates, matches...)
		}
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate, true
		}
	}
	return "", false
}

// codexEnvNames are the variables a codex child inherits by exact name: the
// operating-system basics codex and the commands it runs need (Windows and
// POSIX), and the proxy and CA settings its HTTPS client honours.
var codexEnvNames = map[string]bool{
	"PATH": true, "PATHEXT": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true, "TERM": true,
	"TMPDIR": true, "TEMP": true, "TMP": true, "LANG": true, "LANGUAGE": true,
	"SYSTEMROOT": true, "SYSTEMDRIVE": true, "WINDIR": true, "COMSPEC": true, "OS": true,
	"USERPROFILE": true, "USERNAME": true, "USERDOMAIN": true, "HOMEDRIVE": true, "HOMEPATH": true,
	"APPDATA": true, "LOCALAPPDATA": true, "PROGRAMDATA": true, "PROGRAMFILES": true,
	"PROGRAMFILES(X86)": true, "PROGRAMW6432": true, "COMMONPROGRAMFILES": true,
	"COMMONPROGRAMFILES(X86)": true, "COMMONPROGRAMW6432": true, "ALLUSERSPROFILE": true, "PUBLIC": true,
	"PSMODULEPATH": true, "NUMBER_OF_PROCESSORS": true, "PROCESSOR_ARCHITECTURE": true,
	"PROCESSOR_IDENTIFIER": true, "COMPUTERNAME": true, "__CF_USER_TEXT_ENCODING": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "ALL_PROXY": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "CURL_CA_BUNDLE": true,
	"NODE_EXTRA_CA_CERTS": true, "REQUESTS_CA_BUNDLE": true,
	// The agent's own SSH agent, for the git commands it runs as the user.
	// It is a capability the user grants to their agent, not a credential
	// of another service.
	"SSH_AUTH_SOCK": true,
}

// codexEnvPrefixes are the families a codex child inherits: locale, XDG
// directories, and codex's own settings and OpenAI credential (CODEX_HOME,
// OPENAI_API_KEY, OPENAI_BASE_URL).
var codexEnvPrefixes = []string{"LC_", "XDG_", "CODEX_", "OPENAI_"}

// allowedCodexEnv filters environ ("NAME=value") down to codexEnvNames and
// codexEnvPrefixes. Codex is an agent that runs commands in the user's
// project, so every other provider key, database password or SpeechKit
// token in the host's environment stays out of its reach. Names compare
// case-insensitively, as Windows does.
func allowedCodexEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(name)
		// "=C:=C:\…" per-drive working directories have no name.
		allowed := name == "" || codexEnvNames[upper]
		for _, prefix := range codexEnvPrefixes {
			allowed = allowed || strings.HasPrefix(upper, prefix)
		}
		if allowed {
			out = append(out, entry)
		}
	}
	return out
}

// codexEnv returns the child environment for a codex launch: the host
// environment filtered by allowedCodexEnv. The npm launcher (bin/codex.js)
// prepends the package's vendored helper directory (vendor/<triple>/path,
// which carries ripgrep) to PATH; launching codex.exe directly keeps that
// behavior when the binary sits in that vendored layout
// (…/vendor/<triple>/codex/codex[.exe]) and the directory exists; any other
// location never gets a PATH entry added.
func codexEnv(binary string) []string {
	env := allowedCodexEnv(os.Environ())
	archRoot := filepath.Dir(filepath.Dir(binary))
	if filepath.Base(filepath.Dir(binary)) != "codex" || !strings.EqualFold(filepath.Base(filepath.Dir(archRoot)), "vendor") {
		return env
	}
	helperDir := filepath.Join(archRoot, "path")
	if info, err := os.Stat(helperDir); err != nil || !info.IsDir() {
		return env
	}
	for i, kv := range env {
		if name, value, ok := strings.Cut(kv, "="); ok && strings.EqualFold(name, "PATH") {
			env[i] = name + "=" + helperDir + string(os.PathListSeparator) + value
			return env
		}
	}
	return append(env, "PATH="+helperDir)
}

// probeVersion runs `codex --version` with a short deadline and returns the
// first output line ("codex-cli 0.47.0" style). A probe failure is not fatal
// for detection — the caller degrades Status.Detail instead.
func probeVersion(ctx context.Context, binary string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--version")
	cmd.Env = codexEnv(binary)
	configureSysProcAttr(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	return line, nil
}
