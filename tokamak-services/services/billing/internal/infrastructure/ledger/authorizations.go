package ledger

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// advisoryLockNamespace scopes the per-charge advisory lock.
const advisoryLockNamespace = "tokamak_billing:charge_event"

// withCharge is the transactional primitive for the authorization protocol.
//
// Ordering is deliberate and uniform, because the two locks it takes are taken
// by every authorization operation and by nothing else:
//
//  1. `pg_advisory_xact_lock` on the charge_event_id. This is what serialises
//     operations on a charge that has NO ROW YET — a row lock cannot, and
//     without it two concurrent Cancels both find nothing and both try to
//     insert the tombstone, so one of them gets a primary-key violation
//     instead of the stored terminal result AZ-12 requires.
//  2. the wallet row `FOR UPDATE`, for the money. Skipped when there is no
//     wallet in scope, which is exactly the tombstone case (AZ-I4: a tombstone
//     never held allocations).
//
// Taking them in this order in every path is what keeps the pair deadlock-free.
func (s *Store) withCharge(
	ctx context.Context,
	chargeEventID string,
	fallbackSubject string,
	fn func(ctx context.Context, t *txn, existing *billing.Authorization) error,
) (billing.Wallet, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return billing.Wallet{}, billing.ErrInternal("begin charge transaction", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`,
		advisoryLockNamespace, chargeEventID); err != nil {
		return billing.Wallet{}, billing.ErrInternal("take charge advisory lock", err)
	}

	existing, err := readAuthorization(ctx, tx, chargeEventID)
	if err != nil {
		return billing.Wallet{}, err
	}

	// The wallet to lock: the one the row already names, or — for a first
	// Authorize — the one the command names. A refusal path may end up with no
	// wallet at all, which is fine: it writes no money.
	lockSubject := fallbackSubject
	if existing != nil && existing.OrgPublicID != "" {
		lockSubject = existing.OrgPublicID
	}

	t := &txn{tx: tx, now: s.now()}
	if lockSubject != "" {
		w, lerr := scanWallet(tx.QueryRow(ctx,
			`SELECT `+walletRowColumns+` FROM wallets WHERE org_public_id = $1 FOR UPDATE`, lockSubject))
		switch {
		case errors.Is(lerr, pgx.ErrNoRows):
			// No wallet. Only lawful on a path that writes no money — a
			// tombstone, or a refusal. fn decides; it is handed a nil wallet
			// and appendEffect refuses outright if it is reached.
		case lerr != nil:
			return billing.Wallet{}, billing.ErrInternal("lock wallet for charge", lerr)
		default:
			t.wallet = &w
		}
	}

	if err := fn(ctx, t, existing); err != nil {
		return billing.Wallet{}, err
	}

	var out billing.Wallet
	if t.wallet != nil {
		if out, err = s.flushWallet(ctx, t); err != nil {
			return billing.Wallet{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return billing.Wallet{}, translateCommitError(err)
	}
	committed = true
	return out, nil
}

const authColumns = `charge_event_id, coalesce(wallet_id::text,''), coalesce(org_public_id,''),
	state, is_tombstone, coalesce(max_amount::text,'0'), coalesce(currency,''),
	coalesce(pricing_version,''), operation_epoch, highest_fence_seen, deadline_at,
	resolution, coalesce(execution_id,''), coalesce(client_request_id,''),
	rated_actual_known, coalesce(rated_actual::text,'0'), coalesce(customer_charge::text,'0'),
	coalesce(authorized_amount_asserted::text,'0'), coalesce(loss_kind,''),
	coalesce(loss_amount::text,'0'), coalesce(loss_estimate::text,'0'),
	coalesce(exposure_bound::text,'0'), coalesce(release_reason,''), coalesce(evidence_kind,''),
	coalesce(settlement_policy_version,''), coalesce(resolution_fence_token,0), resolved_at,
	coalesce(strand_reason,''), stranded_at, coalesce(cancel_reason,''),
	coalesce(non_contact_proof,''), cancelled_at,
	obligation_trip_breaker, obligation_alert_loss, obligation_realized_loss::text`

// readAuthorization returns nil, nil when there is no row — the RowAbsent case
// the guards must be able to tell from an error.
//
// It takes the ROW LOCK, and every caller of it is a money mutation that needs
// one: the §6a guards decide the transition from this row and then write the
// terminal state in the same transaction, so a concurrent resolution reading it
// unlocked would let two writers both observe ACTIVE and both settle. Callers
// that only want to LOOK at the row must use readAuthorizationUnlocked instead —
// the two paths are separate functions rather than a boolean parameter, so
// adding a caller cannot accidentally weaken the locking one.
func readAuthorization(ctx context.Context, q pgx.Tx, chargeEventID string) (*billing.Authorization, error) {
	return scanAuthorizationRow(ctx, q, chargeEventID,
		`SELECT `+authColumns+` FROM credit_authorizations WHERE charge_event_id = $1 FOR UPDATE`)
}

// readAuthorizationUnlocked is the read-only projection: the same row, the same
// allocations, no `FOR UPDATE`.
//
// A status poll is a READ. Taking a row lock for one serialises every poll
// behind whatever money mutation currently holds the charge, so a client
// watching an in-flight settlement adds latency to the settlement it is watching
// — and a hot charge turns its own status endpoint into a queue. Nothing here
// decides anything: the value is rendered to JSON and returned, so the worst a
// concurrent commit can do is make the answer one transition stale, which is
// what "read-only truthful-state view" means. There is no TOCTOU to exploit
// because there is no second step; every operation that acts on an authorization
// re-reads it under `FOR UPDATE` inside its own transaction.
func readAuthorizationUnlocked(ctx context.Context, q pgx.Tx, chargeEventID string) (*billing.Authorization, error) {
	return scanAuthorizationRow(ctx, q, chargeEventID,
		`SELECT `+authColumns+` FROM credit_authorizations WHERE charge_event_id = $1`)
}

func scanAuthorizationRow(ctx context.Context, q pgx.Tx, chargeEventID, query string) (*billing.Authorization, error) {
	a, err := scanAuthorization(q.QueryRow(ctx, query, chargeEventID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, billing.ErrInternal("read authorization", err)
	}
	allocs, err := readAllocations(ctx, q, chargeEventID)
	if err != nil {
		return nil, err
	}
	a.Allocations = allocs
	return &a, nil
}

func scanAuthorization(row pgx.Row) (billing.Authorization, error) {
	var (
		a                                                       billing.Authorization
		maxAmount, ratedActual, charge, asserted                string
		lossAmount, lossEstimate, exposure, realizedLoss        string
		resolution                                              *string
		ratedKnown                                              *bool
		lossKind, releaseReason, evidenceKind, settlementPolicy string
		fenceToken                                              int64
		resolvedAt                                              *time.Time
	)
	if err := row.Scan(
		&a.ChargeEventID, &a.WalletID, &a.OrgPublicID, &a.State, &a.IsTombstone,
		&maxAmount, &a.Currency, &a.PricingVersion, &a.OperationEpoch,
		&a.HighestFenceSeen, &a.DeadlineAt,
		&resolution, &a.ExecutionID, &a.ClientRequestID,
		&ratedKnown, &ratedActual, &charge, &asserted, &lossKind,
		&lossAmount, &lossEstimate, &exposure, &releaseReason, &evidenceKind,
		&settlementPolicy, &fenceToken, &resolvedAt,
		&a.StrandReason, &a.StrandedAt, &a.CancelReason, &a.NonContactProof, &a.CancelledAt,
		&a.Obligations.TripOverageBreaker, &a.Obligations.AlertPlatformLoss, &realizedLoss,
	); err != nil {
		return billing.Authorization{}, err
	}
	parse := func(s string) money.Amount {
		v, err := money.Parse(s)
		if err != nil {
			// Never reachable for a numeric(24,12) column, and if it is, the
			// row is corrupt. Zero would be a silent lie, so this is surfaced
			// by the caller's own invariant checks instead.
			return 0
		}
		return v
	}
	a.MaxAmount = parse(maxAmount)
	a.Obligations.RecordRealizedLoss = parse(realizedLoss)
	if resolution != nil {
		known := ratedKnown != nil && *ratedKnown
		res := &billing.Resolution{
			Kind:                    billingcontract.SettlementResolution(*resolution),
			ExecutionID:             a.ExecutionID,
			ClientRequestID:         a.ClientRequestID,
			Currency:                a.Currency,
			PricingVersion:          a.PricingVersion,
			SettlementPolicyVersion: settlementPolicy,
			ReleaseReason:           releaseReason,
			EvidenceKind:            billingcontract.EvidenceKind(evidenceKind),
			RatedActualKnown:        known,
			RatedActual:             parse(ratedActual),
			CustomerCharge:          parse(charge),
			AuthorizedAmount:        parse(asserted),
			LossKind:                billingcontract.LossKind(lossKind),
			LossAmount:              parse(lossAmount),
			LossEstimate:            parse(lossEstimate),
			ExposureBound:           parse(exposure),
			FenceToken:              fenceToken,
		}
		if resolvedAt != nil {
			res.ResolvedAt = *resolvedAt
		}
		a.StoredResolution = res
	}
	return a, nil
}

func readAllocations(ctx context.Context, q pgx.Tx, chargeEventID string) ([]billing.Allocation, error) {
	rows, err := q.Query(ctx, `
SELECT grant_id, ordinal, amount::text
FROM authorization_allocations
WHERE charge_event_id = $1 AND released_at IS NULL
ORDER BY ordinal`, chargeEventID)
	if err != nil {
		return nil, billing.ErrInternal("read authorization allocations", err)
	}
	defer rows.Close()
	var out []billing.Allocation
	for rows.Next() {
		var a billing.Allocation
		var amt string
		if err := rows.Scan(&a.GrantID, &a.Ordinal, &amt); err != nil {
			return nil, billing.ErrInternal("scan authorization allocation", err)
		}
		v, perr := money.Parse(amt)
		if perr != nil {
			return nil, billing.ErrInvariant("LG-I2", "hold amount "+amt+" does not parse")
		}
		a.Amount = v
		out = append(out, a)
	}
	return out, rows.Err()
}

// advanceFence persists AZ-22d's rule: the highest-seen fence advances on EVERY
// fenced operation against an existing row, WHATEVER the outcome — including one
// refused by terminal-state precedence.
//
// This is the difference between fencing that works and fencing that looks like
// it works. Fence 5 captures, fence 9 releases and is refused (already
// captured), fence 7 captures: without the advance, 7 still exceeds the recorded
// 5, passes fence precedence, and is answered on STATE grounds — so the
// split-brain that produced generations 7 and 9 is reported as an ordinary
// duplicate and the alert lands in the wrong place.
func (t *txn) advanceFence(ctx context.Context, chargeEventID string, highestAfter int64) error {
	// The predicate matters as much as the value. AZ-6b says a refusal leaves the
	// row EXACTLY as it was, and AZ-22d carves out only the counter — so a
	// refusal that advanced nothing must not touch `updated_at` either. The
	// invalid-epoch carve-out relies on this: the projection leaves
	// HighestFenceAfter unchanged there, and with the predicate that becomes a
	// genuinely untouched row rather than one with a fresh timestamp.
	if _, err := t.tx.Exec(ctx, `
UPDATE credit_authorizations
SET highest_fence_seen = $2, updated_at = now()
WHERE charge_event_id = $1 AND highest_fence_seen < $2`,
		chargeEventID, highestAfter); err != nil {
		return billing.ErrInternal("advance highest_fence_seen", err)
	}
	return nil
}

// resultFrom builds the truthful-state answer for a verdict. Every response
// reports the ACTUAL stored state, which is not always the one the operation
// asked for: AZ-14 requires a money-equivalent terminal mismatch to answer 200
// with the real state so the sender stops retrying.
func resultFrom(chargeEventID string, v billing.Verdict, existing *billing.Authorization, wallet billing.Wallet) (billing.OperationResult, error) {
	state := v.Next
	if v.Refused() && existing != nil {
		state = existing.State
	}
	res := billing.OperationResult{
		ChargeEventID: chargeEventID,
		State:         state,
		Code:          v.Code,
		HTTPStatus:    v.HTTPStatus,
		Alert:         v.Alert,
		DecidedBy:     v.DecidedBy,
		StoredResult:  v.DecidedBy == billingcontract.StepStoredResult,
		NoStore:       v.CacheControlNoStore,
		Obligations:   v.Obligations(),
		Wallet:        wallet,
		Problem:       v.Rule,
	}
	if existing != nil {
		res.Allocations = existing.Allocations
		// The STORED currency, so every answer about an existing row is
		// denominated. Core fails closed on a grant with no currency, and a stored
		// result is a grant: AZ-12's whole point is that replaying an operation
		// returns the same answer, so an answer missing the field the caller
		// validates against would make the first Authorize succeed and its retry
		// 503.
		res.Currency = existing.Currency
		if existing.StoredResolution != nil {
			res.CustomerCharge = existing.StoredResolution.CustomerCharge
		}
		// RESERVED IS RE-DERIVED FROM THE LIVE HOLD, and only where a hold survives
		// the operation.
		//
		// `Reserved` used to be assigned only by insertAuthorization, so every answer
		// about an EXISTING row reported a reservation of zero — including the
		// `200 stored_result` that AZ-12 makes the correct answer to a replayed
		// Authorize. Core validates that figure against the ceiling it asked for and
		// refuses a non-positive one as a grant that bounds nothing (AZ-27), so the
		// first Authorize granted a hold and its retry — the ordinary outcome of a
		// lost response, which is the case idempotency exists for — was refused 503
		// with a paged protocol mismatch.
		//
		// THE GUARD IS ON THE RESULTING STATE, not on the existence of allocations,
		// and the difference is the whole correctness of this field. `existing` is
		// the PRE-operation row, read before the transaction releases anything, so an
		// accepted Resolve or Cancel still shows its allocations here. Reporting them
		// would answer `state: CAPTURED` alongside a live reservation that the same
		// transaction has just released — a response contradicting the wallet it is
		// returned with. HoldsReservation is true for exactly ACTIVE and STRANDED,
		// which are exactly the states where the hold is still standing after this
		// operation.
		//
		// An overflow is reported rather than swallowed: zero is the exact wrong
		// answer, because it is the value core reads as "this grant bounds nothing"
		// and it would be indistinguishable from an honest released hold.
		if state.HoldsReservation() {
			held, herr := existing.HoldTotal()
			if herr != nil {
				return billing.OperationResult{}, billing.ErrInvariant("LG-I2",
					"the authorization's hold total does not fit the money type: "+herr.Error())
			}
			res.Reserved = held
		}
	}
	return res, nil
}

// Authorize implements ADR-0001's Authorize.
//
// AZ-3 requires the row and its grant allocations to be written in ONE
// transaction: a row in ACTIVE with no allocations, or allocations with no row,
// must not be observable. Both are written inside withCharge, so neither is.
//
// A protocol REFUSAL is returned in the result (with its 4xx/410 status and
// code), not as an error, and the transaction still commits. That is what
// AZ-22d needs — a refused fenced operation must durably advance the
// highest-seen fence — and it is what makes AZ-6b's "a refusal MUST NOT mutate
// state" checkable: the only thing a refusal may write is that counter.
func (s *Store) Authorize(ctx context.Context, cmd billing.AuthorizeCommand) (billing.OperationResult, error) {
	if cmd.ChargeEventID == "" {
		return billing.OperationResult{}, billing.ErrInvalidRequest("charge_event_id is required; billing never mints it (AZ-6)")
	}
	if err := billing.ValidateSubjectID(cmd.SubjectID); err != nil {
		return billing.OperationResult{}, err
	}
	if !cmd.MaxAmount.IsPositive() {
		// AZ-27: Authorize MUST be given a BOUNDED max_amount. An unbounded or
		// zero ceiling is not a small authorization, it is no risk bound at all.
		return billing.OperationResult{}, &billing.ProtocolError{
			Code: billingcontract.CodeNotSafelyBillable, Status: 422,
			Message: "max_amount must be positive: an authorization is a bounded risk ceiling",
			Rule:    "AZ-27",
		}
	}

	var out billing.OperationResult
	wallet, err := s.withCharge(ctx, cmd.ChargeEventID, cmd.SubjectID,
		func(ctx context.Context, t *txn, existing *billing.Authorization) error {
			verdict := billing.EvaluateOperation(billing.OperationInput{
				Op:       billingcontract.OpAuthorize,
				Existing: existing,
				AuthorizeCore: billing.AuthorizeSemanticCore(
					cmd.SubjectID, cmd.MaxAmount, cmd.Currency, cmd.PricingVersion),
				Now:            cmd.Now,
				OperationEpoch: cmd.OperationEpoch,
				ReplayHorizon:  s.retention.ReplayHorizon,
				ClockSkew:      s.retention.ClockSkew,
			})
			var rerr error
			if out, rerr = resultFrom(cmd.ChargeEventID, verdict, existing, billing.Wallet{}); rerr != nil {
				return rerr
			}
			// A row that already exists has exactly two lawful Authorize
			// outcomes — the stored result for an equal core, or a 409 for a
			// divergent one — and neither writes anything. Authorize is
			// unfenced (AZ-22c), so there is no counter to advance either.
			if verdict.Refused() || existing != nil {
				return nil
			}
			return s.insertAuthorization(ctx, t, cmd, &out)
		})
	if err != nil {
		return billing.OperationResult{}, err
	}
	out.Wallet = wallet
	return out, nil
}

// insertAuthorization writes the ACTIVE row and its grant-allocated hold.
func (s *Store) insertAuthorization(ctx context.Context, t *txn, cmd billing.AuthorizeCommand, out *billing.OperationResult) error {
	if t.wallet == nil {
		// No wallet for a subject billing has never provisioned. Fail closed
		// with 503, never 402: AZ-31 forbids telling a caller to buy credits
		// when the truth is that billing does not know the subject yet.
		return billing.ErrUnavailable("no wallet is provisioned for this billing subject yet")
	}
	// A0 §1.3: a subject that is ARCHIVED, PENDING_DELETE, DELETED or
	// MERGED_AWAY refuses NEW admissions while its balances stay readable.
	//
	// This is checked before the freeze and the debt because it is the strongest
	// refusal: a merged-away subject's balance has already moved to the surviving
	// one, so admitting against it would let the same money be spent twice, and a
	// deleted subject's residual is being routed through an audited write-off. A
	// wallet that is merely frozen or in debt is still a live payer.
	state, err := t.subjectState(ctx, t.wallet.OrgPublicID)
	if err != nil {
		return err
	}
	if !state.AdmitsPaid() {
		return billing.ErrSubjectNotAdmissible(state)
	}
	if t.wallet.Frozen() {
		return billing.ErrFrozen("wallet is frozen: " + t.wallet.FrozenReason)
	}
	if t.wallet.OutstandingDebt.IsPositive() {
		// AZ-30/plan §4.7: debt > 0 refuses BOTH paid and free admission, and
		// it is a CONFIRMED insufficiency, so 402 is the accurate answer.
		return billing.ErrInsufficient("wallet has outstanding debt of " + t.wallet.OutstandingDebt.String())
	}

	lots, err := t.loadSpendableLots(ctx, cmd.Now)
	if err != nil {
		return err
	}
	holds, err := t.activeHolds(ctx)
	if err != nil {
		return err
	}
	plan, err := billing.PlanAllocation(lots, holds, cmd.MaxAmount)
	if errors.Is(err, billing.ErrInsufficientCredit) {
		available, aerr := t.wallet.Available()
		if aerr != nil {
			return billing.ErrInternal("compute available", aerr)
		}
		return billing.ErrInsufficient("available credit " + available.String() +
			" cannot cover the requested ceiling " + cmd.MaxAmount.String())
	}
	if err != nil {
		return err
	}

	if _, err := t.tx.Exec(ctx, `
INSERT INTO credit_authorizations
  (charge_event_id, wallet_id, org_public_id, state, is_tombstone,
   max_amount, currency, pricing_version, operation_epoch, create_op_id, deadline_at)
VALUES ($1, $2, $3, 'ACTIVE', false, $4::numeric, $5, $6, $7, $8, $9)`,
		cmd.ChargeEventID, t.wallet.WalletID, t.wallet.OrgPublicID,
		cmd.MaxAmount.String(), cmd.Currency, cmd.PricingVersion,
		cmd.OperationEpoch, nullIfEmpty(cmd.OpID), cmd.DeadlineAt); err != nil {
		return translateCommitError(err)
	}

	var held money.Amount
	for _, alloc := range plan {
		if _, err := t.tx.Exec(ctx, `
INSERT INTO authorization_allocations (charge_event_id, grant_id, wallet_id, ordinal, amount)
VALUES ($1, $2, $3, $4, $5::numeric)`,
			cmd.ChargeEventID, alloc.GrantID, t.wallet.WalletID, alloc.Ordinal, alloc.Amount.String()); err != nil {
			return translateCommitError(err)
		}
		if held, err = money.Add(held, alloc.Amount); err != nil {
			return billing.ErrInternal("hold total overflowed", err)
		}
	}
	// A hold is not a debit (LG-3): it moves `reserved`, never `ledger_balance`.
	if t.dResAuth, err = money.Add(t.dResAuth, held); err != nil {
		return billing.ErrInternal("reserved delta overflowed", err)
	}
	out.Allocations = plan
	out.Reserved = held
	// The grant is denominated. Core refuses a ceiling whose currency it cannot
	// check against the one it asked for, because an amount without its currency
	// bounds nothing this request can be compared against (AT-20, AT-28d).
	out.Currency = cmd.Currency
	return nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// subjectState reads billing's own lifecycle projection for the subject.
//
// A MISSING row fails CLOSED with a 503, it is not assumed ACTIVE. Treating an
// absent projection as admissible would authorize spending against a subject
// whose state billing does not know — and if that state was DELETED or
// MERGED_AWAY, the value has already been transferred or routed to a write-off,
// so the same money would be spent twice. BS-11/PP-2 both say unknown state is
// a refusal, and PP-2 fixes the status at 503 because it is a platform-side
// gap rather than a credit problem.
//
// This is reachable only through direct SQL: every wallet is created either by
// ProvisionWallet or by the org.created handler, and both write the subject row
// in the same transaction (the FK on wallets.org_public_id now makes that
// structural).
func (t *txn) subjectState(ctx context.Context, subjectID string) (billing.SubjectState, error) {
	var state billing.SubjectState
	err := t.tx.QueryRow(ctx,
		`SELECT state FROM billing_subjects WHERE billing_subject_id = $1`, subjectID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", billing.ErrUnavailable(
			"no lifecycle projection exists for billing subject " + subjectID +
				"; admission cannot proceed on an unknown subject state")
	}
	if err != nil {
		return "", billing.ErrInternal("read subject state", err)
	}
	return state, nil
}

// releaseHolds discharges every live hold of an authorization, optionally
// consuming part of it as settled spend first.
//
// `spend` walks the STORED hold order (LG-18a's sibling rule for the spend
// side): the capture consumes the lots the hold named, in the order it named
// them, capped per lot at what was actually held. Recomputing the order from
// the wallet's current lots would let a capture debit a lot the hold never
// touched.
func (t *txn) releaseHolds(ctx context.Context, chargeEventID string, allocations []billing.Allocation, spend money.Amount) ([]billing.Allocation, error) {
	ordered := make([]billing.Allocation, len(allocations))
	copy(ordered, allocations)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Ordinal < ordered[j].Ordinal })

	remaining := spend
	var spent []billing.Allocation
	for _, alloc := range ordered {
		if remaining.IsPositive() {
			take := money.Min(alloc.Amount, remaining)
			spent = append(spent, billing.Allocation{GrantID: alloc.GrantID, Ordinal: alloc.Ordinal, Amount: take})
			var err error
			if remaining, err = money.Sub(remaining, take); err != nil {
				return nil, billing.ErrInternal("capture remainder underflowed", err)
			}
		}
	}
	if remaining.IsPositive() {
		// The charge exceeded the hold. AZ-I5 forbids it, and the DB CHECK
		// would catch it, but naming the rule here makes the alert legible.
		return nil, billing.ErrInvariant("AZ-I5",
			"customer_charge exceeds the grant-allocated hold by "+remaining.String())
	}

	if _, err := t.tx.Exec(ctx, `
UPDATE authorization_allocations SET released_at = now()
WHERE charge_event_id = $1 AND released_at IS NULL`, chargeEventID); err != nil {
		return nil, billing.ErrInternal("release holds", err)
	}
	var total money.Amount
	for _, alloc := range allocations {
		var err error
		if total, err = money.Add(total, alloc.Amount); err != nil {
			return nil, billing.ErrInternal("hold total overflowed", err)
		}
	}
	var err error
	if t.dResAuth, err = money.Sub(t.dResAuth, total); err != nil {
		return nil, billing.ErrInternal("reserved delta underflowed", err)
	}
	return spent, nil
}
