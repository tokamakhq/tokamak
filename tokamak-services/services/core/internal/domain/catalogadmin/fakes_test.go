package catalogadmin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
)

// store is an in-memory catalog. The fake unit of work snapshots it before
// fn and restores the snapshot when fn fails, so a test sees exactly what a
// rolled-back transaction leaves.
type store struct {
	models     map[uint]domainmodel.ModelCatalog
	offerings  map[uint]domainmodel.ProviderModel
	costs      []domainmodel.CostVersion
	sells      []domainmodel.SellPriceVersion
	discovered map[uint]domainmodel.DiscoveredModel
	nextID     uint
	inTx       bool
	// failMirror makes SetPricingMirror fail, to test a rollback.
	failMirror bool
	// deleted holds "providerID/key" of soft-deleted offerings.
	deleted map[string]bool
	// locks counts LockForUpdate calls per model.
	locks map[uint]int
	// keyLocks records the model keys LockByModelKey was called with.
	keyLocks []string
	// viewReads records, per ListView call, whether it ran in a transaction
	// and how many model locks were held then.
	viewReads []viewRead
	// afterViewRead, when set, runs once after the first ListView call made
	// outside a transaction: a concurrent write between a read and a decision.
	afterViewRead func(s *store)
	// afterOfferingRead, when set, runs after every offering read by id; it
	// gets the read's number, from 1, to act as a write another writer
	// commits between the service's last read and its update.
	afterOfferingRead func(s *store, n int)
	offeringReads     int
	// afterLock, when set, runs once after the first LockForUpdate: a write
	// another writer commits while the service takes its locks.
	afterLock func(s *store)
	events    *[]string
}

type viewRead struct {
	inTx  bool
	locks int
}

func newStore(events *[]string) *store {
	return &store{
		models: map[uint]domainmodel.ModelCatalog{}, offerings: map[uint]domainmodel.ProviderModel{},
		discovered: map[uint]domainmodel.DiscoveredModel{}, nextID: 100, events: events,
		deleted: map[string]bool{}, locks: map[uint]int{},
	}
}

func (s *store) id() uint { s.nextID++; return s.nextID }

func (s *store) snapshot() store {
	cp := *s
	cp.models = map[uint]domainmodel.ModelCatalog{}
	for k, v := range s.models {
		cp.models[k] = v
	}
	cp.offerings = map[uint]domainmodel.ProviderModel{}
	for k, v := range s.offerings {
		cp.offerings[k] = v
	}
	cp.discovered = map[uint]domainmodel.DiscoveredModel{}
	for k, v := range s.discovered {
		cp.discovered[k] = v
	}
	cp.costs = append([]domainmodel.CostVersion{}, s.costs...)
	cp.sells = append([]domainmodel.SellPriceVersion{}, s.sells...)
	return cp
}

type fakeUoW struct{ s *store }

func (u fakeUoW) Do(ctx context.Context, fn func(context.Context, Repos) error) error {
	snap := u.s.snapshot()
	u.s.inTx = true
	err := fn(ctx, reposOf(u.s))
	u.s.inTx = false
	if err != nil {
		*u.s = snap
		u.s.inTx = false
		*u.s.events = append(*u.s.events, "rollback")
		return err
	}
	*u.s.events = append(*u.s.events, "commit")
	return nil
}

func reposOf(s *store) Repos {
	return Repos{Offerings: offeringRepo{s}, Prices: priceRepo{s}, Discovery: discoveryRepo{s}, Catalogs: catalogRepo{s}}
}

func notFoundErr() error {
	return platformerrors.NewError(context.Background(), platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "not found", nil, "test")
}

// ── catalogs ──

type catalogRepo struct{ s *store }

var _ domainmodel.ModelCatalogRepository = catalogRepo{}

func (r catalogRepo) Create(_ context.Context, m *domainmodel.ModelCatalog) error {
	m.ID = r.s.id()
	if m.Lifecycle == "" {
		m.Lifecycle = domainmodel.LifecycleDraft
	}
	r.s.models[m.ID] = *m
	return nil
}

// Update writes non-zero fields only, as the repository's struct update
// does: a cleared string, nil pointer or false flag is dropped.
func (r catalogRepo) Update(_ context.Context, m *domainmodel.ModelCatalog) error {
	cur := r.s.models[m.ID]
	cp := *m
	cp.Lifecycle, cp.Active, cp.PublicID = cur.Lifecycle, cur.Active, cur.PublicID
	if cp.Family == "" {
		cp.Family = cur.Family
	}
	if cp.RequiresFeatureFlag == nil {
		cp.RequiresFeatureFlag = cur.RequiresFeatureFlag
	}
	if !cp.SupportsImages {
		cp.SupportsImages = cur.SupportsImages
	}
	r.s.models[m.ID] = cp
	return nil
}

// SetPublicID writes the public id alone, as the repository does.
func (r catalogRepo) SetPublicID(_ context.Context, id uint, publicID string) error {
	cur, ok := r.s.models[id]
	if !ok {
		return notFoundErr()
	}
	cur.PublicID = publicID
	r.s.models[id] = cur
	return nil
}

// UpdateEditableColumns copies only the named columns, zero values
// included, as the repository's column-scoped write does.
func (r catalogRepo) UpdateEditableColumns(_ context.Context, m *domainmodel.ModelCatalog, cols []string) error {
	cur, ok := r.s.models[m.ID]
	if !ok {
		return notFoundErr()
	}
	for _, c := range cols {
		switch c {
		case domainmodel.ModelCatalogColumnDisplayName:
			cur.ModelDisplayName = m.ModelDisplayName
		case domainmodel.ModelCatalogColumnFamily:
			cur.Family = m.Family
		case domainmodel.ModelCatalogColumnDescription:
			cur.Description = m.Description
		case domainmodel.ModelCatalogColumnContextLength:
			cur.ContextLength = m.ContextLength
		case domainmodel.ModelCatalogColumnExtras:
			cur.Extras = m.Extras
		case domainmodel.ModelCatalogColumnStatus:
			cur.Status = m.Status
		case domainmodel.ModelCatalogColumnRequiresFeatureFlag:
			cur.RequiresFeatureFlag = m.RequiresFeatureFlag
		case domainmodel.ModelCatalogColumnSupportsImages:
			cur.SupportsImages = m.SupportsImages
		case domainmodel.ModelCatalogColumnSupportsEmbeddings:
			cur.SupportsEmbeddings = m.SupportsEmbeddings
		case domainmodel.ModelCatalogColumnSupportsReasoning:
			cur.SupportsReasoning = m.SupportsReasoning
		case domainmodel.ModelCatalogColumnSupportsInstruct:
			cur.SupportsInstruct = m.SupportsInstruct
		case domainmodel.ModelCatalogColumnSupportsAudio:
			cur.SupportsAudio = m.SupportsAudio
		case domainmodel.ModelCatalogColumnSupportsVideo:
			cur.SupportsVideo = m.SupportsVideo
		case domainmodel.ModelCatalogColumnSupportsTools:
			cur.SupportsTools = m.SupportsTools
		case domainmodel.ModelCatalogColumnSupportsBrowser:
			cur.SupportsBrowser = m.SupportsBrowser
		default:
			return fmt.Errorf("fake UpdateEditableColumns: column %q not handled", c)
		}
	}
	r.s.models[m.ID] = cur
	return nil
}
func (r catalogRepo) DeleteByID(context.Context, uint) error { panic("unused") }
func (r catalogRepo) FindByID(_ context.Context, id uint) (*domainmodel.ModelCatalog, error) {
	m, ok := r.s.models[id]
	if !ok {
		return nil, notFoundErr()
	}
	return &m, nil
}
func (r catalogRepo) FindByPublicID(_ context.Context, publicID string) (*domainmodel.ModelCatalog, error) {
	for _, m := range r.s.models {
		if m.PublicID == publicID {
			cp := m
			return &cp, nil
		}
	}
	return nil, notFoundErr()
}
func (r catalogRepo) FindByFilter(context.Context, domainmodel.ModelCatalogFilter, *query.Pagination) ([]*domainmodel.ModelCatalog, error) {
	out := []*domainmodel.ModelCatalog{}
	for _, m := range r.s.models {
		cp := m
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
func (r catalogRepo) Count(context.Context, domainmodel.ModelCatalogFilter) (int64, error) {
	panic("unused")
}
func (r catalogRepo) BatchUpdateActive(context.Context, domainmodel.ModelCatalogFilter, bool) (int64, error) {
	panic("unused")
}
func (r catalogRepo) FindByIDs(_ context.Context, ids []uint) ([]*domainmodel.ModelCatalog, error) {
	out := []*domainmodel.ModelCatalog{}
	for _, id := range ids {
		if m, ok := r.s.models[id]; ok {
			cp := m
			out = append(out, &cp)
		}
	}
	return out, nil
}
func (r catalogRepo) FindByPublicIDs(context.Context, []string) ([]*domainmodel.ModelCatalog, error) {
	panic("unused")
}
func (r catalogRepo) SetLifecycle(_ context.Context, id uint, l domainmodel.Lifecycle) error {
	m, ok := r.s.models[id]
	if !ok {
		return notFoundErr()
	}
	active := l == domainmodel.LifecycleLive
	m.Lifecycle, m.Active = l, &active
	r.s.models[id] = m
	return nil
}

func (r catalogRepo) LockForUpdate(_ context.Context, id uint) error {
	if !r.s.inTx {
		return errors.New("LockForUpdate outside a transaction")
	}
	if _, ok := r.s.models[id]; !ok {
		return notFoundErr()
	}
	r.s.locks[id]++
	if hook := r.s.afterLock; hook != nil {
		r.s.afterLock = nil
		hook(r.s)
	}
	return nil
}

// ── offerings ──

type offeringRepo struct{ s *store }

var _ domainmodel.ProviderModelRepository = offeringRepo{}

func (r offeringRepo) Create(_ context.Context, pm *domainmodel.ProviderModel) error {
	pm.ID = r.s.id()
	cp := *pm
	cp.RoutePosition, cp.PausedAt, cp.PausedReason, cp.MissedSyncs = nil, nil, "", 0
	r.s.offerings[pm.ID] = cp
	return nil
}
func (r offeringRepo) Update(_ context.Context, pm *domainmodel.ProviderModel) error {
	cur := r.s.offerings[pm.ID]
	cp := *pm
	cp.RoutePosition, cp.PausedAt, cp.PausedReason, cp.MissedSyncs = cur.RoutePosition, cur.PausedAt, cur.PausedReason, cur.MissedSyncs
	r.s.offerings[pm.ID] = cp
	return nil
}
func (r offeringRepo) UpdateEditableColumns(_ context.Context, pm *domainmodel.ProviderModel, cols []string) error {
	cur, ok := r.s.offerings[pm.ID]
	if !ok {
		return notFoundErr()
	}
	for _, c := range cols {
		switch c {
		case domainmodel.ProviderModelColumnTokenLimits:
			cur.TokenLimits = pm.TokenLimits
		default:
			return fmt.Errorf("fake UpdateEditableColumns: column %q not handled", c)
		}
	}
	r.s.offerings[pm.ID] = cur
	return nil
}
func (r offeringRepo) SetActive(_ context.Context, id uint, active bool) error {
	pm, ok := r.s.offerings[id]
	if !ok {
		return notFoundErr()
	}
	pm.Active = active
	r.s.offerings[id] = pm
	return nil
}
func (r offeringRepo) DeleteByID(context.Context, uint) error { panic("unused") }
func (r offeringRepo) FindByID(context.Context, uint) (*domainmodel.ProviderModel, error) {
	panic("unused")
}
func (r offeringRepo) FindByPublicID(context.Context, string) (*domainmodel.ProviderModel, error) {
	panic("unused")
}
func (r offeringRepo) FindByFilter(_ context.Context, f domainmodel.ProviderModelFilter, _ *query.Pagination) ([]*domainmodel.ProviderModel, error) {
	out := []*domainmodel.ProviderModel{}
	for _, pm := range r.s.offerings {
		if f.IDs != nil && !containsUint(*f.IDs, pm.ID) {
			continue
		}
		if f.ModelCatalogID != nil && (pm.ModelCatalogID == nil || *pm.ModelCatalogID != *f.ModelCatalogID) {
			continue
		}
		if f.ProviderID != nil && pm.ProviderID != *f.ProviderID {
			continue
		}
		if f.ModelPublicID != nil && pm.ModelPublicID != *f.ModelPublicID {
			continue
		}
		// As the repository: an empty list does not filter.
		if f.ModelPublicIDs != nil && len(*f.ModelPublicIDs) > 0 && !slices.Contains(*f.ModelPublicIDs, pm.ModelPublicID) {
			continue
		}
		cp := pm
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if hook := r.s.afterOfferingRead; hook != nil && f.IDs != nil {
		r.s.offeringReads++
		hook(r.s, r.s.offeringReads)
	}
	return out, nil
}
func (r offeringRepo) Count(context.Context, domainmodel.ProviderModelFilter) (int64, error) {
	panic("unused")
}
func (r offeringRepo) ListModelPublicIDs(context.Context) ([]string, error) { panic("unused") }
func (r offeringRepo) BatchUpdateActive(context.Context, domainmodel.ProviderModelFilter, bool) (int64, error) {
	panic("unused")
}
func (r offeringRepo) BatchUpdateModelDisplayName(context.Context, domainmodel.ProviderModelFilter, string) (int64, error) {
	panic("unused")
}
func (r offeringRepo) SetRoutePositions(_ context.Context, positions map[uint]*int) error {
	for id, pos := range positions {
		pm := r.s.offerings[id]
		pm.RoutePosition = pos
		r.s.offerings[id] = pm
	}
	return nil
}
func (r offeringRepo) Pause(_ context.Context, id uint, reason string, at time.Time) error {
	pm := r.s.offerings[id]
	pm.PausedAt, pm.PausedReason = &at, reason
	r.s.offerings[id] = pm
	return nil
}
func (r offeringRepo) Resume(_ context.Context, id uint) error {
	pm := r.s.offerings[id]
	pm.PausedAt, pm.PausedReason = nil, ""
	r.s.offerings[id] = pm
	return nil
}
func (r offeringRepo) SetMissedSyncs(_ context.Context, counts map[uint]int) error {
	for id, n := range counts {
		pm := r.s.offerings[id]
		pm.MissedSyncs = n
		r.s.offerings[id] = pm
	}
	return nil
}
func (r offeringRepo) SetMissListedAt(context.Context, []uint, time.Time) error {
	panic("unused")
}
func (r offeringRepo) SetUpstreamModelID(_ context.Context, id uint, upstream string) error {
	pm, ok := r.s.offerings[id]
	if !ok {
		return notFoundErr()
	}
	pm.ProviderOriginalModelID = upstream
	r.s.offerings[id] = pm
	return nil
}
func (r offeringRepo) SetModelKey(_ context.Context, ids []uint, key string) error {
	for _, id := range ids {
		if _, ok := r.s.offerings[id]; !ok {
			return notFoundErr()
		}
	}
	for _, id := range ids {
		pm := r.s.offerings[id]
		pm.ModelPublicID = key
		r.s.offerings[id] = pm
	}
	return nil
}
func (r offeringRepo) SetPricingMirror(_ context.Context, id uint, p domainmodel.Pricing) error {
	if r.s.failMirror {
		return errors.New("mirror write failed")
	}
	pm := r.s.offerings[id]
	pm.Pricing, pm.PricingSource = p, domainmodel.PricingSourceManual
	r.s.offerings[id] = pm
	return nil
}
func (r offeringRepo) LockByModelKey(_ context.Context, key string) error {
	if !r.s.inTx {
		return errors.New("LockByModelKey outside a transaction")
	}
	r.s.keyLocks = append(r.s.keyLocks, key)
	return nil
}

func (r offeringRepo) HasDeletedOffering(_ context.Context, providerID uint, key string) (bool, error) {
	return r.s.deleted[fmt.Sprintf("%d/%s", providerID, key)], nil
}

// ── prices ──

type priceRepo struct{ s *store }

var _ domainmodel.OfferingPriceRepository = priceRepo{}

func (r priceRepo) AppendCost(_ context.Context, v domainmodel.CostVersion) (domainmodel.CostVersion, error) {
	now := time.Now()
	for i := range r.s.costs {
		c := &r.s.costs[i]
		if c.ProviderModelID == v.ProviderModelID && c.Source == v.Source && c.SupersededAt == nil {
			c.SupersededAt = &now
		}
	}
	v.ID, v.EffectiveFrom = r.s.id(), now
	r.s.costs = append(r.s.costs, v)
	return v, nil
}
func (r priceRepo) CloseCost(_ context.Context, id uint, source domainmodel.CostSource, _ *uint, _ string) error {
	now := time.Now()
	for i := range r.s.costs {
		c := &r.s.costs[i]
		if c.ProviderModelID == id && c.Source == source && c.SupersededAt == nil {
			c.SupersededAt = &now
			return nil
		}
	}
	return domainmodel.ErrNoOpenVersion
}
func (r priceRepo) OpenCosts(_ context.Context, ids []uint) (map[uint][]domainmodel.CostVersion, error) {
	out := map[uint][]domainmodel.CostVersion{}
	for _, c := range r.s.costs {
		if c.SupersededAt == nil && containsUint(ids, c.ProviderModelID) {
			out[c.ProviderModelID] = append(out[c.ProviderModelID], c)
		}
	}
	return out, nil
}
func (r priceRepo) CostHistory(_ context.Context, id uint) ([]domainmodel.CostVersion, error) {
	out := []domainmodel.CostVersion{}
	for _, c := range r.s.costs {
		if c.ProviderModelID == id {
			out = append([]domainmodel.CostVersion{c}, out...)
		}
	}
	return out, nil
}
func sameKey(a, b *uint) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }
func (r priceRepo) AppendSell(_ context.Context, v domainmodel.SellPriceVersion) (domainmodel.SellPriceVersion, error) {
	now := time.Now()
	for i := range r.s.sells {
		c := &r.s.sells[i]
		if c.ModelCatalogID == v.ModelCatalogID && sameKey(c.ProviderModelID, v.ProviderModelID) && c.SupersededAt == nil {
			c.SupersededAt = &now
		}
	}
	v.ID, v.EffectiveFrom = r.s.id(), now
	r.s.sells = append(r.s.sells, v)
	return v, nil
}
func (r priceRepo) CloseSell(_ context.Context, modelID uint, offeringID *uint, _ *uint, _ string) error {
	now := time.Now()
	for i := range r.s.sells {
		c := &r.s.sells[i]
		if c.ModelCatalogID == modelID && sameKey(c.ProviderModelID, offeringID) && c.SupersededAt == nil {
			c.SupersededAt = &now
			return nil
		}
	}
	return domainmodel.ErrNoOpenVersion
}
func (r priceRepo) OpenSells(_ context.Context, ids []uint) (map[uint][]domainmodel.SellPriceVersion, error) {
	out := map[uint][]domainmodel.SellPriceVersion{}
	for _, v := range r.s.sells {
		if v.SupersededAt == nil && containsUint(ids, v.ModelCatalogID) {
			out[v.ModelCatalogID] = append(out[v.ModelCatalogID], v)
		}
	}
	return out, nil
}
func (r priceRepo) SellHistory(_ context.Context, id uint) ([]domainmodel.SellPriceVersion, error) {
	out := []domainmodel.SellPriceVersion{}
	for _, v := range r.s.sells {
		if v.ModelCatalogID == id {
			out = append([]domainmodel.SellPriceVersion{v}, out...)
		}
	}
	return out, nil
}

// ── discovery ──

type discoveryRepo struct{ s *store }

var _ domainmodel.DiscoveryRepository = discoveryRepo{}

func (r discoveryRepo) Upsert(context.Context, []domainmodel.DiscoveredModel) error { panic("unused") }
func (r discoveryRepo) ListByProvider(context.Context, uint) ([]domainmodel.DiscoveredModel, error) {
	panic("unused")
}
func (r discoveryRepo) ListSightings(context.Context, uint, domainmodel.SightingQuery) ([]domainmodel.DiscoveredModel, error) {
	panic("unused")
}
func (r discoveryRepo) FindByID(_ context.Context, id uint) (*domainmodel.DiscoveredModel, error) {
	d, ok := r.s.discovered[id]
	if !ok {
		return nil, notFoundErr()
	}
	return &d, nil
}

// ListView implements the "price changed" view the way the SQL does; the
// other views are empty.
func (r discoveryRepo) ListView(_ context.Context, view domainmodel.InboxView, providerID *uint) ([]domainmodel.InboxRow, error) {
	held := 0
	for _, n := range r.s.locks {
		held += n
	}
	r.s.viewReads = append(r.s.viewReads, viewRead{inTx: r.s.inTx, locks: held})
	if !r.s.inTx && r.s.afterViewRead != nil {
		hook := r.s.afterViewRead
		r.s.afterViewRead = nil
		defer hook(r.s)
	}
	if view != domainmodel.InboxViewPriceChanged {
		return nil, nil
	}
	rank := map[domainmodel.CostSource]int{domainmodel.CostSourceManual: 0, domainmodel.CostSourceLegacy: 1}
	ids := make([]uint, 0, len(r.s.discovered))
	for id := range r.s.discovered {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var out []domainmodel.InboxRow
	for _, id := range ids {
		d := r.s.discovered[id]
		if (providerID != nil && d.ProviderID != *providerID) || d.ProviderModelID == nil {
			continue
		}
		if _, ok := r.s.offerings[*d.ProviderModelID]; !ok {
			continue
		}
		row := domainmodel.InboxRow{DiscoveredModel: d}
		var ack, prev *domainmodel.CostVersion
		for i := range r.s.costs {
			c := r.s.costs[i]
			if c.ProviderModelID != *d.ProviderModelID {
				continue
			}
			if c.SupersededAt == nil {
				if row.EffectiveCost == nil || rankOf(rank, c.Source) < rankOf(rank, row.EffectiveCost.Source) {
					row.EffectiveCost = &c
				}
			}
			if sameKey(&c.ID, d.AcknowledgedCostVersionID) {
				ack = &c
			}
			if c.Source == domainmodel.CostSourceSynced && (row.NewestSyncedCost == nil || c.ID > row.NewestSyncedCost.ID) {
				if row.NewestSyncedCost != nil {
					prev = row.NewestSyncedCost
				}
				row.NewestSyncedCost = &c
			} else if c.Source == domainmodel.CostSourceSynced && (prev == nil || c.ID > prev.ID) {
				prev = &c
			}
		}
		syn, eff := row.NewestSyncedCost, row.EffectiveCost
		if syn == nil || sameKey(&syn.ID, d.AcknowledgedCostVersionID) {
			continue
		}
		var baseline *domainmodel.CostVersion
		switch {
		case eff != nil && eff.Source != domainmodel.CostSourceSynced:
			baseline = eff
		case ack != nil:
			baseline = ack
		default:
			baseline = prev
		}
		if baseline == nil || domainmodel.PricingHash(syn.Price.Lines) == domainmodel.PricingHash(baseline.Price.Lines) {
			continue
		}
		out = append(out, row)
	}
	return out, nil
}

func rankOf(rank map[domainmodel.CostSource]int, src domainmodel.CostSource) int {
	if n, ok := rank[src]; ok {
		return n
	}
	return 2
}
func (r discoveryRepo) SetMapped(_ context.Context, id, pmID uint) (bool, error) {
	d := r.s.discovered[id]
	if d.ProviderModelID != nil {
		return false, nil
	}
	d.ProviderModelID = &pmID
	r.s.discovered[id] = d
	return true, nil
}
func (r discoveryRepo) MapIfOpen(_ context.Context, id, pmID uint) (bool, error) {
	d := r.s.discovered[id]
	if d.ProviderModelID != nil || d.IgnoredAt != nil {
		return false, nil
	}
	d.ProviderModelID = &pmID
	r.s.discovered[id] = d
	return true, nil
}
func (r discoveryRepo) UnmapOffering(_ context.Context, pmID uint) error {
	for id, d := range r.s.discovered {
		if d.ProviderModelID != nil && *d.ProviderModelID == pmID {
			d.ProviderModelID = nil
			r.s.discovered[id] = d
		}
	}
	return nil
}
func (r discoveryRepo) SetIgnored(_ context.Context, id uint) (bool, error) {
	d, ok := r.s.discovered[id]
	if !ok {
		return false, platformerrors.NewError(context.Background(), platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "discovered model not found", nil, "test")
	}
	if d.IgnoredAt != nil {
		return false, nil
	}
	now := time.Now()
	d.IgnoredAt = &now
	r.s.discovered[id] = d
	return true, nil
}
func (r discoveryRepo) SetAcknowledgedCost(_ context.Context, id, v uint) error {
	d := r.s.discovered[id]
	d.AcknowledgedCostVersionID = &v
	r.s.discovered[id] = d
	return nil
}

func containsUint(xs []uint, x uint) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// ── the other ports ──

type fakeProviders map[uint]*domainmodel.Provider

func (p fakeProviders) GetByIDs(_ context.Context, ids []uint) (map[uint]*domainmodel.Provider, error) {
	out := map[uint]*domainmodel.Provider{}
	for _, id := range ids {
		if v, ok := p[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

func (p fakeProviders) ActiveForShare(_ context.Context, ids []uint) (map[uint]bool, error) {
	active := map[uint]bool{}
	for _, id := range ids {
		if v, ok := p[id]; ok && v != nil {
			active[id] = v.Active
		}
	}
	return active, nil
}

type fakeAliases map[string]string

func (a fakeAliases) Resolve(_ context.Context, requested string) (string, bool, error) {
	v, ok := a[requested]
	return v, ok, nil
}

type fakeAudit struct{ events *[]string }

func (a fakeAudit) Log(_ context.Context, e Entry) { *a.events = append(*a.events, "audit:"+e.Action) }
