package inferencemetrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/shopspring/decimal"
)

// The offering price source's shadow comparison (domain/pricesource):
// with PRICE_SOURCE=shadow every inference request is priced both ways, the
// legacy provider_models.pricing (used) and the offering versions (compared
// only), and each comparison is counted here. Both labels are fixed enums.

// Shadow comparison stages (`tokamak_price_source_shadow_total{stage}`).
const (
	// PriceStageRoute: which offering routing picks (legacy cheapest line
	// against the admins' route order).
	PriceStageRoute = "route"
	// PriceStageHold: the admission ceiling (legacy against the highest
	// sell price over the offerings the router may pick).
	PriceStageHold = "hold"
	// PriceStageSettle: the observed usage rated at the legacy snapshot
	// against the serving offering's sell price.
	PriceStageSettle = "settle"
	// PriceStageCost: provider_cost_usd, legacy price against the serving
	// offering's cost version.
	PriceStageCost = "cost"
)

// Shadow comparison results (`tokamak_price_source_shadow_total{result}`).
const (
	PriceResultMatch   = "match"
	PriceResultDiffers = "differs"
	// PriceResultOfferingUnpriced: the legacy side has a figure, the
	// offering side has no version to compute one from.
	PriceResultOfferingUnpriced = "offering_unpriced"
	// PriceResultLegacyUnpriced: the offering side has a figure, the legacy
	// side has none.
	PriceResultLegacyUnpriced = "legacy_unpriced"
	// PriceResultError: the offering side could not be read or rated.
	PriceResultError = "error"
	// PriceResultUnavailable: the comparison could not be made because the
	// LEGACY side has no figure to compare with: no rated settlement (an
	// unratable or missing snapshot), or a fallback served the request at a
	// snapshot the shadow did not price. Counted rather than skipped, so a
	// soak with no comparisons is visible as such.
	PriceResultUnavailable = "unavailable"
	// PriceResultRealtimeLegacy: a realtime admission (session or call
	// turn, transcribed item, speech), which is priced from
	// provider_models.pricing in every mode until its own cutover
	// (decision D-6a2): nothing is compared, and it is never a match.
	PriceResultRealtimeLegacy = "realtime_legacy"
)

var (
	priceStages  = []string{PriceStageRoute, PriceStageHold, PriceStageSettle, PriceStageCost}
	priceResults = []string{PriceResultMatch, PriceResultDiffers, PriceResultOfferingUnpriced,
		PriceResultLegacyUnpriced, PriceResultError, PriceResultUnavailable, PriceResultRealtimeLegacy}
	priceStageAllowed  = allowSet(priceStages)
	priceResultAllowed = allowSet(priceResults)
)

var (
	priceShadowTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_price_source_shadow_total",
		Help: "PRICE_SOURCE=shadow comparisons of the legacy price (used) with the offering price versions (compared only), by stage (route, hold, settle, cost) and result (match, differs, offering_unpriced, legacy_unpriced, error, unavailable, realtime_legacy). The cutover exit criterion is representative traffic with no unexplained settle or cost differs, zero offering_unpriced, legacy_unpriced, error and unavailable on hold, settle and cost, hold differs explained by a dearer priced candidate (the hold is the max over the candidates), and every route differs reviewed. realtime_legacy counts realtime admissions, which stay on the legacy price in every mode (D-6a2) and are outside the criterion.",
	}, []string{"stage", "result"})

	priceShadowDiffUSD = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_price_source_shadow_diff_usd_total",
		Help: "Sum of the absolute USD difference between the legacy and the offering figure of every differing PRICE_SOURCE=shadow comparison, by stage (hold, settle, cost).",
	}, []string{"stage"})

	priceUnpricedCandidates = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_price_source_unpriced_candidates_total",
		Help: "Offerings the price source left out of a request's routing candidates because they have no open sell version billing their dialect or no open cost version (decision D-6a1), by mode (shadow: would be skipped; offerings: skipped).",
	}, []string{"mode"})
)

// ObservePriceUnpricedCandidates counts n offerings a request's routing
// left out as unpriced, under mode (shadow or offerings).
func ObservePriceUnpricedCandidates(mode string, n int) {
	if mode != "shadow" && mode != "offerings" {
		mode = Other
	}
	priceUnpricedCandidates.WithLabelValues(mode).Add(float64(n))
}

// PriceUnpricedCandidates reads tokamak_price_source_unpriced_candidates_total,
// for tests.
func PriceUnpricedCandidates(mode string) float64 {
	return read("tokamak_price_source_unpriced_candidates_total", map[string]string{"mode": mode}).counter
}

func init() {
	for _, s := range priceStages {
		for _, r := range priceResults {
			priceShadowTotal.WithLabelValues(s, r)
		}
		if s != PriceStageRoute {
			priceShadowDiffUSD.WithLabelValues(s)
		}
	}
	priceUnpricedCandidates.WithLabelValues("shadow")
	priceUnpricedCandidates.WithLabelValues("offerings")
}

func priceSourceCollectors() []prometheus.Collector {
	return []prometheus.Collector{priceShadowTotal, priceShadowDiffUSD, priceUnpricedCandidates}
}

// ObservePriceShadow counts one shadow comparison.
func ObservePriceShadow(stage, result string) {
	if !priceStageAllowed[stage] {
		stage = Other
	}
	if !priceResultAllowed[result] {
		result = Other
	}
	priceShadowTotal.WithLabelValues(stage, result).Inc()
}

// ObservePriceShadowAmounts compares two amounts of one stage: equal counts
// a match, unequal counts a difference and adds its absolute value.
func ObservePriceShadowAmounts(stage string, legacy, offering decimal.Decimal) {
	if legacy.Equal(offering) {
		ObservePriceShadow(stage, PriceResultMatch)
		return
	}
	ObservePriceShadow(stage, PriceResultDiffers)
	if !priceStageAllowed[stage] {
		stage = Other
	}
	f, _ := legacy.Sub(offering).Abs().Float64()
	priceShadowDiffUSD.WithLabelValues(stage).Add(f)
}

// PriceShadowCount reads tokamak_price_source_shadow_total, for tests.
func PriceShadowCount(stage, result string) float64 {
	return read("tokamak_price_source_shadow_total", map[string]string{"stage": stage, "result": result}).counter
}

// PriceShadowDiffUSD reads tokamak_price_source_shadow_diff_usd_total, for
// tests.
func PriceShadowDiffUSD(stage string) float64 {
	return read("tokamak_price_source_shadow_diff_usd_total", map[string]string{"stage": stage}).counter
}
