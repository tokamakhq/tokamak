package delegation

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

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

type denyAll struct{}

func (denyAll) IsRevoked(string) (bool, error) { return false, nil }

type allRevoked struct{}

func (allRevoked) IsRevoked(string) (bool, error) { return true, nil }

type brokenRevocation struct{}

func (brokenRevocation) IsRevoked(string) (bool, error) {
	return false, errors.New("redis down")
}

func issue(t *testing.T, priv ed25519.PrivateKey, kid string, mutate func(*Claims)) string {
	t.Helper()
	now := time.Now()
	claims := &Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    Issuer,
			Subject:   "42",
			Audience:  jwt.ClaimStrings{"tokamak-mcp"},
			ExpiresAt: jwt.NewNumericDate(now.Add(60 * time.Second)),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ID:        "jti-" + t.Name(),
		},
		TokamakPrincipalType:           PrincipalUser,
		TokamakPrincipalEmail:          "alice@example.com",
		TokamakPrincipalOrganizationID: 7,
		TokamakDelegationPurpose:       "mcp.connector.outbound",
		TokamakDelegationPermissions:   []string{"chat.send"},
		TokamakScopeKind:               "org",
		TokamakScopeID:                 7,
		TokamakScopeOrganizationID:     7,
		TokamakSnapshotVersion:         12,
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

func defaultOpts(pub ed25519.PublicKey, kid string) VerifyOptions {
	return VerifyOptions{
		AcceptedAudience: "tokamak-mcp",
		AllowedPurposes:  []string{"mcp.connector.outbound", "responses.tool-call"},
		PublicKeys:       staticKeys{pub: pub, kid: kid},
		Revocation:       denyAll{},
	}
}

func TestVerify_HappyPath(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tok := issue(t, priv, "kid-A", nil)
	claims, err := Verify(tok, defaultOpts(pub, "kid-A"))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.Subject != "42" {
		t.Errorf("Subject = %q", claims.Subject)
	}
	if claims.TokamakPrincipalType != PrincipalUser {
		t.Errorf("PrincipalType = %q", claims.TokamakPrincipalType)
	}
}

func TestVerify_RejectsLongTTL(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tok := issue(t, priv, "kid-A", func(c *Claims) {
		c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(10 * time.Minute))
	})
	if _, err := Verify(tok, defaultOpts(pub, "kid-A")); !errors.Is(err, ErrTTLTooLong) {
		t.Fatalf("expected ErrTTLTooLong, got %v", err)
	}
}

func TestVerify_RejectsBadAudience(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tok := issue(t, priv, "kid-A", func(c *Claims) {
		c.Audience = jwt.ClaimStrings{"other-service"}
	})
	if _, err := Verify(tok, defaultOpts(pub, "kid-A")); !errors.Is(err, ErrAudienceMismatch) {
		t.Fatalf("expected ErrAudienceMismatch, got %v", err)
	}
}

func TestVerify_RejectsBadPurpose(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tok := issue(t, priv, "kid-A", func(c *Claims) {
		c.TokamakDelegationPurpose = "rogue.purpose"
	})
	if _, err := Verify(tok, defaultOpts(pub, "kid-A")); !errors.Is(err, ErrPurposeNotAllowed) {
		t.Fatalf("expected ErrPurposeNotAllowed, got %v", err)
	}
}

func TestVerify_RejectsBadIssuer(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tok := issue(t, priv, "kid-A", func(c *Claims) { c.Issuer = "imposter" })
	if _, err := Verify(tok, defaultOpts(pub, "kid-A")); !errors.Is(err, ErrIssuerMismatch) {
		t.Fatalf("expected ErrIssuerMismatch, got %v", err)
	}
}

func TestVerify_RejectsRevoked(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tok := issue(t, priv, "kid-A", nil)
	opts := defaultOpts(pub, "kid-A")
	opts.Revocation = allRevoked{}
	if _, err := Verify(tok, opts); !errors.Is(err, ErrJTIRevoked) {
		t.Fatalf("expected ErrJTIRevoked, got %v", err)
	}
}

func TestVerify_FailsClosedWhenRevocationUnavailable(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tok := issue(t, priv, "kid-A", nil)

	opts := defaultOpts(pub, "kid-A")
	opts.Revocation = nil
	if _, err := Verify(tok, opts); !errors.Is(err, ErrRevocationUnavailable) {
		t.Fatalf("expected ErrRevocationUnavailable for nil checker, got %v", err)
	}

	opts.Revocation = brokenRevocation{}
	if _, err := Verify(tok, opts); !errors.Is(err, ErrRevocationUnavailable) {
		t.Fatalf("expected ErrRevocationUnavailable for failing checker, got %v", err)
	}
}

func TestVerify_RejectsUnknownKid(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tok := issue(t, priv, "kid-B", nil) // signed with kid-B
	if _, err := Verify(tok, defaultOpts(pub, "kid-A")); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("expected ErrUnknownKey, got %v", err)
	}
}

func TestVerify_RejectsExpired(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	now := time.Now()
	tok := issue(t, priv, "kid-A", func(c *Claims) {
		c.IssuedAt = jwt.NewNumericDate(now.Add(-2 * time.Minute))
		c.NotBefore = jwt.NewNumericDate(now.Add(-2 * time.Minute))
		c.ExpiresAt = jwt.NewNumericDate(now.Add(-time.Minute))
	})
	if _, err := Verify(tok, defaultOpts(pub, "kid-A")); !errors.Is(err, ErrExpired) {
		t.Fatalf("expected ErrExpired, got %v", err)
	}
}

func TestVerify_RejectsMissingRequestID(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tok := issue(t, priv, "kid-A", func(c *Claims) { c.TokamakRequestID = "" })
	if _, err := Verify(tok, defaultOpts(pub, "kid-A")); !errors.Is(err, ErrMissingClaim) {
		t.Fatalf("expected ErrMissingClaim, got %v", err)
	}
}

func TestVerify_AllowsZeroOrgIDForServicePrincipal(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tok := issue(t, priv, "kid-A", func(c *Claims) {
		c.TokamakPrincipalOrganizationID = 0
		c.TokamakPrincipalOrgID = 0
	})
	if _, err := Verify(tok, defaultOpts(pub, "kid-A")); err != nil {
		t.Fatalf("zero OrgID must be accepted (service principal / non-org-scoped flow): %v", err)
	}
}

func TestClaims_PrincipalOrganizationIDFallsBackToLegacyOrgID(t *testing.T) {
	claims := &Claims{TokamakPrincipalOrgID: 7}
	if got := claims.PrincipalOrganizationID(); got != 7 {
		t.Fatalf("PrincipalOrganizationID = %d, want 7", got)
	}
	claims.TokamakPrincipalOrganizationID = 9
	if got := claims.PrincipalOrganizationID(); got != 9 {
		t.Fatalf("PrincipalOrganizationID = %d, want explicit 9", got)
	}
}

func TestVerify_RejectsEmptyPermissions(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tok := issue(t, priv, "kid-A", func(c *Claims) { c.TokamakDelegationPermissions = nil })
	if _, err := Verify(tok, defaultOpts(pub, "kid-A")); !errors.Is(err, ErrMissingClaim) {
		t.Fatalf("expected ErrMissingClaim, got %v", err)
	}
}
