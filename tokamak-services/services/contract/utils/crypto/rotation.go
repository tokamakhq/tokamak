package crypto

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

// DecryptWithPrevious keeps legacy records readable during a bounded key
// rotation. Errors never include plaintext, ciphertext or key material.
func DecryptWithPrevious(current, previous, ciphertext string) (string, error) {
	if strings.HasPrefix(ciphertext, "tmk1:") {
		parts := strings.SplitN(ciphertext, ":", 3)
		if len(parts) != 3 {
			return "", errors.New("invalid encryption envelope")
		}
		for _, key := range []string{current, previous} {
			if key != "" && keyVersion(key) == parts[1] {
				plain, err := DecryptString(key, parts[2])
				if err == nil {
					return plain, nil
				}
			}
		}
		return "", errors.New("encryption envelope cannot be opened with configured keys")
	}
	for _, key := range []string{current, previous} {
		if key == "" {
			continue
		}
		plain, err := DecryptString(key, ciphertext)
		if err == nil {
			return plain, nil
		}
	}
	return "", errors.New("legacy ciphertext cannot be opened with configured keys")
}

// Reencrypt verifies both the old record and the new record before returning
// a versioned ciphertext. Persistence must use a compare-and-swap transaction.
func Reencrypt(current, previous, ciphertext string) (string, error) {
	if current == "" {
		return "", errors.New("current encryption key is required")
	}
	plain, err := DecryptWithPrevious(current, previous, ciphertext)
	if err != nil {
		return "", err
	}
	sealed, err := EncryptString(current, plain)
	if err != nil {
		return "", errors.New("could not encrypt record")
	}
	envelope := "tmk1:" + keyVersion(current) + ":" + sealed
	check, err := DecryptWithPrevious(current, "", envelope)
	if err != nil || check != plain {
		return "", errors.New("re-encryption verification failed")
	}
	return envelope, nil
}

func keyVersion(key string) string {
	// Match the legacy AES key normalization; equivalent keys have one version.
	normalized := make([]byte, 32)
	copy(normalized, []byte(key))
	sum := sha256.Sum256(normalized)
	return hex.EncodeToString(sum[:8])
}
