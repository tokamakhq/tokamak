package delegation

import (
	"crypto/ed25519"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/billingcontract"
)

func billingTestMinter(t *testing.T) *Minter {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	m, err := NewMinter("kid-billing", priv)
	if err != nil {
		t.Fatalf("new minter: %v", err)
	}
	return m
}

// parseBillingClaims reads the minted token WITHOUT verifying it. The
// signature is not what these tests are about, and the verifier has its own
// suite; what matters here is exactly which claims reached the payload.
func parseBillingClaims(t *testing.T, token string) map[string]any {
	t.Helper()
	parser := jwt.NewParser()
	claims := jwt.MapClaims{}
	if _, _, err := parser.ParseUnverified(token, claims); err != nil {
		t.Fatalf("parse minted token: %v", err)
	}
	return claims
}

func baseBillingRequest() MintRequest {
	return MintRequest{
		Subject:   "42",
		Type:      pkgdelegation.PrincipalAPIKey,
		Audience:  "tokamak-core",
		Purpose:   "core-access",
		RequestID: "req-1",
	}
}

// TestMintCarriesBillingSubjectAndClass is the A2b acceptance for the gate row
// of plan §5: "JWT carries key id/org".
func TestMintCarriesBillingSubjectAndClass(t *testing.T) {
	m := billingTestMinter(t)
	req := baseBillingRequest()
	req.APIKeyID = "key-uuid"
	req.CredentialClass = "inference"
	req.BillingSubjectID = "org_0123456789abcdef"
	req.OrganizationID = 77

	token, err := m.Mint(req)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	claims := parseBillingClaims(t, token)

	for name, want := range map[string]any{
		billingcontract.ClaimCredentialID:     "key-uuid",
		billingcontract.ClaimCredentialClass:  "inference",
		billingcontract.ClaimBillingSubjectID: "org_0123456789abcdef",
	} {
		if got := claims[name]; got != want {
			t.Errorf("claim %q = %v, want %v", name, got, want)
		}
	}
	// PB-8: the numeric org claim stays, and it is NOT the subject. A reader
	// that conflated them would attribute money to an id whose meaning depends
	// on which of two org tables produced it (BS-3).
	if got := claims["tokamak.principal.organization_id"]; got != float64(77) {
		t.Errorf("organization_id claim = %v, want 77", got)
	}
}

// TestMintOmitsBillingSubjectWhenUnbound: an unbound principal must produce a
// payload with NO subject claim. PB-3 keys "free-models-only" on absence, and
// an empty-string claim is a different fact from a missing one.
func TestMintOmitsBillingSubjectWhenUnbound(t *testing.T) {
	m := billingTestMinter(t)
	req := baseBillingRequest()
	req.APIKeyID = "key-uuid"
	req.OrganizationID = 77 // a scope, deliberately present

	token, err := m.Mint(req)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	claims := parseBillingClaims(t, token)
	if _, present := claims[billingcontract.ClaimBillingSubjectID]; present {
		t.Error("unbound principal must not carry a billing subject claim")
	}
	// And it must NOT have been back-filled from the numeric org id — that
	// substitution is the whole hazard BS-3 exists to prevent.
	if got := claims[billingcontract.ClaimBillingSubjectID]; got != nil {
		t.Errorf("billing subject = %v, want absent", got)
	}
}

// TestMintRefusesCredentialClassOnNonAPIKeyPrincipal: a class asserts
// something about a credential the gateway verified. A session bearer has no
// class, so signing one would be an unverified assertion — the same argument
// that already refuses an api_key_id on a session principal.
func TestMintRefusesCredentialClassOnNonAPIKeyPrincipal(t *testing.T) {
	m := billingTestMinter(t)
	for _, pType := range []pkgdelegation.PrincipalType{pkgdelegation.PrincipalUser, pkgdelegation.PrincipalService} {
		req := baseBillingRequest()
		req.Type = pType
		req.CredentialClass = "inference"
		if _, err := m.Mint(req); err == nil {
			t.Errorf("principal %q with a credential class: expected refusal", pType)
		} else if !strings.Contains(err.Error(), "credential class") {
			t.Errorf("principal %q: err = %v, want a credential-class refusal", pType, err)
		}
	}
}

// TestMintAllowsBillingSubjectOnSessionPrincipal is the deliberate asymmetry:
// unlike the key id and the class, a subject IS valid for a session bearer,
// because a session has a payer (the caller's active org). Refusing it here
// would leave every web-app request unattributable.
func TestMintAllowsBillingSubjectOnSessionPrincipal(t *testing.T) {
	m := billingTestMinter(t)
	req := baseBillingRequest()
	req.Type = pkgdelegation.PrincipalUser
	req.BillingSubjectID = "org_0123456789abcdef"

	token, err := m.Mint(req)
	if err != nil {
		t.Fatalf("mint session principal with subject: %v", err)
	}
	claims := parseBillingClaims(t, token)
	if got := claims[billingcontract.ClaimBillingSubjectID]; got != "org_0123456789abcdef" {
		t.Errorf("billing subject = %v, want the org public id", got)
	}
	if _, present := claims[billingcontract.ClaimCredentialClass]; present {
		t.Error("session principal must carry no credential class")
	}
}

// TestMintTrimsBillingClaims: a whitespace-only value must vanish rather than
// become a present-but-blank claim, which would read as "bound to nothing".
func TestMintTrimsBillingClaims(t *testing.T) {
	m := billingTestMinter(t)
	req := baseBillingRequest()
	req.APIKeyID = "key-uuid"
	req.BillingSubjectID = "   "
	req.CredentialClass = "  "

	token, err := m.Mint(req)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	claims := parseBillingClaims(t, token)
	for _, name := range []string{
		billingcontract.ClaimBillingSubjectID,
		billingcontract.ClaimCredentialClass,
	} {
		if _, present := claims[name]; present {
			t.Errorf("blank claim %q must be omitted", name)
		}
	}
}
