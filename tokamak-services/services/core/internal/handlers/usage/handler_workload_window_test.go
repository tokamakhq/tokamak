package usage

import (
	"net/http"
	"testing"

	"tokamak/core/internal/domain/tokenusage"
)

// The workload-class dimension reads the raw fact table, so it carries the
// raw-table window cap; the rollup dimensions do not, on the same window.
func TestWorkloadClassDimensionIsWindowCapped(t *testing.T) {
	h := newScopedTestHandler(stubOrgDirectory{defaultID: 1})
	// Wider than the raw-table cap, inside the 366-day range check every route applies.
	wide := "start_date=2026-01-01&end_date=2026-08-31"
	narrow := "start_date=2026-09-01&end_date=2026-09-07"

	cases := []struct {
		name  string
		query string
		want  int
	}{
		{"breakdown by workload_class, wide", "by=workload_class&" + wide, http.StatusBadRequest},
		{"breakdown by workload_class, narrow", "by=workload_class&" + narrow, http.StatusOK},
		{"breakdown by model, wide", "by=model&" + wide, http.StatusOK},
		{"series grouped by workload_class, wide", "group_by=workload_class&granularity=day&" + wide, http.StatusBadRequest},
		{"series grouped by model, wide", "group_by=model&granularity=day&" + wide, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := testContext(1, nil)
			c.Request.URL.RawQuery = tc.query
			if len(tc.query) > 3 && tc.query[:3] == "by=" {
				h.AnalyticsBreakdown(h.OrgAdminAnalyticsSurface())(c)
			} else {
				h.AnalyticsSeries(h.OrgAdminAnalyticsSurface())(c)
			}
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusBadRequest && !contains(rec.Body.String(), string(tokenusage.BreakdownWorkloadClass)) {
				t.Errorf("the refusal must name the dimension: %s", rec.Body.String())
			}
		})
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
