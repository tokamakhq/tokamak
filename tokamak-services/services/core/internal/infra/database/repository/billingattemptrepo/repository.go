// Package billingattemptrepo implements the ADR-0002 attempt ports for
// PostgreSQL.
//
// Every state write here is a CONDITIONAL update whose WHERE clause carries the
// precondition, and the row count is the answer. That shape is the whole design:
// an unconditional `UPDATE ... SET state = ...` would let a retry reopen a
// terminal attempt, and a read-then-write would race a concurrent reaper. The
// database's own triggers enforce the same rules a second
// time, where no writer — including a repair command or a future finalizer — can
// route around them.
package billingattemptrepo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/contract/billingcontract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/transaction"
)

// PostgresRepository implements both attempt ports. They are separate
// interfaces in the domain (different write shapes) and one implementation here
// (one table family, one transaction).
type PostgresRepository struct {
	db *transaction.Database
}

var (
	_ billingattempt.Repository         = (*PostgresRepository)(nil)
	_ billingattempt.ProviderRepository = (*PostgresRepository)(nil)
)

// NewPostgresRepository binds the repository to the transaction-aware database
// handle, so every method joins the caller's ambient transaction when there is
// one. That is what makes AT-6 achievable: the attempt insert and the usage-limit
// reservation are one commit.
func NewPostgresRepository(db *transaction.Database) *PostgresRepository {
	return &PostgresRepository{db: db}
}

func (r *PostgresRepository) conn(ctx context.Context) *gorm.DB {
	return r.db.GetTx(ctx).WithContext(ctx)
}

// inTransaction reports whether ctx carries an open transaction.
//
// GetTx returns the ambient handle when there is one and the BASE handle
// otherwise, so comparing against the base is what distinguishes them. It
// matters for AppendProvider, whose FOR UPDATE lock is only meaningful inside a
// transaction — outside one it is taken and released by the same statement.
func (r *PostgresRepository) inTransaction(ctx context.Context) bool {
	return r.db.GetTx(ctx) != r.db.GetTx(context.Background())
}

// Insert commits the attempt row.
func (r *PostgresRepository) Insert(ctx context.Context, a *billingattempt.Attempt) error {
	if a == nil {
		return fmt.Errorf("billingattemptrepo: nil attempt")
	}
	if err := a.Validate(); err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeValidation,
			"billing attempt is not well formed",
			err,
			"9f1c53a8-4d7e-4a02-8b16-2c95e7d4f831")
	}
	// AT-6: a row is born pre-admission. Checked here as well as by the database
	// trigger so the caller gets a readable error rather than a constraint name.
	if !billingattempt.IsBornState(a.State) {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeValidation,
			fmt.Sprintf("an attempt is born CREATED or LIMIT_RESERVED, not %s (AT-6)", a.State),
			nil,
			"3b7d92e1-6c48-4f05-a9d3-71e2c8b45f60")
	}

	row := dbschema.DtoEBillingAttempt(a)
	if err := r.conn(ctx).Create(&row).Error; err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to insert billing attempt",
			err,
			"c48e1f07-95b2-4d6a-83c1-0fa7b62d95e4")
	}
	return nil
}

// Get reads one attempt.
func (r *PostgresRepository) Get(ctx context.Context, executionID uuid.UUID) (*billingattempt.Attempt, error) {
	var row dbschema.BillingAttempt
	err := r.conn(ctx).Where("execution_id = ?", executionID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, billingattempt.ErrNotFound
	}
	if err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to read billing attempt",
			err,
			"7a29d5c3-8e14-4b70-9f6d-25c1e8a43b09")
	}
	out := row.EtoD()
	return &out, nil
}

// Apply performs one conditional transition.
//
// Zero rows matched is NOT treated as an error on its own: the three reasons a
// conditional update can miss need three different responses, and only a re-read
// can tell them apart.
//
//   - The row is already at the target: idempotent success. This is what makes
//     every saga step safely retryable — a coordinator that crashed after
//     committing tx3 restarts, finds DISPATCHING already set, and continues.
//   - The row is in some other state: ErrStateConflict. The caller's view of the
//     world is wrong and it must not proceed.
//   - The fence token no longer matches: ErrFenceLost. The holder MUST abort
//     rather than retry under its old token (AT-24).
//
// Collapsing them into one error would make the first case — the common one —
// look like a failure, and a coordinator that treated a successful retry as a
// failure would compensate an attempt that had already moved on.
func (r *PostgresRepository) Apply(ctx context.Context, t billingattempt.Transition) (billingattempt.TransitionOutcome, error) {
	if err := t.Validate(); err != nil {
		return "", err
	}

	fromStates := make([]string, 0, len(t.From))
	for _, s := range t.From {
		fromStates = append(fromStates, string(s))
	}

	updates := map[string]any{
		"state":            string(t.To),
		"state_changed_at": gorm.Expr("now()"),
		"updated_at":       gorm.Expr("now()"),
	}
	if t.AuthorizedAmount != nil {
		updates["authorized_amount"] = *t.AuthorizedAmount
	}
	if t.StaleAfter != nil {
		updates["stale_after"] = *t.StaleAfter
	}
	if t.EvidenceWindowUntil != nil {
		updates["evidence_window_until"] = *t.EvidenceWindowUntil
	}
	if t.ProviderFirstContactAt != nil {
		updates["provider_first_contact_at"] = *t.ProviderFirstContactAt
	}
	if t.LastError != "" {
		updates["last_error"] = t.LastError
	}
	if t.ClearCompensation {
		updates["compensation_attempts"] = 0
		updates["compensation_next_at"] = nil
	}
	if t.SetStrandPending {
		updates["strand_pending"] = true
	}
	if t.CompensationNextAt != nil {
		updates["compensation_next_at"] = *t.CompensationNextAt
	}
	if t.SetFenceToken != nil {
		// AT-19a: the fence is raised in the SAME statement whose predicate checks
		// the held one, so the claim and the commit are one compare-and-set with no
		// window between them.
		updates["settlement_fence_token"] = *t.SetFenceToken
		// The lease goes with the token. A SETTLED attempt is terminal and
		// unclaimable (AT-23b), so leaving a live owner and lease on it would leave a
		// dead reservation on a row nothing can ever claim — visible in every
		// operator query about stuck leases, and meaningless.
		updates["settlement_owner"] = nil
		updates["settlement_lease_until"] = nil
	}

	q := r.conn(ctx).
		Model(&dbschema.BillingAttempt{}).
		Where("execution_id = ? AND state IN ?", t.ExecutionID, fromStates)
	if t.HeldFenceToken != nil {
		// AT-24: every subsequent write by a fence holder carries its token.
		q = q.Where("settlement_fence_token = ?", *t.HeldFenceToken)
	}
	if t.RequireNoCompensationClaim {
		// The compensation claim's whole purpose. A reaper that holds a claim may
		// already have released this attempt's hold, so a transition that leads to a
		// provider call MUST NOT win against it.
		q = q.Where("compensation_claimed_at IS NULL")
	}

	res := q.Updates(updates)
	if res.Error != nil {
		return "", platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			fmt.Sprintf("failed to transition billing attempt to %s", t.To),
			res.Error,
			"1d63b8f4-7a25-4c91-b0e8-96f2d5c14a73")
	}
	if res.RowsAffected > 0 {
		return billingattempt.OutcomeApplied, nil
	}

	// Nothing matched. Re-read to find out why.
	current, err := r.Get(ctx, t.ExecutionID)
	if err != nil {
		return "", err
	}

	// A claimed attempt is refused explicitly, before the state and fence
	// classification, so the caller gets the reason rather than a bare conflict:
	// the compensation owns this attempt and its hold may already be gone.
	if t.RequireNoCompensationClaim && current.CompensationClaimed() {
		// BOTH sentinels. It is a state conflict — the caller's view is wrong — and it
		// is specifically a claim conflict, which a dispatcher must answer by standing
		// down rather than by compensating an attempt the claim-holder owns.
		return "", fmt.Errorf("%w: %w: attempt %s is claimed for compensation by %s",
			billingattempt.ErrStateConflict, billingattempt.ErrCompensationClaimed,
			t.ExecutionID, ownerOf(current))
	}

	// FENCE FIRST, then state. The order is not cosmetic.
	//
	// A fenced-out worker MUST abort without retrying (AT-24), and reporting
	// "already at target" invites the opposite: the caller reads it as success and
	// carries on issuing writes under a token it no longer holds. That is reachable
	// here — the re-read is a second statement, so between the failed UPDATE and it
	// the winning worker can have moved the row to exactly this target, and a
	// state-first check would then answer AlreadyAtTarget to a worker whose real
	// problem is that it lost the lease.
	//
	// ADR-0001 AZ-22a settles the same question the same way one layer up, and for
	// the same reason: evaluate authority before content, because a writer with no
	// authority has not said anything worth comparing.
	if t.HeldFenceToken != nil && current.SettlementFenceToken != *t.HeldFenceToken {
		return "", fmt.Errorf("%w: attempt %s is at fence %d, this worker holds %d",
			billingattempt.ErrFenceLost, t.ExecutionID,
			current.SettlementFenceToken, *t.HeldFenceToken)
	}
	if current.State == t.To {
		return billingattempt.OutcomeAlreadyAtTarget, nil
	}
	return "", fmt.Errorf("%w: attempt %s is %s, the transition to %s allows only %v",
		billingattempt.ErrStateConflict, t.ExecutionID, current.State, t.To, t.From)
}

// ClaimFence is the AT-23 takeover, as one conditional update.
//
// The predicate is the ADR's verbatim: a claimable state, an expired or absent
// lease, and a strictly higher token. SETTLING is in the claimable set because
// it is the state a worker occupies while doing out-of-process provider work and
// therefore the one most likely to be interrupted — excluding it made K11
// unrecoverable, with the attempt sitting in SETTLING forever, a dead owner, and
// the customer's credit held (AT-23a).
func (r *PostgresRepository) ClaimFence(ctx context.Context, c billingattempt.FenceClaim) (bool, error) {
	if err := c.Validate(); err != nil {
		return false, err
	}

	claimable := make([]string, 0, 4)
	for _, s := range billingcontract.FenceClaimableStates() {
		claimable = append(claimable, string(s))
	}

	res := r.conn(ctx).
		Model(&dbschema.BillingAttempt{}).
		Where("execution_id = ?", c.ExecutionID).
		Where("state IN ?", claimable).
		Where("(settlement_lease_until IS NULL OR settlement_lease_until < ?)", c.Now).
		Where("settlement_fence_token < ?", c.NewToken).
		Updates(map[string]any{
			"settlement_fence_token": c.NewToken,
			"settlement_owner":       c.OwnerID,
			"settlement_lease_until": c.LeaseUntil,
			"updated_at":             gorm.Expr("now()"),
		})
	if res.Error != nil {
		return false, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to claim the settlement fence",
			res.Error,
			"5e8c1a97-3f64-4b20-8d75-c1e93b47f206")
	}
	return res.RowsAffected > 0, nil
}

// ClaimForCompensation atomically claims pre-dispatch attempts and returns them.
//
// ONE STATEMENT, and it must be one statement. The claim is what excludes a
// concurrent dispatcher, so it has to be durable before the caller issues any
// external cancel — a select-then-claim would reopen the very window the claim
// closes. `UPDATE ... RETURNING` gives claim-and-read atomically, which a GORM
// query chain cannot express, so this is raw SQL.
//
// Three predicates carry the safety:
//
//   - state IN (CREATED, LIMIT_RESERVED, ADMITTED) — exactly the states where
//     non-contact is STRUCTURAL and CANCELLED is reachable (AT-8). Saying "not
//     terminal" instead would include DISPATCHING, and cancelling one of those is
//     the money leak the whole state exists to prevent.
//   - created_at < now - MinAge — a younger attempt is a LIVE request. Its
//     compensation_next_at is NULL, so without this floor the reaper would claim
//     every in-flight admission, cancel its hold, and leave the handler about to
//     dispatch to a provider with nothing reserved.
//   - the lease is free — either never claimed, or claimed by a worker whose lease
//     has expired, which is how a crashed compensator is taken over rather than
//     leaving the attempt stuck forever.
func (r *PostgresRepository) ClaimForCompensation(ctx context.Context, c billingattempt.CompensationClaim) ([]billingattempt.Attempt, error) {
	if err := c.Validate(); err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeValidation,
			"invalid compensation claim",
			err,
			"5a30f7c8-1b46-4d29-9e07-c8b512746af3")
	}
	limit := c.Limit
	if limit <= 0 {
		limit = 100
	}

	var rows []dbschema.BillingAttempt
	err := r.conn(ctx).Raw(`
		WITH claimable AS (
		    SELECT execution_id
		    FROM billing_attempts
		    WHERE state IN ('CREATED', 'LIMIT_RESERVED', 'ADMITTED')
		      AND created_at < ?
		      AND (compensation_next_at IS NULL OR compensation_next_at <= ?)
		    ORDER BY created_at ASC
		    LIMIT ?
		    FOR UPDATE SKIP LOCKED
		)
		UPDATE billing_attempts a
		   SET compensation_claimed_at = COALESCE(a.compensation_claimed_at, ?),
		       compensation_owner      = ?,
		       compensation_next_at    = ?,
		       updated_at              = now()
		  FROM claimable
		 WHERE a.execution_id = claimable.execution_id
		RETURNING a.*`,
		c.Now.Add(-c.MinAge), // created_at floor
		c.Now,                // lease free
		limit,
		c.Now,              // claimed_at, first claim only
		c.OwnerID,          //
		c.Now.Add(c.Lease), // the new lease
	).Scan(&rows).Error
	if err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to claim attempts for compensation",
			err,
			"b7f24d19-8c53-4e06-a2b8-40d15e9c7f3a")
	}
	return toDomain(rows), nil
}

// ClaimOneForCompensation claims ONE named attempt and returns it.
//
// ONE STATEMENT, for the same reason ClaimForCompensation is one: the claim is
// what excludes a concurrent dispatcher, so it has to be durable before the
// caller issues any external cancel. A read-then-claim would reopen the window it
// exists to close.
//
// The predicate is only the state, and deliberately so:
//
//   - state IN (CREATED, LIMIT_RESERVED, ADMITTED) — the states where non-contact
//     is STRUCTURAL and CANCELLED is reachable (AT-8). It is also the mutual
//     exclusion: Apply's dispatch predicate is
//     `state = ADMITTED AND compensation_claimed_at IS NULL`, so Postgres's row
//     lock serialises the two and exactly one can win. Claim first and the
//     dispatcher matches zero rows because the claim is set; dispatch first and
//     this matches zero rows because the state moved.
//   - NO age floor. That floor belongs to the batch claim, which speculatively
//     picks rows that MIGHT be abandoned; here the caller already owns the
//     attempt and there is no live third party to race.
//   - NO lease-free requirement. The claim is write-once, so a second claimer
//     cannot un-claim it, and two compensators running the same idempotent cancels
//     is harmless. The owner is only recorded when none exists, so re-claiming
//     never erases the identity of a worker stuck mid-compensation.
//
// A zero-row update is not a failure: it is the answer "not claimable", and the
// row is re-read so the caller can decide what the durable state owes.
func (r *PostgresRepository) ClaimOneForCompensation(
	ctx context.Context,
	executionID uuid.UUID,
	c billingattempt.AttemptClaim,
) (*billingattempt.Attempt, bool, error) {
	if err := c.Validate(); err != nil {
		return nil, false, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeValidation,
			"invalid single-attempt compensation claim",
			err,
			"6d4a17c9-53b2-4e08-91f7-8c20e5b3d746")
	}

	var rows []dbschema.BillingAttempt
	err := r.conn(ctx).Raw(`
		UPDATE billing_attempts
		   SET compensation_claimed_at = COALESCE(compensation_claimed_at, ?),
		       compensation_owner      = COALESCE(compensation_owner, ?),
		       compensation_next_at    = ?,
		       updated_at              = now()
		 WHERE execution_id = ?
		   AND state IN ('CREATED', 'LIMIT_RESERVED', 'ADMITTED')
		RETURNING *`,
		c.Now, c.OwnerID, c.Now.Add(c.Lease), executionID,
	).Scan(&rows).Error
	if err != nil {
		return nil, false, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to claim an attempt for compensation",
			err,
			"a92f5b71-4c68-4d03-b5e9-27013a8cf64d")
	}
	if len(rows) == 1 {
		out := rows[0].EtoD()
		return &out, true, nil
	}

	// Not claimable. The state moved, or the row is gone.
	current, err := r.Get(ctx, executionID)
	if err != nil {
		return nil, false, err
	}
	return current, false, nil
}

// ClaimStrandRetries claims UNCERTAIN attempts whose Strand billing never
// acknowledged.
//
// MinAge is deliberately NOT applied here. Unlike a pre-dispatch attempt, an
// UNCERTAIN row with strand_pending is not ambiguous: the local transition has
// already committed, so there is no live handler to race, and the sooner billing
// learns the hold is stranded the sooner it carries the alarm AZ-1 requires.
func (r *PostgresRepository) ClaimStrandRetries(ctx context.Context, c billingattempt.CompensationClaim) ([]billingattempt.Attempt, error) {
	if err := c.Validate(); err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeValidation,
			"invalid strand-retry claim",
			err,
			"9c14e0b5-6a37-4f82-b1d9-402e75c8a36f")
	}
	limit := c.Limit
	if limit <= 0 {
		limit = 100
	}

	var rows []dbschema.BillingAttempt
	err := r.conn(ctx).Raw(`
		WITH claimable AS (
		    SELECT execution_id
		    FROM billing_attempts
		    WHERE strand_pending
		      AND state = 'UNCERTAIN'
		      AND (compensation_next_at IS NULL OR compensation_next_at <= ?)
		    ORDER BY compensation_next_at ASC NULLS FIRST
		    LIMIT ?
		    FOR UPDATE SKIP LOCKED
		)
		UPDATE billing_attempts a
		   SET compensation_owner   = ?,
		       compensation_next_at = ?,
		       updated_at           = now()
		  FROM claimable
		 WHERE a.execution_id = claimable.execution_id
		RETURNING a.*`,
		c.Now, limit, c.OwnerID, c.Now.Add(c.Lease),
	).Scan(&rows).Error
	if err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to claim strand retries",
			err,
			"3f82d915-7c40-4ba6-98e1-6d27058bc4a1")
	}
	return toDomain(rows), nil
}

// DischargeStrandObligation clears strand_pending once billing acknowledges.
func (r *PostgresRepository) DischargeStrandObligation(ctx context.Context, executionID uuid.UUID) error {
	res := r.conn(ctx).
		Model(&dbschema.BillingAttempt{}).
		Where("execution_id = ?", executionID).
		Updates(map[string]any{
			"strand_pending":       false,
			"compensation_next_at": nil,
			"updated_at":           gorm.Expr("now()"),
		})
	if res.Error != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to discharge the strand obligation",
			res.Error,
			"7e04a2c6-9b58-4137-82fd-15c3e07b94da")
	}
	if res.RowsAffected == 0 {
		return billingattempt.ErrNotFound
	}
	return nil
}

// ListStale returns post-dispatch attempts past their AT-9 deadline.
//
// UNCERTAIN is excluded: it is already stranded and carrying an alert, and
// re-stranding it would raise a second alarm for one hold. SETTLING is excluded
// because its recovery is a fence takeover by the next finalizer, not an outside
// write (AT-23a, K11) — a reaper writing to a row a fence holder owns is the
// second unfenced writer AT-I11 excludes.
func (r *PostgresRepository) ListStale(ctx context.Context, now time.Time, limit int) ([]billingattempt.Attempt, error) {
	if limit <= 0 {
		limit = 100
	}
	staleable := []string{
		string(billingcontract.AttemptDispatching),
		string(billingcontract.AttemptProviderAccepted),
	}

	var rows []dbschema.BillingAttempt
	err := r.conn(ctx).
		Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
		Where("state IN ?", staleable).
		Where("stale_after IS NOT NULL AND stale_after <= ?", now).
		Order("stale_after ASC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to list stale billing attempts",
			err,
			"e2a95c48-1b73-4d6f-90c5-8fd37b129e04")
	}
	return toDomain(rows), nil
}

// ListFinalizable returns the attempts a fenced finalizer may resolve (AT-23b
// minus DISPATCHING — see the port's doc for why that state is excluded).
//
// NO ROW LOCK, and that is the difference from ListStale. This is a CANDIDATE
// read: the finalizer claims each row with ClaimFence, which is its own
// conditional update, so holding a lock across the whole batch would serialise
// every finalizer in the fleet on one pass for no gain. ListStale locks because
// the reaper acts on the rows it read inside the same transaction.
//
// Rows whose settlement lease is still live are filtered out: another finalizer
// owns them, ClaimFence would refuse them, and returning them would make every
// pass look like a batch of failures.
//
// AND ROWS WHOSE REQUEST MAY STILL BE RUNNING ARE FILTERED OUT, which is the
// predicate that makes this a finalizer rather than a race — see the port's doc.
// PROVIDER_ACCEPTED is the normal state of a live streaming request, and it holds
// no lease, so without `stale_after` this query returned every in-flight request in
// the fleet for the finalizer to fence out.
func (r *PostgresRepository) ListFinalizable(ctx context.Context, now time.Time, limit int) ([]billingattempt.Attempt, error) {
	if limit <= 0 {
		limit = 100
	}
	finalizable := make([]string, 0, len(billingcontract.FenceClaimableStates()))
	for _, s := range billingcontract.FenceClaimableStates() {
		// The contract's claimable set is the source, minus the one state that has no
		// SETTLED edge. Deriving it rather than restating it means a change to
		// FenceClaimableStates cannot leave this query behind.
		if s == billingcontract.AttemptDispatching {
			continue
		}
		finalizable = append(finalizable, string(s))
	}

	var rows []dbschema.BillingAttempt
	err := r.conn(ctx).
		Where("state IN ?", finalizable).
		Where("settlement_lease_until IS NULL OR settlement_lease_until < ?", now).
		// UNCERTAIN OR PAST ITS STALE_AFTER. An UNCERTAIN attempt was stranded, so
		// nothing is coming back for it and it is claimable immediately; a
		// PROVIDER_ACCEPTED or SETTLING one may be a request that is still streaming,
		// and `stale_after` is the instant past which it cannot legitimately be.
		//
		// The NULL case is deliberately EXCLUDED rather than defaulted. MarkDispatching
		// always writes stale_after on the DISPATCHING edge, so a post-dispatch row
		// without one is a C0 invariant violation; treating it as claimable would race
		// live handlers, which is the failure this predicate exists to prevent.
		Where("state = ? OR (stale_after IS NOT NULL AND stale_after <= ?)",
			string(billingcontract.AttemptUncertain), now).
		// OLDEST FIRST, by the instant the row entered its current state. Each one is
		// a customer's credit held on the billing side, so the queue is drained in
		// the order the money was reserved rather than in the order rows happen to
		// sort.
		Order("state_changed_at ASC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to list finalizable billing attempts",
			err,
			"3f8b16c0-4d2a-4b57-9e11-0c7a5d938e62")
	}
	return toDomain(rows), nil
}

// CountUncertain reports the UNCERTAIN backlog (AT-11).
//
// It is served by idx_billing_attempts_uncertain, which is partial on
// state = 'UNCERTAIN' — so this is a scan of live work rather than of the whole
// table, and it stays cheap on a table whose steady state is almost entirely
// SETTLED rows.
func (r *PostgresRepository) CountUncertain(ctx context.Context) (int64, error) {
	var n int64
	err := r.conn(ctx).
		Model(&dbschema.BillingAttempt{}).
		Where("state = ?", string(billingcontract.AttemptUncertain)).
		Count(&n).Error
	if err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to count uncertain billing attempts",
			err,
			"8f52d3b1-06a7-4e94-bc28-741e0ad596f3")
	}
	return n, nil
}

// CountUnfinished counts attempts that have not reached a terminal state.
//
// It answers one question for a switched-off loop: is there durable billing work
// outstanding? An operator who turns TOKAMAK_BILLING_JOBS_ENABLED off while
// nonterminal attempts exist would otherwise strand the holds that the
// CREDIT_AUTHORIZED ones carry, because the reaper that compensates them stops
// running. Production being disabled is not a reason to disable recovery.
//
// Terminal is SETTLED or CANCELLED (billingcontract.AttemptState.IsTerminal).
// UNCERTAIN is deliberately counted as unfinished: it still owes a single final
// resolution within its evidence window (AT-34), and its hold is stranded until
// it gets one.
//
// WHY THREE QUERIES INSTEAD OF ONE `state NOT IN ('SETTLED','CANCELLED')`. No
// index serves that predicate. Every state index on this table is PARTIAL on a
// specific non-terminal set, so the negated form has to be answered by a
// sequential scan of a table whose steady state is almost entirely SETTLED rows —
// paid on every boot that has the loops switched off, which is the default.
//
// Each group below is written to match one partial index's predicate EXACTLY, so
// the query implies the index predicate and the planner is ELIGIBLE to answer it
// from that index instead of the heap:
//
//	{CREATED, LIMIT_RESERVED, ADMITTED}              idx_billing_attempts_pending_compensation
//	{DISPATCHING, PROVIDER_ACCEPTED, SETTLING}       idx_billing_attempts_stale
//	{UNCERTAIN}                                      idx_billing_attempts_uncertain
//
// Eligible, not guaranteed — the choice is the planner's, and index-only
// execution additionally depends on visibility-map coverage. What is guaranteed
// is that the negated form had no usable index at all.
//
// Those three sets must be exactly the non-terminal states. That is checked
// against billingcontract's own state list by
// TestUnfinishedStateGroupsCoverEveryNonTerminalState rather than assumed.
func (r *PostgresRepository) CountUnfinished(ctx context.Context) (int64, error) {
	var total int64
	for _, group := range unfinishedStateGroups {
		var n int64
		err := r.conn(ctx).
			Model(&dbschema.BillingAttempt{}).
			Where("state IN ?", group).
			Count(&n).Error
		if err != nil {
			return 0, platformerrors.NewError(ctx,
				platformerrors.LayerRepository,
				platformerrors.ErrorTypeInternal,
				"failed to count unfinished billing attempts",
				err,
				"3d6b9c17-5f42-4a08-91be-7c0d24e8af35")
		}
		total += n
	}
	return total, nil
}

// unfinishedStateGroups partitions the non-terminal states to match the partial
// indexes the schema installs. Order is irrelevant; coverage is not.
var unfinishedStateGroups = [][]string{
	{
		string(billingcontract.AttemptCreated),
		string(billingcontract.AttemptLimitReserved),
		string(billingcontract.AttemptAdmitted),
	},
	{
		string(billingcontract.AttemptDispatching),
		string(billingcontract.AttemptProviderAccepted),
		string(billingcontract.AttemptSettling),
	},
	{
		string(billingcontract.AttemptUncertain),
	},
}

// RecordCompensationFailure advances the backoff WITHOUT moving the state.
//
// Leaving the state alone is the point. CANCELLED asserts "compensated", so a
// failed compensation must not write it — and any other move would lose the fact
// that the compensation is still owed. The row keeps its pre-admission state,
// which is what the reaper reads next time (AT-33).
func (r *PostgresRepository) RecordCompensationFailure(ctx context.Context, executionID uuid.UUID, reason string, nextAttemptAt time.Time) error {
	res := r.conn(ctx).
		Model(&dbschema.BillingAttempt{}).
		Where("execution_id = ?", executionID).
		Updates(map[string]any{
			"compensation_attempts": gorm.Expr("compensation_attempts + 1"),
			"compensation_next_at":  nextAttemptAt,
			"last_error":            truncateError(reason),
			"updated_at":            gorm.Expr("now()"),
		})
	if res.Error != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to record a compensation failure",
			res.Error,
			"6c31e8b7-42a9-4f05-83d6-1975cba24e83")
	}
	if res.RowsAffected == 0 {
		return billingattempt.ErrNotFound
	}
	return nil
}

// AppendProvider inserts a child, assigning the next sequence.
//
// IT LOCKS THE PARENT ATTEMPT ROW FIRST, and that lock does two jobs.
//
// Sequence allocation. Computing MAX(child_seq)+1 inside the INSERT is atomic
// per statement but NOT serialised across statements: two concurrent fallbacks
// both read the same maximum and the second loses to
// uq_billing_attempt_providers_seq. A unique violation here is not a retryable
// nuisance — it aborts the whole Postgres transaction, so the caller cannot
// simply loop, and the child that lost carries the provider request id, the
// pricing snapshot and the billability evidence for a provider that WAS
// contacted. AT-39 makes a customer charge require durable evidence attributable
// to the serving provider; losing that child turns a real cost into an
// evidence-free release.
//
// Ordering against settlement. The lock also stops a child landing after
// settlement has begun reading the children. Without it, the fallback path —
// where the parent transition is already-at-target and therefore touches no rows
// — holds no lock at all, so the attempt could advance to SETTLING between the
// sequence read and the insert, and the new child would be missing from the
// settlement already being computed.
//
// The lock is per attempt, which is exactly the granularity needed: two
// generations never contend, and the only writers it serialises are the fallback
// children of one request.
func (r *PostgresRepository) AppendProvider(ctx context.Context, p *billingattempt.ProviderAttempt) (int, error) {
	if p == nil {
		return 0, fmt.Errorf("billingattemptrepo: nil provider attempt")
	}
	if err := p.Validate(); err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeValidation,
			"provider attempt is not well formed",
			err,
			"0a5d7e29-6b14-4c83-9f27-e8b143d059c6")
	}

	// The lock is only meaningful inside a transaction — outside one it is taken
	// and released by the same statement. The caller (MarkProviderAccepted) always
	// opens one; refusing here rather than silently degrading is what stops a
	// future caller from losing the serialisation without noticing.
	if !r.inTransaction(ctx) {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"AppendProvider must run inside a transaction: it serialises child_seq allocation "+
				"against concurrent fallbacks by locking the parent attempt, and outside a "+
				"transaction that lock is released before the insert",
			nil,
			"2c95a740-8e13-46bf-b0d7-5f18e34c9a62")
	}

	var locked struct {
		ExecutionID string
		State       string
	}
	if err := r.conn(ctx).Raw(
		`SELECT execution_id, state FROM billing_attempts WHERE execution_id = ? FOR UPDATE`,
		p.ExecutionID,
	).Scan(&locked).Error; err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to lock the parent attempt before appending a provider child",
			err,
			"b6e15c83-27d4-4901-a5f8-3ce07249b1d5")
	}
	if locked.ExecutionID == "" {
		// No parent. Inserting would fail on the foreign key anyway; saying so here
		// distinguishes "the attempt is gone" from a constraint name.
		return 0, billingattempt.ErrNotFound
	}
	// THE LOCKED STATE IS VALIDATED, not merely locked.
	//
	// The lock alone serialised the sequence allocation and said nothing about
	// whether a child was allowed at all, so this method appended one to any parent
	// in any state: an UNCERTAIN attempt whose hold the finalizer is resolving from
	// evidence, a SETTLING one owned by a fence holder, or a SETTLED one whose
	// financial statement is already written. A child is the record of a provider
	// call, so appending one to those rows records an interaction that either
	// nobody will account for or that arrives after the accounting closed.
	//
	// It belongs HERE rather than only in the coordinator because this is the write
	// that holds the lock. A check made before the lock is a check made against a
	// state the row may have left by the time the insert lands, and the database's
	// own trigger then enforces the same rule against every
	// other writer, including a repair command.
	if !childAppendable(billingcontract.AttemptState(locked.State)) {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeValidation,
			fmt.Sprintf("attempt %s is %s, which admits no provider child: a child records a "+
				"provider call, and one appended here would be an interaction the settlement "+
				"either never accounts for or has already closed (AT-13, AT-15)",
				p.ExecutionID, locked.State),
			billingattempt.ErrStateConflict,
			"e17c4b95-8a26-4f30-b7d1-92c605e84a3f")
	}

	snapshot := p.PricingSnapshot
	if len(snapshot) == 0 {
		snapshot = []byte(`{}`)
	}

	var seq int
	err := r.conn(ctx).Raw(`
		INSERT INTO billing_attempt_providers
		    (execution_id, child_seq, state, provider_request_key,
		     provider_key, provider_model, provider_request_id,
		     pricing_version, pricing_snapshot, evidence_kind, rated_actual_known,
		     rated_actual, billable, outcome, prompt_tokens, completion_tokens, started_at,
		     call_lease_until, call_owner)
		VALUES (
		    ?,
		    COALESCE((SELECT MAX(child_seq) + 1 FROM billing_attempt_providers WHERE execution_id = ?), 0),
		    ?, ?, ?, ?, ?, ?, CAST(? AS jsonb), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING child_seq`,
		p.ExecutionID, p.ExecutionID,
		string(p.State), p.RequestKey,
		p.ProviderKey, p.ProviderModel, p.ProviderRequestID,
		p.PricingVersion, string(snapshot), string(p.EvidenceKind), p.RatedActualKnown,
		p.RatedActual, p.Billable, p.Outcome, p.PromptTokens, p.CompletionTokens,
		p.StartedAt,
		// The lease the opening caller holds. Written with the child rather than
		// afterwards: between the insert and a second statement the call would be
		// takeable by anyone, which is the window the lease exists to close.
		p.CallLeaseUntil, p.CallOwner,
	).Scan(&seq).Error
	if err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to append a provider attempt",
			err,
			"4f92c1a8-5d36-47b0-8e94-2c73bd85fa1e")
	}
	p.ChildSeq = seq
	return seq, nil
}

// ClaimStaleProviderCall takes over an attempt's unresolved provider call.
//
// ONE STATEMENT, and every condition for a lawful resume is in the WHERE clause:
//
//   - state = 'DISPATCHING' — only an UNRESOLVED call can be resumed. A resolved
//     child's outcome is recorded, and calling the provider again under its key
//     would be a second interaction wearing the first one's identity.
//   - call_lease_until <= :now — the owner's lease has run out, so no caller can
//     still be waiting on the response. This is the whole exclusion: two retriers
//     racing here both hit the same row, Postgres serialises them, and the winner's
//     refreshed lease is what the loser's predicate then fails against.
//   - provider_key = :provider — a child committed for another provider carries a
//     request key minted for somebody else, and the annotation afterwards would
//     file this provider's request id against that provider's evidence.
//   - provider_request_key IS NOT NULL — with no key there is nothing to resume
//     that could keep the provider from billing twice.
//
// A NULL lease is claimable. It means no owner was ever declared, and the
// alternative — a child nobody can resume — leaves the interaction permanently
// unrecoverable, which is strictly worse than one extra takeover.
//
// Zero rows is not a failure: it is "not yours", and the caller composes the
// reason from the child it has already read.
func (r *PostgresRepository) ClaimStaleProviderCall(
	ctx context.Context,
	c billingattempt.ProviderCallClaim,
) (*billingattempt.ProviderAttempt, bool, error) {
	if err := c.Validate(); err != nil {
		return nil, false, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeValidation,
			"invalid provider-call claim",
			err,
			"0b7e34a1-95c6-4d28-8f10-63a274e5c9db")
	}

	var rows []dbschema.BillingAttemptProvider
	err := r.conn(ctx).Raw(`
		UPDATE billing_attempt_providers
		   SET call_lease_until = ?,
		       call_owner       = ?
		 WHERE execution_id = ?
		   AND state = 'DISPATCHING'
		   AND provider_key = ?
		   AND provider_request_key IS NOT NULL
		   AND (call_lease_until IS NULL OR call_lease_until <= ?)
		RETURNING *`,
		c.Now.Add(c.Lease), c.OwnerID, c.ExecutionID, c.ProviderKey, c.Now,
	).Scan(&rows).Error
	if err != nil {
		return nil, false, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to claim a stale provider call",
			err,
			"7c53e8b0-2a94-4f61-b3d7-18e0642cf95a")
	}
	if len(rows) != 1 {
		// More than one would mean two unresolved children for one attempt, which
		// the schema's partial unique index makes impossible; zero is the
		// ordinary refusal.
		return nil, false, nil
	}
	out := rows[0].EtoD()
	return &out, true, nil
}

// RecordProviderOutcome resolves a child committed before its call.
//
// The predicate requires the child to still be DISPATCHING. A child never returns
// to that state, so this makes the write exactly-once: a retried annotation
// matches zero rows rather than overwriting a resolution, and the pricing
// snapshot and request key committed before the call cannot be touched at all —
// they are the evidence the call was made under.
func (r *PostgresRepository) RecordProviderOutcome(ctx context.Context, o billingattempt.ProviderOutcome) error {
	if err := o.Validate(); err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeValidation,
			"invalid provider outcome",
			err,
			"c07a4b91-3e58-42fd-b6c1-70d914e8a52b")
	}

	updates := map[string]any{
		"state":       string(o.State),
		"finished_at": o.At,
	}
	if o.ProviderRequestID != nil {
		updates["provider_request_id"] = *o.ProviderRequestID
	}
	if o.Outcome != "" {
		updates["outcome"] = o.Outcome
	}

	res := r.conn(ctx).
		Model(&dbschema.BillingAttemptProvider{}).
		Where("execution_id = ? AND child_seq = ? AND state = ?",
			o.ExecutionID, o.ChildSeq, string(billingattempt.ProviderDispatching)).
		Updates(updates)
	if res.Error != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to record a provider outcome",
			res.Error,
			"41d6b8ea-25c7-4f93-a018-6be5c7139d4f")
	}
	if res.RowsAffected == 0 {
		// Either the child does not exist, or it has already resolved. Both are
		// reported, because a settlement path that silently accepted "already
		// resolved" would not notice it had annotated nothing.
		return fmt.Errorf("billingattemptrepo: no DISPATCHING provider child %d for attempt %s "+
			"(already resolved, or never opened)", o.ChildSeq, o.ExecutionID)
	}
	return nil
}

// AnnotateProvider records a child's outcome and evidence.
func (r *PostgresRepository) AnnotateProvider(ctx context.Context, p *billingattempt.ProviderAttempt) error {
	if p == nil {
		return fmt.Errorf("billingattemptrepo: nil provider attempt")
	}
	if err := p.Validate(); err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeValidation,
			"provider attempt is not well formed",
			err,
			"8b47f3d0-92c5-4a61-b7e8-15d0932ca64f")
	}
	res := r.conn(ctx).
		Model(&dbschema.BillingAttemptProvider{}).
		Where("execution_id = ? AND child_seq = ?", p.ExecutionID, p.ChildSeq).
		Updates(map[string]any{
			"provider_request_id": p.ProviderRequestID,
			"evidence_kind":       string(p.EvidenceKind),
			"rated_actual_known":  p.RatedActualKnown,
			"rated_actual":        p.RatedActual,
			"billable":            p.Billable,
			"outcome":             p.Outcome,
			"prompt_tokens":       p.PromptTokens,
			"completion_tokens":   p.CompletionTokens,
			"finished_at":         p.FinishedAt,
		})
	if res.Error != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to annotate a provider attempt",
			res.Error,
			"a3e05c71-4826-4f9d-b013-7ce5921d4b8f")
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("billingattemptrepo: no provider child %d for attempt %s",
			p.ChildSeq, p.ExecutionID)
	}
	return nil
}

// ListProviders returns an attempt's children in sequence order.
func (r *PostgresRepository) ListProviders(ctx context.Context, executionID uuid.UUID) ([]billingattempt.ProviderAttempt, error) {
	var rows []dbschema.BillingAttemptProvider
	err := r.conn(ctx).
		Where("execution_id = ?", executionID).
		Order("child_seq ASC").
		Find(&rows).Error
	if err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to list provider attempts",
			err,
			"2d61b94f-7c08-4a35-91e6-583fbc207d4a")
	}
	out := make([]billingattempt.ProviderAttempt, 0, len(rows))
	for i := range rows {
		out = append(out, rows[i].EtoD())
	}
	return out, nil
}

// childAppendable reports whether a parent in this state may gain a provider
// child.
//
// The set is exactly the states where a provider call may be issued or is still
// unresolved: ADMITTED (the call is about to be issued in this transaction),
// DISPATCHING and PROVIDER_ACCEPTED (a fallback appends a successor, AT-13).
// Everything else is excluded for a reason of its own:
//
//   - CREATED / LIMIT_RESERVED — no admission, so no authorization; a provider
//     call from here is unmetered spend.
//   - UNCERTAIN — the finalizer is resolving the hold from the evidence that
//     already exists (AT-34), and a new child adds evidence after it read.
//   - SETTLING — owned by a fence holder; an outside write into the evidence it
//     is reading is the second unfenced writer AT-I11 excludes.
//   - SETTLED / CANCELLED — terminal. The financial statement is written, so a
//     provider interaction recorded now is one nothing accounts for (AT-I1).
func childAppendable(s billingcontract.AttemptState) bool {
	switch s {
	case billingcontract.AttemptAdmitted,
		billingcontract.AttemptDispatching,
		billingcontract.AttemptProviderAccepted:
		return true
	default:
		return false
	}
}

// ownerOf renders the claim owner for an error message.
func ownerOf(a *billingattempt.Attempt) string {
	if a == nil || a.CompensationOwner == nil || *a.CompensationOwner == "" {
		return "(unnamed worker)"
	}
	return *a.CompensationOwner
}

func toDomain(rows []dbschema.BillingAttempt) []billingattempt.Attempt {
	out := make([]billingattempt.Attempt, 0, len(rows))
	for i := range rows {
		out = append(out, rows[i].EtoD())
	}
	return out
}

// maxLastErrorBytes bounds what goes into last_error.
//
// The column is text, so this is not about the database: a joined multi-error
// from a failed compensation can carry several wrapped transport errors, and an
// unbounded one makes the operator queue unreadable and bloats every row read.
const maxLastErrorBytes = 2000

func truncateError(s string) string {
	if len(s) <= maxLastErrorBytes {
		return s
	}
	return s[:maxLastErrorBytes] + " …(truncated)"
}
