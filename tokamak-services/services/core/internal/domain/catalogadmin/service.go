package catalogadmin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"tokamak/contract/utils/idgen"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/billingceiling"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
)

// Audit vocabulary.
const (
	ResourceModel      = "model"
	ResourceOffering   = "model_offering"
	ResourceDiscovered = "discovered_model"

	ActionModelCreate       = "model.create"
	ActionModelUpdate       = "model.update"
	ActionModelLifecycle    = "model.lifecycle"
	ActionOfferingMap       = "model.offering.map"
	ActionOfferingRemap     = "model.offering.remap"
	ActionOfferingUpdate    = "model.offering.update"
	ActionOfferingReorder   = "model.offering.reorder"
	ActionSellPriceAppend   = "model.sell_price.append"
	ActionSellOverrideClose = "model.sell_price.close_override"
	ActionOfferingPriceSet  = "model.offering.price.set"
	ActionCostAppend        = "model.offering.cost.append"
	ActionCostRevert        = "model.offering.cost.revert_to_synced"
	ActionDiscoveredIgnore  = "model.discovered.ignore"
	ActionCostDecision      = "model.discovered.cost_decision"
)

// maxPublicIDLength is model_catalogs.public_id's column width.
const maxPublicIDLength = 64

// Deps are the service's collaborators.
type Deps struct {
	// Repos serve reads outside a transaction.
	Repos      Repos
	UnitOfWork UnitOfWork
	Audit      AuditSink
	Invalidate Invalidate
	Providers  ProviderReader
	Aliases    AliasResolver
	Previewer  *offeringprice.Previewer
	// CostEditsAllowed reports PRICE_SOURCE=offerings. Until then a separate
	// cost edit is refused, and every sell-price write also appends a legacy
	// cost equal to the new sell price, so cost to serve stays equal to the
	// price charged, as the legacy readers see it. Nil means not yet.
	CostEditsAllowed func() bool
	// Now and NewPublicID default to time.Now and idgen.
	Now         func() time.Time
	NewPublicID func() (string, error)
}

// Service administers models, offerings, prices and the discovery inbox.
type Service struct {
	repos            Repos
	uow              UnitOfWork
	audit            AuditSink
	invalidate       Invalidate
	providers        ProviderReader
	aliases          AliasResolver
	previewer        *offeringprice.Previewer
	costEditsAllowed func() bool
	now              func() time.Time
	newPublicID      func() (string, error)
}

// NewService builds the service.
func NewService(d Deps) *Service {
	s := &Service{
		repos: d.Repos, uow: d.UnitOfWork, audit: d.Audit, invalidate: d.Invalidate,
		providers: d.Providers, aliases: d.Aliases, previewer: d.Previewer,
		costEditsAllowed: d.CostEditsAllowed, now: d.Now, newPublicID: d.NewPublicID,
	}
	if s.costEditsAllowed == nil {
		s.costEditsAllowed = func() bool { return false }
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.newPublicID == nil {
		s.newPublicID = func() (string, error) { return idgen.GenerateSecureID("pmdl", 16) }
	}
	return s
}

// ── inputs ──────────────────────────────────────────────────────────────────

// ModelAttributes are a model's editable attributes. A nil field is left
// unchanged (or, on create, at its default).
type ModelAttributes struct {
	PublicID            *string
	DisplayName         *string
	Family              *string
	Description         *string
	ContextLength       *int
	MaxCompletionTokens *int
	SupportsImages      *bool
	SupportsEmbeddings  *bool
	SupportsReasoning   *bool
	SupportsInstruct    *bool
	SupportsAudio       *bool
	SupportsVideo       *bool
	SupportsTools       *bool
	SupportsBrowser     *bool
	RequiresFeatureFlag *string
}

// CreateModelInput creates a draft model.
type CreateModelInput struct {
	ModelAttributes
	// DiscoveredModelID prefills the attributes from a discovered row; the
	// fields set above override what it prefills.
	DiscoveredModelID *uint
	// DefaultPrice, when set, is the model's first default sell price.
	DefaultPrice *domainmodel.Pricing
	Reason       string
}

// OfferingChange changes an offering. A nil field is left unchanged.
type OfferingChange struct {
	Active      *bool
	Paused      *bool
	TokenLimits *domainmodel.TokenLimits
	// ExpectedUpstreamModelID, when set, makes the change conditional on the
	// upstream id the offering forwards to (requireUpstream).
	ExpectedUpstreamModelID *string
}

// MaxCompletionTokensExtra is the Extras key that holds a model's own
// completion-token limit; model_catalogs has no column for it.
const MaxCompletionTokensExtra = "max_completion_tokens"

// ── shared helpers ──────────────────────────────────────────────────────────

func actorUserID(actorID string) *uint {
	v, err := strconv.ParseUint(strings.TrimSpace(actorID), 10, 64)
	if err != nil || v == 0 {
		return nil
	}
	u := uint(v)
	return &u
}

func requireReason(ctx context.Context, reason string) error {
	if strings.TrimSpace(reason) == "" {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "a reason is required", nil, "ca9ef9df-eb2a-409a-9f1a-8ad64e6ba347")
	}
	return nil
}

// ValidatePrice refuses a price the rater could not use: no lines, a currency
// other than USD, a unit this build cannot price, or a negative amount.
func ValidatePrice(ctx context.Context, p domainmodel.Pricing) error {
	if len(p.Lines) == 0 {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "a price needs at least one line", nil, "5137580f-0d14-48a7-9920-8af05600863b")
	}
	for _, l := range p.Lines {
		if l.Currency != "" && !strings.EqualFold(l.Currency, "USD") {
			return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "prices are in USD only", nil, "bb3f305f-3bf1-4c77-8f08-5bdd4b59db60")
		}
	}
	if _, err := billingceiling.RateLines(p.Lines, billingceiling.Observed{}); err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "a price line has a unit that cannot be priced or a negative amount", err, "0c38da26-e161-4288-8fd4-cab76fa9cbf9")
	}
	return nil
}

func normalizedPrice(p domainmodel.Pricing) domainmodel.Pricing {
	out := domainmodel.Pricing{Lines: make([]domainmodel.PriceLine, len(p.Lines))}
	for i, l := range p.Lines {
		l.Currency = "USD"
		out.Lines[i] = l
	}
	return out
}

func notFound(ctx context.Context, what, uuid string) error {
	return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound, what+" not found", nil, uuid)
}

func conflict(ctx context.Context, msg, uuid string) error {
	return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeConflict, msg, nil, uuid)
}

// committed runs the after-commit steps: the resolution cache, the pricing
// caches, then the audit entry.
func (s *Service) committed(ctx context.Context, actorID, action, resource string, resourceID uint, payload map[string]any) {
	domainmodel.NoteCatalogWrite()
	if s.invalidate != nil {
		s.invalidate()
	}
	if s.audit != nil {
		s.audit.Log(ctx, Entry{ActorID: actorID, Action: action, Resource: resource,
			ResourceID: strconv.FormatUint(uint64(resourceID), 10), Payload: payload})
	}
}

func loadModel(ctx context.Context, r Repos, id uint) (*domainmodel.ModelCatalog, error) {
	m, err := r.Catalogs.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, notFound(ctx, "model", "e26752b9-88e3-4f32-bab1-f8a988628e52")
	}
	return m, nil
}

func loadOffering(ctx context.Context, r Repos, id uint) (*domainmodel.ProviderModel, error) {
	ids := []uint{id}
	rows, err := r.Offerings.FindByFilter(ctx, domainmodel.ProviderModelFilter{IDs: &ids}, nil)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read offering")
	}
	if len(rows) == 0 || rows[0] == nil {
		return nil, notFound(ctx, "offering", "9c6c1326-315b-4f10-97a5-c1ee81c5719b")
	}
	return rows[0], nil
}

func loadDiscovered(ctx context.Context, r Repos, id uint) (*domainmodel.DiscoveredModel, error) {
	d, err := r.Discovery.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, notFound(ctx, "discovered model", "f68b6ef0-db68-426b-95d2-7b8de48d5b99")
	}
	return d, nil
}

// offeringsOf returns the model's offerings in route order.
func offeringsOf(ctx context.Context, r Repos, modelID uint) ([]*domainmodel.ProviderModel, error) {
	rows, err := r.Offerings.FindByFilter(ctx, domainmodel.ProviderModelFilter{ModelCatalogID: &modelID}, nil)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read the model's offerings")
	}
	SortByRoute(rows)
	return rows, nil
}

// SortByRoute orders offerings by route position, lowest first, with no
// position after every number, and ties broken by id.
func SortByRoute(rows []*domainmodel.ProviderModel) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch {
		case a.RoutePosition != nil && b.RoutePosition != nil && *a.RoutePosition != *b.RoutePosition:
			return *a.RoutePosition < *b.RoutePosition
		case a.RoutePosition != nil && b.RoutePosition == nil:
			return true
		case a.RoutePosition == nil && b.RoutePosition != nil:
			return false
		}
		return a.ID < b.ID
	})
}

func (s *Service) providerActive(ctx context.Context, offerings []*domainmodel.ProviderModel) (map[uint]*domainmodel.Provider, map[uint]bool, error) {
	ids := []uint{}
	seen := map[uint]bool{}
	for _, pm := range offerings {
		if !seen[pm.ProviderID] {
			seen[pm.ProviderID] = true
			ids = append(ids, pm.ProviderID)
		}
	}
	providers := map[uint]*domainmodel.Provider{}
	if len(ids) > 0 && s.providers != nil {
		var err error
		if providers, err = s.providers.GetByIDs(ctx, ids); err != nil {
			return nil, nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read providers")
		}
	}
	active := map[uint]bool{}
	for id, p := range providers {
		active[id] = p != nil && p.Active
	}
	return providers, active, nil
}

func modelServed(m *domainmodel.ModelCatalog) bool {
	return m.Lifecycle == domainmodel.LifecycleLive || (m.Active != nil && *m.Active)
}

// publicIDTaken refuses a public id that is another model's, an alias, or
// already the model key of an offering of another model (routeTaken).
func (s *Service) publicIDTaken(ctx context.Context, r Repos, publicID string, self uint) error {
	existing, err := r.Catalogs.FindByPublicID(ctx, publicID)
	switch {
	case err == nil && existing != nil && existing.ID != self:
		return conflict(ctx, fmt.Sprintf("the public id %q is already a model", publicID), "7aa8e952-8d2c-4f75-b90f-1708229c4a13")
	case err != nil && !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound):
		return err
	}
	if s.aliases != nil {
		_, isAlias, err := s.aliases.Resolve(ctx, publicID)
		if err != nil {
			return err
		}
		if isAlias {
			return conflict(ctx, fmt.Sprintf("the public id %q is already an alias of a model", publicID), "a9e70c5c-096b-4fd9-a87b-586db2c03748")
		}
	}
	return refuseTakenRoute(ctx, r, publicID, self)
}

// routeTaken reports whether key is already the model key
// (provider_models.model_public_id) of an offering that belongs to another
// model than self, or to none. Legacy sync can key an offering by its
// upstream id while linking it to a model with another public id; inference
// resolves an exact key across every offering carrying it, so a model
// published under that key would share its traffic with an unrelated
// offering.
func routeTaken(ctx context.Context, r Repos, key string, self uint) (bool, error) {
	rows, err := r.Offerings.FindByFilter(ctx, domainmodel.ProviderModelFilter{ModelPublicID: &key}, nil)
	if err != nil {
		return false, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to check the offerings serving the public id")
	}
	for _, pm := range rows {
		if pm.ModelCatalogID == nil || *pm.ModelCatalogID != self {
			return true, nil
		}
	}
	return false, nil
}

func refuseTakenRoute(ctx context.Context, r Repos, publicID string, self uint) error {
	taken, err := routeTaken(ctx, r, publicID, self)
	if err != nil {
		return err
	}
	if taken {
		return conflict(ctx, fmt.Sprintf("the public id %q already routes to an offering of another model", publicID), "3f6b9d27-81c4-4e5a-b0d3-c92a7e14f685")
	}
	return nil
}

func validatePublicID(ctx context.Context, id string) error {
	if id == "" || len(id) > maxPublicIDLength || strings.ContainsAny(id, " \t\r\n") {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			fmt.Sprintf("a public id is 1 to %d characters with no whitespace", maxPublicIDLength), nil, "7ad669b0-5c9b-4149-a9cb-b844027141c2")
	}
	return nil
}

func applyAttributes(m *domainmodel.ModelCatalog, a ModelAttributes) {
	if a.DisplayName != nil {
		if name := strings.TrimSpace(*a.DisplayName); name != "" {
			m.ModelDisplayName = name
		}
	}
	if a.Family != nil {
		m.Family = strings.TrimSpace(*a.Family)
	}
	if a.Description != nil {
		m.Description = a.Description
	}
	if a.ContextLength != nil {
		m.ContextLength = a.ContextLength
	}
	if a.MaxCompletionTokens != nil {
		extras := map[string]any{}
		for k, v := range m.Extras {
			extras[k] = v
		}
		extras[MaxCompletionTokensExtra] = *a.MaxCompletionTokens
		m.Extras = extras
	}
	for _, f := range []struct {
		in  *bool
		out *bool
	}{
		{a.SupportsImages, &m.SupportsImages}, {a.SupportsEmbeddings, &m.SupportsEmbeddings},
		{a.SupportsReasoning, &m.SupportsReasoning}, {a.SupportsInstruct, &m.SupportsInstruct},
		{a.SupportsAudio, &m.SupportsAudio}, {a.SupportsVideo, &m.SupportsVideo},
		{a.SupportsTools, &m.SupportsTools}, {a.SupportsBrowser, &m.SupportsBrowser},
	} {
		if f.in != nil {
			*f.out = *f.in
		}
	}
	if a.RequiresFeatureFlag != nil {
		if flag := strings.TrimSpace(*a.RequiresFeatureFlag); flag == "" {
			m.RequiresFeatureFlag = nil
		} else {
			m.RequiresFeatureFlag = &flag
		}
	}
}

// attributeColumns names the model_catalogs columns a carries a value for,
// so an update writes exactly those, a clear (an empty family or feature
// flag, a false capability) included. A blank display name is ignored, as
// applyAttributes ignores it.
func attributeColumns(a ModelAttributes) []string {
	cols := []string{}
	add := func(set bool, col string) {
		if set {
			cols = append(cols, col)
		}
	}
	add(a.DisplayName != nil && strings.TrimSpace(*a.DisplayName) != "", domainmodel.ModelCatalogColumnDisplayName)
	add(a.Family != nil, domainmodel.ModelCatalogColumnFamily)
	add(a.Description != nil, domainmodel.ModelCatalogColumnDescription)
	add(a.ContextLength != nil, domainmodel.ModelCatalogColumnContextLength)
	add(a.MaxCompletionTokens != nil, domainmodel.ModelCatalogColumnExtras)
	add(a.SupportsImages != nil, domainmodel.ModelCatalogColumnSupportsImages)
	add(a.SupportsEmbeddings != nil, domainmodel.ModelCatalogColumnSupportsEmbeddings)
	add(a.SupportsReasoning != nil, domainmodel.ModelCatalogColumnSupportsReasoning)
	add(a.SupportsInstruct != nil, domainmodel.ModelCatalogColumnSupportsInstruct)
	add(a.SupportsAudio != nil, domainmodel.ModelCatalogColumnSupportsAudio)
	add(a.SupportsVideo != nil, domainmodel.ModelCatalogColumnSupportsVideo)
	add(a.SupportsTools != nil, domainmodel.ModelCatalogColumnSupportsTools)
	add(a.SupportsBrowser != nil, domainmodel.ModelCatalogColumnSupportsBrowser)
	add(a.RequiresFeatureFlag != nil, domainmodel.ModelCatalogColumnRequiresFeatureFlag)
	return cols
}

func validateAttributes(ctx context.Context, a ModelAttributes) error {
	for _, n := range []*int{a.ContextLength, a.MaxCompletionTokens} {
		if n != nil && *n < 0 {
			return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "token limits cannot be negative", nil, "91838963-5848-4679-8c7d-a0b4d3c1f836")
		}
	}
	return nil
}

// lockModel takes the model's row lock, with the row locks of the other
// models serving a model key of its offerings (lockKeyModels), and reads the
// model inside the transaction. Every write to a model, its offerings or
// their prices takes these locks first, so two writes to one model never
// interleave, whatever model key their offerings carry, and neither do two
// writes to models whose offerings share a key, which change one inference
// candidate set.
func lockModel(ctx context.Context, r Repos, id uint) (*domainmodel.ModelCatalog, error) {
	if err := lockKeyModels(ctx, r, id); err != nil {
		return nil, err
	}
	return loadModel(ctx, r, id)
}

// lockKeyModels locks (SELECT ... FOR UPDATE) the row of model id and of
// every other model with an offering serving a model key of id's offerings,
// in ascending model id order, until the transaction ends.
//
// Legacy sync can attach one normalized upstream key to several models, and
// inference resolves a request on a key across all of them
// (FindActiveByModelKey), so the routed guard reads every model's offerings
// of the key (readRouting) and a write to any of those models can change what
// it reads. Lock order (domainmodel.LockKeyModels, shared with inbox sync):
// every catalog admin write and every inbox sync model group takes all its
// model locks in ascending id order before any other lock, so two of them
// sharing a key wait for each other instead of deadlocking; the model-key
// offering lock (LockByModelKey), the provider rows (FOR SHARE) and offering
// rows come after. What a lock blocks: another admin write to that model, a
// sync group of that model or of a model sharing a key with it, until
// commit.
//
// The models serving the keys are read before the locks are taken, so they
// are read again under the locks (READ COMMITTED); a model that started
// serving one of the keys meanwhile is refused as a conflict to retry rather
// than locked out of order. A model deleted meanwhile is skipped; id itself
// must exist.
func lockKeyModels(ctx context.Context, r Repos, id uint) error {
	return keyModelsConflict(ctx, domainmodel.LockKeyModels(ctx, r.Catalogs, id, func(ctx context.Context) ([]uint, error) {
		return keyModels(ctx, r, id)
	}))
}

// lockModelsOfKey is lockKeyModels for an offering with no model: the locks
// of every model serving key, ascending, taken before the model-key lock.
func lockModelsOfKey(ctx context.Context, r Repos, key string) error {
	return keyModelsConflict(ctx, domainmodel.LockKeyModels(ctx, r.Catalogs, 0, func(ctx context.Context) ([]uint, error) {
		return domainmodel.ModelsServingKeys(ctx, r.Offerings, []string{key})
	}))
}

// keyModelsConflict maps domainmodel.ErrKeyModelsChanged to a conflict to
// retry.
func keyModelsConflict(ctx context.Context, err error) error {
	if errors.Is(err, domainmodel.ErrKeyModelsChanged) {
		return conflict(ctx, "another model started serving a routing name of this model while it was being changed; retry", "4e7b2c19-a8d3-4f60-9b15-c2e8d7a03f64")
	}
	return err
}

// keyModels is the ids, ascending, of the models that have an offering
// serving a model key of id's offerings (LockKeyModels adds id itself).
func keyModels(ctx context.Context, r Repos, id uint) ([]uint, error) {
	offerings, err := offeringsOf(ctx, r, id)
	if err != nil {
		return nil, err
	}
	return domainmodel.ModelsServingKeys(ctx, r.Offerings, keysOf(offerings))
}

// keysOf is the model keys of offerings, sorted, once each.
func keysOf(offerings []*domainmodel.ProviderModel) []string {
	keys := []string{}
	for _, pm := range offerings {
		keys = append(keys, pm.ModelPublicID)
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// lockOffering takes the lock that serializes writes to the offering and then
// reads the offering, so what the caller checks is what it writes. An offering
// with a model takes the model's row lock. One with no model takes the locks
// of every model serving its key, ascending (lockModelsOfKey), then the
// model-key lock inbox sync takes before it appends synced costs to such an
// offering, so the two never interleave, and a pause of it serializes with
// a write to another model's offering of the key, whose routing it changes.
// Either way, an offering that changed model between the first read and the
// lock is refused as a conflict.
func lockOffering(ctx context.Context, r Repos, id uint) (*domainmodel.ProviderModel, error) {
	pm, err := loadOffering(ctx, r, id)
	if err != nil {
		return nil, err
	}
	if pm.ModelCatalogID == nil {
		if err := lockModelsOfKey(ctx, r, pm.ModelPublicID); err != nil {
			return nil, err
		}
		if err := r.Offerings.LockByModelKey(ctx, pm.ModelPublicID); err != nil {
			return nil, err
		}
		if pm, err = loadOffering(ctx, r, id); err != nil {
			return nil, err
		}
		if pm.ModelCatalogID != nil {
			return nil, conflict(ctx, "the offering gained a model while it was being changed; retry", "b4e1c7a2-5d93-4f08-a6c1-2e7f9d03b158")
		}
		return pm, nil
	}
	modelID := *pm.ModelCatalogID
	if err := lockKeyModels(ctx, r, modelID); err != nil {
		return nil, err
	}
	if pm, err = loadOffering(ctx, r, id); err != nil {
		return nil, err
	}
	if pm.ModelCatalogID == nil || *pm.ModelCatalogID != modelID {
		return nil, conflict(ctx, "the offering moved to another model while it was being changed; retry", "810b817b-978e-4674-96cb-28d55653a27a")
	}
	return pm, nil
}

// mirrorScope names the offerings a sell edit affects, the only ones mirror
// writes. Mirroring an offering the edit did not touch would turn a sell
// price nobody chose for it into its billing price.
type mirrorScope struct {
	// targets are the offerings the edit names: an override written or
	// closed, an offering mapped or activated. Each is mirrored to its
	// resolved sell price even when it has no legacy price yet, since the
	// administrator priced that offering.
	targets []uint
	// inheritors, for a model default edit, adds every offering that
	// resolves to the default (it has no override) and already has a legacy
	// price. One with no legacy price is left unpriced: before backfill it
	// was unbillable, and a default edit aimed at the model does not make
	// it billable; an override or activation of it does.
	inheritors bool
	// projection is PRICE_SOURCE=offerings: provider_models.pricing is then
	// only the rollback projection of the sell price, and EVERY inheritor
	// gets the current default, legacy price or not, so a rollback to
	// legacy charges what offerings charged.
	projection bool
}

// sellEditScope is the mirror scope of a sell price write: the override's
// offering, or, for the model default (offeringID nil), the inheritors;
// projection is PRICE_SOURCE=offerings. PreviewPrice re-rates exactly the
// offerings this scope includes, so the preview's affected set is the set
// the write reprices.
func sellEditScope(offeringID *uint, projection bool) mirrorScope {
	if offeringID != nil {
		return mirrorScope{targets: []uint{*offeringID}, projection: projection}
	}
	return mirrorScope{inheritors: true, projection: projection}
}

func (sc mirrorScope) includes(pm *domainmodel.ProviderModel, res offeringprice.Resolved) bool {
	for _, id := range sc.targets {
		if pm.ID == id {
			return true
		}
	}
	return sc.inheritors && !res.SellOverride && (sc.projection || pm.LegacyBillable())
}

// mirror keeps the offerings in scope in step with their resolved sell
// price, inside the caller's transaction: provider_models.pricing is written
// (and marked manual) wherever it differs. An offering that resolves to no
// sell price is left exactly as it is, price and price source: its legacy
// price is all that prices it until it gets a version. Before cutover a
// write also appends a legacy cost equal to the sell price wherever the open
// legacy cost differs, so cost to serve stays equal to the price charged.
// Offerings outside scope are never written.
//
// guard lists the offerings the caller just changed. Leaving one of them
// active but unpriced on a live model is refused, as go-live refuses it.
//
// It returns the model keys of the offerings whose legacy price it changed:
// exactly the keys a sell price write or override close affects
// (keepRoutedBillable).
func (s *Service) mirror(ctx context.Context, r Repos, m *domainmodel.ModelCatalog, createdBy *uint, reason string, scope mirrorScope, guard ...uint) ([]string, error) {
	all, err := offeringsOf(ctx, r, m.ID)
	if err != nil || len(all) == 0 {
		return nil, err
	}
	resolved, err := offeringprice.Load(ctx, r.Prices, all)
	if err != nil {
		return nil, err
	}
	for _, pm := range all {
		for _, id := range guard {
			if pm.ID == id && pm.Active && modelServed(m) && !resolved[pm.ID].SellPriced {
				return nil, conflict(ctx, "this would leave an active offering of a live model with no sell price; set a model default or an override first", "0fe0ac55-7e38-40de-90b1-f223cd4fc82c")
			}
		}
	}
	offerings := make([]*domainmodel.ProviderModel, 0, len(all))
	for _, pm := range all {
		if scope.includes(pm, resolved[pm.ID]) {
			offerings = append(offerings, pm)
		}
	}
	if len(offerings) == 0 {
		return nil, nil
	}
	ids := make([]uint, 0, len(offerings))
	for _, pm := range offerings {
		ids = append(ids, pm.ID)
	}
	openCosts, err := s.legacyOpenCosts(ctx, r, ids)
	if err != nil {
		return nil, err
	}
	var repriced []string
	for _, pm := range offerings {
		res := resolved[pm.ID]
		if !res.SellPriced {
			continue
		}
		changed, err := s.mirrorOffering(ctx, r, pm, res.Sell, openCosts[pm.ID], createdBy, reason)
		if err != nil {
			return nil, err
		}
		if changed {
			repriced = append(repriced, pm.ModelPublicID)
		}
	}
	return repriced, nil
}

// legacyOpenCosts reads the open costs of the offerings ids before cutover,
// when mirrorOffering also writes a legacy cost; nil after it.
func (s *Service) legacyOpenCosts(ctx context.Context, r Repos, ids []uint) (map[uint][]domainmodel.CostVersion, error) {
	if s.costEditsAllowed() || len(ids) == 0 {
		return nil, nil
	}
	return r.Prices.OpenCosts(ctx, ids)
}

// mirrorOffering is the one write of a price to an offering's legacy price,
// which charging reads in this build: sell becomes pm's pricing, marked
// manual so native sync leaves it. Before cutover it also appends a legacy
// cost equal to sell wherever the open legacy cost (among openCosts, pm's
// open costs) differs, so cost to serve stays equal to the price charged. It
// reports whether pm's price changed: such a write can move what routing
// selects for pm's key and that key's model-wide rate (keepRoutedBillable).
func (s *Service) mirrorOffering(ctx context.Context, r Repos, pm *domainmodel.ProviderModel, sell domainmodel.Pricing, openCosts []domainmodel.CostVersion, createdBy *uint, reason string) (bool, error) {
	changed := domainmodel.PricingHash(pm.Pricing.Lines) != domainmodel.PricingHash(sell.Lines)
	if pm.PricingSource != domainmodel.PricingSourceManual || changed {
		if err := r.Offerings.SetPricingMirror(ctx, pm.ID, sell); err != nil {
			return false, err
		}
	}
	if s.costEditsAllowed() {
		return changed, nil
	}
	var legacy *domainmodel.CostVersion
	for i := range openCosts {
		if openCosts[i].Source == domainmodel.CostSourceLegacy {
			legacy = &openCosts[i]
		}
	}
	if legacy != nil && domainmodel.PricingHash(legacy.Price.Lines) == domainmodel.PricingHash(sell.Lines) {
		return changed, nil
	}
	if _, err := r.Prices.AppendCost(ctx, domainmodel.CostVersion{
		ProviderModelID: pm.ID, Price: sell, Source: domainmodel.CostSourceLegacy,
		CreatedBy: createdBy, Reason: reason,
	}); err != nil {
		return false, err
	}
	return changed, nil
}

// ── models ──────────────────────────────────────────────────────────────────

// CreateModel creates a draft model, optionally prefilled from a discovered
// row and with a first default sell price.
func (s *Service) CreateModel(ctx context.Context, actorID string, in CreateModelInput) (*domainmodel.ModelCatalog, error) {
	if err := requireReason(ctx, in.Reason); err != nil {
		return nil, err
	}
	if in.PublicID == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "public_id is required", nil, "858138d7-a0cf-432e-913d-8e3ea0369541")
	}
	publicID := strings.TrimSpace(*in.PublicID)
	if err := validatePublicID(ctx, publicID); err != nil {
		return nil, err
	}
	if err := validateAttributes(ctx, in.ModelAttributes); err != nil {
		return nil, err
	}
	if in.DefaultPrice != nil {
		if err := ValidatePrice(ctx, *in.DefaultPrice); err != nil {
			return nil, err
		}
	}

	m := &domainmodel.ModelCatalog{}
	if in.DiscoveredModelID != nil {
		d, err := loadDiscovered(ctx, s.repos, *in.DiscoveredModelID)
		if err != nil {
			return nil, err
		}
		providers, err := s.providers.GetByIDs(ctx, []uint{d.ProviderID})
		if err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read the discovered row's provider")
		}
		m = domainmodel.CatalogFromDiscovered(providers[d.ProviderID], *d)
	}
	applyAttributes(m, in.ModelAttributes)
	m.PublicID = publicID
	if m.ModelDisplayName == "" {
		m.ModelDisplayName = publicID
	}
	m.OrganizationID = 0
	m.Status = domainmodel.ModelCatalogStatusUpdated
	inactive := false
	m.Active = &inactive

	createdBy := actorUserID(actorID)
	err := s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		if err := s.publicIDTaken(ctx, r, publicID, 0); err != nil {
			return err
		}
		if err := r.Catalogs.Create(ctx, m); err != nil {
			return err
		}
		if err := r.Catalogs.SetLifecycle(ctx, m.ID, domainmodel.LifecycleDraft); err != nil {
			return err
		}
		if in.DefaultPrice != nil {
			if _, err := r.Prices.AppendSell(ctx, domainmodel.SellPriceVersion{
				ModelCatalogID: m.ID, Price: normalizedPrice(*in.DefaultPrice), CreatedBy: createdBy, Reason: in.Reason,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	m.Lifecycle = domainmodel.LifecycleDraft
	s.committed(ctx, actorID, ActionModelCreate, ResourceModel, m.ID, map[string]any{
		"public_id": publicID, "discovered_model_id": in.DiscoveredModelID, "default_price": in.DefaultPrice, "reason": in.Reason,
	})
	return m, nil
}

// UpdateModel changes a model's attributes. The public id can change only
// while the model is a draft; its offerings follow it.
func (s *Service) UpdateModel(ctx context.Context, actorID string, modelID uint, a ModelAttributes, reason string) (*domainmodel.ModelCatalog, error) {
	if err := requireReason(ctx, reason); err != nil {
		return nil, err
	}
	if err := validateAttributes(ctx, a); err != nil {
		return nil, err
	}
	var newID string
	if a.PublicID != nil {
		newID = strings.TrimSpace(*a.PublicID)
		if err := validatePublicID(ctx, newID); err != nil {
			return nil, err
		}
	}
	var updated *domainmodel.ModelCatalog
	var oldID string
	err := s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		m, err := lockModel(ctx, r, modelID)
		if err != nil {
			return err
		}
		oldID = m.PublicID
		if a.PublicID != nil && newID != m.PublicID {
			if m.Lifecycle != domainmodel.LifecycleDraft {
				return conflict(ctx, "a model's public id cannot change once it has left draft", "b7672b7d-936d-45a3-88fb-77ac31784719")
			}
			if err := s.publicIDTaken(ctx, r, newID, m.ID); err != nil {
				return err
			}
			// A draft's offerings are no routing candidates, but an active
			// one counts in its key's model-wide rate, which admission
			// charges a live offering of the key that has no legacy price
			// of its own; moving them to the new id takes them out of the
			// old key's rate, so the routed guard judges the old keys before
			// and after, under the locks lockModel took. As for retiring
			// (keepSurvivingRoutesBillable), a key nothing else serves is
			// withdrawn with the offerings and allowed.
			before, err := s.readRouting(ctx, r, m)
			if err != nil {
				return err
			}
			offerings := before.offerings
			if err := refuseCollidingKeys(ctx, offerings, newID); err != nil {
				return err
			}
			// The key alone, by id: a legacy provider-model PATCH takes no
			// model lock, so a struct written back from this read would undo
			// token limits it committed meanwhile.
			ids := make([]uint, 0, len(offerings))
			for _, pm := range offerings {
				ids = append(ids, pm.ID)
			}
			if err := r.Offerings.SetModelKey(ctx, ids, newID); err != nil {
				return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to re-key the model's offerings")
			}
			if err := s.keepSurvivingRoutesBillable(ctx, r, before, keysOf(offerings), "renaming this model"); err != nil {
				return err
			}
			m.PublicID = newID
			// The public id alone: legacy sync's refresh (Update) never
			// writes it, so a struct it read before this rename cannot put
			// the old id back beside offerings keyed to the new one.
			if err := r.Catalogs.SetPublicID(ctx, m.ID, newID); err != nil {
				return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to rename the model")
			}
		}
		applyAttributes(m, a)
		m.Status = domainmodel.ModelCatalogStatusUpdated
		// Only the columns the request set, by name, so a clear (an empty
		// feature flag or family, a false capability) is written: a
		// non-zero struct update would drop it.
		cols := append(attributeColumns(a), domainmodel.ModelCatalogColumnStatus)
		if err := r.Catalogs.UpdateEditableColumns(ctx, m, cols); err != nil {
			return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to update the model")
		}
		updated = m
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.committed(ctx, actorID, ActionModelUpdate, ResourceModel, modelID, map[string]any{
		"public_id": updated.PublicID, "previous_public_id": oldID, "reason": reason,
	})
	return updated, nil
}

// refuseCollidingKeys refuses re-keying offerings to newID when two of them
// come from one provider: a provider carries one offering per model key
// (ux_provider_model_public_id on provider_id, model_public_id), so both
// would collide on newID. Legacy sync can link two upstream ids with
// different keys from one provider to one model, which a draft rename would
// collapse; the conflict names both offerings so the admin can delete one
// first.
func refuseCollidingKeys(ctx context.Context, offerings []*domainmodel.ProviderModel, newID string) error {
	byProvider := make(map[uint]*domainmodel.ProviderModel, len(offerings))
	for _, pm := range offerings {
		if prior, seen := byProvider[pm.ProviderID]; seen {
			return conflict(ctx, fmt.Sprintf(
				"offerings %d (%s) and %d (%s) of this model both come from provider %d, which can carry the model id %q once: delete one of them before renaming the model",
				prior.ID, prior.ModelPublicID, pm.ID, pm.ModelPublicID, pm.ProviderID, newID), "5d0e3c1a-8f27-4b6e-9a41-c2d7e8f0b315")
		}
		byProvider[pm.ProviderID] = pm
	}
	return nil
}

// GoLiveError refuses a lifecycle change to live: Blocks lists the failed
// checks.
type GoLiveError struct {
	Blocks   []string
	Warnings []string
}

func (e *GoLiveError) Error() string {
	return "the model cannot go live: " + strings.Join(e.Blocks, "; ")
}

// ChangeLifecycle moves a model to live or retired. Going live runs the
// go-live checklist; a failed check refuses the change with a conflict whose
// cause is a *GoLiveError. It returns the checklist's warnings.
func (s *Service) ChangeLifecycle(ctx context.Context, actorID string, modelID uint, to domainmodel.Lifecycle, reason string) (*domainmodel.ModelCatalog, []string, error) {
	if err := requireReason(ctx, reason); err != nil {
		return nil, nil, err
	}
	if to != domainmodel.LifecycleLive && to != domainmodel.LifecycleRetired {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "a model moves to live or retired", nil, "d88e8063-b3ec-4dee-95fd-1586a1648251")
	}
	var warnings []string
	var m *domainmodel.ModelCatalog
	var from domainmodel.Lifecycle
	err := s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		var err error
		if m, err = lockModel(ctx, r, modelID); err != nil {
			return err
		}
		from = m.Lifecycle
		if !domainmodel.CanTransition(from, to) {
			return conflict(ctx, fmt.Sprintf("a model cannot move from %s to %s", from, to), "1e667cf5-24bd-446c-bc64-195edf2fcf46")
		}
		if to == domainmodel.LifecycleLive {
			in, err := s.goLiveInput(ctx, r, m)
			if err != nil {
				return err
			}
			var blocks []string
			blocks, warnings = CheckGoLive(in)
			if len(blocks) > 0 {
				gl := &GoLiveError{Blocks: blocks, Warnings: warnings}
				return platformerrors.NewErrorWithContext(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeConflict,
					gl.Error(), gl, "f7c84e4e-7eb0-4279-8950-22f52ea79a46", map[string]any{"blocks": blocks, "warnings": warnings})
			}
			if s.offeringsMode() {
				// Going live makes the offerings routable: each priced one
				// gets its current sell price as its rollback projection
				// first, a row priced only by its versions included, so a
				// rollback to legacy charges what offerings charges.
				ids := make([]uint, 0, len(in.Offerings))
				for _, pm := range in.Offerings {
					ids = append(ids, pm.ID)
				}
				if _, err := s.mirror(ctx, r, m, actorUserID(actorID), reason, mirrorScope{targets: ids, projection: true}); err != nil {
					return err
				}
			}
			return r.Catalogs.SetLifecycle(ctx, m.ID, to)
		}
		// Retiring takes the model's offerings out of every key's candidate
		// set (domainmodel.RoutingCandidates), so a key another catalog, or
		// a row with no model, still serves can be routed to an unbillable
		// offering: the routed guard judges every key the model serves
		// before and after (keepSurvivingRoutesBillable). A key nothing else
		// serves is withdrawn with the model, which is what retiring is for.
		before, err := s.readRouting(ctx, r, m)
		if err != nil {
			return err
		}
		if err := r.Catalogs.SetLifecycle(ctx, m.ID, to); err != nil {
			return err
		}
		return s.keepSurvivingRoutesBillable(ctx, r, before, keysOf(before.offerings), "retiring this model")
	})
	if err != nil {
		return nil, nil, err
	}
	m.Lifecycle = to
	active := to == domainmodel.LifecycleLive
	m.Active = &active
	s.committed(ctx, actorID, ActionModelLifecycle, ResourceModel, modelID, map[string]any{
		"from": from, "to": to, "warnings": warnings, "reason": reason,
	})
	return m, warnings, nil
}

func (s *Service) goLiveInput(ctx context.Context, r Repos, m *domainmodel.ModelCatalog) (GoLiveInput, error) {
	offerings, err := offeringsOf(ctx, r, m.ID)
	if err != nil {
		return GoLiveInput{}, err
	}
	// Under the locks of every model serving the model's keys (lockModel),
	// the key routing is read as the routed guard reads it (readKeys): every
	// row serving each key the model publishes, whatever its model, so the
	// checklist judges the offering inference would actually select, with
	// the providers of all of them FOR SHARE: a provider disable committed
	// first is seen, one that comes later waits for this transaction, so the
	// checklist never passes on a provider that is being disabled.
	kr, err := s.readKeys(ctx, r, keysOf(offerings))
	if err != nil {
		return GoLiveInput{}, err
	}
	resolved, err := offeringprice.Load(ctx, r.Prices, offerings)
	if err != nil {
		return GoLiveInput{}, err
	}
	sells, err := r.Prices.OpenSells(ctx, []uint{m.ID})
	if err != nil {
		return GoLiveInput{}, err
	}
	hasDefault := false
	for _, v := range sells[m.ID] {
		if v.ProviderModelID == nil {
			hasDefault = true
		}
	}
	aliasTaken := false
	if s.aliases != nil {
		if _, aliasTaken, err = s.aliases.Resolve(ctx, m.PublicID); err != nil {
			return GoLiveInput{}, err
		}
	}
	routeTakenBy, err := routeTaken(ctx, r, m.PublicID, m.ID)
	if err != nil {
		return GoLiveInput{}, err
	}
	return GoLiveInput{Model: m, HasDefaultSell: hasDefault, Offerings: offerings, ProviderActive: kr.Active,
		Resolved: resolved, AliasTaken: aliasTaken, RouteTaken: routeTakenBy, LegacyAdmission: !s.costEditsAllowed(),
		KeyRows: kr.Rows, Listed: kr.Listed}, nil
}

// ── offerings ───────────────────────────────────────────────────────────────

// MapDiscovered maps a discovered row to a new offering of the model, placed
// last in the order, active or not as asked.
func (s *Service) MapDiscovered(ctx context.Context, actorID string, modelID, discoveredID uint, active bool, reason string) (*domainmodel.ProviderModel, error) {
	if err := requireReason(ctx, reason); err != nil {
		return nil, err
	}
	publicID, err := s.newPublicID()
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to generate the offering's public id")
	}
	createdBy := actorUserID(actorID)
	var pm *domainmodel.ProviderModel
	err = s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		m, err := lockModel(ctx, r, modelID)
		if err != nil {
			return err
		}
		d, err := loadDiscovered(ctx, r, discoveredID)
		if err != nil {
			return err
		}
		if d.ProviderModelID != nil {
			return conflict(ctx, "the discovered model is already mapped", "0eb2a93b-cfbe-4da1-8009-545fb4d943f6")
		}
		providers, err := s.providers.GetByIDs(ctx, []uint{d.ProviderID})
		if err != nil {
			return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to read the provider")
		}
		provider := providers[d.ProviderID]
		if provider == nil {
			return notFound(ctx, "provider", "9438cb53-b6b9-4b6a-9b27-486f35e5bbbc")
		}
		key := m.PublicID
		if err := refuseTakenRoute(ctx, r, key, m.ID); err != nil {
			return err
		}
		existing, err := r.Offerings.FindByFilter(ctx, domainmodel.ProviderModelFilter{ProviderID: &d.ProviderID, ModelPublicID: &key}, nil)
		if err != nil {
			return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to check the provider's offerings")
		}
		if len(existing) > 0 {
			return conflict(ctx, "the provider already offers this model", "287d10bb-210a-4b7f-b514-0f8c0776af54")
		}
		deleted, err := r.Offerings.HasDeletedOffering(ctx, d.ProviderID, key)
		if err != nil {
			return err
		}
		if deleted {
			return conflict(ctx, "a deleted offering of this model on this provider still holds its place; it cannot be mapped again until that row is removed", "7cc29ec8-714f-4d4a-b2bd-cec4cb4b8dc7")
		}
		siblings, err := offeringsOf(ctx, r, m.ID)
		if err != nil {
			return err
		}
		// An active offering can become what routing selects for its key,
		// the model's public id (keepRoutedBillable).
		var before *routing
		if active {
			if before, err = s.readRouting(ctx, r, m); err != nil {
				return err
			}
		}
		pm = domainmodel.OfferingFromDiscovered(provider, m, *d)
		pm.PublicID = publicID
		pm.Active = active
		if err := pm.Validate(); err != nil {
			return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, err.Error(), err, "9ae6270b-c0a7-467e-b1ab-81250b881bf0")
		}
		if err := r.Offerings.Create(ctx, pm); err != nil {
			return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to create the offering")
		}
		if pos := lastPosition(siblings); pos != nil {
			if err := r.Offerings.SetRoutePositions(ctx, map[uint]*int{pm.ID: pos}); err != nil {
				return err
			}
			pm.RoutePosition = pos
		}
		// The model lock does not serialize two maps of one row to two
		// models, so the row is claimed conditionally; losing the claim
		// rolls back the new offering.
		claimed, err := r.Discovery.SetMapped(ctx, d.ID, pm.ID)
		if err != nil {
			return err
		}
		if !claimed {
			return conflict(ctx, "the discovered model was mapped meanwhile", "c5d0f6a9-3e41-4b7c-9a2e-6f81d4b0e7c3")
		}
		var guard []uint
		if active {
			guard = append(guard, pm.ID)
		}
		if _, err := s.mirror(ctx, r, m, createdBy, reason, mirrorScope{targets: []uint{pm.ID}}, guard...); err != nil {
			return err
		}
		return s.keepRoutedBillable(ctx, r, before, []string{key}, "mapping this offering as active")
	})
	if err != nil {
		return nil, err
	}
	s.committed(ctx, actorID, ActionOfferingMap, ResourceOffering, pm.ID, map[string]any{
		"model_id": modelID, "discovered_model_id": discoveredID, "active": active, "reason": reason,
	})
	return pm, nil
}

// RemapDiscovered maps a discovered row onto an existing offering of the
// model on the same provider, replacing the upstream id the offering
// forwards (provider_original_model_id) with the row's. It is how an
// administrator follows a provider that renamed a model: the offering keeps
// its id, public route, prices, cost history, order and state, and its missed
// syncs restart from zero, since they counted the old id. The rows mapped to
// it before, for the old id, are unmapped in the same transaction.
func (s *Service) RemapDiscovered(ctx context.Context, actorID string, modelID, discoveredID, offeringID uint, reason string) (*domainmodel.ProviderModel, error) {
	if err := requireReason(ctx, reason); err != nil {
		return nil, err
	}
	var pm *domainmodel.ProviderModel
	var previous string
	err := s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		m, err := lockModel(ctx, r, modelID)
		if err != nil {
			return err
		}
		d, err := loadDiscovered(ctx, r, discoveredID)
		if err != nil {
			return err
		}
		if d.ProviderModelID != nil {
			return conflict(ctx, "the discovered model is already mapped", "3f0b6c2e-9a47-4d18-b5e3-71c8d2a6f094")
		}
		if pm, err = loadOffering(ctx, r, offeringID); err != nil {
			return err
		}
		if pm.ModelCatalogID == nil || *pm.ModelCatalogID != modelID {
			return notFound(ctx, "offering of this model", "a8e51d3c-6b20-4f97-8c14-d0b7e2f9a635")
		}
		if pm.ProviderID != d.ProviderID {
			return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
				"the discovered model and the offering are on different providers", nil, "c27e9f41-5d83-4a06-b1f8-6e3a9d0c47b2")
		}
		// The upstream id selects the dialect the offering is billed for
		// (ServedDialect), so a remap can leave the offering routing selects
		// unbillable (keepRoutedBillable). A remap keeps the offering's model
		// key, so that one key is the key it affects.
		before, err := s.readRouting(ctx, r, m)
		if err != nil {
			return err
		}
		previous = pm.ProviderOriginalModelID
		if err := r.Offerings.SetUpstreamModelID(ctx, pm.ID, d.UpstreamModelID); err != nil {
			return err
		}
		pm.ProviderOriginalModelID = d.UpstreamModelID
		if pm.MissedSyncs != 0 {
			if err := r.Offerings.SetMissedSyncs(ctx, map[uint]int{pm.ID: 0}); err != nil {
				return err
			}
			pm.MissedSyncs = 0
		}
		// The rows mapped to the offering name the upstream id it no longer
		// forwards: unmapped, they show as new or gone, and sync no longer
		// reads their sightings or reported costs as the offering's.
		if err := r.Discovery.UnmapOffering(ctx, pm.ID); err != nil {
			return err
		}
		claimed, err := r.Discovery.SetMapped(ctx, d.ID, pm.ID)
		if err != nil {
			return err
		}
		if !claimed {
			return conflict(ctx, "the discovered model was mapped meanwhile", "5e9a2d07-c4b1-4836-9f2e-a07d3c6b18e5")
		}
		return s.keepRoutedBillable(ctx, r, before, []string{pm.ModelPublicID}, "remapping this offering")
	})
	if err != nil {
		return nil, err
	}
	s.committed(ctx, actorID, ActionOfferingRemap, ResourceOffering, pm.ID, map[string]any{
		"model_id": modelID, "discovered_model_id": discoveredID, "from_upstream_model_id": previous,
		"to_upstream_model_id": pm.ProviderOriginalModelID, "reason": reason,
	})
	return pm, nil
}

// lastPosition is the position that puts a new offering last: one past the
// highest. When an offering has no position, a new one with none already
// sorts after it (ties go by id), so it gets none either.
func lastPosition(siblings []*domainmodel.ProviderModel) *int {
	highest := 0
	for _, pm := range siblings {
		if pm.RoutePosition == nil {
			return nil
		}
		if *pm.RoutePosition > highest {
			highest = *pm.RoutePosition
		}
	}
	next := highest + 1
	return &next
}

// UpdateOffering activates, deactivates, pauses, resumes or sets the token
// limits of an offering, writing only those columns (never its price). It
// refuses to pause or deactivate an eligible offering of a live model, or one
// with no model (which inference routes too), when the offering routing
// would then select for its model key among the key's whole candidate set
// (domainmodel.KeyRouting) is missing or not billable, and to resume or
// activate one when routing would then select an unbillable offering for a
// key that had a billable one (keepRoutedBillable). Either way only the
// offering's own model key is checked, and only when routing selected a
// billable offering for it before.
func (s *Service) UpdateOffering(ctx context.Context, actorID string, offeringID uint, ch OfferingChange, reason string) (*domainmodel.ProviderModel, error) {
	if err := requireReason(ctx, reason); err != nil {
		return nil, err
	}
	if ch.Active == nil && ch.Paused == nil && ch.TokenLimits == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "nothing to change: set active, paused or token_limits", nil, "a6922928-88e4-4556-95d8-ee586c3d310f")
	}
	if ch.TokenLimits != nil && (ch.TokenLimits.ContextLength < 0 || ch.TokenLimits.MaxCompletionTokens < 0) {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "token limits cannot be negative", nil, "d3ae51be-5a7e-4c76-8855-fdcb6f598b1c")
	}
	createdBy := actorUserID(actorID)
	var pm *domainmodel.ProviderModel
	var before domainmodel.ProviderModel
	err := s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		var err error
		if pm, err = lockOffering(ctx, r, offeringID); err != nil {
			return err
		}
		if err := requireUpstream(ctx, pm, ch.ExpectedUpstreamModelID); err != nil {
			return err
		}
		before = *pm
		deactivates := ch.Active != nil && !*ch.Active && pm.Active
		pauses := ch.Paused != nil && *ch.Paused && pm.PausedAt == nil
		if deactivates || pauses {
			// An offering with no model is routed too
			// (domainmodel.RoutingCandidates), so it is guarded like a
			// live model's.
			rt, err := s.offeringRouting(ctx, r, pm)
			if err != nil {
				return err
			}
			// keepRoutedBillable's rule, decided before the write: refused
			// only when the key's routed offering is billable now and, with
			// this one left out, would be missing or unbillable.
			// Billable is judged at the price admission charges: the
			// offering's own, or the model-wide rate of the key when it has
			// none, which a deactivation (not a pause) can lower.
			var deactivated uint
			if deactivates {
				deactivated = pm.ID
			}
			key := pm.ModelPublicID
			if rt != nil && s.offeringsMode() {
				// PRICE_SOURCE=offerings: the legacy column is not consulted.
				// Inference routes only to offerings priced
				// from their versions (pricesource.Candidate, D-6a1), so a
				// pause or deactivation must leave the key an offering, and
				// a priced one if it had one: an unpriced sibling does not
				// count. The prices are the ones this
				// transaction read under its locks (withPrices).
				if rt.Routed(key, 0) != nil && rt.Routed(key, pm.ID) == nil {
					return conflict(ctx, "no other eligible offering serves this routing name on a live model; retire the model or make another offering eligible first", "5f39c777-03e1-4b41-ac57-065a1834ddc5")
				}
				if rt.pricedRoutable(key, 0) && !rt.pricedRoutable(key, pm.ID) {
					return conflict(ctx, "no other eligible offering of this routing name has the sell and cost versions PRICE_SOURCE=offerings routes by; price another offering or make one eligible first", "2c8e5f17-9a43-4d6b-b0e1-7f3a6d92c5e8")
				}
			} else if rt != nil && domainmodel.AdmissionBillable(rt.Routed(key, 0), rt.RateRows(key, 0)) {
				if next := rt.Routed(key, pm.ID); next == nil {
					return conflict(ctx, fmt.Sprintf("no other eligible offering serves this routing name on a live model with a billing price (%s); retire the model or make another such offering eligible first", pm.ServedDialect().RequiredUnits()), "5f39c777-03e1-4b41-ac57-065a1834ddc5")
				} else if !domainmodel.AdmissionBillable(next, rt.RateRows(key, deactivated)) {
					return conflict(ctx, fmt.Sprintf("without this offering, routing would send this routing name on a live model to offering %d (%s), which has no billing price for every unit admission requires (%s); price that offering or pause it first", next.ID, next.ProviderOriginalModelID, next.ServedDialect().RequiredUnits()), "b7e0c4d2-58a1-4f9e-a316-2c8d9e47f0b5")
				}
			}
		}

		activates := ch.Active != nil && *ch.Active && !pm.Active
		resumes := ch.Paused != nil && !*ch.Paused && pm.PausedAt != nil
		// A resumed or activated offering can become what routing selects
		// for its key, checked after the writes and the mirror.
		var served *domainmodel.ModelCatalog
		var routedBefore *routing
		if (activates || resumes) && pm.ModelCatalogID != nil {
			if served, err = loadModel(ctx, r, *pm.ModelCatalogID); err != nil {
				return err
			}
			if routedBefore, err = s.readRouting(ctx, r, served); err != nil {
				return err
			}
		} else if activates || resumes {
			// An offering with no model is routed too.
			if routedBefore, err = s.readUnlinkedRouting(ctx, r, pm.ID); err != nil {
				return err
			}
		}
		// Each attribute is written alone: a struct update would also write
		// the price this read loaded, undoing a native-sync price committed
		// since.
		if ch.Active != nil && *ch.Active != pm.Active {
			if err := r.Offerings.SetActive(ctx, pm.ID, *ch.Active); err != nil {
				return err
			}
			pm.Active = *ch.Active
		}
		if ch.TokenLimits != nil {
			limits := *ch.TokenLimits
			pm.TokenLimits = &limits
			if err := r.Offerings.UpdateEditableColumns(ctx, pm, []string{domainmodel.ProviderModelColumnTokenLimits}); err != nil {
				return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to update the offering")
			}
		}
		if ch.Paused != nil {
			switch {
			case *ch.Paused && pm.PausedAt == nil:
				at := s.now().UTC()
				if err := r.Offerings.Pause(ctx, pm.ID, domainmodel.PausedReasonAdmin, at); err != nil {
					return err
				}
				pm.PausedAt, pm.PausedReason = &at, domainmodel.PausedReasonAdmin
			case *ch.Paused && pm.PausedReason != domainmodel.PausedReasonAdmin:
				// Already paused by sync: the explicit pause takes it over,
				// so a later sighting no longer resumes it. paused_at stays
				// when the offering stopped serving.
				if err := r.Offerings.Pause(ctx, pm.ID, domainmodel.PausedReasonAdmin, *pm.PausedAt); err != nil {
					return err
				}
				pm.PausedReason = domainmodel.PausedReasonAdmin
			case !*ch.Paused && pm.PausedAt != nil:
				if err := r.Offerings.Resume(ctx, pm.ID); err != nil {
					return err
				}
				pm.PausedAt, pm.PausedReason = nil, ""
				// A resumed offering starts its missed-sync count again, so
				// the next sync does not pause it straight back.
				if pm.MissedSyncs != 0 {
					if err := r.Offerings.SetMissedSyncs(ctx, map[uint]int{pm.ID: 0}); err != nil {
						return err
					}
					pm.MissedSyncs = 0
				}
			}
		}
		// An offering with no model has no sell price to mirror; it keeps
		// its legacy price.
		if activates && served != nil {
			if _, err := s.mirror(ctx, r, served, createdBy, reason, mirrorScope{targets: []uint{pm.ID}}, pm.ID); err != nil {
				return err
			}
		}
		if routedBefore != nil {
			change := "resuming this offering"
			if activates {
				change = "activating this offering"
			}
			if err := s.keepRoutedBillable(ctx, r, routedBefore, []string{pm.ModelPublicID}, change); err != nil {
				return err
			}
		}
		// The response is the row as written, with any price committed since
		// the read, not the struct this call loaded.
		pm, err = loadOffering(ctx, r, offeringID)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.committed(ctx, actorID, ActionOfferingUpdate, ResourceOffering, offeringID, map[string]any{
		"active": ch.Active, "paused": ch.Paused, "token_limits": ch.TokenLimits,
		"was_active": before.Active, "was_paused": before.PausedAt != nil, "reason": reason,
	})
	return pm, nil
}

// FirstOffering is the offering that serves first, with its sell price.
type FirstOffering struct {
	OfferingID uint
	Sell       domainmodel.Pricing
	SellPriced bool
}

// ReorderResult is a reorder's outcome: the offerings in their new order and
// the first eligible offering before and after (nil when none is eligible).
type ReorderResult struct {
	Offerings []*domainmodel.ProviderModel
	Before    *FirstOffering
	After     *FirstOffering
}

func firstEligible(offerings []*domainmodel.ProviderModel, active map[uint]bool, resolved map[uint]offeringprice.Resolved) *FirstOffering {
	ordered := append([]*domainmodel.ProviderModel{}, offerings...)
	SortByRoute(ordered)
	for _, pm := range ordered {
		if pm.Eligible() && active[pm.ProviderID] {
			r := resolved[pm.ID]
			return &FirstOffering{OfferingID: pm.ID, Sell: r.Sell, SellPriced: r.SellPriced}
		}
	}
	return nil
}

// Reorder sets the model's route order. offeringIDs must name every offering
// of the model exactly once.
func (s *Service) Reorder(ctx context.Context, actorID string, modelID uint, offeringIDs []uint, reason string) (*ReorderResult, error) {
	if err := requireReason(ctx, reason); err != nil {
		return nil, err
	}
	var res ReorderResult
	err := s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		m, err := lockModel(ctx, r, modelID)
		if err != nil {
			return err
		}
		offerings, err := offeringsOf(ctx, r, m.ID)
		if err != nil {
			return err
		}
		if !isPermutation(offerings, offeringIDs) {
			return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
				"offering_ids must list every offering of the model exactly once", nil, "253161d4-a11b-420a-8ed1-0024d874507d")
		}
		_, active, err := s.providerActive(ctx, offerings)
		if err != nil {
			return err
		}
		resolved, err := offeringprice.Load(ctx, r.Prices, offerings)
		if err != nil {
			return err
		}
		res.Before = firstEligible(offerings, active, resolved)
		positions := make(map[uint]*int, len(offeringIDs))
		for i, id := range offeringIDs {
			pos := i + 1
			positions[id] = &pos
		}
		if err := r.Offerings.SetRoutePositions(ctx, positions); err != nil {
			return err
		}
		for _, pm := range offerings {
			pm.RoutePosition = positions[pm.ID]
		}
		SortByRoute(offerings)
		res.Offerings = offerings
		res.After = firstEligible(offerings, active, resolved)
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.committed(ctx, actorID, ActionOfferingReorder, ResourceModel, modelID, map[string]any{
		"offering_ids": offeringIDs, "reason": reason,
	})
	return &res, nil
}

func isPermutation(offerings []*domainmodel.ProviderModel, ids []uint) bool {
	if len(ids) != len(offerings) {
		return false
	}
	want := map[uint]bool{}
	for _, pm := range offerings {
		want[pm.ID] = true
	}
	for _, id := range ids {
		if !want[id] {
			return false
		}
		delete(want, id)
	}
	return len(want) == 0
}

// ── prices ──────────────────────────────────────────────────────────────────

// AppendSellPrice writes a new sell price version: the model default when
// offeringID is nil, otherwise that offering's override. An override mirrors
// that offering only; a default mirrors the offerings that inherit it and
// already have a legacy price (mirrorScope).
func (s *Service) AppendSellPrice(ctx context.Context, actorID string, modelID uint, offeringID *uint, price domainmodel.Pricing, reason string) (*domainmodel.SellPriceVersion, error) {
	return s.AppendSellPriceIfOpen(ctx, actorID, modelID, offeringID, nil, nil, price, reason)
}

// AppendSellPriceIfOpen is AppendSellPrice with an optimistic check: when
// expectedOpenVersionID is set, the target's open sell version (the default
// without offeringID, that offering's override with it) must still be that id
// under the model lock, 0 meaning none was open. Otherwise it is a conflict
// and nothing is written. expectedUpstream, with offeringID only,
// makes it conditional on the upstream id that offering forwards to
// (requireUpstream).
func (s *Service) AppendSellPriceIfOpen(ctx context.Context, actorID string, modelID uint, offeringID, expectedOpenVersionID *uint, expectedUpstream *string, price domainmodel.Pricing, reason string) (*domainmodel.SellPriceVersion, error) {
	if err := requireReason(ctx, reason); err != nil {
		return nil, err
	}
	if expectedUpstream != nil && offeringID == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"expected_upstream_model_id needs offering_id: a model default has no upstream model", nil, "7a2f9c51-e0d4-4b83-96a1-c5d8e3b20f47")
	}
	if err := ValidatePrice(ctx, price); err != nil {
		return nil, err
	}
	createdBy := actorUserID(actorID)
	var v domainmodel.SellPriceVersion
	err := s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		m, err := lockModel(ctx, r, modelID)
		if err != nil {
			return err
		}
		if offeringID != nil {
			pm, err := loadOffering(ctx, r, *offeringID)
			if err != nil {
				return err
			}
			if pm.ModelCatalogID == nil || *pm.ModelCatalogID != m.ID {
				return notFound(ctx, "offering of this model", "149c4024-bbdb-46ef-addd-3203509c3704")
			}
			if err := requireUpstream(ctx, pm, expectedUpstream); err != nil {
				return err
			}
		}
		if err := requireOpenSellVersion(ctx, r, m.ID, offeringID, expectedOpenVersionID); err != nil {
			return err
		}
		before, err := s.readRouting(ctx, r, m)
		if err != nil {
			return err
		}
		if v, err = r.Prices.AppendSell(ctx, domainmodel.SellPriceVersion{
			ModelCatalogID: m.ID, ProviderModelID: offeringID, Price: normalizedPrice(price), CreatedBy: createdBy, Reason: reason,
		}); err != nil {
			return err
		}
		repriced, err := s.mirror(ctx, r, m, createdBy, reason, sellEditScope(offeringID, s.offeringsMode()))
		if err != nil {
			return err
		}
		return s.keepRoutedBillable(ctx, r, before, repriced, "this price")
	})
	if err != nil {
		return nil, err
	}
	s.committed(ctx, actorID, ActionSellPriceAppend, ResourceModel, modelID, map[string]any{
		"offering_id": offeringID, "price": price, "version_id": v.ID, "reason": reason,
	})
	return &v, nil
}

// routing is what the routed guard reads for a write: the write's own rows
// (offerings: the model's offerings, or the one offering with no model) and
// the KeyRouting of their keys, every row serving each key whatever its
// model, its providers' active flags and its models' listing, the one
// inference candidate set definition shared with go-live and inbox sync
// (domainmodel.KeyRouting). Read under the locks of every model serving the
// keys (lockKeyModels, lockOffering).
type routing struct {
	offerings []*domainmodel.ProviderModel
	*domainmodel.KeyRouting
	// model is the model read, whatever its lifecycle (readRouting); nil
	// for an offering with no model, noModel, which inference routes like a
	// listed model's offering (domainmodel.RoutingCandidates).
	model   *domainmodel.ModelCatalog
	noModel uint
	// prices are the resolved price versions of every row in Rows, read in
	// the transaction under its locks, only with PRICE_SOURCE=offerings
	// (offeringsMode): the guard then judges routable rows by them. Nil otherwise.
	prices map[uint]offeringprice.Resolved
}

// offeringsMode reports PRICE_SOURCE=offerings, when admission prices from
// the offering versions and the guards judge them, not
// provider_models.pricing.
func (s *Service) offeringsMode() bool { return s.costEditsAllowed() }

// withPrices reads, with PRICE_SOURCE=offerings, the resolved versions of
// every row rt's key routing holds, in the caller's transaction (one
// snapshot of what its locks keep still: offeringprice.Load).
func (s *Service) withPrices(ctx context.Context, r Repos, rt *routing) (*routing, error) {
	if !s.offeringsMode() || rt == nil {
		return rt, nil
	}
	rows := []*domainmodel.ProviderModel{}
	seen := map[uint]bool{}
	for _, keyed := range rt.Rows {
		for _, row := range keyed {
			if !seen[row.ID] {
				seen[row.ID] = true
				rows = append(rows, row)
			}
		}
	}
	prices, err := offeringprice.Load(ctx, r.Prices, rows)
	if err != nil {
		return nil, err
	}
	rt.prices = prices
	return rt, nil
}

// routable are the rows of key inference can route a request to in rt:
// routing candidates that are eligible on an active provider.
func (rt *routing) routable(key string) []*domainmodel.ProviderModel {
	out := []*domainmodel.ProviderModel{}
	for _, row := range rt.Candidates(key) {
		if row.Eligible() && rt.Active[row.ProviderID] {
			out = append(out, row)
		}
	}
	return out
}

// pricedRoutable reports whether key has a routable row, except the one
// given (0 for none), that PRICE_SOURCE=offerings routes to: priced from its
// versions (pricesource.Priced over rt.prices, read in the transaction).
func (rt *routing) pricedRoutable(key string, except uint) bool {
	for _, row := range rt.routable(key) {
		if row.ID != except && pricesource.Priced(row, rt.prices[row.ID]) {
			return true
		}
	}
	return false
}

// checkOfferingsPriced is the routed guard with PRICE_SOURCE=offerings:
// admission prices every routable offering from its
// own versions, whichever the route order picks, so the rule is the boot
// preflight's, kept by every write: a row routable after the write must
// have a model, a sell version that prices every unit its dialect requires
// and a cost version (pricesource.Problems). A row that already failed it
// before the write (in prior, which only a legacy-mode write could leave)
// is not this write's doing and is not refused. A key left with no
// routable row charges nobody anything wrongly: the writes that can empty
// one are retirement and renaming, which withdraw the key, and a pause or
// deactivation, which UpdateOffering refuses itself when it would. It runs
// under the same locks and after the same write as the legacy rule, and a
// refusal rolls the whole write back.
func (s *Service) checkOfferingsPriced(ctx context.Context, prior, after *routing, priorPrices map[uint]offeringprice.Resolved, keys []string, change string) error {
	for _, key := range keys {
		now := after.routable(key)
		bad := map[uint]bool{}
		for _, row := range prior.routable(key) {
			if len(pricesource.Problems(row, priorPrices[row.ID])) > 0 {
				bad[row.ID] = true
			}
		}
		for _, row := range now {
			problems := pricesource.Problems(row, after.prices[row.ID])
			if len(problems) > 0 && !bad[row.ID] {
				return conflict(ctx, fmt.Sprintf("%s would leave offering %d (%s) routable for %q without the prices PRICE_SOURCE=offerings charges and costs it at: %s", change, row.ID, row.ProviderOriginalModelID, key, strings.Join(problems, "; ")), "9e41b6a3-2f07-4c8d-a5e2-71d3c0b8f946")
			}
		}
	}
	return nil
}

// own is the ids of the model's offerings in this snapshot.
func (rt *routing) own(into map[uint]bool) map[uint]bool {
	for _, pm := range rt.offerings {
		into[pm.ID] = true
	}
	return into
}

// readRouting reads routing's inputs for model m, whatever its lifecycle.
// A draft or retired model's offerings are no routing candidates
// (domainmodel.RoutingCandidates), but an active one still counts in the
// model-wide rate of its key (domainmodel.ModelKeyRate), which admission
// charges a live model's offering of the key that has no legacy price of its
// own; so a write to it (a deactivation, a price the mirror writes) can
// leave a live key's routed offering unbillable and is guarded the same way.
// Called under the locks of every model serving the model's keys
// (lockKeyModels), it reads the providers of every row serving them FOR
// SHARE (domainmodel.ReadKeyRouting), so the guard's inputs an admin write
// can change are fixed until the transaction ends. also are keys
// read beside the ones the model's offerings carry now: a rename's old keys,
// which they no longer carry after it (reread).
func (s *Service) readRouting(ctx context.Context, r Repos, m *domainmodel.ModelCatalog, also ...string) (*routing, error) {
	offerings, err := offeringsOf(ctx, r, m.ID)
	if err != nil {
		return nil, err
	}
	keys := append(keysOf(offerings), also...)
	slices.Sort(keys)
	kr, err := s.readKeys(ctx, r, slices.Compact(keys))
	if err != nil {
		return nil, err
	}
	return s.withPrices(ctx, r, &routing{offerings: offerings, KeyRouting: kr, model: m})
}

// readUnlinkedRouting reads routing's inputs for offering id, which has no
// model: inference routes an active offering with no catalog link like a
// listed model's (domainmodel.RoutingCandidates), so pausing or
// deactivating it can leave its key without a billable route, and resuming
// or activating it can make it the selected one. Called under lockOffering's
// locks.
func (s *Service) readUnlinkedRouting(ctx context.Context, r Repos, id uint) (*routing, error) {
	pm, err := loadOffering(ctx, r, id)
	if err != nil {
		return nil, err
	}
	kr, err := s.readKeys(ctx, r, []string{pm.ModelPublicID})
	if err != nil {
		return nil, err
	}
	return s.withPrices(ctx, r, &routing{offerings: []*domainmodel.ProviderModel{pm}, KeyRouting: kr, noModel: id})
}

// offeringRouting is the routing a write to pm reads: its live model's
// (readRouting; nil when the model is not served) or, for an offering with
// no model, its own (readUnlinkedRouting).
func (s *Service) offeringRouting(ctx context.Context, r Repos, pm *domainmodel.ProviderModel) (*routing, error) {
	if pm.ModelCatalogID == nil {
		return s.readUnlinkedRouting(ctx, r, pm.ID)
	}
	m, err := loadModel(ctx, r, *pm.ModelCatalogID)
	if err != nil {
		return nil, err
	}
	return s.readRouting(ctx, r, m)
}

// reread reads rt's routing again, after the write, for the model's keys
// and keys, the keys the guard judges.
func (s *Service) reread(ctx context.Context, r Repos, rt *routing, keys []string) (*routing, error) {
	if rt.model == nil {
		return s.readUnlinkedRouting(ctx, r, rt.noModel)
	}
	return s.readRouting(ctx, r, rt.model, keys...)
}

// readKeys reads the KeyRouting of keys (domainmodel.ReadKeyRouting), the
// providers FOR SHARE.
func (s *Service) readKeys(ctx context.Context, r Repos, keys []string) (*domainmodel.KeyRouting, error) {
	var providers domainmodel.ProviderActiveReader
	if s.providers != nil {
		providers = s.providers
	}
	return domainmodel.ReadKeyRouting(ctx, r.Offerings, r.Catalogs, providers, keys)
}

// beforeView is the routing before the write for the guard's comparison: the
// model's own rows (own, the ids of its offerings before or after) as the
// before snapshot read them, every other row serving a key as the after
// snapshot read it, with the providers and model listings of both (the
// after read's where both read one). A row of another model is not this
// write's to change, so a commit on it between the two reads (a legacy write
// takes no model lock) moves both views alike and is not taken for this
// write's doing.
func beforeView(before, after *routing, own map[uint]bool) *routing {
	kr := &domainmodel.KeyRouting{Rows: map[string][]*domainmodel.ProviderModel{}, Active: map[uint]bool{}, Listed: map[uint]bool{}}
	view := &routing{offerings: before.offerings, KeyRouting: kr, model: before.model, noModel: before.noModel}
	for _, src := range []*routing{before, after} {
		for id, on := range src.Active {
			kr.Active[id] = on
		}
		for id, on := range src.Listed {
			kr.Listed[id] = on
		}
	}
	for key, rows := range before.Rows {
		for _, row := range rows {
			if own[row.ID] {
				kr.Rows[key] = append(kr.Rows[key], row)
			}
		}
	}
	for key, rows := range after.Rows {
		for _, row := range rows {
			if !own[row.ID] {
				kr.Rows[key] = append(kr.Rows[key], row)
			}
		}
	}
	return view
}

// keepRoutedBillable is the one rule every admin write to a live model's
// offerings is checked against: sell price writes, override closes,
// resumes, activations, maps as active and remaps here, pauses and
// deactivations in UpdateOffering the same way before their write. Under
// the locks of every model serving the keys (lockKeyModels), after the write
// (and its mirror), for each model key the write affects it refuses when the
// offering routing selected for the key before the write (RoutedOffering,
// which reads the mirrored prices) was billable and the one it selects now
// is missing or not billable: admission would refuse every request routed to
// it, whether or not a sibling is billable. Routing selects among the key's
// whole inference candidate set (routing.candidates): the eligible rows of
// every listed model serving the key, not only this model's, since legacy
// sync can attach one key to several models. Billable is judged at the price
// admission charges (domainmodel.AdmissionBillable): the offering's own
// legacy price when it has one, else the model-wide rate of its key, the
// per-unit maximum over every active row serving the key, on an active
// provider or not (domainmodel.ModelKeyRate), before the write (beforeView)
// and after it.
// A key whose routed offering was not billable before, or a key
// the write does not touch, is not refused: the write leaves its routing no
// worse. keys are the affected keys: for a sell price write or an override
// close, the keys whose legacy price (provider_models.pricing) the mirror
// changed, as mirror returns them, which are also every key whose model-wide
// rate the mirror can move, since that rate reads only rows of the key; a
// write committed meanwhile by someone else is not this write's doing. change names the write in the refusal
// ("this price", "resuming this offering").
func (s *Service) keepRoutedBillable(ctx context.Context, r Repos, before *routing, keys []string, change string) error {
	return s.checkRoutedBillable(ctx, r, before, keys, change, false)
}

// keepSurvivingRoutesBillable is keepRoutedBillable for a write that
// withdraws the model's offerings from keys (retiring it, or renaming a
// draft, which moves them to the new id): a key left
// with no eligible offering at all is withdrawn with them and allowed; a
// key that another catalog's offering, or one with no model, still serves
// must still route to a billable one when it did before.
func (s *Service) keepSurvivingRoutesBillable(ctx context.Context, r Repos, before *routing, keys []string, change string) error {
	return s.checkRoutedBillable(ctx, r, before, keys, change, true)
}

// checkRoutedBillable is the one before/after rule of keepRoutedBillable;
// withdrawn allows a key that ends with no eligible offering.
func (s *Service) checkRoutedBillable(ctx context.Context, r Repos, before *routing, keys []string, change string, withdrawn bool) error {
	if before == nil {
		return nil
	}
	keys = slices.Clone(keys)
	if s.offeringsMode() {
		// Every key of the model's offerings: a sell or cost write changes
		// what admission charges on all of them, whatever the legacy mirror
		// wrote.
		keys = append(keys, keysOf(before.offerings)...)
	}
	if len(keys) == 0 {
		return nil
	}
	after, err := s.reread(ctx, r, before, keys)
	if err != nil || after == nil {
		return err
	}
	own := after.own(before.own(map[uint]bool{}))
	prior := beforeView(before, after, own)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	if s.offeringsMode() {
		// The prior prices as beforeView takes the rows: the model's own
		// from before the write, every other row's from after it.
		priorPrices := map[uint]offeringprice.Resolved{}
		for id, res := range after.prices {
			if !own[id] {
				priorPrices[id] = res
			}
		}
		for id, res := range before.prices {
			if own[id] {
				priorPrices[id] = res
			}
		}
		return s.checkOfferingsPriced(ctx, prior, after, priorPrices, keys, change)
	}
	for _, key := range keys {
		prev := prior.Routed(key, 0)
		if !domainmodel.AdmissionBillable(prev, prior.RateRows(key, 0)) {
			continue
		}
		routed := after.Routed(key, 0)
		if routed == nil && withdrawn {
			continue
		}
		if routed == nil {
			return conflict(ctx, fmt.Sprintf("%s would leave no eligible offering of the live model that prices every unit admission requires for %q (%s); price those units or make another such offering eligible first", change, key, prev.ServedDialect().RequiredUnits()), "e6b2a9d4-1f73-4c58-9b0e-3d7a5c81f246")
		}
		if !domainmodel.AdmissionBillable(routed, after.RateRows(key, 0)) {
			return conflict(ctx, fmt.Sprintf("%s would route %q on the live model to offering %d (%s), which then has no billing price for every unit admission requires (%s), neither its own nor, when it has none, the model-wide rate of %q; price those units or pause that offering first", change, key, routed.ID, routed.ProviderOriginalModelID, routed.ServedDialect().RequiredUnits(), key), "3c9a7e15-d0b4-4a62-8f17-6e2b5d9c04a8")
		}
	}
	return nil
}

// openSellVersionID is the id of the open sell version for the target, the
// model default when offeringID is nil, else that offering's override; 0 when
// none is open.
func openSellVersionID(ctx context.Context, r Repos, modelID uint, offeringID *uint) (uint, error) {
	sells, err := r.Prices.OpenSells(ctx, []uint{modelID})
	if err != nil {
		return 0, err
	}
	for _, v := range sells[modelID] {
		if offeringID == nil && v.ProviderModelID == nil {
			return v.ID, nil
		}
		if offeringID != nil && v.ProviderModelID != nil && *v.ProviderModelID == *offeringID {
			return v.ID, nil
		}
	}
	return 0, nil
}

// requireOpenSellVersion is the stale-version rule of every sell-price write
// (an append, an override close): when expected is set, the target's open
// sell version (openSellVersionID) must still be that id, 0 meaning none was
// open. Called under the model lock, so no other sell write to the model
// commits between the check and the write. nil skips the check.
func requireOpenSellVersion(ctx context.Context, r Repos, modelID uint, offeringID, expected *uint) error {
	if expected == nil {
		return nil
	}
	open, err := openSellVersionID(ctx, r, modelID, offeringID)
	if err != nil {
		return err
	}
	if open != *expected {
		return errStaleSellPrice(ctx)
	}
	return nil
}

// errStaleSellPrice is the 409 of a sell-price write over a price other than
// the one its caller read. The console tells it apart from the write's other
// 409s by this error code.
func errStaleSellPrice(ctx context.Context) error {
	return conflict(ctx, "the sell price changed since it was read; reload and try again", "5d0f8a3e-7c41-4b9e-a2d6-91e3f0b4c8a7")
}

// ErrStaleUpstreamCode is the error code of requireUpstream's 409.
const ErrStaleUpstreamCode = "e1c7a4f2-9b38-4d65-8a0e-3f52d6b9c871"

// requireUpstream refuses, with a 409 nothing is written under, a write
// conditional on the upstream id the caller read (expected, nil when the
// write is not) once the offering forwards to another one. A price or token
// limits derived from one upstream model must never land on an offering
// remapped to another (MapDiscovered) after the caller read it. pm is read
// under lockOffering's or lockModel's locks, which the remap takes too, so
// a remap commits before the check or waits for the write.
func requireUpstream(ctx context.Context, pm *domainmodel.ProviderModel, expected *string) error {
	if expected == nil || pm.ProviderOriginalModelID == *expected {
		return nil
	}
	return conflict(ctx, fmt.Sprintf("offering %d now forwards to upstream model %q, not %q; reload and try again",
		pm.ID, pm.ProviderOriginalModelID, *expected), ErrStaleUpstreamCode)
}

// CloseSellOverride removes an offering's override, so it inherits the model
// default again.
func (s *Service) CloseSellOverride(ctx context.Context, actorID string, offeringID uint, reason string) (*domainmodel.ProviderModel, error) {
	return s.CloseSellOverrideIfOpen(ctx, actorID, offeringID, nil, reason)
}

// CloseSellOverrideIfOpen is CloseSellOverride with AppendSellPriceIfOpen's
// optimistic check: when expectedOpenVersionID is set, the offering's open
// override must still be that version under the model lock, or the close is
// a conflict and nothing is written. A confirmation opened on an older
// override therefore never closes a newer one.
func (s *Service) CloseSellOverrideIfOpen(ctx context.Context, actorID string, offeringID uint, expectedOpenVersionID *uint, reason string) (*domainmodel.ProviderModel, error) {
	if err := requireReason(ctx, reason); err != nil {
		return nil, err
	}
	createdBy := actorUserID(actorID)
	var pm *domainmodel.ProviderModel
	err := s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		var err error
		if pm, err = lockOffering(ctx, r, offeringID); err != nil {
			return err
		}
		if pm.ModelCatalogID == nil {
			return conflict(ctx, "the offering has no sell price override", "6485f2eb-5e85-4205-9a6d-481fba30f93a")
		}
		m, err := loadModel(ctx, r, *pm.ModelCatalogID)
		if err != nil {
			return err
		}
		id := pm.ID
		if err := requireOpenSellVersion(ctx, r, m.ID, &id, expectedOpenVersionID); err != nil {
			return err
		}
		before, err := s.readRouting(ctx, r, m)
		if err != nil {
			return err
		}
		if err := r.Prices.CloseSell(ctx, *pm.ModelCatalogID, &id, createdBy, reason); err != nil {
			if errors.Is(err, domainmodel.ErrNoOpenVersion) {
				return conflict(ctx, "the offering has no sell price override", "23408756-b937-4208-a8f1-6abd584c96c0")
			}
			return err
		}
		repriced, err := s.mirror(ctx, r, m, createdBy, reason, mirrorScope{targets: []uint{pm.ID}}, pm.ID)
		if err != nil {
			return err
		}
		if err := s.keepRoutedBillable(ctx, r, before, repriced, "this price"); err != nil {
			return err
		}
		pm, err = loadOffering(ctx, r, offeringID)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.committed(ctx, actorID, ActionSellOverrideClose, ResourceOffering, offeringID, map[string]any{"reason": reason})
	return pm, nil
}

// SetUnlinkedOfferingPrice writes the price of an offering no model is
// linked to. Inference routes such an offering like a listed model's
// (domainmodel.RoutingCandidates) and charges its legacy price, but it has no
// sell versions (model_sell_prices needs a model): the backfill leaves an
// offering whose routing name is longer than a model id unlinked, and the
// legacy provider-model PATCH no longer writes prices. This is its price
// write, guarded as a sell-price write is:
//   - expected is the price the caller read; under the locks of every model
//     serving the offering's key (lockOffering), a price that is no longer
//     that one is the stale-version 409 and nothing is written;
//   - the price is written by mirrorOffering, the write a sell price's
//     mirror makes (manual, a legacy cost before cutover);
//   - keepRoutedBillable refuses a price that leaves the key's routed
//     offering unbillable when it was billable.
//
// An offering of a model is refused with 409: its price is that model's
// sell price or override.
func (s *Service) SetUnlinkedOfferingPrice(ctx context.Context, actorID string, offeringID uint, expected domainmodel.Pricing, expectedUpstream *string, price domainmodel.Pricing, reason string) (*domainmodel.ProviderModel, error) {
	if err := requireReason(ctx, reason); err != nil {
		return nil, err
	}
	if err := ValidatePrice(ctx, price); err != nil {
		return nil, err
	}
	createdBy := actorUserID(actorID)
	var pm *domainmodel.ProviderModel
	err := s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		var err error
		if pm, err = lockOffering(ctx, r, offeringID); err != nil {
			return err
		}
		if pm.ModelCatalogID != nil {
			return conflict(ctx, fmt.Sprintf("the offering belongs to model %d: set its price there, as the model's sell price or an override", *pm.ModelCatalogID), "c2d84f61-3a7e-4b95-8e10-5f9a6b7d2c43")
		}
		if err := requireUpstream(ctx, pm, expectedUpstream); err != nil {
			return err
		}
		if domainmodel.PricingHash(pm.Pricing.Lines) != domainmodel.PricingHash(expected.Lines) {
			return errStaleSellPrice(ctx)
		}
		before, err := s.readUnlinkedRouting(ctx, r, pm.ID)
		if err != nil {
			return err
		}
		openCosts, err := s.legacyOpenCosts(ctx, r, []uint{pm.ID})
		if err != nil {
			return err
		}
		changed, err := s.mirrorOffering(ctx, r, pm, normalizedPrice(price), openCosts[pm.ID], createdBy, reason)
		if err != nil {
			return err
		}
		if changed {
			if err := s.keepRoutedBillable(ctx, r, before, []string{pm.ModelPublicID}, "this price"); err != nil {
				return err
			}
		}
		pm, err = loadOffering(ctx, r, offeringID)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.committed(ctx, actorID, ActionOfferingPriceSet, ResourceOffering, offeringID, map[string]any{"price": price, "reason": reason})
	return pm, nil
}

// priceChangedRow returns the discovered row from the provider's "price
// changed" view, or nil when it is not in it.
func priceChangedRow(ctx context.Context, r Repos, providerID, discoveredID uint) (*domainmodel.InboxRow, error) {
	rows, err := r.Discovery.ListView(ctx, domainmodel.InboxViewPriceChanged, &providerID)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].ID == discoveredID {
			return &rows[i], nil
		}
	}
	return nil, nil
}

// openManualCostID is the id of the row's open manual cost, nil when it has
// none. A manual cost, when open, is always the cost in effect.
func openManualCostID(row *domainmodel.InboxRow) *uint {
	if row.EffectiveCost == nil || row.EffectiveCost.Source != domainmodel.CostSourceManual {
		return nil
	}
	return &row.EffectiveCost.ID
}

// SeenCosts are the cost versions a price-changed row showed when the admin
// decided. A nil id was not sent and is not checked.
type SeenCosts struct {
	SyncedCostID    *uint
	EffectiveCostID *uint
}

// matches reports whether every id sent is still the row's: the newest
// synced cost and the cost in force.
func (seen SeenCosts) matches(row *domainmodel.InboxRow) bool {
	if seen.SyncedCostID != nil && (row.NewestSyncedCost == nil || row.NewestSyncedCost.ID != *seen.SyncedCostID) {
		return false
	}
	if seen.EffectiveCostID != nil && (row.EffectiveCost == nil || row.EffectiveCost.ID != *seen.EffectiveCostID) {
		return false
	}
	return true
}

func sameUintPtr(a, b *uint) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func (s *Service) refuseBeforeCutover(ctx context.Context) error {
	if !s.costEditsAllowed() {
		return conflict(ctx, "costs are edited separately only once prices come from offerings (PRICE_SOURCE=offerings); until then cost follows the sell price", "8b10a12b-e348-4b6c-b940-bf51342117ea")
	}
	return nil
}

// AppendManualCost sets an offering's cost by hand. It is refused until
// PRICE_SOURCE=offerings.
func (s *Service) AppendManualCost(ctx context.Context, actorID string, offeringID uint, price domainmodel.Pricing, reason string) (*domainmodel.CostVersion, error) {
	if err := requireReason(ctx, reason); err != nil {
		return nil, err
	}
	if err := ValidatePrice(ctx, price); err != nil {
		return nil, err
	}
	if _, err := loadOffering(ctx, s.repos, offeringID); err != nil {
		return nil, err
	}
	if err := s.refuseBeforeCutover(ctx); err != nil {
		return nil, err
	}
	var v domainmodel.CostVersion
	err := s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		if _, err := lockOffering(ctx, r, offeringID); err != nil {
			return err
		}
		var err error
		v, err = r.Prices.AppendCost(ctx, domainmodel.CostVersion{
			ProviderModelID: offeringID, Price: normalizedPrice(price), Source: domainmodel.CostSourceManual,
			CreatedBy: actorUserID(actorID), Reason: reason,
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	s.committed(ctx, actorID, ActionCostAppend, ResourceOffering, offeringID, map[string]any{"price": price, "version_id": v.ID, "reason": reason})
	return &v, nil
}

// RevertCostToSynced closes the offering's manual cost, so the synced one
// applies. It is refused until PRICE_SOURCE=offerings.
func (s *Service) RevertCostToSynced(ctx context.Context, actorID string, offeringID uint, reason string) (*domainmodel.ProviderModel, error) {
	if err := requireReason(ctx, reason); err != nil {
		return nil, err
	}
	pm, err := loadOffering(ctx, s.repos, offeringID)
	if err != nil {
		return nil, err
	}
	if err := s.refuseBeforeCutover(ctx); err != nil {
		return nil, err
	}
	err = s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		locked, err := lockOffering(ctx, r, offeringID)
		if err != nil {
			return err
		}
		// Closing the manual cost of a routable offering whose only open
		// cost it is would leave it routable with no cost version: refused
		// (409) by the routed guard, and the close is rolled back with the
		// version kept.
		before, err := s.offeringRouting(ctx, r, locked)
		if err != nil {
			return err
		}
		if err := r.Prices.CloseCost(ctx, offeringID, domainmodel.CostSourceManual, actorUserID(actorID), reason); err != nil {
			if errors.Is(err, domainmodel.ErrNoOpenVersion) {
				return conflict(ctx, "the offering has no manual cost", "8b279558-3c79-47f2-8c6c-04529cf0b292")
			}
			return err
		}
		return s.keepRoutedBillable(ctx, r, before, []string{locked.ModelPublicID}, "reverting this cost")
	})
	if err != nil {
		return nil, err
	}
	s.committed(ctx, actorID, ActionCostRevert, ResourceOffering, offeringID, map[string]any{"reason": reason})
	return pm, nil
}

// ── discovery ───────────────────────────────────────────────────────────────

// IgnoreDiscovered hides a discovered row from the "new" view.
func (s *Service) IgnoreDiscovered(ctx context.Context, actorID string, discoveredID uint, reason string) (*domainmodel.DiscoveredModel, error) {
	if err := requireReason(ctx, reason); err != nil {
		return nil, err
	}
	var d *domainmodel.DiscoveredModel
	already := false
	err := s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		// The conditional UPDATE decides, not an earlier read: a concurrent
		// ignore waits for this one's row lock and then changes nothing.
		changed, err := r.Discovery.SetIgnored(ctx, discoveredID)
		if err != nil {
			return err
		}
		already = !changed
		d, err = loadDiscovered(ctx, r, discoveredID)
		return err
	})
	if err != nil {
		return nil, err
	}
	if already {
		// A repeat ignore changes nothing, so it writes no audit entry.
		return d, nil
	}
	s.committed(ctx, actorID, ActionDiscoveredIgnore, ResourceDiscovered, discoveredID, map[string]any{"reason": reason})
	return d, nil
}

// DecideCost answers a "price changed" row. accept closes the manual cost so
// the newly synced one applies (refused until PRICE_SOURCE=offerings, like
// any cost edit); keeping leaves the manual cost. Both record the synced
// version as seen, so the row leaves the view.
//
// Both take the offering's model lock, like every other price write, and
// re-read the row under it: when a manual cost was set or closed, or sync
// appended a newer synced cost, since the decision was read, nothing is
// written and the caller is told to reload. When the caller names the
// versions it showed (seen), they must still be the row's newest synced cost
// and cost in force, so a decision is never recorded against a version the
// admin did not see.
func (s *Service) DecideCost(ctx context.Context, actorID string, discoveredID uint, accept bool, seen SeenCosts, reason string) (*domainmodel.DiscoveredModel, error) {
	if err := requireReason(ctx, reason); err != nil {
		return nil, err
	}
	d, err := loadDiscovered(ctx, s.repos, discoveredID)
	if err != nil {
		return nil, err
	}
	row, err := priceChangedRow(ctx, s.repos, d.ProviderID, discoveredID)
	if err != nil {
		return nil, err
	}
	if row == nil || row.NewestSyncedCost == nil || row.ProviderModelID == nil {
		return nil, conflict(ctx, "there is no price change to decide on", "6687c171-ed97-46ce-bf0e-3aff4b526f24")
	}
	if accept {
		if err := s.refuseBeforeCutover(ctx); err != nil {
			return nil, err
		}
	}
	err = s.uow.Do(ctx, func(ctx context.Context, r Repos) error {
		if _, err := lockOffering(ctx, r, *row.ProviderModelID); err != nil {
			return err
		}
		cur, err := priceChangedRow(ctx, r, d.ProviderID, discoveredID)
		if err != nil {
			return err
		}
		if cur == nil || cur.NewestSyncedCost == nil || cur.ProviderModelID == nil ||
			*cur.ProviderModelID != *row.ProviderModelID ||
			cur.NewestSyncedCost.ID != row.NewestSyncedCost.ID ||
			!sameUintPtr(openManualCostID(cur), openManualCostID(row)) {
			return conflict(ctx, "the offering's prices changed since this price change was read; reload and decide again", "3f0c2a5e-8d41-4b7a-9e62-c5a1d7f40b93")
		}
		if !seen.matches(cur) {
			return conflict(ctx, "the prices changed since you looked; reload and decide again", "e7b4a2d9-16c3-4f85-9a0e-5d3c8b71f264")
		}
		if accept {
			if err := r.Prices.CloseCost(ctx, *row.ProviderModelID, domainmodel.CostSourceManual, actorUserID(actorID), reason); err != nil &&
				!errors.Is(err, domainmodel.ErrNoOpenVersion) {
				return err
			}
		}
		if err := r.Discovery.SetAcknowledgedCost(ctx, discoveredID, row.NewestSyncedCost.ID); err != nil {
			return err
		}
		d, err = loadDiscovered(ctx, r, discoveredID)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.committed(ctx, actorID, ActionCostDecision, ResourceDiscovered, discoveredID, map[string]any{
		"accept": accept, "synced_cost_version_id": row.NewestSyncedCost.ID, "reason": reason,
	})
	return d, nil
}
