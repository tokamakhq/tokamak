// Package auth contains the verifier-side authentication used by
// internal/core/middleware/accept_gateway_jwt.go. Plan §4.6 makes
// AcceptGatewayJWT the only auth code that runs on the core gin
// engine — depguard restricts services/pkg/authz/delegation imports
// inside internal/core/ to this package + accept_gateway_jwt.go.
//
// The JWKS client lives here because it needs to call HTTP (to fetch
// the gateway's published JWKS document). Keeping it in a separate
// file from the middleware keeps the unit-test surface narrow.
package auth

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

// JWKSClient resolves a JWS kid to an Ed25519 public key by fetching
// /.well-known/tokamak-authz-jwks.json from a remote gateway and
// caching the result for refreshInterval. Implements
// pkgdelegation.KeyResolver.
//
// The client is fail-closed: on fetch failure with no cached snapshot
// it returns ErrUnknownKey so the verifier rejects the token with 401.
// If a cached snapshot exists, the client keeps serving it past the
// refresh interval (best-effort) until the next successful fetch —
// briefly accepting tokens signed with a kid the gateway has not yet
// retired is preferred over a hard 401 storm during a transient JWKS
// outage.
type JWKSClient struct {
	url             string
	httpClient      *http.Client
	refreshInterval time.Duration

	mu       sync.RWMutex
	keys     map[string]ed25519.PublicKey
	lastSync time.Time
}

// jwksDocument matches the RFC 7517 JWKS shape served by
// internal/gateway/delegation/jwks.go.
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
// how long a cached snapshot stays "fresh" before the next inbound
// lookup triggers a background refresh; pass 0 to use the default
// (5 minutes). httpClient is optional; nil uses a sensible default.
//
// Plan §4.6: the URL is sourced from TOKAMAK_DELEGATION_JWKS_URL.
func NewJWKSClient(jwksURL string, refreshInterval time.Duration, httpClient *http.Client) (*JWKSClient, error) {
	if jwksURL == "" {
		return nil, errors.New("auth.NewJWKSClient: jwksURL required")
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

// PublicKey resolves a kid. Triggers a refresh if the cache is empty
// or older than refreshInterval. Returns ErrUnknownKey on miss.
func (c *JWKSClient) PublicKey(kid string) (ed25519.PublicKey, error) {
	c.mu.RLock()
	if k, ok := c.keys[kid]; ok && time.Since(c.lastSync) < c.refreshInterval {
		c.mu.RUnlock()
		return k, nil
	}
	c.mu.RUnlock()

	// Either cache miss or stale — try to refresh. On error keep
	// whatever we already had cached.
	_ = c.Refresh(context.Background())

	c.mu.RLock()
	defer c.mu.RUnlock()
	if k, ok := c.keys[kid]; ok {
		return k, nil
	}
	return nil, pkgdelegation.ErrUnknownKey
}

// Refresh fetches and parses the JWKS, replacing the in-memory cache
// on success. Exported so cmd/core's startup can do an eager fetch
// before serving requests (so the very first inbound is not penalised
// by the network round-trip).
func (c *JWKSClient) Refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("auth.JWKSClient: fetch %s: status %d", c.url, resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var doc jwksDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return fmt.Errorf("auth.JWKSClient: parse: %w", err)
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
		return errors.New("auth.JWKSClient: parsed JWKS contained no Ed25519 keys")
	}
	c.mu.Lock()
	c.keys = next
	c.lastSync = time.Now()
	c.mu.Unlock()
	return nil
}

// LastRefreshAge returns the wall-clock age of the most recent
// successful JWKS fetch. Used by the metrics exporter to surface
// tokamak_gateway_jwks_last_refresh_seconds_ago (plan §7 / Phase 4.2).
// Returns -1 if no refresh has happened yet.
func (c *JWKSClient) LastRefreshAge() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.lastSync.IsZero() {
		return -1
	}
	return time.Since(c.lastSync)
}

// staticResolver is used by tests to inject a fixed key set without
// running an HTTP server.
type staticResolver struct {
	keys map[string]ed25519.PublicKey
}

// NewStaticKeyResolver returns a KeyResolver backed by an in-memory
// map. Useful for unit tests; production wires JWKSClient.
func NewStaticKeyResolver(keys map[string]ed25519.PublicKey) pkgdelegation.KeyResolver {
	cp := map[string]ed25519.PublicKey{}
	for k, v := range keys {
		cp[k] = v
	}
	return &staticResolver{keys: cp}
}

func (s *staticResolver) PublicKey(kid string) (ed25519.PublicKey, error) {
	if k, ok := s.keys[kid]; ok {
		return k, nil
	}
	return nil, pkgdelegation.ErrUnknownKey
}

// Compile-time conformance check.
var _ pkgdelegation.KeyResolver = (*JWKSClient)(nil)
