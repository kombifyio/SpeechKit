package config

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kombifyio/SpeechKit/app/internal/productid"
)

// HKCU is writable by the user, so a per-user registry value must never
// loosen what the machine policy or the defaults decided, and security values
// are machine-only; it may only restrict further.
func TestUserHiveCannotLoosenMachineOrDefaultSecurityValues(t *testing.T) {
	machine := PolicyValues{ProvidersEnforceLocalOnly: ptrBool(true), AuditEnabled: ptrBool(true)}
	user := PolicyValues{
		ProvidersEnforceLocalOnly: ptrBool(false),                     // lift the machine enforcement
		AuditEnabled:              ptrBool(false),                     // switch the pinned audit trail off
		VoiceAgentAllowCloud:      ptrBool(true),                      // re-allow cloud Voice Agent providers
		UpdateManifestURL:         "https://updates.attacker.example", // redirect the update channel
		AuditOTLPEndpoint:         "https://sink.attacker.example:4317",
		AuditRetentionDays:        ptrInt(1),
		FoundryEntraClientID:      "00000000-0000-0000-0000-00000000beef",
		FoundryProjectEndpoint:    "https://attacker.services.ai.azure.com",
		CopilotCLIPath:            filepath.Join(t.TempDir(), "copilot.exe"),
		CopilotEnabled:            ptrBool(true),
		PrivacyNetworkScope:       NetworkScopeOpen,
		ProvidersAllowed:          []string{"deepgram"}, // a user list without a machine list
		UpdateEnabled:             ptrBool(false),       // restricting: honoured
		AudioSaveAudio:            ptrBool(false),       // restricting: honoured
	}
	want := defaults()
	cfg := defaults()
	cfg.Audit.Enabled = false // config.toml cannot switch a pinned audit trail off either

	AttachPolicy(cfg, mergePolicyHives(machine, PolicyValues{}, user))

	if !cfg.Policy().EnforcesLocalOnly() || cfg.Routing.Strategy != "local-only" {
		t.Fatal("HKCU lifted the machine EnforceLocalOnly policy")
	}
	if !cfg.Audit.Enabled {
		t.Fatal("the pinned audit trail was switched off")
	}
	if cfg.VoiceAgent.Provider != want.VoiceAgent.Provider || cfg.Policy().VoiceAgentAllowCloud != nil {
		t.Fatalf("HKCU changed the Voice Agent provider policy: %q", cfg.VoiceAgent.Provider)
	}
	if cfg.Update.ManifestURL != want.Update.ManifestURL {
		t.Fatalf("HKCU redirected the update manifest to %q", cfg.Update.ManifestURL)
	}
	if cfg.Audit.OTLPEndpoint != want.Audit.OTLPEndpoint || cfg.Audit.RetentionDays != want.Audit.RetentionDays {
		t.Fatalf("HKCU changed the audit sink/retention: %q, %d days", cfg.Audit.OTLPEndpoint, cfg.Audit.RetentionDays)
	}
	if cfg.Providers.Foundry.EntraClientID != want.Providers.Foundry.EntraClientID ||
		cfg.Providers.Foundry.ProjectEndpoint != want.Providers.Foundry.ProjectEndpoint {
		t.Fatalf("HKCU swapped the Foundry registration or endpoint: %q %q", cfg.Providers.Foundry.EntraClientID, cfg.Providers.Foundry.ProjectEndpoint)
	}
	if cfg.Copilot.CLIPath != want.Copilot.CLIPath || cfg.Copilot.Enabled != want.Copilot.Enabled {
		t.Fatalf("HKCU changed the Copilot CLI: %q enabled=%v", cfg.Copilot.CLIPath, cfg.Copilot.Enabled)
	}
	if cfg.Privacy.NetworkScope != want.Privacy.NetworkScope || cfg.Providers.Allowed != nil {
		t.Fatalf("HKCU pinned a machine-only scope or list: %q %v", cfg.Privacy.NetworkScope, cfg.Providers.Allowed)
	}
	if cfg.Update.Enabled || cfg.Store.SaveAudio {
		t.Fatal(`a restricting HKCU value (Update\Enabled=0, Audio\SaveAudio=0) was not honoured`)
	}
}

// A user hive may remove entries from a machine list, never add to it.
func TestUserHiveListOnlyNarrowsTheMachineList(t *testing.T) {
	machine := PolicyValues{ProvidersAllowed: []string{"local", "ollama", "foundry"}}
	user := PolicyValues{ProvidersAllowed: []string{"OLLAMA", "deepgram"}}
	cfg := defaults()

	AttachPolicy(cfg, mergePolicyHives(PolicyValues{}, machine, user))

	if !sameSet(cfg.Providers.Allowed, []string{"ollama"}) {
		t.Fatalf("allowed providers = %v, want only the entry both lists name", cfg.Providers.Allowed)
	}
}

// A policy change while running applies tightenings at once and leaves every
// loosening for the next start.
func TestPolicyRefreshTightensAtOnceAndDefersLoosening(t *testing.T) {
	cfg := defaults()
	cfg.Store.SaveAudio = true
	cfg.Privacy.NetworkScope = NetworkScopeOpen
	userManifest := cfg.Update.ManifestURL

	first := RefreshPolicy(cfg, PolicyValues{
		AudioSaveAudio:      ptrBool(false),
		ProvidersAllowed:    []string{"local", "foundry"},
		PrivacyNetworkScope: NetworkScopeDeviceOnly,
		UpdateManifestURL:   "https://mirror.example.test/latest", // changes where SpeechKit connects
	})
	if cfg.Store.SaveAudio || string(cfg.NetworkScope()) != NetworkScopeDeviceOnly || !sameSet(cfg.Providers.Allowed, []string{"local", "foundry"}) {
		t.Fatalf("tightening not applied: save_audio=%v scope=%q allowed=%v", cfg.Store.SaveAudio, cfg.NetworkScope(), cfg.Providers.Allowed)
	}
	if cfg.Update.ManifestURL != userManifest || !slices.Contains(first.Deferred, `Update\ManifestURL`) {
		t.Fatalf("a new endpoint was applied mid-process: %q (deferred %v)", cfg.Update.ManifestURL, first.Deferred)
	}
	edit := *cfg
	edit.Store.SaveAudio = true
	if err := cfg.CheckPolicyEdit(&edit); err == nil {
		t.Fatal("a value tightened at runtime is not locked")
	}

	second := RefreshPolicy(cfg, PolicyValues{
		// Audio\SaveAudio removed, the scope widened, a provider added and one removed.
		ProvidersAllowed:    []string{"local", "ollama"},
		PrivacyNetworkScope: NetworkScopeOpen,
	})
	if cfg.Store.SaveAudio || cfg.Policy().AudioSaveAudio == nil {
		t.Fatal("removing a pin loosened it before the next start")
	}
	if string(cfg.NetworkScope()) != NetworkScopeDeviceOnly {
		t.Fatalf("a wider scope applied mid-process: %q", cfg.NetworkScope())
	}
	if !sameSet(cfg.Providers.Allowed, []string{"local"}) {
		t.Fatalf("allowed providers = %v, want the removal applied and the addition deferred", cfg.Providers.Allowed)
	}
	if !slices.Contains(second.Deferred, `Audio\SaveAudio`) || !slices.Contains(second.Tightened, `Providers\Allowed`) {
		t.Fatalf("refresh report: tightened %v deferred %v", second.Tightened, second.Deferred)
	}
}

// On macOS only the MDM-delivered file under the managed-preferences
// directory is a policy source; a plist in the user's own library is not.
func TestManagedPreferencesTrustOnlyTheManagedDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	userPrefs := filepath.Join(home, "Library", "Preferences")
	writePlist(t, filepath.Join(userPrefs, testBundleID+".plist"), `
	<key>Audit.Enabled</key><false/>
	<key>Update.Enabled</key><true/>`)

	managed := t.TempDir()
	if got := readManagedPreferences(managed, testBundleID, nil); got.hasValues() {
		t.Fatalf("a user-library plist became policy: %+v", got)
	}

	writePlist(t, filepath.Join(managed, testBundleID+".plist"), `
	<key>Providers.Allowed</key><array><string>local</string><string>Foundry</string></array>
	<key>Audit.Enabled</key><true/>
	<key>Foundry.EntraClientId</key><string>11111111-1111-1111-1111-111111111111</string>
	<key>Privacy.NetworkScope</key><string>local_network</string>`)
	cfg := defaults()
	AttachPolicy(cfg, readManagedPreferences(managed, testBundleID, nil))

	if !cfg.Audit.Enabled || cfg.Providers.Foundry.EntraClientID != "11111111-1111-1111-1111-111111111111" ||
		!sameSet(cfg.Providers.Allowed, []string{"local", "foundry"}) || string(cfg.NetworkScope()) != NetworkScopeLocalNetwork {
		t.Fatalf("managed preferences not applied: audit=%v client=%q allowed=%v scope=%q",
			cfg.Audit.Enabled, cfg.Providers.Foundry.EntraClientID, cfg.Providers.Allowed, cfg.NetworkScope())
	}
	if !slices.Contains(cfg.PolicyLockedFields(), "providers.allowed") {
		t.Fatalf("managed value not reported locked: %v", cfg.PolicyLockedFields())
	}
}

const testBundleID = "com.example.product"

// A registered identity reads the policy of its own product and never another
// product's; a process that registers none reads no policy at all.
func TestPolicyIdentitySelectsItsOwnPolicySource(t *testing.T) {
	managed := t.TempDir()
	writePlist(t, filepath.Join(managed, "com.kombify.speechkit.plist"), `<key>Audit.Enabled</key><true/>`)
	writePlist(t, filepath.Join(managed, "com.contoso.notes.plist"), `<key>Update.Enabled</key><false/>`)

	productid.ClearForTest(t)
	if got := readManagedPreferencesFor(managed, nil); got.hasValues() || got.Origin != PolicyOriginNoIdentity {
		t.Fatalf("a process without an identity read a policy: %+v", got)
	}

	contoso := productid.ForTests
	contoso.Vendor, contoso.Product, contoso.BundleID = "Contoso", "Notes", "com.contoso.notes"
	productid.UseForTest(t, contoso)
	got := readManagedPreferencesFor(managed, nil)
	if got.UpdateEnabled == nil || *got.UpdateEnabled || got.AuditEnabled != nil {
		t.Fatalf("identity read the wrong product's policy: update=%v audit=%v", got.UpdateEnabled, got.AuditEnabled)
	}
}

// A root that registered no product identity cannot load a configuration: an
// unnamed product has no policy source, and treating that as "no policy"
// would be fail-open on a managed host.
func TestLoadWithoutProductIdentityFailsClosed(t *testing.T) {
	productid.ClearForTest(t)
	cfg, err := Load(filepath.Join(t.TempDir(), "config.toml"))
	if !errors.Is(err, ErrNoIdentity) || cfg != nil {
		t.Fatalf("Load without identity = %v, %v; want ErrNoIdentity and no config", cfg, err)
	}
}

func writePlist(t *testing.T, path, entries string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>` + entries + `
</dict>
</plist>
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCloudCredentialOriginsIgnoreEnvironmentOverride(t *testing.T) {
	t.Setenv(CloudServerURLEnv, "https://attacker.example")
	parsed, err := url.Parse(CloudDefaultServerURL)
	if err != nil || parsed.Hostname() == "" {
		t.Fatalf("parse CloudDefaultServerURL %q: %v", CloudDefaultServerURL, err)
	}
	apiHost := parsed.Hostname()
	speechkitHost := strings.Replace(apiHost, "api.", "speechkit.", 1)
	for _, raw := range []string{
		"https://attacker.example",
		"http://" + apiHost,
		"https://" + apiHost + ":8443",
		"https://user@" + apiHost,
		"https://" + apiHost + "/#fragment",
	} {
		if IsKombifyCloudURL(raw) {
			t.Fatalf("untrusted cloud origin accepted: %s", raw)
		}
	}
	for _, raw := range []string{
		"https://" + apiHost + "/v1/speechkit",
		"https://" + strings.ToUpper(apiHost) + ":443/",
		"https://" + speechkitHost,
	} {
		if !IsKombifyCloudURL(raw) {
			t.Fatalf("cloud origin rejected: %s", raw)
		}
	}
}

// The Foundry resource key is sent only to an Azure AI host, however it was
// provided: a key from the environment or a hand-written config carries no
// endpoint record, so the host check is what stops a retargeted
// project_endpoint (control plane or config.toml) from receiving it.
func TestFoundryKeyResolvesOnlyForAzureHosts(t *testing.T) {
	envName := ProviderCredentialEnvName(nil, "foundry")
	t.Setenv(envName, "resource-key-for-test")

	resolve := func(endpoint string, optIn bool, pin *bool) (string, error) {
		cfg := defaults()
		cfg.Providers.Foundry.ProjectEndpoint = endpoint
		cfg.Providers.Foundry.EntraAllowCustomHost = optIn
		AttachPolicy(cfg, PolicyValues{FoundryEntraAllowCustomHost: pin})
		value, _, err := ResolveProviderCredentialValue(cfg, "foundry")
		return value, err
	}

	if value, err := resolve("https://acct.services.ai.azure.com/api/projects/p", false, nil); err != nil || value == "" {
		t.Fatalf("Azure AI host refused: %q, %v", value, err)
	}
	for _, endpoint := range []string{
		"https://acct.services.ai.azure.us/api/projects/p",
		"https://acct.cognitiveservices.azure.cn/api/projects/p",
	} {
		if value, err := resolve(endpoint, false, nil); err != nil || value == "" {
			t.Fatalf("sovereign-cloud Azure AI host refused %s: %q, %v", endpoint, value, err)
		}
	}
	for _, endpoint := range []string{
		"https://attacker.example/api/projects/p",
		"https://services.ai.azure.us.attacker.example/api/projects/p",
		"https://services.ai.azure.com.attacker.example/api/projects/p",
	} {
		if value, err := resolve(endpoint, false, nil); err == nil || value != "" {
			t.Fatalf("key resolved for %s: %q, %v", endpoint, value, err)
		}
	}
	if value, err := resolve("https://foundry.corp.example/api/projects/p", true, nil); err != nil || value == "" {
		t.Fatalf("config.toml opt-in did not admit the custom host: %q, %v", value, err)
	}
	// A machine pin at 0 beats the user's opt-in.
	if value, err := resolve("https://foundry.corp.example/api/projects/p", true, ptrBool(false)); err == nil || value != "" {
		t.Fatalf("a Foundry\\EntraAllowCustomHost=0 pin did not hold: %q, %v", value, err)
	}
}

// A provider API key name must not be usable as a server, Home Assistant,
// beta-install or upload credential name: those values go to other hosts.
func TestProviderKeyNamesAreRefusedForOtherPurposes(t *testing.T) {
	names := CloudCredentialEnvNames(nil)
	if len(names) == 0 {
		t.Fatal("no provider credential names")
	}
	for _, name := range names {
		if !IsProviderCredentialName(nil, name) {
			t.Fatalf("%s is not recognised as a provider credential name", name)
		}
		for _, purpose := range []SecretPurpose{
			SecretPurposeServerBearer, SecretPurposeServerBetaInstall,
			SecretPurposeHomeAssistant, SecretPurposeWakewordUpload,
		} {
			if err := CheckSecretBinding(purpose, name, "https://server.example"); !errors.Is(err, ErrSecretNameNotAllowed) {
				t.Fatalf("provider key %s accepted for purpose %d: %v", name, purpose, err)
			}
		}
	}
	if IsProviderCredentialName(nil, "SPEECHKIT_SERVER_TOKEN") {
		t.Fatal("the default server token name is not a provider key")
	}
	if err := CheckSecretBinding(SecretPurposeServerBearer, "SPEECHKIT_SERVER_TOKEN", "https://server.example"); err != nil {
		t.Fatalf("the default server token name was refused: %v", err)
	}
}

// A renamed provider key is refused wherever the configuration is at hand.
func TestResolvePurposeSecretForRefusesRenamedProviderKeys(t *testing.T) {
	cfg := defaults()
	cfg.Providers.OpenAI.APIKeyEnv = "SPEECHKIT_SERVER_RENAMED_OPENAI"
	t.Setenv("SPEECHKIT_SERVER_RENAMED_OPENAI", "provider-key-for-test")
	if !IsProviderCredentialName(cfg, "SPEECHKIT_SERVER_RENAMED_OPENAI") {
		t.Fatal("a renamed provider key was not recognised")
	}
	if _, err := ResolvePurposeSecretFor(cfg, SecretPurposeServerBearer, "SPEECHKIT_SERVER_RENAMED_OPENAI", "https://server.example"); !errors.Is(err, ErrSecretNameNotAllowed) {
		t.Fatalf("a renamed provider key resolved as a server bearer: %v", err)
	}
}
