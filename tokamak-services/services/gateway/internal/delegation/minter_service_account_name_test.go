package delegation

import (
	"testing"

	pkgdelegation "tokamak/contract/authz/delegation"
)

// An agent key carries its agent's display name so core can label its usage.
// The name never rides without the agent it names, and a malformed one is
// refused rather than signed.
func TestMintServiceAccountNameClaim(t *testing.T) {
	m := newTestMinter(t)
	agentReq := func() MintRequest {
		r := baseReq()
		r.Type = pkgdelegation.PrincipalAPIKey
		r.APIKeyID = "11111111-1111-1111-1111-111111111111"
		r.ServiceAccountID = "sa_0123456789abcdef0123"
		return r
	}
	for _, name := range []string{"invoice-reader", ""} {
		r := agentReq()
		r.ServiceAccountName = name
		signed, err := m.Mint(r)
		if err != nil {
			t.Fatalf("Mint(%q): %v", name, err)
		}
		if got := parseUnsignedClaims(t, signed).TokamakPrincipalServiceAccountName; got != name {
			t.Fatalf("service account name claim = %q, want %q", got, name)
		}
	}

	for label, mutate := range map[string]func(*MintRequest){
		"personal key": func(r *MintRequest) { r.ServiceAccountID = ""; r.ServiceAccountName = "invoice-reader" },
		"user principal": func(r *MintRequest) {
			r.Type, r.APIKeyID, r.ServiceAccountID, r.ServiceAccountName = pkgdelegation.PrincipalUser, "", "", "invoice-reader"
		},
		"malformed name": func(r *MintRequest) { r.ServiceAccountName = "Ada Lovelace" },
	} {
		r := agentReq()
		mutate(&r)
		if _, err := m.Mint(r); err == nil {
			t.Fatalf("%s: expected refusal", label)
		}
	}
}
