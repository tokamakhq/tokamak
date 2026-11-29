package tokenusagerepo

import (
	"context"

	"tokamak/core/internal/domain/tokenusage"
)

// GetDailyExportRows aggregates token_usage_daily for an export. Same scoping
// as every rollup-backed analytics read (rollupScopeSQL); day bounds are
// inclusive on usage_date. The day-aligned window rule is the caller's: the
// analytics query parser has already normalised start/end to whole days.
//
// A scope the rollups cannot express — the agent identity — is
// answered from the fact-table projection instead, which carries the same
// day-grained shape (usage_date, the rollup keys, request_count) and the same
// predicates; the parser has already bounded such windows to the raw-table
// horizon. Without this the agent predicate would name a column the daily
// rollup does not have.
func (r *TokenUsageGormRepository) GetDailyExportRows(ctx context.Context, q tokenusage.AnalyticsQuery, limit int) ([]tokenusage.DailyExportRow, error) {
	if limit <= 0 {
		limit = tokenusage.MaxExportRows
	}
	src := rollupDaily
	if q.Scope.ReadsFactTable() {
		src = rawRollup
	}
	scopeClause, scopeArgs := rollupScopeSQL(q.Scope, "r")
	timeClause, timeArgs := timeBounds(src, "r", q.StartDate, q.EndDate)
	args := append(append([]interface{}{}, timeArgs...), scopeArgs...)
	args = append(args, limit)
	var rows []tokenusage.DailyExportRow
	err := r.db.WithContext(ctx).Raw(`
		SELECT
			r.usage_date,
			r.organization_id,
			r.team_id,
			r.api_key_id::text AS api_key_id,
			r.model,
			r.provider,
			SUM(r.total_prompt_tokens) AS total_prompt_tokens,
			SUM(r.total_completion_tokens) AS total_completion_tokens,
			SUM(r.total_tokens) AS total_tokens,
			SUM(r.request_count) AS request_count,
			COALESCE(SUM(r.estimated_cost_usd), 0) AS estimated_cost_usd
		FROM `+src.table+` r
		WHERE `+timeClause+scopeClause+`
		GROUP BY 1, 2, 3, 4, 5, 6
		ORDER BY 1 ASC, 2 ASC, 3 ASC, 5 ASC, 6 ASC, 4 ASC
		LIMIT ?`, args...).Scan(&rows).Error
	return rows, err
}
