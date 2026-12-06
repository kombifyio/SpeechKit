package secrets

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func testMasterKey(fill byte) []byte {
	key := make([]byte, secretMasterKeyLen)
	for i := range key {
		key[i] = fill + byte(i)
	}
	return key
}

func TestSealSecretRoundTrips(t *testing.T) {
	key := testMasterKey(0x11)

	for name, plaintext := range map[string]string{
		"short":            "hf_token",
		"whitespace":       "  padded token  ",
		"unicode":          "clé-secrète-🔐",
		"aes block length": strings.Repeat("a", 16),
		"long":             strings.Repeat("token-", 512),
	} {
		t.Run(name, func(t *testing.T) {
			envelope, err := sealSecret("api-key", key, []byte(plaintext))
			if err != nil {
				t.Fatalf("sealSecret: %v", err)
			}
			if bytes.Contains(envelope, []byte(plaintext)) {
				t.Fatal("envelope leaked the plaintext")
			}
			plain, err := openSecret("api-key", key, envelope)
			if err != nil {
				t.Fatalf("openSecret: %v", err)
			}
			assertTestSecret(t, "decrypted secret", string(plain), plaintext)
		})
	}
}

func TestSealSecretUsesAFreshNoncePerCall(t *testing.T) {
	key := testMasterKey(0x22)

	first, err := sealSecret("api-key", key, []byte("same-secret"))
	if err != nil {
		t.Fatalf("sealSecret: %v", err)
	}
	second, err := sealSecret("api-key", key, []byte("same-secret"))
	if err != nil {
		t.Fatalf("sealSecret: %v", err)
	}
	if bytes.Equal(first, second) {
		t.Fatal("two seals of the same secret produced the same envelope")
	}
}

func TestSealSecretTreatsEmptyPayloadLikeDPAPI(t *testing.T) {
	key := testMasterKey(0x33)

	envelope, err := sealSecret("api-key", key, nil)
	if err != nil || envelope != nil {
		t.Fatalf("sealSecret(empty) = (%v, %v), want nil nil", envelope, err)
	}
	plain, err := openSecret("api-key", key, nil)
	if err != nil || plain != nil {
		t.Fatalf("openSecret(empty) = (%v, %v), want nil nil", plain, err)
	}
}

func TestOpenSecretRejectsUnusableEnvelopes(t *testing.T) {
	key := testMasterKey(0x44)
	envelope, err := sealSecret("api-key", key, []byte("secret-value"))
	if err != nil {
		t.Fatalf("sealSecret: %v", err)
	}

	wrongVersion := append([]byte(nil), envelope...)
	wrongVersion[0] = secretEnvelopeVersion + 1

	flippedTag := append([]byte(nil), envelope...)
	flippedTag[len(flippedTag)-1] ^= 0xFF

	garbage := []byte{secretEnvelopeVersion, 0x00, 0x01, 0x02, 0x03}

	for name, tc := range map[string]struct {
		key      []byte
		envelope []byte
		want     error
	}{
		"wrong key":         {key: testMasterKey(0x55), envelope: envelope, want: errSecretEnvelopeCorrupt},
		"tampered tag":      {key: key, envelope: flippedTag, want: errSecretEnvelopeCorrupt},
		"unknown version":   {key: key, envelope: wrongVersion, want: errSecretEnvelopeVersion},
		"truncated":         {key: key, envelope: envelope[:len(envelope)-1], want: errSecretEnvelopeCorrupt},
		"garbage":           {key: key, envelope: garbage, want: errSecretEnvelopeTruncated},
		"short master key":  {key: key[:16], envelope: envelope, want: errSecretKeySize},
		"oversize open key": {key: append(append([]byte(nil), key...), 0x00), envelope: envelope, want: errSecretKeySize},
	} {
		t.Run(name, func(t *testing.T) {
			plain, err := openSecret("api-key", tc.key, tc.envelope)
			if !errors.Is(err, tc.want) {
				t.Fatalf("openSecret error = %v, want %v", err, tc.want)
			}
			if plain != nil {
				t.Fatal("openSecret returned data alongside an error")
			}
		})
	}
}

func TestSealSecretRejectsBadMasterKeySizes(t *testing.T) {
	for name, key := range map[string][]byte{
		"nil":   nil,
		"short": testMasterKey(0x66)[:31],
		"long":  append(testMasterKey(0x77), 0x00),
	} {
		t.Run(name, func(t *testing.T) {
			envelope, err := sealSecret("api-key", key, []byte("secret-value"))
			if !errors.Is(err, errSecretKeySize) {
				t.Fatalf("sealSecret error = %v, want errSecretKeySize", err)
			}
			if envelope != nil {
				t.Fatal("sealSecret returned an envelope alongside an error")
			}
		})
	}
}

func TestSecretEnvelopeErrorsCarryNoSecretMaterial(t *testing.T) {
	key := testMasterKey(0x88)
	envelope, err := sealSecret("api-key", key, []byte("secret-value"))
	if err != nil {
		t.Fatalf("sealSecret: %v", err)
	}

	_, openErr := openSecret("api-key", testMasterKey(0x99), envelope)
	if openErr == nil {
		t.Fatal("openSecret accepted the wrong master key")
	}
	message := openErr.Error()
	if strings.Contains(message, "secret-value") || strings.Contains(message, string(key)) {
		t.Fatal("error message leaked secret material")
	}
}

func TestSecretEnvelopeBindsCanonicalName(t *testing.T) {
	key := testMasterKey(0x42)
	envelope, err := sealSecret(" named-secret:ONE ", key, []byte("credential"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := openSecret("named-secret:ONE", key, envelope)
	if err != nil || string(plain) != "credential" {
		t.Fatalf("canonical name round trip: %v", err)
	}
	if plain, err := openSecret("named-secret:TWO", key, envelope); !errors.Is(err, errSecretEnvelopeCorrupt) || plain != nil {
		t.Fatalf("ciphertext substitution accepted: %v", err)
	}
	// A real v1 ciphertext is still not trustworthy under any secret name.
	aead, err := newSecretAEAD(key)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, aead.NonceSize())
	legacy := append([]byte{1}, nonce...)
	legacy = aead.Seal(legacy, nonce, []byte("credential"), []byte{1})
	if plain, err := openSecret("named-secret:ONE", key, legacy); !errors.Is(err, errSecretEnvelopeVersion) || plain != nil {
		t.Fatalf("unbound legacy envelope accepted: %v", err)
	}
	legacy[0] = secretEnvelopeVersion
	if _, err := openSecret("named-secret:ONE", key, legacy); !errors.Is(err, errSecretEnvelopeCorrupt) {
		t.Fatalf("rewritten legacy header accepted: %v", err)
	}
}
