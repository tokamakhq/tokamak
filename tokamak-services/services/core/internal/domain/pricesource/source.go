// Package pricesource decides where inference reads a price from:
// provider_models.pricing (legacy), both with the offering versions compared
// only (shadow), or the offering versions (offerings).
//
// PRICE_SOURCE is read once at startup; boot installs the one Source every
// request reads (Install, Current).
package pricesource

import (
	"context"
	"strings"
	"sync/atomic"

	"github.com/rs/zerolog/log"

	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/routingcost"
)

// Mode is where inference reads a price from.
type Mode string

const (
	// Legacy reads provider_models.pricing for routing, the hold, the charge
	// and the cost to serve: the behaviour before offerings existed. The default.
	Legacy Mode = "legacy"
	// Shadow reads provider_models.pricing, and beside it resolves the
	// offering versions and counts every difference
	// (tokamak_price_source_shadow_total). Nothing it resolves is used.
	Shadow Mode = "shadow"
	// Offerings routes by the admins' order, holds the highest sell price
	// over the offerings the router may pick, charges the serving offering's
	// sell price and records its cost version as the cost to serve.
	Offerings Mode = "offerings"
)

// ParseMode reads the setting trimmed and case-insensitively. Empty is
// Legacy. An unknown value is Legacy with ok false, so the caller logs it:
// money never moves to a source nobody chose.
func ParseMode(value string) (Mode, bool) {
	switch Mode(strings.ToLower(strings.TrimSpace(value))) {
	case "", Legacy:
		return Legacy, true
	case Shadow:
		return Shadow, true
	case Offerings:
		return Offerings, true
	default:
		return Legacy, false
	}
}

// Resolver resolves offerings' prices; *offeringprice.Resolver (uncached) is
// the production one.
type Resolver interface {
	ResolveMany(ctx context.Context, offerings []*domainmodel.ProviderModel) (map[uint]offeringprice.Resolved, error)
}

// Source is one process's price source.
type Source struct {
	mode     Mode
	resolver Resolver
}

// New returns a source in mode reading prices through resolver. A nil
// resolver can only serve Legacy.
func New(mode Mode, resolver Resolver) *Source {
	if resolver == nil {
		mode = Legacy
	}
	return &Source{mode: mode, resolver: resolver}
}

// Mode reports the source's mode; a nil source is Legacy.
func (s *Source) Mode() Mode {
	if s == nil {
		return Legacy
	}
	return s.mode
}

// Authoritative reports PRICE_SOURCE=offerings.
func (s *Source) Authoritative() bool { return s.Mode() == Offerings }

var current atomic.Pointer[Source]

// Install makes s the process's source. Boot calls it once; nil restores
// Legacy (tests).
func Install(s *Source) { current.Store(s) }

// Current is the installed source, nil (Legacy) before Install.
func Current() *Source { return current.Load() }

// Annotate returns copies of candidates carrying their offering prices
// (ProviderModel.Offering). In Offerings mode each copy's Pricing is
// replaced with its sell price, empty when the offering has none, so every
// reader of the row downstream reads the offering price. In Legacy mode it
// returns candidates unchanged. The originals, which the resolution cache
// shares across requests, are never written.
func (s *Source) Annotate(ctx context.Context, candidates []*domainmodel.ProviderModel) ([]*domainmodel.ProviderModel, error) {
	annotated, _, err := s.resolve(ctx, candidates)
	return annotated, err
}

// resolve is Annotate with the read it made: one resolver call (one
// statement) for every candidate.
func (s *Source) resolve(ctx context.Context, candidates []*domainmodel.ProviderModel) ([]*domainmodel.ProviderModel, map[uint]offeringprice.Resolved, error) {
	if s.Mode() == Legacy || len(candidates) == 0 {
		return candidates, nil, nil
	}
	resolved, err := s.resolver.ResolveMany(ctx, candidates)
	if err != nil {
		return nil, nil, err
	}
	return Overlay(candidates, resolved, s.Authoritative()), resolved, nil
}

// Fresh replaces the routing identity of annotated rows, copies a process
// may have cached, with what the request's own price read returned of them
// in the same statement as their prices (offeringprice.Resolved.Identity): the upstream id the request is forwarded to, the
// route position, active and paused. A row whose offering is gone, no
// longer eligible, on an inactive provider, or linked to another model or
// key than the cached row says (it is no longer this key's candidate) is
// dropped. A row read with no identity (a repository that reads none: test
// fakes) is kept as it is. The rows are the caller's copies (Overlay's)
// and are written in place.
func Fresh(annotated []*domainmodel.ProviderModel, resolved map[uint]offeringprice.Resolved) []*domainmodel.ProviderModel {
	out := make([]*domainmodel.ProviderModel, 0, len(annotated))
	for _, pm := range annotated {
		id := resolved[pm.ID].Identity
		if id == nil {
			out = append(out, pm)
			continue
		}
		if !servesKey(pm, id) {
			log.Info().Uint("offering", pm.ID).Str("model", pm.ModelPublicID).
				Msg("price source: an offering this replica had cached no longer serves its key; skipped")
			continue
		}
		pm.ProviderOriginalModelID = id.Upstream
		pm.Active, pm.PausedAt, pm.RoutePosition = id.Active, id.PausedAt, id.RoutePosition
		out = append(out, pm)
	}
	return out
}

// servesKey reports whether id, an offering as a fresh read found it, is
// still an eligible offering of pm's model and key on an active provider.
func servesKey(pm *domainmodel.ProviderModel, id *domainmodel.OfferingIdentity) bool {
	return id.Found && id.Active && id.PausedAt == nil && id.ProviderActive &&
		sameLink(pm.ModelCatalogID, id.ModelCatalogID) && strings.EqualFold(pm.ModelPublicID, id.ModelPublicID)
}

// sameProducer reports whether id, an offering as a fresh read found it,
// is still what pm, the cached row a request is forwarded from, produces:
// found, the same upstream, the same model and key binding.
func sameProducer(pm *domainmodel.ProviderModel, id *domainmodel.OfferingIdentity) bool {
	return id.Found && strings.TrimSpace(id.Upstream) == strings.TrimSpace(pm.ProviderOriginalModelID) &&
		sameLink(pm.ModelCatalogID, id.ModelCatalogID) && strings.EqualFold(pm.ModelPublicID, id.ModelPublicID)
}

func sameLink(a, b *uint) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// Overlay is Annotate's pure half: copies of rows carrying resolved, and,
// when authoritative, priced at their sell price.
func Overlay(rows []*domainmodel.ProviderModel, resolved map[uint]offeringprice.Resolved, authoritative bool) []*domainmodel.ProviderModel {
	out := make([]*domainmodel.ProviderModel, 0, len(rows))
	for _, pm := range rows {
		if pm == nil {
			continue
		}
		cp := *pm
		r := resolved[pm.ID]
		cp.Offering = &domainmodel.OfferingPricing{
			Authoritative: authoritative,
			Legacy:        pm.Pricing,
			Sell:          r.Sell, SellPriced: r.SellPriced, SellVersionID: r.SellVersionID, SellOverride: r.SellOverride,
			Cost: r.Cost, CostPriced: r.CostPriced, CostVersionID: r.CostVersionID, CostSource: r.CostSource,
		}
		if authoritative {
			cp.Pricing = domainmodel.Pricing{}
			if r.SellPriced {
				cp.Pricing = r.Sell
			}
		}
		out = append(out, &cp)
	}
	return out
}

// Select picks the offering a request is routed to among candidates (a
// key's servable rows) and returns a copy carrying its offering prices.
//
//   - Legacy: routingcost.Select, unchanged.
//   - Shadow: routingcost.Select over the legacy prices; the route order's
//     pick is counted against it (stage route).
//   - Offerings: the admins' route order (domainmodel.RouteOrderSelect)
//     over the offering prices, each candidate's routing identity (upstream
//     id, route position, eligibility) replaced by what the same read
//     returned (Fresh), so the row forwarded is the row priced. A price
//     read failure is returned: the request cannot be priced.
//
// Under offerings an offering is a routing CANDIDATE only if it is priced
// from its versions (Candidate: an open sell version that bills its
// dialect and an open cost version), read at request time like "paused"
// (decision D-6a1). An unpriced offering is skipped and counted
// (tokamak_price_source_unpriced_candidates_total); its priced siblings
// serve. A key with no priced offering is served as an unpriced model is:
// the route order's pick with no sell price, which admission refuses for
// a charged request and serves uncharged otherwise.
//
// Shadow and offerings decide the prospective route with the one function
// (routeOrder) over the same annotated rows with the same fresh identity
// (Fresh; shadow on copies), so shadow's route count
// and hold candidates predict exactly what offerings would serve.
//
// The winner's Holds lists every candidate the router may pick, itself
// included, each with its own sell price and token limits.
func (s *Source) Select(ctx context.Context, candidates []*domainmodel.ProviderModel) (*domainmodel.ProviderModel, error) {
	switch s.Mode() {
	case Offerings:
		// One read gives the candidates' prices and their identity; both
		// selection and the forwarded upstream id come from it (Fresh).
		annotated, resolved, err := s.resolve(ctx, candidates)
		if err != nil {
			return nil, err
		}
		return s.selectOfferings(ctx, Fresh(annotated, resolved)), nil
	case Shadow:
		annotated, resolved, err := s.resolve(ctx, candidates)
		if err != nil {
			inferencemetrics.ObservePriceShadow(inferencemetrics.PriceStageRoute, inferencemetrics.PriceResultError)
			log.Warn().Err(err).Msg("price source shadow: could not resolve the offering prices; the legacy price serves the request")
			return routingcost.Select(ctx, candidates), nil
		}
		best := routingcost.Select(ctx, annotated)
		if best == nil {
			return nil, nil
		}
		// The prospective route and its hold candidates from the same
		// fresh identity offerings forwards from,
		// over copies: the served legacy rows keep their cached identity.
		ordered, priced := routeOrder(s.mode, Fresh(clones(annotated), resolved))
		result := inferencemetrics.PriceResultMatch
		// The route matches only when offerings would forward to the same
		// offering AND the same upstream: the served row
		// forwards to its cached upstream, ordered to the fresh one.
		if ordered == nil || ordered.ID != best.ID || len(priced) == 0 ||
			strings.TrimSpace(ordered.ProviderOriginalModelID) != strings.TrimSpace(best.ProviderOriginalModelID) {
			result = inferencemetrics.PriceResultDiffers
			log.Info().Uint("legacy_offering", best.ID).Uint("route_order_offering", idOf(ordered)).
				Str("legacy_upstream", best.ProviderOriginalModelID).Str("route_order_upstream", upstreamOf(ordered)).
				Str("model", best.ModelPublicID).
				Msg("price source shadow: the route order would serve this request from another offering or upstream, or from none priced")
		}
		inferencemetrics.ObservePriceShadow(inferencemetrics.PriceStageRoute, result)
		// The hold is compared at the offering offerings would serve, read
		// before best's own side may be cleared below.
		var route *domainmodel.OfferingHold
		if len(priced) > 0 {
			route = &domainmodel.OfferingHold{OfferingID: ordered.ID, Sell: ordered.Offering.Sell,
				SellPriced: ordered.Offering.SellPriced, TokenLimits: ordered.TokenLimits}
		}
		holds := holdsOf(priced)
		if !Candidate(best) {
			// Offerings would not route to it: its own offering side, which
			// the usage comparisons rate, is unpriced.
			unpricedOffering(best.Offering)
		}
		best.Offering.Holds, best.Offering.Route = holds, route
		// The usage comparisons rate best's versions only when the fresh
		// read is the producer legacy forwards to: same upstream, same
		// binding.
		if id := resolved[best.ID].Identity; id != nil && !sameProducer(best, id) {
			best.Offering.ProducerChanged = true
			log.Info().Uint("offering", best.ID).Str("legacy_upstream", best.ProviderOriginalModelID).
				Str("read_upstream", id.Upstream).Str("model", best.ModelPublicID).
				Msg("price source shadow: the served offering was remapped, rebound or removed since it was cached; its settle and cost comparisons are unavailable")
		}
		return best, nil
	default:
		return routingcost.Select(ctx, candidates), nil
	}
}

// clones are shallow copies of rows, for Fresh to write without touching
// the rows a caller serves.
func clones(rows []*domainmodel.ProviderModel) []*domainmodel.ProviderModel {
	out := make([]*domainmodel.ProviderModel, 0, len(rows))
	for _, pm := range rows {
		cp := *pm
		out = append(out, &cp)
	}
	return out
}

// selectOfferings is PRICE_SOURCE=offerings' selection over annotated rows
// whose identity is the request's read (Fresh).
func (s *Source) selectOfferings(ctx context.Context, annotated []*domainmodel.ProviderModel) *domainmodel.ProviderModel {
	// routingcost.Select still records the request's quotes (now at the
	// sell prices); the route order decides.
	_ = routingcost.Select(ctx, annotated)
	best, priced := routeOrder(s.mode, annotated)
	if best == nil {
		return nil
	}
	if d := routingcost.FromContext(ctx); d != nil {
		d.Chosen = best.ID
		d.Reason = "route_order"
	}
	if len(priced) == 0 {
		unpriced(best)
		return best
	}
	best.Offering.Holds = holdsOf(priced)
	return best
}

// SelectEach is Select for several keys at once, each group one key's
// candidates, with ONE price read for every group (GET /v1/models lists every key from one query). The result has one entry
// per group, nil when the group serves nothing. Only PRICE_SOURCE=offerings
// reads once; another mode selects each group as Select does.
func (s *Source) SelectEach(ctx context.Context, groups [][]*domainmodel.ProviderModel) ([]*domainmodel.ProviderModel, error) {
	out := make([]*domainmodel.ProviderModel, len(groups))
	if s.Mode() != Offerings {
		for i, g := range groups {
			pm, err := s.Select(ctx, g)
			if err != nil {
				return nil, err
			}
			out[i] = pm
		}
		return out, nil
	}
	all := []*domainmodel.ProviderModel{}
	for _, g := range groups {
		for _, pm := range g {
			if pm != nil {
				all = append(all, pm)
			}
		}
	}
	annotated, resolved, err := s.resolve(ctx, all)
	if err != nil {
		return nil, err
	}
	next := 0
	for i, g := range groups {
		n := 0
		for _, pm := range g {
			if pm != nil {
				n++
			}
		}
		out[i] = s.selectOfferings(ctx, Fresh(annotated[next:next+n], resolved))
		next += n
	}
	return out, nil
}

// Candidate reports whether PRICE_SOURCE=offerings may route to pm, an
// annotated row: it has an open sell version that prices every unit its
// dialect requires and an open cost version (decision D-6a1, the boot
// preflight's rule read at request time).
func Candidate(pm *domainmodel.ProviderModel) bool {
	if pm == nil || pm.Offering == nil {
		return false
	}
	return Priced(pm, offeringprice.Resolved{Sell: pm.Offering.Sell, SellPriced: pm.Offering.SellPriced, CostPriced: pm.Offering.CostPriced})
}

// Priced is Candidate for a row and the versions a caller already resolved
// for it (a write's guard, inside its transaction): an open sell version
// that prices every unit pm's dialect requires and an open cost version.
func Priced(pm *domainmodel.ProviderModel, r offeringprice.Resolved) bool {
	if pm == nil || !r.SellPriced || !r.CostPriced {
		return false
	}
	sold := *pm
	sold.Pricing = r.Sell
	return domainmodel.AdmissionBillable(&sold, nil)
}

// routeOrder is the prospective route shadow and offerings share: the
// route order over the priced candidates (Candidate), or, when none is
// priced, over every row (the caller serves that pick unpriced). Unpriced
// rows are counted and logged, by mode.
func routeOrder(mode Mode, annotated []*domainmodel.ProviderModel) (*domainmodel.ProviderModel, []*domainmodel.ProviderModel) {
	priced := make([]*domainmodel.ProviderModel, 0, len(annotated))
	var skipped []uint
	for _, pm := range annotated {
		if Candidate(pm) {
			priced = append(priced, pm)
		} else {
			skipped = append(skipped, pm.ID)
		}
	}
	if len(skipped) > 0 {
		inferencemetrics.ObservePriceUnpricedCandidates(string(mode), len(skipped))
		key := ""
		if len(annotated) > 0 {
			key = annotated[0].ModelPublicID
		}
		log.Warn().Str("mode", string(mode)).Str("model", key).Uints("offerings", skipped).
			Msg("price source: offerings without an open sell version billing their dialect and an open cost version are not routing candidates")
	}
	if len(priced) == 0 {
		return domainmodel.RouteOrderSelect(annotated), nil
	}
	return domainmodel.RouteOrderSelect(priced), priced
}

// unpriced makes pm, a row offerings serves with no priced candidate, an
// unpriced model: no sell price, no hold.
func unpriced(pm *domainmodel.ProviderModel) {
	pm.Pricing = domainmodel.Pricing{}
	unpricedOffering(pm.Offering)
}

func unpricedOffering(o *domainmodel.OfferingPricing) {
	o.Sell, o.SellPriced, o.SellVersionID, o.SellOverride = domainmodel.Pricing{}, false, nil, false
	o.Holds = nil
}

// holdsOf is every candidate's own sell price and token limits.
func holdsOf(annotated []*domainmodel.ProviderModel) []domainmodel.OfferingHold {
	out := make([]domainmodel.OfferingHold, 0, len(annotated))
	for _, pm := range annotated {
		if pm.Offering == nil {
			continue
		}
		out = append(out, domainmodel.OfferingHold{
			OfferingID: pm.ID, Sell: pm.Offering.Sell, SellPriced: pm.Offering.SellPriced, TokenLimits: pm.TokenLimits,
		})
	}
	return out
}

func upstreamOf(pm *domainmodel.ProviderModel) string {
	if pm == nil {
		return ""
	}
	return pm.ProviderOriginalModelID
}

func idOf(pm *domainmodel.ProviderModel) uint {
	if pm == nil {
		return 0
	}
	return pm.ID
}
