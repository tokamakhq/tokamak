package delegation

import (
	"testing"
	delegation "tokamak/contract/authz/delegation"
)

func TestMintOnboardingRequiresVerifiedHuman(t *testing.T) {
	minter := newTestMinter(t)
	for _, kind := range []delegation.PrincipalType{delegation.PrincipalUser, delegation.PrincipalAPIKey, delegation.PrincipalService} {
		for _, verified := range []bool{false, true} {
			request := baseReq()
			request.Type, request.EmailVerified, request.OnboardingEligible = kind, verified, true
			raw, err := minter.Mint(request)
			if err != nil {
				t.Fatal(err)
			}
			claims := parseUnsignedClaims(t, raw)
			if claims.TokamakOnboardingEligible != (kind == delegation.PrincipalUser && verified) {
				t.Fatalf("unsafe eligibility: %+v", claims)
			}
		}
	}
}
