package tokenusagerepo

import "fmt"

// The Tools inference statement as it read before the per-owner fold (2026-10), kept verbatim as the oracle the current statement is compared with.

const legacyInferenceColumns = `COUNT(*) AS requests, COUNT(DISTINCT r.user_id) AS active_owners,
 COUNT(DISTINCT r.api_key_id) AS active_keys, COALESCE(SUM(r.total_tokens),0) AS tokens,
 COALESCE(SUM(r.estimated_cost_usd),0) AS usage_cost_usd,
 COALESCE(SUM(r.estimated_cost_usd) FILTER (WHERE r.settled_at IS NOT NULL),0) AS settled_usage_cost_usd,
 COUNT(*) FILTER (WHERE r.status IS NOT NULL OR NULLIF(r.error_class,'') IS NOT NULL) AS known_status,
 COUNT(*) FILTER (WHERE r.status>=400 OR NULLIF(r.error_class,'') IS NOT NULL) AS failed,
 COUNT(*) FILTER (WHERE r.status=429) AS throttled,
 COUNT(*) FILTER (WHERE r.usage_reported IS TRUE) AS known_usage,
 AVG(r.duration_ms) AS mean_latency_ms,
 PERCENTILE_CONT(0.95) WITHIN GROUP (ORDER BY r.duration_ms) AS p95_latency_ms`

func legacyToolInferenceSQL(scope string) string {
	where := "r.created_at>=? AND r.created_at<? AND r.source IN ('proxy','passthrough','image')" + scope
	return fmt.Sprintf(`SELECT r.client, GROUPING(r.client) AS is_total, %s
 FROM (SELECT r.*, %s AS client FROM token_usage r WHERE %s) r
 GROUP BY GROUPING SETS ((r.client), ()) ORDER BY requests DESC, client ASC`, legacyInferenceColumns, clientExpr, where)
}
