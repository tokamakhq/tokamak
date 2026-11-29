package migrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
)

// TestBatchInsertRollupParity proves CreateBatchWithRollups reproduces the
// retired triggers' rollup semantics against a real schema at HEAD:
// grouped sums, request counts, COALESCE(”) project and COALESCE(0) org
// dimensions, request_id dedup that skips rollups for skipped rows, and
// additive upserts across consecutive batches.
func TestBatchInsertRollupParity(t *testing.T) {
	h := New(t)
	// Run at v068, not v064: v068 rebuilds both rollup conflict keys around
	// team_id, and Postgres index inference needs an exact match, so a stale
	// ON CONFLICT list fails with 42P10 at runtime. Pinning this test at an
	// older version is what let that ship unnoticed.
	h.MigrateTo(t, baselineVersion)

	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	repo := tokenusagerepo.NewTokenUsageGormRepository(gdb)
	ctx := context.Background()

	// Two rows in the same 5-minute bucket + one in the next bucket, same
	// grouping dimensions; plus a request_id duplicate that must be skipped
	// entirely (raw and rollups).
	base := time.Date(2026, 8, 25, 10, 2, 0, 0, time.UTC)
	rid := "req_parity_1"
	org := int64(0)
	mk := func(created time.Time, prompt, completion int, cost float64, requestID *string) *tokenusage.TokenUsage {
		return &tokenusage.TokenUsage{
			UserID:           "77",
			Model:            "vendor/parity-model",
			Provider:         "parity-provider",
			OrganizationID:   &org,
			PromptTokens:     prompt,
			CompletionTokens: completion,
			TotalTokens:      prompt + completion,
			EstimatedCostUSD: decimal.NewFromFloat(cost),
			RequestID:        requestID,
			Source:           "proxy",
			CreatedAt:        created,
		}
	}

	inserted, err := repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{
		mk(base, 100, 10, 0.10, &rid),
		mk(base.Add(time.Minute), 200, 20, 0.20, nil),
		mk(base.Add(5*time.Minute), 300, 30, 0.30, nil),
		mk(base, 100, 10, 0.10, &rid), // replay of the same request_id and evidence — skipped
	})
	require.NoError(t, err)
	require.Equal(t, int64(3), inserted, "duplicate request_id must be skipped")

	require.Equal(t, int64(3), h.QueryInt(t,
		`SELECT COUNT(*) FROM token_usage WHERE user_id = '77'`))

	// 5-minute rollup: bucket 10:00 holds two rows, bucket 10:05 one.
	require.Equal(t, int64(2), h.QueryInt(t,
		`SELECT request_count FROM token_usage_5min
		 WHERE user_id = '77' AND bucket_time = '2026-08-25 10:00:00+00'`))
	require.Equal(t, int64(330), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_5min
		 WHERE user_id = '77' AND bucket_time = '2026-08-25 10:00:00+00'`))
	require.Equal(t, int64(1), h.QueryInt(t,
		`SELECT request_count FROM token_usage_5min
		 WHERE user_id = '77' AND bucket_time = '2026-08-25 10:05:00+00'`))

	// Daily rollup: one row (project '' / org 0 dimensions), all three rows.
	require.Equal(t, int64(1), h.QueryInt(t,
		`SELECT COUNT(*) FROM token_usage_daily
		 WHERE user_id = '77' AND project_id = '' AND organization_id = 0`))
	require.Equal(t, int64(3), h.QueryInt(t,
		`SELECT request_count FROM token_usage_daily WHERE user_id = '77'`))
	require.Equal(t, int64(660), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_daily WHERE user_id = '77'`))
	require.Equal(t, int64(1), h.QueryInt(t,
		`SELECT COUNT(*) FROM token_usage_daily WHERE user_id = '77' AND estimated_cost_usd = 0.60`),
		"daily cost must sum only the inserted rows (0.10+0.20+0.30)")

	// A second batch upserts additively — the trigger's += semantics.
	inserted, err = repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{
		mk(base.Add(2*time.Minute), 50, 5, 0.05, nil),
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), inserted)
	require.Equal(t, int64(3), h.QueryInt(t,
		`SELECT request_count FROM token_usage_5min
		 WHERE user_id = '77' AND bucket_time = '2026-08-25 10:00:00+00'`))
	require.Equal(t, int64(4), h.QueryInt(t,
		`SELECT request_count FROM token_usage_daily WHERE user_id = '77'`))
}

// TestBatchInsertRollupTeamDimension covers the half of v068 the parity test
// above cannot reach: every row it inserts has a nil TeamID, so the writer's
// COALESCE(ins.team_id, 0) path and the team columns inside the rebuilt
// 7-column conflict keys are never exercised. A regression that dropped
// team_id from a SELECT/GROUP BY while leaving it in the ON CONFLICT target
// would keep that test green.
//
// Two properties matter and they pull in opposite directions: rows from
// DIFFERENT teams must not fold together, and rows from the SAME team must.
func TestBatchInsertRollupTeamDimension(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	repo := tokenusagerepo.NewTokenUsageGormRepository(gdb)
	ctx := context.Background()

	base := time.Date(2026, 8, 26, 9, 1, 0, 0, time.UTC)
	org := int64(0)
	teamA := int64(41)
	teamB := int64(42)
	mk := func(created time.Time, team *int64, prompt, completion int) *tokenusage.TokenUsage {
		return &tokenusage.TokenUsage{
			UserID:           "88",
			Model:            "vendor/team-model",
			Provider:         "team-provider",
			OrganizationID:   &org,
			TeamID:           team,
			PromptTokens:     prompt,
			CompletionTokens: completion,
			TotalTokens:      prompt + completion,
			EstimatedCostUSD: decimal.NewFromFloat(0.01),
			Source:           "proxy",
			CreatedAt:        created,
		}
	}

	// Same user, model, provider, org and bucket — team is the ONLY thing
	// separating these rows, so if the dimension is not in the grouping they
	// collapse into one rollup row.
	inserted, err := repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{
		mk(base, &teamA, 100, 10),
		mk(base.Add(time.Minute), &teamA, 200, 20),
		mk(base.Add(2*time.Minute), &teamB, 300, 30),
		mk(base.Add(3*time.Minute), nil, 400, 40),
	})
	require.NoError(t, err)
	require.Equal(t, int64(4), inserted)

	// Three distinct daily rows: team 41, team 42, and the unattributed rows
	// that COALESCE to 0. A missing team_id in the GROUP BY yields 1.
	require.Equal(t, int64(3), h.QueryInt(t,
		`SELECT COUNT(*) FROM token_usage_daily WHERE user_id = '88'`),
		"teams must not fold together, and NULL must land on its own 0 row")

	// Within team 41 the two rows DO fold: 110 + 220.
	require.Equal(t, int64(2), h.QueryInt(t,
		`SELECT request_count FROM token_usage_daily WHERE user_id = '88' AND team_id = 41`))
	require.Equal(t, int64(330), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_daily WHERE user_id = '88' AND team_id = 41`))
	require.Equal(t, int64(330), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_daily WHERE user_id = '88' AND team_id = 42`))
	require.Equal(t, int64(440), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_daily WHERE user_id = '88' AND team_id = 0`),
		"a nil TeamID must be stored as the 0 sentinel, not NULL")

	// Same split in the 5-minute rollup, whose conflict key was rebuilt too.
	require.Equal(t, int64(3), h.QueryInt(t,
		`SELECT COUNT(*) FROM token_usage_5min
		 WHERE user_id = '88' AND bucket_time = '2026-08-26 09:00:00+00'`))

	// A second batch must upsert additively onto the EXISTING team row rather
	// than inferring a different index or inserting a duplicate.
	inserted, err = repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{
		mk(base.Add(4*time.Minute), &teamA, 50, 5),
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), inserted)
	require.Equal(t, int64(3), h.QueryInt(t,
		`SELECT request_count FROM token_usage_daily WHERE user_id = '88' AND team_id = 41`))
	require.Equal(t, int64(385), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_daily WHERE user_id = '88' AND team_id = 41`))
	require.Equal(t, int64(3), h.QueryInt(t,
		`SELECT COUNT(*) FROM token_usage_daily WHERE user_id = '88'`),
		"the additive upsert must not create a fourth row")
}

// TestBatchRollupKeyDimensionUpsert proves the writer splits rollup rows by
// api_key_id, folds unattributed rows into the all-zeros sentinel, and
// upserts additively per key across batches.
func TestBatchRollupKeyDimensionUpsert(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	repo := tokenusagerepo.NewTokenUsageGormRepository(gdb)
	ctx := context.Background()

	base := time.Date(2026, 8, 25, 11, 2, 0, 0, time.UTC)
	keyA := "a3f1c5d2-8b4e-4f6a-9c7d-1e2f3a4b5c6d"
	keyB := "b4f1c5d2-8b4e-4f6a-9c7d-1e2f3a4b5c6e"
	mk := func(created time.Time, tokens int, key *string) *tokenusage.TokenUsage {
		return &tokenusage.TokenUsage{
			UserID:           "88",
			Model:            "vendor/key-model",
			Provider:         "key-provider",
			PromptTokens:     tokens,
			TotalTokens:      tokens,
			EstimatedCostUSD: decimal.NewFromFloat(0.01),
			APIKeyID:         key,
			Source:           "proxy",
			CreatedAt:        created,
		}
	}

	inserted, err := repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{
		mk(base, 10, &keyA),
		mk(base.Add(time.Minute), 20, &keyA),
		mk(base, 40, &keyB),
		mk(base, 80, nil),
	})
	require.NoError(t, err)
	require.Equal(t, int64(4), inserted)

	// One 5-minute rollup row per key (sentinel included), same bucket.
	require.Equal(t, int64(3), h.QueryInt(t,
		`SELECT COUNT(*) FROM token_usage_5min WHERE user_id = '88'`))
	require.Equal(t, int64(2), h.QueryInt(t,
		`SELECT request_count FROM token_usage_5min WHERE user_id = '88' AND api_key_id = $1`, keyA))
	require.Equal(t, int64(30), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_5min WHERE user_id = '88' AND api_key_id = $1`, keyA))
	require.Equal(t, int64(40), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_5min WHERE user_id = '88' AND api_key_id = $1`, keyB))
	require.Equal(t, int64(80), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_5min
		 WHERE user_id = '88' AND api_key_id = '00000000-0000-0000-0000-000000000000'`))

	// A second batch on keyA upserts additively into keyA's rows only.
	inserted, err = repo.CreateBatchWithRollups(ctx, []*tokenusage.TokenUsage{
		mk(base.Add(2*time.Minute), 5, &keyA),
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), inserted)
	require.Equal(t, int64(35), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_5min WHERE user_id = '88' AND api_key_id = $1`, keyA))
	require.Equal(t, int64(40), h.QueryInt(t,
		`SELECT total_tokens FROM token_usage_5min WHERE user_id = '88' AND api_key_id = $1`, keyB))
	require.Equal(t, int64(3), h.QueryInt(t,
		`SELECT request_count FROM token_usage_daily WHERE user_id = '88' AND api_key_id = $1`, keyA))
}
