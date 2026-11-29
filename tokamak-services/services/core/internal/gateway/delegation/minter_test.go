package delegation

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	pkgdelegation "tokamak/contract/authz/delegation"
)

func mintAndVerify(t *testing.T, mutate func(*MintRequest), verifyOpts func(*pkgdelegation.VerifyOptions)) (*pkgdelegation.Claims, error) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	const kid = "kid-test"

	minter, err := NewMinter(kid, priv)
	if err != nil {
		t.Fatalf("NewMinter: %v", err)
	}

	req := MintRequest{
		Subject:             "42",
		Type:                pkgdelegation.PrincipalUser,
		Email:               "alice@example.com",
		OrganizationID:      7,
		Audience:            "tokamak-mcp",
		Purpose:             "mcp.connector.outbound",
		Permissions:         []string{"chat.send"},
		Snapshot:            11,
		RequestID:           "req-test",
		ScopeKind:           "team",
		ScopeID:             62,
		ScopeOrganizationID: 7,
		ScopeParentTeamID:   11,
	}
	if mutate != nil {
		mutate(&req)
	}

	tok, err := minter.Mint(req)
	if err != nil {
		return nil, err
	}

	jwks := NewJWKS(map[string]ed25519.PublicKey{kid: pub})
	opts := pkgdelegation.VerifyOptions{
		AcceptedAudience: req.Audience,
		AllowedPurposes:  []string{req.Purpose},
		PublicKeys:       jwks,
		Revocation:       NewMemoryRevocation(),
	}
	if verifyOpts != nil {
		verifyOpts(&opts)
	}

	return pkgdelegation.Verify(tok, opts)
}

func TestMinter_RoundTrip(t *testing.T) {
	claims, err := mintAndVerify(t, nil, nil)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.Subject != "42" {
		t.Errorf("Subject = %q", claims.Subject)
	}
	if claims.TokamakDelegationPurpose != "mcp.connector.outbound" {
		t.Errorf("Purpose = %q", claims.TokamakDelegationPurpose)
	}
	if claims.ID == "" {
		t.Error("expected jti to be populated")
	}
	if claims.PrincipalOrganizationID() != 7 {
		t.Errorf("organization_id = %d, want 7", claims.PrincipalOrganizationID())
	}
	if claims.TokamakScopeKind != "team" || claims.TokamakScopeID != 62 {
		t.Errorf("scope = %s:%d, want team:62", claims.TokamakScopeKind, claims.TokamakScopeID)
	}
	if claims.TokamakScopeOrganizationID != 7 || claims.TokamakScopeParentTeamID != 11 {
		t.Errorf("scope parents = org:%d team:%d, want org:7 team:11", claims.TokamakScopeOrganizationID, claims.TokamakScopeParentTeamID)
	}
}

func TestMinter_DefaultTTL_Is60Seconds(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	const kid = "kid-test"
	minter, _ := NewMinter(kid, priv)

	frozen := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	minter = minter.withClock(func() time.Time { return frozen })

	tok, err := minter.Mint(MintRequest{
		Subject: "42", Type: pkgdelegation.PrincipalUser, Audience: "tokamak-mcp",
		Purpose: "p", RequestID: "r", Permissions: []string{"chat.send"},
	})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	jwks := NewJWKS(map[string]ed25519.PublicKey{kid: pub})

	claims, err := pkgdelegation.Verify(tok, pkgdelegation.VerifyOptions{
		AcceptedAudience: "tokamak-mcp",
		AllowedPurposes:  []string{"p"},
		PublicKeys:       jwks,
		Revocation:       NewMemoryRevocation(),
		Now:              func() int64 { return frozen.Unix() + 30 }, // 30s after iat
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	got := claims.ExpiresAt.Unix() - claims.IssuedAt.Unix()
	if got != 60 {
		t.Errorf("default ttl = %ds, want 60s", got)
	}
}

func TestMinter_RejectsTTLAboveCap(t *testing.T) {
	// Mint with a 10-minute TTL; the minter caps it at 300s.
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	const kid = "kid-test"
	minter, _ := NewMinter(kid, priv)

	tok, err := minter.Mint(MintRequest{
		Subject: "42", Type: pkgdelegation.PrincipalUser, Audience: "tokamak-mcp",
		Purpose: "p", RequestID: "r", Permissions: []string{"chat.send"}, TTL: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	jwks := NewJWKS(map[string]ed25519.PublicKey{kid: pub})

	claims, err := pkgdelegation.Verify(tok, pkgdelegation.VerifyOptions{
		AcceptedAudience: "tokamak-mcp",
		AllowedPurposes:  []string{"p"},
		PublicKeys:       jwks,
		Revocation:       NewMemoryRevocation(),
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	got := claims.ExpiresAt.Unix() - claims.IssuedAt.Unix()
	if got > pkgdelegation.MaxTTLSeconds {
		t.Errorf("ttl = %ds, must not exceed %ds", got, pkgdelegation.MaxTTLSeconds)
	}
}

func TestMinter_ValidationErrors(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	minter, _ := NewMinter("k", priv)

	cases := map[string]MintRequest{
		"missing subject":  {Type: pkgdelegation.PrincipalUser, Audience: "a", Purpose: "p", RequestID: "r"},
		"missing type":     {Subject: "1", Audience: "a", Purpose: "p", RequestID: "r"},
		"missing audience": {Subject: "1", Type: pkgdelegation.PrincipalUser, Purpose: "p", RequestID: "r"},
		"missing purpose":  {Subject: "1", Type: pkgdelegation.PrincipalUser, Audience: "a", RequestID: "r"},
		"missing reqid":    {Subject: "1", Type: pkgdelegation.PrincipalUser, Audience: "a", Purpose: "p"},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := minter.Mint(req); err == nil {
				t.Errorf("expected validation error, got nil")
			}
		})
	}
}

func TestRevocation_RoundTrip(t *testing.T) {
	rev := NewMemoryRevocation()
	if got, err := rev.IsRevoked("missing"); err != nil || got {
		t.Errorf("missing jti: ok=%v err=%v", got, err)
	}
	rev.Revoke("known")
	if got, err := rev.IsRevoked("known"); err != nil || !got {
		t.Errorf("known jti: ok=%v err=%v", got, err)
	}
}

func TestJWKS_PublicKey_LookupAndMissing(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	j := NewJWKS(map[string]ed25519.PublicKey{"a": pub})

	if _, err := j.PublicKey("a"); err != nil {
		t.Errorf("PublicKey(a): %v", err)
	}
	if _, err := j.PublicKey("missing"); err == nil {
		t.Error("expected error for unknown kid")
	}
}

func TestJWKS_Snapshot_HasEd25519Key(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	j := NewJWKS(map[string]ed25519.PublicKey{"k1": pub})
	doc := j.Snapshot()
	if len(doc.Keys) != 1 {
		t.Fatalf("Keys len = %d", len(doc.Keys))
	}
	k := doc.Keys[0]
	if k.Kid != "k1" || k.Kty != "OKP" || k.Crv != "Ed25519" || k.Alg != "EdDSA" || k.Use != "sig" {
		t.Errorf("unexpected key shape: %+v", k)
	}
	if k.X == "" {
		t.Error("X (public material) is empty")
	}
}
