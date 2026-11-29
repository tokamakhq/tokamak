package ledger

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// CreditDepositCommand credits one deposit's principal.
//
// The Stripe side of a deposit — the checkout session, the inbox claim, the
// `deposits` aggregate and its `debt_repaid_amount` column — is B3. What lives
// here is the LEDGER half, because it is the only path by which debt is ever
// repaid (LG-11) and therefore the only way B2 can test the debt account at all.
type CreditDepositCommand struct {
	SubjectID string
	// DepositID is the idempotency key: both effects are keyed on it (LG-9).
	DepositID string
	Principal money.Amount
	// ExpiresAt and RefundableUntil are the lot's terms. RefundableUntil is the
	// 24h unused-refund window of LG-22 R1.
	ExpiresAt       *time.Time
	RefundableUntil *time.Time
	Now             time.Time
}

// CreditDepositResult reports the LG-11 split.
type CreditDepositResult struct {
	// DebtRepaid is `r = min(P, D)`. It is the trigger for LG-23's
	// refund-after-debt rule and is snapshotted so a later won dispute cannot
	// make the deposit refundable again.
	DebtRepaid money.Amount
	Spendable  money.Amount
	GrantID    string
	Duplicate  bool
	Wallet     billing.Wallet
}

// CreditDeposit applies LG-9 and LG-11.
//
// A deposit produces TWO effects when it repays debt — `debt_repayment` for the
// repaid portion and `deposit_credit` for the spendable remainder — so the
// provenance survives in the LEDGER itself and not only in a side table. Either
// may be zero and is then omitted.
//
// Debt is always repaid FIRST, across obligations in LG-11a's total order
// (incurred_at, debt_source_id) — oldest first, because the oldest is closest to
// a write-off deadline and is the one a dispute timeline is measured from. The
// repayment is recorded PER OBLIGATION (LG-11b), never as one aggregate: LG-13
// must later know how much of a specific obligation was repaid and by which
// deposit, and an aggregate cannot answer either question.
func (s *Store) CreditDeposit(ctx context.Context, cmd CreditDepositCommand) (CreditDepositResult, error) {
	if err := cmd.validate(); err != nil {
		return CreditDepositResult{}, err
	}
	var out CreditDepositResult
	wallet, err := s.withWallet(ctx, cmd.SubjectID, func(ctx context.Context, t *txn) error {
		var err error
		out, err = t.applyDepositCredit(ctx, cmd)
		return err
	})
	if err != nil {
		return CreditDepositResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

// validate is shared by CreditDeposit and by B3's SettleDeposit, which derives
// its command from the deposit row rather than from a caller.
func (cmd CreditDepositCommand) validate() error {
	if err := billing.ValidateSubjectID(cmd.SubjectID); err != nil {
		return err
	}
	if cmd.DepositID == "" {
		return billing.ErrInvalidRequest("a deposit needs a deposit_id: it is the idempotency key of both its effects (LG-9)")
	}
	if !cmd.Principal.IsPositive() {
		return billing.ErrInvalidRequest("a deposit principal must be positive")
	}
	return nil
}

// applyDepositCredit is THE deposit-crediting path — the LG-9/LG-11 split, the
// two effects and the grant lot — and it is the only one.
//
// It is a method on txn rather than the body of [Store.CreditDeposit] so B3's
// settlement command can run it INSIDE its own transaction, alongside the
// `deposits` row stamp, without a second implementation of the split. Plan §5
// B3 is explicit that deposits credit through the existing `deposit_credit`
// effect path; two crediting paths that "should" agree is how a wallet ends up
// with two answers for one deposit.
func (t *txn) applyDepositCredit(ctx context.Context, cmd CreditDepositCommand) (CreditDepositResult, error) {
	var out CreditDepositResult
	err := func() error {
		// Idempotency is decided on the DEPOSIT AS A WHOLE, before the split is
		// recomputed. Per-effect idempotency is not enough, and the hole it left
		// was a free-money bug rather than a tidiness issue:
		//
		// take principal P into a wallet owing exactly D = P. The first delivery
		// splits to (repaid P, spendable 0), writes only the `debt_repayment`
		// effect (LG-9 omits a zero leg) and clears the debt. The identical retry
		// then re-reads the debt as ZERO, splits to (repaid 0, spendable P), and
		// finds no `deposit_credit` effect for the deposit — because the first
		// delivery never wrote one. So it inserts one, mints a grant lot for P,
		// and the customer gets P for free. LG-1 holds throughout, so no
		// invariant check anywhere would ever notice.
		//
		// Checking the deposit first closes it: any effect keyed on the deposit
		// means the deposit was already applied, whatever the split happened to
		// be, and the stored legs are the answer.
		applied, err := t.loadDepositLegs(ctx, cmd.DepositID)
		if err != nil {
			return err
		}
		if applied.seen {
			out.Duplicate = true
			out.DebtRepaid, out.Spendable = applied.repaid, applied.spendable
			out.GrantID = applied.grantID
			return nil
		}

		sources, err := t.loadDebtSources(ctx)
		if err != nil {
			return err
		}
		split, err := billing.SplitDeposit(cmd.Principal, sources)
		if err != nil {
			return err
		}
		out.DebtRepaid, out.Spendable = split.DebtRepaid, split.Spendable

		if split.DebtRepaid.IsPositive() {
			if _, eerr := t.appendEffect(ctx, effect{
				Type:    billingcontract.EffectDebtRepayment,
				Source:  cmd.DepositID,
				Amount:  split.DebtRepaid,
				Payload: map[string]any{"obligations": len(split.PerSource)},
			}); eerr != nil {
				return eerr
			}
			for _, alloc := range split.PerSource {
				if err := t.repayDebt(ctx, alloc, cmd); err != nil {
					return err
				}
			}
		}

		if split.Spendable.IsPositive() {
			if _, eerr := t.appendEffect(ctx, effect{
				Type:   billingcontract.EffectDepositCredit,
				Source: cmd.DepositID,
				Amount: split.Spendable,
			}); eerr != nil {
				return eerr
			}
			grantID := uuid.NewString()
			var inserted string
			ierr := t.tx.QueryRow(ctx, `
INSERT INTO credit_grants
  (grant_id, wallet_id, org_public_id, kind, source_key, original, remaining,
   spend_priority, expires_at, refundable_until, provenance)
VALUES ($1, $2, $3, 'purchased', $4, $5::numeric, $5::numeric, $6, $7, $8, $9)
RETURNING grant_id`,
				grantID, t.wallet.WalletID, t.wallet.OrgPublicID, cmd.DepositID,
				split.Spendable.String(),
				billing.DefaultSpendPriority(billing.GrantPurchased),
				cmd.ExpiresAt, cmd.RefundableUntil,
				mustJSON(map[string]any{
					// `origin` is what makes LG-12's "only the reversed deposit's
					// own lots" checkable. A reversal matches on it, so a lot that
					// merely MENTIONS a deposit — a restitution grant naming the
					// deposit whose money it hands back, for instance — can never
					// be mistaken for a lot the deposit created.
					"origin":     "deposit",
					"deposit_id": cmd.DepositID,
					// LG-23: the refund-after-debt trigger, snapshotted at
					// LG-11 time and NEVER recomputed. If a later won dispute
					// reverses the debt, the deposit stays ineligible — the
					// restitution path is LG-13's restoration grant, not a
					// refund. The authoritative column is
					// deposits.debt_repaid_amount in B3; this is the copy the
					// eligibility check can read today.
					"debt_repaid_amount": split.DebtRepaid.String(),
				})).Scan(&inserted)
			if ierr != nil {
				return translateCommitError(ierr)
			}
			out.GrantID = inserted
			if t.dGrantRem, err = money.Add(t.dGrantRem, split.Spendable); err != nil {
				return billing.ErrInternal("grant remaining delta overflowed", err)
			}
		}

		// purchased_principal is what the customer PAID IN, so the whole
		// principal counts — including the portion that discharged an
		// obligation. Counting only the spendable remainder would understate
		// lifetime purchases by exactly the amount a customer had to pay to get
		// out of debt.
		if t.dPurchased, err = money.Add(t.dPurchased, cmd.Principal); err != nil {
			return billing.ErrInternal("purchased principal delta overflowed", err)
		}
		return nil
	}()
	if err != nil {
		return CreditDepositResult{}, err
	}
	return out, nil
}

// depositLegs is what a deposit has already written, if anything.
type depositLegs struct {
	seen      bool
	repaid    money.Amount
	spendable money.Amount
	grantID   string
}

// loadDepositLegs reads the deposit's stored effects and lot.
//
// It answers "has this deposit been applied?" from the LEDGER rather than from
// the current debt, which is the whole point: the debt has moved on since, so
// re-deriving the split from it produces a DIFFERENT answer for the same
// deposit. Either leg being present is conclusive, because LG-9 writes both in
// one transaction and omits only a genuinely zero one.
func (t *txn) loadDepositLegs(ctx context.Context, depositID string) (depositLegs, error) {
	var out depositLegs
	rows, err := t.tx.Query(ctx, `
SELECT effect_type, amount::text
FROM ledger_effects
WHERE wallet_id = $1 AND source_id = $2
  AND effect_type IN ('debt_repayment', 'deposit_credit')`,
		t.wallet.WalletID, depositID)
	if err != nil {
		return out, billing.ErrInternal("read deposit legs", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, amt string
		if err := rows.Scan(&kind, &amt); err != nil {
			return out, billing.ErrInternal("scan deposit leg", err)
		}
		v, perr := money.Parse(amt)
		if perr != nil {
			return out, billing.ErrInvariant("LG-I2", "deposit leg amount "+amt+" does not parse")
		}
		out.seen = true
		switch billingcontract.EffectType(kind) {
		case billingcontract.EffectDebtRepayment:
			out.repaid = v
		case billingcontract.EffectDepositCredit:
			out.spendable = v
		default:
			// other effect types do not belong to a deposit's legs
		}
	}
	if err := rows.Err(); err != nil {
		return out, billing.ErrInternal("iterate deposit legs", err)
	}
	if !out.seen {
		return out, nil
	}
	// The lot is looked up too, so a replay answers with the same grant id the
	// first application returned rather than an empty one.
	if err := t.tx.QueryRow(ctx,
		`SELECT grant_id::text FROM credit_grants WHERE wallet_id = $1 AND source_key = $2`,
		t.wallet.WalletID, depositID).Scan(&out.grantID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, billing.ErrInternal("read deposit lot", err)
	}
	return out, nil
}

// loadDebtSources reads the wallet's outstanding obligations, locked, in
// LG-11a's order.
func (t *txn) loadDebtSources(ctx context.Context) ([]billing.DebtSource, error) {
	rows, err := t.tx.Query(ctx, `
SELECT debt_source_id, outstanding::text, incurred_at, origin_kind
FROM debt_sources
WHERE wallet_id = $1 AND outstanding > 0
ORDER BY incurred_at ASC, debt_source_id ASC
FOR UPDATE`, t.wallet.WalletID)
	if err != nil {
		return nil, billing.ErrInternal("load debt sources", err)
	}
	defer rows.Close()
	var out []billing.DebtSource
	for rows.Next() {
		var d billing.DebtSource
		var amt string
		if err := rows.Scan(&d.DebtSourceID, &amt, &d.IncurredAt, &d.OriginKind); err != nil {
			return nil, billing.ErrInternal("scan debt source", err)
		}
		v, perr := money.Parse(amt)
		if perr != nil {
			return nil, billing.ErrInvariant("LG-I2", "debt source "+d.DebtSourceID+" does not parse: "+amt)
		}
		d.Outstanding = v
		d.WalletID = t.wallet.WalletID
		d.OrgPublicID = t.wallet.OrgPublicID
		out = append(out, d)
	}
	return out, rows.Err()
}

// repayDebt applies one obligation's share of a deposit.
func (t *txn) repayDebt(ctx context.Context, alloc billing.RepaymentAllocation, cmd CreditDepositCommand) error {
	mv := billing.DebtMovement{
		WalletID:     t.wallet.WalletID,
		OrgPublicID:  t.wallet.OrgPublicID,
		DebtSourceID: alloc.DebtSourceID,
		Kind:         billing.DebtRepayment,
		Amount:       alloc.Amount,
		SourceID:     cmd.DepositID,
		DepositID:    cmd.DepositID,
	}
	if err := mv.Validate(); err != nil {
		return err
	}
	if _, err := t.tx.Exec(ctx, `
INSERT INTO debt_movements
  (wallet_id, org_public_id, debt_source_id, kind, amount, source_id, deposit_id,
   deposit_terms_expires_at, deposit_terms_never_expires)
VALUES ($1,$2,$3,'repayment',$4::numeric,$5,$5,$6,$7)
ON CONFLICT (kind, source_id, debt_source_id) DO NOTHING`,
		t.wallet.WalletID, t.wallet.OrgPublicID, alloc.DebtSourceID,
		alloc.Amount.String(), cmd.DepositID,
		cmd.ExpiresAt, cmd.ExpiresAt == nil); err != nil {
		return translateCommitError(err)
	}
	// Bounded and wallet-scoped, even though the plan was built from locked,
	// currently-positive balances on THIS wallet. The plan being correct is not
	// the same as the write being safe: an unqualified subtraction on a
	// primary-key match would repay another subject's obligation, and an
	// unbounded one would drive this obligation negative, which LG-5 forbids.
	// Both guards are one predicate each.
	tag, err := t.tx.Exec(ctx, `
UPDATE debt_sources SET outstanding = outstanding - $3::numeric, updated_at = now()
WHERE debt_source_id = $1 AND wallet_id = $2 AND outstanding >= $3::numeric`,
		alloc.DebtSourceID, t.wallet.WalletID, alloc.Amount.String())
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() != 1 {
		return billing.ErrInvariant("LG-5",
			"obligation "+alloc.DebtSourceID+" cannot absorb a repayment of "+
				alloc.Amount.String()+" on this wallet without going negative")
	}
	if t.dDebt, err = money.Sub(t.dDebt, alloc.Amount); err != nil {
		return billing.ErrInternal("debt delta underflowed", err)
	}
	return nil
}
