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

// ApplyLateEvidence is ADR-0002 §8's correction path.
//
// The whole operation is ONE transaction under the charge advisory lock and the
// wallet lock, and it does four things that must not come apart:
//
//  1. loads the billing-OWNED baseline (AT-37f) — the caller supplies only the
//     assertion, because a caller that could supply `booked_loss` would get the
//     loss booked twice by under-reporting it;
//  2. derives and commits under one read, with the compare-and-set on
//     `version` (AT-37j rule 3) enforced by the UPDATE's own predicate;
//  3. stores the result and its obligations together (AT-37g), so a crash cannot
//     leave an obligation emitted with no result recorded;
//  4. discharges `IssueCustomerCredit` as an LG-18 downward correction against
//     the ORIGINAL lots in the same transaction — a credit obligation that was
//     merely returned to the caller would be a promise nobody kept.
func (s *Store) ApplyLateEvidence(ctx context.Context, cmd billing.LateEvidenceCommand) (billing.LateEvidenceCommandResult, error) {
	ev := cmd.Evidence
	if ev.ChargeEventID == "" || ev.EvidenceID == "" {
		// AT-37g: both halves of the key must be NAMED, not merely equal. An
		// empty evidence id is not a key — every unkeyed result occupies the
		// same slot, so the first books itself and each later one is silently
		// dismissed as its replay.
		return billing.LateEvidenceCommandResult{}, billing.ErrInvalidRequest(
			"late evidence must name both halves of its key (charge_event_id, evidence_id) (AT-37g)")
	}

	var out billing.LateEvidenceCommandResult
	wallet, err := s.withCharge(ctx, ev.ChargeEventID, "",
		func(ctx context.Context, t *txn, existing *billing.Authorization) error {
			if existing == nil {
				return &billing.ProtocolError{
					Code: billingcontract.CodeUnknownAuthorization, Status: 409,
					Message: "no authorization exists for this charge_event_id",
					Rule:    "AZ-16", Alert: billingcontract.AlertPage,
				}
			}
			state, serr := loadCorrectionState(ctx, t, ev.ChargeEventID)
			if serr != nil {
				return serr
			}

			// The committed state the projection returns is discarded on
			// purpose: the durable version of it is the UPDATE below, whose CAS
			// predicate is the enforcement point (AT-37j rule 3). Keeping an
			// in-memory copy as well would give two answers to "what is the
			// current baseline", and the wrong one would be the one that never
			// touched Postgres.
			_, res, outcome := billing.ApplyLateEvidence(state, ev)
			out.Result = res
			out.Outcome = outcome
			if outcome.HTTPStatus != 200 || outcome.Stored {
				// Invalid (422), conflicting (409) or an exact resubmission
				// (200 stored). AT-37j rule 1: a replay changes NOTHING AT ALL —
				// not even a re-assignment of the totals from the stored result,
				// which would rewind a later correction's booked loss and
				// un-book real platform loss with no ReduceBookedLoss effect to
				// account for it.
				return nil
			}

			// AT-37j rule 3, as the UPDATE's own predicate: the commit only
			// lands if the version the result was derived from is still current.
			tag, uerr := t.tx.Exec(ctx, `
UPDATE charge_correction_states SET
  booked_loss = $3::numeric, issued_credit = $4::numeric,
  version = version + 1, updated_at = now()
WHERE charge_event_id = $1 AND version = $2`,
				ev.ChargeEventID, res.StateVersion,
				res.CumulativeLoss.String(), res.CumulativeCredit.String())
			if uerr != nil {
				return translateCommitError(uerr)
			}
			if tag.RowsAffected() != 1 {
				out.Outcome = billing.CorrectionOutcome{
					HTTPStatus: 409, Code: billingcontract.CodeEvidenceConflict,
					Alert:   billingcontract.AlertPage,
					Problem: "the correction state moved after this result was derived (AT-37j); re-read and re-derive",
				}
				return nil
			}

			if err := insertCorrectionRow(ctx, t, ev, res); err != nil {
				return err
			}
			if res.Obligations.IssueCustomerCredit.IsPositive() {
				effectID, cerr := s.dischargeCustomerCredit(ctx, t, ev, res)
				if cerr != nil {
					return cerr
				}
				out.CreditEffectID = effectID
			}
			// AT-37i: the loss classification of a cumulative figure is
			// recorded on the authorization so the platform-loss reports read
			// the CURRENT figure, while the ledger effects stay append-only.
			if _, err := t.tx.Exec(ctx, `
UPDATE credit_authorizations SET
  obligation_realized_loss = $2::numeric,
  obligation_trip_breaker = obligation_trip_breaker OR $3,
  obligation_alert_loss = obligation_alert_loss OR $4,
  updated_at = now()
WHERE charge_event_id = $1`,
				ev.ChargeEventID, res.CumulativeLoss.String(),
				res.Obligations.TripOverageBreaker, res.Obligations.AlertPlatformLoss); err != nil {
				return translateCommitError(err)
			}
			return nil
		})
	if err != nil {
		return billing.LateEvidenceCommandResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

// loadCorrectionState reads the baseline and every already-applied result.
//
// A charge with no baseline row has no settlement to correct — the row is
// written by the CAPTURE that settled it (see upsertCorrectionBaseline) — so a
// correction against a released, cancelled or still-active authorization is
// refused rather than invented. That matches AT-37's scope: late evidence
// revises a SETTLED figure, and after an audited RELEASE the difference is
// platform loss recorded on the attempt, not a customer-facing correction.
func loadCorrectionState(ctx context.Context, t *txn, chargeEventID string) (billing.CorrectionState, error) {
	var (
		st                                               billing.CorrectionState
		rated, charge, ceiling, bookedLoss, issuedCredit string
	)
	err := t.tx.QueryRow(ctx, `
SELECT charge_event_id, execution_id, version,
       settled_rated::text, settled_charge::text, authorized_amount::text,
       booked_loss::text, issued_credit::text
FROM charge_correction_states WHERE charge_event_id = $1 FOR UPDATE`, chargeEventID).Scan(
		&st.ChargeEventID, &st.ExecutionID, &st.Version,
		&rated, &charge, &ceiling, &bookedLoss, &issuedCredit)
	if errors.Is(err, pgx.ErrNoRows) {
		return billing.CorrectionState{}, &billing.ProtocolError{
			Code: billingcontract.CodeEvidenceInvalid, Status: 422,
			Message: "this charge has no settled capture to correct; late evidence after a RELEASE is platform loss, not a customer correction (AT-37)",
			Rule:    "AT-37", Alert: billingcontract.AlertWarn,
		}
	}
	if err != nil {
		return billing.CorrectionState{}, billing.ErrInternal("load correction state", err)
	}
	for _, f := range []struct {
		dst *money.Amount
		src string
	}{
		{&st.SettledRated, rated}, {&st.SettledCharge, charge},
		{&st.AuthorizedAmount, ceiling}, {&st.BookedLoss, bookedLoss},
		{&st.IssuedCredit, issuedCredit},
	} {
		v, perr := money.Parse(f.src)
		if perr != nil {
			return billing.CorrectionState{}, billing.ErrInvariant("AT-37f",
				"correction baseline for "+chargeEventID+" does not parse: "+f.src)
		}
		*f.dst = v
	}

	rows, err := t.tx.Query(ctx, `
SELECT evidence_id, revised_rated::text, state_version,
       cumulative_credit::text, effective_net_payment::text, cumulative_loss::text,
       obligation_record_realized_loss::text, obligation_reduce_booked_loss::text,
       obligation_issue_customer_credit::text,
       obligation_trip_breaker, obligation_alert_platform_loss
FROM charge_corrections WHERE charge_event_id = $1`, chargeEventID)
	if err != nil {
		return billing.CorrectionState{}, billing.ErrInternal("load applied corrections", err)
	}
	defer rows.Close()
	st.Applied = map[string]billing.CorrectionResult{}
	for rows.Next() {
		var (
			r                          billing.CorrectionResult
			revised, credit, net, loss string
			record, reduce, issue      string
		)
		if err := rows.Scan(&r.EvidenceID, &revised, &r.StateVersion,
			&credit, &net, &loss, &record, &reduce, &issue,
			&r.Obligations.TripOverageBreaker, &r.Obligations.AlertPlatformLoss); err != nil {
			return billing.CorrectionState{}, billing.ErrInternal("scan applied correction", err)
		}
		r.ChargeEventID = chargeEventID
		for _, f := range []struct {
			dst *money.Amount
			src string
		}{
			{&r.RevisedRated, revised}, {&r.CumulativeCredit, credit},
			{&r.EffectiveNetPayment, net}, {&r.CumulativeLoss, loss},
			{&r.Obligations.RecordRealizedLoss, record},
			{&r.Obligations.ReduceBookedLoss, reduce},
			{&r.Obligations.IssueCustomerCredit, issue},
		} {
			v, perr := money.Parse(f.src)
			if perr != nil {
				return billing.CorrectionState{}, billing.ErrInvariant("AT-37g",
					"stored correction "+r.EvidenceID+" does not parse: "+f.src)
			}
			*f.dst = v
		}
		st.Applied[r.EvidenceID] = r
	}
	return st, rows.Err()
}

func insertCorrectionRow(ctx context.Context, t *txn, ev billing.LateEvidence, res billing.CorrectionResult) error {
	if _, err := t.tx.Exec(ctx, `
INSERT INTO charge_corrections
  (charge_event_id, evidence_id, execution_id, revised_rated, state_version,
   cumulative_credit, effective_net_payment, cumulative_loss,
   obligation_record_realized_loss, obligation_reduce_booked_loss,
   obligation_issue_customer_credit, obligation_trip_breaker, obligation_alert_platform_loss)
VALUES ($1,$2,$3,$4::numeric,$5,$6::numeric,$7::numeric,$8::numeric,
        $9::numeric,$10::numeric,$11::numeric,$12,$13)`,
		ev.ChargeEventID, ev.EvidenceID, ev.ExecutionID,
		res.RevisedRated.String(), res.StateVersion,
		res.CumulativeCredit.String(), res.EffectiveNetPayment.String(), res.CumulativeLoss.String(),
		res.Obligations.RecordRealizedLoss.String(), res.Obligations.ReduceBookedLoss.String(),
		res.Obligations.IssueCustomerCredit.String(),
		res.Obligations.TripOverageBreaker, res.Obligations.AlertPlatformLoss); err != nil {
		return translateCommitError(err)
	}
	return nil
}

// dischargeCustomerCredit applies LG-18: restore the ORIGINAL lots, in REVERSE
// of the stored allocation order, capped per lot at that lot's uncorrected
// allocation for this charge.
//
// The credit is the DELTA the correction owes (`IssueCustomerCredit`), not the
// cumulative figure, so two successive downward corrections restore what each
// one newly owes rather than the total twice. The cap is cumulative per lot
// (LG-19), which is why `grant_allocations.corrected_amount` is carried on the
// spend rows.
func (s *Store) dischargeCustomerCredit(ctx context.Context, t *txn, ev billing.LateEvidence, res billing.CorrectionResult) (string, error) {
	if t.wallet == nil {
		return "", billing.ErrInvariant("LG-18", "a customer credit needs a wallet to restore into")
	}
	stored, err := loadStoredSpendOrder(ctx, t, ev.ChargeEventID)
	if err != nil {
		return "", err
	}
	unavailable, err := loadUnavailableLots(ctx, t, stored, t.now)
	if err != nil {
		return "", err
	}
	plan, err := billing.PlanDownwardCorrection(stored, unavailable, res.Obligations.IssueCustomerCredit)
	if err != nil {
		return "", err
	}

	effRes, err := t.appendEffect(ctx, effect{
		Type:                billingcontract.EffectChargeCorrectionCred,
		Source:              ev.ChargeEventID + ":" + ev.EvidenceID,
		Amount:              res.Obligations.IssueCustomerCredit,
		LinkedChargeEventID: ev.ChargeEventID,
		Payload: map[string]any{
			"evidence_id":   ev.EvidenceID,
			"revised_rated": ev.RevisedRated.String(),
		},
	})
	if err != nil {
		return "", err
	}
	if effRes.Duplicate {
		return effRes.EffectID, nil
	}

	for i, alloc := range plan {
		if alloc.ToReplacementGrant {
			// LG-14: the original lot is expired, refunded or revoked, so the
			// restoration cannot land on it. A replacement lot is created
			// instead — the customer must not lose money because our correction
			// was late — with its own lifetime and no refund window (LG-14b,
			// LG-14c).
			if cerr := t.createReplacementLot(ctx, replacementLot{
				SourceKey:   "correction:" + ev.ChargeEventID + ":" + ev.EvidenceID + ":" + alloc.GrantID,
				Amount:      alloc.Amount,
				OriginalLot: alloc.GrantID,
				ExpiresAt:   t.now.Add(standardCreditLifetime),
				Provenance: map[string]any{
					"reason":       "LG-14 replacement: the charged lot is no longer available",
					"charge_event": ev.ChargeEventID,
					"evidence_id":  ev.EvidenceID,
					"original_lot": alloc.GrantID,
				},
			}); cerr != nil {
				return "", cerr
			}
		} else if rerr := t.applyAllocation(ctx, "restoration", ev.ChargeEventID+":"+ev.EvidenceID,
			// The ordinal is the plan's own position. LG-18 walks the ORIGINAL
			// spend order in reverse, so this records the order the restoration
			// actually happened in — and it keeps the allocation ordinals unique
			// within the correction, which is what makes any stored order
			// unambiguous.
			billing.Allocation{GrantID: alloc.GrantID, Ordinal: i, Amount: alloc.Amount}); rerr != nil {
			return "", rerr
		}
		// LG-19's cumulative per-lot cap: record what this lot has now had
		// restored for this charge, so a second correction cannot restore it
		// again.
		if _, uerr := t.tx.Exec(ctx, `
UPDATE grant_allocations
SET corrected_amount = corrected_amount + $3::numeric
WHERE kind = 'spend' AND source_id = $1 AND grant_id = $2`,
			ev.ChargeEventID, alloc.GrantID, alloc.Amount.String()); uerr != nil {
			return "", translateCommitError(uerr)
		}
	}
	return effRes.EffectID, nil
}

// standardCreditLifetime is LG-14c's separately-named knob for a REPLACEMENT
// lot: "how long should a substitute lot live?".
//
// It is deliberately distinct from a restitution lifetime (LG-13d's "how long
// should money we are handing back live?") because the two answer different
// questions, and sharing one value means a policy change to either silently
// moves both. LG-14c also requires it to be POSITIVE — a zero lifetime yields a
// lot expiring at `now + 0`, i.e. money handed back already worthless, and the
// ledger identity would hold perfectly while the customer received credit they
// cannot spend.
const standardCreditLifetime = 365 * 24 * time.Hour

// loadStoredSpendOrder reads the ordered (grant_id, amount, already_corrected)
// list the charge actually consumed (LG-18a).
func loadStoredSpendOrder(ctx context.Context, t *txn, chargeEventID string) ([]billing.ChargeAllocation, error) {
	rows, err := t.tx.Query(ctx, `
SELECT grant_id, amount::text, corrected_amount::text
FROM grant_allocations
WHERE kind = 'spend' AND source_id = $1
ORDER BY ordinal`, chargeEventID)
	if err != nil {
		return nil, billing.ErrInternal("load stored spend order", err)
	}
	defer rows.Close()
	var out []billing.ChargeAllocation
	for rows.Next() {
		var a billing.ChargeAllocation
		var amt, corrected string
		if err := rows.Scan(&a.GrantID, &amt, &corrected); err != nil {
			return nil, billing.ErrInternal("scan stored spend allocation", err)
		}
		v, perr := money.Parse(amt)
		if perr != nil {
			return nil, billing.ErrInvariant("LG-18a", "spend allocation "+amt+" does not parse")
		}
		c, cerr := money.Parse(corrected)
		if cerr != nil {
			return nil, billing.ErrInvariant("LG-19", "corrected amount "+corrected+" does not parse")
		}
		a.Amount, a.AlreadyCorrected = v, c
		out = append(out, a)
	}
	return out, rows.Err()
}

// loadUnavailableLots is LG-14a's EXPLICIT availability input.
//
// Which lots are still available is a fact about CURRENT wallet state, so the
// compensation planner cannot resolve "restore the exact revocation" against
// "never restore into an unavailable lot" by inference — it has to be told.
func loadUnavailableLots(ctx context.Context, t *txn, order []billing.ChargeAllocation, now time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	for _, a := range order {
		g, err := scanGrant(t.tx.QueryRow(ctx,
			`SELECT `+grantColumns+` FROM credit_grants WHERE grant_id = $1 FOR UPDATE`, a.GrantID))
		if errors.Is(err, pgx.ErrNoRows) {
			out[a.GrantID] = true
			continue
		}
		if err != nil {
			return nil, billing.ErrInternal("read lot availability", err)
		}
		if !g.Available(now) {
			out[a.GrantID] = true
		}
	}
	return out, nil
}
