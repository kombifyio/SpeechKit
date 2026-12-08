package procguard

import (
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
)

// A local sidecar (whisper-server, llama-server, Piper, the wake-word
// helpers) needs the operating system's basics and the GPU runtime's knobs,
// not the host's credentials. An exec.Cmd without Env inherits everything:
// every provider API key in the user's environment, and LLAMA_ARG_* settings
// that switch llama-server endpoints on behind the host's back.

// sidecarEnvKeep exempts OS basics and standard POSIX locale settings from
// name-based deny rules so the child can start and find its temp dir.
// Explicit drops (SetSidecarEnvDrop / GGML_BACKEND_PATH) and credential-bearing
// values are still denied.
var sidecarEnvKeep = map[string]bool{
	"PATH": true, "PATHEXT": true,
	"SYSTEMROOT": true, "SYSTEMDRIVE": true, "WINDIR": true,
	"TEMP": true, "TMP": true, "TMPDIR": true,
	"HOME": true, "USERPROFILE": true, "LOCALAPPDATA": true, "APPDATA": true,
	"LANG": true, "LANGUAGE": true,
	"LC_ALL": true, "LC_CTYPE": true, "LC_MESSAGES": true,
	"LC_NUMERIC": true, "LC_TIME": true, "LC_COLLATE": true, "LC_MONETARY": true,
}

// sidecarEnvDropPrefixes are variable families that carry cloud credentials,
// secret-manager tokens or SpeechKit's own settings, plus LLAMA_* which
// llama-server reads as command-line flags (the host sets the ones it means).
var sidecarEnvDropPrefixes = []string{
	"AWS_", "AZURE_", "GOOGLE_", "GCLOUD_", "DOPPLER_",
	"SPEECHKIT_", "KOMBIFY_", "LLAMA_",
}

// sidecarEnvDropSuffixes catch credentials by their conventional names
// (OPENAI_API_KEY, HF_TOKEN, CLOUDFLARE_API_TOKEN, PGPASSWORD, MYSQL_PWD,
// SENTRY_DSN, DATABASE_URL, …). "PASSWORD" has no separator so PGPASSWORD
// matches; "_PWD" keeps one so the shell's PWD and OLDPWD do not.
var sidecarEnvDropSuffixes = []string{
	"_API_KEY", "_APIKEY", "_KEY", "_TOKEN", "_SECRET", "PASSWORD", "PASSWD",
	"_PASS", "_PWD", "_CREDENTIALS", "_DSN", "DATABASE_URL",
}

// sidecarEnvDropNames are single variables a sidecar or host tool must not
// see whatever their value: GGML_BACKEND_PATH makes whisper.cpp and llama.cpp
// load the named library as a compute backend, into a process the host trusts.
var sidecarEnvDropNames = map[string]bool{
	"GGML_BACKEND_PATH": true,
}

// Match URL userinfo (including malformed escapes), MySQL driver DSNs and
// keyword connection strings without parsing or logging credential values.
var credentialDSN = regexp.MustCompile(`(?i)` +
	`[a-z][a-z0-9+.-]*://[^/?#\s]*@|` +
	`^[^\s:/@]+:[^\s@]*@(?:[a-z][a-z0-9+.-]*\(|/)|` +
	`(?:^|[\s;?&])(?:password|passwd|pass|pwd|token|secret|api_key)\s*=`)

func credentialConnectionString(value string) bool {
	value = strings.TrimSpace(value)
	if credentialDSN.MatchString(value) {
		return true
	}
	// Query parameter names may be percent-encoded in connection URLs.
	u, err := url.Parse(value)
	if err != nil || u.Scheme == "" {
		return false
	}
	for name := range u.Query() {
		switch strings.ToLower(name) {
		case "password", "passwd", "pass", "pwd", "token", "secret", "api_key":
			return true
		}
	}
	return false
}

var (
	sidecarEnvMu    sync.RWMutex
	sidecarEnvExtra []string
)

// SetSidecarEnvDrop registers further variable names that [HostSidecarEnv]
// drops, for credentials whose environment variable name is configurable
// and therefore matches no convention. It replaces the previous set.
func SetSidecarEnvDrop(names []string) {
	cleaned := make([]string, 0, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			cleaned = append(cleaned, name)
		}
	}
	sidecarEnvMu.Lock()
	sidecarEnvExtra = cleaned
	sidecarEnvMu.Unlock()
}

// HostSidecarEnv is [SidecarEnv] applied to this process's environment and
// the names registered with [SetSidecarEnvDrop]. Assign it to exec.Cmd.Env
// before starting a local sidecar.
func HostSidecarEnv() []string {
	sidecarEnvMu.RLock()
	extra := append([]string(nil), sidecarEnvExtra...)
	sidecarEnvMu.RUnlock()
	return sidecarEnv(os.Environ(), nil, extra)
}

// HostToolEnv is [HostSidecarEnv] for an external host tool that reads its own
// settings from the environment, such as the Azure CLI's AZURE_CONFIG_DIR and
// AZURE_CORE_* or an installer (winget, msiexec). A name starting with one of
// keep survives the family prefixes above; it is still dropped when it looks
// like a credential, carries a credential connection string, is listed in
// sidecarEnvDropNames, or was registered with [SetSidecarEnvDrop].
func HostToolEnv(keep ...string) []string {
	sidecarEnvMu.RLock()
	extra := append([]string(nil), sidecarEnvExtra...)
	sidecarEnvMu.RUnlock()
	return sidecarEnv(os.Environ(), keep, extra)
}

// ToolEnv is [SidecarEnv] with explicit keep prefixes (see [HostToolEnv]).
func ToolEnv(environ, keep []string, drop ...string) []string {
	return sidecarEnv(environ, keep, drop)
}

// SidecarEnv returns the entries of environ ("NAME=value") a local sidecar
// may inherit. It drops the credential and configuration families listed
// above and every name in drop; it keeps the operating-system basics (PATH,
// SystemRoot, TEMP/TMP, HOME/USERPROFILE, LANG and LC_*) and everything else,
// GPU runtime variables (CUDA_*, HIP_*, VULKAN_*, GGML_*, METAL_*) included,
// except GGML_BACKEND_PATH. Credential-bearing connection strings are dropped
// regardless of the name. Names compare case-insensitively, as Windows does.
func SidecarEnv(environ []string, drop ...string) []string {
	return sidecarEnv(environ, nil, drop)
}

func sidecarEnv(environ, keep, drop []string) []string {
	dropNames := make(map[string]bool, len(drop))
	for _, name := range drop {
		if name = strings.ToUpper(strings.TrimSpace(name)); name != "" {
			dropNames[name] = true
		}
	}
	keepPrefixes := make([]string, 0, len(keep))
	for _, prefix := range keep {
		if prefix = strings.ToUpper(strings.TrimSpace(prefix)); prefix != "" {
			keepPrefixes = append(keepPrefixes, prefix)
		}
	}
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, value, _ := strings.Cut(entry, "=")
		// Windows keeps per-drive working directories as "=C:=C:\…" entries;
		// they have no name and carry nothing secret.
		if name == "" || (sidecarEnvAllowed(strings.ToUpper(name), keepPrefixes, dropNames) && !credentialConnectionString(value)) {
			out = append(out, entry)
		}
	}
	return out
}

func sidecarEnvAllowed(name string, keepPrefixes []string, dropNames map[string]bool) bool {
	if dropNames[name] || sidecarEnvDropNames[name] {
		return false
	}
	if sidecarEnvKeep[name] {
		return true
	}
	if !hasAnyPrefix(name, keepPrefixes) && hasAnyPrefix(name, sidecarEnvDropPrefixes) {
		return false
	}
	for _, suffix := range sidecarEnvDropSuffixes {
		if strings.HasSuffix(name, suffix) {
			return false
		}
	}
	return true
}

func hasAnyPrefix(name string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}
