package secrets

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kombifyio/SpeechKit/app/internal/runtimepath"
)

// fileStore keeps one encrypted blob per secret under runtimepath.SecretsDir()
// and delegates the encryption to the platform. Windows supplies DPAPI
// (store_windows.go); macOS supplies AES-256-GCM under a Keychain-held master
// key (store_darwin.go). The layout, the filename mapping and the file modes
// are identical on both so a secret written by one backend is only ever
// readable by the same backend on the same machine.
type fileStore struct {
	protect   func(string, []byte) ([]byte, error)
	unprotect func(string, []byte) ([]byte, error)
}

func (s *fileStore) Load(name string) (string, bool, error) {
	path, err := secretFilePath(name)
	if err != nil {
		return "", false, err
	}
	data, err := os.ReadFile(path) // #nosec G304 -- secretFilePath maps names to a scoped secrets-dir filename.
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	plain, err := s.unprotect(strings.TrimSpace(name), data)
	if err != nil {
		return "", false, err
	}
	value := strings.TrimSpace(string(plain))
	// The returned string is a copy; the byte buffer need not outlive it.
	clear(plain)
	return value, true, nil
}

func (s *fileStore) Store(name, value string) error {
	path, err := secretFilePath(name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	plain := []byte(value)
	protected, err := s.protect(strings.TrimSpace(name), plain)
	clear(plain)
	if err != nil {
		return err
	}
	return os.WriteFile(path, protected, 0o600)
}

func (s *fileStore) Delete(name string) error {
	path, err := secretFilePath(name)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// secretFilePath fails closed with productid.ErrNoIdentity when no product
// identity names the secrets directory.
func secretFilePath(name string) (string, error) {
	dir, err := runtimepath.SecretsDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, secretFileName(name)), nil
}

var safeSecretFileNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func secretFileName(name string) string {
	name = strings.TrimSpace(name)
	if safeSecretFileNamePattern.MatchString(name) {
		return name + ".bin"
	}
	// The hashed value is the secret's identifier ("huggingface-user",
	// "named-secret:openai"), never the secret itself: SHA-256 only derives a
	// filesystem-safe file name for an identifier that carries characters a
	// path cannot. The secret is protected by the platform backend, not by
	// this hash.
	// codeql[go/weak-sensitive-data-hashing] hashes the secret's name, not the secret
	sum := sha256.Sum256([]byte(name)) // codeql[go/weak-sensitive-data-hashing] hashes the secret's name, not the secret
	return "secret-" + hex.EncodeToString(sum[:]) + ".bin"
}
