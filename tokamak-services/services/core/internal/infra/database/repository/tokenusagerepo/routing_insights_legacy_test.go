package tokenusagerepo

// The routing report as it read before the single-scan statement (2026-10). It is kept verbatim as the oracle the current statement is compared
// against: the same snapshot from the same rows, group for group.

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/routinginsights"
	"tokamak/core/internal/domain/tokenusage"
)

const legacyRoutingMetricColumns = `
  COUNT(*) AS requests,
  COALESCE(SUM(total_tokens), 0) AS tokens,
  COALESCE(SUM(estimated_cost_usd), 0) AS spend_usd,
  COUNT(*) FILTER (WHERE baseline_cost IS NOT NULL) AS baseline_requests,
  COALESCE(SUM(estimated_cost_usd) FILTER (WHERE baseline_cost IS NOT NULL), 0) AS baseline_spend_usd,
  COALESCE(SUM(baseline_cost), 0) AS baseline_cost_usd,
  COUNT(*) FILTER (WHERE failed) AS errors,
  COUNT(*) FILTER (WHERE truncated) AS truncated,
  COUNT(*) FILTER (WHERE cached) AS cached,
  COUNT(*) FILTER (WHERE reason = 'low_confidence_escalated') AS escalated,
  COUNT(*) FILTER (WHERE reason = 'classifier_failed') AS fallbacks,
  COUNT(*) FILTER (WHERE task_applied) AS task_applied,
  COUNT(*) FILTER (WHERE correction_p IS NOT NULL AND NOT cached) AS follow_ups,
  COUNT(*) FILTER (WHERE correction AND NOT cached) AS corrections,
  COUNT(*) FILTER (WHERE correction_p IS NOT NULL AND NOT cached AND previous_model <> '') AS remembered,
  COUNT(*) FILTER (WHERE reason = 'correction_escalated' AND NOT cached) AS correction_escalated,
  COUNT(*) FILTER (WHERE sticky) AS sticky,
  PERCENTILE_CONT(0.5) WITHIN GROUP (ORDER BY duration_ms) AS p50_latency_ms,
  PERCENTILE_CONT(0.95) WITHIN GROUP (ORDER BY duration_ms) AS p95_latency_ms,
  PERCENTILE_CONT(0.5) WITHIN GROUP (ORDER BY time_to_first_token_ms) AS p50_ttft_ms,
  AVG(confidence) AS avg_confidence,
  COUNT(*) FILTER (WHERE cls_tokens > 0) AS classifier_calls,
  COALESCE(SUM(cls_tokens) FILTER (WHERE cls_tokens > 0), 0) AS classifier_input_tokens,
  PERCENTILE_CONT(0.5) WITHIN GROUP (ORDER BY cls_ms) FILTER (WHERE cls_tokens > 0) AS classifier_p50_ms,
  PERCENTILE_CONT(0.95) WITHIN GROUP (ORDER BY cls_ms) FILTER (WHERE cls_tokens > 0) AS classifier_p95_ms,
  MIN(tier_rank) AS tier_rank,
  MIN(created_at) AS first_seen,
  MAX(created_at) AS last_seen`

const legacyRoutedRows = `
SELECT r.created_at, r.model, r.estimated_cost_usd, r.total_tokens, r.duration_ms, r.time_to_first_token_ms,
  (r.status >= 400 OR NULLIF(r.error_class, '') IS NOT NULL) AS failed,
  (r.finish_reason IN ('length', 'max_tokens', 'max_output_tokens')) AS truncated,
  COALESCE(mr->>'tier', '') AS tier,
  COALESCE(mr->>'reason', '') AS reason,
  COALESCE(mr->>'classifier', '') AS classifier,
  COALESCE(mr->>'task', '') AS task,
  COALESCE(jsonb_typeof(mr->'task_applied') = 'boolean' AND (mr->>'task_applied')::boolean, false) AS task_applied,
  COALESCE(mr->>'picked_by', '') AS picked_by,
  COALESCE(mr->>'policy_scope', '') AS policy_scope,
  CASE WHEN jsonb_typeof(mr->'policy_version') = 'number' THEN (mr->>'policy_version')::int END AS policy_version,
  CASE WHEN jsonb_typeof(mr->'tier_rank') = 'number' THEN (mr->>'tier_rank')::int END AS tier_rank,
  CASE WHEN jsonb_typeof(mr->'confidence') = 'number' THEN (mr->>'confidence')::float8 END AS confidence,
  CASE WHEN jsonb_typeof(mr->'baseline_cost_usd') IN ('string', 'number')
        AND (mr->>'baseline_cost_usd') ~ '^-{0,1}[0-9]+(\.[0-9]+){0,1}$'
       THEN (mr->>'baseline_cost_usd')::numeric END AS baseline_cost,
  COALESCE(jsonb_typeof(mr->'cached') = 'boolean' AND (mr->>'cached')::boolean, false) AS cached,
  CASE WHEN jsonb_typeof(mr->'classifier_input_tokens') = 'number' THEN (mr->>'classifier_input_tokens')::bigint END AS cls_tokens,
  CASE WHEN jsonb_typeof(mr->'classifier_latency_ms') = 'number' THEN (mr->>'classifier_latency_ms')::float8 END AS cls_ms,
  COALESCE(r.request_id, '') AS request_id,
  COALESCE(jsonb_typeof(mr->'correction') = 'boolean' AND (mr->>'correction')::boolean, false) AS correction,
  CASE WHEN jsonb_typeof(mr->'correction_probability') = 'number' THEN (mr->>'correction_probability')::float8 END AS correction_p,
  COALESCE(jsonb_typeof(mr->'sticky') = 'boolean' AND (mr->>'sticky')::boolean, false) AS sticky,
  COALESCE(mr->>'previous_model', '') AS previous_model,
  COALESCE(mr->>'previous_tier', '') AS previous_tier,
  CASE WHEN jsonb_typeof(mr->'previous_tier_rank') = 'number' THEN (mr->>'previous_tier_rank')::int END AS previous_tier_rank
FROM (SELECT r.*, r.routing_decision->'model_route' AS mr FROM token_usage r
      WHERE r.created_at >= ? AND r.created_at < ? AND r.routing_decision->'model_route' IS NOT NULL%s) r`

func (r *TokenUsageGormRepository) legacyRoutingSnapshot(ctx context.Context, q tokenusage.AnalyticsQuery, g routinginsights.Granularity, opts routinginsights.Options) (routinginsights.Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	trunc := "day"
	if g == routinginsights.GranularityHour {
		trunc = "hour"
	}
	var out routinginsights.Snapshot
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		scope, scopeArgs := rawScopeSQL(q.Scope, "r")
		args := append([]interface{}{q.StartDate, q.EndDate}, scopeArgs...)

		grouped := fmt.Sprintf(`WITH f AS (
SELECT x.*, CASE WHEN x.confidence IS NOT NULL THEN LEAST(width_bucket(x.confidence, 0, 1, 10), 10) END AS conf_bucket,
       date_trunc('%s', x.created_at AT TIME ZONE 'UTC') AS bucket
FROM (%s) x)
SELECT GROUPING(tier, model, reason, conf_bucket, policy_scope, policy_version, bucket, classifier, task, picked_by,
         previous_tier, previous_tier_rank, previous_model) AS g,
  tier, model, reason, conf_bucket, policy_scope, policy_version, bucket, classifier, task, picked_by,
  previous_tier, previous_tier_rank, previous_model, %s
FROM f
GROUP BY GROUPING SETS ((), (tier), (model), (reason), (conf_bucket), (policy_scope, policy_version), (bucket, tier), (classifier),
  (task), (task, model), (picked_by), (previous_tier, previous_tier_rank), (previous_model))`,
			trunc, fmt.Sprintf(legacyRoutedRows, scope), legacyRoutingMetricColumns)
		var rows []routingGroupRow
		if err := tx.Raw(grouped, args...).Scan(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			switch row.G {
			case maskTotal:
				out.Totals = row.metrics()
				out.Sessions = routinginsights.SessionMetrics{
					FollowUps: row.FollowUps, Corrections: row.Corrections, Remembered: row.Remembered,
					Escalated: row.CorrEscalated, Sticky: row.Sticky,
				}
				out.Classifier = routinginsights.ClassifierMetrics{
					Calls: row.ClassifierCalls, InputTokens: row.ClassifierInputTokens,
					P50MS: row.ClassifierP50MS, P95MS: row.ClassifierP95MS,
				}
			case maskTier:
				rank := 0
				if row.TierRank != nil {
					rank = *row.TierRank
				}
				out.ByTier = append(out.ByTier, routinginsights.TierRow{Tier: textOf(row.Tier), Rank: rank, Metrics: row.metrics()})
			case maskModel:
				out.ByModel = append(out.ByModel, routinginsights.ModelRow{Model: textOf(row.Model), Metrics: row.metrics()})
			case maskReason:
				out.Reasons = append(out.Reasons, routinginsights.Count{Key: textOf(row.Reason), Requests: row.Requests})
			case maskConfidence:
				if row.ConfBucket != nil {
					out.Confidence = append(out.Confidence, routinginsights.ConfidenceBucket{Lower: float64(*row.ConfBucket-1) / 10, Requests: row.Requests})
				}
			case maskPolicy:
				pv := routinginsights.PolicyVersion{Scope: textOf(row.PolicyScope), Requests: row.Requests}
				if row.PolicyVersion != nil {
					pv.Version = *row.PolicyVersion
				}
				if row.FirstSeen != nil {
					pv.FirstSeen = row.FirstSeen.UTC()
				}
				if row.LastSeen != nil {
					pv.LastSeen = row.LastSeen.UTC()
				}
				out.Policies = append(out.Policies, pv)
			case maskSeries:
				if row.Bucket != nil {
					out.Series = append(out.Series, routinginsights.SeriesPoint{
						Bucket: row.Bucket.UTC(), Tier: textOf(row.Tier), Requests: row.Requests,
						SpendUSD: row.SpendUSD, BaselineCostUSD: row.BaselineCostUSD, BaselineSpend: row.BaselineSpendUSD,
					})
				}
			case maskTask:
				out.ByTask = append(out.ByTask, routinginsights.TaskRow{Task: textOf(row.Task), Metrics: row.metrics()})
			case maskTaskModel:
				out.TaskModels = append(out.TaskModels, routinginsights.TaskModelRow{Task: textOf(row.Task), Model: textOf(row.Model), Metrics: row.metrics()})
			case maskPrevTier:
				if row.FollowUps > 0 && textOf(row.PreviousTier) != "" {
					out.ByPreviousTier = append(out.ByPreviousTier, routinginsights.CorrectionRow{
						Tier: textOf(row.PreviousTier), Rank: row.PreviousRank, FollowUps: row.FollowUps, Corrections: row.Corrections,
					})
				}
			case maskPrevModel:
				if row.FollowUps > 0 && textOf(row.PreviousModel) != "" {
					out.ByPreviousModel = append(out.ByPreviousModel, routinginsights.CorrectionRow{
						Model: textOf(row.PreviousModel), FollowUps: row.FollowUps, Corrections: row.Corrections,
					})
				}
			case maskPickedBy:
				out.PickedBy = append(out.PickedBy, routinginsights.Count{Key: textOf(row.PickedBy), Requests: row.Requests})
			case maskClassifier:
				out.Classifiers = append(out.Classifiers, routinginsights.ClassifierRow{
					Classifier: textOf(row.Classifier), Calls: row.ClassifierCalls, InputTokens: row.ClassifierInputTokens,
				})
			}
		}

		rejected := fmt.Sprintf(`SELECT COALESCE(rej->>'model', '') AS model, COALESCE(rej->>'tier', '') AS tier,
  COALESCE(rej->>'reason', '') AS reason, COUNT(*) AS requests
FROM (SELECT r.routing_decision->'model_route'->'rejected' AS rejected FROM token_usage r
      WHERE r.created_at >= ? AND r.created_at < ? AND r.routing_decision->'model_route' IS NOT NULL%s) r
CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(r.rejected) = 'array' THEN r.rejected ELSE '[]'::jsonb END) rej
GROUP BY 1, 2, 3 ORDER BY requests DESC, model ASC LIMIT 50`, scope)
		if err := tx.Raw(rejected, args...).Scan(&out.Rejections).Error; err != nil {
			return err
		}

		if opts.RecentCorrections {
			recent := fmt.Sprintf(`SELECT created_at AS at, request_id, previous_model, previous_tier, model, tier, task,
  correction_p AS probability, reason = 'correction_escalated' AS escalated
FROM (%s) x WHERE correction AND NOT cached ORDER BY created_at DESC LIMIT %d`, fmt.Sprintf(legacyRoutedRows, scope), routinginsights.MaxRecentCorrections)
			if err := tx.Raw(recent, args...).Scan(&out.RecentCorrections).Error; err != nil {
				return err
			}
			if out.RecentCorrections == nil {
				out.RecentCorrections = []routinginsights.CorrectionEvent{}
			}
		}

		all := fmt.Sprintf(`SELECT COUNT(*) FROM token_usage r
WHERE r.created_at >= ? AND r.created_at < ? AND r.source IN ('proxy', 'passthrough', 'image')%s`, scope)
		return tx.Raw(all, args...).Scan(&out.AllRequests).Error
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return out, insightsError(ctx, err)
	}
	return out, nil
}
