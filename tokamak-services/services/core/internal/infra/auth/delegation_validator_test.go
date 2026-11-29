package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"tokamak/contract"
	"tokamak/contract/authz/delegation"
)

// staticKeys is a tiny in-memory KeyResolver for tests.
type staticKeys struct {
	pub ed25519.PublicKey
	kid string
}

func (s staticKeys) PublicKey(kid string) (ed25519.PublicKey, error) {
	if kid != s.kid {
		return nil, errors.New("unknown kid")
	}
	return s.pub, nil
}

// passAllRevocation accepts every jti — the verifier still requires one to
// be configured (fail-closed when nil), but the in-memory implementation
// returning false is appropriate for unit tests.
type passAllRevocation struct{}

func (passAllRevocation) IsRevoked(string) (bool, error) { return false, nil }

func mintTestToken(t *testing.T, priv ed25519.PrivateKey, kid string, mutate func(*delegation.Claims)) string {
	t.Helper()
	now := time.Now()
	claims := &delegation.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    delegation.Issuer,
			Subject:   "42",
			Audience:  jwt.ClaimStrings{contract.AudienceMCP},
			ExpiresAt: jwt.NewNumericDate(now.Add(60 * time.Second)),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ID:        "jti-" + t.Name(),
		},
		TokamakPrincipalType:           delegation.PrincipalUser,
		TokamakPrincipalEmail:          "alice@example.com",
		TokamakPrincipalOrganizationID: 7,
		TokamakDelegationPurpose:       contract.PurposeResponsesToolCall,
		TokamakDelegationPermissions:   []string{"chat.send"},
		TokamakScopeKind:               string(contract.ScopeTeam),
		TokamakScopeID:                 62,
		TokamakScopeOrganizationID:     7,
		TokamakScopeParentTeamID:       11,
		TokamakSnapshotVersion:         1,
		TokamakRequestID:               "req-1",
	}
	if mutate != nil {
		mutate(claims)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("SignedString: %v", err)
	}
	return signed
}

func newTestValidator(t *testing.T) (*DelegationValidator, ed25519.PrivateKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	const kid = "kid-test"
	v := NewDelegationValidator(
		staticKeys{pub: pub, kid: kid},
		passAllRevocation{},
		[]string{contract.AudienceMCP},
		[]string{contract.PurposeMCPConnectorOutbound, contract.PurposeResponsesToolCall},
	)
	return v, priv, kid
}

func TestDelegationValidator_HappyPath(t *testing.T) {
	v, priv, kid := newTestValidator(t)
	tok := mintTestToken(t, priv, kid, nil)

	pc, err := v.Validate(context.Background(), tok)
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if pc.Subject != "42" {
		t.Errorf("Subject = %q", pc.Subject)
	}
	if pc.Email != "alice@example.com" {
		t.Errorf("Email = %q", pc.Email)
	}
	if pc.Issuer != delegation.Issuer {
		t.Errorf("Issuer = %q", pc.Issuer)
	}
	if pc.TokenID == "" {
		t.Error("TokenID empty (jti should propagate)")
	}
	if len(pc.Audience) == 0 || pc.Audience[0] != contract.AudienceMCP {
		t.Errorf("Audience = %v", pc.Audience)
	}
	if len(pc.Scopes) != 1 || pc.Scopes[0] != "chat.send" {
		t.Errorf("Scopes = %v (delegation permissions should propagate)", pc.Scopes)
	}
	if pc.Attributes["tokamak.principal.organization_id"] != int64(7) {
		t.Errorf("principal organization attribute = %#v", pc.Attributes["tokamak.principal.organization_id"])
	}
	if pc.Attributes["tokamak.scope.kind"] != string(contract.ScopeTeam) || pc.Attributes["tokamak.scope.id"] != int64(62) {
		t.Errorf("scope attributes = %#v", pc.Attributes)
	}
}

func TestDelegationValidator_RejectsUnacceptedAudience(t *testing.T) {
	v, priv, kid := newTestValidator(t)
	tok := mintTestToken(t, priv, kid, func(c *delegation.Claims) {
		c.Audience = jwt.ClaimStrings{contract.AudienceImage} // we don't accept image audience
	})
	if _, err := v.Validate(context.Background(), tok); err == nil {
		t.Fatal("expected error for unaccepted audience, got nil")
	}
}

func TestDelegationValidator_RejectsDisallowedPurpose(t *testing.T) {
	v, priv, kid := newTestValidator(t)
	tok := mintTestToken(t, priv, kid, func(c *delegation.Claims) {
		c.TokamakDelegationPurpose = "chat.outbound" // not in the allowed list for tokamak-mcp
	})
	if _, err := v.Validate(context.Background(), tok); err == nil {
		t.Fatal("expected error for disallowed purpose, got nil")
	}
}

func TestDelegationValidator_NotConfigured_FailsClosed(t *testing.T) {
	v := NewDelegationValidator(nil, nil, nil, nil)
	if v.Ready() {
		t.Error("Ready() should be false when not configured")
	}
	if _, err := v.Validate(context.Background(), "anything"); err == nil {
		t.Fatal("expected error when validator is not configured")
	}
}

// TestCompositeValidator_RoutesEdDSAToDelegation pins the regression that
// motivated the hotfix: tool dispatch sent a delegated token and
// CompositeValidator returned 401 because the EdDSA branch wasn't wired.
func TestCompositeValidator_RoutesEdDSAToDelegation(t *testing.T) {
	dv, priv, kid := newTestValidator(t)
	tok := mintTestToken(t, priv, kid, nil)

	cv := NewCompositeValidator(nil, nil, dv)
	pc, err := cv.Validate(context.Background(), tok)
	if err != nil {
		t.Fatalf("CompositeValidator.Validate(EdDSA): %v", err)
	}
	if pc.Subject != "42" {
		t.Errorf("Subject = %q", pc.Subject)
	}
}

// TestCompositeValidator_EdDSAWithoutDelegation_FailsClosed pins that
// removing the DelegationValidator (e.g. broken DI) doesn't accidentally
// make EdDSA tokens fall through to a passing branch.
func TestCompositeValidator_EdDSAWithoutDelegation_FailsClosed(t *testing.T) {
	_, priv, kid := newTestValidator(t)
	tok := mintTestToken(t, priv, kid, nil)

	cv := NewCompositeValidator(nil, nil, nil)
	if _, err := cv.Validate(context.Background(), tok); err == nil {
		t.Fatal("expected error when DelegationValidator is nil, got nil")
	}
}
