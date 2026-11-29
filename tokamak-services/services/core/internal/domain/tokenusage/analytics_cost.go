package tokenusage

import (
	"context"

	"github.com/shopspring/decimal"
)

// Cost to serve, beside the price charged.
//
// estimated_cost_usd is what Tokamak charges, priced from the provider_models
// catalog by model id; provider_cost_usd is what the provider charged Tokamak
// for the same tokens, from the serving provider model's price lines at record
// time. Both read the one catalog, so they differ only where
// a model's rows are priced differently across providers. This
// aggregate puts the two side by side over a window and a scope and derives
// the margin. It reads the fact table, like reliability, because the rollups
// carry one cost and their keys are frozen.
type AnalyticsCostToServe struct {
	UsageEstimateUSD    decimal.Decimal `json:"usage_estimate_usd"`
	CommittedChargeUSD  decimal.Decimal `json:"committed_charge_usd"`
	NotBilledUSD        decimal.Decimal `json:"not_billed_usd"`
	UnknownBasisUSD     decimal.Decimal `json:"unknown_basis_usd"`
	ProviderEstimateUSD decimal.Decimal `json:"provider_estimate_usd"`

	// RequestCount is every row in the window; PricedRequests is the subset
	// whose provider_cost_usd is known. The difference is coverage, and a low
	// coverage means the margin below is partial, not that the platform is
	// making money on unpriced models.
	RequestCount   int64 `json:"request_count"`
	PricedRequests int64 `json:"priced_requests"`
	// Coverage is PricedRequests / RequestCount, 0..1.
	Coverage float64 `json:"coverage"`

	// EstimatedCostUSD is the price charged over ALL rows.
	EstimatedCostUSD decimal.Decimal `json:"estimated_cost_usd"`
	// PricedEstimatedCostUSD is the price charged over the PRICED rows only —
	// the figure the margin is computed against, so both sides of the
	// subtraction cover the same requests.
	PricedEstimatedCostUSD decimal.Decimal `json:"priced_estimated_cost_usd"`
	// ProviderCostUSD is the cost to serve over the priced rows.
	ProviderCostUSD decimal.Decimal `json:"provider_cost_usd"`
	// MarginUSD is PricedEstimatedCostUSD − ProviderCostUSD; MarginPct is that
	// over PricedEstimatedCostUSD, nil when nothing was charged.
	MarginUSD decimal.Decimal `json:"margin_usd"`
	MarginPct *float64        `json:"margin_pct"`

	// ByModel is the same split per model, priced rows only, largest provider
	// cost first, so an operator sees where the margin is thin.
	ByModel    []CostToServeRow `json:"by_model"`
	ModelCount int64            `json:"model_count"`
	Remainder  *CostToServeRow  `json:"remainder,omitempty"`
}

// CostToServeRow is one model's cost-to-serve line.
type CostToServeRow struct {
	Model            string          `json:"model"`
	Provider         string          `json:"provider"`
	RequestCount     int64           `json:"request_count"`
	PricedRequests   int64           `json:"priced_requests"`
	EstimatedCostUSD decimal.Decimal `json:"estimated_cost_usd"`
	ProviderCostUSD  decimal.Decimal `json:"provider_cost_usd"`
	MarginUSD        decimal.Decimal `json:"margin_usd"`
	MarginPct        *float64        `json:"margin_pct"`
}

// GetAnalyticsCostToServe reads the aggregate and derives the ratios the
// repository leaves to the domain.
func (s *Service) GetAnalyticsCostToServe(ctx context.Context, q AnalyticsQuery) (*AnalyticsCostToServe, error) {
	out, err := s.repo.GetAnalyticsCostToServe(ctx, q)
	if err != nil {
		return nil, err
	}
	finalizeCostToServe(&out)
	return &out, nil
}

// finalizeCostToServe derives coverage and margins from the sums. Exported
// through the service so the arithmetic is tested once, here.
func finalizeCostToServe(c *AnalyticsCostToServe) {
	if c.RequestCount > 0 {
		c.Coverage = float64(c.PricedRequests) / float64(c.RequestCount)
	}
	c.MarginUSD = c.PricedEstimatedCostUSD.Sub(c.ProviderCostUSD)
	c.MarginPct = marginPct(c.PricedEstimatedCostUSD, c.MarginUSD)
	if c.ByModel == nil {
		c.ByModel = []CostToServeRow{}
	}
	if c.ModelCount > int64(len(c.ByModel)) {
		rest := CostToServeRow{Model: "Other models", RequestCount: c.RequestCount, PricedRequests: c.PricedRequests, EstimatedCostUSD: c.PricedEstimatedCostUSD, ProviderCostUSD: c.ProviderCostUSD}
		for _, row := range c.ByModel {
			rest.RequestCount -= row.RequestCount
			rest.PricedRequests -= row.PricedRequests
			rest.EstimatedCostUSD = rest.EstimatedCostUSD.Sub(row.EstimatedCostUSD)
			rest.ProviderCostUSD = rest.ProviderCostUSD.Sub(row.ProviderCostUSD)
		}
		rest.MarginUSD = rest.EstimatedCostUSD.Sub(rest.ProviderCostUSD)
		rest.MarginPct = marginPct(rest.EstimatedCostUSD, rest.MarginUSD)
		c.Remainder = &rest
	}
	for i := range c.ByModel {
		r := &c.ByModel[i]
		r.MarginUSD = r.EstimatedCostUSD.Sub(r.ProviderCostUSD)
		r.MarginPct = marginPct(r.EstimatedCostUSD, r.MarginUSD)
	}
}

func marginPct(charged, margin decimal.Decimal) *float64 {
	if charged.IsZero() {
		return nil
	}
	pct, _ := margin.Div(charged).Float64()
	return &pct
}
