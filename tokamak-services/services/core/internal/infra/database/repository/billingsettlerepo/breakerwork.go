package billingsettlerepo

import (
	"context"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm/clause"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/infra/database/dbschema"
)

// ── The failed-interaction breaker work (AT-14 + AZ-29) ─────────────────────
//
// A provider interaction that failed AFTER doing work still cost the platform money,
// and if it alone exceeded the hold its own (route, provider, pricing_version) triple
// is mispriced. The trip is a core-owned safety control — a projection of
// `billing_attempt_providers` rather than a ledger entry — and it went through two
// wrong shapes before this one.
//
// Attempting it INSIDE the settle transaction made the customer's authorization the
// retry lease for somebody else's route protection: while the breaker write kept
// failing the route kept serving anyway, so holding their credit bought no safety and
// could hold it indefinitely. Attempting it AFTER the commit was at-most-once — a
// crash between the two loses the trip with no log, because the crash comes first.
//
// So the WORK commits with the settlement and the DOING of it is drained afterwards.

var _ billingsettle.BreakerWork = (*PostgresRepository)(nil)

// Enqueue appends the owed trips in the caller's ambient transaction.
//
// IT IS IDEMPOTENT ON (execution_id, child_seq), which is what makes a settlement
// safe to retry: one failed interaction owes one trip however many times the
// settlement is attempted, and a second Enqueue must not reset a backoff the drain
// has already advanced or resurrect a completed row.
func (r *PostgresRepository) Enqueue(ctx context.Context, items []billingsettle.PendingTrip) error {
	if len(items) == 0 {
		return nil
	}
	rows := make([]dbschema.BillingBreakerWork, 0, len(items))
	for _, w := range items {
		rows = append(rows, dbschema.BillingBreakerWork{
			ExecutionID:    w.ExecutionID,
			ChildSeq:       w.ChildSeq,
			RouteProducer:  string(w.RouteProducer),
			ProviderKey:    w.ProviderKey,
			PricingVersion: w.PricingVersion,
			Excess:         w.Excess,
			Reason:         truncateReason(w.Reason),
			NextAttemptAt:  time.Now().UTC(),
			CreatedAt:      time.Now().UTC(),
		})
	}
	if err := r.conn(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error; err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to record failed-interaction breaker work",
			err,
			"3c58a1e9-7b04-4d62-9f13-6a25e0c84b7d")
	}
	return nil
}

// ClaimPending returns due, undischarged work, oldest first.
//
// It is a READ rather than a claim: the drain runs in the finalizer's own loop, and a
// duplicate trip is the same breaker state — Breaker.Trip is idempotent on the triple
// — so two workers racing costs a wasted write and nothing else. A claim would be
// machinery for a hazard that does not exist here.
func (r *PostgresRepository) ClaimPending(ctx context.Context, now time.Time, limit int) (
	[]billingsettle.PendingTrip, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows []dbschema.BillingBreakerWork
	err := r.conn(ctx).
		Where("completed_at IS NULL AND next_attempt_at <= ?", now).
		Order("next_attempt_at ASC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to read owed breaker work",
			err,
			"9e1b40d7-5c26-4a83-b0f5-72c48ad9163e")
	}
	out := make([]billingsettle.PendingTrip, 0, len(rows))
	for _, row := range rows {
		out = append(out, billingsettle.PendingTrip{
			ExecutionID:    row.ExecutionID,
			ChildSeq:       row.ChildSeq,
			RouteProducer:  billingroute.Producer(row.RouteProducer),
			ProviderKey:    row.ProviderKey,
			PricingVersion: row.PricingVersion,
			Excess:         row.Excess,
			Reason:         row.Reason,
			Attempts:       row.Attempts,
		})
	}
	return out, nil
}

// Complete marks one trip discharged.
func (r *PostgresRepository) Complete(ctx context.Context, executionID uuid.UUID,
	childSeq int, at time.Time) error {
	err := r.conn(ctx).
		Model(&dbschema.BillingBreakerWork{}).
		Where("execution_id = ? AND child_seq = ? AND completed_at IS NULL", executionID, childSeq).
		Updates(map[string]any{"completed_at": at, "last_error": ""}).Error
	if err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to close breaker work",
			err,
			"4d90c7f2-8e13-4b56-a72d-1f603b8e5c94")
	}
	return nil
}

// Defer records a failure and backs the row off.
func (r *PostgresRepository) Defer(ctx context.Context, executionID uuid.UUID, childSeq int,
	reason string, nextAttemptAt time.Time) error {
	err := r.conn(ctx).
		Model(&dbschema.BillingBreakerWork{}).
		Where("execution_id = ? AND child_seq = ? AND completed_at IS NULL", executionID, childSeq).
		Updates(map[string]any{
			"attempts":        gormExprIncrement(),
			"last_error":      truncateReason(reason),
			"next_attempt_at": nextAttemptAt,
		}).Error
	if err != nil {
		return platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to defer breaker work",
			err,
			"7f26b813-0a45-4e97-8c60-d3915ea27b48")
	}
	return nil
}

// PendingCount is the standing depth of owed trips.
//
// EVERY ROW IS A ROUTE THAT MAY BE MISPRICED AND IS STILL SERVING, which is why it is
// a gauge rather than a log line: the per-row page fires when a trip fails, and the
// depth is what says whether the backlog is draining.
func (r *PostgresRepository) PendingCount(ctx context.Context) (int64, error) {
	var n int64
	err := r.conn(ctx).
		Model(&dbschema.BillingBreakerWork{}).
		Where("completed_at IS NULL").
		Count(&n).Error
	if err != nil {
		return 0, platformerrors.NewError(ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeInternal,
			"failed to count owed breaker work",
			err,
			"b5e04c19-3d78-4a62-9f05-8c1372ea46bd")
	}
	return n, nil
}

// maxWorkReason matches `billing_breaker_work.last_error`'s practical width. The
// reason is a diagnostic, and truncating it here is the right way round: a message
// too long for the column would roll back the settlement that recorded the work.
const maxWorkReason = 1024

func truncateReason(s string) string {
	if len(s) <= maxWorkReason {
		return s
	}
	return s[:maxWorkReason]
}

// gormExprIncrement is `attempts + 1` as an expression, so two drains racing cannot
// lose a count by writing a value they each read.
func gormExprIncrement() clause.Expr {
	return clause.Expr{SQL: "attempts + 1"}
}

