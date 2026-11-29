package tokenusage

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// analyticsFakeRepo records the windows it was asked for and answers with
// canned totals so the service arithmetic can be checked without a database.
type analyticsFakeRepo struct {
	Repository
	windows     []AnalyticsQuery
	reliability AnalyticsReliability
}

func (f *analyticsFakeRepo) GetAnalyticsTotals(_ context.Context, q AnalyticsQuery) (AnalyticsTotals, error) {
	f.windows = append(f.windows, q)
	return AnalyticsTotals{RequestCount: int64(len(f.windows))}, nil
}

func (f *analyticsFakeRepo) GetActivityPoints(context.Context, ActivityFilter) ([]ActivityPoint, error) {
	return nil, nil
}

func (f *analyticsFakeRepo) GetAnalyticsGroupedSeries(context.Context, AnalyticsQuery, ActivityGranularity, BreakdownDimension, int) ([]GroupedSeriesPoint, error) {
	return nil, nil
}

func (f *analyticsFakeRepo) GetAnalyticsBreakdown(context.Context, AnalyticsQuery, BreakdownDimension, BreakdownSort, int, int) ([]BreakdownRow, int64, error) {
	return nil, 0, nil
}

func (f *analyticsFakeRepo) GetAnalyticsReliability(context.Context, AnalyticsQuery) (AnalyticsReliability, error) {
	return f.reliability, nil
}

func (f *analyticsFakeRepo) GetAnalyticsCostToServe(context.Context, AnalyticsQuery) (AnalyticsCostToServe, error) {
	return AnalyticsCostToServe{}, nil
}
func (f *analyticsFakeRepo) GetDailyExportRows(context.Context, AnalyticsQuery, int) ([]DailyExportRow, error) {
	return nil, nil
}

func TestParseBreakdownDimension_WorkloadClass(t *testing.T) {
	d, ok := ParseBreakdownDimension("workload_class")
	if !ok || d != BreakdownWorkloadClass {
		t.Fatalf("workload_class must parse, got %q %v", d, ok)
	}
}

func (f *analyticsFakeRepo) GetAnalyticsReliabilitySeries(context.Context, AnalyticsQuery, ActivityGranularity) ([]ReliabilityPoint, error) {
	return nil, nil
}

func TestDefaultAnalyticsGranularity(t *testing.T) {
	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		span time.Duration
		want ActivityGranularity
	}{
		{6 * time.Hour, Activity5Min},
		{48 * time.Hour, Activity5Min},
		{49 * time.Hour, ActivityHour},
		{14 * 24 * time.Hour, ActivityHour},
		{15 * 24 * time.Hour, ActivityDay},
		{90 * 24 * time.Hour, ActivityDay},
	}
	for _, tc := range cases {
		if got := DefaultAnalyticsGranularity(base, base.Add(tc.span)); got != tc.want {
			t.Fatalf("%v: got %q, want %q", tc.span, got, tc.want)
		}
	}
}

func TestMaxAnalyticsSpanBoundsFineBuckets(t *testing.T) {
	if MaxAnalyticsSpan(Activity5Min) != 31*24*time.Hour {
		t.Fatal("5min buckets must be capped to a month")
	}
	if MaxAnalyticsSpan(ActivityHour) != 366*24*time.Hour || MaxAnalyticsSpan(ActivityDay) != 366*24*time.Hour {
		t.Fatal("hour and day buckets share the API's year-long ceiling")
	}
}

func TestPreviousWindowIsAdjacentAndEqualLength(t *testing.T) {
	// A seven-day date-only selection: half-open.
	start := time.Date(2026, 8, 27, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC)
	ps, pe := PreviousWindow(start, end)
	if !pe.Equal(start) {
		t.Fatalf("previous window must end at the current window start, got %v", pe)
	}
	if !ps.Equal(time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("previous window must start seven whole days earlier, got %v", ps)
	}
	if pe.Sub(ps) != end.Sub(start) {
		t.Fatalf("previous window must be as long as the window, got %v", pe.Sub(ps))
	}
}

func TestGetAnalyticsSummaryAsksForBothWindows(t *testing.T) {
	repo := &analyticsFakeRepo{}
	svc := NewService(repo)
	org := uint(5)
	start := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	end := start.Add(3 * 24 * time.Hour)

	out, err := svc.GetAnalyticsSummary(context.Background(), AnalyticsQuery{
		Scope: AnalyticsScope{OrganizationID: &org, Model: "vendor/alpha"}, StartDate: start, EndDate: end,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.windows) != 2 {
		t.Fatalf("expected the current and previous windows, got %d queries", len(repo.windows))
	}
	if !repo.windows[1].EndDate.Equal(start) || !repo.windows[1].StartDate.Equal(start.Add(-3*24*time.Hour)) {
		t.Fatalf("previous query window wrong: %+v", repo.windows[1])
	}
	for _, w := range repo.windows {
		if w.Scope.OrganizationID == nil || *w.Scope.OrganizationID != 5 || w.Scope.Model != "vendor/alpha" {
			t.Fatalf("scope must be carried into both windows, got %+v", w.Scope)
		}
	}
	if out.Current.RequestCount != 1 || out.Previous.RequestCount != 2 {
		t.Fatalf("current/previous mapped in the wrong order: %+v", out)
	}
	if !out.PreviousPeriod.EndDate.Equal(out.Period.StartDate) {
		t.Fatalf("periods must be adjacent without overlap: %+v", out)
	}
}

func TestGetAnalyticsReliabilityDerivesRateAndNeverReturnsNil(t *testing.T) {
	repo := &analyticsFakeRepo{reliability: AnalyticsReliability{RequestCount: 8, ErrorCount: 2}}
	svc := NewService(repo)
	out, err := svc.GetAnalyticsReliability(context.Background(), AnalyticsQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if out.ErrorRate != 0.25 {
		t.Fatalf("error rate = %v, want 0.25", out.ErrorRate)
	}
	if out.Errors == nil {
		t.Fatal("errors must serialise as an empty array")
	}

	repo.reliability = AnalyticsReliability{}
	out, err = svc.GetAnalyticsReliability(context.Background(), AnalyticsQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if out.ErrorRate != 0 {
		t.Fatalf("no requests must mean a zero rate, not a division by zero: %v", out.ErrorRate)
	}
}

func TestGetAnalyticsSeriesAndBreakdownAreNilSafe(t *testing.T) {
	svc := NewService(&analyticsFakeRepo{})
	series, err := svc.GetAnalyticsSeries(context.Background(), AnalyticsQuery{}, ActivityDay, BreakdownModel, 5)
	if err != nil {
		t.Fatal(err)
	}
	if series.Points == nil || series.Groups == nil || series.GroupBy != BreakdownModel || series.Granularity != ActivityDay {
		t.Fatalf("series must carry granularity, group_by and empty arrays: %+v", series)
	}
	ungrouped, err := svc.GetAnalyticsSeries(context.Background(), AnalyticsQuery{}, ActivityHour, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if ungrouped.Groups != nil || ungrouped.GroupBy != "" {
		t.Fatalf("ungrouped series must omit groups: %+v", ungrouped)
	}
	page, err := svc.GetAnalyticsBreakdown(context.Background(), AnalyticsQuery{}, BreakdownUser, BreakdownSortCost, 25, 50)
	if err != nil {
		t.Fatal(err)
	}
	if page.Rows == nil || page.Dimension != BreakdownUser || page.Limit != 25 || page.Offset != 50 {
		t.Fatalf("breakdown page must echo its paging and never carry a nil rows: %+v", page)
	}
}

func TestDayAligned(t *testing.T) {
	mid := time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		start, end time.Time
		want       bool
	}{
		{mid, mid.Add(48 * time.Hour), true},                      // exclusive midnight end
		{mid, mid.Add(48*time.Hour - time.Second), false},         // inclusive 23:59:59 end
		{mid, mid.Add(36 * time.Hour), false},                     // noon end
		{mid.Add(12 * time.Hour), mid.Add(48 * time.Hour), false}, // noon start
	}
	for _, tc := range cases {
		if got := DayAligned(tc.start, tc.end); got != tc.want {
			t.Fatalf("DayAligned(%v, %v) = %v, want %v", tc.start, tc.end, got, tc.want)
		}
	}
}

func TestParseBreakdownVocabulary(t *testing.T) {
	for _, raw := range []string{"model", "provider", "api_key", "user", "team", "organization"} {
		if _, ok := ParseBreakdownDimension(raw); !ok {
			t.Fatalf("%q must parse", raw)
		}
	}
	if _, ok := ParseBreakdownDimension("apikey"); ok {
		t.Fatal("unknown dimension must be refused")
	}
	if s, ok := ParseBreakdownSort(""); !ok || s != BreakdownSortTokens {
		t.Fatal("empty sort defaults to tokens")
	}
	if _, ok := ParseBreakdownSort("name"); ok {
		t.Fatal("unknown sort must be refused")
	}
}

func TestAnalyticsTotalsMoneyIsDecimal(t *testing.T) {
	// A compile-time reminder more than a test: cost stays a decimal so the
	// JSON carries a string, never a float (billing R12 wire rule).
	var totals AnalyticsTotals
	totals.EstimatedCostUSD = decimal.RequireFromString("0.000123")
	if totals.EstimatedCostUSD.String() != "0.000123" {
		t.Fatal("decimal round-trip")
	}
}
