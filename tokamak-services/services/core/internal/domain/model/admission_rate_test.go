package model

import "testing"

func line(u PriceUnit, a MicroUSD) PriceLine { return PriceLine{Unit: u, Amount: a, Currency: "USD"} }

// The model-wide rate is the per-unit maximum over the active rows of the
// key, whatever their provider or paused state; inactive rows do not count.
// An offering with a price of its own is admitted at it, one with none at
// the rate.
func TestModelKeyRateAndAdmissionBillable(t *testing.T) {
	rows := []*ProviderModel{
		{ID: 1, Active: true, Pricing: Pricing{Lines: []PriceLine{line(Per1KPromptTokens, 3)}}},
		{ID: 2, Active: true, PausedReason: PausedReasonAdmin, Pricing: Pricing{Lines: []PriceLine{line(Per1KPromptTokens, 5), line(Per1KCompletionTokens, 2)}}},
		{ID: 3, Active: false, Pricing: Pricing{Lines: []PriceLine{line(Per1KCompletionTokens, 99)}}},
		nil,
	}
	rate := ModelKeyRate(rows)
	want := []PriceLine{line(Per1KCompletionTokens, 2), line(Per1KPromptTokens, 5)}
	if PricingHash(rate.Lines) != PricingHash(want) || len(rate.Lines) != 2 || rate.Lines[0].Unit != Per1KCompletionTokens {
		t.Fatalf("rate %+v; want %+v, sorted by unit", rate, want)
	}

	unpriced := &ProviderModel{ID: 4, Active: true}
	if !AdmissionBillable(unpriced, rows) {
		t.Fatal("an unpriced text offering is admitted at a complete model-wide rate")
	}
	if AdmissionBillable(unpriced, rows[:1]) {
		t.Fatal("a prompt-only model-wide rate does not bill text")
	}
	own := &ProviderModel{ID: 5, Active: true, Pricing: Pricing{Lines: []PriceLine{line(Per1KPromptTokens, 1)}}}
	if AdmissionBillable(own, rows) {
		t.Fatal("an offering with a price of its own is judged by it, not by the model-wide rate")
	}
	if AdmissionBillable(nil, rows) {
		t.Fatal("no offering is not billable")
	}
}
