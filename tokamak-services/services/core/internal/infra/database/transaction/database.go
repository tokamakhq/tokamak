package transaction

import (
	"context"

	"gorm.io/gorm"
	"tokamak/core/internal/infra/database/gormgen"
)

type TransactionContextKey struct{}

func WithTx(ctx context.Context, tx *gorm.DB) context.Context {
	return context.WithValue(ctx, TransactionContextKey{}, tx)
}

type Database struct {
	db *gorm.DB
}

func (t *Database) GetTx(ctx context.Context) *gorm.DB {
	if tx, ok := ctx.Value(TransactionContextKey{}).(*gorm.DB); ok {
		return tx
	}
	return t.db
}

func (t *Database) GetQuery(ctx context.Context) *gormgen.Query {
	db := t.GetTx(ctx)
	return gormgen.Use(db)
}

// WithinTransaction runs fn inside a single Postgres transaction. Repos
// reached via GetTx(ctx) automatically participate because the transaction
// handle is threaded via the context. If fn returns an error the tx is
// rolled back, otherwise it commits. Nested calls reuse the outer tx (gorm
// already supports SAVEPOINT-based nesting under the hood).
//
// This is the preferred way to compose multi-write sequences that must
// stay atomic.
func (t *Database) WithinTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	if existing, ok := ctx.Value(TransactionContextKey{}).(*gorm.DB); ok && existing != nil {
		// Already inside a transaction — reuse it. gorm.Transaction would
		// open a savepoint, but for our use case (composing services that
		// each may or may not be tx-aware) flat reuse is simpler and still
		// rolls back atomically on error.
		return fn(ctx)
	}
	return t.db.Transaction(func(tx *gorm.DB) error {
		return fn(WithTx(ctx, tx))
	})
}

func NewDatabase(db *gorm.DB) *Database {
	return &Database{db}
}
