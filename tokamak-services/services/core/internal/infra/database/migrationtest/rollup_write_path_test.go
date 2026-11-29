package migrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/contract/dbutil"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
)

// TestTheBatchWriterCanStillFillTheRollupBuckets is the merge hazard between C2
// and main, and it is the reason this file exists rather than a comment.
//
// C2's rollup guard refuses any INSERT into token_usage_5min / token_usage_daily
// that arrives at pg_trigger_depth() <= 1. Its comment states the premise plainly:
// "they are maintained by the AFTER INSERT triggers on token_usage (the schema,
// the schema), which arrive NESTED". That premise was true when C2 was written.
//
// Main's the schema then RETIRED those triggers and moved the rollup arithmetic into
// Go — CreateBatchWithRollups writes the buckets itself, in one statement, at
// trigger depth ZERO. Merging the two without noticing leaves a guard whose
// premise is false and which therefore refuses the only remaining writer: every
// batched usage write fails, which is every usage write.
//
// This test runs the REAL repository against the REAL merged schema. It is not a
// reasoning exercise about trigger depth.
func TestTheBatchWriterCanStillFillTheRollupBuckets(t *testing.T) {
	h := New(t)
	// v080, and the pin has moved twice for two different reasons — both of which
	// still apply.
	//
	// v079 first: the writer's rollup upsert conflicts on eight columns ending in
	// api_key_id, and that column arrives with the schema. Below it the writer fails
	// 42703 against a schema it cannot write to.
	//
	// v080 now: the writer no longer touches the rollup tables at all. It calls
	// record_usage_batch, the owner-owned procedure this migration creates, so
	// that the usage-maintenance boundary can revoke the runtime's DML without
	// revoking the hot path with it.
	h.MigrateTo(t, baselineVersion)

	dsn := SkipIfNoDSN(t)
	bound, err := dbutil.WithSearchPath(dsn, SchemaName)
	require.NoError(t, err)
	gdb, err := gorm.Open(postgres.Open(bound), &gorm.Config{})
	require.NoError(t, err)

	repo := tokenusagerepo.NewTokenUsageGormRepository(gdb)
	execStr := uuid.New().String()
	now := time.Now()

	inserted, err := repo.CreateBatchWithRollups(context.Background(), []*tokenusage.TokenUsage{{
		UserID:           "4242",
		Model:            "gpt-5",
		Provider:         "openai",
		PromptTokens:     10,
		CompletionTokens: 5,
		TotalTokens:      15,
		ExecutionID:      &execStr,
		Source:           "proxy",
		CreatedAt:        now,
	}})
	require.NoError(t, err,
		"the batch writer is the ONLY thing that fills these buckets once 000064 "+
			"retired the triggers; if the rollup guard refuses it, every usage write fails")
	require.Equal(t, int64(1), inserted)

	var buckets int
	require.NoError(t, h.DB.QueryRow(
		`SELECT COUNT(*) FROM `+SchemaName+`.token_usage_5min WHERE user_id = '4242'`).Scan(&buckets))
	require.Equal(t, 1, buckets,
		"a usage row with no 5-minute bucket makes every later settlement correction "+
			"abort, holding the customer's credit over an analytics aggregate")

	// THE SECOND WRITE INTO THE SAME BUCKET, which is the common case and a
	// DIFFERENT code path: the first INSERT created the bucket, this one collides
	// and takes ON CONFLICT DO UPDATE. The insert guard and the update guard are
	// separate triggers, so covering only the first write proves only half of it —
	// and in production almost every write is the second kind.
	exec2 := uuid.New().String()
	inserted, err = repo.CreateBatchWithRollups(context.Background(), []*tokenusage.TokenUsage{{
		UserID:           "4242",
		Model:            "gpt-5",
		Provider:         "openai",
		PromptTokens:     7,
		CompletionTokens: 3,
		TotalTokens:      10,
		ExecutionID:      &exec2,
		Source:           "proxy",
		CreatedAt:        now,
	}})
	require.NoError(t, err,
		"the second usage row in a 5-minute window updates the bucket the first one "+
			"created; if the update guard refuses that, every write after the first "+
			"in each bucket fails")
	require.Equal(t, int64(1), inserted)

	var total int
	require.NoError(t, h.DB.QueryRow(
		`SELECT total_tokens FROM `+SchemaName+`.token_usage_5min WHERE user_id = '4242'`).Scan(&total))
	require.Equal(t, 25, total, "both rows must be summed into the one bucket")
}
