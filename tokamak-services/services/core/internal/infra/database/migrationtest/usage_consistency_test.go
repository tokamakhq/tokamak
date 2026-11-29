package migrationtest

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestUsageConsistencyFinalSecondAndCostRemainder(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	db, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })
	repo := tokenusagerepo.NewTokenUsageGormRepository(db)
	ctx := context.Background()
	start := time.Date(2031, 3, 1, 0, 0, 0, 0, time.UTC)
	price := decimal.RequireFromString("0.000000000123")
	var rows []*tokenusage.TokenUsage
	for i := 0; i < 51; i++ {
		id := uuid.NewString()
		rows = append(rows, &tokenusage.TokenUsage{UserID: "42", Model: fmt.Sprintf("model-%02d", i), Provider: "test", Source: "proxy", ExecutionID: &id, PromptTokens: 1, TotalTokens: 1, CostBasis: "committed_charge", EstimatedCostUSD: price, ProviderCostUSD: &price, CreatedAt: start.Add(24*time.Hour - time.Microsecond)})
	}
	n, err := repo.CreateBatchWithRollups(ctx, rows)
	require.NoError(t, err)
	require.EqualValues(t, 51, n)
	q := tokenusage.AnalyticsQuery{StartDate: start, EndDate: start.Add(24 * time.Hour)}
	totals, err := repo.GetAnalyticsTotals(ctx, q)
	require.NoError(t, err)
	require.EqualValues(t, 51, totals.RequestCount)
	trends, err := repo.GetPlatformDailyTrends(ctx, q.StartDate, q.EndDate, "")
	require.NoError(t, err)
	require.Len(t, trends, 1)
	require.True(t, trends[0].EstimatedCostUSD.Equal(price.Mul(decimal.NewFromInt(51))))
	require.True(t, trends[0].EstimatedCostUSD.Equal(totals.EstimatedCostUSD))
	wire, err := json.Marshal(trends[0])
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(wire, &fields))
	require.Equal(t, price.Mul(decimal.NewFromInt(51)).String(), fields["estimated_cost_usd"])

	raw, err := repo.ListUserRequests(ctx, tokenusage.RequestFilter{StartDate: q.StartDate, EndDate: q.EndDate, Limit: 100})
	require.NoError(t, err)
	require.Len(t, raw, 51)
	by, count, err := repo.GetAnalyticsBreakdown(ctx, q, tokenusage.BreakdownModel, tokenusage.BreakdownSortTokens, 100, 0)
	require.NoError(t, err)
	require.EqualValues(t, 51, count)
	require.Len(t, by, 51)
	cost, err := tokenusage.NewService(repo).GetAnalyticsCostToServe(ctx, q)
	require.NoError(t, err)
	require.EqualValues(t, 51, cost.ModelCount)
	require.Len(t, cost.ByModel, 50)
	require.NotNil(t, cost.Remainder)
	require.EqualValues(t, 1, cost.Remainder.RequestCount)
	sum := cost.Remainder.ProviderCostUSD
	for _, r := range cost.ByModel {
		sum = sum.Add(r.ProviderCostUSD)
	}
	require.True(t, sum.Equal(cost.ProviderCostUSD))
}

func TestUsageConsistencyAdoptsHistoryAndReturnsExactBatchReceipts(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	db, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	repo := tokenusagerepo.NewTokenUsageGormRepository(db)
	ctx := context.Background()
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	makeRow := func() *tokenusage.TokenUsage {
		id := uuid.NewString()
		return &tokenusage.TokenUsage{ExecutionID: &id, UserID: "42", Model: "test", Provider: "test", Source: "proxy", CreatedAt: at}
	}
	old := makeRow()
	n, err := repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{old})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	conflict := makeRow()
	n, err = repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{conflict})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	conflict.CreatedAt = at.AddDate(0, 1, 0)
	conflict.TotalTokens = 1
	require.NotContains(t, functionDef(t, h, "guard_usage_identity()"), "FROM usage_audit.token_usage", "hot path must never scan historical partitions")
	old.CreatedAt = at.AddDate(0, 2, 0)
	fresh := makeRow()
	n, err = repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{old, fresh})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.False(t, old.Inserted, "historical replay cannot increase live counters")
	require.True(t, fresh.Inserted)
	// Exactly one receipt for an identity repeated within a batch.
	other := makeRow()
	copyOther := *other
	n, err = repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{old, other, &copyOther})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.False(t, old.Inserted)
	require.True(t, other.Inserted)
	require.False(t, copyOther.Inserted)
	n, err = repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{other})
	require.NoError(t, err)
	require.Zero(t, n)
	require.False(t, other.Inserted, "receipt resets across transactions")
	_, err = repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{conflict})
	require.ErrorContains(t, err, "usage_identity_conflict")
	// A conflicting batch is atomic and cannot publish a successful receipt.
	newer := makeRow()
	_, err = repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{newer, conflict})
	require.Error(t, err)
	require.False(t, newer.Inserted)
	n, err = repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{newer})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.True(t, newer.Inserted)
}

func TestUsageUnknownFlagSurvivesBatchAndGeneration(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	db, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })
	repo := tokenusagerepo.NewTokenUsageGormRepository(db)
	reported, reason, id := false, "content_filter", uuid.NewString()
	row := &tokenusage.TokenUsage{UserID: "42", Model: "test", Provider: "test", Source: "passthrough", ExecutionID: &id, UsageReported: &reported, FinishReason: &reason, CreatedAt: time.Now().UTC()}
	n, err := repo.CreateBatchWithRollups(context.Background(), []*tokenusage.TokenUsage{row})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	var stored tokenusage.TokenUsage
	require.NoError(t, db.Where("execution_id = ?", id).First(&stored).Error)
	generation := tokenusage.GenerationFromRow(&stored)
	require.NotNil(t, generation.UsageReported)
	require.False(t, *generation.UsageReported)
	require.Equal(t, reason, *generation.FinishReason)
}
