package deposits_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// The B4b verdict's MAJOR findings and its minors, against a real database.
//
// Split from refundverdict_test.go, which holds the two BLOCKERS and the shared
// helpers (refundOrderRow, refundInputFor, reserveCommandFor, availableOf). The
// seam is what the case is ABOUT: a blocker is a path that moves a customer's
// money twice, and everything here is a path that records, refuses or reports the
// wrong thing about money that moved exactly once. Both halves matter and they
// fail differently — the first as a balance, the second as a support answer
// nobody can act on.

// ─────────────────────────────────────────────────────────────────────────────
// MAJOR-4 — PENDING → FAILED, which the schema used to forbid
// ─────────────────────────────────────────────────────────────────────────────

// TestCancelARefundReservationStraightFromPending is the regression
// regression at the STORE level.
//
// the schema's `refund_orders_requested_stamp` was a biconditional —
// `(state = 'PENDING') = (requested_at IS NULL)` — whose second half claims every
// non-PENDING order carries a `requested_at`. An order cancelled before the provider
// was ever contacted has none, so the UPDATE violated the CHECK, the whole
// transaction rolled back, and the reservation the cancel exists to RELEASE was the
// thing the constraint kept. The customer's credit stayed unspendable and the only
// evidence was a constraint name in a log.
func TestCancelARefundReservationStraightFromPending(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4D6)
	dep, _ := creditedDeposit(t, h, subject, "cancelpending", "25.00")
	before := availableOf(t, h, subject)

	orderID := uuid.NewString()
	res, err := h.store.ReserveRefund(ctx,
		reserveCommandFor(t, h, dep, orderID, refundInputFor(dep, orderID)))
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if res.Order.State != billing.RefundOrderPending {
		t.Fatalf("expected PENDING, got %s", res.Order.State)
	}
	if res.Order.RequestedAt != nil {
		t.Fatal("a PENDING order must carry no requested_at")
	}
	if avail := availableOf(t, h, subject); avail == before {
		t.Fatal("fixture: the reservation did not take the credit out of available")
	}

	cancelled, cerr := h.store.CancelRefundReservation(ctx, billing.CancelRefundCommand{
		RefundOrderID: orderID,
		Reason:        "the operator changed their mind before the provider was asked",
		Now:           h.now,
	})
	if cerr != nil {
		t.Fatalf("cancelling from PENDING must commit: %v", cerr)
	}
	if !cancelled.Applied || cancelled.Order.State != billing.RefundOrderFailed {
		t.Fatalf("expected an applied FAILED order, got %+v", cancelled)
	}
	if cancelled.Order.RequestedAt != nil {
		t.Fatal("a cancel from PENDING must not invent a requested_at")
	}
	if avail := availableOf(t, h, subject); avail != before {
		t.Fatalf("available = %s, want %s: the reservation was not released", avail, before)
	}
	h.assertInvariants(t)

	// And the deposit is refundable again, because only a FAILED order leaves the
	// active set.
	out, rerr := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	if rerr != nil {
		t.Fatalf("a cancelled reservation must not block the next attempt: %v", rerr)
	}
	if !out.Created || !out.Settled {
		t.Fatalf("expected a fresh settled order, got %+v", out)
	}
	h.assertInvariants(t)
}

// ─────────────────────────────────────────────────────────────────────────────
// MAJOR-1 — the operator verb is audited before it reads
// ─────────────────────────────────────────────────────────────────────────────

// TestTheOperatorRefundVerbAuditsEveryAttempt pins the audit as the FIRST thing the
// verb does.
//
// On this verb the refused attempts are the interesting ones — an admin trying to
// refund a purchase whose credit was spent, or one whose deposit has no charge bound
// — and an audit written after the decision records only the attempts that got far
// enough to succeed. That leaves the ops-audit trail describing a clean history of a
// verb somebody had been pressing all afternoon.
func TestTheOperatorRefundVerbAuditsEveryAttempt(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	t.Run("a successful refund", func(t *testing.T) {
		subject := h.subject(t, 0xB4D7)
		dep, _ := creditedDeposit(t, h, subject, "audit-ok", "25.00")
		if _, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID)); err != nil {
			t.Fatalf("refund: %v", err)
		}
		if got := h.countAudit(t, "deposit_refund", dep.DepositID); got != 1 {
			t.Fatalf("deposit_refund audit rows = %d, want 1", got)
		}
	})

	t.Run("a business refusal", func(t *testing.T) {
		subject := h.subject(t, 0xB4D8)
		dep, _ := creditedDeposit(t, h, subject, "audit-refused", "25.00")
		// Spend a dollar, which fails R2 for good.
		if _, err := h.store.Authorize(ctx, billing.AuthorizeCommand{
			ChargeEventID: "audit-ce", SubjectID: subject, MaxAmount: money.MustParse("1.00"),
			Currency: "USD", PricingVersion: "pv-1", OperationEpoch: h.now, Now: h.now,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.Resolve(ctx, billing.ResolveCommand{
			ChargeEventID: "audit-ce",
			Resolution: billing.Resolution{
				Kind: "CAPTURE", ExecutionID: "audit-ex", Currency: "USD",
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
		if _, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID)); err == nil {
			t.Fatal("a partly-spent purchase must be refused")
		}
		if got := h.countAudit(t, "deposit_refund", dep.DepositID); got != 1 {
			t.Fatalf("a REFUSED attempt must leave an audit row, got %d", got)
		}
	})

	t.Run("a partial amount", func(t *testing.T) {
		subject := h.subject(t, 0xB4D9)
		dep, _ := creditedDeposit(t, h, subject, "audit-partial", "25.00")
		req := refundReq(dep.DepositID)
		req.RequestedAmount = "10.00"
		if _, err := h.svc.RefundDeposit(ctx, req); err == nil {
			t.Fatal("a partial amount must be refused")
		}
		if got := h.countAudit(t, "deposit_refund", dep.DepositID); got != 1 {
			t.Fatalf("a partial attempt must leave an audit row, got %d", got)
		}
		// The figure the admin TYPED is what the row has to carry: it is refused a
		// moment later and this is the only place it survives.
		if detail := h.auditDetail(t, "deposit_refund", dep.DepositID); !strings.Contains(detail, "10.00") {
			t.Fatalf("the audit detail must quote the requested amount, got %s", detail)
		}
	})

	t.Run("a deposit with no charge", func(t *testing.T) {
		subject := h.subject(t, 0xB4DA)
		res := h.create(t, subject, "audit-nocharge", "25.00")
		if _, err := h.svc.RefundDeposit(ctx, refundReq(res.DepositID)); err == nil {
			t.Fatal("an unpaid deposit must be refused")
		}
		if got := h.countAudit(t, "deposit_refund", res.DepositID); got != 1 {
			t.Fatalf("a no-charge attempt must leave an audit row, got %d", got)
		}
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// MAJOR-2 — the no-charge refusal joins the locked admission
// ─────────────────────────────────────────────────────────────────────────────

// TestNoChargeIsRefusedByTheLockedAdmission pins where the refusal comes FROM.
//
// It used to be an application-layer short-circuit in front of the reservation, so
// it was the one refund condition that could never be reported beside another. The
// domain test covers accumulation (there is no way to null a bound charge on a
// credited deposit — the guard makes `stripe_charge_id` write-once, which is
// correct); this covers the path: the request is assembled, the reservation
// evaluates it under the wallet lock, and NOTHING is inserted or sent.
func TestNoChargeIsRefusedByTheLockedAdmission(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4DB)
	res := h.create(t, subject, "nocharge", "25.00")

	_, err := h.svc.RefundDeposit(ctx, refundReq(res.DepositID))
	conditions := refusalConditions(t, err)
	if len(conditions) < 2 {
		t.Fatalf("the refusal must name every evaluable condition, got %v", conditions)
	}
	for _, want := range []string{billing.RefundB4bDepositHasCharge, billing.RefundB4bDepositCredited} {
		found := false
		for _, c := range conditions {
			if c == want {
				found = true
			}
		}
		if !found {
			t.Errorf("the refusal must name %s, got %v", want, conditions)
		}
	}
	// ASSEMBLED, never sent. No order row, no provider call.
	orders, oerr := h.store.RefundOrdersForDeposit(ctx, res.DepositID)
	if oerr != nil {
		t.Fatal(oerr)
	}
	if len(orders) != 0 {
		t.Fatalf("a refused admission must insert no order, got %d", len(orders))
	}
	if got := h.stripe.refundCreateCount(); got != 0 {
		t.Fatalf("provider create calls = %d, want 0", got)
	}
	h.assertInvariants(t)
}

// ─────────────────────────────────────────────────────────────────────────────
// MAJOR-3 — provenance, band, money and status
// ─────────────────────────────────────────────────────────────────────────────

// TestRefundVerificationRefusesABadProviderAnswer walks the four answers that must
// never reach a `refund_debit`.
//
// Two of them were UNREACHABLE refusals before this change, because both guards
// read `if res.ChargeID != "" && …` — a check that switches itself off in exactly
// the response shape it cannot otherwise vouch for. An unexpanded charge therefore
// skipped the provenance comparison AND the band comparison, and the order settled
// on an object nothing had tied to our payment.
func TestRefundVerificationRefusesABadProviderAnswer(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// `resolvable` is what the SWEEP can do afterwards, and the split is the point.
	//
	// A refusal about the SHAPE of the answer (no charge expanded, a band the
	// response mis-stated) is recoverable: the order stays in flight and the charge
	// re-read — the authority the refused answer was not — resolves it. A refusal
	// about the MONEY is not: the provider made that refund from our own request and
	// it disagrees with the order about the figure or the currency, so no further
	// reading changes the answer and a human reconciles it. Asserting "terminal" for
	// all four would have been wrong in the direction that matters, and asserting
	// nothing would leave the stranded-reservation branch untested.
	cases := []struct {
		name       string
		stage      func(t *testing.T, dep billing.Deposit)
		says       string
		resolvable bool
	}{
		{
			name:       "the answer expands no charge",
			stage:      func(*testing.T, billing.Deposit) { h.stripe.setRefundCreateShape(true, false, 0, "") },
			says:       "names no charge",
			resolvable: true,
		},
		{
			name:       "the charge is in the live band",
			stage:      func(*testing.T, billing.Deposit) { h.stripe.setRefundCreateShape(false, true, 0, "") },
			says:       "livemode",
			resolvable: true,
		},
		{
			name: "the provider refunded a different amount",
			stage: func(t *testing.T, dep billing.Deposit) {
				h.stripe.setRefundCreateShape(false, false, dep.Quote.GrossMinor, "")
			},
			says: "and the provider refunded",
		},
		{
			name:  "the provider refunded a different currency",
			stage: func(*testing.T, billing.Deposit) { h.stripe.setRefundCreateShape(false, false, 0, "EUR") },
			says:  "and the provider refunded",
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			subject := h.subject(t, 0xB4E0+i)
			dep, _ := creditedDeposit(t, h, subject, "verify"+strconv.Itoa(i), "25.00")
			tc.stage(t, dep)
			defer h.stripe.setRefundCreateShape(false, false, 0, "")

			out, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
			var pe *billing.ProtocolError
			if !errors.As(err, &pe) {
				t.Fatalf("expected a verification refusal, got %v (outcome %+v)", err, out)
			}
			if pe.Code != billing.CodeVerificationFailed {
				t.Fatalf("expected %s, got %s (%s)", billing.CodeVerificationFailed, pe.Code, pe.Message)
			}
			if !strings.Contains(pe.Message, tc.says) {
				t.Fatalf("the refusal should say %q, got %q", tc.says, pe.Message)
			}
			if got := countRefundDebits(t, h, dep.DepositID); got != 0 {
				t.Fatalf("an unverified answer must write no effect, got %d", got)
			}
			if out.Settled {
				t.Fatal("an unverified answer must not settle the order")
			}
			// The order keeps its reservation: we do not know what happened at the
			// provider, and releasing on "we do not know" is how a refund that landed
			// leaves the credit spendable too.
			if refundOrderRow(t, h, out.Order.RefundOrderID).State.Terminal() {
				t.Fatal("an unverified answer must leave the order in flight")
			}
			h.advance(5 * time.Minute)
			if _, serr := h.svc.SweepRefundOrders(ctx, time.Minute, time.Minute, 100); serr != nil {
				t.Fatalf("the sweep must not fail the batch over one order: %v", serr)
			}
			swept := refundOrderRow(t, h, out.Order.RefundOrderID)
			if tc.resolvable {
				if !swept.State.Terminal() {
					t.Fatalf("the sweep must resolve a shape refusal from the charge, order is %s",
						swept.State)
				}
			} else {
				if swept.State.Terminal() {
					t.Fatalf("a refusal about the MONEY must not be resolved by a machine, "+
						"order is %s", swept.State)
				}
				// It stays visible instead: the reservation is still held, so the order is
				// on the in-flight gauges with an age, which is the signal that reaches a
				// human. And pressing the verb again PAGES rather than pretending.
				_, again := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
				var pe2 *billing.ProtocolError
				if !errors.As(again, &pe2) {
					t.Fatalf("a re-press must keep refusing, got %v", again)
				}
				if pe2.Alert != billingcontract.AlertPage {
					t.Fatalf("a money disagreement must page, got alert %q", pe2.Alert)
				}
			}
			h.assertInvariants(t)
		})
	}
}

// TestSettleRefundRefusesANonSucceededStatus pins the store's own guard.
//
// Only `succeeded` means the money has left. A `refund_debit` written for a refund
// still in flight cannot be taken back if that refund then fails — the customer
// would keep the credit AND the money — so the verb refuses rather than trusting its
// caller to have mapped the status correctly. The schema's CHECK is the third
// copy, for a writer that takes neither path.
func TestSettleRefundRefusesANonSucceededStatus(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4E5)
	dep, _ := creditedDeposit(t, h, subject, "statusguard", "25.00")

	h.stripe.nextRefundCreateStatus = "pending"
	out, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
	if err != nil {
		t.Fatalf("refund: %v", err)
	}
	if out.Order.ProviderRefundID == "" || out.Settled {
		t.Fatalf("fixture: expected a bound, unsettled order, got %+v", out.Order)
	}

	for _, status := range []string{"pending", "requires_action", "failed", "", "SUCCEEDED_ISH"} {
		_, serr := h.store.SettleRefund(ctx, billing.SettleRefundCommand{
			RefundOrderID:    out.Order.RefundOrderID,
			ProviderRefundID: out.Order.ProviderRefundID,
			ProviderStatus:   status,
			Now:              h.now,
		})
		if serr == nil {
			t.Fatalf("settling on provider status %q must be refused", status)
		}
		if got := countRefundDebits(t, h, dep.DepositID); got != 0 {
			t.Fatalf("a refused settlement must write no effect, got %d", got)
		}
	}
	// The control: the same call with the provider's own `succeeded` applies, so the
	// refusals above are about the status and not about the fixture.
	applied, aerr := h.store.SettleRefund(ctx, billing.SettleRefundCommand{
		RefundOrderID:    out.Order.RefundOrderID,
		ProviderRefundID: out.Order.ProviderRefundID,
		ProviderStatus:   "succeeded",
		Now:              h.now,
	})
	if aerr != nil {
		t.Fatalf("settling on `succeeded` must apply: %v", aerr)
	}
	if !applied.Applied {
		t.Fatal("expected the settlement to apply")
	}
	h.assertInvariants(t)
}

// ─────────────────────────────────────────────────────────────────────────────
// The minors
// ─────────────────────────────────────────────────────────────────────────────

// TestABoundRereadPersistsTheNewestProviderStatus covers two of the minors at once,
// because they happen in the same transaction.
//
// The STATUS: a bound order used to keep whatever status the create returned,
// forever. A refund created `pending` that later failed left a row still reading
// `pending`, and `provider_refund_status` is precisely the column an operator
// compares against the provider's dashboard. The re-read now re-binds the same id
// with the fresh status before acting on it.
//
// The AUDIT ACTION: the sweep wrote `refund_sweep_settled` for both outcomes, so the
// trail asserted a settlement over an order whose reservation had just been
// released. A machine that failed an order says so.
func TestABoundRereadPersistsTheNewestProviderStatus(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	t.Run("a pending refund that fails", func(t *testing.T) {
		subject := h.subject(t, 0xB4E6)
		dep, _ := creditedDeposit(t, h, subject, "status-fail", "25.00")
		before := availableOf(t, h, subject)

		h.stripe.nextRefundCreateStatus = "pending"
		out, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
		if err != nil {
			t.Fatalf("refund: %v", err)
		}
		if got := refundOrderRow(t, h, out.Order.RefundOrderID).ProviderRefundStatus; got != "pending" {
			t.Fatalf("the row should record the create's status, got %q", got)
		}

		h.stripe.failPendingRefund(out.Order.ProviderRefundID)
		h.advance(5 * time.Minute)
		if _, serr := h.svc.SweepRefundOrders(ctx, time.Minute, time.Minute, 100); serr != nil {
			t.Fatalf("sweep: %v", serr)
		}
		row := refundOrderRow(t, h, out.Order.RefundOrderID)
		if row.State != billing.RefundOrderFailed {
			t.Fatalf("a failed provider refund must fail the order, got %s", row.State)
		}
		if row.ProviderRefundStatus != "failed" {
			t.Fatalf("provider_refund_status = %q, want failed: the row must carry the "+
				"provider's newest word, not the create's", row.ProviderRefundStatus)
		}
		if avail := availableOf(t, h, subject); avail != before {
			t.Fatalf("available = %s, want %s: a failed refund must release its reservation",
				avail, before)
		}
		if got := h.countAudit(t, "refund_sweep_failed", out.Order.RefundOrderID); got != 1 {
			t.Fatalf("refund_sweep_failed audit rows = %d, want 1", got)
		}
		if got := h.countAudit(t, "refund_sweep_settled", out.Order.RefundOrderID); got != 0 {
			t.Fatalf("a cancelled order must not be audited as settled, got %d rows", got)
		}
		h.assertInvariants(t)
	})

	t.Run("a pending refund that settles", func(t *testing.T) {
		subject := h.subject(t, 0xB4E7)
		dep, _ := creditedDeposit(t, h, subject, "status-settle", "25.00")

		h.stripe.nextRefundCreateStatus = "pending"
		out, err := h.svc.RefundDeposit(ctx, refundReq(dep.DepositID))
		if err != nil {
			t.Fatalf("refund: %v", err)
		}
		h.stripe.settlePendingRefund(out.Order.ProviderRefundID)
		h.advance(5 * time.Minute)
		if _, serr := h.svc.SweepRefundOrders(ctx, time.Minute, time.Minute, 100); serr != nil {
			t.Fatalf("sweep: %v", serr)
		}
		row := refundOrderRow(t, h, out.Order.RefundOrderID)
		if row.State != billing.RefundOrderSucceeded {
			t.Fatalf("expected SUCCEEDED, got %s", row.State)
		}
		if row.ProviderRefundStatus != "succeeded" {
			t.Fatalf("provider_refund_status = %q, want succeeded", row.ProviderRefundStatus)
		}
		if got := h.countAudit(t, "refund_sweep_settled", out.Order.RefundOrderID); got != 1 {
			t.Fatalf("refund_sweep_settled audit rows = %d, want 1", got)
		}
		if got := h.countAudit(t, "refund_sweep_failed", out.Order.RefundOrderID); got != 0 {
			t.Fatalf("a settled order must not be audited as failed, got %d rows", got)
		}
		h.assertInvariants(t)
	})
}

// TestTheRefundOrderTagRidesTheProviderRequest pins the metadata contract the
// recovery now depends on: the value we put in the create is the value a later read
// finds. A gateway that stopped sending it, or a bridge that stopped reading it back,
// would silently return the recovery to guessing from amounts alone.
func TestTheRefundOrderTagRidesTheProviderRequest(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4E8)
	dep, _ := creditedDeposit(t, h, subject, "tag", "25.00")

	orderID := uuid.NewString()
	res, err := h.gw.RefundPayment(ctx, refundInputFor(dep, orderID))
	if err != nil {
		t.Fatalf("refund: %v", err)
	}
	if !res.Refund.NamesRefundOrder(orderID) {
		t.Fatalf("the created refund must carry its order tag, got metadata %v",
			res.Refund.Metadata)
	}
	// And through the CHARGE enumeration, which is the read the recovery actually
	// performs — a different endpoint, a different projection.
	charge, cerr := h.gw.ReadCharge(ctx, dep.ProviderChargeID)
	if cerr != nil {
		t.Fatalf("read charge: %v", cerr)
	}
	tagged := 0
	for _, r := range charge.Refunds {
		if r.NamesRefundOrder(orderID) {
			tagged++
		}
	}
	if tagged != 1 {
		t.Fatalf("the charge's refund enumeration carries the tag on %d refunds, want 1", tagged)
	}
	// The band travels too, and it is now never the zero value — the verifier
	// compares it unconditionally, so a default-false would read as test mode on a
	// live refund.
	if res.Livemode != h.gw.Livemode() {
		t.Fatalf("the result's band = %v, want the credential's %v", res.Livemode, h.gw.Livemode())
	}
}
