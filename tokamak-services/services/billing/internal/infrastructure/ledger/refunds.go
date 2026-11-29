package ledger

// Our own refunds, the RESERVATION and the two step verbs: LG-20 operation 7 plus
// the row's provider stamps (B4b). Operations 8 and 9 — the two verbs that resolve
// the saga — are in refundsettle.go, split on the provider call itself:
//
//	here                     ReserveRefund, MarkRefundRequested, BindProviderRefund
//	                         → everything BEFORE the money can have moved
//	  … the provider is contacted, outside any transaction …
//	refundsettle.go          SettleRefund, CancelRefundReservation
//	                         → the `refund_debit` lands, or the lot comes back
//
// Everything in both files runs inside [Store.withWallet], like every other money
// operation in this package. A provider call inside a wallet transaction would
// hold the lock across a network round trip to Stripe, which on a hot wallet is
// the difference between a serialised operation and a stalled one — so the saga
// exists rather than a single method, and the states in between are durable
// precisely because the process can die there.
//
// The two step verbs (MarkRefundRequested, BindProviderRefund) move no wallet
// aggregate at all. They still go through `withWallet`, because LG-20's "no ad-hoc
// SQL path into a financial table" is about the PATH and not about whether a
// particular write happens to touch money: a second way into `refund_orders` is a
// second place the reservation and the order can disagree.

import (
	"github.com/google/uuid"

	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// refundOrderColumns is the projection every order read uses, in one place so a
// new column cannot be added to one scan and forgotten in another.
const refundOrderColumns = `refund_order_id::text, deposit_id::text, wallet_id::text, org_public_id,
	grant_id::text, state, state_at, amount::text, amount_minor, currency,
	provider_idempotency_key, provider_request,
	coalesce(provider_refund_id,''), coalesce(provider_refund_status,''),
	requested_at, last_attempt_at, attempts,
	settled_at, coalesce(effect_id::text,''), failed_at, coalesce(failure_reason,''),
	actor, reason, coalesce(on_behalf_of,''), created_at, updated_at,
	provider, coalesce(refund_state,''), coalesce(provider_idempotency_key_sent,'')`

func scanRefundOrder(row pgx.Row) (billing.RefundOrder, error) {
	var (
		o                   billing.RefundOrder
		state, provider     string
		amount, refundState string
		req                 []byte
	)
	if err := row.Scan(
		&o.RefundOrderID, &o.DepositID, &o.WalletID, &o.SubjectID,
		&o.GrantID, &state, &o.StateAt, &amount, &o.AmountMinor, &o.Currency,
		&o.ProviderIdempotencyKey, &req,
		&o.ProviderRefundID, &o.ProviderRefundStatus,
		&o.RequestedAt, &o.LastAttemptAt, &o.Attempts,
		&o.SettledAt, &o.EffectID, &o.FailedAt, &o.FailureReason,
		&o.Actor, &o.Reason, &o.OnBehalfOf, &o.CreatedAt, &o.UpdatedAt,
		&provider, &refundState, &o.ProviderIdempotencyKeySent,
	); err != nil {
		return billing.RefundOrder{}, err
	}
	pname, ok := billing.ParseProviderName(provider)
	if !ok {
		return billing.RefundOrder{}, billing.ErrInternal(
			"refund order "+o.RefundOrderID+" carries unknown provider "+provider, nil)
	}
	o.Provider = pname
	// The MAPPED state is the column (MP-7); the schema trigger derives it for a
	// Stripe row an old replica wrote with only the raw word.
	o.ProviderRefundState = billing.RefundState(refundState)
	o.State = billing.RefundOrderState(state)
	if !o.State.Valid() {
		// A state this binary does not know is a schema newer than the code. There is
		// no safe reading of it: treating it as in-flight holds a customer's credit
		// out of circulation forever, treating it as terminal releases a reservation
		// whose refund may still land.
		return billing.RefundOrder{}, billing.ErrInternal(
			"refund order "+o.RefundOrderID+" carries unknown state "+state, nil)
	}
	v, err := money.Parse(amount)
	if err != nil {
		return billing.RefundOrder{}, billing.ErrInternal(
			"refund order "+o.RefundOrderID+".amount = "+amount+" is not an exact decimal", err)
	}
	o.Amount = v
	o.ProviderRequest = json.RawMessage(req)
	return o, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// LG-20 op 7 — reserve
// ─────────────────────────────────────────────────────────────────────────────

// ReserveRefund is the eligibility test and the reservation, in ONE wallet-locked
// transaction. See billing.RefundStore.ReserveRefund.
//
// The single transaction is LG-25's requirement and it is the reason the whole
// operation is here rather than split between an application-layer check and a
// store write: "a Stripe refund issued before the local reservation exists is a
// refund the ledger cannot account for", and a check that commits before the
// reservation is a check that was true once.
func (s *Store) ReserveRefund(
	ctx context.Context, cmd billing.ReserveRefundCommand,
) (billing.RefundOrderResult, error) {
	if err := validateReserveRefund(cmd); err != nil {
		return billing.RefundOrderResult{}, err
	}
	// Read the deposit OUTSIDE the lock, for its subject only. The wallet cannot be
	// locked without knowing which one it is, and every figure the decision rests on
	// is re-read inside — the same shape SettleDeposit and SettleDispute use.
	head, err := s.ReadDeposit(ctx, cmd.DepositID)
	if err != nil {
		return billing.RefundOrderResult{}, err
	}

	var out billing.RefundOrderResult
	wallet, err := s.withWallet(ctx, head.SubjectID, func(ctx context.Context, t *txn) error {
		dep, derr := t.lockDeposit(ctx, cmd.DepositID)
		if derr != nil {
			return derr
		}
		// An order that is not FAILED already owns this deposit's refund. Returning it
		// is what makes the operator verb safe to press twice — and safe for two
		// admins to press at once, because the wallet lock serialises them and the
		// second one reads the first one's row. The UNIQUE index behind it is the
		// backstop for a writer that never took this lock.
		existing, found, lerr := t.lockActiveRefundOrder(ctx, cmd.DepositID)
		if lerr != nil {
			return lerr
		}
		if found {
			out.Order, out.Reserved = existing, existing.Amount
			if !existing.State.HoldsReservation() {
				out.Reserved = 0
			}
			return nil
		}

		lot, hasLot, gerr := t.lockDepositPurchasedLot(ctx, cmd.DepositID)
		if gerr != nil {
			return gerr
		}
		if !hasLot {
			// No lot the deposit created means there is nothing to reserve. It is
			// reported as the deposit-level condition rather than as a 404, because
			// from the caller's side it is one of the reasons a purchase is not
			// refundable and belongs in the same list as the other twelve.
			//
			// EVERY evaluable condition still travels. The earlier version answered
			// this path with two hand-written codes, which meant a deposit that was
			// uncredited AND had no charge bound was told only about the lot — and the
			// charge is the actionable one (that deposit needs reconciling, not
			// refunding). The lot conditions are the only ones genuinely unevaluable
			// here.
			// R-conditions first, then B4b's — the contract's documented order,
			// which CheckRefundAdmission also produces on the lot-bearing path.
			conditions := billing.CheckRefundWalletConditions(
				t.wallet.Frozen(), t.wallet.OutstandingDebt, dep.DebtRepaidAmount)
			conditions = append(conditions, billing.CheckRefundDepositConditions(
				dep, cmd.RequestedAmount, cmd.RequestedAmountMinor)...)
			return billing.ErrRefundNotEligible(cmd.DepositID,
				append(conditions, billing.RefundB4bGrantBelongsDeposit))
		}
		holds, herr := t.activeHolds(ctx)
		if herr != nil {
			return herr
		}
		// R4's input. It is taken from the LOT's own reservation state rather than from
		// the absence of an order row, because the lot is B2's representation of a
		// refund reservation and it is the thing `reserved_refunds` is reconciled
		// against — so a REFUND_PENDING lot with no order behind it (a hand-written
		// repair, a half-rolled-back deploy) still refuses rather than being reserved
		// twice.
		var reserved money.Amount
		if lot.RefundReservation == billing.RefundReservationPending {
			reserved = lot.Remaining
		}
		if conditions := billing.CheckRefundAdmission(billing.RefundAdmission{
			Deposit:                  dep,
			Lot:                      lot,
			ActiveAuthorizationHolds: holds[lot.GrantID],
			ActiveRefundReservations: reserved,
			RequestedAmount:          cmd.RequestedAmount,
			RequestedAmountMinor:     cmd.RequestedAmountMinor,
			WalletFrozen:             t.wallet.Frozen(),
			OutstandingDebt:          t.wallet.OutstandingDebt,
			Now:                      t.now,
		}); len(conditions) > 0 {
			return billing.ErrRefundNotEligible(cmd.DepositID, conditions)
		}

		// THE BODY, VERIFIED AGAINST THE LOCKED ROWS, before it is stored.
		//
		// Until now the only things checked about `provider_request` were that it was
		// present and that it was JSON. That leaves the one failure that matters
		// undetected: a caller regression that assembles the body around a different
		// amount, a different deposit or a different charge than the row this
		// transaction is about to write. Nothing downstream would notice — the
		// provider would move the amount the BODY names, the `refund_debit` would
		// move the amount the ROW names, and each would look correct on its own
		// until a reconciliation ran over both.
		//
		// So every immutable field is compared against a fact read under this lock:
		// the row's identity and key from `want`, and the provider objects from the
		// locked deposit itself. Exact agreement or refusal — there is no field here
		// whose disagreement has a safe reading.
		in, verr := billing.DecodeRefundRequest(cmd.ProviderRequest, billing.RefundRequestBinding{
			RefundOrderID: cmd.RefundOrderID,
			DepositID:     dep.DepositID,
			// The QUOTE, not the caller's figure. The admission above already compared
			// the two, so using the quote makes the body agree with the deposit's own
			// immutable arithmetic rather than with the request that quoted it.
			AmountMinor:    dep.Quote.PrincipalMinor,
			Currency:       dep.Quote.Currency,
			Reason:         billing.RefundReasonRequestedByCustomer,
			IdempotencyKey: billing.RefundIdempotencyKey(cmd.RefundOrderID),
		})
		if verr != nil {
			return verr
		}
		if aerr := in.AgreesWithDeposit(dep); aerr != nil {
			return aerr
		}
		// The CALLER's currency, against the locked quote. The body's was compared
		// above; this is the other half, and without it the two could disagree in a
		// way nothing downstream survives — the row would be written in the caller's
		// currency while the persisted body carried the quote's, and every later
		// re-drive would refuse the mismatch and hold the reservation forever. No
		// money moves in that state, which is exactly why it would sit unnoticed
		// until a human went looking for the customer's missing credit.
		if !strings.EqualFold(cmd.Currency, dep.Quote.Currency) {
			return billing.ErrInvariant("B4b-request-binding",
				"refund order "+cmd.RefundOrderID+" was requested in "+cmd.Currency+
					" while deposit "+dep.DepositID+" is quoted in "+dep.Quote.Currency)
		}

		// LG-25: the lot is marked BEFORE anything leaves this process.
		if rerr := t.reserveLot(ctx, lot); rerr != nil {
			return rerr
		}
		order, ierr := t.insertRefundOrder(ctx, dep, lot, cmd)
		if ierr != nil {
			return ierr
		}
		out.Order, out.Created, out.Reserved = order, true, lot.Remaining
		return nil
	})
	if err != nil {
		return billing.RefundOrderResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

func validateReserveRefund(cmd billing.ReserveRefundCommand) error {
	switch {
	case strings.TrimSpace(cmd.RefundOrderID) == "":
		return billing.ErrInvalidRequest(
			"a refund order needs an id: it is the idempotency key of both the reservation and the provider call")
	case strings.TrimSpace(cmd.DepositID) == "":
		return billing.ErrInvalidRequest("a refund order must name the deposit it refunds")
	case strings.TrimSpace(cmd.Actor) == "" || strings.TrimSpace(cmd.Reason) == "":
		return billing.ErrInvalidRequest(
			"a refund order needs an actor and a reason: a refund is a discretionary movement of a " +
				"customer's money and an unattributed one is indistinguishable from a bug")
	case len(cmd.ProviderRequest) == 0:
		// The body is what makes a re-drive safe. An order created without it could
		// only be resumed by rebuilding the request, which is the defect B3's
		// `provider_request` column exists to prevent — so it is refused at the door
		// rather than discovered during recovery.
		return billing.ErrInvalidRequest(
			"a refund order needs its provider request body: a re-drive must present the " +
				"provider byte-identical parameters under the same idempotency key")
	case !json.Valid(cmd.ProviderRequest):
		return billing.ErrInvalidRequest("a refund order's provider request must be valid JSON")
	case !cmd.RequestedAmount.IsPositive() || cmd.RequestedAmountMinor <= 0:
		return billing.ErrInvalidRequest("a refund amount must be positive")
	case len(cmd.Currency) != 3:
		return billing.ErrInvalidRequest("a refund order needs a three-letter currency")
	}
	return nil
}

// reserveLot marks the lot REFUND_PENDING and moves `reserved_refunds` by its
// whole remaining value.
//
// The two have to move together, because `CheckWalletInvariants` reconciles
// `reserved_refunds` against the summed remaining value of the lots in that state
// — a mark with no delta understates reserved and overstates `available`, which
// lets a new authorization be issued against money already promised to a card.
//
// The UPDATE is conditional on the lot still being NONE, so a concurrent writer
// that got there first leaves this transaction with an affected-row count of zero
// rather than a silently double-counted reservation.
func (t *txn) reserveLot(ctx context.Context, lot billing.Grant) error {
	tag, err := t.tx.Exec(ctx, `
UPDATE credit_grants SET refund_reservation_state = 'REFUND_PENDING', updated_at = now()
WHERE grant_id = $1::uuid AND wallet_id = $2::uuid AND refund_reservation_state = 'NONE'`,
		lot.GrantID, t.wallet.WalletID)
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() != 1 {
		return billing.ErrConflict("refund_reservation_conflict",
			"lot "+lot.GrantID+" could not be reserved: its reservation state moved under this transaction",
			"LG-25", billingcontract.AlertWarn)
	}
	var aerr error
	if t.dResRefund, aerr = money.Add(t.dResRefund, lot.Remaining); aerr != nil {
		return billing.ErrInternal("refund reservation delta overflowed", aerr)
	}
	return nil
}

// releaseLot is reserveLot's inverse: the lot leaves REFUND_PENDING for `to` and
// `reserved_refunds` gives back exactly what the lot still holds.
//
// It releases the LOT's current remaining value rather than the order's amount, and
// the two are equal by construction (nothing may spend or revoke a reserved lot —
// `loadSpendableLots` excludes it and a reversal against it defers). Reading it
// from the lot is what makes the release self-correcting anyway: the figure
// `reserved_refunds` has to end up agreeing with is the lot's, so the lot is what
// the delta comes from.
func (t *txn) releaseLot(ctx context.Context, lot billing.Grant, to billing.RefundReservationState) error {
	tag, err := t.tx.Exec(ctx, `
UPDATE credit_grants SET refund_reservation_state = $3, updated_at = now()
WHERE grant_id = $1::uuid AND wallet_id = $2::uuid AND refund_reservation_state = 'REFUND_PENDING'`,
		lot.GrantID, t.wallet.WalletID, string(to))
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() != 1 {
		return billing.ErrInvariant("LG-25",
			"lot "+lot.GrantID+" was not holding a refund reservation when one was released")
	}
	var serr error
	if t.dResRefund, serr = money.Sub(t.dResRefund, lot.Remaining); serr != nil {
		return billing.ErrInternal("refund reservation delta underflowed", serr)
	}
	return nil
}

// insertRefundOrder writes the order.
//
// Every money-bearing column comes from a row read under the lock rather than
// from the command: the amount from the LOT (R5 makes them equal, and the lot is
// what the reservation is against), the minor units from the command only after
// the admission has compared them to the quote, and the currency from the QUOTE.
// A caller cannot make this row disagree with the deposit it names.
func (t *txn) insertRefundOrder(
	ctx context.Context, dep billing.Deposit, lot billing.Grant, cmd billing.ReserveRefundCommand,
) (billing.RefundOrder, error) {
	o, err := scanRefundOrder(t.tx.QueryRow(ctx, `
INSERT INTO refund_orders
  (refund_order_id, deposit_id, wallet_id, org_public_id, grant_id,
   state, state_at, amount, amount_minor, currency,
   provider_idempotency_key, provider_request, actor, reason, on_behalf_of,
   provider, provider_idempotency_key_sent)
VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5::uuid,
        'PENDING', $6, $7::numeric, $8, $9, $10, $11, $12, $13, $14, $15, nullif($16,''))
RETURNING `+refundOrderColumns,
		cmd.RefundOrderID, dep.DepositID, t.wallet.WalletID, t.wallet.OrgPublicID, lot.GrantID,
		t.now, lot.Remaining.String(), cmd.RequestedAmountMinor, strings.ToUpper(dep.Quote.Currency),
		billing.RefundIdempotencyKey(cmd.RefundOrderID), cmd.ProviderRequest,
		cmd.Actor, cmd.Reason, nullIfEmpty(strings.TrimSpace(cmd.OnBehalfOf)),
		// MP-4: the order asks the provider the deposit's charge lives at.
		string(dep.Provider), cmd.ProviderIdempotencyKeySent))
	if err != nil {
		return billing.RefundOrder{}, translateCommitError(err)
	}
	return o, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// The two step verbs
// ─────────────────────────────────────────────────────────────────────────────

// MarkRefundRequested moves PENDING → PROVIDER_REQUESTED before the provider is
// contacted. See billing.RefundStore.MarkRefundRequested.
func (s *Store) MarkRefundRequested(
	ctx context.Context, cmd billing.RefundOrderStepCommand,
) (billing.RefundOrder, error) {
	return s.stepRefundOrder(ctx, cmd.RefundOrderID, func(ctx context.Context, t *txn, o billing.RefundOrder) (billing.RefundOrder, error) {
		if o.State == billing.RefundOrderProviderRequested {
			// Already asked. The attempt counter still moves, because this IS another
			// attempt at the provider and the resume ordering reads it.
			return t.stampRefundAttempt(ctx, o)
		}
		if o.State != billing.RefundOrderPending {
			return billing.RefundOrder{}, billing.ErrConflict(billing.CodeRefundOrderConflict,
				"refund order "+o.RefundOrderID+" is "+string(o.State)+
					" and cannot be moved to PROVIDER_REQUESTED",
				"B4b-saga", billingcontract.AlertWarn)
		}
		out, err := scanRefundOrder(t.tx.QueryRow(ctx, `
UPDATE refund_orders SET
  state           = 'PROVIDER_REQUESTED',
  requested_at    = coalesce(requested_at, $2),
  last_attempt_at = $2,
  attempts        = attempts + 1
WHERE refund_order_id = $1::uuid AND state = 'PENDING'
RETURNING `+refundOrderColumns, o.RefundOrderID, cmd.Now))
		if errors.Is(err, pgx.ErrNoRows) {
			return billing.RefundOrder{}, billing.ErrConflict(billing.CodeRefundOrderConflict,
				"refund order "+o.RefundOrderID+" left PENDING under this transaction",
				"B4b-saga", billingcontract.AlertWarn)
		}
		if err != nil {
			return billing.RefundOrder{}, translateCommitError(err)
		}
		return out, nil
	})
}

// BindProviderRefund records the provider's answer. See
// billing.RefundStore.BindProviderRefund.
//
// `provider_refund_id` is bound through a `coalesce`, so a replay of the same id
// is a no-op rather than a trigger RAISE — the guard makes the column write-once
// and a RAISE would abort a transaction that is otherwise a correct replay. A
// DIFFERENT id is refused here, before the guard sees it, so the refusal names the
// cause instead of a constraint.
func (s *Store) BindProviderRefund(
	ctx context.Context, cmd billing.BindProviderRefundCommand,
) (billing.RefundOrder, error) {
	if strings.TrimSpace(cmd.ProviderRefundID) == "" {
		return billing.RefundOrder{}, billing.ErrInvalidRequest(
			"binding a provider refund needs the refund object's id: it is what B4a reads to " +
				"decide the refund was ours")
	}
	return s.stepRefundOrder(ctx, cmd.RefundOrderID, func(ctx context.Context, t *txn, o billing.RefundOrder) (billing.RefundOrder, error) {
		if o.ProviderRefundID != "" && o.ProviderRefundID != cmd.ProviderRefundID {
			return billing.RefundOrder{}, billing.ErrConflict(billing.CodeRefundOrderConflict,
				"refund order "+o.RefundOrderID+" is bound to provider refund "+o.ProviderRefundID+
					", now asserting "+cmd.ProviderRefundID+
					"; two refund objects under one order is two movements of money under one key",
				"B4b-bind", billingcontract.AlertPage)
		}
		if o.State.Terminal() {
			// A terminal order does not learn new provider facts. On SUCCEEDED the id is
			// already the one asserted (checked above); on FAILED the reservation is gone
			// and binding an id would claim an accounted refund that has no effect behind
			// it.
			return o, nil
		}
		out, err := scanRefundOrder(t.tx.QueryRow(ctx, `
UPDATE refund_orders SET
  provider_refund_id     = coalesce(provider_refund_id, $2),
  provider_refund_status = $3,
  -- The MAPPED state beside the raw word (MP-7). NULL when the adapter mapped
  -- nothing, which every reader treats as in flight; the 000019 trigger fills
  -- it for a Stripe row written by a binary that maps nothing.
  refund_state           = nullif($5,''),
  last_attempt_at        = $4
WHERE refund_order_id = $1::uuid
RETURNING `+refundOrderColumns,
			o.RefundOrderID, cmd.ProviderRefundID, nullIfEmpty(cmd.Status), cmd.Now, string(cmd.State)))
		if err != nil {
			return billing.RefundOrder{}, translateCommitError(err)
		}
		return out, nil
	})
}

// stepRefundOrder is the shared shell of the two step verbs: take the wallet lock,
// take the order's row lock, run `fn`.
//
// The wallet lock is taken even though neither verb moves a wallet aggregate,
// because it is the lock every OTHER writer of this order takes — a settlement, a
// cancellation, a reversal deferring to it. Stepping outside it would make the
// order's state readable in the middle of somebody else's transaction.
func (s *Store) stepRefundOrder(
	ctx context.Context, refundOrderID string,
	fn func(context.Context, *txn, billing.RefundOrder) (billing.RefundOrder, error),
) (billing.RefundOrder, error) {
	head, err := s.ReadRefundOrder(ctx, refundOrderID)
	if err != nil {
		return billing.RefundOrder{}, err
	}
	var out billing.RefundOrder
	if _, err := s.withWallet(ctx, head.SubjectID, func(ctx context.Context, t *txn) error {
		locked, found, lerr := t.lockRefundOrder(ctx, refundOrderID)
		if lerr != nil {
			return lerr
		}
		if !found {
			return billing.ErrRefundOrderNotFound(refundOrderID)
		}
		out, lerr = fn(ctx, t, locked)
		return lerr
	}); err != nil {
		return billing.RefundOrder{}, err
	}
	return out, nil
}

func (t *txn) stampRefundAttempt(ctx context.Context, o billing.RefundOrder) (billing.RefundOrder, error) {
	out, err := scanRefundOrder(t.tx.QueryRow(ctx, `
UPDATE refund_orders SET last_attempt_at = $2, attempts = attempts + 1
WHERE refund_order_id = $1::uuid
RETURNING `+refundOrderColumns, o.RefundOrderID, t.now))
	if err != nil {
		return billing.RefundOrder{}, translateCommitError(err)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Locks and reads
// ─────────────────────────────────────────────────────────────────────────────

func (t *txn) lockRefundOrder(ctx context.Context, refundOrderID string) (billing.RefundOrder, bool, error) {
	o, err := scanRefundOrder(t.tx.QueryRow(ctx,
		`SELECT `+refundOrderColumns+` FROM refund_orders WHERE refund_order_id = $1::uuid FOR UPDATE`,
		refundOrderID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.RefundOrder{}, false, nil
	}
	if err != nil {
		if pe := billing.AsProtocolError(err); pe != nil && pe.Code == billing.CodeInternal {
			return billing.RefundOrder{}, false, err
		}
		return billing.RefundOrder{}, false, billing.ErrInternal("lock refund order", err)
	}
	if o.WalletID != t.wallet.WalletID {
		// Unreachable through the composite FK, asserted because the consequence would
		// be refunding one subject's credit against another's order.
		return billing.RefundOrder{}, false, billing.ErrInvariant("BS-8",
			"refund order "+o.RefundOrderID+" names a different wallet than the locked one")
	}
	return o, true, nil
}

// lockActiveRefundOrder returns the deposit's non-FAILED order, if any.
//
// `state <> 'FAILED'` is exactly the partial UNIQUE index's predicate, so this
// query and that index answer the same question — which is what makes "one active
// order per deposit" a fact rather than a hope.
func (t *txn) lockActiveRefundOrder(ctx context.Context, depositID string) (billing.RefundOrder, bool, error) {
	o, err := scanRefundOrder(t.tx.QueryRow(ctx,
		`SELECT `+refundOrderColumns+` FROM refund_orders
		 WHERE deposit_id = $1::uuid AND state <> 'FAILED' FOR UPDATE`, depositID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.RefundOrder{}, false, nil
	}
	if err != nil {
		if pe := billing.AsProtocolError(err); pe != nil && pe.Code == billing.CodeInternal {
			return billing.RefundOrder{}, false, err
		}
		return billing.RefundOrder{}, false, billing.ErrInternal("lock the deposit's refund order", err)
	}
	return o, true, nil
}

// lockDepositPurchasedLot reads the lot the deposit CREATED, locked.
//
// `source_key = <deposit id>` is LG-9's key for a purchased lot, and it is the
// scoping that keeps a refund off a lot the deposit merely mentions — a restitution
// grant records the repaying deposit in its provenance, and refunding that through
// a purchase's window would hand back a dispute's compensation.
func (t *txn) lockDepositPurchasedLot(ctx context.Context, depositID string) (billing.Grant, bool, error) {
	g, err := scanGrant(t.tx.QueryRow(ctx,
		`SELECT `+grantColumns+` FROM credit_grants
		 WHERE wallet_id = $1::uuid AND source_key = $2 AND kind = 'purchased' FOR UPDATE`,
		t.wallet.WalletID, depositID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.Grant{}, false, nil
	}
	if err != nil {
		return billing.Grant{}, false, billing.ErrInvariant("LG-I2", err.Error())
	}
	return g, true, nil
}

func (t *txn) lockGrant(ctx context.Context, grantID string) (billing.Grant, bool, error) {
	g, err := scanGrant(t.tx.QueryRow(ctx,
		`SELECT `+grantColumns+` FROM credit_grants
		 WHERE grant_id = $1::uuid AND wallet_id = $2::uuid FOR UPDATE`, grantID, t.wallet.WalletID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.Grant{}, false, nil
	}
	if err != nil {
		return billing.Grant{}, false, billing.ErrInvariant("LG-I2", err.Error())
	}
	return g, true, nil
}

// refundReservationHeld reports whether any order on this deposit still holds its
// lot out of circulation.
//
// It is the predicate every REVERSAL consults before revoking the deposit's lots,
// and it is not a courtesy: revoking a lot whose remaining value is counted in
// `reserved_refunds` breaks LG-I3 (`reserved <= Σ grant_remaining`) at the flush,
// so without it a chargeback arriving mid-refund aborts with a constraint name that
// says "wallet" and explains nothing.
func (t *txn) refundReservationHeld(ctx context.Context, depositID string) (billing.RefundOrder, bool, error) {
	// A reversal's deposit attribution is a caller string, not always one of OUR
	// deposit ids — the ledger's other identifiers are free text. refund_orders
	// keys deposits by uuid, so a non-uuid id cannot have an order by
	// construction; asking postgres to cast it would answer 22P02 instead of
	// "no reservation" and turn every legacy-id reversal into an internal error.
	if uuid.Validate(depositID) != nil {
		return billing.RefundOrder{}, false, nil
	}
	o, err := scanRefundOrder(t.tx.QueryRow(ctx,
		`SELECT `+refundOrderColumns+` FROM refund_orders
		 WHERE deposit_id = $1::uuid AND state IN ('PENDING','PROVIDER_REQUESTED')
		 FOR UPDATE`, depositID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.RefundOrder{}, false, nil
	}
	if err != nil {
		if pe := billing.AsProtocolError(err); pe != nil && pe.Code == billing.CodeInternal {
			return billing.RefundOrder{}, false, err
		}
		return billing.RefundOrder{}, false, billing.ErrInternal("read the deposit's refund reservation", err)
	}
	return o, true, nil
}

// refundOrderClaiming returns the order that owns a provider refund object, if
// any.
//
// It is the DEFINITIVE form of B4a's `InternalRefundExists`, and it is available
// earlier: the id is bound as soon as the provider answers, while the ledger effect
// appears only once the refund has settled. Both are kept — the effect payload
// because B4a's query reads it and that contract stands, this column because it
// closes the window between the provider's answer and the settlement.
// stripeRefundState maps Stripe's four refund words onto the domain state for a
// row that predates the `refund_state` column. Anything else is the empty state
// (in flight). It is the store's copy of the schema backfill rule, not a second
// adapter: it exists only to read old rows.
func stripeRefundState(raw string) billing.RefundState {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "succeeded":
		return billing.RefundSucceeded
	case "pending", "requires_action":
		return billing.RefundPending
	case "failed":
		return billing.RefundFailed
	case "canceled", "cancelled":
		return billing.RefundCanceled
	}
	return ""
}

func (t *txn) refundOrderClaiming(ctx context.Context, providerRefundID string) (billing.RefundOrder, bool, error) {
	if strings.TrimSpace(providerRefundID) == "" {
		return billing.RefundOrder{}, false, nil
	}
	o, err := scanRefundOrder(t.tx.QueryRow(ctx,
		`SELECT `+refundOrderColumns+` FROM refund_orders WHERE provider_refund_id = $1`,
		providerRefundID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.RefundOrder{}, false, nil
	}
	if err != nil {
		if pe := billing.AsProtocolError(err); pe != nil && pe.Code == billing.CodeInternal {
			return billing.RefundOrder{}, false, err
		}
		return billing.RefundOrder{}, false, billing.ErrInternal("read the order claiming a provider refund", err)
	}
	return o, true, nil
}

// recordRefundAudit writes an audit row INSIDE the operation's own transaction,
// with the outcome filled in.
//
// The caller supplies who and why; this fills in what happened, because a row
// describing an intention is worth much less than one describing an effect — and
// writing it on a second connection after the commit is lossy in exactly the case
// that matters (the process dies, the next pass sees a no-op, and the gap never
// heals).
func (t *txn) recordRefundAudit(
	ctx context.Context, cmd billing.RefundOpsAuditCommand, o billing.RefundOrder,
) error {
	if cmd.Action == "" || cmd.TargetID == "" {
		return billing.ErrInvalidRequest("a refund audit row needs an action and a target")
	}
	if strings.TrimSpace(cmd.Actor) == "" || strings.TrimSpace(cmd.Reason) == "" {
		return billing.ErrInvalidRequest("a refund audit row needs an actor and a reason")
	}
	detail := map[string]any{}
	for k, v := range cmd.Detail {
		detail[k] = v
	}
	detail["refund_order_id"] = o.RefundOrderID
	detail["state"] = string(o.State)
	detail["amount"] = o.Amount.String()
	detail["provider_refund_id"] = o.ProviderRefundID
	detail["failure_reason"] = o.FailureReason
	if _, err := t.tx.Exec(ctx, `
INSERT INTO billing_ops_audit (action, target_id, actor, reason, detail, created_at, on_behalf_of)
VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		cmd.Action, cmd.TargetID, cmd.Actor, cmd.Reason, mustJSON(detail), t.now,
		nullIfEmpty(strings.TrimSpace(cmd.OnBehalfOf))); err != nil {
		return translateCommitError(err)
	}
	return nil
}
