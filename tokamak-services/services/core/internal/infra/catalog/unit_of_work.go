// Package catalog adapts infrastructure to the catalog admin ports.
package catalog

import (
	"context"
	"errors"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/catalogadmin"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/transaction"
)

// UnitOfWork runs a catalog admin write in one database transaction. The
// repositories act in it through the context, as every transaction-aware
// repository does.
type UnitOfWork struct {
	db    *transaction.Database
	repos catalogadmin.Repos
}

var _ catalogadmin.UnitOfWork = (*UnitOfWork)(nil)

// NewUnitOfWork wraps the transaction-aware database handle.
func NewUnitOfWork(db *transaction.Database, repos catalogadmin.Repos) *UnitOfWork {
	return &UnitOfWork{db: db, repos: repos}
}

// Do runs fn in one transaction, by the same rule as an inbox sync
// transaction (readCommitted): a transaction it starts is READ COMMITTED,
// which the price version writes and the re-reads under the model locks rely
// on, with a 5 s lock_timeout and a 30 s statement_timeout set locally. An
// outer transaction is reused only when it is READ COMMITTED; another level
// is an internal error, before fn runs. A write that ran out of its lock or
// statement budget comes back, after the rollback, as a conflict to retry
// (409), not a hang or a server error.
func (u *UnitOfWork) Do(ctx context.Context, fn func(context.Context, catalogadmin.Repos) error) error {
	err := readCommitted(ctx, u.db, func(ctx context.Context) error {
		return fn(ctx, u.repos)
	})
	switch {
	case errors.Is(err, model.ErrCatalogBusy):
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeConflict,
			"the catalog is busy with another change; retry", err, "6d2b8f41-a7c3-4e95-8b10-f3c9e2d4a576")
	case errors.Is(err, model.ErrCatalogTxIsolation):
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal,
			"catalog admin writes need a READ COMMITTED transaction", err, "a1e7c3d9-5f20-4b86-9c4e-0d8b2a6f1e37")
	}
	return err
}
