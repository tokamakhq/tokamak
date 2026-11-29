// Package billingoutboxrepo implements the A0 BS-16 lifecycle-outbox ports for
// PostgreSQL.
//
// Append and Next both join the caller's ambient transaction (via
// transaction.Database), which is what makes the outbox an outbox: the lifecycle
// fact, its ordering version, and the org write that caused them all commit
// together. A row that can commit without its cause is not an outbox, it is a
// second source of truth that can disagree with the first.
package billingoutboxrepo

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/billingoutbox"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/transaction"
)

// billingOutboxDispatchLockID keys the advisory lock that serializes dispatch
// across core replicas. Distinct from authSyncDispatchLockID: the two outboxes
// drain independently, and sharing a key would make a slow billing dispatch
// block auth's membership facts.
const billingOutboxDispatchLockID int64 = 0x746B_6269_6C6C // "tkbill"

// PostgresRepository implements both the outbox and the version allocator.
type PostgresRepository struct {
	db *transaction.Database
}

var (
	_ billingoutbox.Repository       = (*PostgresRepository)(nil)
	_ billingoutbox.VersionAllocator = (*PostgresRepository)(nil)
)

// NewPostgresRepository binds the repository to the transaction-aware handle.
func NewPostgresRepository(db *transaction.Database) *PostgresRepository {
	return &PostgresRepository{db: db}
}

func (r *PostgresRepository) conn(ctx context.Context) *gorm.DB {
	return r.db.GetTx(ctx).WithContext(ctx)
}

// Next allocates the subject's next version (BS-11a).
//
// One statement: an UPSERT that inserts version 1 for a new subject and
// increments under a row lock for an existing one, returning the value it
// assigned. A read-then-write would let two concurrent lifecycle changes on one
// org read the same version and both write it — and two events sharing a version
// are two facts a consumer cannot order, which BS-16a resolves by discarding one.
//
// It runs in the CALLER's transaction on purpose. A version allocated in its own
// transaction and then lost to the caller's rollback leaves a permanent gap in
// the subject's sequence, and a gap is indistinguishable to a consumer from an
// event that was produced and dropped.
func (r *PostgresRepository) Next(ctx context.Context, billingSubjectID string) (uint64, error) {
	if err := billingoutbox.ValidateSubject(billingSubjectID); err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeValidation,
			"cannot allocate a subject version for a malformed billing subject",
			err,
			"cb4e7a13-9d25-4086-bf71-3e0a29c5d846")
	}

	var version uint64
	err := r.conn(ctx).Raw(`
		INSERT INTO billing_subject_versions (billing_subject_id, version, updated_at)
		VALUES (?, 1, now())
		ON CONFLICT (billing_subject_id) DO UPDATE
		    SET version = billing_subject_versions.version + 1
		RETURNING version`, billingSubjectID).Scan(&version).Error
	if err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to allocate a monotone subject version",
			err,
			"7d18f5b2-3c69-4a40-95e7-b2841de60c39")
	}
	if version == 0 {
		// Defence in depth: the statement above cannot return zero, so a zero here
		// means the scan did not bind — and an event carrying version 0 can never
		// satisfy BS-16a, so it would be silently discarded forever.
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			fmt.Sprintf("subject version allocation for %s returned 0", billingSubjectID),
			nil,
			"f052c8a6-4b71-49d3-8e05-6a1937bd2c74")
	}
	return version, nil
}

// Append inserts the lifecycle fact.
func (r *PostgresRepository) Append(ctx context.Context, e *billingoutbox.Event) error {
	if e == nil {
		return fmt.Errorf("billingoutboxrepo: nil event")
	}
	row := dbschema.BillingOutbox{
		EventID:          e.EventID,
		Kind:             string(e.Kind),
		BillingSubjectID: e.BillingSubjectID,
		SubjectVersion:   e.SubjectVersion,
		Payload:          datatypes.JSON(e.Payload),
		Attempts:         e.Attempts,
		NextAttemptAt:    e.NextAttemptAt,
		LastError:        e.LastError,
		CreatedAt:        e.CreatedAt,
		DispatchedAt:     e.DispatchedAt,
	}
	if err := r.conn(ctx).Create(&row).Error; err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			fmt.Sprintf("failed to enqueue billing lifecycle event %s", e.Kind),
			err,
			"3a6c92e5-7f18-4b53-a0d9-c4157be82d60")
	}
	return nil
}

// ClaimBatch takes ownership of due, undelivered events.
//
// Ordered by id, which is the insertion order and therefore per-subject event
// order too, since the version is allocated in the same transaction as the
// insert. Delivering a subject's events out of order is survivable — BS-16a's
// version check makes the consumer discard the stale one — but it costs the
// consumer a state it then has to reach by another route, so in-order delivery is
// worth the ORDER BY.
func (r *PostgresRepository) ClaimBatch(ctx context.Context, now time.Time, limit int) ([]billingoutbox.Event, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows []dbschema.BillingOutbox
	err := r.conn(ctx).
		Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
		Where("dispatched_at IS NULL AND next_attempt_at <= ?", now).
		Order("id ASC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to claim pending billing lifecycle events",
			err,
			"9e2b47c0-6d31-4a85-b7f2-08c53de19a4b")
	}
	out := make([]billingoutbox.Event, 0, len(rows))
	for i := range rows {
		out = append(out, rows[i].EtoD())
	}
	return out, nil
}

// MarkDispatched records acknowledgement. Called only on a billing 2xx.
func (r *PostgresRepository) MarkDispatched(ctx context.Context, eventID uuid.UUID, at time.Time) error {
	res := r.conn(ctx).
		Model(&dbschema.BillingOutbox{}).
		Where("event_id = ? AND dispatched_at IS NULL", eventID).
		Updates(map[string]any{
			"dispatched_at": at,
			"last_error":    "",
		})
	if res.Error != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to mark a billing lifecycle event dispatched",
			res.Error,
			"5c0f8d31-2e74-4b96-83a1-71fd9e4c25b8")
	}
	// Zero rows means someone else already delivered it. That is not an error:
	// delivery is at-least-once by design (BS-17), so a concurrent duplicate is a
	// normal outcome rather than a fault.
	return nil
}

// RecordFailure advances the backoff without marking the event delivered.
//
// The event stays pending on purpose. A lifecycle fact billing never learns is a
// subject whose state is permanently wrong — an archived org still admitting
// requests, or a deleted one whose wallet never froze — so there is no
// give-up-and-drop path here. Persistent failures surface through the pending
// backlog and the stored last_error.
func (r *PostgresRepository) RecordFailure(ctx context.Context, eventID uuid.UUID, reason string, nextAttemptAt time.Time) error {
	res := r.conn(ctx).
		Model(&dbschema.BillingOutbox{}).
		Where("event_id = ?", eventID).
		Updates(map[string]any{
			"attempts":        gorm.Expr("attempts + 1"),
			"next_attempt_at": nextAttemptAt,
			"last_error":      truncate(reason),
		})
	if res.Error != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to schedule a billing lifecycle retry",
			res.Error,
			"0b73e6a9-5148-42fd-9c07-e28615bd3f4a")
	}
	return nil
}

// PendingCount reports the backlog for the lag SLO.
func (r *PostgresRepository) PendingCount(ctx context.Context) (int64, error) {
	var n int64
	err := r.conn(ctx).
		Model(&dbschema.BillingOutbox{}).
		Where("dispatched_at IS NULL").
		Count(&n).Error
	if err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to count pending billing lifecycle events",
			err,
			"6a14c82d-9b50-4e73-81f6-3c07de925a4b")
	}
	return n, nil
}

// WithDispatchLock serializes dispatch across replicas, mirroring
// authsyncoutboxrepo.WithDispatchLock. The lock is transaction-scoped so it can
// never leak on a crashed or returned connection.
func (r *PostgresRepository) WithDispatchLock(ctx context.Context, fn func(ctx context.Context) error) (bool, error) {
	acquired := false
	err := r.db.WithinTransaction(ctx, func(txCtx context.Context) error {
		var ok bool
		if err := r.conn(txCtx).
			Raw("SELECT pg_try_advisory_xact_lock(?)", billingOutboxDispatchLockID).
			Scan(&ok).Error; err != nil {
			return platformerrors.NewError(txCtx,
				platformerrors.LayerRepository,
				platformerrors.ErrorTypeInternal,
				"failed to acquire the billing outbox dispatch lock",
				err,
				"d47b9c25-8f13-4a60-b2e8-590cf1a73d26")
		}
		if !ok {
			return nil
		}
		acquired = true
		return fn(txCtx)
	})
	if err != nil {
		return acquired, err
	}
	return acquired, nil
}

const maxLastErrorBytes = 2000

func truncate(s string) string {
	if len(s) <= maxLastErrorBytes {
		return s
	}
	return s[:maxLastErrorBytes] + " …(truncated)"
}
