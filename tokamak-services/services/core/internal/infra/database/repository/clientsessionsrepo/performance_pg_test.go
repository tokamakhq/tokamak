package clientsessionsrepo

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/tokenusage"
)

type benchmarkSQL struct {
	recording  bool
	statements []benchmarkQuery
}

type benchmarkQuery struct {
	sql  string
	args []interface{}
}

func captureBenchmarkSQL(test testing.TB, db *gorm.DB) *benchmarkSQL {
	test.Helper()
	capture := &benchmarkSQL{}
	placeholders := regexp.MustCompile(`\$[0-9]+`)
	if err := db.Callback().Row().Before("gorm:row").Register("insights_benchmark_capture", func(query *gorm.DB) {
		if capture.recording {
			capture.statements = append(capture.statements, benchmarkQuery{sql: placeholders.ReplaceAllString(query.Statement.SQL.String(), "?"), args: append([]interface{}(nil), query.Statement.Vars...)})
		}
	}); err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { db.Callback().Row().Remove("insights_benchmark_capture") })
	return capture
}

func BenchmarkInsightsProjection(b *testing.B) {
	db := sessionsTestDB(b)
	rows := 100000
	if configured := os.Getenv("TOKAMAK_INSIGHTS_BENCH_ROWS"); configured != "" {
		parsed, err := strconv.Atoi(configured)
		if err != nil || parsed < 100000 || parsed > 2000000 {
			b.Fatal("TOKAMAK_INSIGHTS_BENCH_ROWS must be 100000..2000000")
		}
		rows = parsed
	}
	now := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	for _, sql := range []string{
		`INSERT INTO organizations(id, public_id, name, slug, enabled_features)
 SELECT 910000 + item, 'org_bench_' || item, 'Synthetic ' || item, 'bench-' || item, '{"insights":true}'::jsonb FROM generate_series(1,10) item`,
		`INSERT INTO users(id, issuer, subject, email, name, auth_provider)
 SELECT 920000 + item, 'synthetic', 'bench-' || item, 'bench-' || item || '@example.invalid', 'Synthetic ' || item,
 CASE WHEN item % 50 = 0 THEN 'service_account' ELSE 'jwt' END FROM generate_series(1,1000) item`,
		`INSERT INTO teams(id, organization_id, public_id, name, slug, kind_id)
 SELECT org.id * 100 + item, org.id, 'team_bench_' || org.id || '_' || item,
 'Synthetic team ' || item, 'team-' || item, (SELECT id FROM team_kinds WHERE organization_id IS NULL AND key='team') FROM organizations org CROSS JOIN generate_series(1,20) item WHERE org.id BETWEEN 910001 AND 910010`,
	} {
		if err := db.Exec(sql).Error; err != nil {
			b.Fatal(err)
		}
	}
	if err := db.Exec(`INSERT INTO client_sessions
 (id, organization_id, user_id, team_id, client_name, session_id, started_at, last_seen_at, models,
 prompts, api_requests, events, source, metered_requests, metered_cost_usd, reported_cost_usd)
 SELECT repeat(md5(item::text),2),
 CASE WHEN (item / 1000) % 10 < 7 THEN 910001 ELSE 910002 + (item / 10000) % 9 END,
 920001 + item % 1000,
 (CASE WHEN (item / 1000) % 10 < 7 THEN 910001 ELSE 910002 + (item / 10000) % 9 END) * 100 + 1 + item % 20,
 (ARRAY['claude-code','codex','opencode'])[1 + item % 3], 'synthetic-' || item,
 ?::timestamptz - make_interval(secs => (item::bigint * 7919 % 8035200)::int),
 LEAST(?::timestamptz, ?::timestamptz - make_interval(secs => (item::bigint * 7919 % 8035200)::int)
 + make_interval(mins => CASE WHEN item % 1000 = 0 THEN 4320 ELSE 1 + item % 480 END)),
 ARRAY['synthetic-model-' || item % 5], item % 100, item % 300, item % 500,
 (ARRAY['otel','mixed','api'])[1 + item % 3], item % 300,
 (item % 10000)::numeric / 1000000, (item % 10000)::numeric / 1000000
 FROM generate_series(1, ?) item`, now, now, now, rows).Error; err != nil {
		b.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO client_telemetry_events
 (id, user_id, organization_id, client_name, signal, name, operation, model, occurred_at, session_id, kind, attrs)
 SELECT repeat(md5(session.id || event.number),2), session.user_id, session.organization_id, session.client_name,
 'logs', 'synthetic.' || event.kind, 'chat', session.models[1], session.started_at,
 session.session_id, event.kind, '{"tool_name":"synthetic-tool"}'::jsonb
 FROM client_sessions session CROSS JOIN (VALUES ('1','api_request'), ('2','tool_result'), ('3','api_error')) event(number, kind)`).Error; err != nil {
		b.Fatal(err)
	}
	for _, table := range []string{"client_sessions", "client_telemetry_events", "users", "organizations", "teams"} {
		if err := db.Exec("ANALYZE " + table).Error; err != nil {
			b.Fatal(err)
		}
	}
	b.Logf("BENCH fixture=%d sessions, 10 orgs, 1000 principals (2%% agents), 93 days, 70%% dominant org, 1m..8h spans plus 3-day tail", rows)
	capture := captureBenchmarkSQL(b, db)
	orgID, teamID := uint(910001), uint(91000102)
	for _, scope := range []struct {
		name  string
		value tokenusage.AnalyticsScope
	}{
		{"org", tokenusage.AnalyticsScope{OrganizationID: &orgID}},
		{"team", tokenusage.AnalyticsScope{OrganizationID: &orgID, TeamID: &teamID}},
		{"person", tokenusage.AnalyticsScope{OrganizationID: &orgID, UserID: "920002"}},
	} {
		for _, days := range []int{7, 30, 92} {
			query := tokenusage.AnalyticsQuery{Scope: scope.value, StartDate: now.Add(-time.Duration(days) * 24 * time.Hour), EndDate: now}
			for _, operation := range []string{"insights", "members", "list-recent", "list-cost", "list-offset", "heatmap-hour", "heatmap-day", "heatmap-day-baseline", "heatmap-member"} {
				b.Run(fmt.Sprintf("%s/%dd/%s", scope.name, days, operation), func(b *testing.B) {
					repo := NewRepository(db)
					var legacy []benchmarkQuery
					run := func() {
						b.Helper()
						if len(legacy) > 0 {
							ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
							defer cancel()
							var total int64
							if err := db.WithContext(ctx).Raw(legacy[0].sql, legacy[0].args...).Scan(&total).Error; err != nil {
								b.Fatal(err)
							}
							var cells []clientsessions.Cell
							if err := db.WithContext(ctx).Raw(legacy[1].sql, legacy[1].args...).Scan(&cells).Error; err != nil {
								b.Fatal(err)
							}
							if total <= 0 || len(cells) == 0 {
								b.Fatal("empty baseline")
							}
							return
						}
						if operation == "insights" {
							result, err := repo.Insights(context.Background(), query)
							if err != nil {
								b.Fatal(err)
							}
							if len(result.ByTeam) == 0 || len(result.ByModel) == 0 || len(result.LengthDistribution) != len(clientsessions.LengthBuckets) {
								b.Fatal("empty Insights result")
							}
						} else if operation == "members" {
							result, err := repo.Members(context.Background(), query, 420, now)
							if err != nil || len(result) == 0 {
								b.Fatalf("members: count=%d err=%v", len(result), err)
							}
						} else if strings.HasPrefix(operation, "list") {
							options := clientsessions.ListOptions{Limit: 50}
							if operation == "list-cost" {
								options.Sort = "cost"
							}
							if operation == "list-offset" {
								options.Offset = 500
							}
							sessions, total, err := repo.List(context.Background(), query, options, now)
							if err != nil {
								b.Fatal(err)
							}
							if total <= 0 || len(sessions) > options.Limit {
								b.Fatalf("unexpected result: rows=%d total=%d", len(sessions), total)
							}
							for _, session := range sessions {
								if (session.UserID-920000)%50 == 0 {
									b.Fatal("service principal leaked into Insights")
								}
								if query.Scope.UserID != "" && fmt.Sprint(session.UserID) != query.Scope.UserID {
									b.Fatal("person scope escaped")
								}
								if query.Scope.TeamID != nil && (session.TeamID == nil || *session.TeamID != *query.Scope.TeamID) {
									b.Fatal("team scope escaped")
								}
							}
						} else {
							grain := clientsessions.GrainHourWeekday
							if strings.HasPrefix(operation, "heatmap-day") {
								grain = clientsessions.GrainDay
							}
							if operation == "heatmap-member" {
								grain = clientsessions.GrainMemberHour
							}
							result, err := repo.Heatmap(context.Background(), query, grain, 420)
							if err != nil {
								b.Fatal(err)
							}
							if result.TotalSessions <= 0 {
								b.Fatal("empty heatmap")
							}
						}
					}
					capture.statements = nil
					capture.recording = true
					run()
					capture.recording = false
					statements := capture.statements
					if operation == "heatmap-day-baseline" {
						if len(statements) != 2 {
							b.Fatalf("expected two baseline queries, got %d", len(statements))
						}
						legacy = append([]benchmarkQuery(nil), statements...)
						legacy[1].sql = strings.ReplaceAll(legacy[1].sql, "date_trunc('day'", "date_trunc('hour'")
						legacy[1].sql = strings.ReplaceAll(legacy[1].sql, "interval '1 day'", "interval '1 hour'")
						statements = legacy
					}
					if directory := os.Getenv("TOKAMAK_INSIGHTS_BENCH_PLANS"); directory != "" {
						if err := os.MkdirAll(directory, 0700); err != nil {
							b.Fatal(err)
						}
						for index, statement := range statements {
							var plan string
							if err := db.Raw("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+statement.sql, statement.args...).Scan(&plan).Error; err != nil {
								b.Fatal(err)
							}
							name := fmt.Sprintf("%s-%dd-%s-%d.json", scope.name, days, operation, index)
							if err := os.WriteFile(filepath.Join(directory, name), []byte(plan), 0600); err != nil {
								b.Fatal(err)
							}
						}
					}
					repo = NewRepository(db)
					for range 3 {
						run()
					}
					samples := make([]time.Duration, 0, b.N)
					b.ResetTimer()
					for range b.N {
						start := time.Now()
						run()
						samples = append(samples, time.Since(start))
					}
					b.StopTimer()
					sort.Slice(samples, func(left, right int) bool { return samples[left] < samples[right] })
					for _, percentile := range []int{50, 95, 100} {
						index := int(math.Ceil(float64(len(samples))*float64(percentile)/100)) - 1
						b.ReportMetric(float64(samples[index].Microseconds())/1000, fmt.Sprintf("p%d-ms", percentile))
					}
				})
			}
		}
	}
}
