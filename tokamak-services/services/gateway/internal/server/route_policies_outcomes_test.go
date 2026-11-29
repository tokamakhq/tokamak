package server

import (
	"net/http"
	"testing"
	"tokamak/contract"
)

func TestOutcomeRouteAuthority(t *testing.T) {
	for _, c := range []struct{ method, path, permission string }{
		{http.MethodPost, "/v1/outcomes", "org.outcomes.report"},
		{http.MethodGet, "/v1/outcomes", ""},
		{http.MethodPost, "/v1/outcomes/123/verify", "org.outcomes.verify"},
		{http.MethodPost, "/v1/workload-runs", "org.outcomes.report"},
		{http.MethodPost, "/v1/workload-runs/abc/end", "org.outcomes.report"},
		{http.MethodGet, "/v1/workload-runs/abc", ""},
	} {
		p, ok := matchRoutePolicy(c.method, c.path)
		if !ok || p.Public || p.Permission != c.permission || p.ScopeKind != contract.ScopeOrg || p.ScopeSource != contract.ScopeStatic || p.Service != contract.ServiceCore {
			t.Errorf("%s %s: unexpected policy %+v", c.method, c.path, p)
		}
	}
}

func TestGitHubWebhookPublicExceptionIsExact(t *testing.T) {
	for _, c := range []struct {
		method, path string
		public       bool
	}{
		{"POST", "/v1/integrations/github/webhook", true}, {"GET", "/v1/integrations/github/webhook", false},
		{"POST", "/v1/integrations/github/webhook/extra", false}, {"POST", "/v1/integrations/github", false},
	} {
		p, ok := matchRoutePolicy(c.method, c.path)
		if !ok || p.Public != c.public {
			t.Fatalf("%s %s: %+v", c.method, c.path, p)
		}
	}
}

func TestUnknownOutcomeMutationsDoNotInheritReportAuthority(t *testing.T) {
	for _, path := range []string{"/v1/outcomes/123/archive", "/v1/outcomes/123/nested/verify", "/v1/workload-runs/abc/archive", "/v1/workload-runs/abc/nested/end"} {
		p, ok := matchRoutePolicy(http.MethodPost, path)
		if ok && (p.Permission == "org.outcomes.report" || p.Permission == "org.outcomes.verify") {
			t.Errorf("unknown mutation %s inherited outcome authority: %+v", path, p)
		}
	}
}
