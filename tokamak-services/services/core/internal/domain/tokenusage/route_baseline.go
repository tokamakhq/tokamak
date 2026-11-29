package tokenusage

import (
	"encoding/json"
	"strings"

	"github.com/shopspring/decimal"
)

// WithRouteBaseline prices an auto-routed request's tokens at the routing
// decision's baseline model — what the request would have run on had every
// `tokamak/auto` request gone to the strongest tier (modelrouter
// Decision.BaselineModel) — and returns the routing document with the figure
// recorded as model_route.baseline_cost_usd. The routing report sums it beside
// the request's own cost to show what routing saved.
//
// cost is what the request itself cost, and the caller vouches that it is a
// real price for these tokens: a request served by its baseline model is its
// own baseline, so the two figures agree exactly. Every other baseline is
// priced from the catalog, and nothing is recorded when the catalog has no
// price for it, because a saving against an invented rate is not a saving. The
// same tokens are priced at the baseline — a stronger model might have
// answered in more or fewer, so the figure is an estimate of the alternative
// at list price, not a measurement of it.
//
// The document comes back unchanged (the same pointer) when there is nothing
// to price. Both writers of token_usage call it: the analytics recorder
// (usagetracking) and the billing settlement (billingsettle).
func WithRouteBaseline(routingDecision *string, model string, cost decimal.Decimal,
	promptTokens, completionTokens, cacheCreationTokens, cacheCreation1hTokens, cacheReadTokens int) *string {
	if routingDecision == nil || !strings.Contains(*routingDecision, `"baseline_model"`) {
		return routingDecision
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(*routingDecision), &doc); err != nil {
		return routingDecision
	}
	var route map[string]json.RawMessage
	if err := json.Unmarshal(doc["model_route"], &route); err != nil || route == nil {
		return routingDecision
	}
	var baseline string
	if err := json.Unmarshal(route["baseline_model"], &baseline); err != nil || baseline == "" {
		return routingDecision
	}
	baselineCost := cost
	if !strings.EqualFold(strings.TrimSpace(baseline), model) {
		rate, basis := ResolvePriceWithBasis([]string{strings.ToLower(strings.TrimSpace(baseline))})
		if basis != "catalog_estimate" {
			return routingDecision
		}
		// The 1h part of the cache writes at the baseline's 1h rate, as the
		// request's own charge prices it; a baseline without a 1h
		// line prices them at its cache-write rate.
		baselineCost = CalculateWithPriceTTL(rate, promptTokens, completionTokens, cacheCreationTokens, cacheCreation1hTokens, cacheReadTokens)
	}
	// A string, as the other money fields travel, so no float rounding
	// reaches the report's sums.
	priced, err := json.Marshal(baselineCost.String())
	if err != nil {
		return routingDecision
	}
	route["baseline_cost_usd"] = priced
	if doc["model_route"], err = json.Marshal(route); err != nil {
		return routingDecision
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return routingDecision
	}
	out := string(raw)
	return &out
}
