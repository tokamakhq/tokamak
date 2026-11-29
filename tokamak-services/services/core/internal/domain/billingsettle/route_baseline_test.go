package billingsettle

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/tokenusage"
)

// baselinePrices is a catalog that prices the strongest tier's model and
// nothing else.
type baselinePrices struct{}

func (baselinePrices) Lookup(string) (tokenusage.ModelPrice, bool) {
	return tokenusage.ModelPrice{}, false
}

func (baselinePrices) LookupWithBasis(model string) (tokenusage.ModelPrice, bool, string) {
	if model == "mock/large" {
		return tokenusage.ModelPrice{PromptPrice: decimal.RequireFromString("0.01"),
			CompletionPrice: decimal.RequireFromString("0.03")}, true, "catalog_estimate"
	}
	return tokenusage.ModelPrice{}, false, "fallback_estimate"
}

func withBaselinePrices(t *testing.T) {
	t.Helper()
	old := tokenusage.DefaultPriceLookup()
	t.Cleanup(func() { tokenusage.SetDefaultPriceLookup(old) })
	tokenusage.SetDefaultPriceLookup(baselinePrices{})
}

func routedTo(model string) *string {
	doc := `{"requested_model":"tokamak/auto","model_route":{"model":"` + model +
		`","tier":"fast","tier_rank":0,"baseline_model":"mock/large"}}`
	return &doc
}

// settledBaseline settles one auto-routed request and returns the settled row's
// baseline_cost_usd, if it carries one.
func settledBaseline(t *testing.T, s *memStores, a *billingattempt.Attempt, model string, observed Observed) (string, bool) {
	t.Helper()
	req := SettleRequest{
		Attempt:         a,
		Outcome:         OutcomeProviderSuccess,
		Observed:        observed,
		ServingProvider: "openai",
		Usage:           UsageRow{Model: model, Provider: "openai", RoutingDecision: routedTo(model)},
		Now:             testNow,
	}
	if _, err := testSettler(s).Settle(context.Background(), req); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	usage, ok := s.usage[a.ExecutionID]
	if !ok || usage.RoutingDecision == nil {
		t.Fatal("the settled row lost its routing document")
	}
	var doc struct {
		Requested  string         `json:"requested_model"`
		ModelRoute map[string]any `json:"model_route"`
	}
	if err := json.Unmarshal([]byte(*usage.RoutingDecision), &doc); err != nil {
		t.Fatalf("the settled routing document is not JSON: %v", err)
	}
	if doc.Requested != "tokamak/auto" || doc.ModelRoute["baseline_model"] != "mock/large" {
		t.Errorf("the rest of the routing document was not kept: %s", *usage.RoutingDecision)
	}
	cost, ok := doc.ModelRoute["baseline_cost_usd"].(string)
	return cost, ok
}

// A billed request's row is written by the settlement, not the analytics
// recorder, and it used to carry no baseline: the routing report then showed no
// saving at all on any environment where billing gates requests.
func TestASettledCapturePricesTheRoutedRequestAtItsBaseline(t *testing.T) {
	withBaselinePrices(t)

	s := newStores()
	cost, ok := settledBaseline(t, s, billableAttempt(s, "2.000000000000"), "mock/small",
		observedCost("1.500000000000"))
	if !ok {
		t.Fatal("a settled capture carries no baseline_cost_usd, so the report counts no saving")
	}
	if !decimal.RequireFromString(cost).Equal(decimal.RequireFromString("2.5")) {
		t.Errorf("baseline cost = %s, want 2.5: the rated 100 prompt + 50 completion tokens "+
			"at the baseline's catalog price (100×0.01 + 50×0.03)", cost)
	}

	t.Run("a request served by its baseline costs its own charge", func(t *testing.T) {
		s := newStores()
		cost, ok := settledBaseline(t, s, billableAttempt(s, "2.000000000000"), "mock/large",
			observedCost("1.500000000000"))
		if !ok || !decimal.RequireFromString(cost).Equal(decimal.RequireFromString("1.5")) {
			t.Errorf("baseline cost = %q (present %v), want the charge 1.5: the strongest tier "+
				"saved nothing against itself", cost, ok)
		}
	})
}

// Only a charge that IS the tokens' price can stand beside the baseline, or the
// report shows a saving nobody made.
func TestNoBaselineWhenTheChargeIsNotTheTokensPrice(t *testing.T) {
	withBaselinePrices(t)

	cases := map[string]struct {
		attempt  func(*memStores) *billingattempt.Attempt
		observed Observed
	}{
		"a capture capped at its ceiling charges less than the tokens cost": {
			attempt:  func(s *memStores) *billingattempt.Attempt { return billableAttempt(s, "1.000000000000") },
			observed: observedCost("1.500000000000"),
		},
		"a shadow observation charges nothing": {
			attempt:  shadowAttempt,
			observed: observedCost("1.500000000000"),
		},
		"a release without a rated figure charges nothing": {
			attempt: func(s *memStores) *billingattempt.Attempt { return billableAttempt(s, "2.000000000000") },
			observed: Observed{RatedActualKnown: false, EvidenceKind: billingcontract.EvidenceAbsent,
				PromptTokens: 100, CompletionTokens: 50},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStores()
			if cost, ok := settledBaseline(t, s, tc.attempt(s), "mock/small", tc.observed); ok {
				t.Errorf("baseline cost = %s recorded beside a charge that is not the tokens' price", cost)
			}
		})
	}
}
