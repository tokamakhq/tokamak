package usagelimits

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestCrossedThresholds(t *testing.T) {
	limit := decimal.NewFromInt(200)
	requests := int64(10)
	p := Policy{LimitUSD: &limit, LimitRequests: &requests, AlertThresholds: []int64{50, 80, 100}}
	usd := func(v int64, n int64) Amount { return Amount{CostUSD: decimal.NewFromInt(v), Requests: n} }
	for _, tt := range []struct {
		name          string
		before, after Amount
		want          []int
		dimension     LimitDimension
	}{
		{"below every threshold", usd(10, 1), usd(90, 2), nil, ""},
		{"exactly 50%", usd(90, 2), usd(100, 3), []int{50}, DimensionUSD},
		{"one settlement across two", usd(90, 2), usd(170, 3), []int{50, 80}, DimensionUSD},
		{"already past", usd(170, 3), usd(180, 4), nil, ""},
		// Requests are furthest along (9/10 = 90%) though USD is at 20%.
		{"the furthest dimension decides", usd(30, 7), usd(40, 9), []int{80}, DimensionRequests},
		{"over the limit", usd(190, 4), usd(260, 5), []int{100}, DimensionUSD},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := CrossedThresholds(p, tt.before, tt.after)
			if len(got) != len(tt.want) {
				t.Fatalf("got %+v, want %v", got, tt.want)
			}
			for i, c := range got {
				if c.Threshold != tt.want[i] || c.Dimension != tt.dimension {
					t.Fatalf("got %+v, want %v on %s", got, tt.want, tt.dimension)
				}
			}
		})
	}
	if got := CrossedThresholds(Policy{LimitUSD: &limit}, usd(0, 0), usd(300, 1)); got != nil {
		t.Fatalf("a budget with no thresholds raises nothing: %+v", got)
	}
}

func TestHeadroomAfterPicksTheTightestBlockingUSDBudget(t *testing.T) {
	ten, hundred := decimal.NewFromInt(10), decimal.NewFromInt(100)
	end := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	result := &CheckResult{Decisions: []PolicyDecision{
		{Policy: Policy{ID: 1, EnforcementMode: EnforcementBlock, LimitUSD: &hundred}, Remaining: Amount{CostUSD: decimal.NewFromInt(40)}, PeriodEnd: end},
		{Policy: Policy{ID: 2, EnforcementMode: EnforcementObserve, LimitUSD: &ten}, Remaining: Amount{CostUSD: decimal.NewFromInt(1)}},
		{Policy: Policy{ID: 3, EnforcementMode: EnforcementBlock, LimitUSD: &ten}, Remaining: Amount{CostUSD: decimal.NewFromInt(3)}, PeriodEnd: end.AddDate(0, 0, -3)},
	}}
	h := HeadroomAfter(result, Amount{CostUSD: decimal.RequireFromString("0.5")})
	if h == nil || h.PolicyID != 3 || !h.RemainingUSD.Equal(decimal.RequireFromString("2.5")) || !h.ResetAt.Equal(end.AddDate(0, 0, -3)) {
		t.Fatalf("headroom %+v", h)
	}
	if h := HeadroomAfter(result, Amount{CostUSD: decimal.NewFromInt(5)}); !h.RemainingUSD.IsZero() {
		t.Fatalf("headroom never goes negative: %s", h.RemainingUSD)
	}
	if HeadroomAfter(&CheckResult{Decisions: result.Decisions[1:2]}, Amount{}) != nil {
		t.Fatal("a track-only budget is not a limit the caller can run into")
	}
}
