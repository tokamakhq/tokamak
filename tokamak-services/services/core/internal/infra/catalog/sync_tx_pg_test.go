package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tokamak/contract/dbutil"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/transaction"
)

// syncTxDB opens a pool on a throwaway schema holding one table, rows, with
// row 1. extra is appended to the DSN as connection parameters.
func syncTxDB(t *testing.T, extra string) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	schema := "synctx_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	admin, err := database.Connect(database.Config{DatabaseURL: dsn, MaxOpen: 1, MaxIdle: 1})
	require.NoError(t, err)
	require.NoError(t, admin.Exec(fmt.Sprintf(`CREATE SCHEMA %q`, schema)).Error)
	t.Cleanup(func() {
		admin.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema))
		if raw, err := admin.DB(); err == nil {
			_ = raw.Close()
		}
	})
	dsn, err = dbutil.WithSearchPath(dsn, schema)
	require.NoError(t, err)
	if extra != "" {
		dsn += "&" + extra
	}
	db, err := database.Connect(database.Config{DatabaseURL: dsn, MaxOpen: 4, MaxIdle: 4})
	require.NoError(t, err)
	t.Cleanup(func() {
		if raw, err := db.DB(); err == nil {
			_ = raw.Close()
		}
	})
	require.NoError(t, db.Exec(`CREATE TABLE rows (id int PRIMARY KEY, v int NOT NULL DEFAULT 0)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO rows (id) VALUES (1)`).Error)
	return db
}

// a transaction Do starts is READ COMMITTED even when
// the server's default is REPEATABLE READ, and carries the lock budget.
func TestSyncTxOwnedTransactionIsReadCommittedPostgres(t *testing.T) {
	db := syncTxDB(t, "default_transaction_isolation=repeatable%20read")
	var def string
	require.NoError(t, db.Raw(`SHOW default_transaction_isolation`).Scan(&def).Error)
	require.Equal(t, "repeatable read", def, "the fixture's default")

	ctx := context.Background()
	var level, lockTimeout, statementTimeout string
	require.NoError(t, NewSyncTx(transaction.NewDatabase(db)).Do(ctx, func(ctx context.Context) error {
		tx := transaction.NewDatabase(db).GetTx(ctx)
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

// Do refuses to join an outer transaction that is not READ COMMITTED,
// before fn writes anything, and joins a READ COMMITTED one.
func TestSyncTxRefusesInheritedNonReadCommittedPostgres(t *testing.T) {
	db := syncTxDB(t, "")
	syncTx := NewSyncTx(transaction.NewDatabase(db))
	ctx := context.Background()
	for _, level := range []sql.IsolationLevel{sql.LevelRepeatableRead, sql.LevelSerializable} {
		called := false
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return syncTx.Do(transaction.WithTx(ctx, tx), func(ctx context.Context) error {
				called = true
				return nil
			})
		}, &sql.TxOptions{Isolation: level})
		require.ErrorIs(t, err, model.ErrCatalogTxIsolation, level.String())
		require.False(t, called, "%s: fn ran", level)
	}
	joined := false
	require.NoError(t, db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return syncTx.Do(transaction.WithTx(ctx, tx), func(ctx context.Context) error {
			joined = true
			return nil
		})
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted}))
	require.True(t, joined)
}

// a write blocked behind another transaction's row
// lock fails after the lock_timeout with ErrCatalogBusy, and the rollback
// undoes what the transaction wrote before it blocked.
func TestSyncTxBlockedWriterFailsBusyAndRollsBackPostgres(t *testing.T) {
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
		done <- NewSyncTx(tdb).Do(ctx, func(ctx context.Context) error {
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
		t.Fatal("the blocked writer hung")
	}
	close(release)
	require.NoError(t, <-holderDone)
	require.Error(t, err)
	require.True(t, errors.Is(err, model.ErrCatalogBusy), "got %v", err)
	require.Less(t, time.Since(start), 20*time.Second)
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM rows WHERE id = 2`).Scan(&n).Error)
	require.Zero(t, n, "rolled back")
}
