package usage

import (
	"context"
	"net/http"
	"testing"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/toolinsights"
)

type fakeToolReader struct{ q tokenusage.AnalyticsQuery }

func (f *fakeToolReader) Report(_ context.Context, q tokenusage.AnalyticsQuery) (*toolinsights.Report, error) {
	f.q = q
	return &toolinsights.Report{}, nil
}
func TestToolSurfaceUsesExistingScopeAndWindowPolicy(t *testing.T) {
	f := &fakeToolReader{}
	h := NewUsageHandler(tokenusage.NewService(stubTokenUsageRepo{}), nil, nil, stubOrgDirectory{defaultID: 1}, nil, nil, f, nil, nil, nil)
	c, w := valueRequest("/?start_date=2026-09-01&end_date=2026-09-30&organization_id=6")
	h.AnalyticsTools(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusOK || f.q.Scope.OrganizationID == nil || *f.q.Scope.OrganizationID != 6 {
		t.Fatalf("scope lost: %d %+v %s", w.Code, f.q, w.Body.String())
	}
	c, w = valueRequest("/?start_date=2026-01-01&end_date=2026-09-30")
	h.AnalyticsTools(h.PlatformAnalyticsSurface())(c)
	if w.Code != 400 {
		t.Fatal("unbounded raw query accepted")
	}
	c, w = valueRequest("/")
	h.AnalyticsTools(h.MeAnalyticsSurface())(c)
	if w.Code != 401 {
		t.Fatalf("anonymous personal scope accepted: %d", w.Code)
	}
}
