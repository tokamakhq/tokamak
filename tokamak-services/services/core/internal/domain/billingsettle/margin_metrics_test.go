package billingsettle

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
)

const negativeMarginSeries = "tokamak_billing_negative_margin_total"
const negativeMarginUSDSeries = "tokamak_billing_negative_margin_usd_total"

func TestNegativeMarginUsesCommittedCharge(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		ceiling      string
		rated        string
		providerCost string
		shortfall    float64
	}{
		{name: "loss", ceiling: "2", rated: "1", providerCost: "1.25", shortfall: 0.25},
		{name: "positive margin", ceiling: "2", rated: "1", providerCost: "0.75"},
		{name: "break even", ceiling: "2", rated: "1", providerCost: "1"},
		{name: "unknown provider cost", ceiling: "2", rated: "1"},
		{name: "zero provider cost", ceiling: "2", rated: "1", providerCost: "0"},
		{name: "negative provider cost", ceiling: "2", rated: "1", providerCost: "-1"},
		{name: "ceiling capped", ceiling: "1", rated: "2", providerCost: "1.5", shortfall: 0.5},
		{name: "zero charge", ceiling: "2", rated: "0", providerCost: "0.5", shortfall: 0.5},
		{name: "decimal precision", ceiling: "2", rated: "1", providerCost: "1.000000000001", shortfall: 0.000000000001},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			previousCounter := negativeMarginUSDTotal
			negativeMarginUSDTotal = prometheus.NewCounter(prometheus.CounterOpts{Name: negativeMarginUSDSeries, Help: "Isolated test shortfall."})
			t.Cleanup(func() { negativeMarginUSDTotal = previousCounter })
			stores := newStores()
			attempt := billableAttempt(stores, scenario.ceiling)
			var logged bytes.Buffer
			settler := loggingSettler(stores, &logged)
			request := SettleRequest{
				Attempt: attempt, Outcome: OutcomeProviderSuccess,
				Observed: observedCost(scenario.rated), ServingProvider: "openai", Now: testNow,
				Usage: UsageRow{Model: "test-model"}, ServingPricingVersion: "served-pv2",
			}
			if scenario.providerCost != "" {
				cost := decimal.RequireFromString(scenario.providerCost)
				request.Usage.ProviderCostUSD = &cost
			}
			before := counterSnapshot(t)
			result, err := settler.Settle(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			if result.Resolution.Kind != billingcontract.ResolutionCapture {
				t.Fatalf("resolution = %s", result.Resolution.Kind)
			}
			after := counterSnapshot(t)
			wantCount := float64(0)
			if scenario.shortfall > 0 {
				wantCount = 1
			}
			if got := delta(before, after, negativeMarginSeries); got != wantCount {
				t.Fatalf("negative-margin count = %v, want %v", got, wantCount)
			}
			if got := delta(before, after, negativeMarginUSDSeries); math.Abs(got-scenario.shortfall) > 1e-15 {
				t.Fatalf("shortfall = %.15f, want %.15f", got, scenario.shortfall)
			}
			if got := strings.Count(logged.String(), NegativeMarginEvent); got != int(wantCount) {
				t.Fatalf("negative-margin events = %d, want %v", got, wantCount)
			}
			if wantCount == 1 {
				for _, field := range []string{`"level":"warn"`, `"model":"test-model"`, `"provider":"openai"`, `"pricing_version":"served-pv2"`, `"provider_cost_usd":"` + scenario.providerCost + `"`, attempt.ExecutionID.String()} {
					if !strings.Contains(logged.String(), field) {
						t.Errorf("missing %s in log: %s", field, logged.String())
					}
				}
			}
		})
	}
}

func TestNegativeMarginExcludesNonCaptures(t *testing.T) {
	for _, admission := range []string{"shadow", "free", "release", "downgrade"} {
		t.Run(admission, func(t *testing.T) {
			stores := newStores()
			attempt := billableAttempt(stores, "2")
			if admission == "shadow" || admission == "free" {
				attempt = shadowAttempt(stores)
				if admission == "free" {
					attempt.AdmissionKind = billingcontract.AdmissionFreeStatusApproved
					stores.attempts[attempt.ExecutionID] = *attempt
				}
			}
			cost := decimal.NewFromInt(3)
			request := SettleRequest{
				Attempt: attempt, Outcome: OutcomeProviderSuccess, Observed: observedCost("1"),
				ServingProvider: "openai", Now: testNow, Usage: UsageRow{ProviderCostUSD: &cost},
			}
			if admission == "release" {
				request.Outcome = OutcomeProviderRejectedBeforeWork
			}
			if admission == "downgrade" {
				request.Observed = Observed{EvidenceKind: billingcontract.EvidenceAbsent}
			}
			var logged bytes.Buffer
			before := counterSnapshot(t)
			if _, err := loggingSettler(stores, &logged).Settle(context.Background(), request); err != nil {
				t.Fatal(err)
			}
			after := counterSnapshot(t)
			if delta(before, after, negativeMarginSeries) != 0 || delta(before, after, negativeMarginUSDSeries) != 0 || strings.Contains(logged.String(), NegativeMarginEvent) {
				t.Fatal("non-capture emitted a negative-margin signal")
			}
		})
	}
}

func TestNegativeMarginRollbackRetryAndReplay(t *testing.T) {
	for _, failAt := range []string{"attempts.Apply", "resolutions.Insert", "usage.Record", "limits.Finalize", "outbox.Append"} {
		t.Run(failAt, func(t *testing.T) {
			stores := newStores()
			attempt := billableAttempt(stores, "2")
			cost := decimal.RequireFromString("1.25")
			request := SettleRequest{
				Attempt: attempt, Outcome: OutcomeProviderSuccess, Observed: observedCost("1"),
				ServingProvider: "openai", Now: testNow, Usage: UsageRow{ProviderCostUSD: &cost},
			}
			var logged bytes.Buffer
			settler := loggingSettler(stores, &logged)
			stores.failAt = failAt
			before := counterSnapshot(t)
			if _, err := settler.Settle(context.Background(), request); !errors.Is(err, errBoom) {
				t.Fatalf("expected injected failure, got %v", err)
			}
			after := counterSnapshot(t)
			if delta(before, after, negativeMarginSeries) != 0 || delta(before, after, negativeMarginUSDSeries) != 0 || strings.Contains(logged.String(), NegativeMarginEvent) {
				t.Fatal("rollback emitted a negative-margin signal")
			}
			for retry := 0; retry < 2; retry++ {
				if _, err := settler.Settle(context.Background(), request); err != nil {
					t.Fatal(err)
				}
			}
			after = counterSnapshot(t)
			if delta(before, after, negativeMarginSeries) != 1 || math.Abs(delta(before, after, negativeMarginUSDSeries)-0.25) > 1e-15 || strings.Count(logged.String(), NegativeMarginEvent) != 1 {
				t.Fatal("successful retry and replay did not produce exactly one negative-margin signal")
			}
		})
	}
}
