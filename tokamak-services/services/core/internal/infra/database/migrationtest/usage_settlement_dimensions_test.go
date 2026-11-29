package migrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/tokenusage"
	billinginfra "tokamak/core/internal/infra/billing"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
)

func TestSettledRequestDimensionsReachAnalytics(t *testing.T) {
	s := newSettlementStack(t)
	h := s.h
	h.MigrateTo(t, baselineVersion)
	h.Exec(t, `INSERT INTO organizations (id, public_id, name, slug) VALUES (7, 'org_usage_test', 'Usage test', 'usage-test')`)
	// kind_id is required since that schema change; the seeded "team" kind is the default.
	h.Exec(t, `INSERT INTO teams (id, public_id, organization_id, name, slug, kind_id)
VALUES (3, 'team_usage_test', 7, 'Usage test', 'usage-test', (SELECT id FROM team_kinds WHERE organization_id IS NULL AND key = 'team'))`)
	repo := tokenusagerepo.NewTokenUsageGormRepository(s.gdb)
	writer := billinginfra.NewSettlementUsageWriter(tokenusage.NewService(repo))
	settler := billingsettle.NewSettler(billingsettle.Deps{
		Attempts: s.attempts, UOW: s.uow, Resolutions: s.settle, Observations: s.settle,
		Usage: writer, Limits: &noopLimits{}, Outbox: s.outbox,
		Breaker: breakerTripper{b: s.breaker}, Clock: s.clock,
	}, zerolog.Nop())
	org, team := uint(7), uint(3)
	key := uuid.NewString()
	duration, ttft, status, upstream := 500, 100, 499, 200
	ctx := context.Background()
	a := s.admit(t, billingcontract.AdmissionCreditAuthorized, "1.0")
	observed := e2eObserved("0.012345678901")
	observed.PromptTokens, observed.CompletionTokens, observed.CacheReadTokens = 20, 5, 80
	_, err := settler.Settle(ctx, billingsettle.SettleRequest{
		Attempt: a, Outcome: billingsettle.OutcomeClientDisconnect, Observed: observed, Now: s.clock.Now(),
		ServingProvider: "openai", Usage: billingsettle.UsageRow{
			UserID: 42, OrganizationID: &org, TeamID: &team, APIKeyID: &key,
			Model: "test-model", Provider: "test-provider", Source: "passthrough", Stream: true,
			PromptTokens: 20, CompletionTokens: 5, CacheReadTokens: 80,
			Cost: decimal.RequireFromString("0.012345678901"), DurationMS: &duration, TimeToFirstTokenMS: &ttft,
			Status: &status, UpstreamStatus: &upstream, ErrorClass: "client_cancelled", FinishReason: "length",
		}})
	require.NoError(t, err)
	start := time.Now().UTC().Truncate(24 * time.Hour)
	q := tokenusage.AnalyticsQuery{StartDate: start, EndDate: start.Add(24 * time.Hour),
		Scope: tokenusage.AnalyticsScope{OrganizationID: &org, TeamID: &team, APIKeyID: key}}
	totals, err := repo.GetAnalyticsTotals(ctx, q)
	require.NoError(t, err)
	require.EqualValues(t, 1, totals.RequestCount)
	require.EqualValues(t, 105, totals.TotalTokens)
	require.True(t, totals.EstimatedCostUSD.Equal(decimal.RequireFromString("0.012345678901")))
	rel, err := repo.GetAnalyticsReliability(ctx, q)
	require.NoError(t, err)
	require.EqualValues(t, 1, rel.RequestCount)
	require.EqualValues(t, 1, rel.ErrorCount)
	require.EqualValues(t, 1, rel.StreamCount)
	require.EqualValues(t, 80, rel.CacheReadTokens)
	require.NotNil(t, rel.AvgDurationMS)
	require.EqualValues(t, duration, *rel.AvgDurationMS)
	require.NotNil(t, rel.AvgTTFTMS)
	require.EqualValues(t, ttft, *rel.AvgTTFTMS)
}
