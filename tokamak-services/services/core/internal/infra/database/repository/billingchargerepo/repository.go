// Package billingchargerepo implements the ADR-0002 AT-19 charge-outbox port for
// PostgreSQL.
//
// Append joins the caller's ambient transaction, which is what makes the outbox
// an outbox: the resolution, the usage row, the limit finalize and the envelope
// all commit together (AT-17). A row that could commit without its cause is not
// an outbox, it is a second source of truth that can disagree with the first.
//
// Every other method is the DISPATCHER's, and each one is fenced on the claim
// generation the caller holds. That is not the same protection Append needs: a
// dispatcher's transaction is one row and one send, and what has to be excluded
// is a SECOND WORKER that took over the claim while the first was mid-flight —
// which no transaction can prevent, because the send happens outside it.
package billingchargerepo

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/billingcharge"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/transaction"
)

// PostgresRepository implements billingcharge.Repository.
type PostgresRepository struct {
	db *transaction.Database
}

var _ billingcharge.Repository = (*PostgresRepository)(nil)

// NewPostgresRepository binds the repository to the transaction-aware handle.
func NewPostgresRepository(db *transaction.Database) *PostgresRepository {
	return &PostgresRepository{db: db}
}

func (r *PostgresRepository) conn(ctx context.Context) *gorm.DB {
	return r.db.GetTx(ctx).WithContext(ctx)
}

// maxLastErrorBytes bounds what is stored from a peer's error text.
//
// It is duplicated from the sibling repositories rather than shared, matching
// what the tree already does: a peer that answers with a megabyte of HTML would
// otherwise put it in a column an operator reads, and the truncation belongs next
// to the write that could overflow.
const maxLastErrorBytes = 2000

func truncate(s string) string {
	if len(s) <= maxLastErrorBytes {
		return s
	}
	return s[:maxLastErrorBytes]
}

// Append writes one envelope in the caller's ambient transaction.
//
// A DUPLICATE ON execution_id IS ErrAlreadyQueued, not a generic constraint
// failure. AT-I11 makes one envelope per attempt structural (the primary key), so
// a second Append is a writer that LOST a race — an ordinary outcome the settle
// transaction answers by aborting, which leaves the winner's envelope in place.
// Reporting it as an internal error would make the loser retry, and a retry that
// keeps failing looks like a broken database rather than a resolved race.
func (r *PostgresRepository) Append(ctx context.Context, row billingcharge.Row) error {
	if err := row.Validate(); err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeValidation,
			"refusing to store an undeliverable resolution envelope",
			err,
			"7c1e4a92-5b83-4f26-8d47-a0b2e93f61c5")
	}
	envelope, err := json.Marshal(row.Envelope)
	if err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to encode the resolution envelope",
			err,
			"1a5c9f34-6d21-4e8b-b70f-3c92d5e84a16")
	}
	rec := dbschema.BillingChargeOutbox{
		ExecutionID:      row.ExecutionID,
		ChargeEventID:    row.ChargeEventID,
		BillingSubjectID: row.BillingSubjectID,
		Resolution:       string(row.Resolution),
		Envelope:         envelope,
		FenceToken:       row.FenceToken,
		NextAttemptAt:    row.NextAttemptAt,
		CreatedAt:        row.CreatedAt,
	}
	// ON CONFLICT DO NOTHING plus a row count, rather than letting the unique
	// violation surface: the violation is what a duplicate LOOKS like, and turning
	// it into a typed sentinel here is what lets the caller tell a lost race from a
	// broken database.
	res := r.conn(ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "execution_id"}}, DoNothing: true}).
		Create(&rec)
	if res.Error != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to append the resolution envelope",
			res.Error,
			"b8f27d05-3e64-49a1-95c8-6d10ba4f7e32")
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%w: execution %s", billingcharge.ErrAlreadyQueued, row.ExecutionID)
	}
	return nil
}

// ClaimBatch atomically claims up to `limit` due rows and returns them.
//
// ONE STATEMENT, and the shape matters. `FOR UPDATE SKIP LOCKED` alone serialises
// one PASS, and the pass ends when the transaction commits — so two replicas
// whose passes do not overlap in time will both pick up the same row and both
// send it. The CLAIM is what makes the exclusion outlive the transaction, and it
// EXPIRES so a worker that dies mid-send does not park the row forever.
//
// The claim is NOT the delivery guarantee. Exactly-once is billing's, from the
// idempotency of the resolution operation on charge_event_id (AZ-12); the claim
// only stops two workers doing the same work at the same time. A claim that tried
// to be the guarantee would have to be released before the send (duplicate) or
// after it (lost), which is the same argument the deposit inbox makes.
//
// The generation is BUMPED on every claim, which is what makes the subsequent
// writes fenced: a worker holding generation N whose claim was taken over by
// generation N+1 matches zero rows and knows it must not record anything.
func (r *PostgresRepository) ClaimBatch(ctx context.Context, owner string, now, until time.Time, limit int) ([]billingcharge.Row, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows []dbschema.BillingChargeOutbox
	err := r.conn(ctx).Raw(`
WITH due AS (
    SELECT execution_id
    FROM billing_charge_outbox
    WHERE dispatched_at IS NULL
      AND dead_lettered_at IS NULL
      AND next_attempt_at <= ?
      AND (claim_until IS NULL OR claim_until < ?)
    ORDER BY next_attempt_at ASC
    LIMIT ?
    FOR UPDATE SKIP LOCKED
)
UPDATE billing_charge_outbox o
   SET claimed_by = ?,
       claim_until = ?,
       claim_generation = o.claim_generation + 1
  FROM due
 WHERE o.execution_id = due.execution_id
RETURNING o.*`, now, now, limit, owner, until).Scan(&rows).Error
	if err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to claim a charge-outbox batch",
			err,
			"4d93e17a-8c50-42bf-9e63-15a7c0b82d94")
	}
	out := make([]billingcharge.Row, 0, len(rows))
	for i := range rows {
		row, derr := rows[i].EtoD()
		if derr != nil {
			// A row whose stored envelope will not decode is NOT skipped silently: it
			// is a money message nobody can send, and skipping it would leave the hold
			// standing with nothing in any log. It is dead-lettered on the spot, with
			// the decode error as the reason, so it appears in the DLQ where a human
			// looks rather than in a batch that quietly shrank.
			if _, dlErr := r.DeadLetter(ctx, rows[i].ExecutionID, rows[i].ClaimGeneration,
				"the stored envelope cannot be decoded: "+derr.Error(), now); dlErr != nil {
				return nil, dlErr
			}
			continue
		}
		out = append(out, row)
	}
	return out, nil
}

// MarkDelivered records a billing 2xx, fenced on the claim generation.
//
// A worker whose lease expired and was re-claimed by another matches zero rows and
// is told so. It MUST NOT retry: its send may have been the losing duplicate, and
// marking the row delivered would tell the reconciler a message landed that this
// worker cannot prove landed.
func (r *PostgresRepository) MarkDelivered(ctx context.Context, executionID uuid.UUID, generation int64, at time.Time) (bool, error) {
	res := r.conn(ctx).
		Model(&dbschema.BillingChargeOutbox{}).
		Where("execution_id = ? AND claim_generation = ? AND dispatched_at IS NULL", executionID, generation).
		Updates(map[string]any{
			"dispatched_at": at,
			"claimed_by":    nil,
			"claim_until":   nil,
			"last_error":    "",
		})
	if res.Error != nil {
		return false, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to mark a resolution delivered",
			res.Error,
			"9e2b7c41-0a68-4d35-8f19-c53d7a06b8e2")
	}
	return res.RowsAffected == 1, nil
}

// RecordFailure advances the backoff and releases the claim, fenced the same way.
//
// The claim is RELEASED rather than left to expire, so the next pass can pick the
// row up as soon as its backoff elapses. Leaving it would make the effective retry
// delay `max(backoff, claim lease)`, which silently lengthens every schedule an
// operator reads off the row.
func (r *PostgresRepository) RecordFailure(ctx context.Context, executionID uuid.UUID, generation int64, reason string, nextAttemptAt time.Time) (bool, error) {
	res := r.conn(ctx).
		Model(&dbschema.BillingChargeOutbox{}).
		Where("execution_id = ? AND claim_generation = ? AND dispatched_at IS NULL AND dead_lettered_at IS NULL",
			executionID, generation).
		Updates(map[string]any{
			"attempts":        gorm.Expr("attempts + 1"),
			"next_attempt_at": nextAttemptAt,
			"last_error":      truncate(reason),
			"claimed_by":      nil,
			"claim_until":     nil,
		})
	if res.Error != nil {
		return false, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to record a resolution delivery failure",
			res.Error,
			"c07a5f38-2b91-4e64-a8d5-71e3b092c4f6")
	}
	return res.RowsAffected == 1, nil
}

// DeadLetter parks the row, fenced the same way.
//
// IT RAISES THE CLAIM GENERATION as well as setting the terminal columns, which is
// the difference between clearing a claim and INVALIDATING it. It matters most on
// the OPERATOR path: Ops.Repair parks using the generation it just read, and a
// dispatcher whose send was already in flight still holds that same value — so
// without the raise its stale write would still match, and it could resurrect the
// row's dispatch state after an audited decision to stop it. Neither the repair log
// nor the claim history would then explain the resulting state.
func (r *PostgresRepository) DeadLetter(ctx context.Context, executionID uuid.UUID, generation int64, reason string, at time.Time) (bool, error) {
	if reason == "" {
		// The table CHECK ties `dead_lettered_at` and a non-empty reason together, so
		// an empty one would roll back rather than park. A parked row with no reason
		// would also be the worst kind of DLQ entry: an operator can see it is stuck
		// and not why.
		reason = "dead-lettered with no reason recorded"
	}
	res := r.conn(ctx).
		Model(&dbschema.BillingChargeOutbox{}).
		Where("execution_id = ? AND claim_generation = ? AND dispatched_at IS NULL AND dead_lettered_at IS NULL",
			executionID, generation).
		Updates(map[string]any{
			"dead_lettered_at":   at,
			"dead_letter_reason": truncate(reason),
			"claimed_by":         nil,
			"claim_until":        nil,
			"claim_generation":   gorm.Expr("claim_generation + 1"),
		})
	if res.Error != nil {
		return false, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to dead-letter a resolution",
			res.Error,
			"5b8d3e70-9c14-4a26-bf85-2d70e9a13c48")
	}
	return res.RowsAffected == 1, nil
}

// Get reads one row.
func (r *PostgresRepository) Get(ctx context.Context, executionID uuid.UUID) (*billingcharge.Row, error) {
	var rec dbschema.BillingChargeOutbox
	err := r.conn(ctx).Where("execution_id = ?", executionID).Take(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// ABSENT IS NOT AN ERROR. An attempt with no envelope is a settlement problem
		// rather than a delivery one, and the reconciler reports it as AT-I11 — so the
		// caller distinguishes it rather than treating it as a failed read.
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to read a resolution envelope",
			err,
			"e14f6a09-7d52-4b83-9c60-8a25f7d14b30")
	}
	row, derr := rec.EtoD()
	if derr != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"the stored resolution envelope cannot be decoded",
			derr,
			"2f9c1b86-4a37-4d50-8e92-b0d63a71f5c8")
	}
	return &row, nil
}

// Requeue moves a dead-lettered row back into the queue.
//
// IT IS NOT FENCED on a claim generation, and that is deliberate: a dead-lettered
// row holds no claim (parking releases it), so there is no holder to exclude. What
// it IS conditioned on is `dead_lettered_at IS NOT NULL AND dispatched_at IS
// NULL` — so a live row cannot have its backoff reset by an operator who thought
// it was parked, and a delivered one cannot be resurrected.
//
// The attempt counter is RESET, because the schedule an operator redrives into
// should start from the base rather than from the cap the previous failures
// reached. The last error is KEPT: it is why the row was parked, and clearing it
// would lose the only record of that once the redrive succeeds.
func (r *PostgresRepository) Requeue(ctx context.Context, executionID uuid.UUID, at time.Time) (bool, error) {
	res := r.conn(ctx).
		Model(&dbschema.BillingChargeOutbox{}).
		Where("execution_id = ? AND dead_lettered_at IS NOT NULL AND dispatched_at IS NULL", executionID).
		Updates(map[string]any{
			"dead_lettered_at":   nil,
			"dead_letter_reason": "",
			"attempts":           0,
			"next_attempt_at":    at,
			"claimed_by":         nil,
			"claim_until":        nil,
		})
	if res.Error != nil {
		return false, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to requeue a dead-lettered resolution",
			res.Error,
			"7a04c39d-1e58-4b62-95f7-3c80d6b21ae4")
	}
	return res.RowsAffected == 1, nil
}

// PendingCount is the backlog of outstanding resolutions.
func (r *PostgresRepository) PendingCount(ctx context.Context) (int64, error) {
	var n int64
	err := r.conn(ctx).
		Model(&dbschema.BillingChargeOutbox{}).
		Where("dispatched_at IS NULL AND dead_lettered_at IS NULL").
		Count(&n).Error
	if err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to count the charge-outbox backlog",
			err,
			"3c72b5e1-8f46-40d9-a153-6e2b90d84fa7")
	}
	return n, nil
}

// OldestPendingAge is how long the oldest outstanding resolution has been
// waiting.
//
// TWO FIGURES RATHER THAN ONE, and this is the second: a backlog of ten thousand
// young rows is a throughput problem, and a backlog of ONE row three hours old is
// a stuck resolution — a customer's hold standing on the billing side — and an
// alert that can only see the count will not fire on the second.
//
// It measures from `created_at` rather than from `next_attempt_at`, because the
// question is how long the MONEY has been unresolved, not how long until the next
// try.
func (r *PostgresRepository) OldestPendingAge(ctx context.Context, now time.Time) (time.Duration, error) {
	// sql.NullTime rather than *time.Time, and that is a bug the settlement e2e
	// caught: MIN() over an empty set is NULL, and gorm cannot scan a NULL into a
	// **time.Time — so on an EMPTY outbox this read failed. The failure is swallowed
	// by the dispatcher's observe() (the backlog is observability, the delivery is
	// correctness), which is exactly what made it invisible: the lag gauge simply
	// stayed at zero forever, including once the backlog was real.
	var oldest sql.NullTime
	err := r.conn(ctx).
		Model(&dbschema.BillingChargeOutbox{}).
		Where("dispatched_at IS NULL AND dead_lettered_at IS NULL").
		Select("MIN(created_at)").
		Scan(&oldest).Error
	if err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to read the oldest outstanding resolution",
			err,
			"8d51a27c-6b09-4e34-bf78-a2c46d9013eb")
	}
	if !oldest.Valid {
		return 0, nil
	}
	age := now.Sub(oldest.Time)
	if age < 0 {
		return 0, nil
	}
	return age, nil
}

// DeadLetterCount is the standing depth of the DLQ.
//
// It is reported every pass, unlike the per-row page that fires once on entry: an
// alert that repeats forever about a condition only a human can change gets
// filtered, but a DEPTH that stays above zero is exactly what should keep showing
// on a dashboard.
func (r *PostgresRepository) DeadLetterCount(ctx context.Context) (int64, error) {
	var n int64
	err := r.conn(ctx).
		Model(&dbschema.BillingChargeOutbox{}).
		Where("dead_lettered_at IS NOT NULL").
		Count(&n).Error
	if err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to count dead-lettered resolutions",
			err,
			"6e39f84b-2d17-4c05-8a93-71b5c0e24d68")
	}
	return n, nil
}
