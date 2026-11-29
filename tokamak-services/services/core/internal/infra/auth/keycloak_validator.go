package auth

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

// KeycloakValidator validates Keycloak-issued RS256 JWT tokens using JWKS public keys.
type KeycloakValidator struct {
	jwksURL   string
	issuer    string
	clientID  string
	clockSkew time.Duration

	mu        sync.RWMutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time

	httpClient *http.Client
}

// jwksResponse represents the JSON Web Key Set response from Keycloak.
type jwksResponse struct {
	Keys []jwksKey `json:"keys"`
}

// jwksKey represents a single JSON Web Key.
type jwksKey struct {
	Kid string `json:"kid"`
	Kty string `json:"kty"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// NewKeycloakValidator creates a validator that fetches JWKS keys from the given URL.
func NewKeycloakValidator(jwksURL, issuer, clientID string, clockSkew time.Duration) (*KeycloakValidator, error) {
	if jwksURL == "" {
		return nil, errors.New("keycloak JWKS URL is required")
	}
	if issuer == "" {
		return nil, errors.New("keycloak issuer is required")
	}

	v := &KeycloakValidator{
		jwksURL:   jwksURL,
		issuer:    issuer,
		clientID:  clientID,
		clockSkew: clockSkew,
		keys:      make(map[string]*rsa.PublicKey),
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
	}

	// Fetch keys on startup (best-effort, will retry on first validation)
	_ = v.refreshKeys(context.Background())
	return v, nil
}

// Validate parses and validates a Keycloak JWT token, returning principal claims.
func (v *KeycloakValidator) Validate(ctx context.Context, rawToken string) (*PrincipalClaims, error) {
	parser := jwt.NewParser(jwt.WithValidMethods([]string{"RS256"}))

	token, err := parser.Parse(rawToken, func(token *jwt.Token) (interface{}, error) {
		kid, ok := token.Header["kid"].(string)
		if !ok || kid == "" {
			return nil, errors.New("token missing kid header")
		}

		key := v.getKey(kid)
		if key == nil {
			// Key not found — try refreshing JWKS (key rotation)
			if refreshErr := v.refreshKeys(ctx); refreshErr != nil {
				return nil, fmt.Errorf("failed to refresh JWKS: %w", refreshErr)
			}
			key = v.getKey(kid)
			if key == nil {
				return nil, fmt.Errorf("unknown signing key: %s", kid)
			}
		}
		return key, nil
	})
	if err != nil {
		return nil, fmt.Errorf("parse keycloak token: %w", err)
	}

	if !token.Valid {
		return nil, errors.New("invalid keycloak token")
	}

	mapClaims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, errors.New("invalid claims format")
	}

	// Validate issuer
	iss := claimString(mapClaims["iss"])
	if iss != v.issuer {
		return nil, fmt.Errorf("issuer mismatch: got %s, want %s", iss, v.issuer)
	}

	// Validate subject
	sub := claimString(mapClaims["sub"])
	if sub == "" {
		return nil, errors.New("sub claim missing")
	}

	// Validate expiry with clock skew
	expires := jwtNumericTime(mapClaims["exp"])
	issued := jwtNumericTime(mapClaims["iat"])
	notBefore := jwtNumericTime(mapClaims["nbf"])

	now := time.Now().UTC()
	if !expires.IsZero() && now.After(expires.Add(v.clockSkew)) {
		return nil, errors.New("keycloak token expired")
	}
	if !notBefore.IsZero() && now.Add(v.clockSkew).Before(notBefore) {
		return nil, errors.New("keycloak token not yet valid")
	}

	// Validate audience if clientID is configured
	if v.clientID != "" {
		if !v.hasAudience(mapClaims) {
			// Keycloak tokens may use azp (authorized_party) instead of aud
			azp := claimString(mapClaims["azp"])
			if azp != v.clientID {
				return nil, fmt.Errorf("audience/azp mismatch: expected %s", v.clientID)
			}
		}
	}

	// Extract standard OIDC claims
	preferredUsername := claimString(mapClaims["preferred_username"])
	email := claimString(mapClaims["email"])
	name := claimString(mapClaims["name"])
	picture := claimString(mapClaims["picture"])
	tokenID := claimString(mapClaims["jti"])
	azp := claimString(mapClaims["azp"])

	// Extract roles from realm_access.roles (Keycloak standard)
	var roles []string
	if realmAccess, ok := mapClaims["realm_access"].(map[string]interface{}); ok {
		roles = extractStringSlice(realmAccess["roles"])
	}

	// Extract scopes
	var scopes []string
	if scopeStr, ok := mapClaims["scope"].(string); ok && scopeStr != "" {
		scopes = strings.Split(scopeStr, " ")
	}

	return &PrincipalClaims{
		Subject:           sub,
		Issuer:            iss,
		PreferredUsername: preferredUsername,
		Email:             email,
		Name:              name,
		Picture:           picture,
		Roles:             roles,
		Scopes:            scopes,
		Attributes:        tokamakAttributesFromClaims(mapClaims),
		ExpiresAt:         expires,
		IssuedAt:          issued,
		NotBefore:         notBefore,
		TokenID:           tokenID,
		AuthorizedParty:   azp,
	}, nil
}

// Ready returns true if JWKS keys have been fetched successfully.
func (v *KeycloakValidator) Ready() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return len(v.keys) > 0
}

// hasAudience checks if the token audience includes the configured clientID.
func (v *KeycloakValidator) hasAudience(claims jwt.MapClaims) bool {
	switch aud := claims["aud"].(type) {
	case string:
		return aud == v.clientID
	case []interface{}:
		for _, a := range aud {
			if s, ok := a.(string); ok && s == v.clientID {
				return true
			}
		}
	}
	return false
}

// getKey returns the RSA public key for the given key ID.
func (v *KeycloakValidator) getKey(kid string) *rsa.PublicKey {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.keys[kid]
}

// refreshKeys fetches the JWKS endpoint and updates the cached keys.
// Keys are refreshed at most once per minute to avoid excessive fetching.
func (v *KeycloakValidator) refreshKeys(ctx context.Context) error {
	v.mu.RLock()
	if time.Since(v.fetchedAt) < time.Minute {
		v.mu.RUnlock()
		return nil
	}
	v.mu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.jwksURL, nil)
	if err != nil {
		return fmt.Errorf("create JWKS request: %w", err)
	}

	resp, err := v.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch JWKS: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("JWKS endpoint returned status %d", resp.StatusCode)
	}

	var jwks jwksResponse
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		return fmt.Errorf("decode JWKS response: %w", err)
	}

	keys := make(map[string]*rsa.PublicKey, len(jwks.Keys))
	for _, k := range jwks.Keys {
		if k.Kty != "RSA" || k.Use != "sig" {
			continue
		}

		pubKey, err := parseRSAPublicKey(k.N, k.E)
		if err != nil {
			continue
		}
		keys[k.Kid] = pubKey
	}

	if len(keys) == 0 {
		return errors.New("no valid RSA signing keys found in JWKS")
	}

	v.mu.Lock()
	v.keys = keys
	v.fetchedAt = time.Now()
	v.mu.Unlock()

	return nil
}

// parseRSAPublicKey constructs an RSA public key from base64url-encoded N and E values.
func parseRSAPublicKey(nStr, eStr string) (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(nStr)
	if err != nil {
		return nil, fmt.Errorf("decode modulus: %w", err)
	}

	eBytes, err := base64.RawURLEncoding.DecodeString(eStr)
	if err != nil {
		return nil, fmt.Errorf("decode exponent: %w", err)
	}

	n := new(big.Int).SetBytes(nBytes)
	e := new(big.Int).SetBytes(eBytes)

	return &rsa.PublicKey{
		N: n,
		E: int(e.Int64()),
	}, nil
}
