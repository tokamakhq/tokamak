package billing

import (
	"testing"
	"time"

	"tokamak/billing/internal/domain/money"
)

func TestQuoteReviewBindsEconomicTermsAndPayer(t *testing.T) {
	q := FeeQuote{ScheduleID: "v1", Currency: "USD", PrincipalMinor: 2500, FeeMinor: 138, GrossMinor: 2638, PrincipalAmount: money.MustParse("25"), MinorUnitScale: 2}
	id := QuoteReviewID("org_a", q)
	later := q
	later.QuotedAt = time.Now()
	if err := ValidateQuoteReview("org_a", later, id); err != nil {
		t.Fatal(err)
	}
	if err := ValidateQuoteReview("org_b", q, id); err == nil {
		t.Fatal("foreign payer accepted")
	}
	for _, mutate := range []func(*FeeQuote){
		func(q *FeeQuote) { q.FeeMinor++ }, func(q *FeeQuote) { q.GrossMinor++ }, func(q *FeeQuote) { q.TaxMinor++ },
		func(q *FeeQuote) { q.ScheduleID = "v2" }, func(q *FeeQuote) { q.Currency = "EUR" }, func(q *FeeQuote) { q.PrincipalMinor++ },
	} {
		changed := q
		mutate(&changed)
		if err := ValidateQuoteReview("org_a", changed, id); err == nil {
			t.Fatal("changed terms accepted")
		}
	}
	if err := ValidateQuoteReview("org_a", q, ""); err != nil {
		t.Fatal("legacy client compatibility lost")
	}
}
