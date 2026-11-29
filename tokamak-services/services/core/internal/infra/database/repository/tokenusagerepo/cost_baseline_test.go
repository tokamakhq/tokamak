package tokenusagerepo

import (
	"context"
	"database/sql"
	"gorm.io/gorm"

	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/tokenusage"
)

func (r *TokenUsageGormRepository) baselineCostToServe(ctx context.Context, q tokenusage.AnalyticsQuery) (tokenusage.AnalyticsCostToServe, error) {
	var out tokenusage.AnalyticsCostToServe
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		scoped := *r
		scoped.db = tx
		var err error
		out, err = scoped.baselineCostToServeSnapshot(ctx, q)
		return err
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return out, err
}
func (r *TokenUsageGormRepository) baselineCostToServeSnapshot(ctx context.Context, q tokenusage.AnalyticsQuery) (tokenusage.AnalyticsCostToServe, error) {
	var row struct {
		UsageEstimateUSD       decimal.Decimal
		CommittedChargeUSD     decimal.Decimal
		NotBilledUSD           decimal.Decimal
		UnknownBasisUSD        decimal.Decimal
		ProviderEstimateUSD    decimal.Decimal
		ModelCount             int64
		RequestCount           int64
		PricedRequests         int64
		EstimatedCostUSD       decimal.Decimal
		PricedEstimatedCostUSD decimal.Decimal
		ProviderCostUSD        decimal.Decimal
	}
	db := r.db.WithContext(ctx).Model(&tokenusage.TokenUsage{}).
		Select(`
			COALESCE(SUM(estimated_cost_usd) FILTER (WHERE cost_basis IN ('per_source_estimate','catalog_estimate','fallback_estimate')),0) AS usage_estimate_usd,
 COALESCE(SUM(estimated_cost_usd) FILTER (WHERE cost_basis = 'committed_charge'),0) AS committed_charge_usd,
 COALESCE(SUM(estimated_cost_usd) FILTER (WHERE cost_basis IN ('not_billed_shadow','not_billed_bypass')),0) AS not_billed_usd,
 COALESCE(SUM(estimated_cost_usd) FILTER (WHERE cost_basis = 'unknown'),0) AS unknown_basis_usd,
 COALESCE(SUM(provider_cost_usd),0) AS provider_estimate_usd,
 COUNT(DISTINCT (model, provider)) AS model_count,
 COUNT(*) AS request_count,
			COUNT(*) FILTER (WHERE provider_cost_usd IS NOT NULL AND cost_basis = 'committed_charge') AS priced_requests,
			COALESCE(SUM(estimated_cost_usd), 0) AS estimated_cost_usd,
			COALESCE(SUM(estimated_cost_usd) FILTER (WHERE provider_cost_usd IS NOT NULL AND cost_basis = 'committed_charge'), 0) AS priced_estimated_cost_usd,
			COALESCE(SUM(provider_cost_usd) FILTER (WHERE cost_basis = 'committed_charge'), 0) AS provider_cost_usd`).
		Where("created_at >= ? AND created_at < ?", q.StartDate, q.EndDate)
	db = applyRawScope(db, q.Scope)
	var out tokenusage.AnalyticsCostToServe
	if err := db.Scan(&row).Error; err != nil {
		return out, err
	}
	out.UsageEstimateUSD = row.UsageEstimateUSD
	out.CommittedChargeUSD = row.CommittedChargeUSD
	out.NotBilledUSD = row.NotBilledUSD
	out.UnknownBasisUSD = row.UnknownBasisUSD
	out.ProviderEstimateUSD = row.ProviderEstimateUSD
	out.ModelCount = row.ModelCount
	out.RequestCount = row.RequestCount
	out.PricedRequests = row.PricedRequests
	out.EstimatedCostUSD = row.EstimatedCostUSD
	out.PricedEstimatedCostUSD = row.PricedEstimatedCostUSD
	out.ProviderCostUSD = row.ProviderCostUSD

	var rows []tokenusage.CostToServeRow
	mq := r.db.WithContext(ctx).Model(&tokenusage.TokenUsage{}).
		Select(`
			model, provider,
			COUNT(*) AS request_count,
			COUNT(*) FILTER (WHERE provider_cost_usd IS NOT NULL AND cost_basis = 'committed_charge') AS priced_requests,
			COALESCE(SUM(estimated_cost_usd) FILTER (WHERE provider_cost_usd IS NOT NULL AND cost_basis = 'committed_charge'), 0) AS estimated_cost_usd,
			COALESCE(SUM(provider_cost_usd) FILTER (WHERE cost_basis = 'committed_charge'), 0) AS provider_cost_usd`).
		Where("created_at >= ? AND created_at < ?", q.StartDate, q.EndDate)
	mq = applyRawScope(mq, q.Scope)
	if err := mq.Group("model, provider").Order("provider_cost_usd DESC, model ASC, provider ASC").Limit(50).Scan(&rows).Error; err != nil {
		return out, err
	}
	out.ByModel = rows
	return out, nil
}
