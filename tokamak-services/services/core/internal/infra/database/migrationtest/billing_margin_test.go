package migrationtest

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/billing"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
)

func TestSettlementNegativeMarginMatchesStoredCostsAndIgnoresReplay(t *testing.T) {
	stack := newSettlementStack(t)
	settler := billingsettle.NewSettler(billingsettle.Deps{
		Attempts: stack.attempts, UOW: stack.uow, Resolutions: stack.settle,
		Observations: stack.settle, Outbox: stack.outbox, Clock: stack.clock,
		Usage: billing.NewSettlementUsageWriter(tokenusage.NewService(tokenusagerepo.NewTokenUsageGormRepository(stack.gdb))),
	}, zerolog.Nop())
	registry := prometheus.NewRegistry()
	registry.MustRegister(billingsettle.PrometheusCollectors()...)
	snapshot := func() map[string]float64 {
		families, err := registry.Gather()
		require.NoError(t, err)
		values := make(map[string]float64)
		for _, family := range families {
			for _, metric := range family.GetMetric() {
				values[family.GetName()] += metric.GetCounter().GetValue()
			}
		}
		return values
	}
	attempt := stack.admit(t, billingcontract.AdmissionCreditAuthorized, "2")
	providerCost := decimal.RequireFromString("1.25")
	request := billingsettle.SettleRequest{
		Attempt: attempt, Outcome: billingsettle.OutcomeProviderSuccess,
		Observed: e2eObserved("1"), ServingProvider: "openai", Now: stack.clock.Now(),
		Usage: billingsettle.UsageRow{ProviderCostUSD: &providerCost},
	}
	before := snapshot()
	result, err := settler.Settle(context.Background(), request)
	require.NoError(t, err)
	require.True(t, result.Queued)
	after := snapshot()
	require.Equal(t, float64(1), after["tokamak_billing_negative_margin_total"]-before["tokamak_billing_negative_margin_total"])
	require.InDelta(t, 0.25, after["tokamak_billing_negative_margin_usd_total"]-before["tokamak_billing_negative_margin_usd_total"], 1e-12)
	var storedCharge, storedProviderCost decimal.Decimal
	require.NoError(t, stack.gdb.Raw(
		`SELECT estimated_cost_usd, provider_cost_usd FROM token_usage WHERE execution_id = ?`,
		attempt.ExecutionID).Row().Scan(&storedCharge, &storedProviderCost))
	require.True(t, storedCharge.Equal(decimal.NewFromInt(1)))
	require.True(t, storedProviderCost.Equal(providerCost))
	result, err = settler.Settle(context.Background(), request)
	require.NoError(t, err)
	require.True(t, result.Stored)
	require.Equal(t, after, snapshot())
}
