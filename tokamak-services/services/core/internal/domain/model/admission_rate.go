package model

import (
	"fmt"
	"sort"
)

// ModelKeyRate is the model-wide rate admission prices a request at when the
// offering it is routed to carries no legacy price of its own
// (pricing.DBSource.LookupCatalog): per unit, the highest amount across every
// active row in rows, whatever its provider's state, its paused state or its
// model. rows are the rows serving one model key (model_public_id), as
// FindByModelKey returns them. The lines come out sorted by unit; an empty
// price when no active row prices anything.
func ModelKeyRate(rows []*ProviderModel) Pricing {
	byUnit := map[PriceUnit]PriceLine{}
	for _, row := range rows {
		if row == nil || !row.Active {
			continue
		}
		for _, l := range row.Pricing.Lines {
			if prior, seen := byUnit[l.Unit]; !seen || l.Amount > prior.Amount {
				byUnit[l.Unit] = l
			}
		}
	}
	out := Pricing{Lines: make([]PriceLine, 0, len(byUnit))}
	for _, l := range byUnit {
		out.Lines = append(out.Lines, l)
	}
	sort.Slice(out.Lines, func(i, j int) bool { return out.Lines[i].Unit < out.Lines[j].Unit })
	return out
}

// PriceLineRefusal says why admission refuses a price carrying l, or "" when
// it can price l: a unit this build cannot price (KnownPriceUnit) or a
// negative amount. It is the one line check of both the admission ceiling
// (billingceiling.collapse), which refuses the whole price for such a line,
// and the billable check (PricesRequiredUnits), so the two never disagree on
// a rate.
func PriceLineRefusal(l PriceLine) string {
	if !KnownPriceUnit(l.Unit) {
		// A unit this build cannot price is not zero: ignoring it would
		// silently drop a real charge out of the bound.
		return fmt.Sprintf(
			"the price catalog carries the unit %q, which this build cannot price; a unit it "+
				"cannot price is not a unit that costs nothing (AZ-27)", l.Unit)
	}
	if l.Amount < 0 {
		return fmt.Sprintf("the price catalog carries a negative amount for %q; a negative "+
			"price cannot bound anything", l.Unit)
	}
	return ""
}

// AdmissionPricing is the price admission charges a request routed to pm:
// its legacy price (provider_models.pricing) when that carries any line
// (LegacyBillable), else keyRate, the model-wide rate of its key
// (ModelKeyRate).
func AdmissionPricing(pm *ProviderModel, keyRate Pricing) Pricing {
	if pm.LegacyBillable() {
		return pm.Pricing
	}
	return keyRate
}

// AdmissionBillable reports whether admission can price every unit it
// requires of a request routed to pm in the dialect pm serves, at the price
// it would charge (AdmissionPricing): pm's own legacy price, or the
// model-wide rate of keyRows (ModelKeyRate), the rows serving pm's key, when
// pm has none. The dialect is pm's own (DialectPrice): a rate borrowed from
// another upstream only prices the units, it never chooses them. Nil is not
// billable.
func AdmissionBillable(pm *ProviderModel, keyRows []*ProviderModel) bool {
	if pm == nil {
		return false
	}
	return PricesRequiredUnits(pm.ServedDialectAt(DialectPrice(pm, keyRows)), AdmissionPricing(pm, ModelKeyRate(keyRows)))
}

// DialectPrice is the price pm's dialect is classified at (ServedDialectAt):
// its own legacy price when that carries any line, else the model-wide rate
// of the rows of keyRows with pm's upstream id (ProviderOriginalModelID), so
// an unpriced nova-3 row borrowing its upstream's per-second tariff is a
// transcription offering, and a per-second tariff of another upstream under
// the same key never turns a text offering into one. A row with no upstream
// id has no such evidence.
func DialectPrice(pm *ProviderModel, keyRows []*ProviderModel) Pricing {
	if pm.LegacyBillable() || pm.ProviderOriginalModelID == "" {
		return pm.Pricing
	}
	same := make([]*ProviderModel, 0, len(keyRows))
	for _, row := range keyRows {
		if row != nil && row.ProviderOriginalModelID == pm.ProviderOriginalModelID {
			same = append(same, row)
		}
	}
	return ModelKeyRate(same)
}
