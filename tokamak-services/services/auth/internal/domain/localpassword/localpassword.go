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
	"sync"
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

	minSaltLen = 8
	maxSaltLen = 64
	minKeyLen  = 16
	maxKeyLen  = 64
	// maxEncodedHash bounds the whole PHC string before it is parsed.
	maxEncodedHash = 512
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

// PHC is a parsed argon2id PHC string.
type PHC struct {
	Memory     uint32 // KiB
	Iterations uint32
	Threads    uint8
	Salt       []byte
	Key        []byte
}

// ParseHash parses and validates an argon2id PHC string exactly as Verify
// reads it: the version, bounded parameters, salt and key lengths, and the
// canonical encoding (the string must re-encode to itself, so no trailing or
// non-canonical text is accepted). Anything else is ErrMalformedHash. Call it
// before storing a hash: a string that only starts with "$argon2id$" would be
// stored and then refuse every sign-in.
func ParseHash(stored string) (PHC, error) {
	// Bound the work before splitting or decoding anything: a canonical hash
	// with the largest salt and key below is well under this.
	if len(stored) > maxEncodedHash {
		return PHC{}, ErrMalformedHash
	}
	parts := strings.Split(stored, "$")
	// "", "argon2id", "v=19", "m=..,t=..,p=..", salt, key
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return PHC{}, ErrMalformedHash
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return PHC{}, ErrMalformedHash
	}
	var h PHC
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &h.Memory, &h.Iterations, &h.Threads); err != nil {
		return PHC{}, ErrMalformedHash
	}
	if h.Memory == 0 || h.Memory > maxMemoryKiB || h.Iterations == 0 || h.Iterations > maxTime || h.Threads == 0 || h.Threads > maxThreads {
		return PHC{}, ErrMalformedHash
	}
	b64 := base64.RawStdEncoding
	var err error
	if len(parts[4]) > b64.EncodedLen(maxSaltLen) || len(parts[5]) > b64.EncodedLen(maxKeyLen) {
		return PHC{}, ErrMalformedHash
	}
	if h.Salt, err = b64.DecodeString(parts[4]); err != nil || len(h.Salt) < minSaltLen || len(h.Salt) > maxSaltLen {
		return PHC{}, ErrMalformedHash
	}
	if h.Key, err = b64.DecodeString(parts[5]); err != nil || len(h.Key) < minKeyLen || len(h.Key) > maxKeyLen {
		return PHC{}, ErrMalformedHash
	}
	if encode(h.Memory, h.Iterations, h.Threads, h.Salt, h.Key) != stored {
		return PHC{}, ErrMalformedHash
	}
	return h, nil
}

// Verify reports whether password matches the stored PHC string. The
// comparison is constant-time; a malformed hash returns ErrMalformedHash.
func Verify(stored, password string) (bool, error) {
	h, err := ParseHash(stored)
	if err != nil {
		return false, err
	}
	got := argon2.IDKey([]byte(password), h.Salt, h.Iterations, h.Memory, h.Threads, uint32(len(h.Key))) //nolint:gosec // G115: ParseHash bounds the key to 16..64 bytes
	return subtle.ConstantTimeCompare(got, h.Key) == 1, nil
}

// dummyHash is verified against when an address has no credential, so an
// unknown account costs the same time as a wrong password. It is computed on
// first use, not at package initialisation, so a process that imports this
// package but never verifies a local password does no argon2 work for it.
var (
	dummyOnce sync.Once
	dummyHash string
)

func dummy() string {
	dummyOnce.Do(func() {
		h, err := Hash("tokamak-local-timing-equaliser")
		if err != nil {
			panic(err)
		}
		dummyHash = h
	})
	return dummyHash
}

// BurnTime spends one verification's worth of work. Call it on the paths
// that would otherwise answer faster than a real check.
func BurnTime(password string) {
	_, _ = Verify(dummy(), password)
}
