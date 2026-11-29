package delegation

import (
	"testing"

	pkgdelegation "tokamak/contract/authz/delegation"
)

// An agent key carries its agent's capture ceiling. Inherit is the claim's
// absence; the ceiling never rides without the agent it belongs to, and an
// unknown value is refused rather than signed.
func TestMintCaptureCapClaim(t *testing.T) {
	m := newTestMinter(t)
	agentReq := func() MintRequest {
		r := baseReq()
		r.Type = pkgdelegation.PrincipalAPIKey
		r.APIKeyID = "11111111-1111-1111-1111-111111111111"
		r.ServiceAccountID = "sa_0123456789abcdef0123"
		return r
	}
	for _, cap := range []string{"off", "metadata_only", ""} {
		r := agentReq()
		r.CaptureCap = cap
		signed, err := m.Mint(r)
		if err != nil {
			t.Fatalf("Mint(%q): %v", cap, err)
		}
		if got := parseUnsignedClaims(t, signed).TokamakPrincipalCaptureCap; got != cap {
			t.Fatalf("capture cap claim = %q, want %q", got, cap)
		}
	}

	for name, mutate := range map[string]func(*MintRequest){
		"personal key": func(r *MintRequest) { r.ServiceAccountID = ""; r.CaptureCap = "off" },
		"user principal": func(r *MintRequest) {
			r.Type, r.APIKeyID, r.ServiceAccountID, r.CaptureCap = pkgdelegation.PrincipalUser, "", "", "off"
		},
		"inherit is never a claim": func(r *MintRequest) { r.CaptureCap = "inherit" },
		"unknown value":            func(r *MintRequest) { r.CaptureCap = "full" },
	} {
		r := agentReq()
		mutate(&r)
		if _, err := m.Mint(r); err == nil {
			t.Fatalf("%s: expected refusal", name)
		}
	}
}
