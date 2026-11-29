package usagetracking

import (
	"tokamak/core/internal/domain/tokenusage"
)

// withRouteBaseline records an auto-routed request's cost on the strongest
// tier as model_route.baseline_cost_usd (tokenusage.WithRouteBaseline) on the
// rows this recorder writes — requests billing does not gate. A settled row is
// written by the billing settlement instead, which prices it the same way
// from the settled charge (billingsettle.routeBaseline).
//
// It is recorded only when the served side is a real price too: nothing when
// the request's own cost was a fallback guess, and nothing for a zero-token
// failure record. Nor for a request an organization's own key served
// (byok_internal): its cost is the organization's internal price, which a
// catalog-priced baseline would turn into a routing saving that is really the
// organization's discount. Such rows stay out of both sides of the savings.
const costBasisBYOKInternal = "byok_internal" // creditgate.CostBasisBYOKInternal
func withRouteBaseline(e UsageEvent) UsageEvent {
	if e.RoutingDecision == nil || e.TotalTokens == 0 || e.CostBasis == "fallback_estimate" || e.CostBasis == costBasisBYOKInternal {
		return e
	}
	e.RoutingDecision = tokenusage.WithRouteBaseline(e.RoutingDecision, e.Model, e.CostUSD,
		e.InputTokens, e.OutputTokens, e.CacheCreationTokens, e.CacheCreation1hTokens, e.CacheReadTokens)
	return e
}
