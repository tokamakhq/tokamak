// Package localpassword holds the rules for passwords Tokamak verifies itself
// (TOKAMAK_AUTH_PASSWORD_DIRECTORY=local, config key PASSWORD_DIRECTORY: the
// Tokamak Lite sign-in): how a password is
// hashed and checked, and when an account is locked after failed attempts.
//
// Keycloak deployments never use it: there the realm holds the hash. This
// package imports no HTTP or database package (R1); the repository stores the
// PHC string it produces and the application service applies the lockout.
package localpassword

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

// Issuer and Provider key the users row of an account created for a local
// password. They never collide with a Keycloak issuer URL.
const (
	Issuer   = "tokamak-local"
	Provider = "local"
)

// Lockout policy: after MaxFailedAttempts consecutive wrong passwords the
// account refuses every attempt, right or wrong, for LockDuration. The refusal
// looks exactly like a wrong password so it reveals nothing.
const (
	MaxFailedAttempts = 10
	LockDuration      = 15 * time.Minute
)

// argon2id parameters: OWASP's minimum recommendation (19 MiB, 2 passes,
// 1 lane). Stored in each hash, so they can be raised later and old hashes
// still verify.
const (
	argonMemoryKiB = 19 * 1024
	argonTime      = 2
	argonThreads   = 1
	argonKeyLen    = 32
	argonSaltLen   = 16
)

// Bounds on parameters read back from a stored hash, so a corrupted or
// hostile row cannot make one verification allocate gigabytes.
const (
	maxMemoryKiB = 256 * 1024
	maxTime      = 10
	maxThreads   = 16
)

// ErrMalformedHash reports a stored value that is not an argon2id PHC string
// this package can verify.
var ErrMalformedHash = errors.New("malformed password hash")

// ErrAmbiguousEmail reports that more than one live person carries an
// address. Such an address identifies no one: it gets no password and signs
// no one in.
var ErrAmbiguousEmail = errors.New("more than one account uses this email address")

// Credential is one account's stored password state.
type Credential struct {
	UserID         int64
	Hash           string
	FailedAttempts int
	LockedUntil    *time.Time
	Disabled       bool
}

// Locked reports whether the account refuses attempts at now.
func (c Credential) Locked(now time.Time) bool {
	return c.LockedUntil != nil && now.Before(*c.LockedUntil)
}

// Hash returns the argon2id PHC string for password, with a fresh salt.
func Hash(password string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("password salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemoryKiB, argonThreads, argonKeyLen)
	return encode(argonMemoryKiB, argonTime, argonThreads, salt, key), nil
}

func encode(memory, iterations uint32, threads uint8, salt, key []byte) string {
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, memory, iterations, threads, b64.EncodeToString(salt), b64.EncodeToString(key))
}

// Verify reports whether password matches the stored PHC string. The
// comparison is constant-time; a malformed hash returns ErrMalformedHash.
func Verify(stored, password string) (bool, error) {
	parts := strings.Split(stored, "$")
	// "", "argon2id", "v=19", "m=..,t=..,p=..", salt, key
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false, ErrMalformedHash
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false, ErrMalformedHash
	}
	var memory, iterations uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &iterations, &threads); err != nil {
		return false, ErrMalformedHash
	}
	if memory == 0 || memory > maxMemoryKiB || iterations == 0 || iterations > maxTime || threads == 0 || threads > maxThreads {
		return false, ErrMalformedHash
	}
	b64 := base64.RawStdEncoding
	salt, err := b64.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return false, ErrMalformedHash
	}
	key, err := b64.DecodeString(parts[5])
	if err != nil || len(key) < 16 || len(key) > 64 {
		return false, ErrMalformedHash
	}
	got := argon2.IDKey([]byte(password), salt, iterations, memory, threads, uint32(len(key)))
	return subtle.ConstantTimeCompare(got, key) == 1, nil
}

// dummyHash is verified against when an address has no credential, so an
// unknown account costs the same time as a wrong password.
var dummyHash = func() string {
	h, err := Hash("tokamak-local-timing-equaliser")
	if err != nil {
		panic(err)
	}
	return h
}()

// BurnTime spends one verification's worth of work. Call it on the paths
// that would otherwise answer faster than a real check.
func BurnTime(password string) {
	_, _ = Verify(dummyHash, password)
}
