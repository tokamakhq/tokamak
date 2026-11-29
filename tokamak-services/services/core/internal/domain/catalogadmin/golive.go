package catalogadmin

import (
	"fmt"
	"slices"
	"sort"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
)

// GoLiveInput is what the go-live checklist looks at.
type GoLiveInput struct {
	Model *domainmodel.ModelCatalog
	// HasDefaultSell reports an open model default sell price.
	HasDefaultSell bool
	// Offerings are every offering of the model.
	Offerings []*domainmodel.ProviderModel
	// ProviderActive is keyed by provider id; a provider that is missing
	// (deleted) or false makes its offerings ineligible.
	ProviderActive map[uint]bool
	// Resolved holds each offering's prices, keyed by offering id.
	Resolved map[uint]offeringprice.Resolved
	// AliasTaken reports that the model's public id is already an alias of
	// a model.
	AliasTaken bool
	// RouteTaken reports that the model's public id is already the model key
	// (provider_models.model_public_id) of an offering of another model, or
	// of one with no model. Inference resolves an exact model key across
	// every offering that carries it, so publishing would pool the two.
	RouteTaken bool
	// LegacyAdmission reports that admission still prices a request from
	// provider_models.pricing (before PRICE_SOURCE=offerings), so an
	// offering with no legacy price is served unbilled.
	LegacyAdmission bool
	// KeyRows holds, per model key of the offerings, every row serving it
	// whatever its model (domainmodel.KeyRouting.Rows): their active rows
	// set the model-wide rate admission charges an offering with no legacy
	// price of its own (domainmodel.ModelKeyRate), and those of a listed
	// model or of none compete with the model's own offerings for the key
	// once it is live.
	KeyRows map[string][]*domainmodel.ProviderModel
	// Listed holds the ids of the listed models among KeyRows'
	// (domainmodel.KeyRouting.Listed). ProviderActive covers their
	// providers too.
	Listed map[uint]bool
}

// candidates is key's inference candidate set once the model is live: its
// own offerings and, of every other row serving key, those inference can
// route (domainmodel.RoutingCandidates: a listed model's, or one with no
// model). Legacy sync can attach one key to several models, so another
// catalog's cheaper offering can be the one routing selects.
func (in GoLiveInput) candidates(key string) []*domainmodel.ProviderModel {
	out := slices.Clone(in.Offerings)
	for _, row := range domainmodel.RoutingCandidates(in.KeyRows[key], in.Listed) {
		if row.ModelCatalogID == nil || *row.ModelCatalogID != in.Model.ID {
			out = append(out, row)
		}
	}
	return out
}

// EligibleOfferings returns the offerings that may take new traffic, model
// state aside: active, not paused, on an active provider.
func EligibleOfferings(offerings []*domainmodel.ProviderModel, providerActive map[uint]bool) []*domainmodel.ProviderModel {
	out := []*domainmodel.ProviderModel{}
	for _, pm := range offerings {
		if pm.Eligible() && providerActive[pm.ProviderID] {
			out = append(out, pm)
		}
	}
	return out
}

// CheckGoLive runs the checklist a model must pass to go from draft to live.
// It is pure. A block refuses the change; a warning is returned
// alongside a successful one.
//
// Blocks:
//   - the public id is an alias of a model, or already routes to an
//     offering of another model;
//   - the model has no default sell price;
//   - no offering is eligible;
//   - an eligible offering has no sell price, or its cost prices a unit its
//     sell price does not;
//   - under legacy admission, for every model key an eligible offering
//     serves (each key the model publishes, its public id and any other key
//     its offerings carry), the offering legacy routing selects
//     (domainmodel.RoutedOffering) among the key's whole inference
//     candidate set once the model is live (candidates: its own offerings
//     and every listed model's or model-less row of the key) is not
//     billable at the price admission charges it
//     (domainmodel.AdmissionBillable): its legacy price
//     (provider_models.pricing) when it has one, else the model-wide rate
//     of its key over every active row serving the key, on a disabled
//     provider or another model too (KeyRows, domainmodel.ModelKeyRate).
//     Admission refuses a request on that offering without trying a
//     sibling, so a billable sibling does not help; a model default never
//     writes a legacy price onto an offering that has none (mirrorScope).
//
// Warnings: an eligible offering sells a unit below what it costs; under
// legacy admission, an eligible offering is not billable by the same rule
// (AdmissionBillable), so its requests are not charged until an override
// or activation prices it.
func CheckGoLive(in GoLiveInput) (blocks, warnings []string) {
	if in.AliasTaken {
		blocks = append(blocks, fmt.Sprintf("the public id %q is already an alias of a model", in.Model.PublicID))
	}
	if in.RouteTaken {
		blocks = append(blocks, fmt.Sprintf("the public id %q already routes to an offering of another model", in.Model.PublicID))
	}
	if !in.HasDefaultSell {
		blocks = append(blocks, "the model has no default sell price")
	}
	eligible := EligibleOfferings(in.Offerings, in.ProviderActive)
	if len(eligible) == 0 {
		blocks = append(blocks, "no offering is eligible: an offering must be active, not paused, and on an active provider")
	}
	for _, pm := range eligible {
		r := in.Resolved[pm.ID]
		if !r.SellPriced {
			blocks = append(blocks, fmt.Sprintf("offering %d (%s) has no sell price", pm.ID, pm.ProviderOriginalModelID))
			continue
		}
		if !in.LegacyAdmission {
			// PRICE_SOURCE=offerings: going live makes the offering
			// routable, so it must pass the boot preflight's rule: a sell
			// price that bills its dialect and a cost version.
			for _, problem := range pricesource.Problems(pm, r) {
				blocks = append(blocks, fmt.Sprintf("offering %d (%s): %s", pm.ID, pm.ProviderOriginalModelID, problem))
			}
		}
		if in.LegacyAdmission && !domainmodel.AdmissionBillable(pm, in.KeyRows[pm.ModelPublicID]) {
			warnings = append(warnings, fmt.Sprintf("offering %d (%s) has no billing price for every unit admission requires (%s), so its requests are not charged; set a sell price override on it", pm.ID, pm.ProviderOriginalModelID, pm.ServedDialect().RequiredUnits()))
		}
		if !r.CostPriced {
			continue
		}
		sell := unitAmounts(r.Sell)
		cost := unitAmounts(r.Cost)
		for _, unit := range orderedUnits(r.Cost) {
			s, ok := sell[unit]
			if !ok {
				blocks = append(blocks, fmt.Sprintf("offering %d (%s) costs %s, which its sell price does not price", pm.ID, pm.ProviderOriginalModelID, unit))
				continue
			}
			if s < cost[unit] {
				warnings = append(warnings, fmt.Sprintf("offering %d (%s) sells %s at %d micro-USD, below its cost of %d", pm.ID, pm.ProviderOriginalModelID, unit, s, cost[unit]))
			}
		}
	}
	if in.LegacyAdmission {
		var keys []string
		for _, pm := range eligible {
			if !slices.Contains(keys, pm.ModelPublicID) {
				keys = append(keys, pm.ModelPublicID)
			}
		}
		sort.Strings(keys)
		for _, key := range keys {
			if routed := domainmodel.RoutedOffering(in.candidates(key), in.ProviderActive, key, 0); !domainmodel.AdmissionBillable(routed, in.KeyRows[key]) {
				blocks = append(blocks, fmt.Sprintf("routing sends %q to offering %d (%s), which has no billing price (provider_models.pricing) for every unit admission requires (%s), neither its own nor, when it has none, the model-wide rate of %q; a model default does not set one on an offering that has none, so set a sell price override on that offering or pause it", key, routed.ID, routed.ProviderOriginalModelID, routed.ServedDialect().RequiredUnits(), key))
			}
		}
	}
	return blocks, warnings
}

// unitAmounts maps each unit to its amount, taking the maximum when a unit is
// listed twice, as the rater does.
func unitAmounts(p domainmodel.Pricing) map[domainmodel.PriceUnit]domainmodel.MicroUSD {
	out := map[domainmodel.PriceUnit]domainmodel.MicroUSD{}
	for _, l := range p.Lines {
		if prior, ok := out[l.Unit]; !ok || l.Amount > prior {
			out[l.Unit] = l.Amount
		}
	}
	return out
}

// orderedUnits lists a price's units once each, in line order, so messages
// come out in a stable order.
func orderedUnits(p domainmodel.Pricing) []domainmodel.PriceUnit {
	seen := map[domainmodel.PriceUnit]bool{}
	out := []domainmodel.PriceUnit{}
	for _, l := range p.Lines {
		if !seen[l.Unit] {
			seen[l.Unit] = true
			out = append(out, l.Unit)
		}
	}
	return out
}
