// Package contract — TokenValidator + TokenClaims.
//
// Plan §6.1 / §5.7: core never imports internal/infrastructure/auth.
// SSE handlers and other core routes that need to validate a JWT
// (e.g. the notifications stream that uses ?token=<jwt> query auth
// because EventSource can't send Authorization headers) depend on
// this interface instead. infrastructure/auth supplies the
// implementation via wire DI.
//
// Keep the surface minimal — only fields a domain/core caller has a
// legitimate need to read. Anything richer (roles, scopes, raw
// attributes map) stays inside infrastructure/auth's
// PrincipalClaims; gateway middleware projects those onto
// contract.AuthorizedRequest before any core handler runs.
package contract

import "context"

// TokenClaims are the minimal claim fields a core-side caller can
// read out of a validated JWT. The full claims object (including
// JWT-issuer-specific extras like roles and feature flags) lives in
// infrastructure/auth.PrincipalClaims and stays gateway-side.
type TokenClaims struct {
	Subject string
	Issuer  string
}

// TokenValidator is the abstract contract every JWT validator
// satisfies. Implementations live in infrastructure/auth (composite,
// JWT-only, Keycloak-only, delegation). Core consumes the interface
// — never a concrete type.
type TokenValidator interface {
	Validate(ctx context.Context, rawToken string) (TokenClaims, error)
}
