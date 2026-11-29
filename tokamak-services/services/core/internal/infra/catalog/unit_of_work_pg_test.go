package catalog

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/catalogadmin"
	"tokamak/core/internal/infra/database/transaction"
)

// F1: the catalog admin's price writes rely on READ
// COMMITTED, so a transaction the unit of work starts is READ COMMITTED
// even when the server's default is REPEATABLE READ, with the same lock
// budget as an inbox sync transaction.
func TestUnitOfWorkOwnedTransactionIsReadCommittedPostgres(t *testing.T) {
	db := syncTxDB(t, "default_transaction_isolation=repeatable%20read")
	tdb := transaction.NewDatabase(db)
	var level, lockTimeout, statementTimeout string
	require.NoError(t, NewUnitOfWork(tdb, catalogadmin.Repos{}).Do(context.Background(), func(ctx context.Context, _ catalogadmin.Repos) error {
		tx := tdb.GetTx(ctx)
		if err := tx.Raw(`SHOW transaction_isolation`).Scan(&level).Error; err != nil {
			return err
		}
		if err := tx.Raw(`SHOW lock_timeout`).Scan(&lockTimeout).Error; err != nil {
			return err
		}
		return tx.Raw(`SHOW statement_timeout`).Scan(&statementTimeout).Error
	}))
	require.Equal(t, "read committed", level)
	require.Equal(t, "5s", lockTimeout)
	require.Equal(t, "30s", statementTimeout)
}

// F1: the unit of work refuses to join an outer transaction that is not
// READ COMMITTED, before fn runs, and joins a READ COMMITTED one.
func TestUnitOfWorkRefusesInheritedNonReadCommittedPostgres(t *testing.T) {
	db := syncTxDB(t, "")
	uow := NewUnitOfWork(transaction.NewDatabase(db), catalogadmin.Repos{})
	ctx := context.Background()
	for _, level := range []sql.IsolationLevel{sql.LevelRepeatableRead, sql.LevelSerializable} {
		called := false
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return uow.Do(transaction.WithTx(ctx, tx), func(context.Context, catalogadmin.Repos) error {
				called = true
				return nil
			})
		}, &sql.TxOptions{Isolation: level})
		require.Error(t, err, level.String())
		require.False(t, called, "%s: fn ran", level)
	}
	joined := false
	require.NoError(t, db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return uow.Do(transaction.WithTx(ctx, tx), func(context.Context, catalogadmin.Repos) error {
			joined = true
			return nil
		})
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted}))
	require.True(t, joined)
}

// Lock budget: an admin write blocked behind another transaction's row lock
// fails after the lock_timeout with a typed conflict (HTTP 409, retry), not
// a hang or a 500, and the rollback undoes what it wrote before it blocked.
func TestUnitOfWorkBlockedWriteFailsAsConflictPostgres(t *testing.T) {
	db := syncTxDB(t, "")
	ctx := context.Background()
	locked := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`SELECT id FROM rows WHERE id = 1 FOR UPDATE`).Error; err != nil {
				return err
			}
			close(locked)
			<-release
			return nil
		})
	}()
	select {
	case <-locked:
	case <-time.After(30 * time.Second):
		t.Fatal("the holder did not lock row 1")
	}

	tdb := transaction.NewDatabase(db)
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		done <- NewUnitOfWork(tdb, catalogadmin.Repos{}).Do(ctx, func(ctx context.Context, _ catalogadmin.Repos) error {
			if err := tdb.GetTx(ctx).Exec(`INSERT INTO rows (id) VALUES (2)`).Error; err != nil {
				return err
			}
			return tdb.GetTx(ctx).Exec(`UPDATE rows SET v = 1 WHERE id = 1`).Error
		})
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		close(release)
		t.Fatal("the blocked admin write hung")
	}
	close(release)
	require.NoError(t, <-holderDone)
	require.Error(t, err)
	var pe *platformerrors.PlatformError
	require.True(t, errors.As(err, &pe), "want a platform error, got %v", err)
	require.Equal(t, platformerrors.ErrorTypeConflict, pe.Type, "%v", err)
	require.Less(t, time.Since(start), 20*time.Second)
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM rows WHERE id = 2`).Scan(&n).Error)
	require.Zero(t, n, "rolled back")
}
