package tokenusagerepo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/tokenusage"
)

// Usage API v2 queries (analytics A6). Every query here is scoped to one
// user id — the caller — so the surface cannot leak other tenants' rows.

// GetGenerationByRequestID implements tokenusage.Repository. The lookup is
// index-backed (unique partial index on request_id) and owner-scoped: a row
// belonging to another user reads as not-found.
func (r *TokenUsageGormRepository) GetGenerationByRequestID(ctx context.Context, userID, requestID string) (*tokenusage.TokenUsage, error) {
	var row tokenusage.TokenUsage
	err := r.db.WithContext(ctx).
		Where("request_id = ? AND user_id = ?", requestID, userID).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// GetActivityPoints implements tokenusage.Repository against the rollups:
// token_usage_5min for 5-minute buckets (and hour buckets, aggregated at
// query time), token_usage_daily for days. The filter's scope predicates
// (user, org, team, key) decide whose activity it is.
func (r *TokenUsageGormRepository) GetActivityPoints(ctx context.Context, filter tokenusage.ActivityFilter) ([]tokenusage.ActivityPoint, error) {
	var points []tokenusage.ActivityPoint

	// The table and the bucket expression both follow the window: a day series
	// over a day-aligned window reads the daily rollup, otherwise it aggregates
	// the 5-minute rollup to whole days so it matches the exact totals. Buckets
	// that overlap the window are selected by timeBounds — a bucket stamped at
	// the end instant belongs to the next window.
	scope := tokenusage.AnalyticsScope{
		UserID:         filter.UserID,
		OrganizationID: filter.OrganizationID,
		TeamID:         filter.TeamID,
		TeamIDs:        filter.TeamIDs,
		APIKeyID:       filter.APIKeyID,
		AgentID:        filter.AgentID,
		Tag:            filter.Tag,
		Model:          filter.Model,
		Provider:       filter.Provider,
	}
	src := sourceForSeries(scope, filter.Granularity, filter.StartDate, filter.EndDate)
	where, args := timeBounds(src, "", filter.StartDate, filter.EndDate)
	bucket := bucketExpr(src, "", filter.Granularity)
	q := r.db.WithContext(ctx).Table(src.table+" AS usage_source").
		Select(bucket+` as bucket_time,
				SUM(total_prompt_tokens) as total_prompt_tokens,
				SUM(total_completion_tokens) as total_completion_tokens,
				SUM(total_tokens) as total_tokens,
				SUM(request_count) as request_count,
				SUM(estimated_cost_usd) as estimated_cost_usd`).
		Where(where, args...).
		Group(bucket)
	// Scope predicates (user / org / team / key / agent / model / provider) —
	// shared with the analytics family so every rollup reader spells them once.
	q = applyRollupScope(q, scope)

	err := q.Order("bucket_time ASC").Scan(&points).Error
	return points, err
}

// ListUserRequests implements tokenusage.Repository: keyset pagination on
// (created_at, id) descending, returning up to Limit+1 rows so the service
// can signal a next page without a COUNT. The filter's scope predicates
// decide whose rows are listed; the caller-facing handlers always set one.
func (r *TokenUsageGormRepository) ListUserRequests(ctx context.Context, filter tokenusage.RequestFilter) ([]*tokenusage.TokenUsage, error) {
	q := r.db.WithContext(ctx).Model(&tokenusage.TokenUsage{})
	q = applyRawScope(q, tokenusage.AnalyticsScope{
		UserID:         filter.UserID,
		OrganizationID: filter.OrganizationID,
		TeamID:         filter.TeamID,
		TeamIDs:        filter.TeamIDs,
		APIKeyID:       filter.APIKeyID,
		AgentID:        filter.AgentID,
		Tag:            filter.Tag,
		Model:          filter.Model,
		Provider:       filter.Provider,
	})

	if !filter.StartDate.IsZero() {
		q = q.Where("created_at >= ?", filter.StartDate)
	}
	if !filter.EndDate.IsZero() {
		q = q.Where("created_at < ?", filter.EndDate)
	}
	// `routing_decision -> 'model_route' IS NOT NULL` rather than the jsonb ?
	// operator, which gorm would read as a placeholder.
	if filter.Route.Narrows() {
		q = q.Where("routing_decision -> 'model_route' IS NOT NULL")
	}
	if filter.Route.Tier != "" {
		q = q.Where("routing_decision -> 'model_route' ->> 'tier' = ?", filter.Route.Tier)
	}
	if filter.Route.Reason != "" {
		q = q.Where("routing_decision -> 'model_route' ->> 'reason' = ?", filter.Route.Reason)
	}
	switch filter.Status {
	case tokenusage.RequestsSuccess:
		q = q.Where("error_class IS NULL")
	case tokenusage.RequestsError:
		q = q.Where("error_class IS NOT NULL")
	default:
		// no status filter
	}
	if !filter.BeforeCreatedAt.IsZero() && filter.BeforeID > 0 {
		q = q.Where("(created_at, id) < (?, ?)", filter.BeforeCreatedAt, filter.BeforeID)
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}

	var rows []*tokenusage.TokenUsage
	err := q.Order("created_at DESC, id DESC").Limit(limit + 1).Find(&rows).Error
	return rows, err
}

// GetUserKeyUsage implements tokenusage.Repository. The NULL api_key_id
// group collects session traffic and pre-attribution history.
func (r *TokenUsageGormRepository) GetUserKeyUsage(ctx context.Context, userID string, startDate, endDate time.Time) ([]tokenusage.KeyUsageSummary, error) {
	var summaries []tokenusage.KeyUsageSummary
	err := r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			api_key_id,
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			COUNT(*) as request_count,
			COUNT(*) FILTER (WHERE error_class IS NOT NULL) as error_count,
			SUM(COALESCE(estimated_cost_usd, 0)) as estimated_cost_usd,
			MAX(created_at) as last_used_at`).
		Where("user_id = ? AND created_at >= ? AND created_at < ?", userID, startDate, endDate).
		Group("api_key_id").
		Order("estimated_cost_usd DESC").
		Scan(&summaries).Error
	return summaries, err
}

// GetUserKeyTotals implements tokenusage.Repository: GetUserKeyUsage's
// aggregate narrowed to one credential. A key with no recorded traffic
// yields the zero summary — usage reports what was recorded, nothing more.
func (r *TokenUsageGormRepository) GetUserKeyTotals(ctx context.Context, userID, apiKeyID string, startDate, endDate time.Time) (tokenusage.KeyUsageSummary, error) {
	q := r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			COUNT(*) as request_count,
			COUNT(*) FILTER (WHERE error_class IS NOT NULL) as error_count,
			SUM(COALESCE(estimated_cost_usd, 0)) as estimated_cost_usd,
			MAX(created_at) as last_used_at`).
		Where("user_id = ? AND created_at >= ? AND created_at < ?", userID, startDate, endDate)
	if apiKeyID == tokenusage.KeyFilterUnattributed {
		q = q.Where("api_key_id IS NULL")
	} else {
		q = q.Where("api_key_id = ?", apiKeyID)
	}

	var summary tokenusage.KeyUsageSummary
	err := q.Scan(&summary).Error
	if apiKeyID != tokenusage.KeyFilterUnattributed {
		id := apiKeyID
		summary.APIKeyID = &id
	}
	return summary, err
}
