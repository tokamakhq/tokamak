package delegation

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
)

type KeyMaterial struct {
	KID        string
	PrivateKey ed25519.PrivateKey
	PublicKey  ed25519.PublicKey
	// Ephemeral reports that this key was generated at boot because no key
	// was supplied. Callers surface it as a metric and, in production,
	// refuse to start on it.
	Ephemeral bool
}

// Options controls key loading.
type Options struct {
	// RequirePersistent turns the "generated an ephemeral key" warning into
	// a hard boot failure.
	//
	// The warning alone is not enough once the gateway runs more than one
	// replica. Verifiers resolve a kid by fetching the gateway's published
	// JWKS over HTTP and caching it; with per-process ephemeral keys, every
	// replica publishes a different kid and whether a token verifies depends
	// on which replica answered the fetch. That is not a degraded mode, it
	// is intermittent total failure, and it is invisible in a single-replica
	// staging environment — exactly the shape of defect that should stop a
	// boot rather than log a line.
	RequirePersistent bool
}

// LoadKeyMaterialFromEnv loads the primary signing key.
//
// The os.Getenv calls take STRING LITERALS here rather than variables passed
// down into loadKeyMaterial, and that is load-bearing rather than style:
// scripts/configuration/catalog.py builds the service configuration contract
// by scanning this source for `Getenv("NAME")`, and a name reaching the call
// through a parameter is invisible to it. A key that falls out of the catalog
// is then rejected by the Compose contract check as a "misplaced key" — and,
// worse, silently stops being part of the documented deployment surface.
func LoadKeyMaterialFromEnv() (KeyMaterial, error) {
	return loadKeyMaterial(
		os.Getenv("AUTHZ_DELEGATION_PRIVATE_KEY"),
		os.Getenv("AUTHZ_DELEGATION_KEY_ID"),
		"AUTHZ_DELEGATION_PRIVATE_KEY", "primary", Options{})
}

// loadKeyMaterial builds key material from values the CALLER has already read
// from the environment. keyVar is carried only so diagnostics can name the
// variable an operator has to set.
func loadKeyMaterial(rawKeyValue, rawKIDValue, keyVar, defaultKID string, opts Options) (KeyMaterial, error) {
	rawKey := strings.TrimSpace(rawKeyValue)
	rawKID := strings.TrimSpace(rawKIDValue)
	if rawKey == "" {
		if opts.RequirePersistent {
			return KeyMaterial{}, fmt.Errorf(
				"%s is required (GATEWAY_REQUIRE_PERSISTENT_KEY is set): an ephemeral key "+
					"publishes a different kid from every replica, so verification depends on "+
					"which replica answered the JWKS fetch", keyVar)
		}
		log.Warn().Str("var", keyVar).Msg("[delegation] signing key not set; generating ephemeral gateway key (single-replica only)")
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return KeyMaterial{}, err
		}
		kid := rawKID
		if kid == "" {
			kid = "ephemeral-" + uuid.NewString()
		}
		return KeyMaterial{KID: kid, PrivateKey: priv, PublicKey: pub, Ephemeral: true}, nil
	}

	privBytes, err := base64.StdEncoding.DecodeString(rawKey)
	if err != nil {
		return KeyMaterial{}, errors.New(keyVar + ": not valid base64")
	}
	if len(privBytes) != ed25519.PrivateKeySize {
		return KeyMaterial{}, errors.New(keyVar + ": must decode to 64 bytes")
	}
	priv := ed25519.PrivateKey(privBytes)
	pub := priv.Public().(ed25519.PublicKey)
	kid := rawKID
	if kid == "" {
		kid = defaultKID
	}
	return KeyMaterial{KID: kid, PrivateKey: priv, PublicKey: pub}, nil
}

// loadNextKeyMaterial loads the OPTIONAL rotation key.
//
// Rotation needs two kids published at once, and the JWKS type has carried
// Add/Remove for that since it was written — with nothing ever calling
// them, so the documented "two active kids during quarterly rotation with
// 24h overlap" was a comment describing a mechanism that did not exist.
//
// The sequence this enables, and why it needs two deploys:
//
//  1. Set NEXT_* to the incoming key. Both kids are published; the primary
//     still signs. Wait for every verifier's JWKS cache to refresh (core
//     caches for 5 minutes and keeps serving a stale snapshot, so the
//     overlap only has to exceed the refresh interval, not the token TTL).
//  2. Promote: the old NEXT becomes the primary, and the retiring key
//     becomes NEXT for the remainder of the overlap so tokens already in
//     flight still verify.
//  3. Clear NEXT_*.
//
// Signing never uses the next key. A verifier that has not yet seen a kid
// rejects tokens signed with it, so publishing must always lead signing.
func loadNextKeyMaterial() (KeyMaterial, bool, error) {
	rawKey := os.Getenv("AUTHZ_DELEGATION_NEXT_PRIVATE_KEY")
	rawKID := os.Getenv("AUTHZ_DELEGATION_NEXT_KEY_ID")
	if strings.TrimSpace(rawKey) == "" {
		// A kid with no key is a half-applied rotation — a typo, or step 1
		// done and the key forgotten. Booting quietly with only the primary
		// published is the worst outcome available: it looks like a
		// successful rotation start, so step 2 promotes a key no verifier
		// ever learned, and every token minted afterwards fails to verify.
		if strings.TrimSpace(rawKID) != "" {
			return KeyMaterial{}, false, errors.New(
				"AUTHZ_DELEGATION_NEXT_KEY_ID is set without AUTHZ_DELEGATION_NEXT_PRIVATE_KEY: " +
					"a rotation must publish the incoming key before it is promoted")
		}
		return KeyMaterial{}, false, nil
	}
	// RequirePersistent regardless of the primary's setting: a rotation key is
	// operator-supplied by definition, so an unreadable one is a configuration
	// error, never a reason to generate a second key nobody published.
	km, err := loadKeyMaterial(rawKey, rawKID, "AUTHZ_DELEGATION_NEXT_PRIVATE_KEY", "next", Options{RequirePersistent: true})
	if err != nil {
		return KeyMaterial{}, false, err
	}
	return km, true, nil
}

// NewMinterAndJWKSFromEnv builds the minter and JWKS with default options.
func NewMinterAndJWKSFromEnv() (*Minter, *JWKS, error) {
	minter, jwks, _, err := NewMinterAndJWKSWithOptions(Options{})
	return minter, jwks, err
}

// NewMinterAndJWKSWithOptions builds the minter and the published key set,
// returning the primary key material so the caller can report on it.
func NewMinterAndJWKSWithOptions(opts Options) (*Minter, *JWKS, KeyMaterial, error) {
	keys, err := loadKeyMaterial(
		os.Getenv("AUTHZ_DELEGATION_PRIVATE_KEY"),
		os.Getenv("AUTHZ_DELEGATION_KEY_ID"),
		"AUTHZ_DELEGATION_PRIVATE_KEY", "primary", opts)
	if err != nil {
		return nil, nil, KeyMaterial{}, err
	}
	minter, err := NewMinter(keys.KID, keys.PrivateKey)
	if err != nil {
		return nil, nil, KeyMaterial{}, err
	}
	jwks := NewJWKS(map[string]ed25519.PublicKey{keys.KID: keys.PublicKey})

	next, ok, err := loadNextKeyMaterial()
	if err != nil {
		return nil, nil, KeyMaterial{}, err
	}
	if ok {
		if next.KID == keys.KID {
			return nil, nil, KeyMaterial{}, errors.New("AUTHZ_DELEGATION_NEXT_KEY_ID must differ from AUTHZ_DELEGATION_KEY_ID")
		}
		jwks.Add(next.KID, next.PublicKey)
		log.Info().Str("primary_kid", keys.KID).Str("next_kid", next.KID).
			Msg("[delegation] rotation key published alongside the primary; signing still uses the primary")
	}
	return minter, jwks, keys, nil
}
