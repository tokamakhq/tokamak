package usage

import (
	"net/http"
	"strings"
	"testing"
)

// The agent dimension and filter are accepted on the caller-facing
// surfaces, validated as identities rather than labels, bounded to the
// fact-table window, and refused where the surface does not offer them.
func TestAgentFilterAndDimension(t *testing.T) {
	repo := &recordingAnalyticsRepo{}
	h := newAnalyticsTestHandler(repo, nil, nil)

	c, rec := analyticsContext("/v1/usage/me/analytics/summary?agent_id=codex", 9, 0, nil)
	h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusOK || repo.lastQuery == nil || repo.lastQuery.Scope.AgentID != "codex" {
		t.Fatalf("agent filter must narrow the scope: code=%d query=%+v", rec.Code, repo.lastQuery)
	}

	c, rec = analyticsContext("/v1/usage/me/analytics/summary?agent_id=none", 9, 0, nil)
	h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusOK || repo.lastQuery.Scope.AgentID != "none" {
		t.Fatalf("'none' must select unassigned rows: code=%d query=%+v", rec.Code, repo.lastQuery)
	}

	c, rec = analyticsContext("/v1/usage/me/analytics/summary?agent_id=Support%20assistant", 9, 0, nil)
	h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a display label is not an identity; want 400, got %d (%s)", rec.Code, rec.Body.String())
	}

	c, rec = analyticsContext("/v1/usage/me/analytics/breakdown?by=agent", 9, 0, nil)
	h.AnalyticsBreakdown(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("breakdown by agent must be available on the me surface, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Fact-table reads carry the raw-scan window bound, on the dimension and
	// on the filter alike.
	c, rec = analyticsContext("/v1/usage/me/analytics/breakdown?by=agent&start_date=2026-01-01&end_date=2026-06-30", 9, 0, nil)
	h.AnalyticsBreakdown(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "agent") {
		t.Fatalf("a long window on the agent dimension must be refused, got %d (%s)", rec.Code, rec.Body.String())
	}
	c, rec = analyticsContext("/v1/usage/me/analytics/summary?agent_id=codex&start_date=2026-01-01&end_date=2026-06-30", 9, 0, nil)
	h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a long window with an agent filter must be refused, got %d (%s)", rec.Code, rec.Body.String())
	}

	// The org-admin surface honours it inside the organization scope.
	c, rec = analyticsContext("/v1/admin/active-org/usage/analytics/summary?agent_id=custom:0123456789abcdef", 9, 42, nil)
	h.AnalyticsSummary(h.OrgAdminAnalyticsSurface())(c)
	if rec.Code != http.StatusOK || repo.lastQuery.Scope.OrganizationID == nil || *repo.lastQuery.Scope.OrganizationID != 42 || repo.lastQuery.Scope.AgentID != "custom:0123456789abcdef" {
		t.Fatalf("org surface must keep the org scope with the agent filter: code=%d query=%+v", rec.Code, repo.lastQuery)
	}

	// The platform surface stops at cross-organization aggregates.
	c, rec = analyticsContext("/v1/admin/analytics/summary?agent_id=codex", 9, 0, nil)
	h.AnalyticsSummary(h.PlatformAnalyticsSurface())(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("platform surface must refuse the agent filter, got %d", rec.Code)
	}
	c, rec = analyticsContext("/v1/admin/analytics/breakdown?by=agent", 9, 0, nil)
	h.AnalyticsBreakdown(h.PlatformAnalyticsSurface())(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("platform surface must refuse the agent dimension, got %d", rec.Code)
	}
}
