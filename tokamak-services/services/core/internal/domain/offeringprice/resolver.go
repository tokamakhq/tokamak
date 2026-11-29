// Package offeringprice turns an offering into what it sells for and what it
// costs to serve, from the append-only price versions.
package offeringprice

import (
	"context"

	domainmodel "tokamak/core/internal/domain/model"
)

// Resolved is an offering's sell price and cost, each with the version it
// came from. A nil version id with Priced false means there is none.
type Resolved struct {
	Sell          domainmodel.Pricing
	SellVersionID *uint
	SellPriced    bool
	// SellOverride reports that the sell price is the offering's own
	// override rather than the model default.
	SellOverride bool

	Cost          domainmodel.Pricing
	CostVersionID *uint
	CostPriced    bool
	// CostSource is the source of the cost in effect; empty when there is
	// none.
	CostSource domainmodel.CostSource

	// Identity is the offering as the same statement read it; nil when the repository reads no identity (test fakes).
	Identity *domainmodel.OfferingIdentity
}

// Pick applies the pricing rules to one offering's open versions:
//
//   - sell: the open override for the offering, otherwise the open model
//     default, otherwise not priced;
//   - cost: the open manual version, otherwise the open synced version,
//     otherwise the open legacy version.
//
// sells are the open sell versions of the offering's model (default and
// every override); costs are the offering's open cost versions. It is pure,
// so a caller inside a transaction can resolve without the cache.
func Pick(offeringID uint, sells []domainmodel.SellPriceVersion, costs []domainmodel.CostVersion) Resolved {
	var r Resolved
	var def, override *domainmodel.SellPriceVersion
	for i := range sells {
		v := &sells[i]
		switch {
		case v.ProviderModelID == nil:
			def = v
		case *v.ProviderModelID == offeringID:
			override = v
		}
	}
	if chosen := override; chosen != nil || def != nil {
		if chosen == nil {
			chosen = def
		}
		id := chosen.ID
		r.Sell, r.SellVersionID, r.SellPriced, r.SellOverride = chosen.Price, &id, true, override != nil
	}

	var best *domainmodel.CostVersion
	for i := range costs {
		v := &costs[i]
		if best == nil || costRank(v.Source) < costRank(best.Source) {
			best = v
		}
	}
	if best != nil {
		id := best.ID
		r.Cost, r.CostVersionID, r.CostPriced, r.CostSource = best.Price, &id, true, best.Source
	}
	return r
}

func costRank(s domainmodel.CostSource) int {
	switch s {
	case domainmodel.CostSourceManual:
		return 0
	case domainmodel.CostSourceSynced:
		return 1
	default:
		return 2
	}
}

// Resolver resolves offerings from the database on every call, with NO
// process-local cache: inference prices every request at the versions open
// when it is priced, whichever core replica published or closed them, so a
// replica can never serve a closed sell or cost version. Each call is one statement (the repository's OpenPrices).
type Resolver struct {
	prices domainmodel.OfferingPriceRepository
}

// NewResolver returns a resolver reading the given versions.
func NewResolver(prices domainmodel.OfferingPriceRepository) *Resolver {
	return &Resolver{prices: prices}
}

// Resolve returns one offering's prices.
func (r *Resolver) Resolve(ctx context.Context, pm *domainmodel.ProviderModel) (Resolved, error) {
	out, err := r.ResolveMany(ctx, []*domainmodel.ProviderModel{pm})
	if err != nil {
		return Resolved{}, err
	}
	return out[pm.ID], nil
}

// ResolveMany returns the prices of every offering, keyed by offering id,
// read in one pass (Load).
func (r *Resolver) ResolveMany(ctx context.Context, offerings []*domainmodel.ProviderModel) (map[uint]Resolved, error) {
	return Load(ctx, r.prices, offerings)
}

// SnapshotReader is a repository that reads the open sell and cost versions
// and the offerings' identity in one statement
// (modelrepo.OfferingPriceRepository.OpenPrices).
type SnapshotReader interface {
	OpenPrices(ctx context.Context, modelCatalogIDs, providerModelIDs []uint) (map[uint][]domainmodel.SellPriceVersion, map[uint][]domainmodel.CostVersion, map[uint]domainmodel.OfferingIdentity, error)
}

// openPrices reads the open versions of a scope: from one snapshot, with
// the offerings' identity, when the repository can (every production one),
// so a sell and a cost published between two reads are never paired with
// the other's old version; else (test fakes) with two reads
// and no identity (nil).
func openPrices(ctx context.Context, prices domainmodel.OfferingPriceRepository, modelIDs, offeringIDs []uint) (map[uint][]domainmodel.SellPriceVersion, map[uint][]domainmodel.CostVersion, map[uint]domainmodel.OfferingIdentity, error) {
	if snap, ok := prices.(SnapshotReader); ok {
		return snap.OpenPrices(ctx, modelIDs, offeringIDs)
	}
	sells := map[uint][]domainmodel.SellPriceVersion{}
	if len(modelIDs) > 0 {
		var err error
		if sells, err = prices.OpenSells(ctx, modelIDs); err != nil {
			return nil, nil, nil, err
		}
	}
	costs, err := prices.OpenCosts(ctx, offeringIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	return sells, costs, nil, nil
}

// Load resolves offerings straight from the repository, with no cache. It is
// what a caller inside a transaction uses. The sell and cost versions, and
// each offering's identity, come from one snapshot (openPrices). Sells are
// picked by the model link of the row passed in; a caller that routes
// compares it with Identity's (pricesource.Fresh).
func Load(ctx context.Context, prices domainmodel.OfferingPriceRepository, offerings []*domainmodel.ProviderModel) (map[uint]Resolved, error) {
	modelIDs := []uint{}
	offeringIDs := []uint{}
	seen := map[uint]bool{}
	for _, pm := range offerings {
		if pm == nil {
			continue
		}
		offeringIDs = append(offeringIDs, pm.ID)
		if pm.ModelCatalogID != nil && !seen[*pm.ModelCatalogID] {
			seen[*pm.ModelCatalogID] = true
			modelIDs = append(modelIDs, *pm.ModelCatalogID)
		}
	}
	sells, costs, identities, err := openPrices(ctx, prices, modelIDs, offeringIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[uint]Resolved, len(offerings))
	for _, pm := range offerings {
		if pm == nil {
			continue
		}
		var modelSells []domainmodel.SellPriceVersion
		if pm.ModelCatalogID != nil {
			modelSells = sells[*pm.ModelCatalogID]
		}
		r := Pick(pm.ID, modelSells, costs[pm.ID])
		if identities != nil {
			id := identities[pm.ID] // zero (Found false) when the offering is gone
			r.Identity = &id
		}
		out[pm.ID] = r
	}
	return out, nil
}
