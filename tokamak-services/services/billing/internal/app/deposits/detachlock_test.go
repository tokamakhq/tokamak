package deposits_test

import (
	"context"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// TestASlowProviderDetachDoesNotBlockTheWallet reproduces the second risk of the overlapping auto-top-up pass.
//
// A card detach used to call the provider INSIDE the wallet transaction, after
// `SELECT … FOR UPDATE` on the wallet row. That row lock is the money lock:
// every authorization, settlement, purchase claim and auto top-up for the wallet
// takes it. So a slow provider detach (bounded only by a 10 s timeout) stalled
// the organisation's inference admission for as long as the provider took.
//
// The fake parks the detach at the provider; while it is parked, a credit
// authorization on the same wallet must complete promptly. Then the parked
// detach is released and must still land with its usual effects.
func TestASlowProviderDetachDoesNotBlockTheWallet(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x2531)
	h.creditedDeposit(t, subject, "detach-lock", "20")
	first := h.saveCard(t, subject, "si-dl-1", "visa", "4242")
	second := h.saveCard(t, subject, "si-dl-2", "mastercard", "5555")
	if !first.IsDefault {
		t.Fatalf("the first card must be the default: %+v", first)
	}

	hold := h.stripe.holdNext(&h.stripe.detachHold)
	type detachOut struct {
		res billing.DetachResult
		err error
	}
	detached := make(chan detachOut, 1)
	go func() {
		res, err := h.svc.DetachPaymentMethod(ctx, subject, first.PaymentMethodID)
		detached <- detachOut{res, err}
	}()
	select {
	case <-hold.arrived:
	case <-time.After(20 * time.Second):
		t.Fatal("the detach never reached the provider")
	}

	// A money operation on the same wallet while the provider is still answering.
	actx, cancel := context.WithTimeout(ctx, 3*time.Second)
	started := time.Now()
	_, aerr := h.store.Authorize(actx, billing.AuthorizeCommand{
		ChargeEventID: "detach-lock-ce", SubjectID: subject, MaxAmount: money.MustParse("1"),
		Currency: "USD", PricingVersion: "pv-1", OperationEpoch: h.now, Now: h.now,
	})
	waited := time.Since(started)
	cancel()
	close(hold.release)
	out := <-detached

	t.Logf("authorize during a parked provider detach: err=%v after %s", aerr, waited)
	if aerr != nil {
		t.Fatalf("an authorization on the wallet was blocked by an in-flight provider detach "+
			"(err=%v after %s); the provider call must not run under the wallet lock", aerr, waited)
	}
	if out.err != nil {
		t.Fatalf("detach: %v", out.err)
	}
	if out.res.Detached.Attached() {
		t.Fatalf("the detach must land once the provider answers: %+v", out.res.Detached)
	}
	if out.res.PromotedDefault == nil || out.res.PromotedDefault.PaymentMethodID != second.PaymentMethodID {
		t.Fatalf("detaching the default must promote the remaining card, got %+v", out.res.PromotedDefault)
	}
	if h.stripe.cardsByID[first.ProviderPaymentMethodID].CustomerID != "" {
		t.Fatal("the provider must have detached the card")
	}
	h.assertInvariants(t)
}

// TestConcurrentDetachesStillRespectTheLastCardRule pins what the old wallet
// lock was protecting, now that the provider call no longer runs under it: two
// detaches of a two-card wallet with auto top-up on must not both reach the
// provider. The second waits for the card lock while the first is parked at the
// provider, re-reads, and is refused before the provider hears of it.
func TestConcurrentDetachesStillRespectTheLastCardRule(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x2532)
	first := h.saveCard(t, subject, "si-cd-1", "visa", "4242")
	second := h.saveCard(t, subject, "si-cd-2", "mastercard", "5555")
	if _, err := h.svc.SetAutoTopup(ctx, deposits.SetAutoTopupRequest{
		SubjectID: subject, Enabled: true, Threshold: "5", Amount: "20",
	}); err != nil {
		t.Fatalf("enable: %v", err)
	}
	h.stripe.mu.Lock()
	detachesBefore := h.stripe.cardDetaches
	h.stripe.mu.Unlock()

	hold := h.stripe.holdNext(&h.stripe.detachHold)
	firstDone := make(chan error, 1)
	go func() {
		_, err := h.svc.DetachPaymentMethod(ctx, subject, first.PaymentMethodID)
		firstDone <- err
	}()
	select {
	case <-hold.arrived:
	case <-time.After(20 * time.Second):
		t.Fatal("the first detach never reached the provider")
	}
	secondDone := make(chan error, 1)
	go func() {
		_, err := h.svc.DetachPaymentMethod(ctx, subject, second.PaymentMethodID)
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		t.Fatalf("the second detach finished (%v) while the first was still at the provider; "+
			"it must wait for the card lock", err)
	case <-time.After(500 * time.Millisecond):
	}
	close(hold.release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first detach: %v", err)
	}
	err := <-secondDone
	if pe := billing.AsProtocolError(err); pe == nil || pe.Status != 409 {
		t.Fatalf("the second detach left auto top-up with no card: err = %v; want 409", err)
	}
	h.stripe.mu.Lock()
	detaches := h.stripe.cardDetaches - detachesBefore
	h.stripe.mu.Unlock()
	if detaches != 1 {
		t.Fatalf("provider detaches = %d; want exactly 1", detaches)
	}
	cards, err := h.svc.ListPaymentMethods(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 1 || cards[0].PaymentMethodID != second.PaymentMethodID || !cards[0].IsDefault {
		t.Fatalf("after the race the remaining card must be attached and default, got %+v", cards)
	}
}

// TestAReconcileThatOvertakesADetachStillPromotesTheDefault pins the race the
// unlocked provider call opens: while a detach of the default card is at the
// provider, a card-list read reconciles, sees the card gone and records the
// detach first. The detach then finds the row already detached and must still
// leave the wallet with a default, or a live auto top-up policy is silently
// skipped (its candidate query requires an attached default card).
func TestAReconcileThatOvertakesADetachStillPromotesTheDefault(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x2533)
	first := h.saveCard(t, subject, "si-rd-1", "visa", "4242")
	second := h.saveCard(t, subject, "si-rd-2", "mastercard", "5555")
	if _, err := h.svc.SetAutoTopup(ctx, deposits.SetAutoTopupRequest{
		SubjectID: subject, Enabled: true, Threshold: "5", Amount: "20",
	}); err != nil {
		t.Fatalf("enable: %v", err)
	}

	hold := h.stripe.holdNext(&h.stripe.detachHold)
	detached := make(chan billing.DetachResult, 1)
	failed := make(chan error, 1)
	go func() {
		res, err := h.svc.DetachPaymentMethod(ctx, subject, first.PaymentMethodID)
		if err != nil {
			failed <- err
			return
		}
		detached <- res
	}()
	select {
	case <-hold.arrived:
	case <-time.After(20 * time.Second):
		t.Fatal("the detach never reached the provider")
	}
	// The list read: the provider no longer lists the first card.
	if _, err := h.store.ReconcilePaymentMethods(ctx, subject, billing.ProviderStripe,
		[]billing.ProviderPaymentMethod{{Provider: billing.ProviderStripe, ID: second.ProviderPaymentMethodID, Usable: true, Brand: "mastercard", Last4: "5555"}},
		[]string{first.ProviderPaymentMethodID, second.ProviderPaymentMethodID}, h.now); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	close(hold.release)
	select {
	case err := <-failed:
		t.Fatalf("detach: %v", err)
	case <-detached:
	}

	cards, err := h.svc.ListPaymentMethods(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 1 || cards[0].PaymentMethodID != second.PaymentMethodID || !cards[0].IsDefault {
		t.Fatalf("the remaining card must be attached and default, got %+v", cards)
	}
	h.assertInvariants(t)
}

// TestAReconcileThatDropsTheDefaultPromotesAnother covers the same gap without
// a detach in flight: the default card was removed at the provider (its
// dashboard), and the next list read must hand the default on.
func TestAReconcileThatDropsTheDefaultPromotesAnother(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x2534)
	first := h.saveCard(t, subject, "si-rp-1", "visa", "4242")
	second := h.saveCard(t, subject, "si-rp-2", "mastercard", "5555")
	if !first.IsDefault {
		t.Fatalf("the first card must be the default: %+v", first)
	}
	cards, err := h.store.ReconcilePaymentMethods(ctx, subject, billing.ProviderStripe,
		[]billing.ProviderPaymentMethod{{Provider: billing.ProviderStripe, ID: second.ProviderPaymentMethodID, Usable: true, Brand: "mastercard", Last4: "5555"}},
		[]string{first.ProviderPaymentMethodID, second.ProviderPaymentMethodID}, h.now)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(cards) != 1 || cards[0].PaymentMethodID != second.PaymentMethodID || !cards[0].IsDefault {
		t.Fatalf("the remaining card must be attached and default, got %+v", cards)
	}
	h.assertInvariants(t)
}
