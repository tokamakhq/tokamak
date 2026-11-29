package tokenusagerepo

import (
	"context"
	"database/sql"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/tokenusage"
)

func (repository *TokenUsageGormRepository) GetAnalyticsCostToServe(ctx context.Context, query tokenusage.AnalyticsQuery) (tokenusage.AnalyticsCostToServe, error) {
	var output tokenusage.AnalyticsCostToServe
	err := repository.db.WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
		snapshot := *repository
		snapshot.db = transaction
		var err error
		output, err = snapshot.costToServeSnapshot(ctx, query)
		return err
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return output, err
}

func (repository *TokenUsageGormRepository) costToServeSnapshot(ctx context.Context, query tokenusage.AnalyticsQuery) (tokenusage.AnalyticsCostToServe, error) {
	where, arguments := rawScopeSQL(query.Scope, "usage")
	arguments = append([]interface{}{query.StartDate, query.EndDate}, arguments...)
	var rows []struct {
		IsTotal                                                                        bool
		Model, Provider                                                                string
		UsageEstimateUSD, CommittedChargeUSD, NotBilledUSD, UnknownBasisUSD            decimal.Decimal
		ProviderEstimateUSD, EstimatedCostUSD, PricedEstimatedCostUSD, ProviderCostUSD decimal.Decimal
		ModelCount, RequestCount, PricedRequests                                       int64
	}
	statement := `WITH per_model AS MATERIALIZED (
 SELECT model, provider,
 COALESCE(SUM(estimated_cost_usd) FILTER (WHERE cost_basis IN ('per_source_estimate','catalog_estimate','fallback_estimate')),0) AS usage_estimate_usd,
 COALESCE(SUM(estimated_cost_usd) FILTER (WHERE cost_basis = 'committed_charge'),0) AS committed_charge_usd,
 COALESCE(SUM(estimated_cost_usd) FILTER (WHERE cost_basis IN ('not_billed_shadow','not_billed_bypass')),0) AS not_billed_usd,
 COALESCE(SUM(estimated_cost_usd) FILTER (WHERE cost_basis = 'unknown'),0) AS unknown_basis_usd,
 COALESCE(SUM(provider_cost_usd),0) AS provider_estimate_usd,
 COUNT(*) AS request_count,
 COUNT(*) FILTER (WHERE provider_cost_usd IS NOT NULL AND cost_basis = 'committed_charge') AS priced_requests,
 COALESCE(SUM(estimated_cost_usd),0) AS estimated_cost_usd,
 COALESCE(SUM(estimated_cost_usd) FILTER (WHERE provider_cost_usd IS NOT NULL AND cost_basis = 'committed_charge'),0) AS priced_estimated_cost_usd,
 COALESCE(SUM(provider_cost_usd) FILTER (WHERE cost_basis = 'committed_charge'),0) AS provider_cost_usd
 FROM token_usage usage WHERE usage.created_at >= ? AND usage.created_at < ?` + where + `
 GROUP BY model, provider)
 SELECT true AS is_total, '' AS model, '' AS provider,
 COALESCE(SUM(usage_estimate_usd),0) AS usage_estimate_usd,
 COALESCE(SUM(committed_charge_usd),0) AS committed_charge_usd,
 COALESCE(SUM(not_billed_usd),0) AS not_billed_usd,
 COALESCE(SUM(unknown_basis_usd),0) AS unknown_basis_usd,
 COALESCE(SUM(provider_estimate_usd),0) AS provider_estimate_usd,
 COUNT(*) AS model_count, COALESCE(SUM(request_count),0) AS request_count,
 COALESCE(SUM(priced_requests),0) AS priced_requests,
 COALESCE(SUM(estimated_cost_usd),0) AS estimated_cost_usd,
 COALESCE(SUM(priced_estimated_cost_usd),0) AS priced_estimated_cost_usd,
 COALESCE(SUM(provider_cost_usd),0) AS provider_cost_usd FROM per_model
 UNION ALL
 (SELECT false, model, provider, usage_estimate_usd, committed_charge_usd, not_billed_usd,
 unknown_basis_usd, provider_estimate_usd, 1, request_count, priced_requests,
 estimated_cost_usd, priced_estimated_cost_usd, provider_cost_usd FROM per_model
 ORDER BY provider_cost_usd DESC, model ASC, provider ASC LIMIT 50)
 ORDER BY is_total DESC, provider_cost_usd DESC, model ASC, provider ASC`
	var out tokenusage.AnalyticsCostToServe
	if err := repository.db.WithContext(ctx).Raw(statement, arguments...).Scan(&rows).Error; err != nil {
		return out, err
	}
	for _, row := range rows {
		if row.IsTotal {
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
		} else {
			out.ByModel = append(out.ByModel, tokenusage.CostToServeRow{
				Model: row.Model, Provider: row.Provider, RequestCount: row.RequestCount,
				PricedRequests: row.PricedRequests, EstimatedCostUSD: row.PricedEstimatedCostUSD,
				ProviderCostUSD: row.ProviderCostUSD,
			})
		}
	}
	return out, nil
}
