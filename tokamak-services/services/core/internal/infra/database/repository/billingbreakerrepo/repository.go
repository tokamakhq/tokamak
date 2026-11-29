// Package billingbreakerrepo implements the ADR-0001 AZ-29 overage-breaker port
// for PostgreSQL.
package billingbreakerrepo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/billingbreaker"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/transaction"
)

// PostgresRepository is the durable breaker store.
type PostgresRepository struct {
	db *transaction.Database
}

var _ billingbreaker.Repository = (*PostgresRepository)(nil)

// NewPostgresRepository binds the repository to the transaction-aware handle.
func NewPostgresRepository(db *transaction.Database) *PostgresRepository {
	return &PostgresRepository{db: db}
}

func (r *PostgresRepository) conn(ctx context.Context) *gorm.DB {
	return r.db.GetTx(ctx).WithContext(ctx)
}

// Trip records an overage against a triple.
//
// ONE STATEMENT, and that is not a micro-optimisation. Two settlements can
// exceed their ceilings on the same triple concurrently, and a read-then-write
// would have both read `overages = 3`, both write 4, and lose one — understating
// how bad a mispricing is, in the counter an operator uses to decide how urgent it
// is. The UPSERT makes the increment atomic and lets the database resolve the
// race, and the RETURNING clause hands back the row that actually resulted rather
// than the one the caller hoped for.
//
// tripped_at is set only on INSERT. On conflict it is deliberately absent from the
// SET list: it is write-once (the schema's trigger enforces the same rule where a
// repair command cannot route around it), because the first overage is when the
// mispricing started and overwriting it destroys the only record of duration.
//
// A previously CLEARED row is re-tripped by this statement, and that is right: a
// new overage after a review means the review's conclusion was wrong, or the
// mispricing came back. The clear provenance is dropped from the live columns
// (cleared_at/cleared_by return to NULL) because the row is tripped again, and the
// trigger's un-clear guard permits it here precisely because a NEW overage is the
// only lawful way to re-arm.
func (r *PostgresRepository) Trip(
	ctx context.Context,
	k billingbreaker.Key,
	at time.Time,
	excess decimal.Decimal,
	reason string,
) (billingbreaker.State, error) {
	if !k.Valid() {
		return billingbreaker.State{}, fmt.Errorf("%w: %s", billingbreaker.ErrIncompleteKey, k)
	}
	if !excess.IsPositive() {
		return billingbreaker.State{}, fmt.Errorf(
			"billingbreakerrepo: refusing to record a non-positive excess of %s on %s (AZ-28j)",
			excess, k)
	}

	var row dbschema.BillingOverageBreaker
	err := r.conn(ctx).Raw(`
INSERT INTO billing_overage_breakers
    (route_producer, provider_key, pricing_version,
     tripped_at, last_overage_at, overages, excess_total, reason,
     created_at, updated_at)
VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, ?)
ON CONFLICT (route_producer, provider_key, pricing_version) DO UPDATE SET
    last_overage_at = GREATEST(billing_overage_breakers.last_overage_at, EXCLUDED.last_overage_at),
    overages        = billing_overage_breakers.overages + 1,
    excess_total    = billing_overage_breakers.excess_total + EXCLUDED.excess_total,
    -- The FIRST reason is kept. A later overage on the same mispricing describes
    -- the same defect, and overwriting the original loses the description of the
    -- settlement that discovered it.
    reason          = billing_overage_breakers.reason,
    cleared_at      = NULL,
    cleared_by      = NULL,
    updated_at      = ?
RETURNING route_producer, provider_key, pricing_version,
          tripped_at, last_overage_at, overages, excess_total, reason,
          cleared_at, cleared_by, created_at, updated_at`,
		string(k.Producer), k.Provider, k.PricingVersion,
		at, at, excess, reason, at, at, at,
	).Scan(&row).Error
	if err != nil {
		return billingbreaker.State{}, fmt.Errorf("billingbreakerrepo: trip %s: %w", k, err)
	}
	if row.RouteProducer == "" {
		return billingbreaker.State{}, fmt.Errorf(
			"billingbreakerrepo: trip %s returned no row; the overage was NOT recorded and the "+
				"AZ-29 obligation is still owed", k)
	}
	return row.EtoD(), nil
}

// Get reads one key. A missing row is a normal answer.
func (r *PostgresRepository) Get(ctx context.Context, k billingbreaker.Key) (billingbreaker.State, bool, error) {
	if !k.Valid() {
		return billingbreaker.State{}, false, fmt.Errorf("%w: %s", billingbreaker.ErrIncompleteKey, k)
	}
	var row dbschema.BillingOverageBreaker
	err := r.conn(ctx).
		Where("route_producer = ? AND provider_key = ? AND pricing_version = ?",
			string(k.Producer), k.Provider, k.PricingVersion).
		Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return billingbreaker.State{}, false, nil
	}
	if err != nil {
		return billingbreaker.State{}, false, fmt.Errorf("billingbreakerrepo: get %s: %w", k, err)
	}
	return row.EtoD(), true, nil
}

// ListTripped returns the currently-tripped breakers, newest first.
func (r *PostgresRepository) ListTripped(ctx context.Context, limit int) ([]billingbreaker.State, error) {
	if limit <= 0 {
		limit = 100
	}
	var rows []dbschema.BillingOverageBreaker
	if err := r.conn(ctx).
		Where("cleared_at IS NULL").
		Order("tripped_at DESC").
		Limit(limit).
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("billingbreakerrepo: list tripped: %w", err)
	}
	out := make([]billingbreaker.State, 0, len(rows))
	for i := range rows {
		out = append(out, rows[i].EtoD())
	}
	return out, nil
}

// Clear records a human review.
//
// The predicate includes `cleared_at IS NULL`, so clearing an already-cleared or
// never-tripped key reports false rather than pretending to have done something.
// An operator who cleared the wrong triple needs to be told.
func (r *PostgresRepository) Clear(ctx context.Context, k billingbreaker.Key, at time.Time, by string) (bool, error) {
	if !k.Valid() {
		return false, fmt.Errorf("%w: %s", billingbreaker.ErrIncompleteKey, k)
	}
	res := r.conn(ctx).
		Model(&dbschema.BillingOverageBreaker{}).
		Where("route_producer = ? AND provider_key = ? AND pricing_version = ? AND cleared_at IS NULL",
			string(k.Producer), k.Provider, k.PricingVersion).
		Updates(map[string]any{"cleared_at": at, "cleared_by": by})
	if res.Error != nil {
		return false, fmt.Errorf("billingbreakerrepo: clear %s: %w", k, res.Error)
	}
	return res.RowsAffected == 1, nil
}
