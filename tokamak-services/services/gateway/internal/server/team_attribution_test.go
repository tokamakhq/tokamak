package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
)

func TestTeamAttributionComesFromAuthenticatedKey(t *testing.T) {
	for _, method := range []string{"api_key", "jwt"} {
		t.Run(method, func(t *testing.T) {
			auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/auth/identity" {
					fmt.Fprintf(w, `{"id":"23","email":"member@example.invalid","auth_method":%q,"organization_id":7,"team_id":20,"api_key_id":"fixture-key","key_class":"inference"}`, method)
					return
				}
				fmt.Fprint(w, `{"allowed":true}`)
			}))
			defer auth.Close()
			var delegated string
			core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				delegated = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				w.WriteHeader(204)
			}))
			defer core.Close()
			router, jwks := testGatewayRouter(t, auth.URL, core.URL)
			gateway := httptest.NewServer(router)
			defer gateway.Close()
			request, _ := http.NewRequest(http.MethodGet, gateway.URL+"/v1/models?team_id=999&organization_id=99", nil)
			request.Header.Set("Authorization", "Bearer fixture-token")
			request.Header.Set("X-Tokamak-Team-ID", "999")
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != 204 {
				t.Fatalf("status %d", response.StatusCode)
			}
			claims, err := pkgdelegation.Verify(delegated, pkgdelegation.VerifyOptions{AcceptedAudience: contract.AudienceCore, AllowedPurposes: []string{contract.PurposeCoreAccess}, PublicKeys: jwks, Revocation: allowAllRevocation{}})
			if err != nil {
				t.Fatal(err)
			}
			want := int64(20)
			if method == "jwt" {
				want = 0
			}
			if claims.TokamakPrincipalTeamID != want || claims.PrincipalOrganizationID() != 7 {
				t.Fatal("caller input or session identity became credential team attribution")
			}
		})
	}
}
