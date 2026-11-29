package auth

import (
	"context"
	"errors"
	"fmt"

	"tokamak/contract/authz/delegation"
)

// DelegationValidator verifies gateway-minted delegated tokens (Ed25519 JWS,
// alg=EdDSA) for inbound calls that target this binary. Plan §5.4: the
// minter side runs at internal/gateway/delegation/; this is the matching
// verifier in the auth chain so /v1/mcp (and any other route a delegated
// token targets) can authenticate the caller.
//
// Without this validator, /v1/responses → /v1/mcp tool dispatch fails:
// the responsehandler mints a delegated token, but CompositeValidator
// only knew RS256 (Keycloak) and HS256 (self-signed JWT), so the EdDSA
// token returned 401.
//
// Per-route audience scoping is intentionally NOT implemented here. The
// validator accepts any audience on the AcceptedAudiences list. The
// minter's audience+purpose allowlist (forwarder.go) and the verifier's
// allowed-purposes check still bound what each token can do.
type DelegationValidator struct {
	keys            delegation.KeyResolver
	revocation      delegation.RevocationChecker
	audiences       []string
	allowedPurposes []string
}

// NewDelegationValidator constructs a verifier wired with the gateway's
// in-process JWKS and revocation checker. When the binary splits, the
// resolver becomes an HTTP fetcher against the gateway's published
// /.well-known/tokamak-authz-jwks.json — the rest stays the same.
func NewDelegationValidator(
	keys delegation.KeyResolver,
	revocation delegation.RevocationChecker,
	audiences []string,
	allowedPurposes []string,
) *DelegationValidator {
	return &DelegationValidator{
		keys:            keys,
		revocation:      revocation,
		audiences:       audiences,
		allowedPurposes: allowedPurposes,
	}
}

// Validate verifies a delegated token and returns the same PrincipalClaims
// shape Keycloak/JWT validators produce, so downstream auth wiring needs
// no special-case for delegation. The principal is bound to the original
// caller the gateway authenticated (sub/email/org) — handlers see the user,
// not the gateway.
//
// Tries every accepted audience until one succeeds; rejects with the
// first audience-mismatch error if none match. This keeps the call site
// simple while preserving fail-closed behavior.
func (v *DelegationValidator) Validate(_ context.Context, rawToken string) (*PrincipalClaims, error) {
	if v == nil || v.keys == nil {
		return nil, errors.New("delegation validator: not configured")
	}
	if len(v.audiences) == 0 {
		return nil, errors.New("delegation validator: no audiences configured")
	}

	var lastErr error
	for _, aud := range v.audiences {
		claims, err := delegation.Verify(rawToken, delegation.VerifyOptions{
			AcceptedAudience: aud,
			AllowedPurposes:  v.allowedPurposes,
			PublicKeys:       v.keys,
			Revocation:       v.revocation,
		})
		if err == nil {
			return delegationToPrincipalClaims(claims), nil
		}
		lastErr = err
		// Audience mismatch: try the next audience. Anything else is a
		// hard reject (signature, ttl, revocation) — return immediately.
		if !errors.Is(err, delegation.ErrAudienceMismatch) {
			return nil, fmt.Errorf("delegation validate: %w", err)
		}
	}
	return nil, fmt.Errorf("delegation validate: %w", lastErr)
}

// Ready reports whether the validator can verify tokens. False when the
// key resolver isn't wired (unit tests / dev runs without the gateway
// delegation provider set).
func (v *DelegationValidator) Ready() bool {
	return v != nil && v.keys != nil && v.revocation != nil && len(v.audiences) > 0
}

// delegationToPrincipalClaims projects a verified delegation.Claims into
// the auth-package shape so downstream consumers don't need to know the
// token came from the gateway minter.
func delegationToPrincipalClaims(c *delegation.Claims) *PrincipalClaims {
	attrs := map[string]any{}
	if orgID := c.PrincipalOrganizationID(); orgID != 0 {
		attrs["organization_id"] = orgID
		attrs["tokamak.principal.organization_id"] = orgID
	}
	if c.TokamakScopeKind != "" {
		attrs["tokamak.scope.kind"] = c.TokamakScopeKind
	}
	if c.TokamakScopeID != 0 {
		attrs["tokamak.scope.id"] = c.TokamakScopeID
	}
	if c.TokamakScopeOrganizationID != 0 {
		attrs["tokamak.scope.organization_id"] = c.TokamakScopeOrganizationID
	}
	if c.TokamakScopeParentTeamID != 0 {
		attrs["tokamak.scope.parent_team_id"] = c.TokamakScopeParentTeamID
	}
	pc := &PrincipalClaims{
		Subject:    c.Subject,
		Issuer:     c.Issuer,
		Audience:   []string(c.Audience),
		Email:      c.TokamakPrincipalEmail,
		TokenID:    c.ID,
		Scopes:     append([]string(nil), c.TokamakDelegationPermissions...),
		Attributes: attrs,
	}
	if c.IssuedAt != nil {
		pc.IssuedAt = c.IssuedAt.Time
	}
	if c.ExpiresAt != nil {
		pc.ExpiresAt = c.ExpiresAt.Time
	}
	if c.NotBefore != nil {
		pc.NotBefore = c.NotBefore.Time
	}
	return pc
}
