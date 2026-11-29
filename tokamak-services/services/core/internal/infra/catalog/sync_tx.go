package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/transaction"
)

// Lock budget of a catalog transaction it owns (inbox sync, catalog admin).
// The startup sync runs with no deadline of its own, so a write blocked
// behind an admin's lock must fail and roll back rather than hang boot's
// sync; an admin request blocked behind sync fails the same way.
const (
	syncLockTimeout      = "5s"
	syncStatementTimeout = "30s"
)

// SyncTx runs one model's share of an inbox-mode provider sync in one
// database transaction.
type SyncTx struct {
	db *transaction.Database
}

var _ model.CatalogTx = (*SyncTx)(nil)

// NewSyncTx wraps the transaction-aware database handle.
func NewSyncTx(db *transaction.Database) *SyncTx {
	return &SyncTx{db: db}
}

// Do runs fn in one transaction. A transaction it starts is READ COMMITTED
// whatever the server's default, with a 5 s lock_timeout and a 30 s
// statement_timeout set locally. An outer transaction in ctx is reused only
// when it is READ COMMITTED (otherwise ErrCatalogTxIsolation, before fn
// runs); it keeps its owner's timeouts. A lock or statement timeout comes
// back wrapped in ErrCatalogBusy, after the rollback.
func (t *SyncTx) Do(ctx context.Context, fn func(ctx context.Context) error) error {
	return readCommitted(ctx, t.db, fn)
}

// readCommitted is the catalog transaction rule shared by SyncTx and
// UnitOfWork: it joins an outer READ COMMITTED transaction (another level is
// ErrCatalogTxIsolation, before fn runs), or starts a READ COMMITTED one with
// the lock budget above; a lock or statement timeout is ErrCatalogBusy.
func readCommitted(ctx context.Context, db *transaction.Database, fn func(ctx context.Context) error) error {
	if outer, ok := ctx.Value(transaction.TransactionContextKey{}).(*gorm.DB); ok && outer != nil {
		var level string
		if err := outer.WithContext(ctx).Raw("SHOW transaction_isolation").Scan(&level).Error; err != nil {
			return fmt.Errorf("catalog sync: read the transaction isolation: %w", err)
		}
		if level != "read committed" {
			return fmt.Errorf("%w (the outer transaction is %s)", model.ErrCatalogTxIsolation, level)
		}
		return busy(ctx, fn(ctx))
	}
	err := db.GetTx(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, stmt := range []string{
			"SET LOCAL lock_timeout = '" + syncLockTimeout + "'",
			"SET LOCAL statement_timeout = '" + syncStatementTimeout + "'",
		} {
			if err := tx.Exec(stmt).Error; err != nil {
				return fmt.Errorf("catalog sync: bound the transaction: %w", err)
			}
		}
		return fn(transaction.WithTx(ctx, tx))
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	return busy(ctx, err)
}

// busy wraps a lock_timeout (55P03) or statement_timeout (57014) failure in
// ErrCatalogBusy. A cancelled or expired ctx also surfaces as 57014; that is
// the caller giving up, not the budget, and is returned as it is.
func busy(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "55P03" || pgErr.Code == "57014") {
		return fmt.Errorf("%w: %w", model.ErrCatalogBusy, err)
	}
	return err
}
