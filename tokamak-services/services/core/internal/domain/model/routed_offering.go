package model

import "sort"

// LegacySelect preserves the pre-experiment routing policy: lowest pricing line,
// then the Jan provider on ties or absent pricing, then existing order.
// routingcost.LegacySelect, the selection inference uses, is this function; it
// lives here so the catalog checks of this package can ask which offering
// routing picks without importing routingcost.
func LegacySelect(candidates []*ProviderModel) *ProviderModel {
	var best *ProviderModel
	var bestPrice MicroUSD
	var bestPriced bool
	for _, pm := range candidates {
		if pm == nil {
			continue
		}
		priced := len(pm.Pricing.Lines) > 0
		var price MicroUSD
		if priced {
			price = pm.Pricing.Lines[0].Amount
			for _, line := range pm.Pricing.Lines[1:] {
				if line.Amount < price {
					price = line.Amount
				}
			}
		}
		if best == nil || (priced && !bestPriced) || (priced && bestPriced && price < bestPrice) ||
			(priced == bestPriced && (!priced || price == bestPrice) && pm.Kind == ProviderJan && best.Kind != ProviderJan) {
			best, bestPrice, bestPriced = pm, price, priced
		}
	}
	return best
}

// RoutedOffering is the offering legacy routing selects for a request on
// key among offerings: the eligible ones (active, not paused, on an active
// provider) serving key, in id order as the inference lookup returns them,
// through LegacySelect, the pricing the request is admitted at read from
// their provider_models.pricing. except names an offering left out, as after
// pausing or deactivating it (0 for none). Nil when no offering serves the
// key. Admission refuses a request on it unless it is billable for its
// dialect at the price admission charges it (AdmissionBillable), whatever
// its siblings price.
func RoutedOffering(offerings []*ProviderModel, providerActive map[uint]bool, key string, except uint) *ProviderModel {
	candidates := []*ProviderModel{}
	for _, pm := range offerings {
		if pm.Eligible() && providerActive[pm.ProviderID] && pm.ID != except && pm.ModelPublicID == key {
			candidates = append(candidates, pm)
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })
	return LegacySelect(candidates)
}
