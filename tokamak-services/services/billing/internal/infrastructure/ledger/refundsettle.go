package ledger

// Our own refunds, the two verbs that RESOLVE the saga: LG-20 operations 8 and 9
// (B4b).
//
// Split from refunds.go on the seam the saga itself draws, which is the provider
// call:
//
//	refunds.go       ReserveRefund, MarkRefundRequested, BindProviderRefund
//	                 — everything BEFORE the money can have moved. A crash in
//	                   any of it costs a reservation and nothing else.
//	  … the provider is contacted, outside any transaction …
//	this file        SettleRefund, CancelRefundReservation
//	                 — the two ways an order stops owing an outcome, one of which
//	                   writes a ledger effect and one of which must not.
//
// The two live together because they are each other's only alternative and share
// one precondition: the order is PROVIDER_REQUESTED (or PENDING, for a cancel
// that never reached the provider), the lot still holds the reservation, and
// exactly one of the two may ever run against a given order. Reading them side by
// side is how "no path settles and releases" stays checkable by eye.

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// ─────────────────────────────────────────────────────────────────────────────
// LG-20 op 8 — settle
// ─────────────────────────────────────────────────────────────────────────────

// SettleRefund writes the `refund_debit`. See billing.RefundStore.SettleRefund.
//
// LG-26 requires eligibility to be RE-EVALUATED here, and the re-evaluation is
// narrower than the reservation's on purpose. By this point the provider has moved
// the money, so "abort and cancel the reservation" is no longer available for most
// divergences — what is available, and what LG-26 actually protects, is refusing to
// write a TRUNCATED effect. So the checks are the ones whose failure would make the
// effect wrong rather than merely surprising: the reservation still exists, the lot
// still holds exactly what the order reserved, and nothing has been spent from it.
// A divergence pages and leaves the order in flight for a human, because the
// alternative is a `refund_debit` that does not describe the money that left.
func (s *Store) SettleRefund(
	ctx context.Context, cmd billing.SettleRefundCommand,
) (billing.RefundOrderResult, error) {
	head, err := s.ReadRefundOrder(ctx, cmd.RefundOrderID)
	if err != nil {
		return billing.RefundOrderResult{}, err
	}
	if strings.TrimSpace(cmd.ProviderRefundID) == "" {
		return billing.RefundOrderResult{}, billing.ErrInvalidRequest(
			"settling a refund needs the provider refund object's id: the ledger effect carries it " +
				"and B4a reads it to decide the refund was ours")
	}
	// ONLY `succeeded` SETTLES, and the check is here rather than only at the
	// caller that maps statuses.
	//
	// A refund can be created `pending` — an ACH return, a bank that takes days —
	// and only a `succeeded` one has moved money. Settling anything else writes a
	// `refund_debit` for money still in flight, and if that refund then fails the
	// customer keeps the credit AND the money. The application's status switch
	// already only reaches this verb on `succeeded`; this is the copy that holds
	// when a second caller appears, and the schema's CHECK is the copy that
	// holds when neither does.
	//
	// It reads the MAPPED state (MP-7). A caller that maps nothing (an old
	// binary's raw Stripe word) is admitted through the Stripe words, so the
	// check is never weaker than it was.
	state := cmd.ProviderState
	if state == "" {
		// Only a STRIPE order may be settled from a raw Stripe word (an old
		// binary's command); another provider's vocabulary is not Stripe's, and a
		// raw `succeeded` from it is not a verdict (MP-6, MP-7).
		if head.Provider != billing.ProviderStripe {
			return billing.RefundOrderResult{}, billing.ErrConflict(billing.CodeRefundOrderConflict,
				"refund order "+cmd.RefundOrderID+" at provider "+string(head.Provider)+
					" cannot be settled from an unmapped provider status "+strconv.Quote(cmd.ProviderStatus),
				"B4b-settle", billingcontract.AlertPage)
		}
		state = stripeRefundState(cmd.ProviderStatus)
	}
	if state != billing.RefundSucceeded {
		return billing.RefundOrderResult{}, billing.ErrConflict(billing.CodeRefundOrderConflict,
			"refund order "+cmd.RefundOrderID+" cannot be settled on provider status "+
				strconv.Quote(cmd.ProviderStatus)+" (mapped state "+strconv.Quote(string(state))+
				"): only a succeeded refund has moved money, and a refund_debit for a "+
				"refund still in flight cannot be taken back if it fails",
			"B4b-settle", billingcontract.AlertPage)
	}

	var out billing.RefundOrderResult
	wallet, err := s.withWallet(ctx, head.SubjectID, func(ctx context.Context, t *txn) error {
		order, found, lerr := t.lockRefundOrder(ctx, cmd.RefundOrderID)
		if lerr != nil {
			return lerr
		}
		if !found {
			return billing.ErrRefundOrderNotFound(cmd.RefundOrderID)
		}
		if order.ProviderRefundID != "" && order.ProviderRefundID != cmd.ProviderRefundID {
			return billing.ErrConflict(billing.CodeRefundOrderConflict,
				"refund order "+order.RefundOrderID+" owns provider refund "+order.ProviderRefundID+
					" and cannot be settled for "+cmd.ProviderRefundID,
				"B4b-settle", billingcontract.AlertPage)
		}
		if order.State == billing.RefundOrderSucceeded {
			// The exactly-once guarantee surfacing: the effect exists, so the stored
			// figures are the answer and nothing is written. This is the branch a
			// redelivered `charge.refunded`, a retried HTTP request and the resume pass
			// all take.
			out.Order, out.Reserved = order, 0
			return nil
		}
		if order.State == billing.RefundOrderFailed {
			// A FAILED order released its reservation, so a `refund_debit` written now
			// would have nothing to balance it and could drive the lot negative. The
			// money that left is real and it is accounted for through B4a's
			// external-refund reversal instead — which is exact rather than truncated,
			// because a spend reduces the LOT and not the deposit's exposure.
			return billing.ErrConflict(billing.CodeRefundOrderConflict,
				"refund order "+order.RefundOrderID+" failed at "+order.FailedAt.Format(time.RFC3339)+
					" ("+order.FailureReason+") and its reservation was released; a provider refund that "+
					"landed afterwards is reversed as an external refund, never by re-settling this order",
				"B4b-saga", billingcontract.AlertPage)
		}
		if order.State != billing.RefundOrderProviderRequested {
			return billing.ErrConflict(billing.CodeRefundOrderConflict,
				"refund order "+order.RefundOrderID+" is "+string(order.State)+
					" and has not been requested from the provider",
				"B4b-saga", billingcontract.AlertWarn)
		}

		lot, hasLot, gerr := t.lockGrant(ctx, order.GrantID)
		if gerr != nil {
			return gerr
		}
		if !hasLot {
			return billing.ErrInvariant("LG-25",
				"refund order "+order.RefundOrderID+" names lot "+order.GrantID+", which does not exist")
		}
		if verr := verifyRefundStillSettleable(order, lot); verr != nil {
			return verr
		}

		neg, nerr := order.Amount.Neg()
		if nerr != nil {
			return billing.ErrInternal("negate refund amount", nerr)
		}
		eff, eerr := t.appendEffect(ctx, effect{
			Type:   billingcontract.EffectRefundDebit,
			Source: billing.RefundDebitSource(order.RefundOrderID),
			Amount: neg,
			Payload: map[string]any{
				// THE field B4a asked for, in as many words: its external-refund path
				// decides a provider refund was ours by looking for it here, and a saga
				// that omitted it would have its own refunds reversed a second time.
				"provider_refund_id": cmd.ProviderRefundID,
				"deposit_id":         order.DepositID,
				"grant_id":           order.GrantID,
				"refund_order_id":    order.RefundOrderID,
				"actor":              order.Actor,
				"reason":             order.Reason,
			},
		})
		if eerr != nil {
			return eerr
		}
		if eff.Duplicate {
			// The effect and the order's stamp are written in ONE transaction, so an
			// effect without a SUCCEEDED order is not a crash outcome — it is state
			// nothing in this service can produce. Fail closed rather than stamping an
			// order over an effect whose balancing lot mutation we cannot verify.
			return billing.ErrInvariant("LG-20a",
				"a refund_debit effect already exists for order "+order.RefundOrderID+
					" but the order is "+string(order.State)+"; its balancing lot mutation is unverifiable")
		}
		out.Effect = eff

		// The lot is consumed: `refunds` grows by the whole remaining principal, so
		// `remaining` reaches zero (LG-2). The allocation row is keyed on the order,
		// which is the same idempotency primitive the effect uses.
		if aerr := t.applyAllocation(ctx, "refund", order.RefundOrderID,
			billing.Allocation{GrantID: lot.GrantID, Amount: order.Amount}); aerr != nil {
			return aerr
		}
		// REFUNDED rather than NONE: the lot is finished, and `Grant.Available`
		// consults this to keep a later correction from restoring value into a lot the
		// customer has been paid out for.
		if rerr := t.releaseLot(ctx, lot, billing.RefundReservationDone); rerr != nil {
			return rerr
		}
		if uerr := t.addDepositRefunded(ctx, order.DepositID, order.Amount); uerr != nil {
			return uerr
		}

		settled, serr := scanRefundOrder(t.tx.QueryRow(ctx, `
UPDATE refund_orders SET
  state                  = 'SUCCEEDED',
  settled_at             = $2,
  effect_id              = $3::uuid,
  provider_refund_id     = coalesce(provider_refund_id, $4),
  provider_refund_status = coalesce(nullif($5,''), provider_refund_status),
  refund_state           = coalesce(nullif($6,''), refund_state),
  last_attempt_at        = $2
WHERE refund_order_id = $1::uuid AND state = 'PROVIDER_REQUESTED'
RETURNING `+refundOrderColumns,
			order.RefundOrderID, cmd.Now, eff.EffectID, cmd.ProviderRefundID, cmd.ProviderStatus, string(state)))
		if errors.Is(serr, pgx.ErrNoRows) {
			return billing.ErrInvariant("B4b-settle-once",
				"refund order "+order.RefundOrderID+" was settled concurrently; this transaction's "+
					"refund_debit is unaccounted for")
		}
		if serr != nil {
			return translateCommitError(serr)
		}
		out.Order, out.Applied, out.Reserved = settled, true, order.Amount

		// A resolved order is what a deferred provider-refund event is waiting for, so
		// it is woken here rather than left to a timer — the same argument a dispute's
		// verdict makes for `wakeDeferredWithdrawals`, and the same mechanism.
		if werr := t.wakeDeferredWithdrawals(ctx, order.DepositID); werr != nil {
			return werr
		}
		if cmd.Audit != nil {
			if aerr := t.recordRefundAudit(ctx, *cmd.Audit, settled); aerr != nil {
				return aerr
			}
		}
		return nil
	})
	if err != nil {
		return billing.RefundOrderResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

// verifyRefundStillSettleable is LG-26's re-evaluation, narrowed to the conditions
// whose failure would make the EFFECT wrong.
//
// Everything the reservation checked about the window, the debt and the freeze is
// deliberately not re-checked: the customer's money has already left our Stripe
// balance, and refusing to record a movement that happened does not un-happen it.
// What is re-checked is whether the lot can still absorb the debit exactly — if it
// cannot, writing the effect anyway would fix a wrong figure forever (LG-7 gives a
// refund order one effect), which is the truncation B4a's deferral rule is about.
func verifyRefundStillSettleable(order billing.RefundOrder, lot billing.Grant) error {
	if lot.RefundReservation != billing.RefundReservationPending {
		return billing.ErrConflict(billing.CodeRefundOrderConflict,
			"lot "+lot.GrantID+" is no longer holding order "+order.RefundOrderID+
				"'s reservation (it is "+string(lot.RefundReservation)+")",
			"LG-26", billingcontract.AlertPage)
	}
	if lot.Remaining != order.Amount {
		return billing.ErrConflict(billing.CodeRefundOrderConflict,
			"lot "+lot.GrantID+" holds "+lot.Remaining.String()+" but order "+order.RefundOrderID+
				" reserved "+order.Amount.String()+
				"; a truncated refund_debit would fix the wrong figure forever",
			"LG-26", billingcontract.AlertPage)
	}
	if lot.SpendAllocations.IsPositive() {
		// Unreachable while the reservation stands — `loadSpendableLots` excludes a
		// reserved lot, so no authorization can allocate against it — and asserted
		// because the consequence is refunding money that was already spent.
		return billing.ErrConflict(billing.CodeRefundOrderConflict,
			"lot "+lot.GrantID+" has settled spend of "+lot.SpendAllocations.String()+
				" against it; a refund of its full principal would return money that was consumed",
			"LG-22", billingcontract.AlertPage)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// LG-20 op 9 — cancel
// ─────────────────────────────────────────────────────────────────────────────

// CancelRefundReservation releases the reservation and fails the order. See
// billing.RefundStore.CancelRefundReservation.
//
// It writes NO ledger effect, because nothing moved: a reservation is not a debit
// (LG-3), so undoing one is a lot state change and a wallet aggregate, and an
// effect here would appear in the ledger as a refund that never happened.
func (s *Store) CancelRefundReservation(
	ctx context.Context, cmd billing.CancelRefundCommand,
) (billing.RefundOrderResult, error) {
	if strings.TrimSpace(cmd.Reason) == "" {
		return billing.RefundOrderResult{}, billing.ErrInvalidRequest(
			"cancelling a refund reservation needs a reason: it is why the customer still has the credit")
	}
	head, err := s.ReadRefundOrder(ctx, cmd.RefundOrderID)
	if err != nil {
		return billing.RefundOrderResult{}, err
	}

	var out billing.RefundOrderResult
	wallet, err := s.withWallet(ctx, head.SubjectID, func(ctx context.Context, t *txn) error {
		order, found, lerr := t.lockRefundOrder(ctx, cmd.RefundOrderID)
		if lerr != nil {
			return lerr
		}
		if !found {
			return billing.ErrRefundOrderNotFound(cmd.RefundOrderID)
		}
		if order.State == billing.RefundOrderFailed {
			out.Order = order
			return nil
		}
		if order.State == billing.RefundOrderSucceeded {
			return billing.ErrConflict(billing.CodeRefundOrderConflict,
				"refund order "+order.RefundOrderID+" already refunded "+order.Amount.String()+
					" through provider refund "+order.ProviderRefundID+" and cannot be cancelled",
				"B4b-saga", billingcontract.AlertPage)
		}

		lot, hasLot, gerr := t.lockGrant(ctx, order.GrantID)
		if gerr != nil {
			return gerr
		}
		if !hasLot {
			return billing.ErrInvariant("LG-25",
				"refund order "+order.RefundOrderID+" names lot "+order.GrantID+", which does not exist")
		}
		if lot.RefundReservation == billing.RefundReservationPending {
			if rerr := t.releaseLot(ctx, lot, billing.RefundReservationNone); rerr != nil {
				return rerr
			}
			out.Reserved = lot.Remaining
		}

		failed, ferr := scanRefundOrder(t.tx.QueryRow(ctx, `
UPDATE refund_orders SET
  state           = 'FAILED',
  failed_at       = $2,
  failure_reason  = $3,
  last_attempt_at = $2
WHERE refund_order_id = $1::uuid AND state IN ('PENDING','PROVIDER_REQUESTED')
RETURNING `+refundOrderColumns, order.RefundOrderID, cmd.Now, cmd.Reason))
		if errors.Is(ferr, pgx.ErrNoRows) {
			return billing.ErrInvariant("B4b-cancel-once",
				"refund order "+order.RefundOrderID+" left its in-flight state under this transaction")
		}
		if ferr != nil {
			return translateCommitError(ferr)
		}
		out.Order, out.Applied = failed, true

		// Same wakeup as a settlement: an event deferred because this order held a
		// reservation can now be classified.
		if werr := t.wakeDeferredWithdrawals(ctx, order.DepositID); werr != nil {
			return werr
		}
		if cmd.Audit != nil {
			if aerr := t.recordRefundAudit(ctx, *cmd.Audit, failed); aerr != nil {
				return aerr
			}
		}
		return nil
	})
	if err != nil {
		return billing.RefundOrderResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}
