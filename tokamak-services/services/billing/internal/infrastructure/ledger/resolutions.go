package ledger

import (
	"context"

	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// Resolve implements Capture and Release. One method, because AT-19c gives the
// two ONE envelope shape and AZ-20g makes the resolution KIND part of the
// compared semantic core — two methods would be two places to keep the guard
// order, the fence handling and the terminal write in step.
//
// AZ-4 requires Capture to be one transaction that writes the terminal state,
// the charge effect, the grant spend allocations AND the release of the residual
// hold. Partial capture is not observable, so all four happen inside withCharge.
//
// A protocol refusal comes back in the result rather than as an error, and the
// transaction still commits — see Authorize's doc. For a resolution that matters
// twice over: AZ-22d requires a REFUSED fenced operation to durably advance the
// highest-seen fence, so a rollback would lose exactly the evidence that a later
// finalizer generation existed.
func (s *Store) Resolve(ctx context.Context, cmd billing.ResolveCommand) (billing.OperationResult, error) {
	if cmd.ChargeEventID == "" {
		return billing.OperationResult{}, billing.ErrInvalidRequest("charge_event_id is required")
	}
	op := billingcontract.OpCapture
	if cmd.Resolution.Kind == billingcontract.ResolutionRelease {
		op = billingcontract.OpRelease
	}

	var out billing.OperationResult
	wallet, err := s.withCharge(ctx, cmd.ChargeEventID, "",
		func(ctx context.Context, t *txn, existing *billing.Authorization) error {
			res := cmd.Resolution
			verdict := billing.EvaluateOperation(billing.OperationInput{
				Op:             op,
				Existing:       existing,
				Incoming:       &res,
				Now:            cmd.Now,
				OperationEpoch: cmd.OperationEpoch,
				ReplayHorizon:  s.retention.ReplayHorizon,
				ClockSkew:      s.retention.ClockSkew,
				IncomingFence:  res.FenceToken,
			})
			var rerr error
			if out, rerr = resultFrom(cmd.ChargeEventID, verdict, existing, billing.Wallet{}); rerr != nil {
				return rerr
			}

			// AZ-22d: advance the counter on every fenced operation against an
			// existing row, whatever the outcome. The two carve-outs are an
			// absent row (there is no authorization for a generation counter to
			// belong to) and an invalid operation_epoch (rejected before any
			// state is read) — the projection encodes both in
			// HighestFenceAfter, so this is an unconditional write of whatever
			// it decided.
			if existing != nil {
				if err := t.advanceFence(ctx, cmd.ChargeEventID, verdict.HighestFenceAfter); err != nil {
					return err
				}
			}
			if verdict.Refused() || existing == nil {
				return nil
			}
			if verdict.DecidedBy == billingcontract.StepStoredResult {
				// An equal retry against a terminal row. AZ-12: return the
				// stored result and move no money a second time.
				return nil
			}
			// The 200 cells of ADR-0001 §2a that are NOT applications: `Release`
			// over `CANCELLED` and `Cancel` over `RELEASED` answer 200 with the
			// ACTUAL stored state (AZ-14) precisely so the sender stops
			// retrying, and they must move nothing. Only ACTIVE and STRANDED are
			// resolvable — and both are, without special-casing either, because
			// AT-32a requires a recovery to produce the identical settlement
			// against either.
			if !existing.State.HoldsReservation() {
				return nil
			}

			// Cross-checks against the STORED authorization. The projection
			// validates the envelope against ITSELF — its money guard compares
			// `customer_charge` to the ASSERTED `authorized_amount` — so nothing
			// upstream has compared the envelope to the authorization it claims
			// to settle.
			//
			// `refuse` clears the obligations. That matters: the projection may
			// legitimately have returned a breaker trip and a realized loss
			// computed against the ASSERTED ceiling, and returning those for a
			// settlement that is being refused would book a loss and trip a
			// pricing breaker for money that never moved (AT-28e's obligations
			// are things the caller MUST discharge).
			refuse := func(code, problem string) error {
				out.Code = code
				out.HTTPStatus = 409
				out.Alert = billingcontract.AlertPage
				out.State = existing.State
				out.Problem = problem
				out.Obligations = billing.Obligations{}
				out.CustomerCharge = money.Zero
				return nil
			}
			// AZ-28/AZ-I5 against the STORED ceiling, checked FIRST so its
			// specific code is not masked by the ceiling-mismatch check below —
			// an envelope that both overstates the ceiling and overcharges is
			// primarily an overcharge, and that is the code the breaker keys on.
			if res.CustomerCharge > existing.MaxAmount {
				return refuse(billingcontract.CodeCaptureExceedsAuthorized,
					"AZ-28: customer_charge "+res.CustomerCharge.String()+
						" exceeds the authorized ceiling "+existing.MaxAmount.String())
			}
			// AT-12 freezes the ceiling on the attempt at admission, so an
			// envelope asserting a different one is describing a different
			// authorization.
			if res.AuthorizedAmount != existing.MaxAmount {
				return refuse(billingcontract.CodeCaptureConflict,
					"AZ-28: the resolution asserts authorized_amount "+
						res.AuthorizedAmount.String()+" but the authorization carries "+
						existing.MaxAmount.String())
			}
			// The UNIT and the PRICE BOOK. An authorization for 10 USD at
			// pricing-v1 must not be settled by an envelope asserting 10 EUR at
			// pricing-v2: the amounts would compare fine and the customer would
			// be debited in the wrong currency at a price nobody authorized.
			// Both are part of the authorization's own semantic core (§6), so a
			// mismatch is a different authorization, not a different retry.
			if res.Currency != existing.Currency {
				return refuse(billingcontract.CodeCaptureConflict,
					"AZ-28: the resolution asserts currency "+res.Currency+
						" but the authorization is in "+existing.Currency)
			}
			if res.PricingVersion != existing.PricingVersion {
				return refuse(billingcontract.CodeCaptureConflict,
					"AZ-28: the resolution asserts pricing_version "+res.PricingVersion+
						" but the authorization was admitted under "+existing.PricingVersion)
			}
			// A hold can only be settled with the wallet locked: releaseHolds
			// moves `reserved`, and without the lock that movement is lost.
			// withCharge tolerates a nil wallet for the tombstone path, so the
			// money paths assert it rather than assume it.
			if t.wallet == nil {
				return billing.ErrInvariant("LG-3",
					"resolving "+cmd.ChargeEventID+" requires its wallet to be locked")
			}

			if op == billingcontract.OpCapture {
				return s.applyCapture(ctx, t, cmd, existing, verdict, &out)
			}
			return s.applyRelease(ctx, t, cmd, existing, verdict, &out)
		})
	if err != nil {
		return billing.OperationResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

// applyCapture writes the CAPTURED terminal state, the charge effect, the spend
// allocations and the residual-hold release.
func (s *Store) applyCapture(
	ctx context.Context, t *txn, cmd billing.ResolveCommand,
	existing *billing.Authorization, verdict billing.Verdict, out *billing.OperationResult,
) error {
	if t.wallet == nil {
		return billing.ErrInvariant("AZ-I2", "captured authorization has no wallet to charge")
	}
	res := cmd.Resolution
	// A zero-charge CAPTURE is REFUSED, and the caller is told to use RELEASE.
	//
	// Two rules meet here. AZ-I2 makes CAPTURED and "exactly one primary charge
	// effect" equivalent; LG-7a forbids a zero-amount effect, because one breaks
	// the one-effect-per-economic-event basis of reconciliation. A genuinely free
	// interaction IS lawful under AT-28d — a provider can authoritatively report
	// zero cost — so it needs a representation, and an earlier version of this
	// code chose CAPTURED-with-no-effect, reading AZ-I2 as "one effect iff
	// charge > 0".
	//
	// That was the wrong call: code cannot narrow a normative invariant, and
	// effect-based reconciliation would then see a settled charge with no
	// economic event. The canonical representation already exists — a RELEASE
	// with rated_actual_known, rated_actual 0 and loss_kind NONE is exactly
	// "the provider told us this cost nothing", is lawful under AT-28d, and
	// keeps AZ-I3's "zero charge effects" literally true. So this refuses and
	// names the alternative rather than inventing a third state.
	if !res.CustomerCharge.IsPositive() {
		out.Code = billingcontract.CodeNoncanonicalPayload
		out.HTTPStatus = 422
		out.Alert = billingcontract.AlertPage
		out.State = existing.State
		out.Problem = "AZ-I2: a CAPTURE of zero has no charge effect to be equivalent to; " +
			"a free interaction resolves as RELEASE with rated_actual_known, rated_actual 0 and loss_kind NONE"
		out.Obligations = billing.Obligations{}
		return nil
	}
	spent, err := t.releaseHolds(ctx, cmd.ChargeEventID, existing.Allocations, res.CustomerCharge)
	if err != nil {
		return err
	}

	if res.CustomerCharge.IsPositive() {
		neg, nerr := res.CustomerCharge.Neg()
		if nerr != nil {
			return billing.ErrInternal("negate customer charge", nerr)
		}
		effRes, eerr := t.appendEffect(ctx, effect{
			Type:                billingcontract.EffectSpendCapture,
			Source:              cmd.ChargeEventID,
			Amount:              neg,
			LinkedChargeEventID: cmd.ChargeEventID,
			Payload: map[string]any{
				"execution_id":    res.ExecutionID,
				"pricing_version": res.PricingVersion,
				"rated_actual":    res.RatedActual.String(),
			},
		})
		if eerr != nil {
			return eerr
		}
		if effRes.Duplicate {
			// The row was ACTIVE or STRANDED (the caller checked) yet a charge
			// effect for this charge_event_id already exists. AZ-I2 makes
			// CAPTURED and "exactly one charge effect" equivalent, so this is a
			// state that should be unreachable: it means a previous capture wrote
			// its effect without reaching its terminal state. Continuing would
			// allocate the spend a second time against lots the first capture had
			// already consumed, so it fails closed and names the invariant.
			return billing.ErrInvariant("AZ-I2",
				"a charge effect already exists for "+cmd.ChargeEventID+
					" while the authorization is still resolvable")
		}
		// LG-18a: the charge persists the ORDERED list of (grant_id, amount) it
		// actually consumed, and the correction walks that stored list in
		// reverse. Recomputing the order later is wrong — expiry, refunds,
		// revocations and later deposits all change what LG-10 would return
		// today.
		for _, alloc := range spent {
			if err := t.applyAllocation(ctx, "spend", cmd.ChargeEventID, alloc); err != nil {
				return err
			}
		}
		if t.dSpend, err = money.Add(t.dSpend, res.CustomerCharge); err != nil {
			return billing.ErrInternal("settled spend delta overflowed", err)
		}
	}

	if err := s.writeTerminal(ctx, t, cmd, verdict, billingcontract.AuthorizationCaptured); err != nil {
		return err
	}
	// AT-37f: the correction baseline is billing-OWNED state, written here from
	// the settlement's own immutable figures. A caller that could supply it
	// later would get its loss booked twice by under-reporting the prior.
	if err := s.upsertCorrectionBaseline(ctx, t, cmd.ChargeEventID, existing.MaxAmount, res); err != nil {
		return err
	}
	out.CustomerCharge = res.CustomerCharge
	out.Allocations = spent
	return nil
}

// applyRelease writes the RELEASED terminal state and frees the hold. It writes
// NO charge effect (AZ-I3).
func (s *Store) applyRelease(
	ctx context.Context, t *txn, cmd billing.ResolveCommand,
	existing *billing.Authorization, verdict billing.Verdict, out *billing.OperationResult,
) error {
	if t.wallet == nil {
		return billing.ErrInvariant("LG-3",
			"releasing "+cmd.ChargeEventID+" requires its wallet to be locked")
	}
	if _, err := t.releaseHolds(ctx, cmd.ChargeEventID, existing.Allocations, money.Zero); err != nil {
		return err
	}
	if err := s.writeTerminal(ctx, t, cmd, verdict, billingcontract.AuthorizationReleased); err != nil {
		return err
	}
	out.CustomerCharge = money.Zero
	return nil
}

// writeTerminal persists the terminal state, the whole stored resolution and the
// obligations, under a state guard.
//
// The `state IN ('ACTIVE','STRANDED')` predicate is the last line of defence for
// AZ-I9 (first terminal wins, and the terminal is then immutable): even if a
// guard were bypassed, a second resolution matches zero rows rather than
// overwriting a settled one. AT-32a is why both states are accepted and neither
// is special-cased — STRANDED is ACTIVE with an alarm attached, so every
// recovery MUST produce the identical settlement against either, and a recovery
// correct only against ACTIVE fails intermittently under exactly the load that
// makes the reaper fire.
func (s *Store) writeTerminal(
	ctx context.Context, t *txn, cmd billing.ResolveCommand,
	verdict billing.Verdict, state billingcontract.AuthorizationState,
) error {
	res := cmd.Resolution
	obligations := verdict.Obligations()
	// AT-28: EXACTLY ONE loss amount is stored, and the other two are NULL.
	//
	// Writing all three unconditionally made `loss_amount` and `loss_estimate`
	// non-NULL zeros on every resolution — so a reader could not tell "no
	// estimate" from "an estimate of zero", which is precisely the collapse of
	// tagged meanings AT-27 forbids. The schema now REQUIRES the inactive ones
	// to be NULL, so this projects them.
	lossAmount := activeLossColumn(res.LossKind, billingcontract.LossRealized, res.LossAmount)
	lossEstimate := activeLossColumn(res.LossKind, billingcontract.LossEstimated, res.LossEstimate)
	exposureBound := activeLossColumn(res.LossKind, billingcontract.LossExposureOnly, res.ExposureBound)

	tag, err := t.tx.Exec(ctx, `
UPDATE credit_authorizations SET
  state = $2, resolution = $3, resolved_at = $4, resolution_fence_token = $5,
  execution_id = $6, client_request_id = nullif($7,''),
  rated_actual_known = $8, rated_actual = $9::numeric, customer_charge = $10::numeric,
  authorized_amount_asserted = $11::numeric,
  loss_kind = $12, loss_amount = $13::numeric, loss_estimate = $14::numeric,
  exposure_bound = $15::numeric,
  release_reason = nullif($16,''), evidence_kind = $17,
  settlement_policy_version = $18,
  obligation_trip_breaker = $19, obligation_alert_loss = $20,
  obligation_realized_loss = $21::numeric,
  resolution_operation_epoch = $22, resolution_occurred_at = $23,
  updated_at = now()
WHERE charge_event_id = $1 AND state IN ('ACTIVE','STRANDED')`,
		cmd.ChargeEventID, string(state), string(res.Kind), cmd.Now, res.FenceToken,
		res.ExecutionID, res.ClientRequestID,
		res.RatedActualKnown, res.RatedActual.String(), res.CustomerCharge.String(),
		res.AuthorizedAmount.String(),
		string(res.LossKind), lossAmount, lossEstimate, exposureBound,
		res.ReleaseReason, string(res.EvidenceKind), res.SettlementPolicyVersion,
		obligations.TripOverageBreaker, obligations.AlertPlatformLoss,
		obligations.RecordRealizedLoss.String(),
		cmd.OperationEpoch, res.OccurredAt)
	if err != nil {
		return translateCommitError(err)
	}
	if tag.RowsAffected() != 1 {
		return billing.ErrInvariant("AZ-I9",
			"the authorization was no longer resolvable when the terminal write ran")
	}
	return nil
}

// upsertCorrectionBaseline records the settlement figures every later
// correction derives from (AT-37f), and re-asserts that the baseline itself
// obeyed AT-28d — a wrong baseline makes every direction computed from it
// meaningless, and the check costs one comparison.
//
// ON CONFLICT DO NOTHING rather than an update: the baseline is the SETTLEMENT's
// figures and the settlement is immutable (AT-38), so a second write would only
// ever be a replay.
func (s *Store) upsertCorrectionBaseline(
	ctx context.Context, t *txn, chargeEventID string,
	ceiling money.Amount, res billing.Resolution,
) error {
	capped := money.Min(res.RatedActual, ceiling)
	if res.CustomerCharge != capped {
		return billing.ErrInvariant("AT-28d",
			"customer_charge "+res.CustomerCharge.String()+
				" is not min(rated_actual, authorized_amount) = "+capped.String())
	}
	// AT-37f: `booked_loss` is part of the baseline — it is the cumulative loss
	// "by the settlement PLUS every earlier correction", so it starts at what
	// the settlement itself booked, not at zero.
	//
	// Starting it at zero was a real defect and a quiet one: the first downward
	// revision of a CAPPED capture would compute a positive loss delta and
	// RE-BOOK the loss the settlement had already recorded, instead of emitting
	// the ReduceBookedLoss that AT-37e requires. The figure is DERIVED here
	// rather than copied from `loss_amount`, because AT-28d already pins
	// `customer_charge = min(rated, ceiling)` on a capture, which makes
	// `rated - charge` exactly the realized excess — and a derived figure cannot
	// disagree with the equation the same transaction just validated.
	bookedLoss, err := money.Sub(res.RatedActual, res.CustomerCharge)
	if err != nil {
		return billing.ErrInternal("settlement loss arithmetic overflowed", err)
	}
	bookedLoss = money.Max(money.Zero, bookedLoss)

	// No ON CONFLICT. There is no legitimate replay here: an equal terminal
	// retry returns at the stored-result step long before applyCapture runs, and
	// the charge advisory lock serialises everything else. So a conflict means a
	// baseline for this charge already exists from a DIFFERENT settlement —
	// exactly the state that would make every later correction derive its
	// customer credit and its booked-loss delta from the wrong figures. Silently
	// keeping the older one is the worst of the three options.
	if _, err := t.tx.Exec(ctx, `
INSERT INTO charge_correction_states
  (charge_event_id, execution_id, settled_rated, settled_charge, authorized_amount, booked_loss)
VALUES ($1, $2, $3::numeric, $4::numeric, $5::numeric, $6::numeric)`,
		chargeEventID, res.ExecutionID,
		res.RatedActual.String(), res.CustomerCharge.String(), ceiling.String(),
		bookedLoss.String()); err != nil {
		return translateCommitError(err)
	}
	return nil
}

// activeLossColumn returns the amount when `kind` is the one that owns this
// column, and NULL otherwise — so AT-28's "exactly one non-NULL" is produced
// rather than merely hoped for.
func activeLossColumn(kind, owner billingcontract.LossKind, amount money.Amount) any {
	if kind != owner {
		return nil
	}
	return amount.String()
}

// Cancel implements ADR-0001's Cancel, including the TOMBSTONE of AZ-7.
//
// AZ-7: Cancel on a charge_event_id with NO existing row MUST atomically insert
// a row in terminal state CANCELLED with is_tombstone = true, and MUST NOT
// return 404. That is what makes cancel a COMPLETE compensation for "I sent an
// Authorize and never learned its outcome" — without it, a Cancel that races
// ahead of its Authorize leaves nothing behind and the delayed Authorize creates
// a live hold for an attempt core has already abandoned.
func (s *Store) Cancel(ctx context.Context, cmd billing.CancelCommand) (billing.OperationResult, error) {
	if cmd.ChargeEventID == "" {
		return billing.OperationResult{}, billing.ErrInvalidRequest("charge_event_id is required")
	}
	if cmd.CancelReason == "" {
		return billing.OperationResult{}, billing.ErrInvalidRequest("cancel_reason is required")
	}
	if cmd.NonContactProof == "" {
		// AZ-10: Cancel MUST carry non_contact_proof. Billing records the
		// assertion verbatim for audit; it does not and cannot verify it, which
		// is exactly why its ABSENCE has to be refused — an unattributed cancel
		// is a free request nobody can account for.
		return billing.OperationResult{}, &billing.ProtocolError{
			Code: billing.CodeInvalidRequest, Status: 422,
			Message: "non_contact_proof is required on a cancel (AZ-10)",
			Rule:    "AZ-10", Alert: billingcontract.AlertWarn,
		}
	}

	var out billing.OperationResult
	wallet, err := s.withCharge(ctx, cmd.ChargeEventID, "",
		func(ctx context.Context, t *txn, existing *billing.Authorization) error {
			verdict := billing.EvaluateOperation(billing.OperationInput{
				Op:             billingcontract.OpCancel,
				Existing:       existing,
				Now:            cmd.Now,
				OperationEpoch: cmd.OperationEpoch,
				ReplayHorizon:  s.retention.ReplayHorizon,
				ClockSkew:      s.retention.ClockSkew,
			})
			var rerr error
			if out, rerr = resultFrom(cmd.ChargeEventID, verdict, existing, billing.Wallet{}); rerr != nil {
				return rerr
			}
			if verdict.Refused() {
				return nil
			}
			if existing == nil {
				return s.insertTombstone(ctx, t, cmd)
			}
			if verdict.Next != billingcontract.AuthorizationCancelled || existing.State == billingcontract.AuthorizationCancelled {
				// A money-equivalent terminal mismatch (AZ-14): the row is
				// already RELEASED or already CANCELLED. Answer 200 with the
				// ACTUAL state so the sender stops retrying, and change nothing.
				return nil
			}
			// ACTIVE -> CANCELLED. The hold is freed and no effect is written
			// (AZ-5, AZ-I4).
			if _, err := t.releaseHolds(ctx, cmd.ChargeEventID, existing.Allocations, money.Zero); err != nil {
				return err
			}
			tag, err := t.tx.Exec(ctx, `
UPDATE credit_authorizations SET
  state = 'CANCELLED', cancel_reason = $2, non_contact_proof = $3,
  cancelled_at = $4, updated_at = now()
WHERE charge_event_id = $1 AND state = 'ACTIVE'`,
				cmd.ChargeEventID, cmd.CancelReason, cmd.NonContactProof, cmd.Now)
			if err != nil {
				return translateCommitError(err)
			}
			if tag.RowsAffected() != 1 {
				return billing.ErrInvariant("AZ-I9", "the authorization was no longer cancellable")
			}
			return nil
		})
	if err != nil {
		return billing.OperationResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

// insertTombstone creates the AZ-7 terminal CANCELLED row. It carries no wallet,
// no ceiling and no allocations, which is AZ-I4's "is_tombstone implies no
// allocations were ever held" made structural rather than checked.
func (s *Store) insertTombstone(ctx context.Context, t *txn, cmd billing.CancelCommand) error {
	if _, err := t.tx.Exec(ctx, `
INSERT INTO credit_authorizations
  (charge_event_id, state, is_tombstone, operation_epoch, create_op_id,
   cancel_reason, non_contact_proof, cancelled_at)
VALUES ($1, 'CANCELLED', true, $2, $3, $4, $5, $6)`,
		cmd.ChargeEventID, cmd.OperationEpoch, nullIfEmpty(cmd.OpID),
		cmd.CancelReason, cmd.NonContactProof, cmd.Now); err != nil {
		return translateCommitError(err)
	}
	return nil
}

// Strand marks an ACTIVE hold as STRANDED. The hold is deliberately RETAINED.
//
// AZ-1: STRANDED MUST NOT be treated as terminal by any reconciliation, sweep or
// report — it is ACTIVE with an alarm attached. AZ-9 is the other half: a
// stranded hold may only be resolved by Capture or by an audited,
// evidence-policy-backed Release, never by Cancel, which is the enforcement
// point for "deadline expiry is operational, never financial".
func (s *Store) Strand(ctx context.Context, cmd billing.StrandCommand) (billing.OperationResult, error) {
	if cmd.ChargeEventID == "" {
		return billing.OperationResult{}, billing.ErrInvalidRequest("charge_event_id is required")
	}
	if cmd.StrandReason == "" {
		return billing.OperationResult{}, billing.ErrInvalidRequest("strand_reason is required")
	}
	var out billing.OperationResult
	wallet, err := s.withCharge(ctx, cmd.ChargeEventID, "",
		func(ctx context.Context, t *txn, existing *billing.Authorization) error {
			verdict := billing.EvaluateOperation(billing.OperationInput{
				Op:             billingcontract.OpStrand,
				Existing:       existing,
				Now:            cmd.Now,
				OperationEpoch: cmd.OperationEpoch,
				ReplayHorizon:  s.retention.ReplayHorizon,
				ClockSkew:      s.retention.ClockSkew,
			})
			var rerr error
			if out, rerr = resultFrom(cmd.ChargeEventID, verdict, existing, billing.Wallet{}); rerr != nil {
				return rerr
			}
			if verdict.Refused() || existing == nil {
				return nil
			}
			if existing.State != billingcontract.AuthorizationActive {
				// Already STRANDED (200 stored) or terminal (refused above).
				return nil
			}
			tag, err := t.tx.Exec(ctx, `
UPDATE credit_authorizations SET
  state = 'STRANDED', strand_reason = $2, stranded_at = $3, updated_at = now()
WHERE charge_event_id = $1 AND state = 'ACTIVE'`,
				cmd.ChargeEventID, cmd.StrandReason, cmd.Now)
			if err != nil {
				return translateCommitError(err)
			}
			if tag.RowsAffected() != 1 {
				return billing.ErrInvariant("AZ-I9", "the authorization was no longer strandable")
			}
			return nil
		})
	if err != nil {
		return billing.OperationResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

// ReadAuthorization is the read-only accessor behind the plain GET status
// handler.
//
// It takes NO row lock. It used to call readAuthorization, whose `FOR UPDATE`
// exists for the money mutations, so every status poll queued behind whatever
// resolution currently held that charge — the endpoint an operator or a core
// coordinator hits precisely BECAUSE a settlement is in flight was the one that
// blocked on it.
//
// REPEATABLE READ replaces what the lock was incidentally providing. The read is
// two statements (the row, then its allocations), and under READ COMMITTED they
// would see two different instants — so a settlement committing between them
// could return a CAPTURED row still showing its holds unreleased, a state that
// never existed. A repeatable-read snapshot makes both statements observe one
// instant without claiming the row from anybody. It is also declared READ ONLY,
// so this path cannot acquire a write lock even by mistake.
func (s *Store) ReadAuthorization(ctx context.Context, chargeEventID string) (*billing.Authorization, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, billing.ErrInternal("begin read", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return readAuthorizationUnlocked(ctx, tx, chargeEventID)
}
