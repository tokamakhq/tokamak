package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"tokamak/contract"
)

// TestBillingMutationsDeclareManagementKeyClass pins the table: every
// non-read method under /v1/billing resolves to the org.billing.manage
// catch-all AND declares KeyClassManagement, while GET/HEAD keep
// org.billing.view with no class, and the two public legs stay public with
// no class. Prefix-matched, so routes another PR adds under /v1/billing/…
// need no table change — the deposits/receipt and config paths below are
// exactly such routes.
func TestBillingMutationsDeclareManagementKeyClass(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		wantPerm     string
		wantClass    contract.KeyClass
		wantPublic   bool
	}{
		{http.MethodPost, "/v1/billing/deposits", "org.billing.manage", contract.KeyClassManagement, false},
		{http.MethodPost, "/v1/billing/payment-methods", "org.billing.manage", contract.KeyClassManagement, false},
		{http.MethodPut, "/v1/billing/auto-topup", "org.billing.manage", contract.KeyClassManagement, false},
		{http.MethodPatch, "/v1/billing/config", "org.billing.manage", contract.KeyClassManagement, false},
		{http.MethodDelete, "/v1/billing/payment-methods/pm_1", "org.billing.manage", contract.KeyClassManagement, false},
		// An unforeseen method falls through to the STRICTER row.
		{"PURGE", "/v1/billing/credits", "org.billing.manage", contract.KeyClassManagement, false},
		{http.MethodGet, "/v1/billing/credits", "org.billing.view", contract.KeyClassUnset, false},
		{http.MethodGet, "/v1/billing/deposits", "org.billing.view", contract.KeyClassUnset, false},
		{http.MethodGet, "/v1/billing/deposits/dep_1/receipt", "org.billing.view", contract.KeyClassUnset, false},
		{http.MethodGet, "/v1/billing/config", "org.billing.view", contract.KeyClassUnset, false},
		{http.MethodHead, "/v1/billing/credits", "org.billing.view", contract.KeyClassUnset, false},
		{http.MethodPost, "/v1/billing/webhooks/stripe", "", contract.KeyClassUnset, true},
		{http.MethodPost, "/v1/billing/webhooks/airwallex", "", contract.KeyClassUnset, true},
		{http.MethodGet, "/v1/billing/checkout/success", "", contract.KeyClassUnset, true},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			policy, ok := matchRoutePolicy(tc.method, tc.path)
			if !ok {
				t.Fatalf("no policy matched")
			}
			if policy.Service != contract.ServiceBilling {
				t.Errorf("service = %q, want billing", policy.Service)
			}
			if policy.Permission != tc.wantPerm {
				t.Errorf("permission = %q, want %q", policy.Permission, tc.wantPerm)
			}
			if policy.KeyClass != tc.wantClass {
				t.Errorf("key class = %q, want %q", policy.KeyClass, tc.wantClass)
			}
			if policy.Public != tc.wantPublic {
				t.Errorf("public = %v, want %v", policy.Public, tc.wantPublic)
			}
		})
	}
}

// classedAuthStub serves /api/auth/identity with a fixed payload and answers
// /api/auth/authorize the way auth does for a billing route — allowed, with
// the org and snapshot the decision was evaluated against — while counting
// authorize hits so a refusal can be shown to cost zero RBAC round-trips.
type classedAuthStub struct {
	identity     string
	authorizeHit int32
}

func (s *classedAuthStub) server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/identity":
			_, _ = w.Write([]byte(s.identity))
		case "/api/auth/authorize":
			atomic.AddInt32(&s.authorizeHit, 1)
			var req contract.AuthorizationCheckRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(contract.AuthorizationCheckResponse{
				Allowed: true, Permission: req.Permission, OrganizationID: 7, SnapshotVersion: 9,
			})
		default:
			http.NotFound(w, r)
		}
	}))
}

// TestGatewayRefusesInferenceKeyOnBillingMutations drives the class gate end
// to end: an inference-class API key POSTing to /v1/billing is refused with
// 403 and a stable code before any RBAC or upstream call, while the same key
// may still GET the balance, a management key may POST, and a session caller
// is never class-gated.
func TestGatewayRefusesInferenceKeyOnBillingMutations(t *testing.T) {
	inferenceKey := `{"id":"23","auth_method":"api_key","api_key_id":"a1b2c3","key_class":"inference","organization_id":7,"billing_subject_id":"org_0000000000000007","rbac_version":9}`
	managementKey := `{"id":"23","auth_method":"api_key","api_key_id":"a1b2c3","key_class":"management","organization_id":7,"billing_subject_id":"org_0000000000000007","rbac_version":9}`
	session := `{"id":"23","email":"user@corp.test","auth_method":"jwt","organization_id":7,"billing_subject_id":"org_0000000000000007","rbac_version":9}`

	for _, tc := range []struct {
		name       string
		identity   string
		method     string
		path       string
		wantStatus int
		wantCode   string
	}{
		{"inference key cannot POST", inferenceKey, http.MethodPost, "/v1/billing/deposits", http.StatusForbidden, keyClassInferenceOnManagementCode},
		{"inference key cannot DELETE", inferenceKey, http.MethodDelete, "/v1/billing/payment-methods/pm_1", http.StatusForbidden, keyClassInferenceOnManagementCode},
		{"inference key may GET", inferenceKey, http.MethodGet, "/v1/billing/credits", http.StatusNoContent, ""},
		{"management key may POST", managementKey, http.MethodPost, "/v1/billing/deposits", http.StatusNoContent, ""},
		{"session may POST", session, http.MethodPost, "/v1/billing/deposits", http.StatusNoContent, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ident := &classedAuthStub{identity: tc.identity}
			auth := ident.server(t)
			defer auth.Close()
			billing := &upstreamStub{}
			upstream := billing.server(t)
			defer upstream.Close()

			router, _ := testGatewayRouterWithBilling(t, auth.URL, upstream.URL, upstream.URL)
			gateway := httptest.NewServer(router)
			defer gateway.Close()

			req, err := http.NewRequest(tc.method, gateway.URL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(tc.identity, `"api_key"`) {
				req.Header.Set("X-API-Key", "sk_live_x")
			} else {
				req.Header.Set("Authorization", "Bearer session-token")
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", resp.StatusCode, tc.wantStatus, readBody(t, resp))
			}
			if tc.wantCode != "" {
				if body := readBody(t, resp); !strings.Contains(body, tc.wantCode) {
					t.Fatalf("body %q missing stable code %q", body, tc.wantCode)
				}
				if got := atomic.LoadInt32(&billing.hits); got != 0 {
					t.Fatalf("upstream hits = %d, want 0 (refusal must cost no upstream call)", got)
				}
				if got := atomic.LoadInt32(&ident.authorizeHit); got != 0 {
					t.Fatalf("authorize hits = %d, want 0 (refusal must precede the RBAC gate)", got)
				}
				return
			}
			if got := atomic.LoadInt32(&billing.hits); got != 1 {
				t.Fatalf("upstream hits = %d, want 1", got)
			}
		})
	}
}
