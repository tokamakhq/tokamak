package migrationtest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestUsagePartitionOnlineCreationDoesNotLockLiveParentExclusively(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	h.Exec(t, `SELECT ensure_usage_partition('2036-01-01T00:00:00Z')`)
	live, err := h.DB.Begin()
	require.NoError(t, err)
	defer live.Rollback()
	// An active writer holds this parent lock. It conflicts with ACCESS EXCLUSIVE
	// but not the SHARE UPDATE EXCLUSIVE required by ATTACH PARTITION.
	_, err = live.Exec(`LOCK TABLE ONLY token_usage IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = h.DB.ExecContext(ctx, `SELECT ensure_usage_partition('2036-01-01T00:00:00Z')`)
	require.NoError(t, err, "existing partition must return without table-lock acquisition")
	create, err := h.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer create.Rollback()
	_, err = create.ExecContext(ctx, `SELECT ensure_usage_partition('2036-02-01T00:00:00Z')`)
	require.NoError(t, err, "online ATTACH must coexist with a live writer")
	var exclusive bool
	err = create.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pid=pg_backend_pid() AND relation='token_usage'::regclass AND mode='AccessExclusiveLock')`).Scan(&exclusive)
	require.NoError(t, err)
	require.False(t, exclusive, "routine creation must not lock the parent exclusively")
	require.NoError(t, create.Commit())
	// Even with another DDL operation holding SUE, an already-created partition is
	// a catalog-only no-op and cannot queue behind that operation.
	require.NoError(t, live.Rollback())
	ddl, err := h.DB.Begin()
	require.NoError(t, err)
	defer ddl.Rollback()
	_, err = ddl.Exec(`LOCK TABLE ONLY token_usage IN SHARE UPDATE EXCLUSIVE MODE`)
	require.NoError(t, err)
	_, err = h.DB.ExecContext(ctx, `SELECT ensure_usage_partition('2036-02-01T00:00:00Z')`)
	require.NoError(t, err)
}

func TestUsagePartitionOnlineDefersBusyAndPopulatedDefault(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	var defaultName string
	require.NoError(t, h.DB.QueryRow(`SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid=i.inhrelid WHERE i.inhparent='token_usage'::regclass AND pg_get_expr(c.relpartbound,c.oid)='DEFAULT'`).Scan(&defaultName))
	busy, err := h.DB.Begin()
	require.NoError(t, err)
	defer busy.Rollback()
	_, err = busy.Exec(fmt.Sprintf(`LOCK TABLE %s IN ACCESS SHARE MODE`, pq.QuoteIdentifier(defaultName)))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = h.DB.ExecContext(ctx, `SELECT ensure_usage_partition('2037-01-01T00:00:00Z')`)
	require.Error(t, err)
	require.NoError(t, ctx.Err(), "busy DEFAULT must fail NOWAIT, not wait for a reader")
	require.NoError(t, busy.Rollback())
	h.Exec(t, `SELECT record_usage_batch('[{"user_id":"42","model":"test","provider":"test","source":"proxy","execution_id":"624879f0-867a-4257-acd4-b37d80b30024","prompt_tokens":1,"completion_tokens":0,"total_tokens":1,"estimated_cost_usd":0,"created_at":"2037-01-02T00:00:00Z"}]'::jsonb)`)
	_, err = h.DB.Exec(`SELECT ensure_usage_partition('2037-01-01T00:00:00Z')`)
	require.ErrorContains(t, err, "usage_partition_maintenance_required")
	require.EqualValues(t, 1, h.QueryInt(t, fmt.Sprintf(`SELECT count(*) FROM %s`, pq.QuoteIdentifier(defaultName))))
	require.EqualValues(t, 0, h.QueryInt(t, `SELECT count(*) FROM pg_class WHERE relname='token_usage_y2037m01'`), "deferred creation leaves no orphan table")
	// Historical DEFAULT facts must not cause a full scan under an exclusive lock
	// even when the requested future month itself contains no rows.
	_, err = h.DB.Exec(`SELECT ensure_usage_partition('2038-01-01T00:00:00Z')`)
	require.ErrorContains(t, err, "usage_partition_maintenance_required")
	// Preserve ALWAYS modes during explicit maintenance relocation.
	h.Exec(t, `ALTER TABLE token_usage ENABLE ALWAYS TRIGGER token_usage_identity_guard`)
	modes := func() string {
		var s string
		require.NoError(t, h.DB.QueryRow(`SELECT string_agg(tgname||':'||tgenabled::text,',' ORDER BY tgname) FROM pg_trigger WHERE tgrelid=$1::regclass AND NOT tgisinternal`, defaultName).Scan(&s))
		return s
	}
	before := modes()
	h.Exec(t, `SELECT relocate_usage_partition('2037-01-01T00:00:00Z')`)
	require.Equal(t, before, modes(), "maintenance must not downgrade ALWAYS guards to ordinary triggers")
	require.EqualValues(t, 1, h.QueryInt(t, `SELECT count(*) FROM token_usage_y2037m01`))
	require.EqualValues(t, 1, h.QueryInt(t, `SELECT sum(request_count) FROM token_usage_daily`))
}

func TestUsagePartitionRestrictedRuntimeCannotRelocate(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	runtimeDB := installBoundary(t, h)
	_, err := runtimeDB.Exec(`SELECT ensure_usage_partition('2039-01-01T00:00:00Z')`)
	require.NoError(t, err, "online creation remains available after installing the boundary")
	_, err = runtimeDB.Exec(`SELECT relocate_usage_partition('2039-02-01T00:00:00Z')`)
	require.ErrorContains(t, err, "permission denied")
	require.True(t, queryBool(t, h.DB, fmt.Sprintf(`SELECT usage_maintenance_boundary_installed(%s)`, quoteLiteral(boundaryRuntimeRole))))
}
