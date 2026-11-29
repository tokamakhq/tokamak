package migrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
)

// TestTagBreakdownCountsEachTagAndKeepsUntagged drives the tag dimension
// through the real repository: a request with two tags counts under
// both, an untagged request folds into the unattributed row, and the grouped
// series reads the same lateral unnest.
func TestTagBreakdownCountsEachTagAndKeepsUntagged(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	_, err := h.DB.Exec(`INSERT INTO organizations (id, public_id, name, slug) VALUES (5, 'org_acme', 'Acme', 'acme')`)
	require.NoError(t, err)
	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	repo := tokenusagerepo.NewTokenUsageGormRepository(gdb)
	ctx := context.Background()

	day := time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)
	org5 := int64(5)
	row := func(id string, tokens int, tags ...string) *tokenusage.TokenUsage {
		u := &tokenusage.TokenUsage{UserID: "9", OrganizationID: &org5, Model: "m", Provider: "p",
			PromptTokens: tokens, TotalTokens: tokens, EstimatedCostUSD: decimal.NewFromFloat(0.01),
			RequestID: strPtr(id), Source: "proxy", CreatedAt: day.Add(9 * time.Hour)}
		if len(tags) > 0 {
			u.Tags = pq.StringArray(tags)
		}
		return u
	}
	n, err := repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{
		row("t1", 10, "exp-42", "task:pick"),
		row("t2", 20, "exp-42"),
		row("t3", 5),
	})
	require.NoError(t, err)
	require.EqualValues(t, 3, n)

	q := tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: uintPtr(5)}, StartDate: day, EndDate: day.Add(24 * time.Hour)}
	brk, total, err := repo.GetAnalyticsBreakdown(ctx, q, tokenusage.BreakdownTag, tokenusage.BreakdownSortRequests, 25, 0)
	require.NoError(t, err)
	require.EqualValues(t, 3, total)
	got := map[string]int64{}
	for _, r := range brk {
		got[r.Key] = r.RequestCount
	}
	require.Equal(t, map[string]int64{"exp-42": 2, "task:pick": 1, tokenusage.UnattributedBreakdownKey: 1}, got)

	series, err := repo.GetAnalyticsGroupedSeries(ctx, q, tokenusage.ActivityDay, tokenusage.BreakdownTag, 8)
	require.NoError(t, err)
	tokens := map[string]int64{}
	for _, p := range series {
		tokens[p.Key] += p.TotalTokens
	}
	require.Equal(t, int64(30), tokens["exp-42"])
	require.Equal(t, int64(10), tokens["task:pick"])
}
