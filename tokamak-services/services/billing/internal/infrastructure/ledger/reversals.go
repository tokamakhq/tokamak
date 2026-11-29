package ledger

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// ApplyReversal is LG-20 op 5: a chargeback or dispute against one deposit.
//
// LG-12 scopes the revocation to the REVERSED DEPOSIT's own lots, in reverse
// creation order within that deposit, and the residue becomes debt. A reversal
// that reached another deposit's lots would destroy the provenance a won dispute
// needs (LG-13 could not compute its compensation) and would let one chargeback
// consume an unrelated, healthy purchase.
//
// The whole reversal is one effect of −A plus a per-lot revocation plus a
// per-source debt increase, which is LG-20a's "state the balancing mutation":
// `−A` on the ledger equals `Σ revoked` off the lots plus the debt increase, so
// LG-1 holds after the transaction.
func (s *Store) ApplyReversal(ctx context.Context, cmd billing.ReversalCommand) (billing.ReversalResult, error) {
	if err := billing.ValidateSubjectID(cmd.SubjectID); err != nil {
		return billing.ReversalResult{}, err
	}
	var res billing.ReversalResult
	wallet, err := s.withWallet(ctx, cmd.SubjectID, func(ctx context.Context, t *txn) error {
		var err error
		res, err = t.applyReversal(ctx, cmd)
		return err
	})
	if err != nil {
		return billing.ReversalResult{}, err
	}
	res.Wallet = wallet
	return res, nil
}

// applyReversal is THE reversal path — the effect, the LG-12 revocation, the
// per-source debt residue and the freeze — and it is the only one.
//
// It is a method on txn rather than the body of [Store.ApplyReversal] so B4a's
// dispute and external-refund settlements can run it INSIDE their own
// transaction, alongside the dispute row and the deposit's reversal aggregates,
// without a second implementation of the split. Plan §5 B4a says to use B2's
// existing typed operations rather than building new crediting paths, and two
// debiting paths that "should" agree is how a wallet ends up with two answers for
// one chargeback.
func (t *txn) applyReversal(ctx context.Context, cmd billing.ReversalCommand) (billing.ReversalResult, error) {
	var res billing.ReversalResult
	if cmd.DisputeID == "" || cmd.DepositID == "" {
		return res, billing.ErrInvalidRequest("a reversal must name both its dispute and the deposit it reverses (LG-12)")
	}
	if !cmd.Amount.IsPositive() {
		return res, billing.ErrInvalidRequest("a reversal amount must be positive")
	}
	if !cmd.Origin.Valid() {
		return res, billing.ErrInvalidRequest(
			"unknown reversal origin " + string(cmd.Origin) + ": the freezing branch is the default, " +
				"so an origin nobody recognises must not fall into it")
	}
	neg, nerr := cmd.Amount.Neg()
	if nerr != nil {
		return res, billing.ErrInternal("negate reversal amount", nerr)
	}
	effRes, eerr := t.appendEffect(ctx, effect{
		Type:    billingcontract.EffectReversal,
		Source:  cmd.DisputeID,
		Amount:  neg,
		Payload: map[string]any{"deposit_id": cmd.DepositID},
	})
	if eerr != nil {
		return res, eerr
	}
	res.EffectID = effRes.EffectID
	if effRes.Duplicate {
		// LG-7: an equal duplicate returns the stored effect and writes
		// nothing further. The lot and debt mutations are keyed on the same
		// dispute id, so they are already applied.
		//
		// `incurred_at` is compared EXPLICITLY, because appendEffect's equality
		// check covers the amount, the wallet and the linked charge but not
		// this — and it is what LG-11a orders repayment by. A retry carrying a
		// different one asserts a different position in the repayment queue for
		// the same obligation, which decides which obligation the next deposit
		// pays off first. That is a divergent intent, not a replay.
		if derr := t.assertObligationIncurredAt(ctx, cmd.DisputeID, cmd.IncurredAt); derr != nil {
			return res, derr
		}
		res.Duplicate = true
		// The freeze is STILL asserted on a duplicate — UNLESS this reversal has
		// already been compensated.
		//
		// Re-asserting it is what makes a redelivered chargeback for an OPEN dispute
		// find the wallet frozen even if something thawed it in between, and
		// acquiring an existing hold is a no-op, so the ordinary redelivery costs one
		// insert that does nothing.
		//
		// The exception is the sequence that would otherwise freeze a wallet forever:
		// debit, win, compensate (hold released, wallet thawed), then a redelivery of
		// the ORIGINAL created event. Taking a fresh hold there re-freezes a customer
		// over money that has already been given back, and nothing would release it —
		// the dispute is terminal, so no future transition runs. A compensated
		// reversal is finished, and a replay of it must not resurrect its freeze.
		compensated, cerr := t.reversalCompensated(ctx, cmd.DisputeID)
		if cerr != nil {
			return res, cerr
		}
		if compensated {
			return res, nil
		}
		// SUPPRESSIBLE, because no money moved in this call. A re-assert on a
		// duplicate is a REPAIR, and a repair must not overrule the operator who
		// deliberately thawed this wallet while the dispute is still open — that is
		// the loop the `force_released` marker exists to break.
		if err := t.freezeForReversal(ctx, cmd, 0); err != nil {
			return res, err
		}
		return res, nil
	}

	// A REFUND ORDER holding this deposit's lot out of circulation makes the
	// revocation undecidable, and this is the authoritative check — B4a's callers
	// each perform their own, earlier and against a view read before the lock.
	//
	// Two reasons, and the second is the one that would otherwise fail obscurely.
	// The classification reason is B4a's own: a refund order in flight is about to
	// take the principal back to the customer's card, so how much of this
	// withdrawal is revocable credit and how much is platform loss depends on an
	// outcome nobody has yet. The mechanical reason is LG-I3: the lot's remaining
	// value is counted in `reserved_refunds`, so revoking it drives
	// `reserved > Σ grant_remaining` and the transaction aborts at the flush with a
	// constraint name that says "wallet" and explains nothing.
	//
	// So it is refused RETRYABLY, and the order's own settlement or cancellation
	// wakes the blocked rows for this deposit immediately (the same mechanism a
	// dispute's verdict uses). Nothing is decided while both answers are possible.
	if held, ok, herr := t.refundReservationHeld(ctx, cmd.DepositID); herr != nil {
		return res, herr
	} else if ok {
		return res, billing.ErrRefundAwaitsOrder(cmd.DepositID, held)
	}

	lots, lerr := t.loadDepositLots(ctx, cmd.DepositID)
	if lerr != nil {
		return res, lerr
	}
	plan, perr := billing.PlanRevocation(lots, cmd.Amount)
	if perr != nil {
		return res, perr
	}
	for _, alloc := range plan.PerLot {
		if err := t.applyAllocation(ctx, "revocation", cmd.DisputeID, alloc); err != nil {
			return res, err
		}
		var err error
		if res.Revoked, err = money.Add(res.Revoked, alloc.Amount); err != nil {
			return res, billing.ErrInternal("revoked total overflowed", err)
		}
	}
	res.DebtCreated = plan.DebtResidue
	if plan.DebtResidue.IsPositive() {
		if err := t.raiseDebt(ctx, debtRaise{
			DebtSourceID: cmd.DisputeID,
			OriginKind:   "reversal",
			Amount:       plan.DebtResidue,
			SourceID:     cmd.DisputeID,
			IncurredAt:   cmd.IncurredAt,
		}); err != nil {
			return res, err
		}
	}
	// NOT suppressible: money moved in THIS call, so the floor is this transaction's
	// wallet version. An override granted before this withdrawal was decided on facts
	// that no longer hold, and honouring it here would leave a wallet trading against
	// money that has just left — the inquiry-that-escalates sequence.
	if err := t.freezeForReversal(ctx, cmd, t.wallet.Version); err != nil {
		return res, err
	}
	return res, nil
}

// freezeForReversal applies plan §4.7's freeze, for the reversals that call for
// one.
//
// A DISPUTE freezes: paid AND free traffic are blocked while money is actively in
// dispute, and AZ-34's epoch bump invalidates every outstanding status lease
// without having to reach its holders. An EXTERNAL REFUND does not — see
// billing.ReversalOrigin for why the two differ, and note that the zero value is
// the freezing one.
//
// The hold is keyed on the reversal's own id, so a won dispute can only ever
// release the freeze IT took. That is the whole B4a change: B2 compared a reason
// string, which can name exactly one holder and therefore cleared the freeze of a
// wallet two disputes were holding.
// `overrideFloorVersion` is the wallet version an audited override has to have
// been granted at or after in order to suppress this hold. Its two values are the
// two meanings a call here can have: zero for a re-assert that moved no money (a
// repair, which an override outranks), and this transaction's own wallet version
// for a withdrawal happening now (which outranks an override granted before it).
//
// The second value is `t.wallet.Version` — the same number the debit stamp records
// in this transaction — so the intermediate acquire and the settlement's final
// freeze step reach the same conclusion instead of disagreeing halfway through.
func (t *txn) freezeForReversal(
	ctx context.Context, cmd billing.ReversalCommand, overrideFloorVersion int64,
) error {
	if cmd.Origin == billing.ReversalOriginExternalRefund {
		return nil
	}
	_, err := t.acquireFreezeHold(ctx,
		freezeHoldForDispute(t.wallet.OrgPublicID, cmd.DisputeID, overrideFloorVersion, t.now))
	return err
}

// reversalCompensated reports whether this reversal has already been given back.
//
// It reads the LEDGER, because the compensation effect is the thing that cannot
// happen twice (LG-7) and is therefore the only authoritative answer to "is this
// reversal finished".
func (t *txn) reversalCompensated(ctx context.Context, sourceID string) (bool, error) {
	var exists bool
	if err := t.tx.QueryRow(ctx, `
SELECT EXISTS (
  SELECT 1 FROM ledger_effects
  WHERE effect_type = 'reversal_compensation' AND source_id = $1 AND wallet_id = $2)`,
		sourceID, t.wallet.WalletID).Scan(&exists); err != nil {
		return false, billing.ErrInternal("check whether the reversal was compensated", err)
	}
	return exists, nil
}

// loadDepositLots reads the lots a deposit created, and ONLY those.
//
// The scoping is the whole point of LG-12, so it is expressed as a query
// predicate rather than as a filter the caller is trusted to apply: a lot
// belongs to the deposit iff its `source_key` names that deposit, which is the
// same key `deposit_credit`'s effect uses.
func (t *txn) loadDepositLots(ctx context.Context, depositID string) ([]billing.Grant, error) {
	// The provenance match requires `origin = 'deposit'` AND the deposit id, not
	// the deposit id alone. That was a real over-match: a restitution grant
	// records the REPAYING DEPOSIT in its provenance (LG-13c makes the triple
	// mandatory), so a later reversal of that deposit would have revoked the
	// restitution lot — money handed back for a DIFFERENT dispute — violating
	// LG-12's scoping and LG-I8, and producing the wrong revocation/debt split.
	// Only a lot the deposit CREATED carries origin = 'deposit'.
	rows, err := t.tx.Query(ctx, `
SELECT `+grantColumns+`
FROM credit_grants
WHERE wallet_id = $1
  AND (source_key = $2
       OR (provenance ->> 'origin' = 'deposit' AND provenance ->> 'deposit_id' = $2))
ORDER BY created_at DESC, grant_id DESC
FOR UPDATE`, t.wallet.WalletID, depositID)
	if err != nil {
		return nil, billing.ErrInternal("load deposit lots", err)
	}
	defer rows.Close()
	var out []billing.Grant
	for rows.Next() {
		g, serr := scanGrant(rows)
		if serr != nil {
			return nil, billing.ErrInvariant("LG-I2", serr.Error())
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// debtRaise describes one debt increase.
type debtRaise struct {
	DebtSourceID string
	OriginKind   string
	Amount       money.Amount
	SourceID     string
	IncurredAt   time.Time
}

// raiseDebt creates or increases one obligation and records its movement.
//
// The obligation row carries the DECLARED balance and the movement rows carry
// the history; LG-I7a requires the two to agree PER SOURCE, not merely in
// aggregate, because an aggregate-only check lets errors cancel — two
// obligations recorded as 40 and 10 when the history says 30 and 20 still total
// 50, and LG-13 then computes the wrong compensation for both disputes with the
// ledger identity intact throughout.
func (t *txn) raiseDebt(ctx context.Context, r debtRaise) error {
	mv := billing.DebtMovement{
		WalletID:     t.wallet.WalletID,
		OrgPublicID:  t.wallet.OrgPublicID,
		DebtSourceID: r.DebtSourceID,
		Kind:         billing.DebtIncrease,
		Amount:       r.Amount,
		SourceID:     r.SourceID,
	}
	if err := mv.Validate(); err != nil {
		return err
	}
	// The DO UPDATE carries a WALLET predicate. `debt_source_id` is the primary
	// key, so without it a dispute id that already exists on ANOTHER subject's
	// wallet would have its obligation incremented there, while `t.dDebt` moved
	// this wallet's aggregate — a cross-wallet corruption that leaves both
	// wallets' identities looking plausible. The affected-row assertion is what
	// turns the mismatch into a refusal instead of a silent no-op.
	tag, err := t.tx.Exec(ctx, `
INSERT INTO debt_sources (debt_source_id, wallet_id, org_public_id, origin_kind, outstanding, incurred_at)
VALUES ($1, $2, $3, $4, $5::numeric, $6)
ON CONFLICT (debt_source_id) DO UPDATE
SET outstanding = debt_sources.outstanding + $5::numeric, updated_at = now()
WHERE debt_sources.wallet_id = $2`,
		r.DebtSourceID, t.wallet.WalletID, t.wallet.OrgPublicID, r.OriginKind,
		r.Amount.String(), r.IncurredAt)
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() != 1 {
		return billing.ErrConflict("debt_source_foreign_wallet",
			"obligation "+r.DebtSourceID+" already exists on a different wallet",
			"LG-6", billingcontract.AlertPage)
	}
	if _, err := t.tx.Exec(ctx, `
INSERT INTO debt_movements (wallet_id, org_public_id, debt_source_id, kind, amount, source_id)
VALUES ($1, $2, $3, 'increase', $4::numeric, $5)
ON CONFLICT (kind, source_id, debt_source_id) DO NOTHING`,
		t.wallet.WalletID, t.wallet.OrgPublicID, r.DebtSourceID,
		r.Amount.String(), r.SourceID); err != nil {
		return translateCommitError(err)
	}
	if t.dDebt, err = money.Add(t.dDebt, r.Amount); err != nil {
		return billing.ErrInternal("debt delta overflowed", err)
	}
	return nil
}

// assertObligationIncurredAt refuses a redelivered reversal that would move the
// obligation's position in LG-11a's repayment order.
//
// The order is (incurred_at ASC, debt_source_id ASC), so `incurred_at` decides
// which obligation the NEXT deposit repays first. Two deliveries of "the same"
// reversal that disagree on it are asserting different things about a customer's
// money, and LG-7 makes an unequal duplicate a conflict rather than a no-op.
func (t *txn) assertObligationIncurredAt(ctx context.Context, disputeID string, incurredAt time.Time) error {
	var stored time.Time
	err := t.tx.QueryRow(ctx,
		`SELECT incurred_at FROM debt_sources WHERE debt_source_id = $1 AND wallet_id = $2`,
		disputeID, t.wallet.WalletID).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		// The reversal fully revoked the deposit's own lots, so no obligation was
		// ever created and there is nothing to compare.
		return nil
	}
	if err != nil {
		return billing.ErrInternal("read obligation incurred_at", err)
	}
	if !stored.Equal(incurredAt) {
		return billing.ErrConflict("reversal_semantics_conflict",
			"dispute "+disputeID+" was already applied with incurred_at "+stored.String()+
				", now asserting "+incurredAt.String(),
			"LG-11a", billingcontract.AlertPage)
	}
	return nil
}
