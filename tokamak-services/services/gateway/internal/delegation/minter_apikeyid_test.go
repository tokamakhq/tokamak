package delegation

import (
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	pkgdelegation "tokamak/contract/authz/delegation"
)

func parseUnsignedClaims(t *testing.T, raw string) *pkgdelegation.Claims {
	t.Helper()
	parser := jwt.NewParser(jwt.WithoutClaimsValidation())
	claims := &pkgdelegation.Claims{}
	if _, _, err := parser.ParseUnverified(raw, claims); err != nil {
		t.Fatalf("parse unverified: %v", err)
	}
	return claims
}

func TestMint_APIKeyIDClaimOnlyForAPIKeyPrincipals(t *testing.T) {
	m := newTestMinter(t)

	// api_key principal: the claim is minted verbatim (whitespace trimmed).
	req := baseReq()
	req.Type = pkgdelegation.PrincipalAPIKey
	req.APIKeyID = "  3f1c9b70-key  "
	signed, err := m.Mint(req)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if got := parseUnsignedClaims(t, signed).TokamakPrincipalAPIKeyID; got != "3f1c9b70-key" {
		t.Fatalf("api_key_id claim = %q, want %q", got, "3f1c9b70-key")
	}

	// api_key principal with no key id: claim is omitted, not defaulted.
	req.APIKeyID = ""
	signed, err = m.Mint(req)
	if err != nil {
		t.Fatalf("Mint without key id: %v", err)
	}
	if got := parseUnsignedClaims(t, signed).TokamakPrincipalAPIKeyID; got != "" {
		t.Fatalf("api_key_id claim = %q, want empty", got)
	}

	// A key id on any other principal type is refused outright: signing it
	// would let a downstream service bill a session request to a key.
	for _, pType := range []pkgdelegation.PrincipalType{
		pkgdelegation.PrincipalUser,
		pkgdelegation.PrincipalService,
	} {
		bad := baseReq()
		bad.Type = pType
		bad.APIKeyID = "3f1c9b70-key"
		if _, err := m.Mint(bad); err == nil {
			t.Fatalf("Mint(%s principal with api key id) succeeded, want error", pType)
		} else if !strings.Contains(err.Error(), "api key id") {
			t.Fatalf("unexpected error for %s principal: %v", pType, err)
		}
	}
}

// TestMint_ExistingClaimsUnchanged guards the "do not change any existing
// claim" constraint: adding api_key_id must not perturb the claims the
// verifier and downstream services already depend on.
func TestMint_ExistingClaimsUnchanged(t *testing.T) {
	m := newTestMinter(t)
	req := baseReq()
	req.Email = "user@corp.test"
	req.OrganizationID = 7
	req.Snapshot = 42
	req.ScopeKind = "org"
	req.ScopeID = 7
	signed, err := m.Mint(req)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	claims := parseUnsignedClaims(t, signed)
	switch {
	case claims.Issuer != pkgdelegation.Issuer:
		t.Fatalf("iss = %q", claims.Issuer)
	case claims.Subject != "42":
		t.Fatalf("sub = %q", claims.Subject)
	case claims.TokamakPrincipalType != pkgdelegation.PrincipalUser:
		t.Fatalf("principal type = %q", claims.TokamakPrincipalType)
	case claims.TokamakPrincipalEmail != "user@corp.test":
		t.Fatalf("principal email = %q", claims.TokamakPrincipalEmail)
	case claims.PrincipalOrganizationID() != 7:
		t.Fatalf("principal org = %d", claims.PrincipalOrganizationID())
	case claims.TokamakSnapshotVersion != 42:
		t.Fatalf("snapshot = %d", claims.TokamakSnapshotVersion)
	case claims.TokamakScopeKind != "org" || claims.TokamakScopeID != 7:
		t.Fatalf("scope = %s:%d", claims.TokamakScopeKind, claims.TokamakScopeID)
	case claims.TokamakRequestID != "req-1":
		t.Fatalf("request id = %q", claims.TokamakRequestID)
	case claims.TokamakPrincipalAPIKeyID != "":
		t.Fatalf("api_key_id = %q, want empty for a user principal", claims.TokamakPrincipalAPIKeyID)
	}
}
