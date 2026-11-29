package main

import (
	"context"
	"database/sql"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/contract/dbutil"
)

// F1: the backfill writes price versions with plain SQL, so it
// must run at READ COMMITTED like the price repository, even when the
// server's default is REPEATABLE READ: an older snapshot could miss a
// version a repository writer committed before the backfill's locks.
func TestBackfillTransactionsAreReadCommittedPostgres(t *testing.T) {
	_, schema := newBackfillDB(t)
	dsn, err := dbutil.WithSearchPath(os.Getenv("TOKAMAK_CORE_TEST_DB_DSN"), schema)
	require.NoError(t, err)
	rr, err := sql.Open("postgres", dsn+"&default_transaction_isolation=repeatable%20read")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rr.Close() })
	ctx := context.Background()
	var def string
	require.NoError(t, rr.QueryRowContext(ctx, `SHOW default_transaction_isolation`).Scan(&def))
	require.Equal(t, "repeatable read", def, "the fixture's default")

	tx, err := beginTx(ctx, rr)
	require.NoError(t, err)
	var level string
	require.NoError(t, tx.QueryRowContext(ctx, `SHOW transaction_isolation`).Scan(&level))
	require.NoError(t, tx.Rollback())
	require.Equal(t, "read committed", level, "the dry run's transaction")

	level = ""
	_, err = executor{db: rr}.inTx(ctx, func(tx *sql.Tx) ([]op, error) {
		return nil, tx.QueryRowContext(ctx, `SHOW transaction_isolation`).Scan(&level)
	}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, "read committed", level, "a key's transaction")
}
