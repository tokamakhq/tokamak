package billing

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"time"

	"tokamak/contract/billingcontract"
)

// Capability tokens for the redirect leg — the donor's `confirmtoken.go`
// pattern, with the one thing it was missing.
//
// # What the donor does, and why it is right
//
// The donor mints 32 random bytes, returns them once, and stores only a
// SHA-256 hash on the row (confirmtoken.go:32-44). There is no HMAC, no JWT and
// no claims. That looks under-engineered and is not:
//
//   - 256 bits of entropy means there is no dictionary or brute-force surface,
//     so an unkeyed hash is sufficient. A keyed MAC would add a secret to
//     rotate for no gain.
//   - a token that carries no claims cannot be trusted to describe itself.
//     Verification reads the ROW, so the authority is always the database — a
//     self-describing token is authoritative about its own subject, which is
//     precisely what you do not want on a link a customer's browser follows.
//   - hash-at-rest means a database dump does not hand out live capabilities.
//
// # The one thing added
//
// An explicit EXPIRY. The donor's token is valid for the lifetime of the row
// (its own doc admits the practical window closes on settlement rather than on
// time), so a link mailed to a customer stays live indefinitely. A capability
// with no time bound is one that outlives every reason it existed, and the fix
// is one column.
//
// # Why the redirect leg needs a capability at all
//
// Stripe sends the customer's BROWSER back to us as a top-level navigation, so
// there is no Authorization header and no delegation JWT — the route is outside
// the identity group by necessity, not by preference. Without a capability the
// only alternative is an unauthenticated route keyed on the deposit id, which
// would let anyone enumerate deposits. The capability makes "you were sent here
// by the checkout we created" the credential.

// CapabilityTokenBytes is the entropy of a minted token. 32 bytes, matching the
// donor, which is well past any brute-force horizon for a value that is also
// time-bounded.
const CapabilityTokenBytes = 32

// NewCapabilityToken mints a token and returns (plaintext, hash).
//
// The plaintext is returned exactly once, to be embedded in the checkout return
// URL; only the hash is ever persisted.
func NewCapabilityToken() (token, hash string, err error) {
	b := make([]byte, CapabilityTokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", "", ErrInternal("mint capability token", err)
	}
	// RawURLEncoding: the token travels in a query parameter, so it must survive
	// URL encoding unchanged. Padding would be percent-encoded by some clients
	// and not others, which turns a comparison failure into an intermittent one.
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, HashCapabilityToken(token), nil
}

// HashCapabilityToken is the at-rest form: lowercase hex SHA-256, 64 chars,
// matching the column's length CHECK.
func HashCapabilityToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// VerifyCapabilityToken checks a presented token against a stored hash and an
// expiry.
//
// It FAILS CLOSED on an empty stored hash, an empty presented token and an
// absent expiry. The donor's version fails closed on the first two
// (confirmtoken.go:52-54) for a concrete reason: a row whose token was never
// minted, or whose mint failed, has an empty hash, and a comparison that
// accepted it would accept anything. The absent expiry is the same argument
// applied to the column this version adds.
//
// The comparison is constant-time over fixed-length digests, so neither the
// stored hash nor its length leaks through timing.
func VerifyCapabilityToken(storedHash string, expiresAt *time.Time, presented string, now time.Time) error {
	if storedHash == "" || presented == "" || expiresAt == nil {
		return errInvalidCapability()
	}
	if now.After(*expiresAt) {
		return errInvalidCapability()
	}
	got := HashCapabilityToken(presented)
	if subtle.ConstantTimeCompare([]byte(got), []byte(storedHash)) != 1 {
		return errInvalidCapability()
	}
	return nil
}

// errInvalidCapability is ONE refusal for every failure mode: no token, wrong
// token, expired token, no deposit.
//
// Distinguishing them would build an existence oracle over deposit ids on an
// unauthenticated route — the donor makes the same choice explicitly
// (addfunds.go:304-313 returns an identical "Transaction not found" for a
// missing row and a bad token).
func errInvalidCapability() *ProtocolError {
	return &ProtocolError{
		Code: CodeInvalidCapability, Status: http.StatusNotFound,
		Message: "this checkout link is not valid",
		Alert:   billingcontract.AlertNone, NoStore: true,
	}
}
