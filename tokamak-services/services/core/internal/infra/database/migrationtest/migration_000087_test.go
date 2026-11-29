package migrationtest

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// insertUsageSQL seeds one token_usage row with every rollup key column named
// explicitly.
//
// The key columns are passed rather than defaulted because the schema is ABOUT the
// key: the corrector matched six of the eight, and a helper that hid team_id and
// api_key_id would make the failing case unwritable.
//
// $1 user, $2 api key, $3 org, $4 team, $5 cost, $6 execution id, $7 created_at,
// $8 settled_at.
const insertUsageSQL = `
	INSERT INTO token_usage
	    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
	     api_key_id, organization_id, team_id,
	     estimated_cost_usd, execution_id, source, created_at, settled_at)
	VALUES ($1, 'gpt-5', 'openai', 10, 5, 15, $2, $3, $4, $5, $6, 'proxy', $7, $8)`

// bucketCostMicros reads a 5-minute or daily bucket's cost in micro-USD, or -1
// when the bucket does not exist.
//
// Micro-USD integers rather than a numeric string: numeric(24,12) renders with
// twelve decimals and the assertion should be about the amount, not about how
// PostgreSQL spells it. -1 rather than a Fatalf because "there is no bucket" is
// the exact state B2 is about, and a helper that killed the test there could not
// report it.
func bucketCostMicros(t *testing.T, h *Harness, table, user, apiKey string) int64 {
	t.Helper()
	var micros sql.NullInt64
	q := fmt.Sprintf(`
		SELECT (estimated_cost_usd * 1000000)::bigint
		  FROM %s
		 WHERE user_id = $1 AND api_key_id = $2`, table)
	err := h.DB.QueryRow(q, user, apiKey).Scan(&micros)
	if errors.Is(err, sql.ErrNoRows) {
		return -1
	}
	require.NoError(t, err)
	if !micros.Valid {
		return -1
	}
	return micros.Int64
}

// functionDef returns pg_get_functiondef for a guard signature.
func functionDef(t *testing.T, h *Harness, sig string) string {
	t.Helper()
	var def string
	require.NoError(t, h.DB.QueryRow(fmt.Sprintf(
		`SELECT pg_get_functiondef(%s.usage_maintenance_guard_oid($1))`, SchemaName),
		sig).Scan(&def))
	return def
}

// Test000087_ACostCorrectionFindsTheBucketWhenTwoAPIKeysShareIt is B1, and it is
// written as a before/after because the failure is the interesting half.
//

// Test000087_ASettlementsOwnUsageRowReachesBothRollups is B2.
//

// Test000087_AnAdoptedRowCorrectsTheAggregateWithoutDoubleCounting is the other
// half of B2, and the one the fold trigger must NOT touch.
//
// A pre-C2 attempt already has an analytics row, folded by the batch writer. The
// settle transaction ADOPTS it: cost corrected from the analytics estimate to the
// customer charge, seal stamped, both in one statement. That correction reaches
// the aggregates through trg_correct_token_usage_rollups, which applies the
// DELTA — so the bucket must end at the charge, and the request must be counted
// once. A fold trigger that also fired on this row would count it twice.
func Test000087_AnAdoptedRowCorrectsTheAggregateWithoutDoubleCounting(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	const (
		user   = "b2adopt"
		key    = "aaaaaaaa-3333-4000-8000-000000000001"
		exec   = "cccccccc-3333-4000-8000-000000000001"
		charge = "dddddddd-3333-4000-8000-000000000001"
		when   = "2026-03-12T05:22:00Z"
	)

	// C1: the analytics row and its buckets.
	h.Exec(t, insertUsageSQL, user, key, 7, 3, 0.4, exec, when, nil)
	h.DeriveRollups(t)
	require.Equal(t, int64(400000),
		bucketCostMicros(t, h, "token_usage_5min", user, key))

	// C2 adopts it.
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "2.000000000000")
	h.ExecTx(t,
		S(resolutionInsertSQL, exec, charge, 1.75, 1.75, 2),
		S(`UPDATE token_usage SET estimated_cost_usd = 1.75, settled_at = now()
		   WHERE execution_id = $1`, exec))

	require.Equal(t, int64(1750000),
		bucketCostMicros(t, h, "token_usage_5min", user, key),
		"the bucket must end at the customer charge, not at charge + estimate")
	require.Equal(t, int64(1750000),
		bucketCostMicros(t, h, "token_usage_daily", user, key))
	require.Equal(t, int64(1), h.QueryInt(t,
		`SELECT request_count FROM token_usage_5min WHERE user_id = $1`, user),
		"one request, counted once: the adoption is a correction and not a second row")
	require.Equal(t, int64(15), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_daily WHERE user_id = $1`, user))
	require.Equal(t, int64(1), h.QueryInt(t,
		`SELECT count(*) FROM token_usage_daily WHERE user_id = $1`, user))

	// And the invariant agrees: nothing is short.
	require.Equal(t, int64(0), h.QueryInt(t, `
		SELECT count(*) FROM settled_usage_rollup_shortfall(
		    '2026-03-01T00:00:00Z'::timestamptz, '2026-04-01T00:00:00Z'::timestamptz)
		 WHERE user_id = $1`, user))
}

// Test000087_TheDailyBucketKeyIsUTCOnANonUTCSession is B4.
//
// `DATE(created_at)` on a timestamptz is evaluated in the SESSION's TimeZone
// while every reader — the v2 usage API, the Spend tab, usage_analytics —
// computes its window in UTC. On a cluster running America/New_York a 02:00Z row
// therefore lands in the PREVIOUS day's bucket and the readers look in the other
// one.
//

// Test000087_ThePrecisionWideningIsNotGated is B3.
//
// the schema's Step A is a precision-only widening: PostgreSQL proves the cast is a
// no-op, so there is no rewrite and it cannot fail on data. The schema's own comment
// says so and then puts it inside the size gate with Step B, which does rewrite —
// so above the row limit the column RESTS at numeric(10,6), a $9,999.999999 cap
// on one row, while the WARNING tells the operator it is numeric(24,6) and that
// "every value the writers produce still fits".
//
