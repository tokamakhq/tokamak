package server

import "testing"

func TestOutcomeVerificationPolicyMatchesOnlySingleIDVerify(t *testing.T) {
	p, ok := matchRoutePolicy("POST", "/v1/outcomes/42/verify")
	if !ok || p.Permission != "org.outcomes.verify" {
		t.Fatal("verification policy missing")
	}
	for _, path := range []string{"/v1/outcomes/42/amend", "/v1/outcomes/42/nested/verify", "/v1/outcomes//verify", "/v1/outcomes/42/verify/extra"} {
		p, _ := matchRoutePolicy("POST", path)
		if p.Permission == "org.outcomes.verify" {
			t.Fatalf("overbroad match: %s", path)
		}
	}
}
