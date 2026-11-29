// Package sessionrouting owns core's routing-only session key.
//
// Every layer used to have its own idea of a session: Claude Code's body
// session and X-Claude-Code-Session-Id, Codex's session-id header and
// prompt_cache_key, the launcher's X-Tokamak-Launch-Id. Core now derives ONE
// raw session id per request (handlers/sessionroute owns the order) and
// hashes it here, with a server secret, into the keys the routing layers use:
//
//   - Endpoint: HMAC(secret, org ‖ session) picks the upstream replica
//     (rendezvous hashing with bounded load, infra/router), so a session
//     stays on the replica that holds its prefix cache and two organizations
//     that send the same id never share a placement;
//   - Affinity: HMAC(secret, org ‖ user ‖ model ‖ session) keys the Claude
//     Pool's credential affinity, shared across replicas;
//   - the repeat-prompt counter keys on the Endpoint key.
//
// Every field is length-prefixed, so no two field lists hash alike, and the
// secret never leaves core, so nothing outside it can recompute a key. Only
// the hashed key reaches logs and metrics; the raw id never does. Usage
// attribution does NOT use this key: it stays on usagemeta's
// client_session_id.
package sessionrouting

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"strconv"
	"strings"
	"sync/atomic"
)

// Key is a derived routing key. The zero Key means "no session": callers fall
// back to their session-less behaviour (round-robin, the per-user affinity).
type Key [sha256.Size]byte

// IsZero reports whether k is the no-session key.
func (k Key) IsZero() bool { return k == Key{} }

// Hex is the full key, hex-encoded (a Redis key, never a log line).
func (k Key) Hex() string { return hex.EncodeToString(k[:]) }

// Short is a 12-hex-digit prefix for logs: enough to correlate lines, never
// the raw session id.
func (k Key) Short() string { return hex.EncodeToString(k[:6]) }

// Keyer derives keys under one server secret.
type Keyer struct {
	secret []byte
}

// NewKeyer returns a Keyer over secret. The slice is copied.
func NewKeyer(secret []byte) *Keyer {
	return &Keyer{secret: append([]byte(nil), secret...)}
}

// secretLabel domain-separates the routing secret from every other use of
// the key it is derived from.
const secretLabel = "tokamak/session-routing/v1"

// SecretFrom derives the routing secret from MODEL_PROVIDER_SECRET, which
// every replica of a deployment already shares because it decrypts provider
// keys, so there is no second secret to distribute. Derived, never the
// provider secret itself, so a routing key can never be used to learn
// anything about it. Every replica must hold the same provider secret or they
// place one session differently; rotating it re-places every session once
// (a cold prefix cache and pool affinity, not an error).
func SecretFrom(modelProviderSecret string) []byte {
	mac := hmac.New(sha256.New, []byte(modelProviderSecret))
	mac.Write([]byte(secretLabel))
	return mac.Sum(nil)
}

func writeField(h hash.Hash, field string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(field)))
	h.Write(n[:])
	h.Write([]byte(field))
}

func (k *Keyer) derive(purpose string, fields ...string) Key {
	mac := hmac.New(sha256.New, k.secret)
	writeField(mac, purpose)
	for _, f := range fields {
		writeField(mac, f)
	}
	var out Key
	copy(out[:], mac.Sum(nil))
	return out
}

// Endpoint is HMAC(secret, org ‖ session): the upstream-replica placement
// key. Zero when session is empty.
func (k *Keyer) Endpoint(orgID int64, session string) Key {
	if k == nil || session == "" {
		return Key{}
	}
	return k.derive("endpoint/v1", strconv.FormatInt(orgID, 10), session)
}

// Affinity is HMAC(secret, org ‖ user ‖ model ‖ session): the Claude Pool's
// credential-affinity key. The model is lower-cased, as the pool's old key
// did. An empty session still yields a key, scoped to (org, user, model):
// the pool's old per-user behaviour, now organization-scoped.
func (k *Keyer) Affinity(orgID int64, userID uint, model, session string) Key {
	if k == nil {
		return Key{}
	}
	return k.derive("affinity/v1", strconv.FormatInt(orgID, 10), strconv.FormatUint(uint64(userID), 10),
		strings.ToLower(strings.TrimSpace(model)), session)
}

// Conversation is HMAC(secret, digest): the label usagemeta derives for a
// request that named no session, from a digest of its conversation's opening
// turn. Keyed so the stored label cannot be used to confirm a guessed prompt.
// Zero when digest is empty.
func (k *Keyer) Conversation(digest []byte) Key {
	if k == nil || len(digest) == 0 {
		return Key{}
	}
	return k.derive("conversation/v1", string(digest))
}

var defaultKeyer atomic.Pointer[Keyer]

func init() {
	// A process-random secret until boot configures the real one: keys are
	// still well-formed (tests, tools), they just do not agree across
	// processes. runtime.Run calls SetDefault before serving.
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	defaultKeyer.Store(NewKeyer(secret))
}

// SetDefault installs the process keyer. Called once at boot.
func SetDefault(k *Keyer) {
	if k != nil {
		defaultKeyer.Store(k)
	}
}

// Default is the process keyer.
func Default() *Keyer { return defaultKeyer.Load() }
