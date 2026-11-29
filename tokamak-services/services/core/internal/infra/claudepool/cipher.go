// Package claudepool holds the infrastructure behind domain/claudepool: the
// at-rest cipher for pooled secrets and the upstream token validator.
package claudepool

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/hkdf"

	legacycrypto "tokamak/contract/utils/crypto"
	domain "tokamak/core/internal/domain/claudepool"
)

// KeyConfig is the rotation-aware key set from env.
type KeyConfig struct {
	// Current is the key new ciphertexts are written under, named by CurrentID.
	Current   string
	CurrentID string
	// Previous is optional: the key that CurrentID replaced, still needed to
	// decrypt rows the rekey job has not visited yet.
	Previous   string
	PreviousID string
	// LegacySecret is MODEL_PROVIDER_SECRET, which the earlier pool scheme used
	// with contract/utils/crypto (pad/truncate key handling, no AAD). Rows copied
	// from the earlier pool_contributions table carry key id domain.LegacyKeyID and are decrypted with
	// it — decrypt only, never encrypt.
	LegacySecret         string
	LegacySecretPrevious string
}

// Cipher implements domain/claudepool.Cipher: AES-256-GCM with a key derived
// per key id by HKDF-SHA256 from the configured secret, AAD binding the
// ciphertext to its organization. Wire format: base64(nonce || ciphertext).
type Cipher struct {
	cfg KeyConfig
}

// NewCipher validates the configuration. An empty current key is refused
// here rather than at first use, so a misconfigured pool fails at boot.
func NewCipher(cfg KeyConfig) (*Cipher, error) {
	if strings.TrimSpace(cfg.Current) == "" {
		return nil, errors.New("claude pool: encryption key is empty")
	}
	if strings.TrimSpace(cfg.CurrentID) == "" {
		return nil, errors.New("claude pool: encryption key id is empty")
	}
	if cfg.CurrentID == domain.LegacyKeyID {
		return nil, fmt.Errorf("claude pool: key id %q is reserved for migrated rows", domain.LegacyKeyID)
	}
	if cfg.Previous != "" && strings.TrimSpace(cfg.PreviousID) == "" {
		return nil, errors.New("claude pool: previous encryption key is set without an id")
	}
	if cfg.PreviousID != "" && cfg.PreviousID == cfg.CurrentID {
		return nil, errors.New("claude pool: previous key id equals the current key id; a rotation needs a NEW id or old ciphertext becomes undecryptable")
	}
	if cfg.PreviousID == domain.LegacyKeyID {
		return nil, fmt.Errorf("claude pool: previous key id %q is reserved for migrated rows", domain.LegacyKeyID)
	}
	return &Cipher{cfg: cfg}, nil
}

// CurrentKeyID implements domain.Cipher.
func (c *Cipher) CurrentKeyID() string { return c.cfg.CurrentID }

// Encrypt implements domain.Cipher.
func (c *Cipher) Encrypt(plaintext, aad string) (string, string, error) {
	gcm, err := c.aead(c.cfg.Current, c.cfg.CurrentID)
	if err != nil {
		return "", "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), []byte(aad))
	return base64.StdEncoding.EncodeToString(sealed), c.cfg.CurrentID, nil
}

// Decrypt implements domain.Cipher.
func (c *Cipher) Decrypt(keyID, ciphertext, aad string) (string, error) {
	switch keyID {
	case domain.LegacyKeyID:
		if c.cfg.LegacySecret == "" {
			return "", errors.New("claude pool: legacy row but MODEL_PROVIDER_SECRET is not configured")
		}
		return legacycrypto.DecryptWithPrevious(c.cfg.LegacySecret, c.cfg.LegacySecretPrevious, ciphertext)
	case c.cfg.CurrentID:
		return c.open(c.cfg.Current, keyID, ciphertext, aad)
	case c.cfg.PreviousID:
		if c.cfg.Previous == "" {
			return "", fmt.Errorf("claude pool: no key configured for id %q", keyID)
		}
		return c.open(c.cfg.Previous, keyID, ciphertext, aad)
	default:
		return "", fmt.Errorf("claude pool: unknown key id %q", keyID)
	}
}

func (c *Cipher) open(secret, keyID, ciphertext, aad string) (string, error) {
	gcm, err := c.aead(secret, keyID)
	if err != nil {
		return "", err
	}
	data, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil {
		return "", fmt.Errorf("claude pool: ciphertext is not base64: %w", err)
	}
	if len(data) < gcm.NonceSize() {
		return "", errors.New("claude pool: ciphertext too short")
	}
	nonce, body := data[:gcm.NonceSize()], data[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, body, []byte(aad))
	if err != nil {
		return "", errors.New("claude pool: decryption failed (wrong key, tampered row, or moved between organizations)")
	}
	return string(plain), nil
}

// aead derives a 32-byte key with HKDF-SHA256 (salt: fixed label, info: the key
// id) so a short or long secret is handled by a KDF rather than by padding or
// truncation, and so two key ids never share an AES key even if an operator
// reuses a secret.
func (c *Cipher) aead(secret, keyID string) (cipher.AEAD, error) {
	r := hkdf.New(sha256.New, []byte(secret), []byte("tokamak-claude-pool-v1"), []byte(keyID))
	key := make([]byte, 32)
	if _, err := io.ReadFull(r, key); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// DecryptableKeyIDs implements domain.Cipher: the key ids this process can
// open — current, previous (if configured) and the legacy id when the legacy
// secret is present. The rekey job only touches rows under these ids, so a
// rolling deployment where an older pod meets a newer key id leaves those rows
// alone instead of marking them invalid.
func (c *Cipher) DecryptableKeyIDs() []string {
	ids := []string{c.cfg.CurrentID}
	if c.cfg.Previous != "" && c.cfg.PreviousID != "" {
		ids = append(ids, c.cfg.PreviousID)
	}
	if c.cfg.LegacySecret != "" {
		ids = append(ids, domain.LegacyKeyID)
	}
	return ids
}
