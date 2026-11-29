package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// CompositeValidator validates JWT tokens by routing to the appropriate
// validator based on the token's signing algorithm.
// RS256 tokens are validated by KeycloakValidator (external IdP).
// HS256 tokens are validated by JWTValidator (self-signed).
// EdDSA tokens are validated by DelegationValidator (gateway-minted
// delegated tokens, plan §5.4) — required for /v1/responses → /v1/mcp
// tool dispatch and any other inbound delegated-token target on this
// binary.
type CompositeValidator struct {
	keycloak   *KeycloakValidator   // may be nil if Keycloak is disabled
	jwt        *JWTValidator        // may be nil if self-signed JWT is disabled
	delegation *DelegationValidator // may be nil if delegation isn't wired
}

// NewCompositeValidator creates a composite validator that routes tokens
// to the appropriate validator based on the signing algorithm.
//
// delegation may be nil — in that case EdDSA tokens are rejected. Pass
// a configured DelegationValidator to accept gateway-minted delegated
// tokens on inbound routes.
func NewCompositeValidator(keycloak *KeycloakValidator, jwt *JWTValidator, delegation *DelegationValidator) *CompositeValidator {
	return &CompositeValidator{
		keycloak:   keycloak,
		jwt:        jwt,
		delegation: delegation,
	}
}

// Validate parses the JWT header to determine the signing algorithm
// and delegates to the appropriate validator.
func (v *CompositeValidator) Validate(ctx context.Context, rawToken string) (*PrincipalClaims, error) {
	alg, err := peekAlgorithm(rawToken)
	if err != nil {
		return nil, fmt.Errorf("composite validator: %w", err)
	}

	switch alg {
	case "RS256":
		if v.keycloak == nil {
			return nil, fmt.Errorf("RS256 token received but Keycloak validator is not configured")
		}
		return v.keycloak.Validate(ctx, rawToken)

	case "HS256":
		if v.jwt == nil {
			return nil, fmt.Errorf("HS256 token received but JWT validator is not configured")
		}
		return v.jwt.Validate(ctx, rawToken)

	case "EdDSA":
		if v.delegation == nil {
			return nil, fmt.Errorf("EdDSA token received but DelegationValidator is not configured")
		}
		return v.delegation.Validate(ctx, rawToken)

	default:
		// Try Keycloak first (for other RSA algorithms), fall back to JWT
		if v.keycloak != nil {
			if claims, kcErr := v.keycloak.Validate(ctx, rawToken); kcErr == nil {
				return claims, nil
			}
		}
		if v.jwt != nil {
			return v.jwt.Validate(ctx, rawToken)
		}
		return nil, fmt.Errorf("unsupported signing algorithm: %s", alg)
	}
}

// Ready returns true if at least one validator is ready.
func (v *CompositeValidator) Ready() bool {
	if v.jwt != nil && v.jwt.Ready() {
		return true
	}
	if v.keycloak != nil && v.keycloak.Ready() {
		return true
	}
	if v.delegation != nil && v.delegation.Ready() {
		return true
	}
	return false
}

// peekAlgorithm extracts the "alg" field from the JWT header without
// verifying the token. This is safe because the actual validation
// is done by the delegated validator.
func peekAlgorithm(rawToken string) (string, error) {
	parts := strings.SplitN(rawToken, ".", 3)
	if len(parts) < 2 {
		return "", fmt.Errorf("invalid JWT format")
	}

	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", fmt.Errorf("decode JWT header: %w", err)
	}

	var header struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return "", fmt.Errorf("parse JWT header: %w", err)
	}

	if header.Alg == "" {
		return "", fmt.Errorf("JWT header missing alg field")
	}

	return header.Alg, nil
}
