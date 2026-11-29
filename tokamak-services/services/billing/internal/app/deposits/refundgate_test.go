package deposits_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// The §5 B4b gate suite: eligibility, exactly-once settlement, the webhook race,
// convergence, claiming, and the sweep — every case against the real store and the
// fake provider, because what is under test is the money.

// creditedDeposit stands up the ordinary precondition: a deposit created, paid at
// the provider, and credited through the inbox — the state every refund starts
// from.
func creditedDeposit(t *testing.T, h *harness, subject, op, amount string) (billing.Deposit, *fakeSession) {
	t.Helper()
	res := h.create(t, subject, op, amount)
	sess := h.stripe.pay(res.SessionID)
	h.deliver(t, checkoutCompletedEvent("evt_"+op, sess, false))
	h.assertCreditedOnce(t, subject, res.DepositID, amount)
	return h.deposit(t, res.DepositID), sess
}

func refundReq(depositID string) deposits.RefundDepositRequest {
	return deposits.RefundDepositRequest{
		DepositID: depositID, Actor: "oncall@tokamak", Reason: "gate test",
	}
}

// refusalConditions unwraps the LG-22 refusal's named conditions.
func refusalConditions(t *testing.T, err error) []string {
	t.Helper()
	var pe *billing.ProtocolError
	if !errors.As(err, &pe) {
		t.Fatalf("expected a protocol error, got %v", err)
	}
	if pe.Code != billing.CodeRefundNotEligible {
		t.Fatalf("expected %s, got %s (%s)", billing.CodeRefundNotEligible, pe.Code, pe.Message)
	}
	return pe.Conditions
}

func assertCondition(t *testing.T, err error, want string) {
	t.Helper()
	for _, c := range refusalConditions(t, err) {
		if c == want {
			return
		}
	}
	t.Fatalf("refusal did not name %s: %v", want, err)
}

// countRefundDebits counts refund_debit effects for a DEPOSIT by joining through
// its orders, because the effect's source id is the ORDER (RefundDebitSource),
// not the deposit — the deposit can in principle have several orders over its
// lifetime and each effect must name the one that moved the money.
func countRefundDebits(t *testing.T, h *harness, depositID string) int {
	t.Helper()
	var n int
	if err := h.pool(t).QueryRow(context.Background(), `
SELECT count(*) FROM ledger_effects e
JOIN refund_orders o ON o.refund_order_id::text = e.source_id
WHERE e.effect_type = 'refund_debit' AND o.deposit_id = $1::uuid`, depositID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// countReversals counts external-reversal effects touching a deposit, matched on
// the payload's deposit id because a reversal's source is the provider object.
func countReversals(t *testing.T, h *harness, depositID string) int {
	t.Helper()
	var n int
	if err := h.pool(t).QueryRow(context.Background(), `
SELECT count(*) FROM ledger_effects
WHERE effect_type = 'reversal' AND payload->>'deposit_id' = $1`, depositID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestRefundEligibilityMatrix walks every failing condition, one subtest each,
// asserting the refusal NAMES the condition — because the codes are the operator's
// vocabulary and a refusal that names the wrong rule is a support incident.
func TestRefundEligibilityMatrix(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	t.Run("R1 outside the 24h window", func(t *testing.T) {
		subject := h.subject(t, 0xB4B1)
		dep, _ := creditedDeposit(t, h, subject, "r1", "25.00")
		h.advance(25 * time.Hour)
		_, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
		assertCondition(t, err, billingcontract.RefundR1WithinWindow)
	})

	t.Run("R2 settled spend on the grant", func(t *testing.T) {
		subject := h.subject(t, 0xB4B2)
		dep, _ := creditedDeposit(t, h, subject, "r2", "25.00")
		// Spend one dollar from the wallet: authorize then capture, which allocates
		// against the deposit's lot — the grant is no longer whole.
		if _, err := h.store.Authorize(ctx, billing.AuthorizeCommand{
			ChargeEventID: "r2-ce", SubjectID: subject, MaxAmount: money.MustParse("1.00"),
			Currency: "USD", PricingVersion: "pv-1", OperationEpoch: h.now, Now: h.now,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.Resolve(ctx, billing.ResolveCommand{
			ChargeEventID: "r2-ce",
			Resolution: billing.Resolution{
				Kind: "CAPTURE", ExecutionID: "r2-ex", Currency: "USD",
				PricingVersion: "pv-1", SettlementPolicyVersion: "sp-1",
				RatedActualKnown: true,
				RatedActual:      money.MustParse("1.00"),
				CustomerCharge:   money.MustParse("1.00"),
				AuthorizedAmount: money.MustParse("1.00"),
				LossKind:         "NONE", FenceToken: 1, OccurredAt: h.now,
			},
			OperationEpoch: h.now, Now: h.now,
		}); err != nil {
			t.Fatal(err)
		}
		_, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
		assertCondition(t, err, billingcontract.RefundR2NoSettledSpend)
	})

	t.Run("R3 active authorization hold", func(t *testing.T) {
		subject := h.subject(t, 0xB4B3)
		dep, _ := creditedDeposit(t, h, subject, "r3", "25.00")
		if _, err := h.store.Authorize(ctx, billing.AuthorizeCommand{
			ChargeEventID: "r3-ce", SubjectID: subject, MaxAmount: money.MustParse("2.00"),
			Currency: "USD", PricingVersion: "pv-1", OperationEpoch: h.now, Now: h.now,
		}); err != nil {
			t.Fatal(err)
		}
		_, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
		assertCondition(t, err, billingcontract.RefundR3NoActiveHolds)
	})

	t.Run("R4 a second refund against the same deposit", func(t *testing.T) {
		subject := h.subject(t, 0xB4B4)
		dep, _ := creditedDeposit(t, h, subject, "r4", "25.00")
		// Park the first order mid-flight: the provider answers `pending`, so the
		// order stays PROVIDER_REQUESTED holding the reservation.
		h.stripe.nextRefundCreateStatus = "pending"
		first, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
		if err != nil {
			t.Fatalf("first refund: %v", err)
		}
		if first.Settled || first.Order.State.Terminal() {
			t.Fatalf("fixture: expected an in-flight order, got %+v", first.Order)
		}
		// A second press is the FRIENDLY path: the same order returned, not a
		// refusal and not a second reservation.
		again, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
		if err != nil {
			t.Fatalf("second press: %v", err)
		}
		if again.Created || again.Order.RefundOrderID != first.Order.RefundOrderID {
			t.Fatalf("expected the same in-flight order back, got created=%v id=%s",
				again.Created, again.Order.RefundOrderID)
		}
	})

	t.Run("R5 partial amount refused by name", func(t *testing.T) {
		subject := h.subject(t, 0xB4B5)
		dep, _ := creditedDeposit(t, h, subject, "r5", "25.00")
		req := refundReq(dep.DepositID)
		req.RequestedAmount = "10.00"
		_, err := h.svc.RefundDeposit(ctx, req)
		if err == nil {
			t.Fatal("a partial amount must be refused")
		}
		if !strings.Contains(err.Error(), "10.00") {
			t.Fatalf("the refusal must quote the figure the admin typed: %v", err)
		}
	})

	t.Run("R6 frozen wallet", func(t *testing.T) {
		subject := h.subject(t, 0xB4B6)
		dep, _ := creditedDeposit(t, h, subject, "r6", "25.00")
		if _, err := h.store.AcquireFreezeHold(ctx, billing.AcquireFreezeHoldCommand{
			SubjectID: subject, Kind: billing.FreezeHoldManual, Key: "r6-hold",
			Reason: "gate test", Actor: "test", Now: h.now,
		}); err != nil {
			t.Fatal(err)
		}
		_, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
		assertCondition(t, err, billingcontract.RefundR6NotFrozen)
	})

	t.Run("R8 the deposit repaid debt on arrival", func(t *testing.T) {
		subject := h.subject(t, 0xB4B8)
		debt := h.manufactureDebt(t, subject, "r8", "10.00")
		if !debt.IsPositive() {
			t.Fatal("fixture: expected debt")
		}
		// This purchase repays the $10 debt first and mints a $15 lot — a deposit
		// that repaid ANY debt is ineligible for the unused refund (plan D4).
		// Credited inline rather than via creditedDeposit: assertCreditedOnce
		// expects a whole grant, and this one is deliberately split.
		res := h.create(t, subject, "r8-pay", "25.00")
		sess := h.stripe.pay(res.SessionID)
		h.deliver(t, checkoutCompletedEvent("evt_r8-pay", sess, false))
		_, err := h.svc.RefundDeposit(ctx, refundReq(res.DepositID))
		assertCondition(t, err, billingcontract.RefundR8NoDebtRepayment)
	})

	t.Run("unpaid deposit (no charge bound)", func(t *testing.T) {
		subject := h.subject(t, 0xB4B9)
		res := h.create(t, subject, "uncredited", "25.00")
		// The charge gate fires before eligibility, and for an unpaid deposit that
		// IS the right refusal: with no charge bound, crash recovery could never
		// answer whether a refund happened. (B4b_deposit_credited guards the
		// charge-bound-but-uncredited shape, which settlement makes unreachable —
		// the same transaction binds the charge and credits.)
		_, err := h.svc.RefundDeposit(ctx, refundReq(res.DepositID))
		assertCondition(t, err, billing.RefundB4bDepositHasCharge)
	})
}

// TestRefundHappyPathExactlyOnce settles a refund and then replays every path
// that could settle it again: the operator verb, the webhook, and the sweep.
func TestRefundHappyPathExactlyOnce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4BA)
	dep, sess := creditedDeposit(t, h, subject, "happy", "25.00")

	out, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	if err != nil {
		t.Fatalf("refund: %v", err)
	}
	if !out.Created || !out.Settled || out.Order.State != billing.RefundOrderSucceeded {
		t.Fatalf("expected a created and settled order, got %+v", out)
	}
	if got := countRefundDebits(t, h, dep.DepositID); got != 1 {
		t.Fatalf("refund_debit effects = %d, want 1", got)
	}
	wallet := h.wallet(t, subject)
	if avail, aerr := wallet.Available(); aerr != nil || !avail.IsZero() {
		t.Fatalf("available after a full refund = %s (%v), want 0", avail, aerr)
	}

	// The operator presses again: the terminal order is returned, nothing moves.
	again, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	if err != nil {
		t.Fatalf("re-press: %v", err)
	}
	if again.Created || again.Settled {
		t.Fatalf("a re-press must replay, got %+v", again)
	}

	// The provider notifies about the refund; the claim pass must recognise it as
	// OURS — no external reversal, no second effect.
	h.deliver(t, chargeRefundedEvent("evt_refunded_happy", sess, false, nil))
	if got := countRefundDebits(t, h, dep.DepositID); got != 1 {
		t.Fatalf("after the webhook: refund_debit effects = %d, want 1", got)
	}
	if got := countReversals(t, h, dep.DepositID); got != 0 {
		t.Fatalf("our own refund must not be reversed as external, got %d reversals", got)
	}

	// And the sweep finds nothing to do.
	h.advance(time.Hour)
	if _, err := h.svc.SweepRefundOrders(ctx, time.Minute, time.Minute, 100); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if got := countRefundDebits(t, h, dep.DepositID); got != 1 {
		t.Fatalf("after the sweep: refund_debit effects = %d, want 1", got)
	}
	h.assertInvariants(t)
}

// TestRefundWebhookBeforeResponse is the race: the provider's notification lands
// while the order is still mid-flight (response lost), and the claim pass — not
// the external path — finishes it.
func TestRefundWebhookBeforeResponse(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4BB)
	dep, sess := creditedDeposit(t, h, subject, "race", "25.00")

	// The create succeeds at the provider and the response is lost: an order
	// parked in PROVIDER_REQUESTED with no bound id.
	h.stripe.dropNextRefundCreateResponse = true
	if _, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID)); err == nil {
		t.Fatal("expected the lost response to surface as an error")
	}
	// The webhook arrives FIRST. The claim pass re-reads the charge, adopts the
	// unclaimed refund of our amount, and settles OUR order.
	h.deliver(t, chargeRefundedEvent("evt_refunded_race", sess, false, nil))
	if got := countRefundDebits(t, h, dep.DepositID); got != 1 {
		t.Fatalf("refund_debit effects = %d, want 1", got)
	}
	if got := countReversals(t, h, dep.DepositID); got != 0 {
		t.Fatalf("the adopted refund must not also reverse externally, got %d", got)
	}
	// The operator's retry then converges as a replay.
	out, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	if err != nil {
		t.Fatalf("retry after the webhook: %v", err)
	}
	if out.Created || out.Settled {
		t.Fatalf("the retry must replay the settled order, got %+v", out)
	}
	if got := h.stripe.refundCreateCount(); got != 1 {
		t.Fatalf("provider refund creates = %d, want exactly 1", got)
	}
	h.assertInvariants(t)
}

// TestRefundSweepResumesLostResponse is the same crash resolved by the SWEEP:
// byte-stable re-drive, one provider create total.
func TestRefundSweepResumesLostResponse(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4BC)
	dep, _ := creditedDeposit(t, h, subject, "resume", "25.00")

	// Case 1 — created, response lost: the sweep's recovery re-reads the CHARGE,
	// finds the unclaimed succeeded refund of our amount, and ADOPTS it. No second
	// create call at all — stronger than a byte-stable replay.
	h.stripe.dropNextRefundCreateResponse = true
	if _, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID)); err == nil {
		t.Fatal("expected the lost response to surface as an error")
	}
	h.advance(5 * time.Minute)
	settled, err := h.svc.SweepRefundOrders(ctx, time.Minute, time.Minute, 100)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if settled != 1 {
		t.Fatalf("sweep settled = %d, want 1", settled)
	}
	if got := h.stripe.refundCreateCount(); got != 1 {
		t.Fatalf("provider create calls = %d, want 1 (the recovery adopts, never re-creates)", got)
	}
	if got := countRefundDebits(t, h, dep.DepositID); got != 1 {
		t.Fatalf("refund_debit effects = %d, want 1", got)
	}
	h.assertInvariants(t)
}

// TestRefundSweepRetriesAFailedCreate is the crash BEFORE the provider stored
// anything: the charge shows no refund, so creating again is safe, and the retry
// presents the SAME idempotency key with the SAME persisted bytes.
func TestRefundSweepRetriesAFailedCreate(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4C1)
	dep, _ := creditedDeposit(t, h, subject, "refail", "25.00")

	h.stripe.failNextRefundCreate = true
	if _, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID)); err == nil {
		t.Fatal("expected the failed create to surface as an error")
	}
	h.advance(5 * time.Minute)
	settled, err := h.svc.SweepRefundOrders(ctx, time.Minute, time.Minute, 100)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if settled != 1 {
		t.Fatalf("sweep settled = %d, want 1", settled)
	}
	if got := h.stripe.refundCreateCount(); got != 2 {
		t.Fatalf("provider create calls = %d, want 2 (failed attempt + safe retry)", got)
	}
	if got := countRefundDebits(t, h, dep.DepositID); got != 1 {
		t.Fatalf("refund_debit effects = %d, want 1", got)
	}
	h.assertInvariants(t)
}

// TestRefundAlreadyRefundedConverges: the provider says charge_already_refunded
// (a dashboard human got there first under our amount — indistinguishable from
// our own lost create past retention), and the saga adopts the existing refund
// rather than failing or double-refunding.
func TestRefundAlreadyRefundedConverges(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4BD)
	dep, sess := creditedDeposit(t, h, subject, "conv", "25.00")

	// A full refund already exists at the provider and nothing of ours claims it.
	h.stripe.refundCharge(sess.ID, "re_foreign_gross", 2500+138, "succeeded")

	out, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	if err != nil {
		t.Fatalf("refund: %v", err)
	}
	// The gross refund out there is NOT ours (wrong amount: ours is the principal
	// only), so our order must FAIL and release its reservation — B4a's external
	// path owns that money. What must never happen is a second provider create
	// succeeding or a refund_debit double-booking.
	if out.Settled {
		t.Fatalf("a foreign full refund must not settle our order: %+v", out)
	}
	if got := countRefundDebits(t, h, dep.DepositID); got != 0 {
		t.Fatalf("refund_debit effects = %d, want 0", got)
	}
	h.assertInvariants(t)
}

// TestRefundReservationReleasedOnFailure: a terminal provider refusal fails the
// order and the credit is the customer's again.
func TestRefundReservationReleasedOnFailure(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4BE)
	dep, _ := creditedDeposit(t, h, subject, "fail", "25.00")

	beforeAvail, berr := h.wallet(t, subject).Available()
	if berr != nil {
		t.Fatal(berr)
	}
	// forceAlreadyRefunded with NO matching refund object is the terminal shape:
	// the provider refuses to create and the charge shows nothing of ours.
	h.stripe.forceAlreadyRefunded = true
	out, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	h.stripe.forceAlreadyRefunded = false
	if err != nil {
		t.Fatalf("the verb reports the outcome, not an error: %v", err)
	}
	if out.Order.State != billing.RefundOrderFailed {
		t.Fatalf("order state = %s, want FAILED", out.Order.State)
	}
	afterAvail, aerr := h.wallet(t, subject).Available()
	if aerr != nil {
		t.Fatal(aerr)
	}
	if afterAvail != beforeAvail {
		t.Fatalf("available before %s != after %s: the reservation leaked",
			beforeAvail, afterAvail)
	}
	if got := countRefundDebits(t, h, dep.DepositID); got != 0 {
		t.Fatalf("refund_debit effects = %d, want 0", got)
	}
	h.assertInvariants(t)
}

// TestExternalRefundStillReverses: the claiming must not swallow a genuinely
// foreign refund — one issued in the dashboard while no order of ours exists.
func TestExternalRefundStillReverses(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4BF)
	dep, sess := creditedDeposit(t, h, subject, "ext", "25.00")

	h.stripe.refundCharge(sess.ID, "re_dashboard_5", 500, "succeeded")
	h.deliver(t, chargeRefundedEvent("evt_ext_refund", sess, false, nil))
	if got := countReversals(t, h, dep.DepositID); got != 1 {
		t.Fatalf("external reversal effects = %d, want 1", got)
	}
	h.assertInvariants(t)
}

// TestRefundPendingThenSettles: an ACH-style refund is created `pending` (no
// money moved yet, order in flight, credit reserved), and the sweep settles it
// once the provider reports success.
func TestRefundPendingThenSettles(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4C0)
	dep, _ := creditedDeposit(t, h, subject, "pend", "25.00")

	h.stripe.nextRefundCreateStatus = "pending"
	out, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	if err != nil {
		t.Fatalf("refund: %v", err)
	}
	if out.Settled || out.Order.ProviderRefundID == "" {
		t.Fatalf("expected a bound, unsettled order, got %+v", out.Order)
	}
	if got := countRefundDebits(t, h, dep.DepositID); got != 0 {
		t.Fatalf("a pending refund must not settle, got %d effects", got)
	}

	h.stripe.settlePendingRefund(out.Order.ProviderRefundID)
	h.advance(5 * time.Minute)
	if _, err := h.svc.SweepRefundOrders(ctx, time.Minute, time.Minute, 100); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if got := countRefundDebits(t, h, dep.DepositID); got != 1 {
		t.Fatalf("refund_debit effects after settle = %d, want 1", got)
	}
	h.assertInvariants(t)
}

// TestRefundPortMissingIs503: a service over a store without the refund port
// answers retryable 503, never a panic and never a refusal of the refund itself.
func TestRefundPortMissingIs503(t *testing.T) {
	h := newHarness(t)
	svc, err := deposits.New(depositStoreOnly{h.store}, h.registry, h.depositConfig(),
		deposits.NewMetrics(), h.clock)
	if err != nil {
		t.Fatal(err)
	}
	_, rerr := svc.RefundDeposit(context.Background(), refundReq("dep_whatever"))
	var pe *billing.ProtocolError
	if !errors.As(rerr, &pe) || pe.Status != 503 || !pe.Retryable {
		t.Fatalf("expected a retryable 503, got %v", rerr)
	}
}

// depositStoreOnly narrows the concrete store to the B3 port, hiding the refund
// and dispute interfaces the same way an older deployment's store would.
type depositStoreOnly struct{ billing.DepositStore }

// TestNoLotRefusalCarriesTheWalletConditions pins the no-lot admission path's
// completeness: a deposit that never credited created no lot, and the earlier
// version answered from the deposit alone — a frozen, indebted wallet was told
// only about the missing credit. Every evaluable condition must travel, because
// the customer told one reason fixes it and asks again.
func TestNoLotRefusalCarriesTheWalletConditions(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4C2)

	// Debt (R7) via a reversal, then a manual freeze hold (R6), then an UNPAID
	// deposit: no lot, no charge bound.
	if debt := h.manufactureDebt(t, subject, "nolot", "10.00"); !debt.IsPositive() {
		t.Fatal("fixture: expected debt")
	}
	if _, err := h.store.AcquireFreezeHold(ctx, billing.AcquireFreezeHoldCommand{
		SubjectID: subject, Kind: billing.FreezeHoldManual, Key: "nolot-hold",
		Reason: "gate test", Actor: "test", Now: h.now,
	}); err != nil {
		t.Fatal(err)
	}
	res := h.create(t, subject, "nolot-unpaid", "25.00")

	_, err := h.svc.RefundDeposit(ctx, refundReq(res.DepositID))
	// SEQUENCE, not membership: the contract orders R-conditions before B4b's.
	want := []string{
		billingcontract.RefundR6NotFrozen,
		billingcontract.RefundR7NoDebt,
		billing.RefundB4bDepositCredited,
		billing.RefundB4bDepositHasCharge,
		billing.RefundB4bGrantBelongsDeposit,
	}
	got := refusalConditions(t, err)
	idx := -1
	for _, w := range want {
		found := -1
		for i, g := range got {
			if g == w {
				found = i
				break
			}
		}
		if found < 0 {
			t.Fatalf("refusal did not name %s: %v", w, got)
		}
		if found <= idx {
			t.Fatalf("condition %s out of order: got %v", w, got)
		}
		idx = found
	}
}
