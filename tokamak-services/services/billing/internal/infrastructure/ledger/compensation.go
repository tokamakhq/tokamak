package ledger

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// restitutionLifetime is LG-13d's knob: "how long should money we are handing
// back live?" when the repaying deposit's own term has already elapsed.
//
// It is deliberately a DIFFERENT constant from standardCreditLifetime (LG-14c's
// "how long should a substitute lot live?"), because the two answer different
// questions and sharing one value means a policy change to either silently moves
// both. LG-13d requires it to be POSITIVE: a zero or omitted lifetime yields a
// grant expiring at `now + 0` — money handed back ALREADY WORTHLESS — and the
// ledger identity would hold perfectly while the customer received credit they
// cannot spend. A guard of the shape `if lifetime <= 0 { lifetime = 0 }` looks
// like a default and sets nothing, which is how this reaches production.
const restitutionLifetime = 365 * 24 * time.Hour

// CompensateReversalCommand compensates a WON dispute.
type CompensateReversalCommand struct {
	SubjectID string
	DisputeID string
	Now       time.Time
}

// CompensateReversalResult reports the three quantities LG-13 moves.
type CompensateReversalResult struct {
	Duplicate bool
	// RestoredInPlace is the value put back on the reversed deposit's own lots.
	RestoredInPlace money.Amount
	// RedirectedToReplacement is the part that could not land in place because
	// the lot is no longer available (LG-14).
	RedirectedToReplacement money.Amount
	// DebtReduced is `Δ − Σρ`: the STILL-OUTSTANDING portion only.
	DebtReduced money.Amount
	// Restitutions is one grant per repayment record (LG-13 step 4).
	Restitutions []string
	Wallet       billing.Wallet
}

// CompensateReversal is LG-20 op 6 / LG-13.
//
// The five steps, in order, and why the order matters:
//
//  1. VALIDATE the provenance first (`A = ΣR + Δ` and `Σρ ≤ Δ`), and ABORT on
//     failure rather than clamping (LG-13b). Clamping — treating `Σρ > Δ` as
//     `Σρ = Δ` — hides the corruption and then hands the customer a restitution
//     LARGER than the debt that ever existed, producing a wrong balance that
//     satisfies LG-1 and is therefore invisible to every downstream check.
//  2. restore the EXACT per-lot revocation amounts, subject to LG-14.
//  3. reduce the debt by `Δ − Σρ` — the still-outstanding portion ONLY. Naively
//     "reversing the debt increase" would drive `outstanding_debt` negative,
//     violate LG-5, and make the money the customer actually paid vanish.
//  4. one restitution grant PER repayment record, never an aggregate: several
//     deposits with different lifetimes can have repaid one obligation, and a
//     single aggregate grant would have to invent one lifetime for all of them.
//  5. one `reversal_compensation` effect of `+A`.
func (s *Store) CompensateReversal(ctx context.Context, cmd CompensateReversalCommand) (CompensateReversalResult, error) {
	if err := billing.ValidateSubjectID(cmd.SubjectID); err != nil {
		return CompensateReversalResult{}, err
	}
	var out CompensateReversalResult
	wallet, err := s.withWallet(ctx, cmd.SubjectID, func(ctx context.Context, t *txn) error {
		var err error
		out, err = t.compensateReversal(ctx, cmd)
		return err
	})
	if err != nil {
		return CompensateReversalResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

// compensateReversal is the in-transaction half, shared with B4a's dispute
// settlement so a won dispute's compensation, its row stamp and its freeze
// release commit together. See [txn.applyReversal] for why the split exists.
func (t *txn) compensateReversal(ctx context.Context, cmd CompensateReversalCommand) (CompensateReversalResult, error) {
	var out CompensateReversalResult
	if cmd.DisputeID == "" {
		return out, billing.ErrInvalidRequest("a compensation must name its dispute")
	}
	err := func() error {
		// WHAT is being compensated, before any of it moves.
		//
		// The provenance check below proves the reversal's arithmetic is internally
		// consistent (LG-13b). It says nothing about whether this reversal is one a
		// compensation is OWED for, and that is a different question with a worse
		// failure mode: compensating an open or LOST dispute restores the lots,
		// cancels the debt and hands the customer credit for money the provider is
		// still holding, and compensating an EXTERNAL REFUND gives them the card
		// refund and the wallet credit for one payment.
		//
		// Both would satisfy LG-1 perfectly, which is exactly why the gate has to be
		// here rather than left to the callers.
		if err := t.assertCompensable(ctx, cmd.DisputeID); err != nil {
			return err
		}
		prov, err := t.loadReversalProvenance(ctx, cmd.DisputeID)
		if err != nil {
			return err
		}
		// Step 1. Delegated to the projection so the two cannot disagree about
		// what a consistent provenance is.
		if verr := prov.contract.Validate(); verr != nil {
			return billing.ErrConflict("reversal_provenance_inconsistent",
				"the reversal provenance for "+cmd.DisputeID+" is internally inconsistent: "+verr.Error(),
				"LG-13b", billingcontract.AlertPage)
		}

		effRes, eerr := t.appendEffect(ctx, effect{
			Type:    billingcontract.EffectReversalCompensation,
			Source:  cmd.DisputeID,
			Amount:  prov.total,
			Payload: map[string]any{"deposit_id": prov.depositID},
		})
		if eerr != nil {
			return eerr
		}
		if effRes.Duplicate {
			out.Duplicate = true
			// The freeze release is still asserted, and it is a no-op when the first
			// application already did it.
			//
			// It matters for the one caller that is not B4a's settlement: a direct
			// replay of this operation on a wallet that has been re-frozen by hand
			// would otherwise return "duplicate, nothing to do" while leaving a hold in
			// place that this dispute owns. B4a's own path syncs the freeze from the
			// dispute's state immediately afterwards, so there it is redundant — which
			// is the right kind of redundancy for money code.
			return t.releaseCompensatedFreeze(ctx, cmd.DisputeID)
		}

		// Step 2 — restore the exact revocation per lot, redirecting the lots
		// that are no longer available (LG-14a's explicit availability input).
		for _, alloc := range prov.perLot {
			lot, lerr := scanGrant(t.tx.QueryRow(ctx,
				`SELECT `+grantColumns+`
FROM credit_grants WHERE grant_id = $1 AND wallet_id = $2 FOR UPDATE`,
				alloc.GrantID, t.wallet.WalletID))
			// Only a MISSING lot counts as unavailable. Treating EVERY read error
			// that way would redirect a restoration to a fresh lot because of a
			// transient failure or a corrupt row — a money decision taken on the
			// strength of an error nobody ever saw.
			if lerr != nil && !errors.Is(lerr, pgx.ErrNoRows) {
				return billing.ErrInternal("read lot for compensation", lerr)
			}
			if lerr == nil && lot.Available(t.now) {
				if err := t.applyAllocation(ctx, "restoration", cmd.DisputeID, alloc); err != nil {
					return err
				}
				if out.RestoredInPlace, err = money.Add(out.RestoredInPlace, alloc.Amount); err != nil {
					return billing.ErrInternal("restored total overflowed", err)
				}
				continue
			}
			replacementExpiry, aerr := addLifetime(t.now, standardCreditLifetime)
			if aerr != nil {
				return aerr
			}
			if err := t.createReplacementLot(ctx, replacementLot{
				SourceKey:   "compensation:" + cmd.DisputeID + ":" + alloc.GrantID,
				Amount:      alloc.Amount,
				OriginalLot: alloc.GrantID,
				ExpiresAt:   replacementExpiry,
				Provenance: map[string]any{
					"reason":       "LG-14 replacement: the revoked lot is no longer available",
					"dispute_id":   cmd.DisputeID,
					"original_lot": alloc.GrantID,
				},
			}); err != nil {
				return err
			}
			if out.RedirectedToReplacement, err = money.Add(out.RedirectedToReplacement, alloc.Amount); err != nil {
				return billing.ErrInternal("redirected total overflowed", err)
			}
		}

		// Step 3 — reduce the debt by the still-outstanding portion only.
		stillOutstanding, err := money.Sub(prov.debtCreated, prov.repaidTotal)
		if err != nil {
			return billing.ErrInternal("outstanding debt arithmetic overflowed", err)
		}
		if stillOutstanding.IsPositive() {
			if err := t.compensateDebt(ctx, cmd.DisputeID, stillOutstanding); err != nil {
				return err
			}
			out.DebtReduced = stillOutstanding
		}

		// Step 4 — one restitution grant per repayment record.
		for _, rec := range prov.repayments {
			grantID, rerr := t.createRestitution(ctx, cmd, rec)
			if rerr != nil {
				return rerr
			}
			out.Restitutions = append(out.Restitutions, grantID)
		}

		// Step 5's other half: a won dispute releases the hold IT took, and nothing
		// else. See releaseCompensatedFreeze for why that is a hold rather than a
		// reason comparison, and why debt is no longer part of the condition.
		return t.releaseCompensatedFreeze(ctx, cmd.DisputeID)
	}()
	if err != nil {
		return CompensateReversalResult{}, err
	}
	return out, nil
}

// assertCompensable refuses to compensate a reversal that is not owed one.
//
// Two refusals, and each closes a way to hand a customer money the provider still
// has:
//
//   - an EXTERNAL REFUND is never compensated. Its source key is
//     `refund:<provider_refund_id>`, and a "won" verdict has no meaning for it:
//     the customer asked for the money, got it on their card, and restoring the
//     wallet credit would pay for one purchase twice. B4b's own refunds are the
//     same shape.
//   - a DISPUTE is compensated only in a state that says the provider gave the
//     money back (WON or PREVENTED). Compensating an open or LOST dispute credits
//     a customer whose funds are still with the cardholder's bank — or gone.
//
// A reversal with NO dispute row is permitted: B2 predates the row and its
// `ApplyReversal` is still the operation the ledger tests drive, and the
// provenance check plus the effect's own existence already bound what can be
// compensated there. What is closed is the case where a row EXISTS and says no.
func (t *txn) assertCompensable(ctx context.Context, disputeID string) error {
	if strings.HasPrefix(disputeID, billing.ExternalRefundSourcePrefix) {
		return billing.ErrConflict("refund_not_compensable",
			"reversal "+disputeID+" is an external refund; a refund is not compensated by a won "+
				"verdict, and restoring the credit would pay for one purchase twice",
			"LG-13", billingcontract.AlertPage)
	}
	var state string
	err := t.tx.QueryRow(ctx,
		`SELECT state FROM deposit_disputes WHERE dispute_id = $1 AND wallet_id = $2 FOR UPDATE`,
		disputeID, t.wallet.WalletID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return billing.ErrInternal("read the dispute a compensation names", err)
	}
	if !billing.DisputeState(state).CompensationDue() {
		return billing.ErrConflict("dispute_not_compensable",
			"dispute "+disputeID+" is in state "+state+
				"; a compensation is owed only when the provider has given the money back",
			"LG-13", billingcontract.AlertPage)
	}
	return nil
}

// releaseCompensatedFreeze releases the hold THIS dispute took, and nothing else.
//
// B4a replaces B2's reason-string comparison with it. The comparison was the
// strongest thing a single string could do and it still could not express a SET:
// with two disputes open, only one of them owns the reason, so the other's win
// cleared nothing and the owner's win cleared a freeze somebody else was still
// holding. The hold is keyed on the dispute id, so releasing it is unambiguous
// and the wallet thaws exactly when the last hold goes.
//
// The `outstanding_debt = 0` conjunct B2 had is deliberately GONE. Debt has its
// own gate (plan §4.7: debt > 0 refuses paid AND free with a 402) and its own
// remedy (a deposit repays it, LG-11), while the conjunct made every LOST dispute
// a permanent freeze — nothing would ever run again to lift it once the customer
// had paid. See billing.FreezeHoldKind for the full argument.
func (t *txn) releaseCompensatedFreeze(ctx context.Context, disputeID string) error {
	_, err := t.releaseFreezeHold(ctx, billing.ReleaseFreezeHoldCommand{
		SubjectID: t.wallet.OrgPublicID,
		Kind:      billing.FreezeHoldDispute,
		Key:       disputeID,
		Reason:    "dispute " + disputeID + " was compensated (LG-13)",
		Now:       t.now,
	})
	return err
}

// reversalProvenance is the stored history LG-13 reads.
type reversalProvenance struct {
	depositID   string
	total       money.Amount
	perLot      []billing.Allocation
	debtCreated money.Amount
	repaidTotal money.Amount
	repayments  []repaymentRecord
	contract    billingcontract.ReversalProvenance
}

// repaymentRecord is LG-11b's triple plus LG-13a's snapshotted terms.
type repaymentRecord struct {
	DepositID    string
	Amount       money.Amount
	ExpiresAt    *time.Time
	NeverExpires bool
}

// loadReversalProvenance rebuilds `{A, R per lot, Δ, ρ₁…ρₙ}` from the stored
// rows. LG-6 makes this provenance MUST-level rather than an optimisation,
// because LG-13 is uncomputable without it.
func (t *txn) loadReversalProvenance(ctx context.Context, disputeID string) (reversalProvenance, error) {
	var out reversalProvenance
	var totalRaw, depositID string
	// EVERY query below is bound to the LOCKED WALLET, not just to the dispute
	// id. Without that predicate a caller naming subject B with dispute A's id
	// reconstructs A's provenance and then restores A's value into B — and the
	// resulting transaction can still satisfy LG-1 on B (a compensation whose
	// debt was fully repaid is purely a positive effect plus a restitution
	// grant), so no invariant check anywhere would catch it. A dispute id is an
	// idempotency key; it is never an authorization.
	if err := t.tx.QueryRow(ctx, `
SELECT abs(amount)::text, coalesce(payload ->> 'deposit_id','')
FROM ledger_effects
WHERE effect_type = 'reversal' AND source_id = $1 AND wallet_id = $2`,
		disputeID, t.wallet.WalletID).Scan(&totalRaw, &depositID); err != nil {
		return out, billing.ErrConflict("unknown_reversal",
			"no reversal effect exists for dispute "+disputeID+" on this wallet",
			"LG-13", billingcontract.AlertWarn)
	}
	total, perr := money.Parse(totalRaw)
	if perr != nil {
		return out, billing.ErrInvariant("LG-I2", "reversal amount does not parse: "+totalRaw)
	}
	out.total, out.depositID = total, depositID

	rows, err := t.tx.Query(ctx, `
SELECT grant_id, ordinal, amount::text
FROM grant_allocations
WHERE kind = 'revocation' AND source_id = $1 AND wallet_id = $2
ORDER BY ordinal`, disputeID, t.wallet.WalletID)
	if err != nil {
		return out, billing.ErrInternal("load revocation allocations", err)
	}
	revoked := map[string]billingcontract.Amount{}
	for rows.Next() {
		var a billing.Allocation
		var amt string
		if err := rows.Scan(&a.GrantID, &a.Ordinal, &amt); err != nil {
			rows.Close()
			return out, billing.ErrInternal("scan revocation allocation", err)
		}
		v, perr := money.Parse(amt)
		if perr != nil {
			rows.Close()
			return out, billing.ErrInvariant("LG-I2", "revocation amount does not parse: "+amt)
		}
		a.Amount = v
		out.perLot = append(out.perLot, a)
		revoked[a.GrantID] = v.Protocol()
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, billing.ErrInternal("iterate revocation allocations", err)
	}

	mrows, err := t.tx.Query(ctx, `
SELECT kind, amount::text, coalesce(deposit_id,''),
       deposit_terms_expires_at, deposit_terms_never_expires
FROM debt_movements
WHERE debt_source_id = $1 AND wallet_id = $2 AND kind IN ('increase','repayment')
ORDER BY movement_id`, disputeID, t.wallet.WalletID)
	if err != nil {
		return out, billing.ErrInternal("load debt movements", err)
	}
	defer mrows.Close()
	for mrows.Next() {
		var kind, amt, deposit string
		var expiresAt *time.Time
		var neverExpires bool
		if err := mrows.Scan(&kind, &amt, &deposit, &expiresAt, &neverExpires); err != nil {
			return out, billing.ErrInternal("scan debt movement", err)
		}
		v, perr := money.Parse(amt)
		if perr != nil {
			return out, billing.ErrInvariant("LG-I2", "debt movement amount does not parse: "+amt)
		}
		switch billing.DebtMovementKind(kind) {
		case billing.DebtIncrease:
			if out.debtCreated, err = money.Add(out.debtCreated, v); err != nil {
				return out, billing.ErrInternal("debt increase total overflowed", err)
			}
		case billing.DebtRepayment:
			out.repayments = append(out.repayments, repaymentRecord{
				DepositID: deposit, Amount: v, ExpiresAt: expiresAt, NeverExpires: neverExpires,
			})
			if out.repaidTotal, err = money.Add(out.repaidTotal, v); err != nil {
				return out, billing.ErrInternal("repayment total overflowed", err)
			}
		case billing.DebtCompensation, billing.DebtMergeOut, billing.DebtMergeIn:
			// not part of this projection
		}
	}
	if err := mrows.Err(); err != nil {
		return out, billing.ErrInternal("iterate debt movements", err)
	}

	repaid := make([]billingcontract.DebtRepaymentRecord, 0, len(out.repayments))
	for _, r := range out.repayments {
		rec := billingcontract.DebtRepaymentRecord{DepositID: r.DepositID, Amount: r.Amount.Protocol()}
		if r.ExpiresAt != nil {
			rec.ExpiresAtUnix = r.ExpiresAt.Unix()
		}
		repaid = append(repaid, rec)
	}
	out.contract = billingcontract.ReversalProvenance{
		DisputeID:   disputeID,
		DepositID:   depositID,
		Amount:      total.Protocol(),
		Revoked:     revoked,
		DebtCreated: out.debtCreated.Protocol(),
		Repayments:  repaid,
	}
	return out, nil
}

// compensateDebt records the compensation movement and lowers the obligation.
//
// LG-I7: a compensation REDUCES debt, so it sits on the same side as a
// repayment. The obligation is bounded by its own outstanding amount, which is
// what keeps the debt account from going negative (LG-5).
func (t *txn) compensateDebt(ctx context.Context, disputeID string, amount money.Amount) error {
	mv := billing.DebtMovement{
		WalletID:     t.wallet.WalletID,
		OrgPublicID:  t.wallet.OrgPublicID,
		DebtSourceID: disputeID,
		Kind:         billing.DebtCompensation,
		Amount:       amount,
		SourceID:     disputeID,
	}
	if err := mv.Validate(); err != nil {
		return err
	}
	if _, err := t.tx.Exec(ctx, `
INSERT INTO debt_movements (wallet_id, org_public_id, debt_source_id, kind, amount, source_id)
VALUES ($1,$2,$3,'compensation',$4::numeric,$5)
ON CONFLICT (kind, source_id, debt_source_id) DO NOTHING`,
		t.wallet.WalletID, t.wallet.OrgPublicID, disputeID, amount.String(), disputeID); err != nil {
		return translateCommitError(err)
	}
	// Guarded, not assumed. The projection proves `Σ repayments <= debt created`
	// from the HISTORY; it says nothing about what the obligation's declared
	// balance is RIGHT NOW, and nothing about which wallet owns it. Without the
	// wallet predicate this could lower another subject's obligation; without the
	// `outstanding >= amount` predicate it could drive one negative, which LG-5
	// forbids outright. The affected-row assertion is what turns a
	// silently-skipped update into a refusal.
	tag, err := t.tx.Exec(ctx, `
UPDATE debt_sources SET outstanding = outstanding - $3::numeric, updated_at = now()
WHERE debt_source_id = $1 AND wallet_id = $2 AND outstanding >= $3::numeric`,
		disputeID, t.wallet.WalletID, amount.String())
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() != 1 {
		return billing.ErrInvariant("LG-5",
			"obligation "+disputeID+" cannot absorb a compensation of "+amount.String()+
				" on this wallet without going negative")
	}
	if t.dDebt, err = money.Sub(t.dDebt, amount); err != nil {
		return billing.ErrInternal("debt delta underflowed", err)
	}
	return nil
}

// createRestitution is LG-13 step 4 with LG-13a/LG-13c/LG-13d's terms rules.
func (t *txn) createRestitution(ctx context.Context, cmd CompensateReversalCommand, rec repaymentRecord) (string, error) {
	// LG-13a: the term comes from the REPAYING DEPOSIT's snapshot, not from the
	// lot that deposit created — by the time a dispute is won that lot may have
	// been spent, refunded, expired or revoked away.
	//
	// `now` is the TRANSACTION's clock, not the command's. A caller-supplied
	// instant decides whether money handed back is spendable, and a zero or
	// stale one produces a grant that is already expired while LG-1 holds
	// perfectly — the customer simply receives credit they cannot use.
	now := t.now
	var expires *time.Time
	extended := false
	switch {
	case rec.NeverExpires:
		// A never-expiring term is preserved as never-expiring.
	case rec.ExpiresAt == nil:
		// No snapshot AT ALL, which is different from a snapshotted NULL —
		// repayDebt records a never-expiring term by setting the flag above, so
		// reaching here means the repayment row is missing data LG-13a requires.
		// LG-13b's principle applies: abort rather than invent. Inventing a
		// one-year term would hand back money that silently expires, and
		// inventing a perpetual one would convert expiring credit into permanent
		// credit — there is no safe guess, so there is no guess.
		return "", billing.ErrInvariant("LG-13a",
			"repayment record for deposit "+rec.DepositID+" carries no terms snapshot; "+
				"a restitution term cannot be derived")
	case rec.ExpiresAt.After(now):
		// A future term is preserved EXACTLY.
		at := *rec.ExpiresAt
		expires = &at
	default:
		// An already-elapsed term is replaced, and the grant records that the
		// term was extended. Handing back money that is already expired is not
		// restitution.
		at, aerr := addLifetime(now, restitutionLifetime)
		if aerr != nil {
			return "", aerr
		}
		expires, extended = &at, true
	}

	// RETURNING, not ON CONFLICT DO NOTHING. A conflict here means the lot was
	// NOT created while the code below still accounts for its amount — the
	// wallet's grant total moves without a lot behind it, which LG-20a forbids
	// and which the in-transaction identity check cannot see (the effect and the
	// total move together, so LG-1 still holds). A conflict is an invariant
	// failure, not a no-op.
	grantID := uuid.NewString()
	var inserted string
	ierr := t.tx.QueryRow(ctx, `
INSERT INTO credit_grants
  (grant_id, wallet_id, org_public_id, kind, source_key, original, remaining,
   spend_priority, expires_at, refundable_until, provenance, expiry_extended)
VALUES ($1, $2, $3, 'debt_repayment_restoration', $4, $5::numeric, $5::numeric,
        $6, $7, NULL, $8, $9)
RETURNING grant_id`,
		grantID, t.wallet.WalletID, t.wallet.OrgPublicID,
		"restitution:"+cmd.DisputeID+":"+rec.DepositID,
		rec.Amount.String(),
		billing.DefaultSpendPriority(billing.GrantDebtRepaymentRestoration),
		expires,
		// LG-13c: the provenance TRIPLE is mandatory. A grant carrying only the
		// deposit cannot be reconciled against either the dispute or the
		// obligation — which is exactly the join a finance query needs — and one
		// carrying only the dispute cannot say whose money it is.
		mustJSON(map[string]any{
			"dispute_id":     cmd.DisputeID,
			"obligation_id":  cmd.DisputeID,
			"deposit_id":     rec.DepositID,
			"non_refundable": true,
		}), extended).Scan(&inserted)
	if ierr != nil {
		return "", translateCommitError(ierr)
	}
	var aerr error
	if t.dGrantRem, aerr = money.Add(t.dGrantRem, rec.Amount); aerr != nil {
		return "", billing.ErrInternal("restitution delta overflowed", aerr)
	}
	return inserted, nil
}

// addLifetime is LG-13d's overflow-checked term arithmetic.
//
// `time.Time.Add` returns no error, so an unchecked addition on a corrupt or
// extreme instant can produce a term in the PAST — which reads as "expired in
// 1969" and hands back credit that is already worthless, with the ledger
// identity intact throughout. The check is one comparison and it is the whole
// point of the rule.
func addLifetime(now time.Time, lifetime time.Duration) (time.Time, error) {
	if lifetime <= 0 {
		return time.Time{}, billing.ErrInvariant("LG-13d",
			"a restitution or replacement lifetime must be positive")
	}
	at := now.Add(lifetime)
	if !at.After(now) {
		return time.Time{}, billing.ErrInvariant("LG-13d",
			"the term addition overflowed: "+now.String()+" + "+lifetime.String())
	}
	return at, nil
}

// replacementLot is LG-14b's FULL specification. A bare amount keyed by lot id
// cannot say what kind of lot it is, when it expires, or whether it is
// refundable — and a lot missing any of those is one no reconciliation can trace
// and no expiry job can process correctly.
type replacementLot struct {
	SourceKey   string
	Amount      money.Amount
	OriginalLot string
	ExpiresAt   time.Time
	Provenance  map[string]any
}

func (t *txn) createReplacementLot(ctx context.Context, r replacementLot) error {
	// RETURNING rather than ON CONFLICT DO NOTHING, for the same reason as
	// createRestitution: a conflict that created no lot while the amount is
	// still accounted for leaves the wallet's grant total ahead of its lots, and
	// the in-transaction identity check cannot see it.
	var inserted string
	err := t.tx.QueryRow(ctx, `
INSERT INTO credit_grants
  (grant_id, wallet_id, org_public_id, kind, source_key, original, remaining,
   spend_priority, expires_at, refundable_until, provenance, original_lot_id)
VALUES ($1, $2, $3, 'correction_credit', $4, $5::numeric, $5::numeric, $6, $7, NULL, $8, $9)
RETURNING grant_id`,
		uuid.NewString(), t.wallet.WalletID, t.wallet.OrgPublicID, r.SourceKey,
		r.Amount.String(), billing.DefaultSpendPriority(billing.GrantCorrectionCredit),
		r.ExpiresAt, mustJSON(r.Provenance), r.OriginalLot).Scan(&inserted)
	if err != nil {
		return translateCommitError(err)
	}
	if t.dGrantRem, err = money.Add(t.dGrantRem, r.Amount); err != nil {
		return billing.ErrInternal("replacement lot delta overflowed", err)
	}
	return nil
}
