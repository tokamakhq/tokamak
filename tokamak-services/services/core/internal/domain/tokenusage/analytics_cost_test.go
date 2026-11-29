package tokenusage

import (
	"testing"

	"github.com/shopspring/decimal"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// TestFinalizeCostToServe_MarginOverPricedRowsOnly pins the one rule that
// keeps the margin honest: it is computed over the requests whose provider
// cost is KNOWN, and coverage says how much of the window that was.
func TestFinalizeCostToServe_MarginOverPricedRowsOnly(t *testing.T) {
	c := AnalyticsCostToServe{
		RequestCount: 100, PricedRequests: 80,
		EstimatedCostUSD:       d("125.00"), // all rows
		PricedEstimatedCostUSD: d("100.00"), // the 80 priced rows
		ProviderCostUSD:        d("64.00"),
		ByModel: []CostToServeRow{
			{Model: "a", RequestCount: 80, PricedRequests: 80, EstimatedCostUSD: d("100.00"), ProviderCostUSD: d("64.00")},
			{Model: "free", RequestCount: 5, PricedRequests: 5, EstimatedCostUSD: d("0"), ProviderCostUSD: d("0")},
		},
	}
	finalizeCostToServe(&c)
	if c.Coverage != 0.8 {
		t.Errorf("coverage = %v, want 0.8", c.Coverage)
	}
	if c.MarginUSD.String() != "36" {
		t.Errorf("margin = %s, want 36 (100 charged over priced rows minus 64), not 61 (125 minus 64)", c.MarginUSD)
	}
	if c.MarginPct == nil || *c.MarginPct != 0.36 {
		t.Errorf("margin pct = %v, want 0.36", c.MarginPct)
	}
	if c.ByModel[0].MarginPct == nil || *c.ByModel[0].MarginPct != 0.36 {
		t.Errorf("model margin pct = %v", c.ByModel[0].MarginPct)
	}
	if c.ByModel[1].MarginPct != nil {
		t.Errorf("a model with nothing charged has no margin percentage, got %v", *c.ByModel[1].MarginPct)
	}
}

func TestFinalizeCostToServe_EmptyWindow(t *testing.T) {
	c := AnalyticsCostToServe{}
	finalizeCostToServe(&c)
	if c.Coverage != 0 || c.MarginPct != nil || c.ByModel == nil {
		t.Errorf("empty window: %+v", c)
	}
}
