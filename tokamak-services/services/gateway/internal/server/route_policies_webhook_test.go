package server

import (
	"net/http"
	"testing"

	"tokamak/contract"
)

func TestBudgetWebhookUsesTenantBudgetPermission(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		policy, ok := matchRoutePolicy(method, "/v1/admin/active-org/usage-limits/webhook")
		if !ok || policy.Service != contract.ServiceCore || policy.Permission != "org.usage_limits.manage" || policy.ScopeKind != contract.ScopeOrg || policy.ScopeSource != contract.ScopeStatic || policy.KeyClass != contract.KeyClassManagement {
			t.Fatalf("%s webhook policy = %+v, matched=%v", method, policy, ok)
		}
	}
}
