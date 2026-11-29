package deposits_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// The B4b pre-merge verdict, in tests.
//
// Every case here is a defect the §5 gate suite could not see, and most of them
// were invisible for one of two reasons worth naming, because they generalise:
//
//  1. THE PROVIDER'S IDEMPOTENCY WINDOW HID A DOUBLE CREATE. Stripe remembers a
//     key for about 24 hours, so every test in a suite that runs in seconds gets
//     its re-drives answered by the provider's own replay. A recovery path that
//     would create a SECOND refund outside the window passes anyway. The fake now
//     has an EVICT control, and the assertion is on the number of provider refund
//     OBJECTS rather than on ledger effects — a second refund that has not settled
//     yet writes no effect at all, so an effect count of one is consistent with two
//     refunds on their way to a customer's bank.
//
//  2. THE HAPPY PATH BUILT ITS OWN INPUT. The persisted provider request was only
//     ever assembled by the one caller that assembled it correctly, so no test
//     could distinguish "the body is verified" from "the body happens to be right".
//     Those cases call the STORE directly with a hand-built body, which is exactly
//     what an internal caller regression would do.

// refundOrderRow reads an order back from the store, for the assertions about
// columns the outcome struct does not carry.
func refundOrderRow(t *testing.T, h *harness, orderID string) billing.RefundOrder {
	t.Helper()
	o, err := h.store.ReadRefundOrder(context.Background(), orderID)
	if err != nil {
		t.Fatalf("read refund order %s: %v", orderID, err)
	}
	return o
}

// refundInputFor builds the provider request body the service would build, so a
// store-level test can present an HONEST body and then mutate exactly one field.
func refundInputFor(dep billing.Deposit, orderID string) billing.RefundPaymentInput {
	return billing.RefundPaymentInput{
		RefundOrderID:   orderID,
		DepositID:       dep.DepositID,
		ChargeID:        dep.ProviderChargeID,
		PaymentIntentID: dep.ProviderPaymentID,
		AmountMinor:     dep.Quote.PrincipalMinor,
		Currency:        dep.Quote.Currency,
		Reason:          "requested_by_customer",
		IdempotencyKey:  billing.RefundIdempotencyKey(orderID),
	}
}

// reserveCommandFor is the reservation the operator verb would issue.
func reserveCommandFor(
	t *testing.T, h *harness, dep billing.Deposit, orderID string, in billing.RefundPaymentInput,
) billing.ReserveRefundCommand {
	t.Helper()
	body, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	return billing.ReserveRefundCommand{
		RefundOrderID:        orderID,
		DepositID:            dep.DepositID,
		Actor:                "oncall@tokamak",
		Reason:               "verdict test",
		RequestedAmount:      dep.Quote.PrincipalAmount,
		RequestedAmountMinor: dep.Quote.PrincipalMinor,
		Currency:             dep.Quote.Currency,
		ProviderRequest:      body,
		Now:                  h.now,
	}
}

func availableOf(t *testing.T, h *harness, subject string) money.Amount {
	t.Helper()
	avail, err := h.wallet(t, subject).Available()
	if err != nil {
		t.Fatal(err)
	}
	return avail
}

// ─────────────────────────────────────────────────────────────────────────────
// BLOCKER-1 — a PENDING refund is a refund that exists
// ─────────────────────────────────────────────────────────────────────────────

// TestRefundRecoveryDoesNotDuplicateAPendingCreateAfterKeyEviction is the blocker,
// reproduced.
//
// The sequence, all of it ordinary:
//
//	create a `pending` refund   → the object exists; amount_refunded is still 0
//	                              and the charge's SETTLED refund list is empty
//	lose the response           → our order is PROVIDER_REQUESTED, unbound
//	the key ages out            → the provider has forgotten the request
//	the sweep resumes           → and the old recovery saw "nothing refunded",
//	                              concluded the create never happened, and created
//	                              a second refund of the customer's money
//
// The recovery now reads the COMPLETE refund list at every status, finds the refund
// carrying this order's own tag, and BINDS it. One provider refund object, whatever
// the clock has done to the idempotency record.
func TestRefundRecoveryDoesNotDuplicateAPendingCreateAfterKeyEviction(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4D1)
	dep, sess := creditedDeposit(t, h, subject, "evict", "25.00")

	h.stripe.nextRefundCreateStatus = "pending"
	h.stripe.dropNextRefundCreateResponse = true
	lost, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	if err == nil {
		t.Fatal("expected the lost response to surface as an error")
	}
	orderID := lost.Order.RefundOrderID
	if orderID == "" {
		t.Fatalf("the verb must hand back the order it opened: %+v", lost)
	}
	if got := h.stripe.refundObjectsOnCharge(sess.ChargeID); got != 1 {
		t.Fatalf("fixture: provider refund objects = %d, want 1", got)
	}

	// PAST THE RETENTION WINDOW. The order is durable, the provider's memory of the
	// request is not, and re-presenting the key is now an unconditional create.
	h.stripe.evictRefundIdempotencyKey(billing.RefundIdempotencyKey(orderID))

	h.advance(5 * time.Minute)
	if _, serr := h.svc.SweepRefundOrders(ctx, time.Minute, time.Minute, 100); serr != nil {
		t.Fatalf("sweep: %v", serr)
	}

	// THE assertion. Not the effect count — a second `pending` refund writes no
	// effect at all, so an effect count of one would have passed over two refunds
	// heading for the customer's bank.
	if got := h.stripe.refundObjectsOnCharge(sess.ChargeID); got != 1 {
		t.Fatalf("provider refund objects = %d, want exactly 1: the recovery created a "+
			"second refund of the customer's money", got)
	}
	if got := h.stripe.refundCreateCount(); got != 1 {
		t.Fatalf("provider create calls = %d, want 1 (the recovery binds, never re-creates)", got)
	}
	bound := refundOrderRow(t, h, orderID)
	if bound.ProviderRefundID == "" {
		t.Fatal("the recovery must bind the refund it found rather than leaving the order unbound")
	}
	if bound.State != billing.RefundOrderProviderRequested {
		t.Fatalf("a pending refund must leave the order in flight, got %s", bound.State)
	}
	if got := countRefundDebits(t, h, dep.DepositID); got != 0 {
		t.Fatalf("a pending refund must not settle, got %d effects", got)
	}

	// And once the provider settles it, the ordinary path finishes the order.
	h.stripe.settlePendingRefund(bound.ProviderRefundID)
	h.advance(5 * time.Minute)
	if _, serr := h.svc.SweepRefundOrders(ctx, time.Minute, time.Minute, 100); serr != nil {
		t.Fatalf("sweep after settlement: %v", serr)
	}
	if got := countRefundDebits(t, h, dep.DepositID); got != 1 {
		t.Fatalf("refund_debit effects = %d, want 1", got)
	}
	if got := h.stripe.refundObjectsOnCharge(sess.ChargeID); got != 1 {
		t.Fatalf("provider refund objects = %d, want 1", got)
	}
	h.assertInvariants(t)
}

// TestRefundRecoveryWithARetainedKeyStillCreatesOnce is the same crash INSIDE the
// retention window.
//
// It is the case that used to pass for the wrong reason, kept as a test so the
// two are distinguishable: with the key retained a re-drive would have been
// answered by the provider's replay, so "one refund object" proves nothing on its
// own — but "one CREATE CALL" does. The recovery must resolve this from the charge
// without going back to the create endpoint at all.
func TestRefundRecoveryWithARetainedKeyStillCreatesOnce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4D2)
	dep, sess := creditedDeposit(t, h, subject, "retain", "25.00")

	h.stripe.nextRefundCreateStatus = "pending"
	h.stripe.dropNextRefundCreateResponse = true
	if _, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID)); err == nil {
		t.Fatal("expected the lost response to surface as an error")
	}
	h.advance(5 * time.Minute)
	if _, err := h.svc.SweepRefundOrders(ctx, time.Minute, time.Minute, 100); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if got := h.stripe.refundObjectsOnCharge(sess.ChargeID); got != 1 {
		t.Fatalf("provider refund objects = %d, want 1", got)
	}
	if got := h.stripe.refundCreateCount(); got != 1 {
		t.Fatalf("provider create calls = %d, want 1: the recovery must resolve from the "+
			"charge rather than leaning on the provider's idempotency record", got)
	}
	h.assertInvariants(t)
}

// TestRefundProviderReplayComparesTheStoredBody exercises the fake's
// same-key/same-body machinery head-on, at the gateway.
//
// The rest of the suite depends on that machinery being real: every claim about a
// byte-stable re-drive is a claim about what the PROVIDER does with a reused key,
// and a fake that replayed regardless of the body would make those claims
// unfalsifiable. So: the same key with the same bytes replays the same refund
// object, and the same key with different bytes is refused — which is exactly
// Stripe's behaviour and the reason the request body is persisted rather than
// recomputed.
func TestRefundProviderReplayComparesTheStoredBody(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4D3)
	dep, sess := creditedDeposit(t, h, subject, "replay", "25.00")

	in := refundInputFor(dep, uuid.NewString())
	first, err := h.gw.RefundPayment(ctx, in)
	if err != nil {
		t.Fatalf("first refund: %v", err)
	}
	if first.Refund.RefundID == "" {
		t.Fatal("the create must name its refund object")
	}

	replay, rerr := h.gw.RefundPayment(ctx, in)
	if rerr != nil {
		t.Fatalf("a byte-identical replay must succeed: %v", rerr)
	}
	if replay.Refund.RefundID != first.Refund.RefundID {
		t.Fatalf("the replay returned refund %s, not %s",
			replay.Refund.RefundID, first.Refund.RefundID)
	}
	if got := h.stripe.refundObjectsOnCharge(sess.ChargeID); got != 1 {
		t.Fatalf("provider refund objects after a replay = %d, want 1", got)
	}

	// THE SAME KEY, DIFFERENT BYTES. This is the failure the persisted body exists
	// to avoid: a recomputed request presents a key the provider remembers with
	// parameters it never saw, and it is refused in exactly the ambiguous-success
	// case the key exists for.
	drifted := in
	drifted.AmountMinor = dep.Quote.GrossMinor
	if _, derr := h.gw.RefundPayment(ctx, drifted); derr == nil {
		t.Fatal("the same idempotency key with a different body must be refused")
	}
	if got := h.stripe.refundObjectsOnCharge(sess.ChargeID); got != 1 {
		t.Fatalf("a refused replay must create nothing, objects = %d", got)
	}
}

// TestRefundRecoveryWaitsOnAnUntaggedInFlightRefund is the genuinely undecidable
// shape, and the one place the saga now WAITS.
//
// A refund on our charge, for our exact amount, still in flight, carrying nothing
// that says whose it is. It may be this order's create with a lost response — in
// which case creating another refunds the customer twice — or a dashboard refund
// issued a second ago, in which case binding it claims money we did not move.
// Neither action is available, so the order keeps its reservation and the refusal is
// RETRYABLE: what resolves it is the provider finishing the refund, which does not
// depend on us.
func TestRefundRecoveryWaitsOnAnUntaggedInFlightRefund(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4D4)
	dep, sess := creditedDeposit(t, h, subject, "undecidable", "25.00")

	h.stripe.nextRefundCreateStatus = "pending"
	h.stripe.dropNextRefundCreateResponse = true
	lost, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	if err == nil {
		t.Fatal("expected the lost response to surface as an error")
	}
	orderID := lost.Order.RefundOrderID
	h.stripe.evictRefundIdempotencyKey(billing.RefundIdempotencyKey(orderID))
	// No tag, no key, no settled refund: nothing left to decide with.
	h.stripe.hideRefundMetadata(true)

	// The operator presses again, which re-drives the existing order — that is how
	// the refusal becomes observable (the sweep logs and moves on by design).
	_, rerr := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	var pe *billing.ProtocolError
	if !errors.As(rerr, &pe) {
		t.Fatalf("expected a protocol error, got %v", rerr)
	}
	if pe.Code != billing.CodeRefundOrderAwaitsProviderRefund {
		t.Fatalf("expected %s, got %s (%s)",
			billing.CodeRefundOrderAwaitsProviderRefund, pe.Code, pe.Message)
	}
	if !pe.Retryable {
		t.Fatal("the refusal must be retryable: the provider resolves it without a human")
	}
	if got := h.stripe.refundObjectsOnCharge(sess.ChargeID); got != 1 {
		t.Fatalf("provider refund objects = %d, want 1: nothing may be created beside an "+
			"in-flight refund of our own amount", got)
	}
	// The reservation stands, which is the point: the credit must not be spendable
	// while a refund of it may be on its way to the customer's bank.
	if avail := availableOf(t, h, subject); !avail.IsZero() {
		t.Fatalf("available = %s, want 0 while the refund is undecided", avail)
	}
	if refundOrderRow(t, h, orderID).State != billing.RefundOrderProviderRequested {
		t.Fatal("the order must stay in flight")
	}

	// The provider settles it. Now the amount and the settled status identify it
	// without any tag at all, so the order adopts it and finishes.
	h.stripe.settlePendingRefund("re_b4b_0001")
	h.advance(5 * time.Minute)
	if _, serr := h.svc.SweepRefundOrders(ctx, time.Minute, time.Minute, 100); serr != nil {
		t.Fatalf("sweep: %v", serr)
	}
	if got := countRefundDebits(t, h, dep.DepositID); got != 1 {
		t.Fatalf("refund_debit effects = %d, want 1", got)
	}
	if got := h.stripe.refundObjectsOnCharge(sess.ChargeID); got != 1 {
		t.Fatalf("provider refund objects = %d, want 1", got)
	}
	h.assertInvariants(t)
}

// ─────────────────────────────────────────────────────────────────────────────
// BLOCKER-2 — the persisted request is bound to the locked rows
// ─────────────────────────────────────────────────────────────────────────────

// TestReserveRefundRefusesADriftingProviderRequest calls the STORE directly with a
// hand-built body, which is exactly the shape an internal caller regression takes.
//
// Until this check existed, `provider_request` was validated for two things: that
// it was present, and that it was JSON. So a body naming the GROSS instead of the
// principal, or another deposit's charge, was stored verbatim and replayed to the
// provider — the provider moved the amount the BODY named, the `refund_debit` moved
// the amount the ROW named, and each looked correct on its own until something
// reconciled the two, after the money had left.
//
// The refusal has to leave NOTHING behind: no order row (the deposit must stay
// refundable once the caller is fixed) and no reservation (the credit is the
// customer's until a real refund is in flight).
func TestReserveRefundRefusesADriftingProviderRequest(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4D5)
	dep, _ := creditedDeposit(t, h, subject, "binding", "25.00")
	before := availableOf(t, h, subject)

	cases := []struct {
		name   string
		mutate func(*billing.RefundPaymentInput)
		names  string
	}{
		{
			// The single most expensive field to get wrong: the gross is the number
			// Stripe charged, so refunding it hands back the platform fee (plan D4 /
			// LG-27) on top of the customer's credit.
			name:   "the gross instead of the principal",
			mutate: func(in *billing.RefundPaymentInput) { in.AmountMinor = dep.Quote.GrossMinor },
			names:  "amount",
		},
		{
			name:   "another charge entirely",
			mutate: func(in *billing.RefundPaymentInput) { in.ChargeID = "ch_somebody_else" },
			names:  "charge",
		},
		{
			name:   "no charge at all",
			mutate: func(in *billing.RefundPaymentInput) { in.ChargeID = "" },
			names:  "charge",
		},
		{
			name:   "another deposit's payment intent",
			mutate: func(in *billing.RefundPaymentInput) { in.PaymentIntentID = "pi_somebody_else" },
			names:  "payment intent",
		},
		{
			name: "another deposit",
			mutate: func(in *billing.RefundPaymentInput) {
				in.DepositID = "99999999-9999-9999-9999-999999999999"
			},
			names: "deposit",
		},
		{
			name: "another order",
			mutate: func(in *billing.RefundPaymentInput) {
				in.RefundOrderID = "88888888-8888-8888-8888-888888888888"
			},
			names: "refund order",
		},
		{
			name:   "a drifting currency",
			mutate: func(in *billing.RefundPaymentInput) { in.Currency = "EUR" },
			names:  "currency",
		},
		{
			name: "a key the row will not record",
			mutate: func(in *billing.RefundPaymentInput) {
				in.IdempotencyKey = "refund:somebody-else:v1"
			},
			names: "idempotency key",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orderID := uuid.NewString()
			in := refundInputFor(dep, orderID)
			tc.mutate(&in)
			_, err := h.store.ReserveRefund(ctx, reserveCommandFor(t, h, dep, orderID, in))
			if err == nil {
				t.Fatalf("a body naming a different %s must be refused", tc.names)
			}
			if !strings.Contains(err.Error(), tc.names) {
				t.Fatalf("the refusal should name the %s, got %v", tc.names, err)
			}
			if _, rerr := h.store.ReadRefundOrder(ctx, orderID); rerr == nil {
				t.Fatal("a refused reservation must leave no order row behind")
			}
			if avail := availableOf(t, h, subject); avail != before {
				t.Fatalf("available = %s, want %s: the refused reservation leaked", avail, before)
			}
		})
	}

	// THE COMMAND's own currency, not just the body's. The body is compared against
	// the locked quote and the ROW used to be written from the caller's field, so a
	// caller passing EUR with a USD body — the quote's currency, so the body passes
	// — wrote a row that disagreed with its own deposit. No money moves in that
	// state, which is why it would sit unnoticed: every later re-drive refuses the
	// row-vs-body mismatch and the reservation is held until a human goes looking
	// for the customer's missing credit.
	t.Run("the command's currency drifts from the quote", func(t *testing.T) {
		orderID := uuid.NewString()
		cmd := reserveCommandFor(t, h, dep, orderID, refundInputFor(dep, orderID))
		cmd.Currency = "EUR"
		_, err := h.store.ReserveRefund(ctx, cmd)
		if err == nil {
			t.Fatal("a command quoting another currency must be refused")
		}
		if !strings.Contains(err.Error(), "EUR") {
			t.Fatalf("the refusal should name the currency asked for, got %v", err)
		}
		if _, rerr := h.store.ReadRefundOrder(ctx, orderID); rerr == nil {
			t.Fatal("a refused reservation must leave no order row behind")
		}
		if avail := availableOf(t, h, subject); avail != before {
			t.Fatalf("available = %s, want %s: the refused reservation leaked", avail, before)
		}
	})

	// The control: the same command with an HONEST body reserves. Without it every
	// case above could be passing because the fixture cannot reserve at all.
	orderID := uuid.NewString()
	res, err := h.store.ReserveRefund(ctx,
		reserveCommandFor(t, h, dep, orderID, refundInputFor(dep, orderID)))
	if err != nil {
		t.Fatalf("an honest body must reserve: %v", err)
	}
	if !res.Created || res.Order.State != billing.RefundOrderPending {
		t.Fatalf("expected a PENDING order, got %+v", res.Order)
	}
	h.assertInvariants(t)
}

// TestRefundRecoveryStopsForARefundTaggedWithTheWrongAmount is the second review's
// finding about the ORDER of two lines.
//
// The classification used to filter by amount BEFORE reading the tag, so a refund
// carrying this order's own tag but a different figure was skipped as somebody
// else's — and with the charge otherwise quiet the recovery went on to create a
// second refund. It is the one shape where a disagreeing amount is not evidence
// that the refund is foreign: the tag says the provider made it from our request,
// so the disagreement is about OUR money and has to stop the machine rather than
// be looked past.
func TestRefundRecoveryStopsForARefundTaggedWithTheWrongAmount(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4F1)
	dep, sess := creditedDeposit(t, h, subject, "mistagged", "25.00")

	h.stripe.nextRefundCreateStatus = "pending"
	h.stripe.dropNextRefundCreateResponse = true
	lost, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	if err == nil {
		t.Fatal("expected the lost response to surface as an error")
	}
	orderID := lost.Order.RefundOrderID
	// Replace the fake's own tagged pending refund with one whose amount disagrees:
	// the provider made it from our request and got the figure wrong.
	h.stripe.dropRefundsOnCharge(sess.ChargeID)
	h.stripe.plantTaggedRefund(sess.ID, "re_mistagged", orderID, dep.Quote.GrossMinor, "pending")
	h.stripe.evictRefundIdempotencyKey(billing.RefundIdempotencyKey(orderID))

	_, rerr := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	var pe *billing.ProtocolError
	if !errors.As(rerr, &pe) {
		t.Fatalf("expected a protocol error, got %v", rerr)
	}
	if pe.Code != billing.CodeRefundOrderNeedsOperator {
		t.Fatalf("expected %s, got %s (%s)", billing.CodeRefundOrderNeedsOperator, pe.Code, pe.Message)
	}
	if got := h.stripe.refundObjectsOnCharge(sess.ChargeID); got != 1 {
		t.Fatalf("provider refund objects = %d, want 1: nothing may be created beside a "+
			"refund the provider made from our own request", got)
	}
	if got := countRefundDebits(t, h, dep.DepositID); got != 0 {
		t.Fatalf("a mistagged refund must not settle, got %d effects", got)
	}
	h.assertInvariants(t)
}

// TestRefundRecoveryPrefersASettledRefundOverAPendingOne pins the PRECEDENCE
// between the two rules that both apply when the charge carries more than one
// candidate.
//
// A settled refund of our amount resolves the order now; a pending one only says
// "wait". Getting the order wrong the other way round would hold the reservation
// while a movement of exactly our money had demonstrably already happened — and
// because B4a defers while any order on the deposit holds a reservation, it would
// also stop that movement from ever being reconciled. Waiting is only safe when
// waiting can end.
//
// (The sibling case — TWO settled candidates plus a pending one — is handled by
// the same ordering and is currently unreachable: refunds are full-only, so two
// refunds of the whole principal cannot fit on one charge and the snapshot check
// refuses the arithmetic before the classification sees it. The branch exists
// because that stops being true the moment partial refunds land.)
func TestRefundRecoveryPrefersASettledRefundOverAPendingOne(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4F2)
	dep, sess := creditedDeposit(t, h, subject, "precedence", "25.00")

	h.stripe.nextRefundCreateStatus = "pending"
	h.stripe.dropNextRefundCreateResponse = true
	if _, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID)); err == nil {
		t.Fatal("expected the lost response to surface as an error")
	}
	// With the tag hidden, the charge carries an untagged PENDING refund of our
	// amount (our own lost create) and — planted beside it — a SETTLED one. Blocking
	// on the pending one would strand a movement that has already happened.
	h.stripe.hideRefundMetadata(true)
	h.stripe.refundCharge(sess.ID, "re_precedence_settled", dep.Quote.PrincipalMinor, "succeeded")

	out, rerr := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	if rerr != nil {
		t.Fatalf("a settled candidate must resolve the order rather than block: %v", rerr)
	}
	if out.Order.State != billing.RefundOrderSucceeded {
		t.Fatalf("order state = %s, want SUCCEEDED", out.Order.State)
	}
	if out.Order.ProviderRefundID != "re_precedence_settled" {
		t.Fatalf("adopted %q, want the settled refund", out.Order.ProviderRefundID)
	}
	if got := countRefundDebits(t, h, dep.DepositID); got != 1 {
		t.Fatalf("refund_debit effects = %d, want 1", got)
	}
	if avail := availableOf(t, h, subject); !avail.IsZero() {
		t.Fatalf("available = %s, want 0 after a full refund settled", avail)
	}
	h.assertInvariants(t)
}

// TestReserveRefundRefusesAForeignProviderReason pins the field whose damage is not
// financial.
//
// `fraudulent` makes the provider add the card to its block lists — a decision
// about a PERSON rather than about a payment — and this service never sends it. The
// reason rides in the request body and is therefore bound to the idempotency key,
// but nothing compared it: a caller could persist it with a correct amount, a
// correct charge and a correct key, the refund would be right to the cent, and a
// customer would quietly be unable to pay with that card again.
func TestReserveRefundRefusesAForeignProviderReason(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4F3)
	dep, _ := creditedDeposit(t, h, subject, "reason", "25.00")
	before := availableOf(t, h, subject)

	for _, reason := range []string{"fraudulent", "duplicate", ""} {
		orderID := uuid.NewString()
		in := refundInputFor(dep, orderID)
		in.Reason = reason
		_, err := h.store.ReserveRefund(ctx, reserveCommandFor(t, h, dep, orderID, in))
		if err == nil {
			t.Fatalf("a body carrying provider reason %q must be refused", reason)
		}
		if !strings.Contains(err.Error(), "provider reason") {
			t.Fatalf("the refusal should name the provider reason, got %v", err)
		}
		if _, rerr := h.store.ReadRefundOrder(ctx, orderID); rerr == nil {
			t.Fatal("a refused reservation must leave no order row behind")
		}
		if avail := availableOf(t, h, subject); avail != before {
			t.Fatalf("available = %s, want %s: the refused reservation leaked", avail, before)
		}
	}
}
