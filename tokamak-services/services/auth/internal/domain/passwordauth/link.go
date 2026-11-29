package passwordauth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// LinkPurpose separates what a signed link may be used for. A verification
// link can never be replayed as a reset link, because the purpose is inside
// the signed payload.
type LinkPurpose string

const (
	PurposeVerifyEmail   LinkPurpose = "verify_email"
	PurposePasswordReset LinkPurpose = "password_reset"
)

const (
	linkVersion = "v1"
	// keyLabel domain-separates the link key from every other use of the
	// auth encryption secret.
	keyLabel = "tokamak-auth/password-links/v1"
	// maxLinkLength bounds what Verify will parse from an untrusted caller.
	maxLinkLength = 2048
)

// LinkClaims is the signed content of an emailed link.
type LinkClaims struct {
	Purpose LinkPurpose `json:"p"`
	// UserID is the identity-provider account id the link acts on.
	UserID string `json:"sub"`
	// Email binds the link to the address it was sent to. A link stops
	// working if the account's email changes.
	Email string `json:"em"`
	// ExpiresAt is a Unix timestamp.
	ExpiresAt int64 `json:"exp"`
	// Fingerprint is a digest of the account's password credential when the
	// link was issued. Setting a new password changes it, which makes a reset
	// link single-use without any server-side state. Empty for verification
	// links, which are idempotent.
	Fingerprint string `json:"fp,omitempty"`
	// Nonce makes two links issued in the same second differ.
	Nonce string `json:"n"`
}

// LinkSigner issues and checks signed links. It holds no state beyond its key,
// so every auth replica accepts every link.
type LinkSigner struct {
	key []byte
	now func() time.Time
}

// NewLinkSigner derives the link key from the service's encryption secret.
func NewLinkSigner(secret string) (*LinkSigner, error) {
	if strings.TrimSpace(secret) == "" {
		return nil, errors.New("password links need an encryption secret")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(keyLabel))
	return &LinkSigner{key: mac.Sum(nil), now: time.Now}, nil
}

// Issue signs claims valid for ttl from now.
func (s *LinkSigner) Issue(purpose LinkPurpose, userID, email, fingerprint string, ttl time.Duration) (string, error) {
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	claims := LinkClaims{
		Purpose:     purpose,
		UserID:      userID,
		Email:       strings.ToLower(strings.TrimSpace(email)),
		ExpiresAt:   s.now().Add(ttl).Unix(),
		Fingerprint: fingerprint,
		Nonce:       base64.RawURLEncoding.EncodeToString(nonce),
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	body := linkVersion + "." + base64.RawURLEncoding.EncodeToString(payload)
	return body + "." + base64.RawURLEncoding.EncodeToString(s.sign(body)), nil
}

// Verify checks the signature, version, purpose and expiry and returns the
// claims. Every failure is ErrInvalidLink, so a caller learns nothing about
// which check refused it.
func (s *LinkSigner) Verify(raw string, purpose LinkPurpose) (LinkClaims, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxLinkLength {
		return LinkClaims{}, ErrInvalidLink
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 || parts[0] != linkVersion {
		return LinkClaims{}, ErrInvalidLink
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(sig, s.sign(parts[0]+"."+parts[1])) {
		return LinkClaims{}, ErrInvalidLink
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return LinkClaims{}, ErrInvalidLink
	}
	var claims LinkClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return LinkClaims{}, ErrInvalidLink
	}
	if claims.Purpose != purpose || claims.UserID == "" || claims.Email == "" {
		return LinkClaims{}, ErrInvalidLink
	}
	if s.now().Unix() > claims.ExpiresAt {
		return LinkClaims{}, ErrInvalidLink
	}
	return claims, nil
}

func (s *LinkSigner) sign(body string) []byte {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(body))
	return mac.Sum(nil)
}

// CredentialFingerprint digests the identity of a password credential. An
// account with no password yet (for example one created through Google)
// gets a fixed value, so its first reset link is still single-use.
func CredentialFingerprint(credentialID string, createdAt int64) string {
	if credentialID == "" {
		return "none"
	}
	sum := sha256.Sum256([]byte(credentialID + "|" + time.UnixMilli(createdAt).UTC().Format(time.RFC3339Nano)))
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}
