package tokenusage

import (
	"testing"

	"github.com/shopspring/decimal"
)

type mapLookup map[string]ModelPrice

func (m mapLookup) Lookup(model string) (ModelPrice, bool) {
	p, ok := m[model]
	return p, ok
}

func TestCalculateAnyPrefersFirstKnownCandidate(t *testing.T) {
	calc := NewCostCalculatorWith(mapLookup{
		"upstream-id": {PromptPrice: decimal.NewFromFloat(0.00001), CompletionPrice: decimal.NewFromFloat(0.00002)},
	})

	// Public id unknown, upstream id known → priced by the upstream id.
	got := calc.CalculateAny([]string{"vendor/public-id", "upstream-id"}, 1000, 1000, 0, 0)
	want := decimal.NewFromFloat(0.03)
	if !got.Equal(want) {
		t.Fatalf("expected %s, got %s", want, got)
	}
}

func TestCalculateAnyPublicIDWinsWhenBothKnown(t *testing.T) {
	calc := NewCostCalculatorWith(mapLookup{
		"vendor/public-id": {PromptPrice: decimal.NewFromFloat(0.00003), CompletionPrice: decimal.NewFromFloat(0.00006)},
		"upstream-id":      {PromptPrice: decimal.NewFromFloat(0.00001), CompletionPrice: decimal.NewFromFloat(0.00002)},
	})
	got := calc.CalculateAny([]string{"vendor/public-id", "upstream-id"}, 1000, 0, 0, 0)
	want := decimal.NewFromFloat(0.03)
	if !got.Equal(want) {
		t.Fatalf("expected the public id's rate %s, got %s", want, got)
	}
}

func TestCalculateAnyFallsBackWhenNoCandidateMatches(t *testing.T) {
	calc := NewCostCalculatorWith(mapLookup{})
	got := calc.CalculateAny([]string{"", "unknown-model"}, 1_000_000, 1_000_000, 0, 0)
	// fallbackPrice is $3/$6 per 1M.
	want := decimal.NewFromInt(9)
	if !got.Equal(want) {
		t.Fatalf("expected fallback %s, got %s", want, got)
	}
}
