package billingsettle

import (
	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/tokenusage"
)

// routeBaseline is the usage row's routing document with an auto-routed
// request's strongest-tier cost recorded on it (model_route.baseline_cost_usd,
// tokenusage.WithRouteBaseline) — the figure the routing report's savings are
// summed from. The analytics recorder adds it to the rows it writes; a gated
// request's row is written here instead, and without this every billed routed
// request reported no saving at all.
//
// ONLY A CAPTURE CHARGED ITS FULL RATED FIGURE IS PRICED. The row's cost is the
// customer charge (AT-30), and a saving is that charge set against the same
// tokens at the baseline's price, so a charge that is not the tokens' price
// would put a false saving on the report: a shadow observation and a release
// charge nothing, a capture capped at its ceiling (AT-28d) charges less than the
// tokens cost, and without a rated figure the tokens on the row are the
// producer's raw report rather than the ones any charge was computed from.
//
// It is priced BEFORE the settle transaction opens. The catalog lookup is a read
// of its own, and nothing the transaction does depends on it.
func routeBaseline(plan settlementPlan, req SettleRequest) *string {
	m := plan.money
	if plan.kind != billingcontract.ResolutionCapture || !m.RatedActualKnown ||
		!m.CustomerCharge.Equal(m.RatedActual) {
		return req.Usage.RoutingDecision
	}
	o := req.Observed
	if o.PromptTokens+o.CompletionTokens+o.CacheReadTokens+o.CacheWriteTokens == 0 {
		return req.Usage.RoutingDecision
	}
	return tokenusage.WithRouteBaseline(req.Usage.RoutingDecision, req.Usage.Model, m.CustomerCharge,
		o.PromptTokens, o.CompletionTokens, o.CacheWriteTokens, o.CacheWrite1hTokens, o.CacheReadTokens)
}
