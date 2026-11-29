// Package serviceauth provides reusable gateway-JWT inbound auth for
// downstream peer services. Core has its
// own copy under internal/handlers/middleware because depguard blocks
// cross-service internal imports; this shared package serves the
// new peer services that have no such fence.
//
// Plan §5.4: every peer service that accepts gateway-minted delegation
// JWTs MUST refresh its JWKS at least every 5 minutes, MUST consult a
// revocation checker (fail-closed if unavailable), and MUST verify the
// audience pinned at boot.
package serviceauth

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	pkgdelegation "tokamak/contract/authz/delegation"
)

// JWKSClient resolves a JWS `kid` header to an Ed25519 public key by
// fetching /.well-known/tokamak-authz-jwks.json from the gateway and
// caching the result. Mirrors core's JWKSClient (services/core/internal/
// handlers/auth/jwks_client.go) so the verify semantics stay identical
// across services.
type JWKSClient struct {
	url             string
	httpClient      *http.Client
	refreshInterval time.Duration

	mu       sync.RWMutex
	keys     map[string]ed25519.PublicKey
	lastSync time.Time

	// refreshMu serializes Refresh calls so concurrent cache misses
	// coalesce into a single HTTP fetch instead of stampeding the
	// JWKS endpoint. Cheap alternative to x/sync/singleflight — we
	// don't need the per-key keying, every refresh fetches the whole
	// document.
	refreshMu sync.Mutex
	lastErr   error // last refresh error, surfaced to PublicKey on miss
}

// maxJWKSBodyBytes caps the size of a fetched JWKS document to defend
// against a misbehaving / hostile gateway returning a massive response.
// A real JWKS doc is well under 4 KB; 1 MiB is generous.
const maxJWKSBodyBytes = 1 << 20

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

// NewJWKSClient builds a fetcher against jwksURL. refreshInterval is
// how long a cached snapshot stays fresh before the next lookup
// triggers a refresh; pass 0 for the 5-minute default.
func NewJWKSClient(jwksURL string, refreshInterval time.Duration, httpClient *http.Client) (*JWKSClient, error) {
	if jwksURL == "" {
		return nil, errors.New("serviceauth.NewJWKSClient: jwksURL required")
	}
	if refreshInterval <= 0 {
		refreshInterval = 5 * time.Minute
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Second}
	}
	return &JWKSClient{
		url:             jwksURL,
		httpClient:      httpClient,
		refreshInterval: refreshInterval,
		keys:            map[string]ed25519.PublicKey{},
	}, nil
}

// PublicKey resolves a kid. Triggers a refresh on cache miss or staleness.
// When the cache still misses after a refresh attempt and that refresh
// itself failed, the underlying error is returned wrapped — callers and
// log lines can then see "network error", "HTTP 500", "parse failure",
// etc. instead of the generic ErrUnknownKey that previously masked them.
func (c *JWKSClient) PublicKey(kid string) (ed25519.PublicKey, error) {
	c.mu.RLock()
	if k, ok := c.keys[kid]; ok && time.Since(c.lastSync) < c.refreshInterval {
		c.mu.RUnlock()
		return k, nil
	}
	c.mu.RUnlock()

	refreshErr := c.Refresh(context.Background())

	c.mu.RLock()
	defer c.mu.RUnlock()
	if k, ok := c.keys[kid]; ok {
		return k, nil
	}
	if refreshErr != nil {
		return nil, fmt.Errorf("%w: refresh failed: %w", pkgdelegation.ErrUnknownKey, refreshErr)
	}
	return nil, pkgdelegation.ErrUnknownKey
}

// Refresh fetches and replaces the cached JWKS. Concurrent callers
// coalesce — the second caller waits for the first to finish and reads
// the resulting cache directly (no second HTTP round-trip). Body size
// is capped at maxJWKSBodyBytes to defend against a misbehaving server.
func (c *JWKSClient) Refresh(ctx context.Context) error {
	// Coalesce concurrent refreshes — if another goroutine is already
	// fetching, wait, then check whether its result satisfies us.
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	// If a concurrent refresh just succeeded inside the time window, skip.
	c.mu.RLock()
	fresh := time.Since(c.lastSync) < c.refreshInterval && len(c.keys) > 0
	cachedErr := c.lastErr
	c.mu.RUnlock()
	if fresh {
		return cachedErr
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		c.recordRefreshErr(err)
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.recordRefreshErr(err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		statusErr := fmt.Errorf("serviceauth.JWKSClient: fetch %s: status %d", c.url, resp.StatusCode)
		c.recordRefreshErr(statusErr)
		return statusErr
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBodyBytes+1))
	if err != nil {
		c.recordRefreshErr(err)
		return err
	}
	if int64(len(body)) > maxJWKSBodyBytes {
		oversizeErr := fmt.Errorf("serviceauth.JWKSClient: response body exceeds %d bytes", maxJWKSBodyBytes)
		c.recordRefreshErr(oversizeErr)
		return oversizeErr
	}
	var doc jwksDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		parseErr := fmt.Errorf("serviceauth.JWKSClient: parse: %w", err)
		c.recordRefreshErr(parseErr)
		return parseErr
	}
	next := map[string]ed25519.PublicKey{}
	for _, k := range doc.Keys {
		if k.Kty != "OKP" || k.Crv != "Ed25519" || k.Alg != "EdDSA" {
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			continue
		}
		next[k.Kid] = ed25519.PublicKey(raw)
	}
	if len(next) == 0 {
		emptyErr := errors.New("serviceauth.JWKSClient: parsed JWKS contained no Ed25519 keys")
		c.recordRefreshErr(emptyErr)
		return emptyErr
	}
	c.mu.Lock()
	c.keys = next
	c.lastSync = time.Now()
	c.lastErr = nil
	c.mu.Unlock()
	return nil
}

func (c *JWKSClient) recordRefreshErr(err error) {
	c.mu.Lock()
	c.lastErr = err
	c.mu.Unlock()
}

// LastRefreshAge reports the wall-clock age of the most recent refresh.
// -1 if no refresh has succeeded yet.
func (c *JWKSClient) LastRefreshAge() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.lastSync.IsZero() {
		return -1
	}
	return time.Since(c.lastSync)
}

// Compile-time conformance.
var _ pkgdelegation.KeyResolver = (*JWKSClient)(nil)
