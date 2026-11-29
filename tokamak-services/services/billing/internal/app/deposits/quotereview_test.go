package deposits_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// Real Postgres plus the local provider fake: a stale review must roll back the
// claim and deposit, and must never create/confirm a saved-card intent.
func TestReviewedQuoteGuardsSavedCardAndPreservesReplay(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x2091)
	card := h.saveCard(t, subject, "quote-card", "visa", "4242")
	quote, err := h.svc.Quote(ctx, deposits.QuoteRequest{SubjectID: subject, Amount: "25", Currency: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	if quote.Quote.Principal != "25.000000000000" || quote.Quote.Fee != "1.380000000000" || quote.Quote.Gross != "26.380000000000" {
		t.Fatalf("quote: %+v", quote)
	}
	intentsBefore, _, _, _, _ := h.stripe.selfServeCounts()
	rows, err := h.store.ListDepositsBySubject(ctx, billing.DepositHistoryQuery{SubjectID: subject})
	if err != nil || len(rows) != 0 {
		t.Fatalf("quote created deposits: %d, %v", len(rows), err)
	}

	req := deposits.CreateRequest{SubjectID: subject, Amount: "25", Currency: "USD", Mode: "elements",
		ClientOpKey: "reviewed-first", PaymentMethodID: card.ProviderPaymentMethodID, ReviewedQuoteID: quote.ReviewID}
	first, err := h.svc.Create(ctx, req)
	if err != nil {
		t.Fatal(err)
	}

	// The immutable successor changes the total while leaving the principal valid.
	pool := h.pool(t)
	cut := h.now.Add(time.Second)
	if _, err := pool.Exec(ctx, `UPDATE fee_schedules SET effective_to = $1 WHERE fee_schedule_id = 'launch-usd-v1'`, cut); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO fee_schedules
		(fee_schedule_id, version, currency, effective_from, percentage_rate, min_fee_minor,
		 min_principal_minor, max_principal_minor, minor_unit_scale, rounding_mode)
		VALUES ('review-usd-v2', 2, 'USD', $1, 0.10, 80, 500, 2500000, 2, 'half_up')`, cut); err != nil {
		t.Fatal(err)
	}
	h.advance(time.Minute)
	newReq := req
	newReq.ClientOpKey = "reviewed-second"
	_, err = h.svc.Create(ctx, newReq)
	var refusal *billing.ProtocolError
	if !errors.As(err, &refusal) || refusal.Code != "reviewed_quote_changed" {
		t.Fatalf("stale quote error: %v", err)
	}
	if after, _, _, _, _ := h.stripe.selfServeCounts(); after != intentsBefore+1 {
		t.Fatalf("stale review reached provider: %d", after)
	}
	if dep, err := h.store.ReadPurchaseQuote(ctx, subject, newReq.ClientOpKey); err != nil || dep != nil {
		t.Fatalf("stale review left claim: %v %v", dep, err)
	}
	rows, err = h.store.ListDepositsBySubject(ctx, billing.DepositHistoryQuery{SubjectID: subject})
	if err != nil || len(rows) != 1 {
		t.Fatalf("stale review left orphan deposit: %d %v", len(rows), err)
	}

	// Lost-response recovery prices the EXISTING purchase from its original row.
	recovery, err := h.svc.Quote(ctx, deposits.QuoteRequest{SubjectID: subject, Amount: "25.00", Currency: "USD", ClientOpKey: req.ClientOpKey})
	if err != nil {
		t.Fatal(err)
	}
	if !recovery.Replayed || recovery.DepositID != first.DepositID || recovery.Quote.Gross != "26.380000000000" {
		t.Fatalf("recovery repriced: %+v", recovery)
	}
	again, err := h.svc.Create(ctx, req)
	if err != nil || !again.Replayed || again.DepositID != first.DepositID || again.Quote.Gross != "26.380000000000" {
		t.Fatalf("replay: %+v %v", again, err)
	}
	if after, _, _, _, _ := h.stripe.selfServeCounts(); after != intentsBefore+1 {
		t.Fatal("replay created another intent")
	}

	fresh, err := h.svc.Quote(ctx, deposits.QuoteRequest{SubjectID: subject, Amount: "25", Currency: "USD", ClientOpKey: newReq.ClientOpKey})
	if err != nil || fresh.Replayed || fresh.Quote.Gross != "27.500000000000" {
		t.Fatalf("fresh quote: %+v %v", fresh, err)
	}
	newReq.ReviewedQuoteID = fresh.ReviewID
	if _, err := h.svc.Create(ctx, newReq); err != nil {
		t.Fatalf("reviewed successor: %v", err)
	}

	foreign := h.subject(t, 0x2092)
	if dep, err := h.store.ReadPurchaseQuote(ctx, foreign, req.ClientOpKey); err != nil || dep != nil {
		t.Fatalf("foreign quote leak: %v %v", dep, err)
	}
	_, err = h.svc.Quote(ctx, deposits.QuoteRequest{SubjectID: subject, Amount: "50", Currency: "USD", ClientOpKey: req.ClientOpKey})
	if !errors.As(err, &refusal) || refusal.Code != billing.CodePurchaseKeyConflict {
		t.Fatalf("changed recovery amount: %v", err)
	}
	h.assertInvariants(t)
}
