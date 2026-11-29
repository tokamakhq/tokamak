package ledger

// External refunds, and the dispute queries the ops surface reads (B4a).
//
// Split out of disputes.go to keep both files inside the 800-line rule. The seam
// is the ECONOMIC EVENT rather than a line count: a chargeback is money the
// provider took while we argue about it, and a refund is money we agreed to give
// back. They share the reversal shape (txn.applyReversal) and almost nothing
// else — their own keys, their own aggregate on the deposit, and only one of them
// freezes.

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

// InternalRefundExists reports whether one of OUR refund orders already accounts
// for a provider refund object.
//
// B4a has no refund flow of its own, so the only place this can be answered from
// is the ledger: a `refund_debit` effect whose payload names the provider refund
// id. The query is written now, against a table that exists, so B4b's saga has an
// obligation it can satisfy — and so that the obligation is visible in code
// rather than living in a comment.
//
// If B4b does NOT write `provider_refund_id` into that payload, its own refunds
// will look external to this path and be reversed a second time. That is the
// reason this is a query and not a `return false`.
func (s *Store) InternalRefundExists(ctx context.Context, providerRefundID string) (bool, error) {
	if strings.TrimSpace(providerRefundID) == "" {
		return false, billing.ErrInvalidRequest("a provider refund id is required")
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `
SELECT EXISTS (
  SELECT 1 FROM ledger_effects
  WHERE effect_type = 'refund_debit' AND payload ->> 'provider_refund_id' = $1)`,
		providerRefundID).Scan(&exists); err != nil {
		return false, billing.ErrInternal("check internal refund", err)
	}
	return exists, nil
}

// SettleDispute is the dispute settlement command. See billing.DisputeStore.
// ApplyExternalRefund reverses one provider refund object we did not issue.
//
// Same reversal SHAPE as a dispute — revoke the reversed deposit's own lots
// first, residue to per-source debt — keyed to its own economic effect
// ([billing.ExternalRefundSource]) so a dispute on the same charge cannot double
// count it, and with NO freeze: a refund is a decision, not an adjudication (see
// billing.ReversalOrigin).
func (s *Store) ApplyExternalRefund(ctx context.Context, cmd billing.ExternalRefundApplyCommand) (billing.ExternalRefundResult, error) {
	if strings.TrimSpace(cmd.DepositID) == "" || cmd.Refund.RefundID == "" {
		return billing.ExternalRefundResult{}, billing.ErrInvalidRequest(
			"an external refund must name its deposit and the provider refund object")
	}
	if cmd.Refund.AmountMinor <= 0 {
		return billing.ExternalRefundResult{}, billing.ErrInvalidRequest(
			"an external refund amount must be positive")
	}
	head, err := s.ReadDeposit(ctx, cmd.DepositID)
	if err != nil {
		return billing.ExternalRefundResult{}, err
	}

	var out billing.ExternalRefundResult
	wallet, err := s.withWallet(ctx, head.SubjectID, func(ctx context.Context, t *txn) error {
		dep, derr := t.lockDeposit(ctx, cmd.DepositID)
		if derr != nil {
			return derr
		}
		if perr := dep.ProvenanceConflict(billing.ProviderPaymentFacts{
			ChargeID:        cmd.Charge.ChargeID,
			PaymentIntentID: cmd.Charge.IntentID,
			CustomerID:      cmd.Charge.CustomerID,
			Source:          cmd.Charge.Source,
		}); perr != nil {
			return perr
		}
		if !strings.EqualFold(cmd.Refund.Currency, dep.Quote.Currency) {
			return billing.ErrConflict("refund_currency_mismatch",
				"refund "+cmd.Refund.RefundID+" is in "+cmd.Refund.Currency+" but deposit "+
					dep.DepositID+" was quoted in "+dep.Quote.Currency,
				"B4a-verify", billingcontract.AlertPage)
		}
		if cmd.Charge.Livemode != dep.Livemode {
			return billing.ErrConflict("refund_livemode_mismatch",
				"charge "+cmd.Charge.ChargeID+" is livemode="+boolText(cmd.Charge.Livemode)+
					" but deposit "+dep.DepositID+" is livemode="+boolText(dep.Livemode),
				"B4a-band", billingcontract.AlertPage)
		}
		// OUR OWN refund order may be the thing that produced this refund object, and
		// this is the authoritative place that question is answered.
		//
		// The application layer asks it first, against a view read BEFORE the lock,
		// which is one race wide: a refund created by our own saga microseconds ago is
		// exactly the object a `charge.refunded` announces, and until the order binds
		// its id "ours" and "external" are both still possible. Two failure modes
		// follow, and they need different answers:
		//
		//   - a refund an order ALREADY CLAIMS is not external at all. Reversing it
		//     would double-count it against the `refund_debit` that order wrote (or is
		//     writing), so it is a paging conflict rather than a wait: the caller had
		//     the registry available and asked anyway.
		//   - an order still IN FLIGHT on this deposit makes the classification
		//     undecidable, and revoking a lot whose remaining value is counted in
		//     `reserved_refunds` breaks LG-I3 into the bargain. Refused RETRYABLY and
		//     woken by the order's own resolution rather than by a timer.
		if owner, ok, oerr := t.refundOrderClaiming(ctx, cmd.Refund.Key()); oerr != nil {
			return oerr
		} else if ok {
			return billing.ErrConflict(billing.CodeRefundOrderConflict,
				"provider refund "+cmd.Refund.RefundID+" belongs to our own refund order "+
					owner.RefundOrderID+" ("+string(owner.State)+") and is not an external refund",
				"B4b-claim", billingcontract.AlertPage)
		}
		if held, ok, herr := t.refundReservationHeld(ctx, dep.DepositID); herr != nil {
			return herr
		} else if ok {
			return billing.ErrRefundAwaitsOrder(dep.DepositID, held)
		}
		scale := dep.Quote.MinorUnitScale
		if scale <= 0 {
			scale = 2
		}
		refunded, ferr := money.FromMinor(cmd.Refund.AmountMinor, scale)
		if ferr != nil {
			return billing.ErrInternal("bridge the refund amount out of minor units", ferr)
		}
		// The ledger key is the QUALIFIED refund key (MP-3).
		source := billing.ExternalRefundSource(cmd.Refund.Key())
		// ALREADY SETTLED, and therefore not re-planned. This is a real replay path
		// and it was a wedge.
		//
		// Everything below plans the reversal from the deposit's exposure AS IT IS
		// NOW, and that input moves: this refund's own effect consumed some of it, and
		// so did anything that landed after. So a second pass over a refund that is
		// already settled computes a SMALLER amount and presents it under the same
		// `(reversal, refund:<id>)` key — which LG-7 refuses, correctly, as a divergent
		// financial statement. The refusal is not terminal, so the inbox retries it
		// forever and the event never finishes:
		//
		//	a dispute holds exposure; a refund of 50 is deferred
		//	the dispute is WON; the compensation restores it and the refund applies 50
		//	the deferred event is woken and re-plans the same refund against what is
		//	  left ... 40 ... and pages on the conflict, on every attempt, forever
		//
		// The idempotency is therefore asserted HERE rather than being left to
		// `appendEffect`'s duplicate branch, because that branch can only compare what
		// it is handed and by then the amount is already wrong. A refund object is ONE
		// economic act with no second stage: once it is settled there is nothing
		// further to decide about it, whatever the exposure has done since.
		//
		// It is asserted against `external_refund_settlements` and NOT against the
		// ledger effect. The effect stores `min(refund, exposure)`, so it cannot say
		// what the provider actually reported — and for a refund that found no
		// exposure at all there is no effect to read (LG-7a forbids a zero-amount
		// row), which left the fully-lost refunds with no replay protection whatever.
		// The settlement row exists for every settled external refund and carries the
		// provider's own figure, which is what LG-7's equality is actually about.
		settled, found, serr := t.externalRefundSettlement(ctx, cmd.Refund.Key())
		if serr != nil {
			return serr
		}
		if found {
			// LG-7's EQUALITY, not merely its uniqueness, restated in full — because a
			// bypass keeps only the comparisons it restates, and every one of these is a
			// comparison `appendEffect` would have made.

			// ATTRIBUTION. One provider refund object belongs to one deposit in one
			// wallet, so the same refund id arriving against a different one is a bridge
			// or provenance fault, not a replay; answering it from the stored row would
			// report one deposit's reversal as another's. There is deliberately no
			// "unless the stored attribution is blank" escape here: `appendEffect`
			// compares a missing payload field as "" against a non-empty incoming id and
			// refuses, so an escape would make the fast path strictly weaker than the
			// path it replaces and would let a refund event for deposit B be marked
			// handled by a reversal nobody can attribute.
			if settled.DepositID != dep.DepositID {
				return billing.ErrConflict("effect_semantics_conflict",
					"external refund "+cmd.Refund.RefundID+" is already settled against deposit "+
						quote(settled.DepositID)+", now asserting "+quote(dep.DepositID),
					"LG-7", billingcontract.AlertPage)
			}
			if settled.WalletID != t.wallet.WalletID {
				return billing.ErrConflict("effect_semantics_conflict",
					"external refund "+cmd.Refund.RefundID+" is already settled in wallet "+
						quote(settled.WalletID)+", now asserting "+quote(t.wallet.WalletID),
					"LG-7", billingcontract.AlertPage)
			}

			// THE AMOUNT, compared EXACTLY against what the provider reported when we
			// settled it — not against the reversal we applied.
			//
			// The two are different questions and only the first one is LG-7's. The
			// applied reversal is capped by the exposure that happened to be left, so
			// `refunded >= applied` proves only that the new figure is large enough to
			// explain the old row; it does not prove the provider is replaying the same
			// financial statement. On a refund of 100 that found 50 of exposure, a
			// revision down to 60 still cleared that test and was absorbed silently,
			// and a revision up to 120 was absorbed while the extra 20 of platform loss
			// went unrecorded. A refund object is immutable at the provider, so ANY
			// change to its amount is a conflict.
			// A RECONSTRUCTED row is never replay authority, and it is refused BEFORE the
			// comparison rather than inside it.
			//
			// The backfill could not know the refund's amount — that figure was never
			// written down — so it recorded the applied reversal, which is a LOWER BOUND.
			// Comparing equality against a lower bound proves nothing: a historical
			// refund of 100 that reversed 50 is reconstructed as 50, and a provider
			// reporting 50 then matches exactly while the original 100 is still
			// unaccounted for. That is the same hole this whole change exists to close,
			// so an equal-looking reconstructed row is MORE dangerous than an unequal
			// one, not less.
			//
			// It therefore fails closed unconditionally and asks for a human. There is no
			// automatic recovery: the authoritative figure is at the provider, and only
			// an operator re-reading it can turn this row into one the ledger may trust.
			if settled.Reconstructed {
				return billing.ErrConflict("reversal_semantics_conflict",
					"refund "+cmd.Refund.RefundID+" has a RECONSTRUCTED settlement: its recorded "+
						"amount "+settled.RefundAmount.String()+" is the reversal that was applied, "+
						"a lower bound on what the provider actually refunded, and the true figure "+
						"was never stored. The provider now reports "+refunded.String()+
						". This row cannot decide whether that is a replay or a revision, and it "+
						"will not guess; reconcile it against the provider by hand",
					"LG-7", billingcontract.AlertPage)
			}
			if refunded != settled.RefundAmount {
				return billing.ErrConflict("reversal_semantics_conflict",
					"refund "+cmd.Refund.RefundID+" was already settled for "+
						settled.RefundAmount.String()+
						", and the provider now reports it as "+refunded.String()+
						"; a settled refund object is immutable, so this is a revision and not a replay",
					"LG-7", billingcontract.AlertPage)
			}

			// `incurred_at` is what LG-11a orders repayment by, so a replay asserting a
			// different one is a divergent intent about which obligation the next
			// deposit pays off first.
			if derr := t.assertObligationIncurredAt(
				ctx, source, refundIncurredAt(cmd.Refund, t.now)); derr != nil {
				return derr
			}

			// The settlement row and the ledger must agree, and this is the only place
			// that can notice they do not. It is an invariant check rather than a
			// refusal of the caller: the caller has done nothing wrong, and a
			// disagreement here means one of two writes in a single transaction did not
			// land, which is a fact about us.
			if verr := t.assertReversalMatchesSettlement(ctx, source, settled); verr != nil {
				return verr
			}

			out.Plan = billing.DisputeReversalPlan{
				Reversal: settled.ReversalAmount, PlatformLoss: settled.PlatformLoss,
			}
			out.Reversal = billing.ReversalResult{Duplicate: true}
			out.Deposit = dep
			return nil
		}

		// AN EFFECT WITHOUT A SETTLEMENT is not a new refund, and must not be treated
		// as one.
		//
		// Reaching here means no settlement row exists, and the code below is about to
		// plan this refund from current exposure as though it had never been seen. A
		// `refund:`-keyed reversal effect already in the ledger contradicts that
		// outright: the money moved once already. Anchoring a fresh settlement over it
		// would mint replay authority from the amount the caller happens to be
		// reporting now — and on the zero-exposure branch it would record
		// `reversal = 0` while a positive reversal effect sits in the ledger.
		//
		// the schema's backfill closes this for every effect that exists when it runs. The
		// window it cannot close is a CUTOVER: an older writer creating a reversal
		// after the backfill's snapshot and before the new binary is everywhere. That
		// window should not exist for this rollout, which is exactly why it is checked
		// rather than assumed.
		if stray, found, sperr := t.settledReversal(ctx, source); sperr != nil {
			return sperr
		} else if found {
			return billing.ErrInvariant("LG-7",
				"reversal effect ("+source+") already asserts "+stray.Amount.String()+
					" against deposit "+quote(stray.DepositID)+" but no settlement records it; "+
					"this refund cannot be planned again and its settlement cannot be "+
					"reconstructed from the effect alone")
		}

		// UNDECIDABLE while an open dispute is holding the exposure this refund
		// needs. This is the review finding that made the ordering fix insufficient.
		//
		// The cap below turns everything a refund cannot take into PLATFORM LOSS, and
		// that classification is only true when the missing exposure is permanently
		// gone — our fee, or an earlier refund. Exposure held by an OPEN dispute is
		// not gone: winning it puts the credit back. Applying a truncated reversal
		// anyway fixes the refund's ledger effect at the smaller amount, and LG-7's
		// one-effect-per-refund-object rule then makes the remainder unclaimable
		// forever:
		//
		//	exposure 100; a partial dispute debits 60          → exposure 40
		//	a refund of 80 applies 40 and calls 40 loss        → exposure 0
		//	the dispute is WON and compensates 60              → exposure 60
		//	...and the customer keeps 60 of credit for a payment 80 of which is
		//	   back on their card.
		//
		// So it is refused, RETRYABLY, and the inbox brings it back: `failed` events
		// are retried on a capped backoff forever, so the refund settles for its full
		// amount once the dispute resolves — as credit revoked if it was won, as
		// genuine platform loss if it was lost. Nothing is decided while both answers
		// are still possible.
		//
		// Only the refund side needs this. A DISPUTE truncated by a refund is
		// correctly booking loss (a refund is a decision, never given back), and two
		// disputes cannot hold one charge at once: Stripe opens a second only after
		// the first is resolved, by which time the exposure it releases is already
		// back.
		if refunded > dep.ReversibleExposure {
			held, herr := t.exposureHeldByOpenDisputes(ctx, dep.DepositID, "")
			if herr != nil {
				return herr
			}
			if held.IsPositive() {
				return &billing.ProtocolError{
					Code: billing.CodeRefundAwaitsDispute, Status: 409,
					BlockedOnDepositID: dep.DepositID,
					Message: "refund " + cmd.Refund.RefundID + " of " + refunded.String() +
						" exceeds deposit " + dep.DepositID + "'s remaining exposure of " +
						dep.ReversibleExposure.String() + ", and " + held.String() +
						" is held by an open dispute: the split between credit and platform loss " +
						"cannot be decided until that dispute closes",
					Rule: "B4a-ordering", Alert: billingcontract.AlertNone, Retryable: true,
				}
			}
		}
		// Same cap as a dispute, for the same two reasons: the refund includes our
		// fee (which is revenue we lose, not credit the customer held), and an
		// earlier reversal may already have taken the exposure back.
		plan, perr := billing.PlanDisputeReversal(refunded, dep.ReversibleExposure)
		if perr != nil {
			return perr
		}
		out.Plan = plan
		if !plan.Reversal.IsPositive() {
			// Nothing left to take back, and — because of the refusal above — nothing an
			// open dispute might give back either. What remains is our fee: the customer
			// is being refunded the gross in more than one step, and the last step covers
			// money that was never credit. Recorded by the caller as a handled event;
			// writing a zero-amount effect is forbidden outright (LG-7a).
			//
			// The deposit is still returned: a store method that answers with a zero
			// aggregate on a legitimate no-op invites a caller to read it as one.
			//
			// The SETTLEMENT is still written, and this is the case that most needs it.
			// A refund that reversed nothing is entirely platform loss and leaves no
			// ledger row at all, so before this anchor existed it was the one outcome
			// with no durable record anywhere: the same refund id could be presented
			// again against a different deposit and the replay check could not see it,
			// and the loss counter had nothing exactly-once to count against.
			if serr := t.recordExternalRefundSettlement(
				ctx, cmd.Refund.Key(), dep, refunded, 0, refunded); serr != nil {
				return serr
			}
			out.Settled = true
			out.Deposit = dep
			return nil
		}
		rev, rerr := t.applyReversal(ctx, billing.ReversalCommand{
			SubjectID:  dep.SubjectID,
			DisputeID:  source,
			DepositID:  dep.DepositID,
			Amount:     plan.Reversal,
			IncurredAt: refundIncurredAt(cmd.Refund, t.now),
			Origin:     billing.ReversalOriginExternalRefund,
			Now:        t.now,
		})
		if rerr != nil {
			return rerr
		}
		// The anchor, in the SAME transaction as the effect it describes. Written
		// before either return below, so there is no path that applies a reversal and
		// leaves the provider's own figure unrecorded — which is the state that made
		// LG-7's equality uncheckable for this effect type.
		if serr := t.recordExternalRefundSettlement(
			ctx, cmd.Refund.Key(), dep, refunded, plan.Reversal, plan.PlatformLoss); serr != nil {
			return serr
		}
		out.Settled = true
		out.Reversal = rev
		out.Applied = !rev.Duplicate
		if rev.Duplicate {
			// The effect already existed, so the deposit's aggregate already moved
			// with it in that transaction. Adding again would double-count the row
			// while the ledger held one effect.
			final, ferr := t.lockDeposit(ctx, cmd.DepositID)
			if ferr != nil {
				return ferr
			}
			out.Deposit = final
			return nil
		}
		if uerr := t.addDepositRefunded(ctx, dep.DepositID, plan.Reversal); uerr != nil {
			return uerr
		}
		final, ferr := t.lockDeposit(ctx, cmd.DepositID)
		if ferr != nil {
			return ferr
		}
		out.Deposit = final
		return nil
	})
	if err != nil {
		return billing.ExternalRefundResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

// refundIncurredAt is the obligation's position in LG-11a's repayment queue.
//
// The provider's own `created` is preferred over our clock, because that ordering
// decides which obligation the customer's next deposit repays first and the
// provider's timeline is the one a dispute or a refund is measured from. A zero
// falls back to the transaction clock rather than to the epoch, which would sort
// this obligation ahead of every other one forever.
func refundIncurredAt(r billing.ProviderRefund, now time.Time) time.Time {
	if r.Created.IsZero() {
		return now
	}
	return r.Created
}

// exposureHeldByOpenDisputes is how much of a deposit's exposure a dispute has
// taken and might still give back.
//
// NON-TERMINAL and UNCOMPENSATED is the definition of "might still give it back".
// A LOST dispute's withdrawal is permanent, so its share of the exposure is gone
// and a reversal truncated by it is booking real loss; a WON one is compensated in
// the same transaction as its state change, so it never sits here uncompensated.
//
// `exclude` is the dispute doing the asking, because a dispute must not defer to
// itself. It is empty for a refund, which is never one of these rows.
func (t *txn) exposureHeldByOpenDisputes(
	ctx context.Context, depositID, exclude string,
) (money.Amount, error) {
	var raw string
	if err := t.tx.QueryRow(ctx, `
SELECT coalesce(sum(debited_amount), 0)::text
FROM deposit_disputes
WHERE deposit_id = $1
  AND compensated_at IS NULL
  AND billing_dispute_state_rank(state) < 3
  AND ($2::text IS NULL OR dispute_id <> $2)`,
		depositID, nullIfEmpty(exclude)).Scan(&raw); err != nil {
		return 0, billing.ErrInternal("sum the exposure open disputes hold", err)
	}
	held, err := money.Parse(raw)
	if err != nil {
		return 0, billing.ErrInternal("parse the exposure open disputes hold", err)
	}
	return held, nil
}

// externalRefundSettlementRow is one settled external refund: what the provider
// said it was worth, how that split, and where it was applied.
type externalRefundSettlementRow struct {
	DepositID      string
	WalletID       string
	RefundAmount   money.Amount
	ReversalAmount money.Amount
	PlatformLoss   money.Amount
	Reconstructed  bool
}

// externalRefundSettlement reads the settlement anchor for a provider refund id.
//
// GLOBAL, with no wallet predicate, because the row's key is global and so is
// `uq_ledger_effects_source`. A wallet-scoped lookup answered "never seen" for a
// refund id already settled in ANOTHER wallet, which skipped every check in the
// fast path and left the outcome to whatever `appendEffect` did with the eventual
// unique-constraint collision. The unique index means no second ledger row could
// be written either way, so the bug was never a double debit — it was that the
// same input produced a semantic conflict, an internal error or a duplicate
// classification depending on planning that should not have run at all.
func (t *txn) externalRefundSettlement(
	ctx context.Context, providerRefundID string,
) (externalRefundSettlementRow, bool, error) {
	var (
		row                        externalRefundSettlementRow
		refundRaw, revRaw, lossRaw string
	)
	err := t.tx.QueryRow(ctx, `
SELECT deposit_id::text, wallet_id::text,
       refund_amount::text, reversal_amount::text, platform_loss::text, reconstructed
FROM external_refund_settlements WHERE provider_refund_id = $1`,
		providerRefundID).Scan(&row.DepositID, &row.WalletID,
		&refundRaw, &revRaw, &lossRaw, &row.Reconstructed)
	if errors.Is(err, pgx.ErrNoRows) {
		return externalRefundSettlementRow{}, false, nil
	}
	if err != nil {
		return externalRefundSettlementRow{}, false,
			billing.ErrInternal("read an external refund settlement", err)
	}
	for _, f := range []struct {
		into *money.Amount
		raw  string
		what string
	}{
		{&row.RefundAmount, refundRaw, "refund_amount"},
		{&row.ReversalAmount, revRaw, "reversal_amount"},
		{&row.PlatformLoss, lossRaw, "platform_loss"},
	} {
		parsed, perr := money.Parse(f.raw)
		if perr != nil {
			return externalRefundSettlementRow{}, false, billing.ErrInvariant("LG-I2",
				"external refund settlement "+providerRefundID+" has an unparseable "+
					f.what+" "+quote(f.raw))
		}
		*f.into = parsed
	}
	return row, true, nil
}

// recordExternalRefundSettlement writes the anchor, in the same transaction as
// the reversal it describes.
//
// It is written for EVERY settled external refund, including the one that
// reversed nothing because no exposure was left. That refund is entirely platform
// loss and has no ledger effect to key anything on — which is why the loss
// counter could only ever be a lower bound, and why a fully-lost refund used to
// be invisible to the replay check.
func (t *txn) recordExternalRefundSettlement(
	ctx context.Context, providerRefundID string, dep billing.Deposit,
	refund, reversal, loss money.Amount,
) error {
	if _, err := t.tx.Exec(ctx, `
INSERT INTO external_refund_settlements
  (provider_refund_id, deposit_id, wallet_id, org_public_id,
   refund_amount, reversal_amount, platform_loss, reconstructed, created_at, provider)
VALUES ($1, $2::uuid, $3::uuid, $4, $5::numeric, $6::numeric, $7::numeric, false, $8, $9)`,
		providerRefundID, dep.DepositID, t.wallet.WalletID, dep.SubjectID,
		refund.String(), reversal.String(), loss.String(), t.now, string(dep.Provider)); err != nil {
		return translateCommitError(err)
	}
	return nil
}

// assertReversalMatchesSettlement checks the ledger against the anchor.
//
// The two are written in one transaction, so a disagreement is not a caller
// error and is not retryable — it is a fact about our own writes, and LG-I5 says
// the effect is immutable, so nothing here can repair it. It is raised as an
// invariant so it pages as one.
//
// The sign is part of the check. A reversal is stored NEGATED (see
// [txn.applyReversal]), and reading it through `abs()` — as this path used to —
// turns a malformed positive row into a plausible magnitude and accepts it. A
// reversal effect that is zero or positive is not a reversal.
func (t *txn) assertReversalMatchesSettlement(
	ctx context.Context, sourceID string, settled externalRefundSettlementRow,
) error {
	stored, found, err := t.settledReversal(ctx, sourceID)
	if err != nil {
		return err
	}
	if !found {
		if settled.ReversalAmount.IsPositive() {
			return billing.ErrInvariant("LG-7",
				"external refund settlement ("+sourceID+") records a reversal of "+
					settled.ReversalAmount.String()+" but no reversal effect exists")
		}
		// A refund that reversed nothing correctly has no effect (LG-7a).
		return nil
	}
	if !settled.ReversalAmount.IsPositive() {
		return billing.ErrInvariant("LG-7a",
			"external refund settlement ("+sourceID+") records no reversal, but a reversal "+
				"effect of "+stored.Amount.String()+" exists")
	}
	if stored.Amount != settled.ReversalAmount {
		return billing.ErrInvariant("LG-I5",
			"reversal effect ("+sourceID+") asserts "+stored.Amount.String()+
				" but its settlement records "+settled.ReversalAmount.String())
	}
	if stored.DepositID != settled.DepositID {
		return billing.ErrInvariant("LG-7",
			"reversal effect ("+sourceID+") names deposit "+quote(stored.DepositID)+
				" but its settlement names "+quote(settled.DepositID))
	}
	// The WALLET, which the caller-facing check above cannot stand in for. That one
	// compares the settlement against the wallet this transaction holds; this one
	// compares the settlement against the wallet the MONEY AUTHORITY says the
	// reversal belongs to. A row where the settlement and the request agree on W1
	// while the effect sits in W2 passes every other check here and is still a
	// reversal reported against the wrong wallet.
	if stored.WalletID != settled.WalletID {
		return billing.ErrInvariant("LG-7",
			"reversal effect ("+sourceID+") is in wallet "+quote(stored.WalletID)+
				" but its settlement names "+quote(settled.WalletID))
	}
	return nil
}

// storedReversal is a `reversal` effect as the ledger holds it: the MAGNITUDE of
// the movement, the wallet it belongs to, and the deposit its payload asserts.
type storedReversal struct {
	Amount    money.Amount
	WalletID  string
	DepositID string
}

// settledReversal reads the `reversal` effect under a source key, if there is one.
//
// GLOBAL by `(effect_type, source_id)`, which is the scope of the unique
// constraint that makes the row exist at most once — the wallet is returned for
// comparison rather than used as a predicate, so a key already used in another
// wallet is SEEN instead of silently missed.
//
// The stored amount is required to be NEGATIVE. Reversals are written negated, so
// a zero or positive row is a corrupt effect rather than a small one, and the
// `abs()` this query used to apply would have laundered it into a valid-looking
// magnitude.
func (t *txn) settledReversal(ctx context.Context, sourceID string) (storedReversal, bool, error) {
	var raw, walletID, depositID string
	if err := t.tx.QueryRow(ctx, `
SELECT e.amount::text, e.wallet_id::text, coalesce(e.payload ->> 'deposit_id', '')
FROM ledger_effects e
WHERE e.effect_type = 'reversal' AND e.source_id = $1`, sourceID).
		Scan(&raw, &walletID, &depositID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return storedReversal{}, false, nil
		}
		return storedReversal{}, false, billing.ErrInternal("read an existing reversal effect", err)
	}
	signed, err := money.Parse(raw)
	if err != nil {
		return storedReversal{}, false, billing.ErrInternal("parse an existing reversal effect", err)
	}
	if !signed.IsNegative() {
		return storedReversal{}, false, billing.ErrInvariant("LG-I5",
			"reversal effect ("+sourceID+") is stored as "+signed.String()+
				"; a reversal is a negative effect, and a non-negative one is corrupt")
	}
	magnitude, nerr := signed.Neg()
	if nerr != nil {
		return storedReversal{}, false,
			billing.ErrInternal("negate a stored reversal effect", nerr)
	}
	return storedReversal{Amount: magnitude, WalletID: walletID, DepositID: depositID}, true, nil
}

func (t *txn) addDepositRefunded(ctx context.Context, depositID string, amount money.Amount) error {
	tag, err := t.tx.Exec(ctx, `
UPDATE deposits SET refunded_total = refunded_total + $2::numeric
WHERE deposit_id = $1::uuid`, depositID, amount.String())
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() != 1 {
		return billing.ErrInvariant("B4a-exposure",
			"deposit "+depositID+" could not record a refund of "+amount.String())
	}
	return nil
}

// disputeListingProjection is the SELECT both listings share.
//
// Shared because the two differ only in their WHERE and ORDER BY, and the scan
// below has twenty-nine columns in a fixed order (disputeColumns' 25 plus the listing projection's four): a second copy is a second
// place for that order to drift, and the failure mode of a drifted scan is a
// money figure landing in the wrong field.
//
// The wallet's state arrives through SCALAR SUBQUERIES rather than a JOIN, which
// is not a style choice: `disputeColumns` is unqualified so every other read can
// share it, and `wallets` also has `wallet_id`, `org_public_id`, `created_at` and
// `updated_at` — a join would make four of the projection's columns ambiguous and
// the query would not run at all.
const disputeListingProjection = `
SELECT ` + disputeColumns + `,
       (SELECT w.frozen_at IS NOT NULL FROM wallets w
          WHERE w.wallet_id = deposit_disputes.wallet_id),
       coalesce((SELECT w.frozen_reason FROM wallets w
          WHERE w.wallet_id = deposit_disputes.wallet_id), ''),
       (SELECT w.outstanding_debt::text FROM wallets w
          WHERE w.wallet_id = deposit_disputes.wallet_id),
       (SELECT count(*)::int FROM wallet_freeze_holds h
          WHERE h.wallet_id = deposit_disputes.wallet_id AND h.released_at IS NULL)
FROM deposit_disputes
`

func (s *Store) ListDisputes(ctx context.Context, q billing.DisputeQuery) ([]billing.DisputeListing, error) {
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var before any
	if q.MinAge > 0 && !q.Now.IsZero() {
		// The age cutoff goes into the QUERY, not into a loop after it. Filtering in
		// Go would filter rows the LIMIT had already discarded, so an age filter
		// over a backlog of young disputes would answer with an empty list —
		// indistinguishable from "nothing is open".
		before = q.Now.Add(-q.MinAge)
	}
	rows, err := s.pool.Query(ctx, disputeListingProjection+`
WHERE ($1::bool IS NOT TRUE OR state IN ('WARNING','NEEDS_RESPONSE','UNDER_REVIEW'))
  AND ($2::text IS NULL OR org_public_id = $2)
  AND ($3::timestamptz IS NULL OR opened_at <= $3)
ORDER BY opened_at ASC, dispute_id ASC
LIMIT $4`, q.OpenOnly, nullIfEmpty(q.SubjectID), before, limit)
	if err != nil {
		return nil, billing.ErrInternal("list disputes", err)
	}
	defer rows.Close()
	return scanDisputeListings(rows)
}

// ListDisputesForReread is the sweep's candidate query. See
// billing.DisputeStore.ListDisputesForReread for why its candidate set and its
// ordering both differ from the ops listing's.
func (s *Store) ListDisputesForReread(
	ctx context.Context, q billing.DisputeRereadQuery,
) ([]billing.DisputeListing, error) {
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 25
	}
	if q.Now.IsZero() {
		return nil, billing.ErrInvalidRequest("a reread query needs a clock")
	}
	openedBefore := q.Now.Add(-q.MinAge)
	// A NULL `last_reread_at` sorts first and is never suppressed: a dispute the
	// sweep has never looked at is the one it most needs to look at.
	attemptedBefore := q.Now.Add(-q.RetryAfter)
	rows, err := s.pool.Query(ctx, disputeListingProjection+`
WHERE (state IN ('WARNING','WARNING_CLOSED','NEEDS_RESPONSE','UNDER_REVIEW')
       -- OR a withdrawal we have not accounted for, whatever the state says. A
       -- DEFERRED debit on a dispute that then closed is terminal and unfinished at
       -- the same time, and a candidate set defined only by state would abandon it:
       -- the money left, the ledger holds nothing, and nothing revisits the row.
       OR (debit_settled_at IS NULL
           AND state IN ('NEEDS_RESPONSE','UNDER_REVIEW','WON','LOST')))
  AND opened_at <= $1
  AND (last_reread_at IS NULL OR last_reread_at <= $2)
ORDER BY last_reread_at ASC NULLS FIRST, opened_at ASC, dispute_id ASC
LIMIT $3`, openedBefore, attemptedBefore, limit)
	if err != nil {
		return nil, billing.ErrInternal("list disputes for reread", err)
	}
	defer rows.Close()
	return scanDisputeListings(rows)
}

// StampDisputeReread records an ATTEMPT, which is why it runs whether the attempt
// succeeded or not.
//
// A stamp only on success would leave a dispute the provider cannot answer for at
// the head of the queue forever, and a handful of those would starve every other
// candidate — the same starvation the stamp exists to prevent, reached from the
// other side.
func (s *Store) StampDisputeReread(ctx context.Context, disputeID string, now time.Time) error {
	if strings.TrimSpace(disputeID) == "" {
		return billing.ErrInvalidRequest("a reread stamp needs a dispute id")
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE deposit_disputes SET last_reread_at = $2 WHERE dispute_id = $1`,
		disputeID, now); err != nil {
		return translateCommitError(err)
	}
	return nil
}

// DisputeGauges answers the alert signals as AGGREGATES. See
// billing.DisputeStore.DisputeGauges.
func (s *Store) DisputeGauges(ctx context.Context) (billing.DisputeGaugeSnapshot, error) {
	var (
		out    billing.DisputeGaugeSnapshot
		oldest *time.Time
	)
	if err := s.pool.QueryRow(ctx, `
SELECT
  (SELECT count(*)::int FROM deposit_disputes
     WHERE state IN ('WARNING','NEEDS_RESPONSE','UNDER_REVIEW')),
  (SELECT count(DISTINCT wallet_id)::int FROM wallet_freeze_holds
     WHERE hold_kind = 'dispute' AND released_at IS NULL),
  (SELECT min(opened_at) FROM deposit_disputes
     WHERE state IN ('WARNING','NEEDS_RESPONSE','UNDER_REVIEW'))`).
		Scan(&out.OpenDisputes, &out.FrozenWallets, &oldest); err != nil {
		return billing.DisputeGaugeSnapshot{}, billing.ErrInternal("read dispute gauges", err)
	}
	if oldest != nil {
		out.OldestOpenedAt = *oldest
	}
	return out, nil
}

// scanDisputeListings reads the shared projection.
func scanDisputeListings(rows pgx.Rows) ([]billing.DisputeListing, error) {
	var out []billing.DisputeListing
	for rows.Next() {
		var (
			l               billing.DisputeListing
			state, provider string
			debt            string

			amount, debited, loss, compensat string
		)
		if err := rows.Scan(
			&l.Dispute.DisputeID, &l.Dispute.DepositID, &l.Dispute.WalletID, &l.Dispute.SubjectID,
			&l.Dispute.ChargeID, &l.Dispute.IntentID, &l.Dispute.Livemode,
			&l.Dispute.ProviderStatus, &l.Dispute.Reason, &l.Dispute.AmountMinor,
			&l.Dispute.Currency, &amount,
			&state, &l.Dispute.StateAt, &l.Dispute.ClosedAt, &l.Dispute.OpenedAt, &l.Dispute.EvidenceDue,
			&l.Dispute.DebitSettledAt, &l.Dispute.DebitWalletVersion, &debited, &loss,
			&l.Dispute.CompensatedAt, &compensat,
			&l.Dispute.CreatedAt, &l.Dispute.UpdatedAt, &provider,
			&l.WalletFrozen, &l.FrozenReason, &debt, &l.ActiveFreezeHolds,
		); err != nil {
			return nil, billing.ErrInternal("scan dispute listing", err)
		}
		if err := stampDisputeProvider(&l.Dispute, provider); err != nil {
			return nil, err
		}
		l.Dispute.State = billing.DisputeState(state)
		for _, f := range []struct {
			dst *money.Amount
			src string
		}{
			{&l.Dispute.Amount, amount},
			{&l.Dispute.DebitedAmount, debited},
			{&l.Dispute.PlatformLossAmount, loss},
			{&l.Dispute.CompensatedAmount, compensat},
			{&l.OutstandingDebt, debt},
		} {
			v, perr := money.Parse(f.src)
			if perr != nil {
				return nil, billing.ErrInvariant("LG-I2",
					"dispute listing amount "+f.src+" does not parse")
			}
			*f.dst = v
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// RecordDisputeOpsAction audits an operator verb against a dispute.
func (s *Store) RecordDisputeOpsAction(ctx context.Context, cmd billing.DisputeOpsAuditCommand) error {
	if cmd.Action == "" || cmd.DisputeID == "" {
		return billing.ErrInvalidRequest("an ops audit row needs an action and a target")
	}
	if strings.TrimSpace(cmd.Actor) == "" || strings.TrimSpace(cmd.Reason) == "" {
		return billing.ErrInvalidRequest("an ops audit row needs an actor and a reason")
	}
	if _, err := s.pool.Exec(ctx, `
INSERT INTO billing_ops_audit (action, target_id, actor, reason, detail, created_at, on_behalf_of)
VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		cmd.Action, cmd.DisputeID, cmd.Actor, cmd.Reason,
		mustJSON(cmd.Detail), cmd.Now, nullIfEmpty(strings.TrimSpace(cmd.OnBehalfOf))); err != nil {
		return translateCommitError(err)
	}
	return nil
}

// wakeDeferredWithdrawals makes the inbox events waiting on THIS deposit due
// immediately.
//
// It runs in the transaction that produces a verdict, because a verdict is the only
// thing that can change a deferred withdrawal's answer. Without it the only path
// back is a timer, and no interval is both prompt enough to settle a refund quickly
// and cheap enough to run for the months a chargeback can last.
//
// It is DEPOSIT-SCOPED and index-backed, which the first version was not: it matched
// the refusal code across the whole table, so every unrelated verdict woke every
// blocked withdrawal in the deployment — one verdict became a scan plus a provider
// call per blocked row, and the total work grew as blocked × verdicts rather than as
// blocked. `payment_events.blocked_on_deposit_id` is written by the inbox when it
// records the wait, so the wakeup can name its rows instead of searching for them,
// and this runs inside a money settlement's transaction where a table scan is the
// last thing that belongs.
func (t *txn) wakeDeferredWithdrawals(ctx context.Context, depositID string) error {
	if _, err := t.tx.Exec(ctx, `
UPDATE payment_events SET next_attempt_at = $2
WHERE blocked_on_deposit_id = $1::uuid
  AND state = 'failed'
  AND next_attempt_at > $2`, depositID, t.now); err != nil {
		return translateCommitError(err)
	}
	return nil
}

// recordOpsAudit writes an audit row INSIDE a settlement's transaction, with the
// settlement's own outcome filled in.
//
// The caller supplies the action, the actor and the reason — who is doing this and
// why — and this fills in WHAT HAPPENED, because the caller does not know it until
// the transaction is nearly over and an audit row describing an intention is worth
// much less than one describing an effect.
func (t *txn) recordOpsAudit(
	ctx context.Context, cmd billing.DisputeOpsAuditCommand,
	d billing.Dispute, res billing.SettleDisputeResult,
) error {
	if cmd.Action == "" || cmd.DisputeID == "" {
		return billing.ErrInvalidRequest("an ops audit row needs an action and a target")
	}
	if strings.TrimSpace(cmd.Actor) == "" || strings.TrimSpace(cmd.Reason) == "" {
		return billing.ErrInvalidRequest("an ops audit row needs an actor and a reason")
	}
	detail := map[string]any{}
	for k, v := range cmd.Detail {
		detail[k] = v
	}
	detail["to_state"] = string(d.State)
	detail["provider_status"] = d.ProviderStatus
	detail["state_changed"] = res.StateChanged
	detail["debited"] = res.Debited
	detail["debit_deferred"] = res.DebitDeferred
	detail["compensated"] = res.Compensated
	detail["froze_wallet"] = res.FrozeWallet
	detail["thawed_wallet"] = res.ThawedWallet
	if _, err := t.tx.Exec(ctx, `
INSERT INTO billing_ops_audit (action, target_id, actor, reason, detail, created_at, on_behalf_of)
VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		cmd.Action, cmd.DisputeID, cmd.Actor, cmd.Reason,
		mustJSON(detail), t.now, nullIfEmpty(strings.TrimSpace(cmd.OnBehalfOf))); err != nil {
		return translateCommitError(err)
	}
	return nil
}
