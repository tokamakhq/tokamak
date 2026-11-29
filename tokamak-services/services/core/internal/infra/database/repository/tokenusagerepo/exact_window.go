package tokenusagerepo

import (
	"fmt"
	"strings"
	"time"
	"tokamak/core/internal/domain/tokenusage"
)

func edgeRollup(start, end time.Time) rollupSource {
	interiorStart := start.UTC().Truncate(5 * time.Minute)
	if interiorStart.Before(start) {
		interiorStart = interiorStart.Add(5 * time.Minute)
	}
	interiorEnd := end.UTC().Truncate(5 * time.Minute)
	if !interiorStart.Before(interiorEnd) {
		return rawRollup
	}
	boundaryStart := interiorStart.Format(time.RFC3339Nano)
	boundaryEnd := interiorEnd.Format(time.RFC3339Nano)
	// Each raw edge is its own branch, bounded on both sides in literals, so a
	// cached generic plan (which cannot see the caller's start/end parameters)
	// still uses two narrow index ranges. A single OR-ed edge predicate was
	// only applied as a filter after scanning the whole window (on a large
	// 30-day window, over ten times slower than split branches). The outer
	// bounds are rounded outward to PostgreSQL's microsecond precision, so this
	// fragment never excludes a row; the caller's exact half-open predicate
	// still decides membership.
	outerStart := start.UTC().Truncate(time.Microsecond)
	outerEnd := end.UTC().Truncate(time.Microsecond)
	if outerEnd.Before(end.UTC()) {
		outerEnd = outerEnd.Add(time.Microsecond)
	}
	lower := outerStart.Format(time.RFC3339Nano)
	upper := outerEnd.Format(time.RFC3339Nano)
	return rollupSource{timeCol: "created_at", table: fmt.Sprintf(`(
 SELECT bucket_time AS created_at, project_id, user_id, model, provider, organization_id, team_id, api_key_id,
        ''::text AS agent_id, request_count, total_prompt_tokens, total_completion_tokens, total_tokens, estimated_cost_usd
 FROM token_usage_5min
 WHERE bucket_time >= '%[1]s'::timestamptz AND bucket_time < '%[2]s'::timestamptz
 UNION ALL
 SELECT created_at, project_id, user_id, model, provider, organization_id, team_id,
        COALESCE(api_key_id, '00000000-0000-0000-0000-000000000000'::uuid),
        COALESCE(agent_id, ''), request_count, total_prompt_tokens, total_completion_tokens, total_tokens, estimated_cost_usd
 FROM %[3]s leading_edge
 WHERE created_at >= '%[4]s'::timestamptz AND created_at < '%[1]s'::timestamptz
 UNION ALL
 SELECT created_at, project_id, user_id, model, provider, organization_id, team_id,
        COALESCE(api_key_id, '00000000-0000-0000-0000-000000000000'::uuid),
        COALESCE(agent_id, ''), request_count, total_prompt_tokens, total_completion_tokens, total_tokens, estimated_cost_usd
 FROM %[3]s trailing_edge
 WHERE created_at >= '%[2]s'::timestamptz AND created_at < '%[5]s'::timestamptz
 )`, boundaryStart, boundaryEnd, rawRollup.table, lower, upper)}
}

// Present individual facts in the same shape as a rollup so all dimensions,
// totals and series share exact predicates for partial five-minute windows.
// PostgreSQL can push the scope and time predicates into this simple subquery.
var rawRollup = rollupSource{
	timeCol: "created_at",
	table: `(SELECT created_at, project_id, user_id, model, provider, source,
  date_trunc('day', created_at, 'UTC') AS usage_date,
  date_trunc('hour', created_at, 'UTC') + floor(extract(minute from created_at AT TIME ZONE 'UTC')/5)*interval '5 minutes' AS bucket_time,
		COALESCE(organization_id, 0) AS organization_id,
		COALESCE(team_id, 0) AS team_id,
		COALESCE(api_key_id, '00000000-0000-0000-0000-000000000000'::uuid) AS api_key_id,
		COALESCE(agent_id, '') AS agent_id,
		tags,
		1::bigint AS request_count, prompt_tokens AS total_prompt_tokens,
		completion_tokens AS total_completion_tokens, total_tokens, estimated_cost_usd
		FROM token_usage)`,
}

// Legacy readers share exact edge selection while retaining their wire shapes.
func exactLegacyQuery(query string, start, end time.Time) string {
	if strings.Contains(query, "FROM token_usage_daily") && !tokenusage.DayAligned(start, end) {
		query = strings.ReplaceAll(query, "FROM token_usage_daily", "FROM "+rawRollup.table+" legacy_facts")
		query = strings.ReplaceAll(query, "WHERE usage_date >= ? AND usage_date < ?", "WHERE created_at >= ? AND created_at < ?")
	}
	if strings.Contains(query, "FROM token_usage_5min") && (!start.Equal(start.Truncate(5*time.Minute)) || !end.Equal(end.Truncate(5*time.Minute))) {
		query = strings.ReplaceAll(query, "FROM token_usage_5min", "FROM "+rawRollup.table+" legacy_facts")
		query = strings.ReplaceAll(query, "WHERE bucket_time >= ? AND bucket_time < ?", "WHERE created_at >= ? AND created_at < ?")
	}
	return query
}
