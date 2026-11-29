package tokenusagerepo

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/tokenusage"
)

// Scoped query family for the delegated org usage dashboards. All queries hit
// raw token_usage: the 5min/daily rollups carry organization_id (since that schema change)
// but not the cache token columns these summaries report.

func applyScopeFilter(query *gorm.DB, scope tokenusage.ScopeFilter) *gorm.DB {
	if scope.OrganizationID != nil {
		query = query.Where("organization_id = ?", *scope.OrganizationID)
	}
	return query
}

func (r *TokenUsageGormRepository) GetScopedTotalUsage(ctx context.Context, scope tokenusage.ScopeFilter, startDate, endDate time.Time) (*tokenusage.UsageSummary, error) {
	var summary tokenusage.UsageSummary
	query := r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count,
			SUM(COALESCE(cache_read_tokens, 0)) as cache_read_tokens,
			SUM(COALESCE(cache_creation_tokens, 0)) as cache_creation_tokens
		`).
		Where("created_at >= ? AND created_at < ?", startDate, endDate)
	query = applyScopeFilter(query, scope)
	err := query.Scan(&summary).Error
	return &summary, err
}

func (r *TokenUsageGormRepository) scopedUsageGroupedBy(ctx context.Context, scope tokenusage.ScopeFilter, startDate, endDate time.Time, column string) ([]tokenusage.UsageSummary, error) {
	// column is concatenated into the SELECT/GROUP BY as an identifier, so
	// it must never carry caller input — whitelist the two internal values.
	if column != "model" && column != "provider" {
		return nil, fmt.Errorf("unsupported usage grouping column %q", column)
	}
	var summaries []tokenusage.UsageSummary
	query := r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(column+`,
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count,
			SUM(COALESCE(cache_read_tokens, 0)) as cache_read_tokens,
			SUM(COALESCE(cache_creation_tokens, 0)) as cache_creation_tokens
		`).
		Where("created_at >= ? AND created_at < ?", startDate, endDate)
	query = applyScopeFilter(query, scope)
	err := query.
		Group(column).
		Order("total_tokens DESC").
		Scan(&summaries).Error
	return summaries, err
}

func (r *TokenUsageGormRepository) GetScopedUsageByModel(ctx context.Context, scope tokenusage.ScopeFilter, startDate, endDate time.Time) ([]tokenusage.UsageSummary, error) {
	return r.scopedUsageGroupedBy(ctx, scope, startDate, endDate, "model")
}

func (r *TokenUsageGormRepository) GetScopedUsageByProvider(ctx context.Context, scope tokenusage.ScopeFilter, startDate, endDate time.Time) ([]tokenusage.UsageSummary, error) {
	return r.scopedUsageGroupedBy(ctx, scope, startDate, endDate, "provider")
}

func (r *TokenUsageGormRepository) GetScopedTrends(ctx context.Context, scope tokenusage.ScopeFilter, startDate, endDate time.Time, granularity tokenusage.Granularity) ([]tokenusage.PlatformDailyTrend, error) {
	// unit is interpolated into date_trunc as an identifier; it is only
	// ever one of the three literals below regardless of caller input.
	unit := "day"
	switch granularity {
	case tokenusage.GranularityMinutes:
		unit = "minute"
	case tokenusage.GranularityHours:
		unit = "hour"
	default:
		// daily granularity keeps the default unit
	}

	extraClause := ""
	args := []interface{}{startDate, endDate}
	if scope.OrganizationID != nil {
		extraClause += " AND organization_id = ?"
		args = append(args, *scope.OrganizationID)
	}

	query := `
		SELECT
			date_trunc('` + unit + `', created_at) as date,
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			COUNT(*) as request_count,
			COUNT(DISTINCT user_id) as active_users,
			COALESCE(SUM(estimated_cost_usd), 0) as estimated_cost_usd
		FROM token_usage
		WHERE created_at >= ? AND created_at < ?` + extraClause + `
		GROUP BY date_trunc('` + unit + `', created_at)
		ORDER BY date ASC
	`

	var trends []tokenusage.PlatformDailyTrend
	err := r.db.WithContext(ctx).Raw(query, args...).Scan(&trends).Error
	return trends, err
}

// GetUsageByOrganization groups platform usage by owning org for the
// platform-admin breakdown. Unattributed rows (organization_id IS NULL)
// surface as organization_id 0 with an empty name so totals still match
// the platform-wide numbers; the service layer labels and flags that bucket
// (tokenusage.OrgUsageSummary.Unattributed) so nothing downstream has to know
// that zero is the sentinel.
func (r *TokenUsageGormRepository) GetUsageByOrganization(ctx context.Context, startDate, endDate time.Time) ([]tokenusage.OrgUsageSummary, error) {
	var summaries []tokenusage.OrgUsageSummary
	err := r.db.WithContext(ctx).Raw(`
		SELECT
			COALESCE(tu.organization_id, 0) AS organization_id,
			-- The group key fixes one org per group, so every row in a group
			-- shares the same o.name; MAX() is just the aggregate Postgres
			-- requires for a column not in GROUP BY (it is not a real max).
			COALESCE(MAX(o.name), '') AS organization_name,
			SUM(tu.prompt_tokens) AS total_prompt_tokens,
			SUM(tu.completion_tokens) AS total_completion_tokens,
			SUM(tu.total_tokens) AS total_tokens,
			COUNT(*) AS request_count,
			COALESCE(SUM(tu.estimated_cost_usd), 0) AS estimated_cost_usd,
			COUNT(DISTINCT tu.user_id) AS active_users
		FROM token_usage tu
		LEFT JOIN organizations o ON o.id = tu.organization_id
		WHERE tu.created_at >= ? AND tu.created_at < ?
		GROUP BY COALESCE(tu.organization_id, 0)
		ORDER BY total_tokens DESC
	`, startDate, endDate).Scan(&summaries).Error
	return summaries, err
}

func (r *TokenUsageGormRepository) GetScopedMemberUsage(ctx context.Context, scope tokenusage.ScopeFilter, startDate, endDate time.Time, limit, offset int) ([]tokenusage.UserUsageDetail, int64, error) {
	var members []tokenusage.UserUsageDetail
	var total int64

	countQuery := r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Where("created_at >= ? AND created_at < ?", startDate, endDate)
	countQuery = applyScopeFilter(countQuery, scope)
	if err := countQuery.Distinct("user_id").Count(&total).Error; err != nil {
		return nil, 0, err
	}

	query := r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			token_usage.user_id,
			MAX(users.email) as email,
			MAX(users.name) as name,
			CASE WHEN BOOL_OR(users.auth_provider = 'service_account') THEN 'agent' ELSE '' END as principal_kind,
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count
		`).
		Joins("LEFT JOIN users ON users.id = CAST(token_usage.user_id AS BIGINT)").
		Where("token_usage.created_at >= ? AND token_usage.created_at < ?", startDate, endDate)
	query = applyScopeFilter(query, scope)
	err := query.
		Group("token_usage.user_id").
		Order("total_tokens DESC").
		Limit(limit).
		Offset(offset).
		Scan(&members).Error
	return members, total, err
}
