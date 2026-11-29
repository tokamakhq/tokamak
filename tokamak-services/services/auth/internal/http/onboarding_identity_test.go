package httpapi

import (
	"context"
	"errors"
	"testing"
)

func TestOnboardingEligibilityIsOptInAndSessionOnly(t *testing.T) {
	for _, method := range []string{"jwt", "oidc", "api_key", "service"} {
		for _, requested := range []bool{false, true} {
			calls := 0
			identity, err := withOnboardingEligibility(context.Background(), identityResponse{ID: "7", AuthMethod: method}, requested, func(_ context.Context, userID int64) (bool, error) {
				calls++
				if userID != 7 {
					t.Fatalf("user ID = %d", userID)
				}
				return true, nil
			})
			want := requested && (method == "jwt" || method == "oidc")
			if err != nil || identity.OnboardingEligible != want || (calls == 1) != want {
				t.Fatalf("method=%s requested=%v identity=%+v calls=%d err=%v", method, requested, identity, calls, err)
			}
		}
	}
}

func TestEligibilityFailureOnlyAffectsOnboardingRequests(t *testing.T) {
	failure := errors.New("eligibility database unavailable")
	for _, requested := range []bool{false, true} {
		identity, err := withOnboardingEligibility(context.Background(), identityResponse{ID: "7", AuthMethod: "jwt"}, requested, func(context.Context, int64) (bool, error) {
			return false, failure
		})
		if identity.ID != "7" || identity.OnboardingEligible || errors.Is(err, failure) != requested {
			t.Fatalf("requested=%v identity=%+v err=%v", requested, identity, err)
		}
	}
}
