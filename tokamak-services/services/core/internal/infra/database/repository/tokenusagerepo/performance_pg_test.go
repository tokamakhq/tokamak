package tokenusagerepo

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"tokamak/core/internal/domain/routinginsights"
	"tokamak/core/internal/domain/tokenusage"
)

func BenchmarkAnalyticsReads(benchmark *testing.B) {
	db := analyticsTestDB(benchmark)
	rows := 100000
	if configured := os.Getenv("TOKAMAK_ANALYTICS_BENCH_ROWS"); configured != "" {
		var err error
		rows, err = strconv.Atoi(configured)
		require.NoError(benchmark, err)
		require.GreaterOrEqual(benchmark, rows, 100000)
		require.LessOrEqual(benchmark, rows, 2000000)
	}
	end := time.Date(2026, 10, 6, 13, 25, 40, 0, time.UTC)
	require.NoError(benchmark, db.Exec(`INSERT INTO organizations(id,public_id,name,slug)
 SELECT 910000+number,'org_bench_'||number,'Synthetic '||number,'bench-'||number FROM generate_series(1,10) number`).Error)
	require.NoError(benchmark, db.Exec(`INSERT INTO users(id,issuer,subject,email)
 SELECT 920000+number,'synthetic','bench-'||number,'bench-'||number||'@example.invalid' FROM generate_series(1,100) number`).Error)
	for offset := 0; offset < rows; offset += 5000 {
		require.NoError(benchmark, db.Exec(`SELECT record_usage_batch(jsonb_agg(jsonb_build_object(
 'user_id',(920001+number%100)::text,
 'organization_id',CASE WHEN number%10<7 THEN 910001 ELSE 910002+number%9 END,
 'model','synthetic-'||number%5,'provider','synthetic',
 'request_id','synthetic-'||number, 'api_key_id',md5((number%100)::text)::uuid,
 'source','proxy','prompt_tokens',100,'completion_tokens',50,'total_tokens',150,
 'estimated_cost_usd',0.000001234567,'provider_cost_usd',CASE WHEN number%7=0 THEN NULL ELSE 0.000000123456 END,
 'cost_basis',CASE WHEN number%7=0 THEN 'unknown' ELSE 'committed_charge' END,
 'duration_ms',10+number%10000,'status',CASE WHEN number%20=0 THEN 429 ELSE 200 END,
 'client_name',(ARRAY['claude-code','codex','opencode','unknown'])[1+number%4],
 'created_at',?::timestamptz-make_interval(secs=>(number::bigint*7919%8035200)::int),
 'routing_decision',CASE WHEN number%5=0 THEN '{"model_route":{"tier":"standard","confidence":0.85,"policy_version":1,"tier_rank":1,"reason":"synthetic","cached":true}}'::jsonb ELSE '{}'::jsonb END
 ))) FROM generate_series(?::bigint,?::bigint) number`, end, offset+1, offset+5000).Error)
	}
	require.NoError(benchmark, db.Exec(`INSERT INTO client_telemetry_events
 (id,organization_id,user_id,signal,client_name,name,operation,model,occurred_at)
 SELECT repeat(md5(request_id),2),organization_id,user_id::bigint,'traces',client_name,
 'synthetic','execute_tool',model,created_at FROM token_usage WHERE id%5=0`).Error)
	for _, table := range []string{"token_usage", "token_usage_5min", "token_usage_daily", "client_telemetry_events", "users"} {
		require.NoError(benchmark, db.Exec("ANALYZE "+table).Error)
	}
	benchmark.Logf("fixture=analytics-v1 rows=%d orgs=10 owners=100 window=93d hot-org=70%% rollups=real-batch-writer", rows)
	repository := &TokenUsageGormRepository{db: db}
	hot, sparse := uint(910001), uint(910002)
	for _, scope := range []struct {
		name         string
		organization *uint
	}{{"hot", &hot}, {"sparse", &sparse}} {
		for _, days := range []int{7, 30, 92} {
			query := tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: scope.organization}, StartDate: end.Add(-time.Duration(days) * 24 * time.Hour), EndDate: end}
			operations := []struct {
				name string
				run  func() error
			}{
				{"totals-raw", func() error { _, err := repository.baselineAnalyticsTotals(context.Background(), query); return err }},
				{"totals", func() error { _, err := repository.GetAnalyticsTotals(context.Background(), query); return err }},
				{"series", func() error {
					_, err := repository.GetAnalyticsGroupedSeries(context.Background(), query, tokenusage.ActivityDay, tokenusage.BreakdownModel, 5)
					return err
				}},
				{"breakdown", func() error {
					_, _, err := repository.GetAnalyticsBreakdown(context.Background(), query, tokenusage.BreakdownModel, tokenusage.BreakdownSortCost, 50, 0)
					return err
				}},
				{"reliability", func() error { _, err := repository.GetAnalyticsReliability(context.Background(), query); return err }},
				{"tools-inference", func() error { _, _, err := repository.Inference(context.Background(), query); return err }},
				{"tools-activity", func() error { _, err := repository.Activity(context.Background(), query); return err }},
				{"cost-baseline", func() error { _, err := repository.baselineCostToServe(context.Background(), query); return err }},
				{"cost", func() error { _, err := repository.GetAnalyticsCostToServe(context.Background(), query); return err }},
				{"routing", func() error {
					_, err := repository.RoutingSnapshot(context.Background(), query, routinginsights.GranularityDay, routinginsights.Options{})
					return err
				}},
			}
			for _, operation := range operations {
				benchmark.Run(fmt.Sprintf("%s/%dd/%s", scope.name, days, operation.name), func(benchmark *testing.B) {
					benchmarkAnalyticsRead(benchmark, db, operation.run)
				})
			}
		}
	}
}

func benchmarkAnalyticsRead(benchmark *testing.B, db *gorm.DB, run func() error) {
	benchmark.Helper()
	type statement struct {
		query     string
		arguments []interface{}
	}
	var statements []statement
	recording := true
	placeholders := regexp.MustCompile(`\$[0-9]+`)
	require.NoError(benchmark, db.Callback().Row().Before("gorm:row").Register("analytics_capture", func(query *gorm.DB) {
		if recording {
			statements = append(statements, statement{placeholders.ReplaceAllString(query.Statement.SQL.String(), "?"), append([]interface{}{}, query.Statement.Vars...)})
		}
	}))
	defer db.Callback().Row().Remove("analytics_capture")
	require.NoError(benchmark, run())
	recording = false
	directory := os.Getenv("TOKAMAK_ANALYTICS_BENCH_ARTIFACTS")
	name := regexp.MustCompile(`[^a-zA-Z0-9-]`).ReplaceAllString(benchmark.Name(), "-")
	if directory != "" {
		require.NoError(benchmark, os.MkdirAll(directory, 0700))
		for index, captured := range statements {
			var plan string
			require.NoError(benchmark, db.Raw("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+captured.query, captured.arguments...).Scan(&plan).Error)
			require.NoError(benchmark, os.WriteFile(filepath.Join(directory, fmt.Sprintf("%s-plan-%d.json", name, index)), []byte(plan), 0600))
		}
	}
	for range 3 {
		require.NoError(benchmark, run())
	}
	samples := make([]float64, 0, benchmark.N)
	benchmark.ResetTimer()
	for range benchmark.N {
		start := time.Now()
		require.NoError(benchmark, run())
		samples = append(samples, float64(time.Since(start).Nanoseconds())/1e6)
	}
	benchmark.StopTimer()
	if directory != "" {
		encoded, err := json.Marshal(samples)
		require.NoError(benchmark, err)
		require.NoError(benchmark, os.WriteFile(filepath.Join(directory, name+"-samples-ms.json"), encoded, 0600))
	}
	sort.Float64s(samples)
	for _, percentile := range []int{50, 95, 100} {
		index := int(math.Ceil(float64(len(samples))*float64(percentile)/100)) - 1
		benchmark.ReportMetric(samples[index], fmt.Sprintf("p%d-ms", percentile))
	}
}
