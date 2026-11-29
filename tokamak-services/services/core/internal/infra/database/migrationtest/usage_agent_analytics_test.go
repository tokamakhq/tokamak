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

// TestAgentAttributionReconcilesAcrossTheAnalyticsFamily drives the agent
// dimension and filter through the real repository against a real
// schema at HEAD, and pins the reconciliation the Agents page relies on:
// every agent group plus Unassigned is exactly the unfiltered scope, on the
// same window, whether the unfiltered figure came from the rollups or not.
func TestAgentAttributionReconcilesAcrossTheAnalyticsFamily(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	for _, stmt := range []string{
		`INSERT INTO organizations (id, public_id, name, slug) VALUES (5, 'org_acme', 'Acme', 'acme')`,
		`INSERT INTO users (id, issuer, subject, email) VALUES (9, 't', 'u9', 'a@acme.test'), (10, 't', 'u10', 'b@acme.test')`,
	} {
		_, err := h.DB.Exec(stmt)
		require.NoError(t, err, stmt)
	}
	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	repo := tokenusagerepo.NewTokenUsageGormRepository(gdb)
	ctx := context.Background()

	day := time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)
	base := day.Add(9 * time.Hour)
	org5 := int64(5)
	keyA := "a3f1c5d2-8b4e-4f6a-9c7d-1e2f3a4b5c6d"
	keyB := "b3f1c5d2-8b4e-4f6a-9c7d-1e2f3a4b5c6d"
	claude, custom := "claude_code", "custom:0123456789abcdef"
	typClaude, typCustom := "claude_code", "custom"
	rev1, rev2 := 1, 2
	upstreamErr := "upstream_error"

	rows := []*tokenusage.TokenUsage{
		// Key A classified claude_code at revision 1, then (a later request) revision 2.
		{UserID: "9", OrganizationID: &org5, APIKeyID: &keyA, AgentType: &typClaude, AgentID: &claude, AgentRevision: &rev1,
			Model: "vendor/alpha", Provider: "prov-a", PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15,
			EstimatedCostUSD: decimal.NewFromFloat(0.10), DurationMS: intPtr(100), RequestID: strPtr("ag_1"), Source: "proxy", CreatedAt: base},
		{UserID: "9", OrganizationID: &org5, APIKeyID: &keyA, AgentType: &typClaude, AgentID: &claude, AgentRevision: &rev2,
			Model: "vendor/alpha", Provider: "prov-a", PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30,
			EstimatedCostUSD: decimal.NewFromFloat(0.20), DurationMS: intPtr(200), RequestID: strPtr("ag_2"), Source: "proxy", CreatedAt: base.Add(time.Hour)},
		// Key B: a custom agent, one failed request.
		{UserID: "10", OrganizationID: &org5, APIKeyID: &keyB, AgentType: &typCustom, AgentID: &custom, AgentRevision: &rev1,
			Model: "vendor/beta", Provider: "prov-b", PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150,
			EstimatedCostUSD: decimal.NewFromFloat(1.0), DurationMS: intPtr(300), RequestID: strPtr("ag_3"), Source: "proxy", CreatedAt: base.Add(2 * time.Hour)},
		{UserID: "10", OrganizationID: &org5, APIKeyID: &keyB, AgentType: &typCustom, AgentID: &custom, AgentRevision: &rev1,
			Model: "vendor/beta", Provider: "prov-b", ErrorClass: &upstreamErr, DurationMS: intPtr(900), RequestID: strPtr("ag_4"), Source: "proxy", CreatedAt: base.Add(3 * time.Hour)},
		// Unassigned traffic: a key without an agent, and session traffic.
		{UserID: "9", OrganizationID: &org5, APIKeyID: &keyB, Model: "vendor/alpha", Provider: "prov-a",
			PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2, EstimatedCostUSD: decimal.NewFromFloat(0.01), RequestID: strPtr("ag_5"), Source: "proxy", CreatedAt: base.Add(4 * time.Hour)},
		{UserID: "10", OrganizationID: &org5, Model: "vendor/alpha", Provider: "prov-a",
			PromptTokens: 2, CompletionTokens: 2, TotalTokens: 4, EstimatedCostUSD: decimal.NewFromFloat(0.02), RequestID: strPtr("ag_6"), Source: "proxy", CreatedAt: base.Add(5 * time.Hour)},
	}
	inserted, err := repo.CreateBatchWithRollups(ctx, rows)
	require.NoError(t, err)
	require.Equal(t, int64(6), inserted)

	orgScope := tokenusage.AnalyticsScope{OrganizationID: uintPtr(5)}
	window := tokenusage.AnalyticsQuery{Scope: orgScope, StartDate: day, EndDate: day.Add(24 * time.Hour)}
	withAgent := func(id string) tokenusage.AnalyticsQuery {
		q := window
		q.Scope.AgentID = id
		return q
	}

	// The unfiltered figure comes from the daily rollup; the agent figures come
	// from the fact table. They must agree exactly.
	all, err := repo.GetAnalyticsTotals(ctx, window)
	require.NoError(t, err)
	require.Equal(t, int64(6), all.RequestCount)

	claudeTotals, err := repo.GetAnalyticsTotals(ctx, withAgent(claude))
	require.NoError(t, err)
	customTotals, err := repo.GetAnalyticsTotals(ctx, withAgent(custom))
	require.NoError(t, err)
	noneTotals, err := repo.GetAnalyticsTotals(ctx, withAgent(tokenusage.UnattributedBreakdownKey))
	require.NoError(t, err)
	require.Equal(t, int64(2), claudeTotals.RequestCount, "both revisions group under one identity")
	require.Equal(t, int64(2), customTotals.RequestCount)
	require.Equal(t, int64(2), noneTotals.RequestCount)
	require.Equal(t, all.RequestCount, claudeTotals.RequestCount+customTotals.RequestCount+noneTotals.RequestCount)
	require.Equal(t, all.TotalTokens, claudeTotals.TotalTokens+customTotals.TotalTokens+noneTotals.TotalTokens)

	// The FOCUS export honours the same predicate: unfiltered it reads the daily
	// rollup, filtered by agent it reads the fact-table projection, and the
	// filtered rows are a subset of the unfiltered ones.
	exportAll, err := repo.GetDailyExportRows(ctx, window, 0)
	require.NoError(t, err)
	exportClaude, err := repo.GetDailyExportRows(ctx, withAgent(claude), 0)
	require.NoError(t, err)
	exportNone, err := repo.GetDailyExportRows(ctx, withAgent(tokenusage.UnattributedBreakdownKey), 0)
	require.NoError(t, err)
	sumRequests := func(rows []tokenusage.DailyExportRow) (n int64) {
		for _, r := range rows {
			n += r.RequestCount
		}
		return n
	}
	require.Equal(t, int64(6), sumRequests(exportAll))
	require.Equal(t, int64(2), sumRequests(exportClaude))
	require.Equal(t, int64(2), sumRequests(exportNone))
	require.True(t, all.EstimatedCostUSD.Equal(claudeTotals.EstimatedCostUSD.Add(customTotals.EstimatedCostUSD).Add(noneTotals.EstimatedCostUSD)),
		"cost must reconcile exactly: %s vs %s + %s + %s", all.EstimatedCostUSD, claudeTotals.EstimatedCostUSD, customTotals.EstimatedCostUSD, noneTotals.EstimatedCostUSD)

	// Breakdown by agent: three groups, Unassigned folded to "none", labels
	// empty (auth owns them), totals matching the filtered figures.
	brk, total, err := repo.GetAnalyticsBreakdown(ctx, window, tokenusage.BreakdownAgent, tokenusage.BreakdownSortRequests, 25, 0)
	require.NoError(t, err)
	require.Equal(t, int64(3), total)
	byKey := map[string]tokenusage.BreakdownRow{}
	for _, r := range brk {
		byKey[r.Key] = r
	}
	require.Equal(t, int64(2), byKey[claude].RequestCount)
	require.Equal(t, int64(2), byKey[custom].RequestCount)
	require.Equal(t, int64(2), byKey[tokenusage.UnattributedBreakdownKey].RequestCount)
	require.Equal(t, "", byKey[claude].Label)
	require.True(t, byKey[custom].EstimatedCostUSD.Equal(customTotals.EstimatedCostUSD))

	// Grouped series by agent covers every group once per bucket.
	groups, err := repo.GetAnalyticsGroupedSeries(ctx, window, tokenusage.ActivityDay, tokenusage.BreakdownAgent, 8)
	require.NoError(t, err)
	seen := map[string]int64{}
	for _, g := range groups {
		seen[g.Key] += g.RequestCount
	}
	require.Equal(t, map[string]int64{claude: 2, custom: 2, tokenusage.UnattributedBreakdownKey: 2}, seen)

	// Reliability and the raw listing honour the agent filter too.
	rel, err := repo.GetAnalyticsReliability(ctx, withAgent(custom))
	require.NoError(t, err)
	require.Equal(t, int64(2), rel.RequestCount)
	require.Equal(t, int64(1), rel.ErrorCount)
	listed, err := repo.ListUserRequests(ctx, tokenusage.RequestFilter{OrganizationID: uintPtr(5), AgentID: claude, StartDate: day, EndDate: day.Add(24 * time.Hour), Limit: 10})
	require.NoError(t, err)
	require.Len(t, listed, 2)
	for _, row := range listed {
		require.NotNil(t, row.AgentRevision)
	}

	// The unaligned-window path (rawRollup) reconciles the same way.
	partial := tokenusage.AnalyticsQuery{Scope: orgScope, StartDate: base.Add(-30 * time.Minute), EndDate: base.Add(150 * time.Minute)}
	partialAll, err := repo.GetAnalyticsTotals(ctx, partial)
	require.NoError(t, err)
	partialClaude := partial
	partialClaude.Scope.AgentID = claude
	partialClaudeTotals, err := repo.GetAnalyticsTotals(ctx, partialClaude)
	require.NoError(t, err)
	partialCustom := partial
	partialCustom.Scope.AgentID = custom
	partialCustomTotals, err := repo.GetAnalyticsTotals(ctx, partialCustom)
	require.NoError(t, err)
	require.Equal(t, int64(3), partialAll.RequestCount)
	require.Equal(t, partialAll.RequestCount, partialClaudeTotals.RequestCount+partialCustomTotals.RequestCount)
}
