package modelrepo

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tokamak/contract/dbutil"
	"tokamak/core/internal/infra/database"
)

// extraPool opens another pool on db's schema, for tests that need more
// concurrent connections than a fixture's pool of two.
func extraPool(t *testing.T, db *gorm.DB, size int) *gorm.DB {
	t.Helper()
	var schema string
	require.NoError(t, db.Raw(`SELECT current_schema()`).Scan(&schema).Error)
	dsn, err := dbutil.WithSearchPath(os.Getenv("TOKAMAK_CORE_TEST_DB_DSN"), schema)
	require.NoError(t, err)
	pool, err := database.Connect(database.Config{DatabaseURL: dsn, MaxOpen: size, MaxIdle: size})
	require.NoError(t, err)
	t.Cleanup(func() {
		if raw, err := pool.DB(); err == nil {
			_ = raw.Close()
		}
	})
	return pool
}

// waitForLockWaiters waits, up to 30 s, until at least n backends of this
// database are waiting on a heavyweight lock (a row, transaction or advisory
// lock) while running a statement that contains like.
func waitForLockWaiters(t *testing.T, db *gorm.DB, n int, like string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var waiting int
		require.NoError(t, db.Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND pid <> pg_backend_pid() AND query LIKE ?`,
			"%"+like+"%").Scan(&waiting).Error)
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d backend(s) blocked on a lock in %q (saw %d)", n, like, waiting)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
