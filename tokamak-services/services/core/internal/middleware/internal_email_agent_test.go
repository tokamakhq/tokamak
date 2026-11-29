package middlewares

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/insightsaccess"
	"tokamak/core/internal/domain"
)

func runGate(t *testing.T, gate gin.HandlerFunc, ar *contract.AuthorizedRequest) int {
	t.Helper()
	return runGateAt(t, gate, "/v1/models", ar)
}

func runGateAt(t *testing.T, gate gin.HandlerFunc, path string, ar *contract.AuthorizedRequest) int {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, path, nil)
	c.Set(principalContextKey, domain.Principal{ID: "4242", Subject: "4242"})
	if ar != nil {
		contract.SetAuthorizedRequest(c, *ar)
	}
	gate(c)
	if c.IsAborted() {
		return rec.Code
	}
	return http.StatusOK
}

// An organization's agent has no email and no invitation; the
// gateway-signed service account claim on its api_key principal admits it
// through the early-access gate, and nothing else does.
func TestRequireInternalOrInvited_AdmitsAgentKeys(t *testing.T) {
	gate := RequireInternalOrInvited(nil)
	agent := &contract.AuthorizedRequest{Principal: contract.Principal{Type: contract.PrincipalAPIKey, ServiceAccountID: "sa_0123456789abcdef0123"}}
	if code := runGate(t, gate, agent); code != http.StatusOK {
		t.Fatalf("agent key = %d, want admitted", code)
	}
	for name, ar := range map[string]*contract.AuthorizedRequest{
		"no delegation":             nil,
		"personal key":              {Principal: contract.Principal{Type: contract.PrincipalAPIKey}},
		"session claiming an agent": {Principal: contract.Principal{Type: contract.PrincipalUser, ServiceAccountID: "sa_0123456789abcdef0123"}},
	} {
		if code := runGate(t, gate, ar); code != http.StatusForbidden {
			t.Fatalf("%s = %d, want 403", name, code)
		}
	}
	// Internal-only surfaces stay closed to agents.
	if code := runGate(t, RequireInternalEmail(), agent); code != http.StatusForbidden {
		t.Fatalf("agent on internal-only gate = %d, want 403", code)
	}
}

// An agent's MCP service token has no email either. Its service
// grant admits it through the early-access gate on the MCP resource only.
func TestRequireInternalOrInvited_AdmitsMCPServiceTokensOnMCPOnly(t *testing.T) {
	gate := RequireInternalOrInvited(nil)
	service := func(grantOrg, principalOrg int64, saID string) *contract.AuthorizedRequest {
		return &contract.AuthorizedRequest{Principal: contract.Principal{
			Type:     contract.PrincipalUser,
			OrgID:    principalOrg,
			MCPGrant: &insightsaccess.Grant{ID: "g1", OrganizationID: grantOrg, Scopes: []string{insightsaccess.UsageRead}, ServiceAccountID: saID},
		}}
	}
	if code := runGateAt(t, gate, insightsaccess.Endpoint, service(7, 7, "sa_0123456789abcdef0123")); code != http.StatusOK {
		t.Fatalf("service token on MCP = %d, want admitted", code)
	}
	for name, tc := range map[string]struct {
		path string
		ar   *contract.AuthorizedRequest
	}{
		"service token off MCP": {"/v1/models", service(7, 7, "sa_0123456789abcdef0123")},
		"person's grant":        {insightsaccess.Endpoint, service(7, 7, "")},
		// Acting for a member, the token reads as that member, who passes
		// the gate on their own email or invitation, not the agent's.
		"service token for a member": {insightsaccess.Endpoint, func() *contract.AuthorizedRequest {
			ar := service(7, 7, "sa_0123456789abcdef0123")
			ar.Principal.MCPGrant.OnBehalfOf = "outsider@example.test"
			return ar
		}()},
		"grant for another org": {insightsaccess.Endpoint, service(8, 7, "sa_0123456789abcdef0123")},
		"api key with a grant":  {insightsaccess.Endpoint, &contract.AuthorizedRequest{Principal: contract.Principal{Type: contract.PrincipalAPIKey, OrgID: 7, MCPGrant: service(7, 7, "sa_0123456789abcdef0123").Principal.MCPGrant}}},
		"no delegation":         {insightsaccess.Endpoint, nil},
	} {
		if code := runGateAt(t, gate, tc.path, tc.ar); code != http.StatusForbidden {
			t.Fatalf("%s = %d, want 403", name, code)
		}
	}
	// Internal-only surfaces stay closed to service tokens.
	if code := runGateAt(t, RequireInternalEmail(), insightsaccess.Endpoint, service(7, 7, "sa_0123456789abcdef0123")); code != http.StatusForbidden {
		t.Fatalf("service token on internal-only gate = %d, want 403", code)
	}
}

// An organization's service token acts as the organization's
// MCP principal: no email either, and admitted the same way.
func TestRequireInternalOrInvited_AdmitsOrganizationMCPTokensOnMCPOnly(t *testing.T) {
	gate := RequireInternalOrInvited(nil)
	organization := func(grantOrg int64) *contract.AuthorizedRequest {
		return &contract.AuthorizedRequest{Principal: contract.Principal{
			Type:     contract.PrincipalUser,
			OrgID:    7,
			MCPGrant: &insightsaccess.Grant{ID: "g1", OrganizationID: grantOrg, Scopes: []string{insightsaccess.UsageRead}, Owner: insightsaccess.OwnerOrganization, TokenName: "example-app"},
		}}
	}
	if code := runGateAt(t, gate, insightsaccess.Endpoint, organization(7)); code != http.StatusOK {
		t.Fatalf("organization token on MCP = %d, want admitted", code)
	}
	if code := runGateAt(t, gate, "/v1/models", organization(7)); code != http.StatusForbidden {
		t.Fatalf("organization token off MCP = %d, want 403", code)
	}
	if code := runGateAt(t, gate, insightsaccess.Endpoint, organization(8)); code != http.StatusForbidden {
		t.Fatalf("another organization's token = %d, want 403", code)
	}
	if code := runGateAt(t, RequireInternalEmail(), insightsaccess.Endpoint, organization(7)); code != http.StatusForbidden {
		t.Fatalf("organization token on internal-only gate = %d, want 403", code)
	}
}
