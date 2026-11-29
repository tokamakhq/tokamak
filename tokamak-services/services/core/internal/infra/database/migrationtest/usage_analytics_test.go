package migrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
)

func uintPtr(v uint) *uint { return &v }
func intPtr(v int) *int    { return &v }

// TestUsageAnalyticsQueries exercises the analytics A10 repository family
// against a real schema at HEAD: rollup-backed totals (both table choices),
// breakdowns with label joins and sentinel normalisation, the grouped series,
// the raw-table reliability aggregate and series, and the scope predicates
// on the generalised v2 readers. The fixture is two organizations, one team,
// three users and one key, so every level has something to contain.
func TestUsageAnalyticsQueries(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	// Label joins read core-owned entities; seed the rows the labels come from.
	for _, stmt := range []string{
		`INSERT INTO organizations (id, public_id, name, slug) VALUES (5, 'org_acme', 'Acme', 'acme'), (6, 'org_globex', 'Globex', 'globex')`,
		`INSERT INTO users (id, issuer, subject, email) VALUES (9, 't', 'u9', 'a@acme.test'), (10, 't', 'u10', 'b@acme.test'), (20, 't', 'u20', 'c@globex.test')`,
		`INSERT INTO teams (id, public_id, organization_id, name, slug, kind_id) VALUES (3, 'team_platform', 5, 'Platform', 'platform', (SELECT id FROM team_kinds WHERE key = 'team' AND organization_id IS NULL))`,
	} {
		_, err := h.DB.Exec(stmt)
		require.NoError(t, err, stmt)
	}

	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	repo := tokenusagerepo.NewTokenUsageGormRepository(gdb)
	ctx := context.Background()

	day := time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC)
	base := day.Add(9 * time.Hour)
	org5, org6 := int64(5), int64(6)
	team3 := int64(3)
	keyA := "a3f1c5d2-8b4e-4f6a-9c7d-1e2f3a4b5c6d"
	upstreamErr := "upstream_error"

	rows := []*tokenusage.TokenUsage{
		// u9 on team 3 with key A: two rows in different 5-minute buckets.
		{UserID: "9", OrganizationID: &org5, TeamID: &team3, APIKeyID: &keyA, Model: "vendor/alpha", Provider: "prov-a",
			PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, EstimatedCostUSD: decimal.NewFromFloat(0.10),
			DurationMS: intPtr(120), TimeToFirstTokenMS: intPtr(40), RequestID: strPtr("an_1"), Source: "proxy", CreatedAt: base},
		{UserID: "9", OrganizationID: &org5, TeamID: &team3, APIKeyID: &keyA, Model: "vendor/alpha", Provider: "prov-a",
			PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30, EstimatedCostUSD: decimal.NewFromFloat(0.20),
			DurationMS: intPtr(200), TimeToFirstTokenMS: intPtr(60), RequestID: strPtr("an_2"), Source: "proxy", CreatedAt: base.Add(time.Hour)},
		// u9, no team, no key: a failure row (zero tokens, an error class).
		{UserID: "9", OrganizationID: &org5, Model: "vendor/beta", Provider: "prov-b", ErrorClass: &upstreamErr,
			DurationMS: intPtr(900), RequestID: strPtr("an_3"), Source: "proxy", CreatedAt: base.Add(2 * time.Hour)},
		// u10, no team, no key.
		{UserID: "10", OrganizationID: &org5, Model: "vendor/alpha", Provider: "prov-a",
			PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150, EstimatedCostUSD: decimal.NewFromFloat(1.0),
			DurationMS: intPtr(300), RequestID: strPtr("an_4"), Source: "proxy", CreatedAt: base.Add(3 * time.Hour)},
		// Another organization entirely: invisible to every org-5 query.
		{UserID: "20", OrganizationID: &org6, Model: "vendor/alpha", Provider: "prov-a",
			PromptTokens: 999, CompletionTokens: 999, TotalTokens: 1998, EstimatedCostUSD: decimal.NewFromFloat(5.0),
			RequestID: strPtr("an_5"), Source: "proxy", CreatedAt: base},
		// The next day, so the daily series has two buckets.
		{UserID: "9", OrganizationID: &org5, TeamID: &team3, APIKeyID: &keyA, Model: "vendor/alpha", Provider: "prov-a",
			PromptTokens: 30, CompletionTokens: 15, TotalTokens: 45, EstimatedCostUSD: decimal.NewFromFloat(0.30),
			DurationMS: intPtr(100), RequestID: strPtr("an_6"), Source: "proxy", CreatedAt: base.Add(24 * time.Hour)},
		// Half an hour into the THIRD day: just past the two-day window's exclusive
		// midnight edge. A daily-bucket reader that admitted the whole third day
		// would count it; the window ending at that midnight must not.
		{UserID: "10", OrganizationID: &org5, Model: "vendor/alpha", Provider: "prov-a",
			PromptTokens: 1000, CompletionTokens: 1000, TotalTokens: 2000, EstimatedCostUSD: decimal.NewFromFloat(9.0),
			RequestID: strPtr("an_7"), Source: "proxy", CreatedAt: day.Add(48*time.Hour + 30*time.Minute)},
	}
	inserted, err := repo.CreateBatchWithRollups(ctx, rows)
	require.NoError(t, err)
	require.Equal(t, int64(7), inserted)

	// Two full days, day-aligned: the daily rollup answers this.
	windowA := tokenusage.AnalyticsQuery{StartDate: day, EndDate: day.Add(48 * time.Hour)}
	// Ninety minutes inside one day: the 5-minute rollup answers this.
	windowB := tokenusage.AnalyticsQuery{StartDate: base.Add(-30 * time.Minute), EndDate: base.Add(90 * time.Minute)}
	scoped := func(q tokenusage.AnalyticsQuery, s tokenusage.AnalyticsScope) tokenusage.AnalyticsQuery {
		q.Scope = s
		return q
	}
	orgScope := tokenusage.AnalyticsScope{OrganizationID: uintPtr(5)}

	t.Run("totals", func(t *testing.T) {
		org, err := repo.GetAnalyticsTotals(ctx, scoped(windowA, orgScope))
		require.NoError(t, err)
		require.Equal(t, int64(5), org.RequestCount)
		require.Equal(t, int64(240), org.TotalTokens)
		require.True(t, org.EstimatedCostUSD.Equal(decimal.NewFromFloat(1.6)), "cost %s", org.EstimatedCostUSD)
		require.Equal(t, int64(2), org.ActiveUsers)
		require.Equal(t, int64(1), org.ActiveKeys, "the unattributed sentinel is not a key")
		require.Equal(t, int64(2), org.ActiveModels)

		intraDay, err := repo.GetAnalyticsTotals(ctx, scoped(windowB, orgScope))
		require.NoError(t, err)
		require.Equal(t, int64(2), intraDay.RequestCount, "5-minute rollup bounds the intra-day window exactly")
		require.Equal(t, int64(45), intraDay.TotalTokens)

		// A long window that is NOT day-aligned must not be answered with whole
		// days: from 10:30 on day one, the 09:00 and 10:00 rows are outside.
		partial, err := repo.GetAnalyticsTotals(ctx, scoped(tokenusage.AnalyticsQuery{
			StartDate: base.Add(90 * time.Minute), EndDate: day.Add(4*24*time.Hour + 12*time.Hour),
		}, orgScope))
		require.NoError(t, err)
		require.Equal(t, int64(4), partial.RequestCount, "noon-to-noon windows are exact to the 5-minute bucket")
		require.Equal(t, int64(2195), partial.TotalTokens)

		// An inclusive end at the last second of day two is the same window as an
		// exclusive end at the following midnight.
		lastSecond, err := repo.GetAnalyticsTotals(ctx, scoped(tokenusage.AnalyticsQuery{
			StartDate: day, EndDate: day.Add(48*time.Hour - time.Second),
		}, orgScope))
		require.NoError(t, err)
		require.Equal(t, org.RequestCount, lastSecond.RequestCount)

		// Bucket overlap at the edges: a window ending exactly at 09:00 does not
		// take the 09:00–09:05 bucket; one starting at 09:03 does.
		before, err := repo.GetAnalyticsTotals(ctx, scoped(tokenusage.AnalyticsQuery{
			StartDate: base.Add(-time.Hour), EndDate: base,
		}, orgScope))
		require.NoError(t, err)
		require.Equal(t, int64(0), before.RequestCount, "a bucket stamped at the end instant belongs to the next window")
		into, err := repo.GetAnalyticsTotals(ctx, scoped(tokenusage.AnalyticsQuery{
			StartDate: base.Add(3 * time.Minute), EndDate: base.Add(30 * time.Minute),
		}, orgScope))
		require.NoError(t, err)
		require.Equal(t, int64(0), into.RequestCount, "requests before the exact start instant are excluded, even in an overlapping bucket")

		platform, err := repo.GetAnalyticsTotals(ctx, windowA)
		require.NoError(t, err)
		require.Equal(t, int64(6), platform.RequestCount)
		require.Equal(t, int64(3), platform.ActiveUsers)

		teamOnly, err := repo.GetAnalyticsTotals(ctx, scoped(windowA, tokenusage.AnalyticsScope{OrganizationID: uintPtr(5), TeamID: uintPtr(3)}))
		require.NoError(t, err)
		require.Equal(t, int64(3), teamOnly.RequestCount)
		require.Equal(t, int64(90), teamOnly.TotalTokens)

		noTeam, err := repo.GetAnalyticsTotals(ctx, scoped(windowA, tokenusage.AnalyticsScope{OrganizationID: uintPtr(5), TeamID: uintPtr(0)}))
		require.NoError(t, err)
		require.Equal(t, int64(2), noTeam.RequestCount, "team 'none' selects the sentinel rows")

		noKey, err := repo.GetAnalyticsTotals(ctx, scoped(windowA, tokenusage.AnalyticsScope{OrganizationID: uintPtr(5), APIKeyID: tokenusage.KeyFilterUnattributed}))
		require.NoError(t, err)
		require.Equal(t, int64(150), noKey.TotalTokens)

		oneUser, err := repo.GetAnalyticsTotals(ctx, scoped(windowA, tokenusage.AnalyticsScope{OrganizationID: uintPtr(5), UserID: "10"}))
		require.NoError(t, err)
		require.Equal(t, int64(1), oneUser.RequestCount)

		empty, err := repo.GetAnalyticsTotals(ctx, scoped(windowA, tokenusage.AnalyticsScope{OrganizationID: uintPtr(77)}))
		require.NoError(t, err)
		require.Equal(t, int64(0), empty.RequestCount)
		require.True(t, empty.EstimatedCostUSD.IsZero())
	})

	t.Run("breakdown", func(t *testing.T) {
		byUser, total, err := repo.GetAnalyticsBreakdown(ctx, scoped(windowA, orgScope), tokenusage.BreakdownUser, tokenusage.BreakdownSortTokens, 25, 0)
		require.NoError(t, err)
		require.Equal(t, int64(2), total)
		require.Len(t, byUser, 2)
		require.Equal(t, "10", byUser[0].Key)
		require.Equal(t, "b@acme.test", byUser[0].Label, "member rows carry the email from core's users table")
		require.Equal(t, int64(150), byUser[0].TotalTokens)
		require.Equal(t, "9", byUser[1].Key)
		require.Equal(t, "a@acme.test", byUser[1].Label)
		require.Equal(t, int64(4), byUser[1].RequestCount)

		byRequests, _, err := repo.GetAnalyticsBreakdown(ctx, scoped(windowA, orgScope), tokenusage.BreakdownUser, tokenusage.BreakdownSortRequests, 25, 0)
		require.NoError(t, err)
		require.Equal(t, "9", byRequests[0].Key, "sort=requests flips the order")

		page, total, err := repo.GetAnalyticsBreakdown(ctx, scoped(windowA, orgScope), tokenusage.BreakdownUser, tokenusage.BreakdownSortTokens, 1, 1)
		require.NoError(t, err)
		require.Equal(t, int64(2), total, "total counts distinct keys regardless of the page")
		require.Len(t, page, 1)
		require.Equal(t, "9", page[0].Key)

		byTeam, _, err := repo.GetAnalyticsBreakdown(ctx, scoped(windowA, orgScope), tokenusage.BreakdownTeam, tokenusage.BreakdownSortTokens, 25, 0)
		require.NoError(t, err)
		require.Len(t, byTeam, 2)
		require.Equal(t, tokenusage.UnattributedBreakdownKey, byTeam[0].Key, "team 0 reads as 'none'")
		require.Equal(t, "", byTeam[0].Label)
		require.Equal(t, "3", byTeam[1].Key)
		require.Equal(t, "Platform", byTeam[1].Label)
		require.Equal(t, int64(90), byTeam[1].TotalTokens)

		byKey, _, err := repo.GetAnalyticsBreakdown(ctx, scoped(windowA, orgScope), tokenusage.BreakdownAPIKey, tokenusage.BreakdownSortCost, 25, 0)
		require.NoError(t, err)
		require.Len(t, byKey, 2)
		require.Equal(t, tokenusage.UnattributedBreakdownKey, byKey[0].Key, "sentinel key reads as 'none'; it carries the higher cost")
		require.Equal(t, keyA, byKey[1].Key)

		byOrg, _, err := repo.GetAnalyticsBreakdown(ctx, windowA, tokenusage.BreakdownOrganization, tokenusage.BreakdownSortTokens, 25, 0)
		require.NoError(t, err)
		require.Len(t, byOrg, 2)
		require.Equal(t, "6", byOrg[0].Key)
		require.Equal(t, "Globex", byOrg[0].Label)
		require.Equal(t, "5", byOrg[1].Key)
		require.Equal(t, "Acme", byOrg[1].Label)
		require.Equal(t, day.Add(24*time.Hour), byOrg[1].LastActiveAt.UTC(), "last_active_at is the newest bucket")

		byModel, _, err := repo.GetAnalyticsBreakdown(ctx, scoped(windowA, orgScope), tokenusage.BreakdownModel, tokenusage.BreakdownSortTokens, 25, 0)
		require.NoError(t, err)
		require.Equal(t, "vendor/alpha", byModel[0].Key)
		require.Equal(t, int64(240), byModel[0].TotalTokens)
		require.Equal(t, "vendor/beta", byModel[1].Key)
		require.Equal(t, int64(1), byModel[1].RequestCount)
	})

	t.Run("grouped series", func(t *testing.T) {
		groups, err := repo.GetAnalyticsGroupedSeries(ctx, scoped(windowA, orgScope), tokenusage.ActivityDay, tokenusage.BreakdownModel, 1)
		require.NoError(t, err)
		require.Len(t, groups, 2, "top-1 model over two daily buckets")
		for _, g := range groups {
			require.Equal(t, "vendor/alpha", g.Key)
		}
		require.Equal(t, int64(195), groups[0].TotalTokens)
		require.Equal(t, int64(45), groups[1].TotalTokens)

		hourly, err := repo.GetAnalyticsGroupedSeries(ctx, scoped(windowB, orgScope), tokenusage.ActivityHour, tokenusage.BreakdownTeam, 5)
		require.NoError(t, err)
		require.Len(t, hourly, 2, "two hour buckets for the one team in the window")
		require.Equal(t, "3", hourly[0].Key)
	})

	t.Run("day series over a non-aligned window is exact", func(t *testing.T) {
		// [Aug24 10:30, Aug26 12:00): a day granularity on a noon-shifted window.
		// The daily rollup would round out to whole days (Aug24 = all four rows,
		// 195 tokens); the fix aggregates the 5-minute rollup to days instead, so
		// the series covers exactly the window and matches the totals beside it.
		q := scoped(tokenusage.AnalyticsQuery{
			StartDate: base.Add(90 * time.Minute), EndDate: day.Add(2*24*time.Hour + 12*time.Hour),
		}, orgScope)

		totals, err := repo.GetAnalyticsTotals(ctx, q)
		require.NoError(t, err)
		require.Equal(t, int64(4), totals.RequestCount)
		require.Equal(t, int64(2195), totals.TotalTokens)

		points, err := repo.GetActivityPoints(ctx, tokenusage.ActivityFilter{
			OrganizationID: uintPtr(5), StartDate: q.StartDate, EndDate: q.EndDate, Granularity: tokenusage.ActivityDay,
		})
		require.NoError(t, err)
		require.Len(t, points, 3, "one point per day the window touches")
		// The series sums to the totals — not the boundary-day expansion.
		var seriesReq, seriesTok int64
		for _, p := range points {
			seriesReq += p.RequestCount
			seriesTok += p.TotalTokens
		}
		require.Equal(t, totals.RequestCount, seriesReq)
		require.Equal(t, totals.TotalTokens, seriesTok)
		require.Equal(t, day, points[0].BucketTime.UTC(), "first bucket is the start day")
		require.Equal(t, int64(2), points[0].RequestCount, "only the rows after 10:30, not the whole day")
		require.Equal(t, int64(150), points[0].TotalTokens)

		// A day series over a day-aligned window still reads the daily rollup.
		aligned, err := repo.GetActivityPoints(ctx, tokenusage.ActivityFilter{
			OrganizationID: uintPtr(5), StartDate: day, EndDate: day.Add(48 * time.Hour), Granularity: tokenusage.ActivityDay,
		})
		require.NoError(t, err)
		require.Len(t, aligned, 2)
		require.Equal(t, int64(195), aligned[0].TotalTokens, "whole Aug 24 when the window is day-aligned")
	})

	t.Run("reliability", func(t *testing.T) {
		rel, err := repo.GetAnalyticsReliability(ctx, scoped(windowA, orgScope))
		require.NoError(t, err)
		require.Equal(t, int64(5), rel.RequestCount)
		require.Equal(t, int64(1), rel.ErrorCount)
		require.NotNil(t, rel.AvgDurationMS)
		require.InDelta(t, 324, *rel.AvgDurationMS, 0.01)
		require.NotNil(t, rel.P50DurationMS)
		require.InDelta(t, 200, *rel.P50DurationMS, 0.01)
		require.NotNil(t, rel.P95DurationMS)
		require.InDelta(t, 780, *rel.P95DurationMS, 0.01)
		require.NotNil(t, rel.AvgTTFTMS)
		require.InDelta(t, 50, *rel.AvgTTFTMS, 0.01, "rows without a TTFT do not drag the average down")
		require.Equal(t, []tokenusage.ErrorClassCount{{ErrorClass: "upstream_error", Count: 1}}, rel.Errors)

		none, err := repo.GetAnalyticsReliability(ctx, scoped(windowA, tokenusage.AnalyticsScope{OrganizationID: uintPtr(77)}))
		require.NoError(t, err)
		require.Equal(t, int64(0), none.RequestCount)
		require.Nil(t, none.AvgDurationMS, "no rows means no latency, not zero latency")

		series, err := repo.GetAnalyticsReliabilitySeries(ctx, scoped(windowA, orgScope), tokenusage.ActivityDay)
		require.NoError(t, err)
		require.Len(t, series, 2)
		require.Equal(t, int64(4), series[0].RequestCount)
		require.Equal(t, int64(1), series[0].ErrorCount)
		require.Equal(t, int64(1), series[1].RequestCount)
		require.Equal(t, int64(0), series[1].ErrorCount)

		fine, err := repo.GetAnalyticsReliabilitySeries(ctx, scoped(windowB, orgScope), tokenusage.Activity5Min)
		require.NoError(t, err)
		require.Len(t, fine, 2)
		require.Equal(t, base, fine[0].BucketTime.UTC(), "5-minute buckets mirror the writer's bucketing")
	})

	t.Run("scoped v2 readers", func(t *testing.T) {
		orgRows, err := repo.ListUserRequests(ctx, tokenusage.RequestFilter{OrganizationID: uintPtr(5), Limit: 10})
		require.NoError(t, err)
		require.Len(t, orgRows, 6, "every org-5 row, no window")
		require.Equal(t, "an_7", *orgRows[0].RequestID, "newest first")

		// The raw listing honours the same closed window as the rollups.
		windowed, err := repo.ListUserRequests(ctx, tokenusage.RequestFilter{
			OrganizationID: uintPtr(5), StartDate: day, EndDate: day.Add(48 * time.Hour), Limit: 10,
		})
		require.NoError(t, err)
		require.Len(t, windowed, 5, "the third-day row is outside the two-day window")

		noTeam, err := repo.ListUserRequests(ctx, tokenusage.RequestFilter{OrganizationID: uintPtr(5), TeamID: uintPtr(0), Limit: 10})
		require.NoError(t, err)
		require.Len(t, noTeam, 3, "team 'none' lists the NULL-team rows")

		other, err := repo.ListUserRequests(ctx, tokenusage.RequestFilter{OrganizationID: uintPtr(6), Limit: 10})
		require.NoError(t, err)
		require.Len(t, other, 1)

		points, err := repo.GetActivityPoints(ctx, tokenusage.ActivityFilter{
			OrganizationID: uintPtr(5), TeamID: uintPtr(3), StartDate: day, EndDate: day.Add(48 * time.Hour), Granularity: tokenusage.ActivityDay,
		})
		require.NoError(t, err)
		require.Len(t, points, 2)
		require.Equal(t, int64(45), points[0].TotalTokens)
		require.Equal(t, int64(45), points[1].TotalTokens)

		// The original caller-scoped shape still behaves: user 9 only.
		mine, err := repo.GetActivityPoints(ctx, tokenusage.ActivityFilter{
			UserID: "9", StartDate: day, EndDate: day.Add(48 * time.Hour), Granularity: tokenusage.ActivityDay,
		})
		require.NoError(t, err)
		require.Len(t, mine, 2)
		require.Equal(t, int64(4), mine[0].RequestCount+mine[1].RequestCount)
	})
}
