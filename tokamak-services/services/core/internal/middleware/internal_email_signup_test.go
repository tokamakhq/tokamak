package middlewares

import (
	"net/http"
	"testing"

	"tokamak/contract"
)

func TestRequireInternalOrInvitedSignupAdmission(t *testing.T) {
	tests := []struct {
		name      string
		principal contract.Principal
		want      int
	}{
		{"verified eligible customer", contract.Principal{Type: contract.PrincipalUser, EmailVerified: true, OnboardingEligible: true}, http.StatusOK},
		{"unverified customer", contract.Principal{Type: contract.PrincipalUser, OnboardingEligible: true}, http.StatusForbidden},
		{"ineligible customer", contract.Principal{Type: contract.PrincipalUser, EmailVerified: true}, http.StatusForbidden},
		{"api key cannot claim signup", contract.Principal{Type: contract.PrincipalAPIKey, EmailVerified: true, OnboardingEligible: true}, http.StatusForbidden},
		{"service cannot claim signup", contract.Principal{Type: contract.PrincipalService, EmailVerified: true, OnboardingEligible: true}, http.StatusForbidden},
		{"unknown principal", contract.Principal{EmailVerified: true, OnboardingEligible: true}, http.StatusForbidden},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := &contract.AuthorizedRequest{Principal: test.principal}
			if status := runGate(t, RequireInternalOrInvited(nil), request); status != test.want {
				t.Fatalf("status = %d, want %d", status, test.want)
			}
			if status := runGate(t, RequireInternalEmail(), request); status != http.StatusForbidden {
				t.Fatalf("internal-only status = %d, want forbidden", status)
			}
		})
	}
	if status := runGate(t, RequireInternalOrInvited(nil), nil); status != http.StatusForbidden {
		t.Fatalf("undelegated status = %d, want forbidden", status)
	}
}
