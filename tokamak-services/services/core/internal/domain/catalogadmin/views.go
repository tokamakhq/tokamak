package catalogadmin

import (
	"context"
	"slices"
	"strings"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
)

// OfferingView is an offering as the admin area shows it.
type OfferingView struct {
	Offering *domainmodel.ProviderModel
	// Provider is nil when the provider was deleted.
	Provider *domainmodel.Provider
	// Eligible: active, not paused, on an active provider. The model's own
	// lifecycle is not part of it.
	Eligible bool
	Price    offeringprice.Resolved
}

// ModelView is a model with its offerings in route order.
type ModelView struct {
	Model     *domainmodel.ModelCatalog
	Offerings []OfferingView
}

// UnitRange is the lowest and highest amount of one price unit.
type UnitRange struct {
	Unit domainmodel.PriceUnit
	Min  domainmodel.MicroUSD
	Max  domainmodel.MicroUSD
}

// ModelSummary is one row of the model list.
type ModelSummary struct {
	Model *domainmodel.ModelCatalog
	// DefaultSell is the open model default; nil when there is none.
	DefaultSell *domainmodel.Pricing
	// CostRange spans the costs in effect of the model's offerings, per unit.
	CostRange         []UnitRange
	OfferingCount     int
	EligibleOfferings int
}

// ListFilter narrows the model list. Zero values do not filter.
type ListFilter struct {
	Lifecycle  domainmodel.Lifecycle
	Query      string
	ProviderID *uint
}

// resolve reads the offerings' open price versions straight from the
// repository. The admin views never use the inference path's cached
// resolver: its cache is per process, and a price write invalidates only the
// writing replica's, so another replica could give a stale editor back the
// version whose write just failed.
func (s *Service) resolve(ctx context.Context, offerings []*domainmodel.ProviderModel) (map[uint]offeringprice.Resolved, error) {
	return offeringprice.Load(ctx, s.repos.Prices, offerings)
}

// ListModels lists the models with their default sell price, cost range and
// offering counts.
func (s *Service) ListModels(ctx context.Context, f ListFilter) ([]ModelSummary, error) {
	if f.Lifecycle != "" && !f.Lifecycle.Valid() {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "lifecycle is draft, live or retired", nil, "91356570-80b8-4639-9647-23781a8b56b7")
	}
	models, err := s.repos.Catalogs.FindByFilter(ctx, domainmodel.ModelCatalogFilter{}, nil)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to list models")
	}
	offerings, err := s.repos.Offerings.FindByFilter(ctx, domainmodel.ProviderModelFilter{}, nil)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to list offerings")
	}
	byModel := map[uint][]*domainmodel.ProviderModel{}
	linked := []*domainmodel.ProviderModel{}
	for _, pm := range offerings {
		if pm != nil && pm.ModelCatalogID != nil {
			byModel[*pm.ModelCatalogID] = append(byModel[*pm.ModelCatalogID], pm)
			linked = append(linked, pm)
		}
	}
	_, active, err := s.providerActive(ctx, linked)
	if err != nil {
		return nil, err
	}
	resolved, err := s.resolve(ctx, linked)
	if err != nil {
		return nil, err
	}
	modelIDs := make([]uint, 0, len(models))
	for _, m := range models {
		modelIDs = append(modelIDs, m.ID)
	}
	sells := map[uint][]domainmodel.SellPriceVersion{}
	if len(modelIDs) > 0 {
		if sells, err = s.repos.Prices.OpenSells(ctx, modelIDs); err != nil {
			return nil, err
		}
	}
	q := strings.ToLower(strings.TrimSpace(f.Query))
	out := []ModelSummary{}
	for _, m := range models {
		if f.Lifecycle != "" && m.Lifecycle != f.Lifecycle {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(m.PublicID), q) && !strings.Contains(strings.ToLower(m.ModelDisplayName), q) {
			continue
		}
		mine := byModel[m.ID]
		if f.ProviderID != nil && !offeredBy(mine, *f.ProviderID) {
			continue
		}
		sum := ModelSummary{Model: m, OfferingCount: len(mine), EligibleOfferings: len(EligibleOfferings(mine, active))}
		for _, v := range sells[m.ID] {
			if v.ProviderModelID == nil {
				p := v.Price
				sum.DefaultSell = &p
			}
		}
		costs := []domainmodel.Pricing{}
		for _, pm := range mine {
			if r := resolved[pm.ID]; r.CostPriced {
				costs = append(costs, r.Cost)
			}
		}
		sum.CostRange = costRange(costs)
		out = append(out, sum)
	}
	return out, nil
}

func offeredBy(offerings []*domainmodel.ProviderModel, providerID uint) bool {
	for _, pm := range offerings {
		if pm.ProviderID == providerID {
			return true
		}
	}
	return false
}

func costRange(costs []domainmodel.Pricing) []UnitRange {
	idx := map[domainmodel.PriceUnit]int{}
	out := []UnitRange{}
	for _, c := range costs {
		for unit, amount := range unitAmounts(c) {
			i, ok := idx[unit]
			if !ok {
				idx[unit] = len(out)
				out = append(out, UnitRange{Unit: unit, Min: amount, Max: amount})
				continue
			}
			if amount < out[i].Min {
				out[i].Min = amount
			}
			if amount > out[i].Max {
				out[i].Max = amount
			}
		}
	}
	sortRanges(out)
	return out
}

func sortRanges(r []UnitRange) {
	for i := 1; i < len(r); i++ {
		for j := i; j > 0 && r[j].Unit < r[j-1].Unit; j-- {
			r[j], r[j-1] = r[j-1], r[j]
		}
	}
}

// GetModel returns a model and its offerings in route order, each with its
// resolved prices and eligibility.
func (s *Service) GetModel(ctx context.Context, modelID uint) (*ModelView, error) {
	m, err := loadModel(ctx, s.repos, modelID)
	if err != nil {
		return nil, err
	}
	offerings, err := offeringsOf(ctx, s.repos, m.ID)
	if err != nil {
		return nil, err
	}
	views, err := s.offeringViews(ctx, offerings)
	if err != nil {
		return nil, err
	}
	return &ModelView{Model: m, Offerings: views}, nil
}

// GetOffering returns one offering with its resolved prices.
func (s *Service) GetOffering(ctx context.Context, offeringID uint) (*OfferingView, error) {
	pm, err := loadOffering(ctx, s.repos, offeringID)
	if err != nil {
		return nil, err
	}
	views, err := s.offeringViews(ctx, []*domainmodel.ProviderModel{pm})
	if err != nil {
		return nil, err
	}
	return &views[0], nil
}

// OfferingViews resolves offerings the service just returned.
func (s *Service) OfferingViews(ctx context.Context, offerings []*domainmodel.ProviderModel) ([]OfferingView, error) {
	return s.offeringViews(ctx, offerings)
}

func (s *Service) offeringViews(ctx context.Context, offerings []*domainmodel.ProviderModel) ([]OfferingView, error) {
	providers, active, err := s.providerActive(ctx, offerings)
	if err != nil {
		return nil, err
	}
	resolved, err := s.resolve(ctx, offerings)
	if err != nil {
		return nil, err
	}
	out := make([]OfferingView, 0, len(offerings))
	for _, pm := range offerings {
		out = append(out, OfferingView{
			Offering: pm, Provider: providers[pm.ProviderID],
			Eligible: pm.Eligible() && active[pm.ProviderID], Price: resolved[pm.ID],
		})
	}
	return out, nil
}

// SellHistory is a model's sell-price versions: the default's and each
// override's, newest first.
type SellHistory struct {
	Default   []domainmodel.SellPriceVersion
	Overrides map[uint][]domainmodel.SellPriceVersion
}

// SellPriceHistory returns the model's sell-price history.
func (s *Service) SellPriceHistory(ctx context.Context, modelID uint) (*SellHistory, error) {
	if _, err := loadModel(ctx, s.repos, modelID); err != nil {
		return nil, err
	}
	versions, err := s.repos.Prices.SellHistory(ctx, modelID)
	if err != nil {
		return nil, err
	}
	h := &SellHistory{Default: []domainmodel.SellPriceVersion{}, Overrides: map[uint][]domainmodel.SellPriceVersion{}}
	for _, v := range versions {
		if v.ProviderModelID == nil {
			h.Default = append(h.Default, v)
		} else {
			h.Overrides[*v.ProviderModelID] = append(h.Overrides[*v.ProviderModelID], v)
		}
	}
	return h, nil
}

// CostHistory returns an offering's cost versions, newest first.
func (s *Service) CostHistory(ctx context.Context, offeringID uint) ([]domainmodel.CostVersion, error) {
	if _, err := loadOffering(ctx, s.repos, offeringID); err != nil {
		return nil, err
	}
	return s.repos.Prices.CostHistory(ctx, offeringID)
}

// Discovery runs one inbox view, for one provider or all.
func (s *Service) Discovery(ctx context.Context, view domainmodel.InboxView, providerID *uint) ([]domainmodel.InboxRow, error) {
	if !view.Valid() {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "view is new, price_changed or gone", nil, "7a56bb80-20a6-4750-a906-d9f00e795b4a")
	}
	return s.repos.Discovery.ListView(ctx, view, providerID)
}

// PreviewPrice re-rates the last 30 days of usage of the offerings a sell
// price write would reprice, its mirror scope (sellEditScope): the one
// offering for an override, or, for the default, every inheriting offering
// that already has a legacy price (under PRICE_SOURCE=offerings, every
// inheriting offering: the write projects the default onto each). Before
// the cutover an inheritor with no legacy price is shown unaffected,
// because the default write leaves it unpriced. Decision-less usage is matched by each affected
// offering's own routing key and provider, so an offering keyed differently
// from the model's public id keeps its fallback rows. The old price is what
// admission charges today: provider_models.pricing until PRICE_SOURCE is
// offerings, the resolved sell price after it. Before cutover an offering with
// no legacy price is charged the model-wide rate of its key
// (legacyModelKeyRates), so its traffic is re-rated wherever the write moves
// that rate, also an unpriced row of another model, or of none, serving an
// edited key; offering ids still lists only the offerings the write prices.
func (s *Service) PreviewPrice(ctx context.Context, modelID uint, offeringID *uint, price domainmodel.Pricing) (*offeringprice.PreviewResult, []uint, error) {
	if err := ValidatePrice(ctx, price); err != nil {
		return nil, nil, err
	}
	m, err := loadModel(ctx, s.repos, modelID)
	if err != nil {
		return nil, nil, err
	}
	offerings, err := offeringsOf(ctx, s.repos, m.ID)
	if err != nil {
		return nil, nil, err
	}
	resolved, err := offeringprice.Load(ctx, s.repos.Prices, offerings)
	if err != nil {
		return nil, nil, err
	}
	// Every offering goes to the previewer, the unaffected ones at their
	// current price, so a provider serving the model at more than one price
	// is seen as ambiguous whichever offering is previewed.
	all := make([]offeringprice.PreviewOffering, 0, len(offerings))
	ids := []uint{}
	found := offeringID == nil
	scope := sellEditScope(offeringID, s.offeringsMode())
	// Before cutover inference bills from the legacy price, which can differ
	// from the sell price (an offering not yet backfilled has none), so the
	// baseline is the rate actually charged.
	legacyAdmission := !s.costEditsAllowed()
	inScope := map[uint]bool{}
	for _, pm := range offerings {
		if scope.includes(pm, resolved[pm.ID]) {
			inScope[pm.ID] = true
		}
	}
	var keyOld, keyNew map[string]domainmodel.Pricing
	var outside []*domainmodel.ProviderModel
	if legacyAdmission {
		if keyOld, keyNew, outside, err = s.legacyModelKeyRates(ctx, offerings, inScope, price); err != nil {
			return nil, nil, err
		}
	}
	for _, pm := range offerings {
		r := resolved[pm.ID]
		old, next := domainmodel.Pricing{}, domainmodel.Pricing{}
		switch {
		case legacyAdmission && pm.LegacyBillable():
			old = normalizedPrice(pm.Pricing)
			next = old
		case legacyAdmission:
			// Admission prices an unpriced serving row at the model-wide
			// rate of its key, which the write can move.
			old, next = keyOld[pm.ModelPublicID], keyNew[pm.ModelPublicID]
		case r.SellPriced:
			old, next = r.Sell, r.Sell
		}
		o := offeringprice.PreviewOffering{OfferingID: pm.ID, ProviderID: pm.ProviderID, ModelKey: pm.ModelPublicID,
			Old: old, New: next, Unaffected: true}
		if offeringID != nil && pm.ID == *offeringID {
			found = true
		}
		if inScope[pm.ID] {
			o.New, o.Unaffected = normalizedPrice(price), false
			ids = append(ids, pm.ID)
		} else if domainmodel.PricingHash(old.Lines) != domainmodel.PricingHash(next.Lines) {
			o.Unaffected = false
		}
		all = append(all, o)
	}
	// An unpriced row of another model, or of none, serving an edited key
	// is charged the same model-wide rate, so its traffic is re-rated
	// wherever the write moves that rate.
	for _, row := range outside {
		old, next := keyOld[row.ModelPublicID], keyNew[row.ModelPublicID]
		if domainmodel.PricingHash(old.Lines) == domainmodel.PricingHash(next.Lines) {
			continue
		}
		all = append(all, offeringprice.PreviewOffering{OfferingID: row.ID, ProviderID: row.ProviderID, ModelKey: row.ModelPublicID,
			Old: old, New: next})
	}
	if !found {
		return nil, nil, notFound(ctx, "offering of this model", "b5a4bcda-76ad-4a48-bb2e-a5dff370fca2")
	}
	res, err := s.previewer.Preview(ctx, all)
	if err != nil {
		return nil, nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to preview the price")
	}
	return &res, ids, nil
}

// legacyModelKeyRates is the model-wide rate admission falls back to before
// cutover for a serving row with no price of its own
// (pricing.DBSource.LookupCatalog): per unit, the highest amount across every
// active row sharing the key, whatever its model. It returns that rate,
// before the write and after it (the offerings in scope then priced at
// price), for every key the write edits (an offering in scope serves it)
// and every key of the model's unpriced offerings, and outside: the rows
// with no legacy price serving one of those keys that are not the model's
// offerings, of another model or of none, charged the same rate.
func (s *Service) legacyModelKeyRates(ctx context.Context, offerings []*domainmodel.ProviderModel, inScope map[uint]bool, price domainmodel.Pricing) (before, after map[string]domainmodel.Pricing, outside []*domainmodel.ProviderModel, err error) {
	own := map[uint]bool{}
	keys := []string{}
	for _, pm := range offerings {
		own[pm.ID] = true
		if (inScope[pm.ID] || !pm.LegacyBillable()) && !slices.Contains(keys, pm.ModelPublicID) {
			keys = append(keys, pm.ModelPublicID)
		}
	}
	before, after = map[string]domainmodel.Pricing{}, map[string]domainmodel.Pricing{}
	if len(keys) == 0 {
		// An empty ModelPublicIDs filter reads every row.
		return before, after, nil, nil
	}
	slices.Sort(keys)
	rows, err := s.repos.Offerings.FindByFilter(ctx, domainmodel.ProviderModelFilter{ModelPublicIDs: &keys}, nil)
	if err != nil {
		return nil, nil, nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read the model-wide rate")
	}
	byKey := map[string][]*domainmodel.ProviderModel{}
	for _, row := range rows {
		byKey[row.ModelPublicID] = append(byKey[row.ModelPublicID], row)
		if !own[row.ID] && !row.LegacyBillable() {
			outside = append(outside, row)
		}
	}
	for _, key := range keys {
		before[key] = maxRate(byKey[key], nil, price)
		after[key] = maxRate(byKey[key], inScope, price)
	}
	return before, after, outside, nil
}

// maxRate is the model-wide rate of the rows' key (domainmodel.ModelKeyRate,
// the rate admission falls back to), a row in override priced at price
// instead of its own.
func maxRate(rows []*domainmodel.ProviderModel, override map[uint]bool, price domainmodel.Pricing) domainmodel.Pricing {
	priced := make([]*domainmodel.ProviderModel, 0, len(rows))
	for _, row := range rows {
		if row != nil && override[row.ID] {
			cp := *row
			cp.Pricing = price
			row = &cp
		}
		priced = append(priced, row)
	}
	return normalizedPrice(domainmodel.ModelKeyRate(priced))
}
