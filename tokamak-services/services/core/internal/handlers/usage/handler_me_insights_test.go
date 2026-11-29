package usage

import (
	"net/http"
	"testing"

	"tokamak/core/internal/domain/insightsummary"
	"tokamak/core/internal/domain/organization"
)

// The me-insights surface is the one member-facing Insights mount: the scope
// is the caller inside their active organization, whatever the query says.
func TestMeInsightsSurfacePinsCallerAndActiveOrg(t *testing.T) {
	on := map[uint]map[string]bool{6: {organization.FeatureInsights: true, organization.FeatureInsightsPromptSummaries: true}, 7: {}}
	sum := &fakeSummaryReader{enabled: true}
	reader := &peopleReader{}
	h := insightsHandler(reader, sum, on)

	// The digest is the caller's member digest; no user_id is needed or read.
	c, w := analyticsContext("/?"+window+"&tz_offset=420", 23, 6, nil)
	h.ActivityDigest(h.MeInsightsSurface())(c)
	if w.Code != http.StatusOK || sum.req.ScopeKind != insightsummary.ScopeMember || sum.req.ScopeID != 23 || sum.req.OrganizationID != 6 || sum.req.TZOffsetMinutes != 420 {
		t.Fatalf("member digest: %d %+v %s", w.Code, sum.req, w.Body.String())
	}
	// The sessions list carries the same pin: user 23 in organization 6.
	c, w = analyticsContext("/?"+window, 23, 6, nil)
	h.SessionsList(h.MeInsightsSurface())(c)
	if w.Code != http.StatusOK || reader.q.Scope.UserID != "23" || reader.q.Scope.OrganizationID == nil || *reader.q.Scope.OrganizationID != 6 {
		t.Fatalf("sessions scope: %d %+v %s", w.Code, reader.q.Scope, w.Body.String())
	}
	// A user_id or team_id filter is not this surface's to honour: refused,
	// never silently replaced by the caller's own id.
	for _, bad := range []string{"user_id=99", "team_id=5"} {
		c, w = analyticsContext("/?"+window+"&"+bad, 23, 6, nil)
		h.SessionsList(h.MeInsightsSurface())(c)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s accepted on the me-insights surface: %d %s", bad, w.Code, w.Body.String())
		}
	}
	// The organization's Insights switch still applies to the member's own view.
	c, w = analyticsContext("/?"+window, 23, 7, nil)
	h.SessionsList(h.MeInsightsSurface())(c)
	if w.Code != http.StatusForbidden {
		t.Fatalf("insights-off organization answered: %d %s", w.Code, w.Body.String())
	}
	// No active organization: nothing to scope to.
	c, w = analyticsContext("/?"+window, 23, 0, nil)
	h.SessionsList(h.MeInsightsSurface())(c)
	if w.Code != http.StatusForbidden {
		t.Fatalf("no active organization answered: %d %s", w.Code, w.Body.String())
	}
	// Anonymous: 401 before anything else.
	c, w = valueRequest("/?" + window)
	h.SessionsList(h.MeInsightsSurface())(c)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous answered: %d", w.Code)
	}
}
