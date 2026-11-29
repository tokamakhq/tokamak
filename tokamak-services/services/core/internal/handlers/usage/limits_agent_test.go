package usage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/usagelimits"
)

// agentDirectoryStub answers which organization an agent principal belongs to.
type agentDirectoryStub struct {
	orgs  map[uint]uint
	err   error
	calls int
}

func (s *agentDirectoryStub) AgentOrganization(_ context.Context, principal uint) (uint, bool, error) {
	s.calls++
	if s.err != nil {
		return 0, false, s.err
	}
	org, ok := s.orgs[principal]
	return org, ok, nil
}

// An agent budget is in scope only when auth says the agent belongs to the
// acting organization; core has no membership row to check instead.
func TestAgentBudgetContainment(t *testing.T) {
	dir := &agentDirectoryStub{orgs: map[uint]uint{501: 42, 502: 99}}
	h := NewUsageHandler(nil, usagelimits.NewService(&limitRepoStub{}), nil, nil, nil, nil, nil, nil, nil, nil)
	h.agentDirectory = dir
	org, foreign := uint(42), uint(99)
	agent := func(principal uint, anchor *uint) usagelimits.Policy {
		return usagelimits.Policy{ScopeKind: usagelimits.ScopeAgent, ScopeID: &principal, OrganizationID: anchor}
	}
	cases := []struct {
		name   string
		policy usagelimits.Policy
		want   bool
	}{
		{"own agent", agent(501, &org), true},
		{"another organization's agent", agent(502, &org), false},
		{"unknown principal", agent(503, &org), false},
		{"foreign anchor", agent(501, &foreign), false},
		{"no anchor", agent(501, nil), false},
	}
	for _, tc := range cases {
		ok, err := h.policyInOrg(context.Background(), tc.policy, org)
		if err != nil || ok != tc.want {
			t.Fatalf("%s: in scope = %v (err %v), want %v", tc.name, ok, err, tc.want)
		}
	}

	dir.err = errors.New("auth down")
	if _, err := h.policyInOrg(context.Background(), agent(501, &org), org); err == nil {
		t.Fatal("an unanswerable directory must not admit the target")
	}
	h.agentDirectory = nil
	if ok, _ := h.policyInOrg(context.Background(), agent(501, &org), org); ok {
		t.Fatal("without a directory no agent can be verified")
	}
}

// A tenant cannot point an agent budget at another organization's agent by
// supplying organization_id: the active organization is stamped first.
func TestCreateAgentBudgetStampsTheActiveOrganization(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := &agentDirectoryStub{orgs: map[uint]uint{502: 99}}
	h := NewUsageHandler(nil, usagelimits.NewService(&limitRepoStub{}), nil, nil, nil, nil, nil, nil, nil, nil)
	h.agentDirectory = dir
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/admin/active-org/usage-limits/policies",
		strings.NewReader(`{"scope_kind":"agent","scope_id":502,"organization_id":99,"limit_usd":"5","allocation":"per_tag","tag_key":"user"}`))
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 42}})
	h.CreateOrgUsageLimitPolicy(c)
	if rec.Code != http.StatusForbidden || dir.calls != 1 {
		t.Fatalf("status=%d directory calls=%d body=%s", rec.Code, dir.calls, rec.Body.String())
	}
}
