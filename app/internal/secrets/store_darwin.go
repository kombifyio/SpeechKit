//go:build darwin && cgo

package secrets

import (
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/keybase/go-keychain"

	"github.com/kombifyio/SpeechKit/app/internal/productid"
)

// macOS has no DPAPI, and putting every provider key in its own Keychain item
// would ask the user to authorise each one separately on an ad-hoc signed
// build (the signature changes on every rebuild, so the Keychain treats each
// build as a new application). Instead a single generic-password item holds a
// random 32-byte master key and the secrets stay AES-256-GCM files under
// runtimepath.SecretsDir(), exactly like the Windows DPAPI layout. That is one
// Keychain prompt per build identity for the whole store.
//
// The item's service is the registered product's bundle identifier, so it
// shows up in Keychain Access under the same name as the desktop client, and
// its label is "<DisplayName> secrets master key". Both are resolved when the
// key is first needed, not at package init, because the composition root
// registers the identity after the package variables are set up.
const keychainMasterKeyAccount = "secrets-master-key"

// keychainNames returns the service and label of the registered product's
// master-key item, or productid.ErrNoIdentity.
func keychainNames() (service, label string, err error) {
	p, err := productid.Current()
	if err != nil {
		return "", "", err
	}
	return p.BundleID, p.DisplayName() + " secrets master key", nil
}

// newDefaultStore wraps the shared file store (filestore.go) in AES-256-GCM
// under the Keychain-held master key.
func newDefaultStore() secretBackend {
	return newKeychainFileStore("", keychainMasterKeyAccount)
}

// newKeychainFileStore keeps the master key in the item service/account; an
// empty service is the registered product's bundle identifier.
func newKeychainFileStore(service, account string) *fileStore {
	master := &keychainMasterKey{service: service, account: account}
	return &fileStore{
		protect: func(name string, plain []byte) ([]byte, error) {
			// An empty payload seals to an empty blob, so it needs no key and
			// must not cost a Keychain prompt.
			if len(plain) == 0 {
				return nil, nil
			}
			key, err := master.resolve()
			if err != nil {
				return nil, err
			}
			return sealSecret(name, key, plain)
		},
		unprotect: func(name string, envelope []byte) ([]byte, error) {
			if len(envelope) == 0 {
				return nil, nil
			}
			key, err := master.resolve()
			if err != nil {
				return nil, err
			}
			return openSecret(name, key, envelope)
		},
	}
}

// keychainMasterKey resolves the master key at most once per process so a run
// costs at most one Keychain prompt. A failed attempt is deliberately not
// cached: a user who unlocks the Keychain and retries succeeds without
// restarting the app. The mutex is held across the Keychain call so concurrent
// callers queue behind one prompt instead of racing into several.
type keychainMasterKey struct {
	service string // empty: the registered product's bundle identifier
	account string

	mu  sync.Mutex
	key []byte
}

func (k *keychainMasterKey) resolve() ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()

	if len(k.key) == secretMasterKeyLen {
		return k.key, nil
	}
	service, label, err := keychainNames()
	if err != nil {
		return nil, err
	}
	if k.service != "" {
		service = k.service
	}
	key, err := loadOrCreateKeychainMasterKey(service, label, k.account)
	if err != nil {
		return nil, err
	}
	k.key = key
	return key, nil
}

func loadOrCreateKeychainMasterKey(service, label, account string) ([]byte, error) {
	key, err := readKeychainMasterKey(service, label, account)
	if err != nil {
		return nil, err
	}
	switch len(key) {
	case secretMasterKeyLen:
		return key, nil
	case 0:
		return createKeychainMasterKey(service, label, account)
	default:
		// An item of the wrong size is not ours to overwrite: fail closed
		// rather than silently orphan whatever it protects.
		return nil, fmt.Errorf("secrets: keychain master key has %d bytes, want %d: %w",
			len(key), secretMasterKeyLen, ErrSecureStoreUnavailable)
	}
}

func readKeychainMasterKey(service, label, account string) ([]byte, error) {
	query := keychain.NewItem()
	query.SetSecClass(keychain.SecClassGenericPassword)
	query.SetService(service)
	query.SetAccount(account)
	query.SetMatchLimit(keychain.MatchLimitOne)
	query.SetReturnAttributes(true)
	query.SetReturnData(true)

	results, err := keychain.QueryItem(query)
	if err != nil {
		if errors.Is(err, keychain.ErrorItemNotFound) {
			return nil, nil
		}
		return nil, keychainUnavailable("read master key", err)
	}
	if len(results) == 0 {
		return nil, nil
	}
	if results[0].Label != label {
		return nil, plantedMasterKey(service, account)
	}
	return results[0].Data, nil
}

var plantedMasterKeyWarning sync.Once

// plantedMasterKey refuses a master-key item SpeechKit did not create.
//
// Any process of the user can add a generic-password item under this
// service and account before SpeechKit first runs; one whose key it chose
// would let it decrypt every secret SpeechKit later stores. An ad-hoc
// signed build has no team identifier, so a Keychain access group cannot
// pin the item to SpeechKit, and the item's access list is not readable
// through this API. What remains is provenance by attribute: SpeechKit
// always creates the item with its own label, while `security
// add-generic-password` without -l and most tools label an item with its
// service name. An item without the label is treated as tampered: never used
// and never overwritten, because it may still be what protects the secrets
// on disk. The user removes it in Keychain Access and enters the keys again.
// This stops an unsophisticated plant, not one that copies the label.
func plantedMasterKey(service, account string) error {
	// A failed resolve is retried on every secret access; warn once.
	plantedMasterKeyWarning.Do(func() {
		slog.Warn("secrets: refusing a keychain master key SpeechKit did not create",
			"service", service, "account", account)
	})
	return fmt.Errorf("secrets: the keychain item %q (account %q) was not created by SpeechKit; "+
		"delete it in Keychain Access and enter your keys again: %w", service, account, ErrSecureStoreUnavailable)
}

func createKeychainMasterKey(service, label, account string) ([]byte, error) {
	key := make([]byte, secretMasterKeyLen)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("secrets: generate keychain master key: %w", err)
	}

	item := keychain.NewGenericPassword(service, account, label, key, "")
	// No access group: an ad-hoc signed build has no team identifier, and an
	// access group it cannot claim would make the item unreadable.
	item.SetSynchronizable(keychain.SynchronizableNo)
	item.SetAccessible(keychain.AccessibleWhenUnlocked)

	if err := keychain.AddItem(item); err != nil {
		if errors.Is(err, keychain.ErrorDuplicateItem) {
			// Another process created the item between the read and the add.
			return readExistingKeychainMasterKey(service, label, account)
		}
		return nil, keychainUnavailable("store master key", err)
	}
	return key, nil
}

func readExistingKeychainMasterKey(service, label, account string) ([]byte, error) {
	existing, err := readKeychainMasterKey(service, label, account)
	if err != nil {
		return nil, err
	}
	if len(existing) != secretMasterKeyLen {
		return nil, fmt.Errorf("secrets: keychain master key vanished after a duplicate-item add: %w",
			ErrSecureStoreUnavailable)
	}
	return existing, nil
}

// keychainUnavailable reports a Keychain failure as an unavailable secure
// store so callers keep their documented env/Doppler fallback. The Keychain
// error is wrapped too, so a caller can still test for a specific OSStatus.
// Keychain errors carry status codes and static messages, never key material.
func keychainUnavailable(op string, err error) error {
	return fmt.Errorf("secrets: keychain %s: %w: %w", op, ErrSecureStoreUnavailable, err)
}
