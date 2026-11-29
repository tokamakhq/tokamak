package billingceiling

import (
	"testing"

	"github.com/shopspring/decimal"

	domainmodel "tokamak/core/internal/domain/model"
)

func webInput(units Units, lines ...domainmodel.PriceLine) Input {
	return Input{Dialect: DialectWebTools, Catalog: Catalog{Lines: lines}, Units: units}
}

func TestComputeWebTools_SearchPricedPerSearch(t *testing.T) {
	q := Compute(webInput(Units{Requests: 1, WebSearches: 1},
		domainmodel.PriceLine{Unit: domainmodel.PerWebSearch, Amount: 750, Currency: "USD"}))
	if q.Outcome != OutcomePriced {
		t.Fatalf("want priced, got %s (%s)", q.Outcome, q.Problem)
	}
	if !q.Amount.Equal(decimal.RequireFromString("0.00075")) {
		t.Fatalf("one search at $0.75/1k is $0.00075, got %s", q.Amount)
	}
}

func TestComputeWebTools_FetchPricedPerRequest(t *testing.T) {
	q := Compute(webInput(Units{Requests: 1},
		domainmodel.PriceLine{Unit: domainmodel.PerRequest, Amount: 1000, Currency: "USD"}))
	if q.Outcome != OutcomePriced || !q.Amount.Equal(decimal.RequireFromString("0.001")) {
		t.Fatalf("one fetch at $1/1k is $0.001, got %s %s", q.Outcome, q.Amount)
	}
}

func TestComputeWebTools_ExplicitZeroIsFree(t *testing.T) {
	q := Compute(webInput(Units{Requests: 1},
		domainmodel.PriceLine{Unit: domainmodel.PerRequest, Amount: 0, Currency: "USD"}))
	if q.Outcome != OutcomeFree {
		t.Fatalf("an explicit zero price is free, got %s", q.Outcome)
	}
}

func TestComputeWebTools_UnpricedIsUnboundable(t *testing.T) {
	q := Compute(webInput(Units{Requests: 1, WebSearches: 1},
		domainmodel.PriceLine{Unit: domainmodel.PerImage, Amount: 10, Currency: "USD"}))
	if q.Outcome != OutcomeUnboundable {
		t.Fatalf("a catalog with no per_web_search or per_request line cannot bound a web call, got %s", q.Outcome)
	}
}

func TestComputeWebTools_SearchPriceWithoutSearchesIsUnboundable(t *testing.T) {
	q := Compute(webInput(Units{Requests: 1},
		domainmodel.PriceLine{Unit: domainmodel.PerWebSearch, Amount: 750, Currency: "USD"}))
	if q.Outcome != OutcomeUnboundable {
		t.Fatalf("a search-only price with no declared search is refused, got %s", q.Outcome)
	}
}

func TestComputeWebTools_RateFromSnapshotMatchesCeiling(t *testing.T) {
	q := Compute(webInput(Units{Requests: 1, WebSearches: 1},
		domainmodel.PriceLine{Unit: domainmodel.PerWebSearch, Amount: 750, Currency: "USD"}))
	rated, err := RateFromSnapshot(q.Snapshot, Observed{Requests: 1, WebSearches: 1})
	if err != nil {
		t.Fatalf("rate: %v", err)
	}
	if !rated.Equal(q.Amount) {
		t.Fatalf("a served search settles at its ceiling: rated %s, ceiling %s", rated, q.Amount)
	}
}
