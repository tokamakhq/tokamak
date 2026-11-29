package ledger

// Dispute and external-refund settlement (B4a).
//
// This file is the only writer of `deposit_disputes` and of the deposit's two
// reversal aggregates, and it does its money through B2's existing typed
// operations — [txn.applyReversal] and [txn.compensateReversal] — rather than
// through anything new. Plan §5 B4a is explicit about that: the reversal effects
// and the won-dispute compensation already exist, and a second debiting path
// that "should" agree with the first is how a wallet ends up with two answers for
// one chargeback.
//
// Everything happens inside ONE `withWallet` transaction per settlement, in a
// fixed lock order — wallet, then deposit, then dispute — so two events for the
// same chargeback cannot interleave their read-decide-write.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// disputeColumns is the projection every dispute read uses, in one place so a new
// column cannot be added to one scan and forgotten in another.
const disputeColumns = `dispute_id, deposit_id::text, wallet_id::text, org_public_id,
	stripe_charge_id, coalesce(stripe_payment_intent_id,''), livemode,
	provider_status, coalesce(reason,''), amount_minor, currency, amount::text,
	state, state_at, closed_at, opened_at, evidence_due_at,
	debit_settled_at, coalesce(debit_wallet_version, 0), debited_amount::text, platform_loss_amount::text,
	compensated_at, compensated_amount::text,
	created_at, updated_at, provider`

func scanDispute(row pgx.Row) (billing.Dispute, error) {
	var (
		d                                billing.Dispute
		state, provider                  string
		amount, debited, loss, compensat string
	)
	if err := row.Scan(
		&d.DisputeID, &d.DepositID, &d.WalletID, &d.SubjectID,
		&d.ChargeID, &d.IntentID, &d.Livemode,
		&d.ProviderStatus, &d.Reason, &d.AmountMinor, &d.Currency, &amount,
		&state, &d.StateAt, &d.ClosedAt, &d.OpenedAt, &d.EvidenceDue,
		&d.DebitSettledAt, &d.DebitWalletVersion, &debited, &loss,
		&d.CompensatedAt, &compensat,
		&d.CreatedAt, &d.UpdatedAt, &provider,
	); err != nil {
		return billing.Dispute{}, err
	}
	if err := stampDisputeProvider(&d, provider); err != nil {
		return billing.Dispute{}, err
	}
	d.State = billing.DisputeState(state)
	if !d.State.Valid() {
		// A state this binary does not know is a schema newer than the code. There
		// is no safe reading of it: treating it as open holds a freeze forever,
		// treating it as closed releases one that should hold.
		return billing.Dispute{}, billing.ErrInternal(
			"dispute "+d.DisputeID+" carries unknown state "+state, nil)
	}
	for _, f := range []struct {
		dst *money.Amount
		src string
		col string
	}{
		{&d.Amount, amount, "amount"},
		{&d.DebitedAmount, debited, "debited_amount"},
		{&d.PlatformLossAmount, loss, "platform_loss_amount"},
		{&d.CompensatedAmount, compensat, "compensated_amount"},
	} {
		v, err := money.Parse(f.src)
		if err != nil {
			return billing.Dispute{}, billing.ErrInternal(
				"dispute "+d.DisputeID+"."+f.col+" = "+f.src+" is not an exact decimal", err)
		}
		*f.dst = v
	}
	return d, nil
}

// ReadDispute returns one dispute, or CodeDisputeNotFound.
func (s *Store) ReadDispute(ctx context.Context, disputeID string) (billing.Dispute, error) {
	if strings.TrimSpace(disputeID) == "" {
		return billing.Dispute{}, billing.ErrInvalidRequest("a dispute id is required")
	}
	d, err := scanDispute(s.pool.QueryRow(ctx,
		`SELECT `+disputeColumns+` FROM deposit_disputes WHERE dispute_id = $1`, disputeID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.Dispute{}, billing.ErrDisputeNotFound(disputeID)
	}
	if err != nil {
		if pe := billing.AsProtocolError(err); pe != nil && pe.Code == billing.CodeInternal {
			return billing.Dispute{}, err
		}
		return billing.Dispute{}, billing.ErrInternal("read dispute", err)
	}
	return d, nil
}

// ReadDepositByCharge resolves a deposit through our OWN unique charge column.
//
// This is the attribution a dispute event should almost always use:
// `deposits.stripe_charge_id` holds an id STRIPE created and WE bound at
// settlement, and it is UNIQUE, so an object that resolves through it is
// definitionally the payment we credited. Metadata resolution has none of that
// (see [deposits.Service.metadataAttributionAllowed]).
func (s *Store) ReadDepositByCharge(ctx context.Context, provider billing.ProviderName, chargeID string) (billing.Deposit, error) {
	if !provider.Valid() {
		return billing.Deposit{}, billing.ErrInvalidRequest("a provider is required to look a charge up (MP-2)")
	}
	if strings.TrimSpace(chargeID) == "" {
		return billing.Deposit{}, billing.ErrInvalidRequest("a charge id is required")
	}
	d, err := scanDeposit(s.pool.QueryRow(ctx,
		`SELECT `+depositColumns+` FROM deposits WHERE provider = $1 AND stripe_charge_id = $2`,
		string(provider), chargeID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.Deposit{}, billing.ErrDepositNotFound("for charge " + chargeID)
	}
	if err != nil {
		return billing.Deposit{}, billing.ErrInternal("read deposit by charge", err)
	}
	return d, nil
}

// stampDisputeProvider reads the row's provider and splits the bare id out of
// the QUALIFIED primary key (MP-3): Stripe's key IS the bare id, every other
// provider's is `<provider>:<id>`.
func stampDisputeProvider(d *billing.Dispute, provider string) error {
	pname, ok := billing.ParseProviderName(provider)
	if !ok {
		return billing.ErrInternal("dispute "+d.DisputeID+" carries unknown provider "+provider, nil)
	}
	d.Provider = pname
	d.ProviderDisputeID = d.DisputeID
	if pname != billing.ProviderStripe {
		d.ProviderDisputeID = strings.TrimPrefix(d.DisputeID, string(pname)+":")
	}
	return nil
}

func (s *Store) SettleDispute(ctx context.Context, cmd billing.SettleDisputeCommand) (billing.SettleDisputeResult, error) {
	if cmd.Facts.DisputeID == "" {
		return billing.SettleDisputeResult{}, billing.ErrInvalidRequest("a dispute settlement must name its dispute")
	}
	if cmd.Facts.Provider == "" {
		// Facts built before the provider field existed are Stripe's; a caller
		// that names one names it explicitly.
		cmd.Facts.Provider = billing.ProviderStripe
	}
	if !cmd.Facts.Provider.Valid() {
		return billing.SettleDisputeResult{}, billing.ErrInvalidRequest(
			"a dispute settlement names unknown provider " + string(cmd.Facts.Provider))
	}
	if !cmd.Facts.State.Valid() {
		// The bridge returns an empty state for a provider status this binary does
		// not know, and there is no safe guess: an inquiry state would skip a debit
		// for money that left, and a live-dispute state would debit an inquiry.
		return billing.SettleDisputeResult{}, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: 409,
			Message: "the provider reports dispute " + cmd.Facts.DisputeID + " with status " +
				cmd.Facts.Status + ", which this binary does not know how to interpret",
			Rule: "B4a-status", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	if strings.TrimSpace(cmd.DepositID) == "" {
		return billing.SettleDisputeResult{}, billing.ErrInvalidRequest(
			"a dispute settlement must name the deposit it was attributed to")
	}
	head, err := s.ReadDeposit(ctx, cmd.DepositID)
	if err != nil {
		return billing.SettleDisputeResult{}, err
	}

	var out billing.SettleDisputeResult
	wallet, err := s.withWallet(ctx, head.SubjectID, func(ctx context.Context, t *txn) error {
		// The freeze state BEFORE anything in this settlement runs, so the two
		// transition flags can describe the settlement as a whole.
		//
		// They cannot be taken from the final freeze step alone, which is what the
		// first version did: a dispute's debit takes the hold from INSIDE the reversal
		// and its compensation releases it from inside LG-13, so the step at the end
		// finds the work already done and reports "nothing changed" for the settlement
		// that froze the wallet. A log line saying `froze_wallet=false` beside a
		// wallet that just froze is worse than no flag at all.
		frozenBefore := t.wallet.Frozen()
		dep, derr := t.lockDeposit(ctx, cmd.DepositID)
		if derr != nil {
			return derr
		}
		// PROVENANCE, under the lock. The caller compared these ids too, against a
		// view read BEFORE the lock, which is one race wide — and the store's copy
		// is the authoritative one for exactly the reason SettleDeposit gives.
		//
		// It is PRESENT-AND-DISAGREEING, so a deposit with no charge bound yet — one
		// disputed before we finished crediting it — passes. That is not a hole,
		// because every attribution path has already corroborated the charge: it
		// resolved BY our unique charge column, or by our unique intent column (and
		// the provider guarantees the dispute's charge belongs to that intent), or by
		// metadata whose gate re-read our own session and required its charge to be
		// this one. The currency and the band are checked below with no tolerance.
		if perr := dep.ProvenanceConflict(billing.ProviderPaymentFacts{
			ChargeID:        cmd.Facts.ChargeID,
			PaymentIntentID: cmd.Facts.IntentID,
			Source:          cmd.Facts.Source,
		}); perr != nil {
			return perr
		}
		withdrawn, verr := t.disputeAmount(dep, cmd.Facts)
		if verr != nil {
			return verr
		}

		// Keyed on the QUALIFIED dispute key (MP-3): the row, the ledger source
		// and the freeze hold all name the same string, and two providers cannot
		// collide on it.
		stored, found, lerr := t.lockDispute(ctx, cmd.Facts.Key())
		if lerr != nil {
			return lerr
		}
		if found && stored.DepositID != dep.DepositID {
			// The same dispute id attributed to two deposits. One of them is wrong and
			// nothing here can pick which, so both are refused until a human looks.
			return billing.ErrConflict("dispute_deposit_conflict",
				"dispute "+cmd.Facts.DisputeID+" is recorded against deposit "+stored.DepositID+
					", now claimed for "+dep.DepositID,
				"B4a-attribution", billingcontract.AlertPage)
		}

		var current billing.Dispute
		switch {
		case !found:
			inserted, ierr := t.insertDispute(ctx, dep, cmd, withdrawn)
			if ierr != nil {
				return ierr
			}
			current, out.Created, out.StateChanged = inserted, true, true
		case !billing.CanTransitionDispute(stored.State, cmd.Facts.State):
			// A redelivery re-asserting an earlier state is ordinary, and it must not
			// take the money decisions below on stale information. The refusal is
			// recorded by the caller and the row is left exactly as it was.
			out.Dispute, out.TransitionRefused = stored, true
			return nil
		default:
			updated, uerr := t.updateDispute(ctx, stored, cmd, withdrawn)
			if uerr != nil {
				return uerr
			}
			current = updated
			out.StateChanged = updated.State != stored.State
		}

		// ── The debit ────────────────────────────────────────────────────────
		//
		// Applied once, on the first state that says the provider has withdrawn.
		// `debit_settled_at` is the gate rather than the reversal effect's existence,
		// because a ZERO-amount decision writes no effect and must still not be
		// re-decided: the exposure it found gone could come back (a won dispute's
		// compensation restores it), and re-deciding would then debit a customer
		// twice for one withdrawal.
		if cmd.Facts.State.FundsWithdrawn() && !current.DebitApplied() {
			plan, perr := billing.PlanDisputeReversal(withdrawn, dep.ReversibleExposure)
			if perr != nil {
				return perr
			}
			out.Plan = plan
			// DEFERRED when ANOTHER open dispute holds exposure this one needs.
			//
			// A review found the symmetric half of the refund rule, and the assumption
			// behind the first version — "Stripe opens a second dispute on a charge only
			// after the first resolves" — is simply false: Stripe supports several
			// disputes against one payment, including several open at once. So:
			//
			//	refund 40 settles                → exposure 60
			//	D1 (60) debits                   → exposure 0
			//	D2 (40) truncates to 0, all loss → nothing left to claim
			//	D1 is WON, restoring 60          → the customer keeps 60 for money
			//	                                   D2 also took off their card
			//
			// The classification cannot be made while another verdict is outstanding, so
			// the DEBIT waits. The dispute row, its state and its FREEZE are written
			// anyway, which is what makes waiting safe: a frozen wallet cannot spend the
			// credit this debit has not yet revoked, and the sweep re-reads open disputes
			// on a rotation, so the debit lands as soon as the other dispute closes — as
			// revoked credit if it was won, as platform loss if it was lost.
			//
			// Refusing the whole settlement instead would be the dangerous shape: no
			// dispute row and no freeze, so the wallet would keep trading on credit the
			// provider has already taken back.
			if withdrawn > dep.ReversibleExposure {
				held, herr := t.exposureHeldByOpenDisputes(ctx, dep.DepositID, current.DisputeID)
				if herr != nil {
					return herr
				}
				if held.IsPositive() {
					out.DebitDeferred, out.DebitDeferredBy = true, held
				}
			}
			// A REFUND ORDER in flight defers the debit too, and it defers it whatever
			// the amounts are.
			//
			// The exposure test above asks "is some of this withdrawal's classification
			// waiting on another verdict"; this one is stronger, because a refund order
			// has RESERVED the deposit's whole remaining lot. Revoking it would drive
			// `reserved > Σ grant_remaining` (LG-I3) and abort the settlement outright —
			// which is the shape B4a rules out, since it would leave no dispute row and no
			// freeze while the provider has already taken the money.
			//
			// Deferring keeps both: the row and the FREEZE are written, `debit_settled_at`
			// stays NULL, and the sweep brings the dispute back once the refund order
			// settles or fails. A frozen wallet cannot spend the credit the debit has not
			// yet revoked, which is what makes waiting safe.
			if order, held, oerr := t.refundReservationHeld(ctx, dep.DepositID); oerr != nil {
				return oerr
			} else if held {
				out.DebitDeferred = true
				out.DebitDeferredOnRefundOrder = order.RefundOrderID
				if order.Amount > out.DebitDeferredBy {
					out.DebitDeferredBy = order.Amount
				}
			}
			if !out.DebitDeferred && plan.Reversal.IsPositive() {
				rev, rerr := t.applyReversal(ctx, billing.ReversalCommand{
					SubjectID: dep.SubjectID,
					// The ledger's `reversal` source key IS the dispute id (LG-12), so a
					// second delivery of the same chargeback is a duplicate effect rather
					// than a second debit.
					DisputeID:  cmd.Facts.Key(),
					DepositID:  dep.DepositID,
					Amount:     plan.Reversal,
					IncurredAt: current.OpenedAt,
					Origin:     billing.ReversalOriginDispute,
					Now:        t.now,
				})
				if rerr != nil {
					return rerr
				}
				out.Reversal = rev
				if uerr := t.addDepositReversed(ctx, dep.DepositID, plan.Reversal); uerr != nil {
					return uerr
				}
			}
			// The stamp is what makes the decision final, so a deferred debit must not
			// take it: `debit_settled_at IS NULL` is exactly what brings the next pass
			// back here.
			if !out.DebitDeferred {
				stamped, serr := t.stampDisputeDebit(ctx, current.DisputeID, plan, t.now)
				if serr != nil {
					return serr
				}
				current, out.Debited = stamped, true
			}
		}

		// ── The compensation (LG-13) ─────────────────────────────────────────
		//
		// Only for a terminal verdict that means the money came back, only when a
		// POSITIVE debit was applied, and only once. A zero-amount debit has no
		// reversal effect to compensate, and CompensateReversal would refuse it as an
		// unknown reversal — correctly, but as an error rather than as the no-op it
		// is.
		if cmd.Facts.State.CompensationDue() && current.DebitApplied() &&
			current.DebitedAmount.IsPositive() && !current.Compensated() {
			comp, cerr := t.compensateReversal(ctx, CompensateReversalCommand{
				SubjectID: dep.SubjectID,
				DisputeID: current.DisputeID,
				Now:       t.now,
			})
			if cerr != nil {
				return cerr
			}
			out.Compensated = true
			out.Compensation = billing.CompensationSummary{
				RestoredInPlace:         comp.RestoredInPlace,
				RedirectedToReplacement: comp.RedirectedToReplacement,
				DebtReduced:             comp.DebtReduced,
				Restitutions:            comp.Restitutions,
			}
			if uerr := t.addDepositCompensated(ctx, dep.DepositID, current.DebitedAmount); uerr != nil {
				return uerr
			}
			stamped, serr := t.stampDisputeCompensation(ctx, current.DisputeID, current.DebitedAmount, t.now)
			if serr != nil {
				return serr
			}
			current = stamped
		}

		// ── The freeze ───────────────────────────────────────────────────────
		//
		// Reached on EVERY path, including a deferred debit — which is what makes
		// deferring safe: a dispute whose debit is waiting on another verdict still
		// holds the wallet, so the credit it has not yet revoked cannot be spent.
		//
		// LAST, so the dispute's state has the final word regardless of what the
		// money steps did to the hold. A dispute that arrives already WON debits
		// (which takes a hold) and compensates (which releases it); running this
		// after both means the row and the hold agree on one answer.
		fr, ferr := t.syncDisputeFreeze(ctx, dep.SubjectID, current)
		if ferr != nil {
			return ferr
		}
		frozenAfter := t.wallet.Frozen()
		out.FrozeWallet = !frozenBefore && frozenAfter
		out.ThawedWallet = frozenBefore && !frozenAfter
		out.FreezeSuppressed = fr.Suppressed
		out.RemainingFreezes = fr.RemainingHolds

		// A TERMINAL verdict is what a deferred withdrawal is waiting for, so it is
		// woken here rather than left to a timer.
		//
		// The alternative was polling: a refund refused with `refund_awaits_dispute`
		// retries on its own backoff for the whole life of a chargeback — weeks — and no
		// interval short enough to settle promptly is also cheap enough to run for
		// months. A verdict is the ONLY thing that can change the answer, and this is
		// the transaction that produces one, so it is the right place to say so. The
		// backoff floor stays as the safety net for a wakeup that is somehow missed.
		if out.StateChanged && current.State.Terminal() {
			if werr := t.wakeDeferredWithdrawals(ctx, dep.DepositID); werr != nil {
				return werr
			}
		}

		// The audit row, in THIS transaction, and only for a settlement that moved
		// something. `out` is complete by now — the state, the debit, the compensation
		// and the freeze have all reported — so the row can say what actually happened
		// rather than what the caller intended.
		// A DEFERRAL is deliberately not on this list. It is a non-event repeated on
		// every pass until the other dispute closes, so auditing it would insert a row
		// per sweep for a row that has not changed — burying the transitions the audit
		// trail exists to make findable. The deferral is logged, and the unstamped
		// `debit_settled_at` on the row is its durable evidence.
		if cmd.Audit != nil && (out.StateChanged || out.Debited || out.Compensated ||
			out.FrozeWallet || out.ThawedWallet) {
			if aerr := t.recordOpsAudit(ctx, *cmd.Audit, current, out); aerr != nil {
				return aerr
			}
		}

		final, rerr := scanDispute(t.tx.QueryRow(ctx,
			`SELECT `+disputeColumns+` FROM deposit_disputes WHERE dispute_id = $1`, current.DisputeID))
		if rerr != nil {
			return billing.ErrInternal("re-read settled dispute", rerr)
		}
		out.Dispute = final
		return nil
	})
	if err != nil {
		return billing.SettleDisputeResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

// disputeAmount bridges the provider's minor units into ledger units, exactly
// once, using the DEPOSIT's own quote scale.
//
// The currency and the band are checked first and with no tolerance, for the same
// reason the deposit settlement checks them: a dispute in a currency we never
// quoted, or from the wrong band, is not a dispute about this payment, and
// converting it with our scale would produce a plausible number for the wrong
// money.
func (t *txn) disputeAmount(dep billing.Deposit, facts billing.ProviderDisputeFacts) (money.Amount, error) {
	if !strings.EqualFold(facts.Currency, dep.Quote.Currency) {
		return 0, billing.ErrConflict("dispute_currency_mismatch",
			"dispute "+facts.DisputeID+" is in "+facts.Currency+" but deposit "+dep.DepositID+
				" was quoted in "+dep.Quote.Currency,
			"B4a-verify", billingcontract.AlertPage)
	}
	if facts.Livemode != dep.Livemode {
		return 0, billing.ErrConflict("dispute_livemode_mismatch",
			"dispute "+facts.DisputeID+" is livemode="+boolText(facts.Livemode)+
				" but deposit "+dep.DepositID+" is livemode="+boolText(dep.Livemode),
			"B4a-band", billingcontract.AlertPage)
	}
	if facts.AmountMinor < 0 {
		return 0, billing.ErrInvalidRequest("a dispute amount cannot be negative")
	}
	scale := dep.Quote.MinorUnitScale
	if scale <= 0 {
		scale = 2
	}
	amount, err := money.FromMinor(facts.AmountMinor, scale)
	if err != nil {
		return 0, billing.ErrInternal("bridge the dispute amount out of minor units", err)
	}
	return amount, nil
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// lockDeposit takes the deposit's row lock inside an open wallet transaction.
func (t *txn) lockDeposit(ctx context.Context, depositID string) (billing.Deposit, error) {
	dep, err := scanDeposit(t.tx.QueryRow(ctx,
		`SELECT `+depositColumns+` FROM deposits WHERE deposit_id = $1::uuid FOR UPDATE`, depositID))
	if err != nil {
		return billing.Deposit{}, billing.ErrInternal("lock deposit", err)
	}
	if dep.WalletID != t.wallet.WalletID {
		// Unreachable through the composite FK, asserted because the consequence
		// would be debiting one subject for another's chargeback.
		return billing.Deposit{}, billing.ErrInvariant("BS-8",
			"deposit "+dep.DepositID+" names a different wallet than the locked one")
	}
	return dep, nil
}

func (t *txn) lockDispute(ctx context.Context, disputeID string) (billing.Dispute, bool, error) {
	d, err := scanDispute(t.tx.QueryRow(ctx,
		`SELECT `+disputeColumns+` FROM deposit_disputes WHERE dispute_id = $1 FOR UPDATE`, disputeID))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.Dispute{}, false, nil
	}
	if err != nil {
		if pe := billing.AsProtocolError(err); pe != nil && pe.Code == billing.CodeInternal {
			return billing.Dispute{}, false, err
		}
		return billing.Dispute{}, false, billing.ErrInternal("lock dispute", err)
	}
	return d, true, nil
}

func (t *txn) insertDispute(
	ctx context.Context, dep billing.Deposit, cmd billing.SettleDisputeCommand, amount money.Amount,
) (billing.Dispute, error) {
	opened := cmd.Facts.OpenedAt
	if opened.IsZero() {
		// The provider always sends `created`, but a zero here would order this
		// obligation first in LG-11a's repayment queue for every future deposit —
		// so it is filled from the transaction's clock rather than left at the
		// epoch.
		opened = t.now
	}
	var closed any
	if cmd.Facts.State.Terminal() {
		closed = t.now
	}
	d, err := scanDispute(t.tx.QueryRow(ctx, `
INSERT INTO deposit_disputes
  (dispute_id, deposit_id, wallet_id, org_public_id, stripe_charge_id,
   stripe_payment_intent_id, livemode, provider_status, reason,
   amount_minor, currency, amount, state, state_at, closed_at, opened_at, evidence_due_at,
   provider)
VALUES ($1, $2::uuid, $3::uuid, $4, $5, nullif($6,''), $7, $8, nullif($9,''),
        $10, $11, $12::numeric, $13, $14, $15, $16, $17, $18)
RETURNING `+disputeColumns,
		cmd.Facts.Key(), dep.DepositID, dep.WalletID, dep.SubjectID, cmd.Facts.ChargeID,
		cmd.Facts.IntentID, cmd.Facts.Livemode, cmd.Facts.Status, cmd.Facts.Reason,
		cmd.Facts.AmountMinor, strings.ToUpper(cmd.Facts.Currency), amount.String(),
		string(cmd.Facts.State), t.now, closed, opened, cmd.Facts.EvidenceDue,
		string(cmd.Facts.Provider)))
	if err != nil {
		return billing.Dispute{}, translateCommitError(err)
	}
	return d, nil
}

// updateDispute advances the state and refreshes the provider's own fields.
//
// A REVISED AMOUNT after a debit is REFUSED here rather than absorbed. The
// earlier version wrote `amount = CASE WHEN debit_settled_at IS NULL THEN ... ELSE
// amount END`, which is defensive in the wrong direction: it silently kept our
// figure while the provider asserted another, so the state the trigger exists to
// page about could never reach the trigger. What the provider took and what we
// debited the customer are supposed to be reconcilable, and a divergence is
// exactly the thing a human has to look at.
//
// Before the debit the amount is simply refreshed — Stripe can revise a dispute
// it has not yet withdrawn against, and nothing of ours depends on the old value
// yet.
func (t *txn) updateDispute(
	ctx context.Context, stored billing.Dispute, cmd billing.SettleDisputeCommand, amount money.Amount,
) (billing.Dispute, error) {
	if stored.DebitApplied() &&
		(stored.Amount != amount || stored.AmountMinor != cmd.Facts.AmountMinor) {
		return billing.Dispute{}, billing.ErrConflict("dispute_amount_revised",
			"dispute "+stored.DisputeID+" was debited against "+stored.Amount.String()+
				" and the provider now reports "+amount.String()+
				"; the withdrawal we accounted for no longer matches the provider's",
			"B4a-verify", billingcontract.AlertPage)
	}
	var closed any
	if cmd.Facts.State.Terminal() {
		if stored.ClosedAt != nil {
			closed = *stored.ClosedAt
		} else {
			closed = t.now
		}
	}
	d, err := scanDispute(t.tx.QueryRow(ctx, `
UPDATE deposit_disputes SET
  state           = $2,
  provider_status = $3,
  reason          = coalesce(nullif($4,''), reason),
  closed_at       = $5,
  evidence_due_at = coalesce($6, evidence_due_at),
  stripe_payment_intent_id = coalesce(stripe_payment_intent_id, nullif($7,'')),
  amount_minor    = $8,
  amount          = $9::numeric
WHERE dispute_id = $1
RETURNING `+disputeColumns,
		stored.DisputeID, string(cmd.Facts.State), cmd.Facts.Status, cmd.Facts.Reason,
		closed, cmd.Facts.EvidenceDue, cmd.Facts.IntentID,
		cmd.Facts.AmountMinor, amount.String()))
	if err != nil {
		return billing.Dispute{}, translateCommitError(err)
	}
	return d, nil
}

// stampDisputeDebit records the debit decision, conditionally on it not having
// been recorded already.
//
// The `debit_settled_at IS NULL` predicate is what makes a concurrent second
// settlement a no-op rather than a trigger RAISE: the trigger would abort a
// transaction that is otherwise a correct replay, and the affected-row assertion
// below turns "somebody else got there first" into a refusal we can name.
func (t *txn) stampDisputeDebit(
	ctx context.Context, disputeID string, plan billing.DisputeReversalPlan, now time.Time,
) (billing.Dispute, error) {
	d, err := scanDispute(t.tx.QueryRow(ctx, `
UPDATE deposit_disputes SET
  debit_settled_at     = $2,
  debited_amount       = $3::numeric,
  platform_loss_amount = $4::numeric,
  debit_wallet_version = $5
WHERE dispute_id = $1 AND debit_settled_at IS NULL
RETURNING `+disputeColumns,
		disputeID, now, plan.Reversal.String(), plan.PlatformLoss.String(),
		t.wallet.Version))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.Dispute{}, billing.ErrInvariant("B4a-debit-once",
			"dispute "+disputeID+" was debited concurrently; this transaction's reversal is unaccounted for")
	}
	if err != nil {
		return billing.Dispute{}, translateCommitError(err)
	}
	return d, nil
}

func (t *txn) stampDisputeCompensation(
	ctx context.Context, disputeID string, amount money.Amount, now time.Time,
) (billing.Dispute, error) {
	d, err := scanDispute(t.tx.QueryRow(ctx, `
UPDATE deposit_disputes SET
  compensated_at     = $2,
  compensated_amount = $3::numeric
WHERE dispute_id = $1 AND compensated_at IS NULL
RETURNING `+disputeColumns,
		disputeID, now, amount.String()))
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.Dispute{}, billing.ErrInvariant("B4a-compensate-once",
			"dispute "+disputeID+" was compensated concurrently")
	}
	if err != nil {
		return billing.Dispute{}, translateCommitError(err)
	}
	return d, nil
}

// addDepositReversed and addDepositCompensated move the deposit's own reversal
// aggregates, in the SAME transaction as the ledger effect they describe.
//
// They are additive rather than absolute for the reason LG-2's columns are: two
// disputes can hit one deposit, and an absolute write would make the second one
// overwrite the first's history while the ledger kept both.
func (t *txn) addDepositReversed(ctx context.Context, depositID string, amount money.Amount) error {
	tag, err := t.tx.Exec(ctx, `
UPDATE deposits SET reversed_total = reversed_total + $2::numeric
WHERE deposit_id = $1::uuid`, depositID, amount.String())
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() != 1 {
		return billing.ErrInvariant("B4a-exposure",
			"deposit "+depositID+" could not record a reversal of "+amount.String())
	}
	return nil
}

func (t *txn) addDepositCompensated(ctx context.Context, depositID string, amount money.Amount) error {
	tag, err := t.tx.Exec(ctx, `
UPDATE deposits SET reversal_compensated_total = reversal_compensated_total + $2::numeric
WHERE deposit_id = $1::uuid`, depositID, amount.String())
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() != 1 {
		return billing.ErrInvariant("B4a-exposure",
			"deposit "+depositID+" could not record a compensation of "+amount.String())
	}
	return nil
}

// syncDisputeFreeze makes the wallet's hold set agree with the dispute's state.
//
// One rule, both directions: a dispute that is OPEN holds the wallet, and one
// that is not does not. Everything the "unfreeze only when the last open dispute
// closes" property needs follows from that plus the hold set — there is no
// counting of disputes here, because the holds ARE the count.
func (t *txn) syncDisputeFreeze(ctx context.Context, subjectID string, d billing.Dispute) (billing.FreezeResult, error) {
	if d.HoldsWallet() {
		// The dispute's OWN withdrawal instant bounds any override: this is the call
		// that decides the wallet's final freeze state for the settlement, so it is the
		// one that has to know whether money moved after a human said "let them trade".
		return t.acquireFreezeHold(ctx,
			freezeHoldForDispute(subjectID, d.DisputeID, d.DebitWalletVersion, t.now))
	}
	return t.releaseFreezeHold(ctx, billing.ReleaseFreezeHoldCommand{
		SubjectID: subjectID,
		Kind:      billing.FreezeHoldDispute,
		Key:       d.DisputeID,
		Reason: "dispute " + d.DisputeID + " is no longer open (" + string(d.State) +
			") and its withdrawal is accounted for",
		Now: t.now,
	})
}
