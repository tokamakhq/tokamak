package delegation

import (
	"testing"

	pkgdelegation "tokamak/contract/authz/delegation"
)

// An agent key carries its agent's id; nothing else may, and the
// minter refuses a malformed one rather than signing it.
func TestMintServiceAccountClaim(t *testing.T) {
	m := newTestMinter(t)
	req := baseReq()
	req.Type = pkgdelegation.PrincipalAPIKey
	req.APIKeyID = "11111111-1111-1111-1111-111111111111"
	req.ServiceAccountID = " sa_0123456789abcdef0123 "
	signed, err := m.Mint(req)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if got := parseUnsignedClaims(t, signed).TokamakPrincipalServiceAccountID; got != "sa_0123456789abcdef0123" {
		t.Fatalf("service account claim = %q", got)
	}

	req.ServiceAccountID = ""
	signed, err = m.Mint(req)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if got := parseUnsignedClaims(t, signed).TokamakPrincipalServiceAccountID; got != "" {
		t.Fatalf("a personal key must mint no service account claim, got %q", got)
	}

	for name, mutate := range map[string]func(*MintRequest){
		"user principal": func(r *MintRequest) {
			r.Type = pkgdelegation.PrincipalUser
			r.APIKeyID = ""
			r.ServiceAccountID = "sa_0123456789abcdef"
		},
		"service principal": func(r *MintRequest) {
			r.Type = pkgdelegation.PrincipalService
			r.APIKeyID = ""
			r.ServiceAccountID = "sa_0123456789abcdef"
		},
		"malformed":    func(r *MintRequest) { r.ServiceAccountID = "sa_NOT-HEX" },
		"wrong prefix": func(r *MintRequest) { r.ServiceAccountID = "usr_0123456789abcdef" },
	} {
		r := baseReq()
		r.Type = pkgdelegation.PrincipalAPIKey
		r.APIKeyID = "11111111-1111-1111-1111-111111111111"
		mutate(&r)
		if _, err := m.Mint(r); err == nil {
			t.Fatalf("%s: expected refusal", name)
		}
	}
}
