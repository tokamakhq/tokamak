package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGatewayRequestsCustomerAdmissionEligibility(t *testing.T) {
	for _, testCase := range []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodPost, "/v1/me/bootstrap", true},
		{http.MethodGet, "/v1/me/permissions", true},
		{http.MethodGet, "/v1/me/org-features", true},
		{http.MethodGet, "/v1/me/organizations?include_onboarding=false", true},
		{http.MethodPost, "/v1/chat/completions", true},
	} {
		auth := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if got := request.URL.Query().Get("include_onboarding") == "true"; got != testCase.want {
				t.Errorf("%s %s: include_onboarding=%v", testCase.method, testCase.path, got)
			}
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"id":"7","auth_method":"jwt","email_verified":true,"onboarding_eligible":true}`))
		}))
		proxy := &coreProxy{authURL: auth.URL}
		request := httptest.NewRequest(testCase.method, testCase.path, nil)
		request.Header.Set("Authorization", "Bearer test-token")
		identity, ok, err := proxy.resolveIdentity(request)
		auth.Close()
		if !ok || err != nil {
			t.Fatalf("identity resolution: ok=%v err=%v", ok, err)
		}
		if !identity.EmailVerified || !identity.OnboardingEligible {
			t.Fatal("verified customer admission was not preserved")
		}
	}
}
