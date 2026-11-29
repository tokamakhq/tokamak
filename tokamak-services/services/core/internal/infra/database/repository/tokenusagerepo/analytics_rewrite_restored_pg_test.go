package tokenusagerepo

import (
	"context"
	"math"
	"net/url"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"tokamak/core/internal/domain/routinginsights"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database"
)

// TestRestoredAnalyticsRewrites runs only against a local restored copy of
// production (TOKAMAK_LOCAL_RESTORED_BENCH_DSN, a READ-ONLY session; the test
// refuses a writable one). For the two busiest organizations and the 7-, 30-
// and 90-day windows it checks that the routing snapshot and the Tools
// inference read equal the statements they replaced, then times both the way
// they were deployed and the way they are now: two warm-ups each, then five
// alternating runs, medians logged. It logs ranks and timings only, never
// identifiers or rows.
func TestRestoredAnalyticsRewrites(test *testing.T) {
	dsn := os.Getenv("TOKAMAK_LOCAL_RESTORED_BENCH_DSN")
	if dsn == "" {
		test.Skip("TOKAMAK_LOCAL_RESTORED_BENCH_DSN not set; requires a local restored copy")
	}
	parsed, err := url.Parse(dsn)
	require.NoError(test, err)
	parameters := parsed.Query()
	if parameters.Get("search_path") == "" {
		parameters.Set("search_path", "tokamak_core")
	}
	parsed.RawQuery = parameters.Encode()
	db, err := database.Connect(database.Config{DatabaseURL: parsed.String(), MaxIdle: 2, MaxOpen: 2, LogLevel: gormlogger.Silent})
	require.NoError(test, err)
	test.Cleanup(func() {
		connection, err := db.DB()
		require.NoError(test, err)
		require.NoError(test, connection.Close())
	})
	var readOnly string
	require.NoError(test, db.Raw("SHOW default_transaction_read_only").Scan(&readOnly).Error)
	require.Equal(test, "on", readOnly, "the restored DSN must open read-only sessions")

	ctx := context.Background()
	var organizations []int64
	require.NoError(test, db.Raw(`SELECT organization_id FROM token_usage WHERE organization_id IS NOT NULL
 GROUP BY organization_id ORDER BY COUNT(*) DESC LIMIT 2`).Scan(&organizations).Error)
	var latest time.Time
	require.NoError(test, db.Raw(`SELECT MAX(created_at) FROM token_usage`).Scan(&latest).Error)
	end := latest.UTC().Truncate(time.Hour).Add(time.Hour)
	repository := &TokenUsageGormRepository{db: db}

	for rank, organization := range organizations {
		scope := uint(organization)
		for _, days := range []int{7, 30, 90} {
			query := tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: &scope}, StartDate: end.Add(-time.Duration(days) * 24 * time.Hour), EndDate: end}
			granularity := routinginsights.DefaultGranularity(query.StartDate, query.EndDate)
			opts := routinginsights.Options{RecentCorrections: true}

			want, err := repository.legacyRoutingSnapshot(ctx, query, granularity, opts)
			require.NoError(test, err)
			got, err := repository.RoutingSnapshot(ctx, query, granularity, opts)
			require.NoError(test, err)
			roundRoutingMeans(&want)
			roundRoutingMeans(&got)
			require.Equal(test, want, got, "routing, organization rank %d, %d days", rank+1, days)

			where, args := rawScopeSQL(query.Scope, "r")
			args = append([]interface{}{query.StartDate, query.EndDate}, args...)
			wantTotals, wantRows := legacyToolInference(test, db, query)
			gotTotals, gotRows, err := repository.Inference(ctx, query)
			require.NoError(test, err)
			require.Equal(test, wantTotals, gotTotals, "tools totals, organization rank %d, %d days", rank+1, days)
			require.Equal(test, wantRows, gotRows, "tools rows, organization rank %d, %d days", rank+1, days)

			legacyTools := func() error {
				return repository.customPlanRead(ctx, func(tx *gorm.DB) error {
					var rows []map[string]interface{}
					return tx.Raw(legacyToolInferenceSQL(where), args...).Scan(&rows).Error
				})
			}
			for _, pair := range []struct {
				name           string
				before, after  func() error
				routedRequests int64
			}{
				{"routing", func() error { _, err := repository.legacyRoutingSnapshot(ctx, query, granularity, opts); return err },
					func() error { _, err := repository.RoutingSnapshot(ctx, query, granularity, opts); return err }, got.Totals.Requests},
				{"tools-inference", legacyTools, func() error { _, _, err := repository.Inference(ctx, query); return err }, gotTotals.Requests},
			} {
				before, after := alternateMedians(test, pair.before, pair.after)
				test.Logf("%s organization-rank=%d window=%dd requests=%d before_ms=%.0f after_ms=%.0f", pair.name, rank+1, days, pair.routedRequests, before, after)
			}
		}
	}
}

// roundRoutingMeans rounds the confidence means, the one float the two
// statements may sum in a different row order.
func roundRoutingMeans(snapshot *routinginsights.Snapshot) {
	round := func(metrics *routinginsights.Metrics) {
		if metrics.AvgConfidence != nil {
			rounded := math.Round(*metrics.AvgConfidence*1e9) / 1e9
			metrics.AvgConfidence = &rounded
		}
	}
	round(&snapshot.Totals)
	for i := range snapshot.ByTier {
		round(&snapshot.ByTier[i].Metrics)
	}
	for i := range snapshot.ByModel {
		round(&snapshot.ByModel[i].Metrics)
	}
	for i := range snapshot.ByTask {
		round(&snapshot.ByTask[i].Metrics)
	}
	for i := range snapshot.TaskModels {
		round(&snapshot.TaskModels[i].Metrics)
	}
}

// alternateMedians warms both reads twice, then times five alternating runs
// of each and returns the medians in milliseconds.
func alternateMedians(test *testing.T, before, after func() error) (float64, float64) {
	test.Helper()
	for range 2 {
		require.NoError(test, before())
		require.NoError(test, after())
	}
	var beforeSamples, afterSamples []float64
	timed := func(run func() error) float64 {
		start := time.Now()
		require.NoError(test, run())
		return float64(time.Since(start).Microseconds()) / 1000
	}
	for range 5 {
		beforeSamples = append(beforeSamples, timed(before))
		afterSamples = append(afterSamples, timed(after))
	}
	sort.Float64s(beforeSamples)
	sort.Float64s(afterSamples)
	return beforeSamples[2], afterSamples[2]
}
