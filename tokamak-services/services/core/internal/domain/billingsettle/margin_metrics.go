package billingsettle

import (
	"github.com/prometheus/client_golang/prometheus"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
)

const NegativeMarginEvent = "billing_settlement_negative_margin"

var (
	negativeMarginTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tokamak_billing_negative_margin_total",
		Help: "Committed CAPTURE settlements whose known catalog provider cost exceeds the customer charge. Excludes releases, shadow observations and unknown provider costs; not a ledger or provider-invoice total.",
	})
	negativeMarginUSDTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tokamak_billing_negative_margin_usd_total",
		Help: "Sum of positive catalog provider cost minus customer charge over negative-margin CAPTURE settlements, in USD. Approximate operational telemetry, not realized ledger loss.",
	})
)

func (s *Settler) observeNegativeMargin(attempt *billingattempt.Attempt, plan settlementPlan, request SettleRequest) {
	providerCost := request.Usage.ProviderCostUSD
	if plan.kind != billingcontract.ResolutionCapture || providerCost == nil ||
		!providerCost.GreaterThan(plan.money.CustomerCharge) {
		return
	}
	shortfall := providerCost.Sub(plan.money.CustomerCharge)
	negativeMarginTotal.Inc()
	negativeMarginUSDTotal.Add(shortfall.InexactFloat64())
	s.log.Warn().
		Str("event", NegativeMarginEvent).
		Str("execution_id", attempt.ExecutionID.String()).
		Str("route_producer", string(attempt.RouteProducer)).
		Str("provider", request.ServingProvider).
		Str("model", request.Usage.Model).
		Str("pricing_version", request.pricingVersion(attempt)).
		Str("customer_charge", Canonical(plan.money.CustomerCharge)).
		Str("provider_cost_usd", providerCost.String()).
		Str("shortfall_usd", shortfall.String()).
		Msg("catalog provider cost exceeds the committed customer charge; inspect pricing and the authorization ceiling")
}
