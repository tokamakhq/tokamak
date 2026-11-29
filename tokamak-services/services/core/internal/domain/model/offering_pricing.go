package model

import (
	"sort"
	"time"
)

// OfferingIdentity is what the per-request price read returns of an
// offering beside its open sell and cost versions, from the same statement:
// the fields routing selects by and the forwarder
// sends. Under PRICE_SOURCE=offerings they replace a cached row's, so a
// request is forwarded to the upstream id its price was read with, on any
// core replica. Found is false when the offering is gone; ProviderActive is
// false when its provider is inactive or gone.
type OfferingIdentity struct {
	Found          bool
	ModelCatalogID *uint
	ModelPublicID  string
	Upstream       string
	Active         bool
	PausedAt       *time.Time
	ProviderActive bool
	RoutePosition  *int
}

// OfferingPricing is an offering's price as the offering price source
// resolved it for one request (domain/pricesource): the sell price
// (the offering's override, else the model default), the cost to serve
// (manual, else synced, else legacy), the version each came from, and the
// legacy provider_models.pricing the row was read with.
//
// Authoritative is set when PRICE_SOURCE=offerings: the row's Pricing then
// already holds Sell (empty when the offering has no sell price), and the
// charge, the hold and provider_cost_usd come from here. Otherwise
// (PRICE_SOURCE=shadow) it is computed beside the legacy price and only
// compared with it.
type OfferingPricing struct {
	Authoritative bool

	// Legacy is provider_models.pricing as read, before any replacement.
	Legacy Pricing

	Sell          Pricing
	SellPriced    bool
	SellVersionID *uint
	SellOverride  bool

	Cost          Pricing
	CostPriced    bool
	CostVersionID *uint
	CostSource    CostSource

	// Holds are the candidates the router may pick for the request this row
	// was selected for, this row included, each with its own sell price and
	// its own token limits: the admission hold is the highest ceiling over
	// them, whatever the serving offering charges. Set on the
	// selected row only.
	Holds []OfferingHold

	// Route is, under PRICE_SOURCE=shadow only, the offering offerings
	// would serve the request from, with its own sell price and token
	// limits: shadow's hold comparison is quoted at it (raised over Holds),
	// while Sell and Cost stay this row's own, the offering legacy served,
	// for the usage comparisons. Nil when offerings would serve no priced
	// offering.
	Route *OfferingHold

	// ProducerChanged is, under PRICE_SOURCE=shadow only, set when the
	// request's fresh read found this offering gone, forwarding to another
	// upstream, or bound to another model or key than the cached row the
	// request is served from: Sell and Cost are then not the versions of
	// what produced the usage, so the settle and cost comparisons count
	// unavailable. The hold (Route, Holds) is unaffected.
	ProducerChanged bool
}

// OfferingHold is one candidate the admission hold covers: its sell price
// (SellPriced false when it has none, which the hold cannot rate) and its
// own token limits, which bound the request's output on it.
type OfferingHold struct {
	OfferingID  uint
	Sell        Pricing
	SellPriced  bool
	TokenLimits *TokenLimits
}

// RouteOrderSelect is the routing policy once prices come from offerings:
// the candidate the admins ordered first
// (route_position, lowest first, a missing position after every number).
//
// Candidates tied on position, or all without one, keep the legacy winner:
// LegacySelect over their LEGACY prices (Offering.Legacy on an annotated
// row, which PRICE_SOURCE=offerings has repriced at its sell price), in id
// order. The legacy winner of the whole set is among the tied rows whenever
// it ties on position, and LegacySelect over a subset that contains it picks
// it again, so a key nobody ordered routes exactly as it did before, and the
// choice never depends on the offering prices or on the input order.
// Shadow and offerings run this same function over the same annotated rows,
// so shadow's route count predicts exactly what offerings would serve.
//
// candidates are a key's eligible rows; positions of rows of different
// models sharing one key are compared as they are.
func RouteOrderSelect(candidates []*ProviderModel) *ProviderModel {
	rows := make([]*ProviderModel, 0, len(candidates))
	for _, pm := range candidates {
		if pm != nil {
			rows = append(rows, pm)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	sort.SliceStable(rows, func(i, j int) bool { return positionLess(rows[i].RoutePosition, rows[j].RoutePosition) })
	first := rows[0].RoutePosition
	tied := []*ProviderModel{}
	for _, pm := range rows {
		if !positionLess(first, pm.RoutePosition) {
			tied = append(tied, pm)
		}
	}
	if len(tied) == 1 {
		return tied[0]
	}
	sort.SliceStable(tied, func(i, j int) bool { return tied[i].ID < tied[j].ID })
	legacy := make([]*ProviderModel, len(tied))
	for i, pm := range tied {
		cp := *pm
		if pm.Offering != nil {
			cp.Pricing = pm.Offering.Legacy
		}
		legacy[i] = &cp
	}
	winner := LegacySelect(legacy)
	for i, pm := range legacy {
		if pm == winner {
			return tied[i]
		}
	}
	return tied[0]
}

// positionLess orders route positions: a number before none, lower first.
func positionLess(a, b *int) bool {
	switch {
	case a == nil:
		return false
	case b == nil:
		return true
	default:
		return *a < *b
	}
}
