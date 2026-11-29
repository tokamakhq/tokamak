package tokenusagerepo

import (
	"context"
	"tokamak/core/internal/domain/tokenusage"
)

func (repository *TokenUsageGormRepository) baselineAnalyticsTotals(ctx context.Context, query tokenusage.AnalyticsQuery) (tokenusage.AnalyticsTotals, error) {
	src := rawRollup
	where, args := timeBounds(src, "", query.StartDate, query.EndDate)
	var totals tokenusage.AnalyticsTotals
	db := repository.db.WithContext(ctx).Table(src.table+" AS usage_source").
		Select(`
			COALESCE(SUM(request_count), 0) AS request_count,
			COALESCE(SUM(total_prompt_tokens), 0) AS total_prompt_tokens,
			COALESCE(SUM(total_completion_tokens), 0) AS total_completion_tokens,
			COALESCE(SUM(total_tokens), 0) AS total_tokens,
			COALESCE(SUM(estimated_cost_usd), 0) AS estimated_cost_usd,
			COUNT(DISTINCT user_id) FILTER (WHERE agents.uid IS NULL) AS active_users,
			COUNT(DISTINCT user_id) FILTER (WHERE agents.uid IS NOT NULL) AS active_agents,
			COUNT(DISTINCT api_key_id) FILTER (WHERE api_key_id <> ?) AS active_keys,
			COUNT(DISTINCT model) AS active_models`, tokenusage.UnattributedKeySentinel).
		Joins("LEFT JOIN (SELECT id::text AS uid FROM users WHERE auth_provider = 'service_account') agents ON agents.uid = usage_source.user_id").
		Where(where, args...)
	db = applyRollupScope(db, query.Scope)
	err := db.Scan(&totals).Error
	return totals, err
}
