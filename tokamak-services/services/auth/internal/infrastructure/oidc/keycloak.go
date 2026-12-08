// Package oidc owns RS256 token validation against an OIDC provider's JWKS
// endpoint. Today's only consumer is Keycloak, but the package is shaped so
// any RS256-based identity provider with a discoverable JWKS endpoint can
// be wired in by passing its issuer + JWKS URL.
//
// OAuth login in Tokamak is a token-passing flow: the browser redirects to
// Keycloak, Keycloak issues an RS256 JWT, the SPA forwards it on every API
// request in `Authorization: Bearer ...`. The "callback" lives entirely in
// apps/web/src/lib/oauth.ts. Auth's job is to validate the resulting
// token, ensure a `tokamak_auth.users` row exists for the subject, and let
// the rest of the identity machinery (RBAC, API keys, refresh tokens) treat
// the principal like any other authenticated user.
package oidc

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Claims captures the subset of OIDC claims Auth cares about for upsert /
// identity resolution. The full token payload is not retained.
type Claims struct {
	Subject           string
	Issuer            string
	PreferredUsername string
	Email             string
	EmailVerified     bool
	HostedDomain      string
	Nonce             string
	Name              string
	Picture           string
	Roles             []string
	Scopes            []string
	ExpiresAt         time.Time
	IssuedAt          time.Time
	NotBefore         time.Time
	TokenID           string
	AuthorizedParty   string
	// Audience is the aud claim as a list (a single string becomes one).
	Audience []string
	// IdentityProvider is the alias of the provider Keycloak brokered the
	// login through ("" for a realm password login). Keycloak emits it only
	// when the login client maps the identity_provider session note, which
	// organization SSO ensures (keycloakdir.EnsureIdentityProviderClaim).
	IdentityProvider string
}

// ErrNotConfigured is returned when callers ask the validator to handle a
// token but the validator was constructed in disabled state.
var ErrNotConfigured = errors.New("oidc validator: not configured")

// Config controls validator construction.
type Config struct {
	JWKSURL   string
	Issuer    string
	ClientID  string
	ClockSkew time.Duration
}

// Validator validates RS256 JWTs against an OIDC provider's JWKS keyset.
type Validator struct {
	cfg             Config
	alternateIssuer string
	mu              sync.RWMutex
	keys            map[string]*rsa.PublicKey
	fetched         time.Time

	httpClient *http.Client
}

// NewValidator constructs a validator and best-effort fetches the JWKS once
// at startup. Returns nil + nil when cfg is zero so callers can ask for a
// validator unconditionally and route by the result.
func NewValidator(cfg Config) (*Validator, error) {
	if strings.TrimSpace(cfg.JWKSURL) == "" && strings.TrimSpace(cfg.Issuer) == "" {
		return nil, nil
	}
	if strings.TrimSpace(cfg.JWKSURL) == "" {
		return nil, errors.New("oidc validator: JWKS URL is required")
	}
	if strings.TrimSpace(cfg.Issuer) == "" {
		return nil, errors.New("oidc validator: issuer is required")
	}
	if cfg.ClockSkew <= 0 {
		cfg.ClockSkew = 60 * time.Second
	}
	v := &Validator{
		cfg:        cfg,
		keys:       map[string]*rsa.PublicKey{},
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}
	_ = v.refreshKeys(context.Background())
	return v, nil
}

// Ready returns true if the validator has at least one usable key. Callers
// can use this for readiness probes; a not-ready validator will still try
// to lazily fetch on the next Validate call.
func (v *Validator) Ready() bool {
	if v == nil {
		return false
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	return len(v.keys) > 0
}

// Validate parses and validates a RS256 token, returning the trimmed Claims.
func (v *Validator) Validate(ctx context.Context, rawToken string) (Claims, error) {
	if v == nil {
		return Claims{}, ErrNotConfigured
	}
	parser := jwt.NewParser(jwt.WithValidMethods([]string{"RS256"}))
	token, err := parser.Parse(rawToken, func(t *jwt.Token) (any, error) {
		kid, ok := t.Header["kid"].(string)
		if !ok || kid == "" {
			return nil, errors.New("token missing kid header")
		}
		key := v.getKey(kid)
		if key == nil {
			if err := v.refreshKeys(ctx); err != nil {
				return nil, fmt.Errorf("refresh JWKS: %w", err)
			}
			key = v.getKey(kid)
			if key == nil {
				return nil, fmt.Errorf("unknown signing key: %s", kid)
			}
		}
		return key, nil
	})
	if err != nil {
		return Claims{}, fmt.Errorf("parse oidc token: %w", err)
	}
	if !token.Valid {
		return Claims{}, errors.New("invalid oidc token")
	}
	mapClaims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return Claims{}, errors.New("invalid oidc claims format")
	}
	iss := claimString(mapClaims["iss"])
	if iss != v.cfg.Issuer && (iss == "" || iss != v.alternateIssuer) {
		return Claims{}, fmt.Errorf("issuer mismatch: got %q, want %q", iss, v.cfg.Issuer)
	}
	sub := claimString(mapClaims["sub"])
	if sub == "" {
		return Claims{}, errors.New("sub claim missing")
	}
	expires := numericTime(mapClaims["exp"])
	issued := numericTime(mapClaims["iat"])
	notBefore := numericTime(mapClaims["nbf"])
	now := time.Now().UTC()
	if !expires.IsZero() && now.After(expires.Add(v.cfg.ClockSkew)) {
		return Claims{}, errors.New("oidc token expired")
	}
	if !notBefore.IsZero() && now.Add(v.cfg.ClockSkew).Before(notBefore) {
		return Claims{}, errors.New("oidc token not yet valid")
	}
	if v.cfg.ClientID != "" {
		azp := claimString(mapClaims["azp"])
		if !audienceContains(mapClaims["aud"], v.cfg.ClientID) && azp != v.cfg.ClientID {
			return Claims{}, fmt.Errorf("audience/azp mismatch: expected %q", v.cfg.ClientID)
		}
	}
	var roles []string
	if realmAccess, ok := mapClaims["realm_access"].(map[string]any); ok {
		roles = stringSlice(realmAccess["roles"])
	}
	var scopes []string
	if scopeStr, ok := mapClaims["scope"].(string); ok && scopeStr != "" {
		scopes = strings.Fields(scopeStr)
	}
	return Claims{
		Subject:           sub,
		Issuer:            iss,
		PreferredUsername: claimString(mapClaims["preferred_username"]),
		Email:             claimString(mapClaims["email"]),
		EmailVerified:     claimBool(mapClaims["email_verified"]),
		HostedDomain:      claimString(mapClaims["hd"]),
		Nonce:             claimString(mapClaims["nonce"]),
		Name:              claimString(mapClaims["name"]),
		Picture:           claimString(mapClaims["picture"]),
		Roles:             roles,
		Scopes:            scopes,
		ExpiresAt:         expires,
		IssuedAt:          issued,
		NotBefore:         notBefore,
		TokenID:           claimString(mapClaims["jti"]),
		AuthorizedParty:   claimString(mapClaims["azp"]),
		Audience:          audienceList(mapClaims["aud"]),
		IdentityProvider:  claimString(mapClaims["identity_provider"]),
	}, nil
}

func (v *Validator) getKey(kid string) *rsa.PublicKey {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.keys[kid]
}

// refreshKeys re-fetches JWKS. Calls are coalesced to one per minute.
func (v *Validator) refreshKeys(ctx context.Context) error {
	v.mu.RLock()
	if time.Since(v.fetched) < time.Minute {
		v.mu.RUnlock()
		return nil
	}
	v.mu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.JWKSURL, nil)
	if err != nil {
		return fmt.Errorf("build JWKS request: %w", err)
	}
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch JWKS: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("JWKS endpoint returned status %d", resp.StatusCode)
	}
	var doc struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			Use string `json:"use"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return fmt.Errorf("decode JWKS: %w", err)
	}
	keys := make(map[string]*rsa.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") {
			continue
		}
		pub, err := decodeRSAPublicKey(k.N, k.E)
		if err != nil {
			continue
		}
		keys[k.Kid] = pub
	}
	if len(keys) == 0 {
		return errors.New("no usable RSA signing keys in JWKS response")
	}
	v.mu.Lock()
	v.keys = keys
	v.fetched = time.Now()
	v.mu.Unlock()
	return nil
}

// PeekAlgorithm returns the `alg` field from a JWT header without verifying
// the signature. Used by callers to route between HS256/RS256 paths.
func PeekAlgorithm(rawToken string) (string, error) {
	parts := strings.SplitN(rawToken, ".", 3)
	if len(parts) < 2 {
		return "", errors.New("invalid JWT format")
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", fmt.Errorf("decode header: %w", err)
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(headerJSON, &hdr); err != nil {
		return "", fmt.Errorf("parse header: %w", err)
	}
	if strings.TrimSpace(hdr.Alg) == "" {
		return "", errors.New("JWT header missing alg")
	}
	return hdr.Alg, nil
}

func decodeRSAPublicKey(n, e string) (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(n)
	if err != nil {
		return nil, fmt.Errorf("decode modulus: %w", err)
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(e)
	if err != nil {
		return nil, fmt.Errorf("decode exponent: %w", err)
	}
	return &rsa.PublicKey{
		N: new(big.Int).SetBytes(nBytes),
		E: int(new(big.Int).SetBytes(eBytes).Int64()),
	}, nil
}

func claimString(value any) string {
	if s, ok := value.(string); ok {
		return s
	}
	return ""
}

func claimBool(value any) bool {
	b, ok := value.(bool)
	return ok && b
}

func numericTime(value any) time.Time {
	switch v := value.(type) {
	case float64:
		return time.Unix(int64(v), 0).UTC()
	case int64:
		return time.Unix(v, 0).UTC()
	case json.Number:
		if unixTime, err := v.Int64(); err == nil {
			return time.Unix(unixTime, 0).UTC()
		}
	}
	return time.Time{}
}

func stringSlice(value any) []string {
	switch raw := value.(type) {
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return raw
	}
	return nil
}

func audienceContains(value any, expected string) bool {
	switch aud := value.(type) {
	case string:
		return aud == expected
	case []any:
		for _, item := range aud {
			if s, ok := item.(string); ok && s == expected {
				return true
			}
		}
	case []string:
		for _, s := range aud {
			if s == expected {
				return true
			}
		}
	}
	return false
}

func audienceList(value any) []string {
	switch aud := value.(type) {
	case string:
		if aud != "" {
			return []string{aud}
		}
	case []any:
		out := make([]string, 0, len(aud))
		for _, item := range aud {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return aud
	}
	return nil
}
