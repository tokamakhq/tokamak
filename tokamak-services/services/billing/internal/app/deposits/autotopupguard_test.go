package deposits_test

import (
	"context"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// TestAnAutoTopupWhoseWalletClimbedBackAboveThresholdIsRefusedAtTheClaim pins the
// fourth predicate of the claim-time re-check.
//
// The job scans its candidates with no lock and then works through them
// serially, a provider round-trip each, so a wallet late in a batch was selected
// minutes before its turn — long enough for its owner to top up by hand. The
// claim re-asserts enabled / not frozen / no debt under the wallet lock; it must
// re-assert BELOW THRESHOLD too, or the customer who just bought credit is
// charged a second time for a balance that is no longer low.
func TestAnAutoTopupWhoseWalletClimbedBackAboveThresholdIsRefusedAtTheClaim(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x2020)
	card := h.saveCard(t, subject, "si-thr", "visa", "4242")
	if _, err := h.svc.SetAutoTopup(ctx, deposits.SetAutoTopupRequest{
		SubjectID: subject, Enabled: true, Threshold: "5", Amount: "20",
	}); err != nil {
		t.Fatalf("enable: %v", err)
	}
	// Selected at zero balance — then the customer's own purchase lands.
	h.creditedDeposit(t, subject, "own-topup", "20")
	if w := h.wallet(t, subject); !w.LedgerBalance.IsPositive() {
		t.Fatalf("the manual purchase must have credited the wallet, balance = %s", w.LedgerBalance)
	}

	intentsBefore, _, _, _, _ := h.stripe.selfServeCounts()
	_, err := h.svc.Create(ctx, deposits.CreateRequest{
		SubjectID:       subject,
		ClientOpKey:     billing.AutoTopupClientKey("wallet", 7),
		Amount:          "20",
		Currency:        "USD",
		Kind:            billing.DepositKindAutoTopup,
		PaymentMethodID: card.ProviderPaymentMethodID,
		OffSession:      true,
	})
	pe := billing.AsProtocolError(err)
	if pe == nil || pe.Code != billing.CodeAutoTopupNotEligible {
		t.Fatalf("an unattended charge for a wallet no longer below its threshold = %v; want %s", err,
			billing.CodeAutoTopupNotEligible)
	}
	if intentsAfter, _, _, _, _ := h.stripe.selfServeCounts(); intentsAfter != intentsBefore {
		t.Fatal("the provider was asked to charge a card for a balance that was no longer low")
	}
	// The policy itself is untouched: nothing was declined, nothing is disabled.
	policy, _ := h.svc.ReadAutoTopup(ctx, subject)
	if !policy.Enabled || policy.Failures != 0 || policy.DisabledReason != "" {
		t.Fatalf("a refused claim is not a card verdict; policy = %+v", policy)
	}
	// And the job agrees: the wallet is simply not a candidate any more.
	res, err := h.svc.RunAutoTopup(ctx, 30*time.Second)
	if err != nil || res.Candidates != 0 {
		t.Fatalf("a wallet above its threshold is not a candidate: %+v %v", res, err)
	}
	h.assertInvariants(t)
}

// TestAnAutoTopupWhoseAmountTheScheduleNowRefusesIsSwitchedOff pins the
// permanent-refusal path in the job.
//
// SetAutoTopup validates the amount against the fee schedule once, at set-time.
// When finance tightens the schedule afterwards the stored amount is refused by
// the purchase path's quote on every pass, before any provider call. That used
// to be logged as a plain "error" — which by design never counts towards
// MaxFailures, because it is not a card verdict — so the policy stayed armed and
// the job refused it every interval forever with nothing telling the customer.
// A deterministic refusal switches the policy off on the spot with its own
// reason, so the GET says what to change (the amount, not the card).
func TestAnAutoTopupWhoseAmountTheScheduleNowRefusesIsSwitchedOff(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x2021)
	h.saveCard(t, subject, "si-sched", "visa", "4242")
	if _, err := h.svc.SetAutoTopup(ctx, deposits.SetAutoTopupRequest{
		SubjectID: subject, Enabled: true, Threshold: "10", Amount: "20",
	}); err != nil {
		t.Fatalf("enable at the launch schedule's terms: %v", err)
	}

	// Finance tightens the schedule: the launch row is retired at this instant
	// and a successor with a $50 minimum takes over. $20 is now unsellable.
	pool := h.pool(t)
	cut := h.now.Add(time.Second)
	if _, err := pool.Exec(ctx,
		`UPDATE fee_schedules SET effective_to = $1 WHERE fee_schedule_id = 'launch-usd-v1'`, cut); err != nil {
		t.Fatalf("retire the launch schedule: %v", err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO fee_schedules
  (fee_schedule_id, version, currency, effective_from, percentage_rate,
   min_fee_minor, min_principal_minor, max_principal_minor, minor_unit_scale, rounding_mode)
VALUES ('tight-usd-v2', 2, 'USD', $1, 0.06, 80, 5000, 2500000, 2, 'half_up')`, cut); err != nil {
		t.Fatalf("insert the tightened successor: %v", err)
	}
	h.advance(time.Minute)

	intentsBefore, _, _, _, _ := h.stripe.selfServeCounts()
	res, err := h.svc.RunAutoTopup(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res.Candidates != 1 || res.Declined != 1 || res.Errors != 0 || res.Charged != 0 {
		t.Fatalf("one candidate, switched off, no error and no charge; got %+v", res)
	}
	if intentsAfter, _, _, _, _ := h.stripe.selfServeCounts(); intentsAfter != intentsBefore {
		t.Fatal("the provider was asked to charge an amount this deployment refuses to sell")
	}
	policy, err := h.svc.ReadAutoTopup(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	if policy.Enabled || policy.DisabledReason != billing.AutoTopupDisabledAmountNotPurchasable {
		t.Fatalf("the policy must be off with the amount-not-purchasable reason, got %+v", policy)
	}
	if policy.Failures != 1 {
		t.Fatalf("the refusal is recorded once, not counted up to MaxFailures; failures = %d", policy.Failures)
	}
	deps, _ := h.store.ListDepositsBySubject(ctx, billing.DepositHistoryQuery{SubjectID: subject})
	if len(deps) != 0 {
		t.Fatalf("a refusal before the provider is asked leaves no deposit behind, found %d", len(deps))
	}

	// The next pass has nothing to do: a disabled policy is not a candidate, so
	// the refusal does not repeat every interval.
	h.advance(time.Minute)
	res, err = h.svc.RunAutoTopup(ctx, 30*time.Second)
	if err != nil || res.Candidates != 0 {
		t.Fatalf("a switched-off policy is not a candidate: %+v %v", res, err)
	}

	// The remedy is a new amount, and re-enabling with one clears the reason.
	if _, err := h.svc.SetAutoTopup(ctx, deposits.SetAutoTopupRequest{
		SubjectID: subject, Enabled: true, Threshold: "10", Amount: "20",
	}); billing.AsProtocolError(err) == nil {
		t.Fatalf("re-enabling at the refused amount must be refused by the same quote, got %v", err)
	}
	policy, err = h.svc.SetAutoTopup(ctx, deposits.SetAutoTopupRequest{
		SubjectID: subject, Enabled: true, Threshold: "10", Amount: "50",
	})
	if err != nil {
		t.Fatalf("re-enable at the new minimum: %v", err)
	}
	if !policy.Enabled || policy.DisabledReason != "" || policy.Failures != 0 {
		t.Fatalf("a re-enable at a sellable amount clears the reason and the count, got %+v", policy)
	}
	h.assertInvariants(t)
}
