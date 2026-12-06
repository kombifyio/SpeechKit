package config

import (
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/SpeechKit/app/internal/secrets"
)

// Foundry credential endpoint binding.
//
// A Microsoft Foundry resource key is the secret of one Azure AI resource.
// It is meaningless to another resource and must never be sent to one: the
// request would carry the key of resource A to resource B, where it is a
// credential that belongs to somebody else. The settings control plane can
// change [providers.foundry] project_endpoint, and so can a config.toml
// edit, so a key that was entered for one endpoint must not follow the
// configuration to another one.
//
// The endpoint a credential was entered for is recorded next to it in the
// operating system's secret store, under the credential's own name with a
// suffix. The record holds the endpoint host and nothing else: it says
// which resource the key belongs to, never what the key is.
//
// What this does not cover, stated plainly: a credential that was never
// entered through the app — one that comes from the process environment,
// from an external secret manager, or from a config.toml the operator wrote by hand — carries
// no record, and no record can be invented for it, because neither the
// environment nor a config file says which endpoint a key was meant for.
// Such a credential keeps working exactly as before. Binding it would need
// a place to keep the pin that belongs to the credential itself (a
// [providers.foundry] setting naming the endpoint the key was entered for,
// next to api_key_env), which is a configuration schema change and not this
// change. Until that exists, the honest scope of the binding is the
// credentials the app entered.

// ErrFoundryCredentialEndpointMismatch means a stored Foundry credential
// belongs to another endpoint than the one that is configured now.
var ErrFoundryCredentialEndpointMismatch = errors.New("foundry credential was entered for a different endpoint")

// foundryCredentialBindingSuffix names the secret-store entry that holds
// the endpoint a Foundry credential was entered for. The suffix keeps the
// record apart from the credential it belongs to.
const foundryCredentialBindingSuffix = "_FOUNDRY_ENDPOINT"

// FoundryCredentialEndpointBindingName returns the secret-store name that
// holds the endpoint a Foundry credential was entered for.
func FoundryCredentialEndpointBindingName(envName string) string {
	name := strings.TrimSpace(envName)
	if name == "" {
		return ""
	}
	return name + foundryCredentialBindingSuffix
}

// foundryEndpointScope returns the endpoint the Foundry adapters would send
// a resource key to: the effective project endpoint (a machine policy pin
// wins over the configured value) reduced to its host.
//
// The host is the resource: one account serves several projects, and the
// resource key belongs to the account, so a project endpoint and the
// account endpoint of the same resource are one scope. It is "" when no
// usable endpoint is configured — there is then nothing to bind a key to.
func foundryEndpointScope(cfg *Config) string {
	if cfg == nil {
		return ""
	}
	endpoint := strings.TrimSpace(cfg.FoundryProjectEndpoint())
	if endpoint == "" {
		return ""
	}
	host, err := FoundryInferenceHost(endpoint)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

// BindFoundryCredentialEndpoint records the endpoint a Foundry credential
// was entered for, so that a later change of the endpoint does not send the
// key there.
//
// The record lives in the operating system's secret store next to the
// credential, so it is per device, per credential and never leaves the
// machine. A credential entered while no endpoint is configured has no
// endpoint to be bound to: the record of an earlier endpoint is dropped
// instead, so the credential is not silently pinned to it.
func BindFoundryCredentialEndpoint(cfg *Config, envName string) error {
	name := FoundryCredentialEndpointBindingName(envName)
	if name == "" {
		return nil
	}
	scope := foundryEndpointScope(cfg)
	if scope == "" {
		return ClearFoundryCredentialEndpoint(envName)
	}
	return secrets.SetNamedSecret(name, scope)
}

// ClearFoundryCredentialEndpoint removes the endpoint record of a Foundry
// credential, so a credential entered again at another endpoint is not
// refused by the record of the earlier one.
func ClearFoundryCredentialEndpoint(envName string) error {
	name := FoundryCredentialEndpointBindingName(envName)
	if name == "" {
		return nil
	}
	return secrets.ClearNamedSecret(name)
}

// CheckFoundryCredentialEndpoint verifies that the stored Foundry credential
// belongs to the endpoint that is configured now.
//
// A credential without a record was not entered through the app (see the
// note at the top of this file) and is left alone. A credential whose record
// names another endpoint is refused: it would otherwise be sent to a
// resource it does not belong to.
func CheckFoundryCredentialEndpoint(cfg *Config, envName string) error {
	scope := foundryEndpointScope(cfg)
	if scope == "" {
		return nil
	}
	bound, ok := foundryCredentialEndpoint(envName)
	if !ok {
		return nil
	}
	if bound == scope {
		return nil
	}
	return fmt.Errorf("%w: the stored Foundry key was entered for %q, but the configured endpoint is %q; enter the key again for this endpoint",
		ErrFoundryCredentialEndpointMismatch, bound, scope)
}

// foundryCredentialEndpoint reads the endpoint a credential was entered for.
//
// Only the secret store is consulted. An environment variable of the same
// name is not a record: a process environment must not be able to claim a
// credential for an endpoint.
func foundryCredentialEndpoint(envName string) (string, bool) {
	name := FoundryCredentialEndpointBindingName(envName)
	if name == "" {
		return "", false
	}
	value, status, err := secrets.ResolveNamedSecret(name, nil)
	if err != nil || status.ActiveSource != secrets.TokenSourceUser {
		return "", false
	}
	bound := strings.ToLower(strings.TrimSpace(value))
	if bound == "" {
		return "", false
	}
	return bound, true
}
