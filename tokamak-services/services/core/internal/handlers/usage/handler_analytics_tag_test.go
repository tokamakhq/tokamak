package usage

import (
	"net/http"
	"strings"
	"testing"
)

// The tag filter (X-Tokamak-Tag) narrows inside every surface that
// offers the tag dimension, normalises like ingest, is bounded to the
// fact-table window, and is refused where the data carries no tags.
func TestTagFilter(t *testing.T) {
	repo := &recordingAnalyticsRepo{}
	h := newAnalyticsTestHandler(repo, nil, nil)

	c, rec := analyticsContext("/v1/usage/me/analytics/summary?tag=exp-42", 9, 0, nil)
	h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusOK || repo.lastQuery == nil || repo.lastQuery.Scope.Tag != "exp-42" || repo.lastQuery.Scope.UserID != "9" {
		t.Fatalf("tag filter must narrow the caller's scope: code=%d query=%+v", rec.Code, repo.lastQuery)
	}

	// Normalised exactly as ingest stored it.
	c, rec = analyticsContext("/v1/usage/me/analytics/summary?tag=%20Task:Pick-And-Place%20", 9, 0, nil)
	h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusOK || repo.lastQuery.Scope.Tag != "task:pick-and-place" {
		t.Fatalf("tag must be lower-cased and trimmed: code=%d query=%+v", rec.Code, repo.lastQuery)
	}

	c, rec = analyticsContext("/v1/usage/me/analytics/summary?tag=none", 9, 0, nil)
	h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusOK || repo.lastQuery.Scope.Tag != "none" {
		t.Fatalf("'none' must select untagged rows: code=%d query=%+v", rec.Code, repo.lastQuery)
	}

	for _, bad := range []string{"exp%2042", "-leading", "a,b", strings.Repeat("x", 65)} {
		c, rec = analyticsContext("/v1/usage/me/analytics/summary?tag="+bad, 9, 0, nil)
		h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "tag must be") {
			t.Fatalf("tag %q is not a tag; want 400, got %d (%s)", bad, rec.Code, rec.Body.String())
		}
	}

	// A fact-table read: the long window is refused for the filter as it is
	// for the dimension.
	c, rec = analyticsContext("/v1/usage/me/analytics/summary?tag=exp-42&start_date=2026-01-01&end_date=2026-06-30", 9, 0, nil)
	h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "tag") {
		t.Fatalf("a long window with a tag filter must be refused, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Org, team-scoped and platform surfaces keep their own scope.
	c, rec = analyticsContext("/v1/admin/active-org/usage/analytics/breakdown?by=model&tag=exp-42", 9, 42, nil)
	h.AnalyticsBreakdown(h.OrgAdminAnalyticsSurface())(c)
	if rec.Code != http.StatusOK || repo.lastQuery.Scope.OrganizationID == nil || *repo.lastQuery.Scope.OrganizationID != 42 || repo.lastQuery.Scope.Tag != "exp-42" {
		t.Fatalf("org surface must keep the org scope with the tag filter: code=%d query=%+v", rec.Code, repo.lastQuery)
	}
	c, rec = analyticsContext("/v1/admin/analytics/summary?tag=exp-42", 9, 0, nil)
	h.AnalyticsSummary(h.PlatformAnalyticsSurface())(c)
	if rec.Code != http.StatusOK || repo.lastQuery.Scope.Tag != "exp-42" {
		t.Fatalf("platform surface offers the tag dimension, so it honours the tag filter: code=%d query=%+v", rec.Code, repo.lastQuery)
	}

	// The insights surface has no tag dimension and refuses the filter.
	c, rec = analyticsContext("/v1/usage/me/insights/summary?tag=exp-42", 9, 42, nil)
	h.AnalyticsSummary(h.MeInsightsSurface())(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("me-insights must refuse the tag filter, got %d (%s)", rec.Code, rec.Body.String())
	}
	// Client sessions come from telemetry, which carries no request tags.
	c, rec = analyticsContext("/v1/admin/active-org/usage/analytics/sessions/members?tag=exp-42", 9, 42, nil)
	h.SessionsMembers(h.OrgAdminAnalyticsSurface())(c)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "tag") {
		t.Fatalf("sessions must refuse the tag filter, got %d (%s)", rec.Code, rec.Body.String())
	}
}
