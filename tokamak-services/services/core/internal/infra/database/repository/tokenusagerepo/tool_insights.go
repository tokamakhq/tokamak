package tokenusagerepo

import (
	"context"
	"database/sql"
	"fmt"
	"gorm.io/gorm"
	"time"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/toolinsights"
)

func NewToolInsightsRepository(db *gorm.DB) toolinsights.Repository {
	return &TokenUsageGormRepository{db: db}
}

// Fixed vocabulary caps cardinality even for historical unvalidated headers.
// It mirrors clientidentity.Normalize: every alias there needs its branch here,
// which tool_insights_test.go checks in both directions.
const clientExpr = `CASE lower(trim(COALESCE(r.client_name,'')))
 WHEN 'claude' THEN 'claude-code' WHEN 'claude_code' THEN 'claude-code' WHEN 'claude-cli' THEN 'claude-code'
 WHEN 'codex' THEN 'codex-cli' WHEN 'codex_cli' THEN 'codex-cli' WHEN 'tokamak-app' THEN 'codex-app'
 WHEN 'codex_cli_rs' THEN 'codex-cli' WHEN 'codex-tui' THEN 'codex-cli' WHEN 'codex_exec' THEN 'codex-cli'
 WHEN 'dsh' THEN 'deepseek-harness' WHEN 'copilot-cli' THEN 'copilot'
 WHEN 'omp' THEN 'oh-my-pi' WHEN 'cowork' THEN 'claude-cowork'
 WHEN 'claude-code' THEN 'claude-code' WHEN 'codex-cli' THEN 'codex-cli' WHEN 'codex-app' THEN 'codex-app'
 WHEN 'opencode' THEN 'opencode' WHEN 'deepseek-harness' THEN 'deepseek-harness'
 WHEN 'copilot' THEN 'copilot' WHEN 'droid' THEN 'droid' WHEN 'oh-my-pi' THEN 'oh-my-pi'
 WHEN 'claude-cowork' THEN 'claude-cowork' WHEN 'pi' THEN 'pi' WHEN 'jan-agent' THEN 'jan-agent' ELSE 'unknown' END`

func (r *TokenUsageGormRepository) Inference(ctx context.Context, q tokenusage.AnalyticsQuery) (toolinsights.Row, []toolinsights.Row, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	where, args := rawScopeSQL(q.Scope, "r")
	args = append([]interface{}{q.StartDate, q.EndDate}, args...)
	var totals toolinsights.Row
	var rows []toolinsights.Row
	var aggregates []struct {
		toolinsights.Row `gorm:"embedded"`
		IsTotal          int
	}
	// One statement gives totals and tool groups the same PostgreSQL snapshot.
	// Distinct owners/keys and percentiles must be aggregated independently for
	// the total; summing per-tool values would double-count shared owners.
	query := toolInferenceSQL(where)
	if err := r.customPlanRead(ctx, func(tx *gorm.DB) error { return tx.Raw(query, args...).Scan(&aggregates).Error }); err != nil {
		return totals, nil, insightsError(ctx, err)
	}
	for _, aggregate := range aggregates {
		if aggregate.IsTotal == 1 {
			totals = aggregate.Row
		} else {
			rows = append(rows, aggregate.Row)
		}
	}
	return totals, rows, nil
}
func (r *TokenUsageGormRepository) Activity(ctx context.Context, q tokenusage.AnalyticsQuery) ([]toolinsights.Activity, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	where, args := rawScopeSQL(q.Scope, "r")
	args = append([]interface{}{q.StartDate, q.EndDate}, args...)
	var rows []toolinsights.Activity
	query := toolActivitySQL(where)
	if err := r.customPlanRead(ctx, func(tx *gorm.DB) error { return tx.Raw(query, args...).Scan(&rows).Error }); err != nil {
		return nil, insightsError(ctx, err)
	}
	return rows, nil
}

// customPlanRead plans a Tools read for this request's bounds. pgx caches each
// statement per pooled connection, and after five executions PostgreSQL may
// keep a generic plan that cannot see the window or scope. On a large organization's data
// the generic Activity plan lost its parallel scan (several times slower) and
// the generic Inference plan walked the organization index serially (roughly
// twice as slow). SET LOCAL
// confines the setting to one read-only transaction, so it never leaks to the
// pool; the pattern matches clientsessionsrepo.insightsEventsCustomPlan.
func (r *TokenUsageGormRepository) customPlanRead(ctx context.Context, read func(*gorm.DB) error) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL plan_cache_mode = force_custom_plan").Error; err != nil {
			return err
		}
		return read(tx)
	}, &sql.TxOptions{ReadOnly: true})
}

// toolInferenceSQL takes the time window as its first two placeholders,
// followed by rawScopeSQL's scope fragment.
//
// The window's requests are first folded per (raw client name, owner, key) —
// a hash of a few hundred groups where the window holds
// hundreds of thousands of requests — and every figure is then taken from those groups: counts
// and sums add up, owners and keys stay distinct because each group carries
// exactly one of each, and the mean is the summed durations over their count,
// the same numeric division AVG performs. The p95 still sees every duration:
// each group keeps its durations in an array the percentile reads unnested.
// Normalizing the client name once per group rather than per request, and
// counting distinct owners and keys over those groups rather than over every
// request, made the 30- and 90-day reads about 1.4 times faster on a large
// organization's data.
func toolInferenceSQL(scope string) string {
	where := "r.created_at>=? AND r.created_at<? AND r.source IN ('proxy','passthrough','image')" + scope
	return fmt.Sprintf(`WITH owner_keys AS MATERIALIZED (
 SELECT %s AS client, r.user_id, r.api_key_id,
  COUNT(*) AS requests, SUM(r.total_tokens) AS tokens, SUM(r.estimated_cost_usd) AS cost,
  SUM(r.estimated_cost_usd) FILTER (WHERE r.settled_at IS NOT NULL) AS settled_cost,
  COUNT(*) FILTER (WHERE r.status IS NOT NULL OR NULLIF(r.error_class,'') IS NOT NULL) AS known_status,
  COUNT(*) FILTER (WHERE r.status>=400 OR NULLIF(r.error_class,'') IS NOT NULL) AS failed,
  COUNT(*) FILTER (WHERE r.status=429) AS throttled,
  COUNT(*) FILTER (WHERE r.usage_reported IS TRUE) AS known_usage,
  SUM(r.duration_ms) AS duration_sum, COUNT(r.duration_ms) AS duration_count,
  array_agg(r.duration_ms) FILTER (WHERE r.duration_ms IS NOT NULL) AS durations
 FROM token_usage r WHERE %s
 GROUP BY r.client_name, r.user_id, r.api_key_id)
SELECT a.client, a.is_total, a.requests, a.active_owners, a.active_keys, a.tokens, a.usage_cost_usd, a.settled_usage_cost_usd,
 a.known_status, a.failed, a.throttled, a.known_usage, a.mean_latency_ms, p.p95_latency_ms
FROM (SELECT o.client, GROUPING(o.client) AS is_total, COALESCE(SUM(o.requests),0)::bigint AS requests,
  COUNT(DISTINCT o.user_id) AS active_owners, COUNT(DISTINCT o.api_key_id) AS active_keys,
  COALESCE(SUM(o.tokens),0)::bigint AS tokens, COALESCE(SUM(o.cost),0) AS usage_cost_usd,
  COALESCE(SUM(o.settled_cost),0) AS settled_usage_cost_usd,
  COALESCE(SUM(o.known_status),0)::bigint AS known_status, COALESCE(SUM(o.failed),0)::bigint AS failed,
  COALESCE(SUM(o.throttled),0)::bigint AS throttled, COALESCE(SUM(o.known_usage),0)::bigint AS known_usage,
  SUM(o.duration_sum) / NULLIF(SUM(o.duration_count),0) AS mean_latency_ms
 FROM owner_keys o GROUP BY GROUPING SETS ((o.client), ())) a
LEFT JOIN (SELECT o.client, GROUPING(o.client) AS is_total,
  PERCENTILE_CONT(0.95) WITHIN GROUP (ORDER BY d.duration_ms) AS p95_latency_ms
 FROM owner_keys o CROSS JOIN LATERAL unnest(o.durations) AS d(duration_ms)
 GROUP BY GROUPING SETS ((o.client), ())) p ON p.is_total = a.is_total AND p.client IS NOT DISTINCT FROM a.client
ORDER BY a.requests DESC, a.client ASC`, clientExpr, where)
}

// toolActivitySQL takes the same placeholders as toolInferenceSQL.
func toolActivitySQL(scope string) string {
	return `SELECT r.client_name AS client,
 COUNT(*) FILTER (WHERE signal='logs') AS logs,
 COUNT(*) FILTER (WHERE signal='metrics') AS metric_samples,
 COUNT(*) FILTER (WHERE signal='traces') AS spans,
 COUNT(*) FILTER (WHERE signal='traces' AND operation='execute_tool') AS reported_tool_executions,
 COUNT(*) FILTER (WHERE signal='traces' AND operation='execute_tool' AND failed) AS failed_tool_executions
 FROM client_telemetry_events r WHERE r.occurred_at>=? AND r.occurred_at<?` + scope + ` GROUP BY r.client_name ORDER BY r.client_name`
}

func insightsError(ctx context.Context, err error) error {
	return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "tool insights unavailable", "55157215-455c-4367-8441-7ab2d743b814")
}
