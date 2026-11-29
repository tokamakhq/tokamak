package delegation

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net/http"
	"sync"

	"github.com/gin-gonic/gin"

	pkgdelegation "tokamak/contract/authz/delegation"
)

// JWKS publishes the public keys downstream verifiers consume to
// validate delegated tokens. Plan §5.4: served at
// /.well-known/tokamak-authz-jwks.json. Two active kids during
// quarterly rotation with 24h overlap.
type JWKS struct {
	mu   sync.RWMutex
	keys map[string]ed25519.PublicKey
}

// NewJWKS constructs a JWKS with the given starter keys. Pass at least
// one entry so verifiers have something to resolve.
func NewJWKS(starter map[string]ed25519.PublicKey) *JWKS {
	out := &JWKS{keys: map[string]ed25519.PublicKey{}}
	for k, v := range starter {
		out.keys[k] = v
	}
	return out
}

// Add registers an additional key. Used during quarterly rotation to
// publish the next kid alongside the current one for 24h overlap.
func (j *JWKS) Add(kid string, key ed25519.PublicKey) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.keys[kid] = key
}

// Remove drops a key. Used to retire a kid after the overlap window
// closes.
func (j *JWKS) Remove(kid string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.keys, kid)
}

// PublicKey resolves a kid to its public key. Implements
// pkgdelegation.KeyResolver so the verifier can plug straight in for
// in-process flows (gateway minting + verifying for unit tests).
func (j *JWKS) PublicKey(kid string) (ed25519.PublicKey, error) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	if k, ok := j.keys[kid]; ok {
		return k, nil
	}
	return nil, errors.New("delegation.JWKS: unknown kid")
}

// Compile-time assertion that JWKS satisfies the verifier resolver.
var _ pkgdelegation.KeyResolver = (*JWKS)(nil)

// jwksDocument is the on-the-wire JWKS shape. RFC 7517 §5.
type jwksDocument struct {
	Keys []jwksKey `json:"keys"`
}

type jwksKey struct {
	Kid string `json:"kid"`
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Use string `json:"use"`
	Alg string `json:"alg"`
}

// Snapshot returns the JWKS document as it would be served over HTTP.
// Useful for tests; the HTTP handler wraps it with caching headers.
func (j *JWKS) Snapshot() jwksDocument {
	j.mu.RLock()
	defer j.mu.RUnlock()

	doc := jwksDocument{Keys: make([]jwksKey, 0, len(j.keys))}
	for kid, key := range j.keys {
		doc.Keys = append(doc.Keys, jwksKey{
			Kid: kid,
			Kty: "OKP",
			Crv: "Ed25519",
			X:   base64.RawURLEncoding.EncodeToString(key),
			Use: "sig",
			Alg: "EdDSA",
		})
	}
	return doc
}

// Handler serves the JWKS document at /.well-known/tokamak-authz-jwks.json.
// Cache-Control: 5 minutes; verifiers typically cache longer based on
// the kid lookup, but the public-facing endpoint stays cool.
func (j *JWKS) Handler() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "public, max-age=300")
		c.JSON(http.StatusOK, j.Snapshot())
	}
}
