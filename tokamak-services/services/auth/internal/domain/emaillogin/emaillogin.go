// Package emaillogin holds the rules for signing in with a one-time code or
// link sent by email: how a challenge is made, how its secrets are hashed,
// and how a guess is checked. It imports no HTTP or database package (R1).
//
// One request produces one email carrying BOTH:
//
//   - a 6-digit code, typed where the request started. It works across
//     devices (ask on a laptop, read the mail on a phone), and a mail
//     scanner that fetches links cannot use it up;
//   - a link, opened from the inbox. Its page asks for a click before it
//     signs in, so a scanner's prefetch does not consume it either.
//
// Neither secret is stored. The challenge keeps HMACs keyed from the
// service's encryption secret, so a database read cannot be turned into a
// sign-in, and an offline guess of the 6-digit space is impossible without
// the key.
package emaillogin

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

const (
	// CodeDigits is the length of the typed code.
	CodeDigits = 6
	// DefaultTTL bounds how long an emailed code or link works.
	DefaultTTL = 10 * time.Minute
	// DefaultMaxAttempts is how many wrong guesses spend a challenge. With
	// six digits that is a 1-in-200,000 chance per challenge, and each new
	// challenge needs a fresh email to the owner's inbox.
	DefaultMaxAttempts = 5
	// keyLabel domain-separates this key from every other use of the secret.
	keyLabel = "tokamak-auth/email-login/v1"
	// idBytes and secretBytes size the challenge id and the link secret.
	idBytes     = 18
	secretBytes = 32
)

var (
	// ErrInvalidCode covers every refusal of a guess: wrong code, unknown or
	// spent challenge, expired, too many attempts. One error, so the answer
	// says nothing about which.
	ErrInvalidCode = errors.New("the code is wrong or has expired")
	// ErrDisabled reports that email sign-in is off on this deployment.
	ErrDisabled = errors.New("email code sign-in is not enabled")
)

// Challenge is one stored sign-in request.
type Challenge struct {
	ID         string
	Email      string
	CodeHash   []byte
	LinkHash   []byte
	Attempts   int
	ExpiresAt  time.Time
	ConsumedAt *time.Time
	CreatedAt  time.Time
}

// Issued is a new challenge plus the two secrets that go into the email and
// nowhere else.
type Issued struct {
	Challenge  Challenge
	Code       string
	LinkSecret string
}

// Hasher derives and checks the keyed hashes.
type Hasher struct {
	key []byte
	now func() time.Time
}

// NewHasher derives the key from the service's encryption secret.
func NewHasher(secret string) (*Hasher, error) {
	if strings.TrimSpace(secret) == "" {
		return nil, errors.New("email sign-in needs an encryption secret")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(keyLabel))
	return &Hasher{key: mac.Sum(nil), now: time.Now}, nil
}

// Now is the hasher's clock, overridable in tests.
func (h *Hasher) Now() time.Time { return h.now() }

// Issue creates a challenge for an already-normalized address.
func (h *Hasher) Issue(email string, ttl time.Duration) (Issued, error) {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	id, err := randomToken(idBytes)
	if err != nil {
		return Issued{}, err
	}
	secret, err := randomToken(secretBytes)
	if err != nil {
		return Issued{}, err
	}
	code, err := randomCode()
	if err != nil {
		return Issued{}, err
	}
	now := h.now().UTC()
	return Issued{
		Challenge: Challenge{
			ID:        id,
			Email:     email,
			CodeHash:  h.hash("code", id, code),
			LinkHash:  h.hash("link", id, secret),
			ExpiresAt: now.Add(ttl),
			CreatedAt: now,
		},
		Code:       code,
		LinkSecret: secret,
	}, nil
}

// DecoyID returns an id shaped like a real one. Requests for addresses that
// may not sign in get a decoy, so the answer is the same for every address.
func DecoyID() string {
	id, err := randomToken(idBytes)
	if err != nil {
		return "decoy"
	}
	return id
}

// Guess is what the caller presents: the typed code or the link secret.
type Guess struct {
	Code       string
	LinkSecret string
}

// Normalize strips the spaces and dashes people type into codes.
func (g Guess) Normalize() Guess {
	code := strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(g.Code))
	return Guess{Code: code, LinkSecret: strings.TrimSpace(g.LinkSecret)}
}

// WellFormed reports whether the guess could possibly match, so obviously
// malformed input is refused without touching storage.
func (g Guess) WellFormed() bool {
	if g.LinkSecret != "" {
		return len(g.LinkSecret) <= 128
	}
	if len(g.Code) != CodeDigits {
		return false
	}
	for _, r := range g.Code {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// Usable reports whether a stored challenge can still be redeemed at all.
func (h *Hasher) Usable(c Challenge, maxAttempts int) bool {
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	return c.ConsumedAt == nil && h.now().Before(c.ExpiresAt) && c.Attempts < maxAttempts
}

// Matches checks a guess against a challenge in constant time.
func (h *Hasher) Matches(c Challenge, g Guess) bool {
	if g.LinkSecret != "" {
		return hmac.Equal(h.hash("link", c.ID, g.LinkSecret), c.LinkHash)
	}
	return hmac.Equal(h.hash("code", c.ID, g.Code), c.CodeHash)
}

func (h *Hasher) hash(kind, id, secret string) []byte {
	mac := hmac.New(sha256.New, h.key)
	fmt.Fprintf(mac, "%s|%s|%s", kind, id, secret)
	return mac.Sum(nil)
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// randomCode draws a uniform 6-digit code, leading zeros included.
func randomCode() (string, error) {
	limit := big.NewInt(1_000_000)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%0*d", CodeDigits, n.Int64()), nil
}
