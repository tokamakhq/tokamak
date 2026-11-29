package usagetracking

import (
	"github.com/shopspring/decimal"
	"testing"
	"tokamak/core/internal/domain/tokenusage"
)

type countingEvidenceLookup struct{ calls int }

func (l *countingEvidenceLookup) Lookup(string) (tokenusage.ModelPrice, bool) {
	panic("unexpected second lookup")
}
func (l *countingEvidenceLookup) LookupWithBasis(string) (tokenusage.ModelPrice, bool, string) {
	l.calls++
	return tokenusage.ModelPrice{PromptPrice: decimal.RequireFromString("0.25"), CompletionPrice: decimal.RequireFromString("0.5")}, true, "catalog_estimate"
}
func TestNormalizeUsesOnePriceSnapshotForCostBasisAndVersion(t *testing.T) {
	old := tokenusage.DefaultPriceLookup()
	t.Cleanup(func() { tokenusage.SetDefaultPriceLookup(old) })
	lookup := &countingEvidenceLookup{}
	tokenusage.SetDefaultPriceLookup(lookup)
	event := (UsageEvent{Model: "model", InputTokens: 2, OutputTokens: 3}).normalize()
	if lookup.calls != 1 {
		t.Fatalf("lookups=%d", lookup.calls)
	}
	if !event.CostUSD.Equal(decimal.NewFromInt(2)) || event.CostBasis != "catalog_estimate" || event.PricingVersion == nil {
		t.Fatalf("inconsistent pricing evidence: %+v", event)
	}
}
