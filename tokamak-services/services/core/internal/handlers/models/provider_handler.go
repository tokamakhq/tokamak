package models

import (
	"context"
	"strings"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/pricesource"
	"tokamak/core/internal/domain/routingcost"
	"tokamak/core/internal/infra/inference"
	requestmodels "tokamak/core/internal/requests/models"
	modelresponses "tokamak/core/internal/responses/model"
)

type ProviderHandler struct {
	nativeRefresh        nativeRefreshState
	providerService      *domainmodel.ProviderService
	providerModelService *domainmodel.ProviderModelService
	// modelAliasService answers "is this string an alias of a model id?" when
	// an exact lookup misses. Nil is a supported state (tests, and any caller
	// that never configured aliases): resolution then stays exact-only.
	modelAliasService *domainmodel.ModelAliasService
	inferenceProvider *inference.InferenceProvider
	// resolutions caches what a public model id resolves to, found or not
	// (domainmodel.ResolutionCache). Nil caches nothing, which is what a
	// handler built as a struct literal in a test gets.
	resolutions *domainmodel.ResolutionCache
}

func NewProviderHandler(
	providerService *domainmodel.ProviderService,
	providerModelService *domainmodel.ProviderModelService,
	modelAliasService *domainmodel.ModelAliasService,
	inferenceProvider *inference.InferenceProvider,
) *ProviderHandler {
	return &ProviderHandler{
		providerService:      providerService,
		providerModelService: providerModelService,
		modelAliasService:    modelAliasService,
		inferenceProvider:    inferenceProvider,
		resolutions:          domainmodel.NewResolutionCache(),
	}
}

// aliasTarget returns the model id behind `requested` when it is a published
// alias and not a model id of its own. Called only after an exact lookup on
// `requested` found nothing, so a real id is never shadowed by an alias.
//
// A failed lookup is returned, not read as "not an alias": an unreachable
// alias table would otherwise turn every aliased request into a 404
// "model not found" with nothing logged and no 5xx to alert on.
func (providerHandler *ProviderHandler) aliasTarget(ctx context.Context, requested string) (string, bool, error) {
	if providerHandler.modelAliasService == nil {
		return "", false, nil
	}
	target, ok, err := providerHandler.modelAliasService.Resolve(ctx, requested)
	if err != nil {
		return "", false, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to resolve model alias")
	}
	if !ok || strings.TrimSpace(target) == "" || target == requested {
		return "", false, nil
	}
	return target, true, nil
}

func (providerHandler *ProviderHandler) RegisterProvider(addProviderRequest requestmodels.AddProviderRequest, ctx context.Context) (*modelresponses.ProviderWithModelsResponse, error) {

	// Check if provider with the same vendor already exists if vendor != "custom".
	// Web search providers are exempt: the same search engine may be added
	// twice with different modes and prices (Exa auto and Exa deep).
	provider, err := providerHandler.providerService.FindProviderByVendor(ctx, addProviderRequest.Vendor)
	if err == nil && provider != nil && provider.Kind != domainmodel.ProviderCustom &&
		!domainmodel.IsWebSearchKind(provider.Kind) {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeConflict, "provider with vendor already exists", nil, "30c583bd-82f0-41c7-83ca-c2bf071cb018")
	}

	endpoints, err := addProviderRequest.GetEndpointList()
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "invalid endpoints")
	}

	active := true
	if addProviderRequest.Active != nil {
		active = *addProviderRequest.Active
	}

	result, err := providerHandler.providerService.RegisterProvider(ctx, domainmodel.RegisterProviderInput{
		Name:      addProviderRequest.Name,
		Vendor:    addProviderRequest.Vendor,
		BaseURL:   addProviderRequest.BaseURL,
		Endpoints: endpoints,
		APIKey:    addProviderRequest.APIKey,
		Metadata:  addProviderRequest.Metadata,
		Active:    active,
		Category:  domainmodel.ProviderCategory(addProviderRequest.Category),
	})
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "register provider failed")
	}

	// Only LLM providers expose /v1/models; skip sync for OCR/custom non-LLM categories.
	if result.Category != domainmodel.ProviderCategoryLLM {
		return modelresponses.BuildProviderResponseWithModels(result, nil), nil
	}
	if addProviderRequest.SelectedModelIDs != nil && len(*addProviderRequest.SelectedModelIDs) == 0 {
		return modelresponses.BuildProviderResponseWithModels(result, nil), nil
	}

	listedAt := providerHandler.providerService.ListingStart()
	models, err := providerHandler.inferenceProvider.ListModels(ctx, result)
	if err != nil {
		return nil, err
	}
	autoEnableNewModels := registerAutoEnableNewModels(addProviderRequest.AutoEnableNewModels)
	syncModels, syncErr := providerHandler.providerService.SyncProviderModelsWithSelection(ctx, result, listedAt, models, autoEnableNewModels, addProviderRequest.SelectedModelIDs)
	if syncErr != nil {
		return nil, syncErr
	}

	return modelresponses.BuildProviderResponseWithModels(result, syncModels), nil
}

// registerAutoEnableNewModels is the auto_enable_new_models a registered
// provider gets: the request's value, else off, so synced models arrive
// inactive until an admin enables them.
func registerAutoEnableNewModels(requested *bool) bool {
	if requested != nil {
		return *requested
	}
	return false
}

func (providerHandler *ProviderHandler) PreviewProviderModels(addProviderRequest requestmodels.AddProviderRequest, ctx context.Context) (*modelresponses.ProviderModelPreviewListResponse, error) {
	endpoints, err := addProviderRequest.GetEndpointList()
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "invalid endpoints")
	}

	active := true
	if addProviderRequest.Active != nil {
		active = *addProviderRequest.Active
	}

	provider, err := providerHandler.providerService.BuildTransientProvider(ctx, domainmodel.RegisterProviderInput{
		Name:      addProviderRequest.Name,
		Vendor:    addProviderRequest.Vendor,
		BaseURL:   addProviderRequest.BaseURL,
		Endpoints: endpoints,
		APIKey:    addProviderRequest.APIKey,
		Metadata:  addProviderRequest.Metadata,
		Active:    active,
		Category:  domainmodel.ProviderCategory(addProviderRequest.Category),
	})
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "build provider preview failed")
	}

	if provider.Category != domainmodel.ProviderCategoryLLM {
		response := modelresponses.BuildProviderModelPreviewListResponse(nil)
		return &response, nil
	}

	models, err := providerHandler.inferenceProvider.ListModelsWithAPIKey(ctx, provider, addProviderRequest.APIKey)
	if err != nil {
		return nil, err
	}

	previews, err := providerHandler.providerService.PreviewProviderModels(ctx, provider, models)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "preview provider models failed")
	}

	response := modelresponses.BuildProviderModelPreviewListResponse(previews)
	return &response, nil
}

func (providerHandler *ProviderHandler) PreviewProviderModelsForProvider(ctx context.Context, publicID string) (*modelresponses.ProviderModelPreviewListResponse, error) {
	if strings.TrimSpace(publicID) == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "provider public ID is required", nil, "3ed336d0-d091-4f59-9459-c4624fd114c8")
	}

	provider, err := providerHandler.providerService.FindByPublicID(ctx, publicID)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to find provider")
	}
	if provider == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "provider not found", nil, "046b00df-a534-4b96-8a82-156dc85d27f6")
	}

	if provider.Category != domainmodel.ProviderCategoryLLM {
		response := modelresponses.BuildProviderModelPreviewListResponse(nil)
		return &response, nil
	}

	models, err := providerHandler.inferenceProvider.ListModels(ctx, provider)
	if err != nil {
		return nil, err
	}

	previews, err := providerHandler.providerService.PreviewProviderModels(ctx, provider, models)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "preview provider models failed")
	}

	response := modelresponses.BuildProviderModelPreviewListResponse(previews)
	return &response, nil
}

func (providerHandler *ProviderHandler) SyncProviderModels(ctx context.Context, publicID string, req requestmodels.SyncProviderModelsRequest) (*modelresponses.SyncProviderModelsResponse, error) {
	if strings.TrimSpace(publicID) == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "provider public ID is required", nil, "40e20d4f-13f2-47c3-a365-22c665676b14")
	}

	provider, err := providerHandler.providerService.FindByPublicID(ctx, publicID)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to find provider")
	}
	if provider == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "provider not found", nil, "7c27e3b5-67b9-4dc1-99f9-8f7d78162b31")
	}
	if provider.Category != domainmodel.ProviderCategoryLLM {
		return &modelresponses.SyncProviderModelsResponse{
			SyncedModelsCount:     0,
			DiscoveredModelsCount: 0,
			SelectedModelsCount:   0,
			Message:               "provider category does not support model sync",
		}, nil
	}

	listedAt := providerHandler.providerService.ListingStart()
	models, err := providerHandler.inferenceProvider.ListModels(ctx, provider)
	if err != nil {
		return nil, err
	}

	autoEnableNewModels := false
	if req.AutoEnableNewModels != nil {
		autoEnableNewModels = *req.AutoEnableNewModels
	}
	syncModels, syncErr := providerHandler.providerService.SyncProviderModelsWithSelection(ctx, provider, listedAt, models, autoEnableNewModels, req.SelectedModelIDs)
	if syncErr != nil {
		return nil, syncErr
	}

	selectedCount := len(models)
	if req.SelectedModelIDs != nil {
		selectedCount = len(*req.SelectedModelIDs)
	}
	return &modelresponses.SyncProviderModelsResponse{
		SyncedModelsCount:     len(syncModels),
		DiscoveredModelsCount: len(models),
		SelectedModelsCount:   selectedCount,
	}, nil
}

func (providerHandler *ProviderHandler) GetAllProviders(ctx context.Context, filter domainmodel.ProviderFilter) ([]modelresponses.ProviderWithModelCountResponse, error) {
	providers, err := providerHandler.providerService.FindProviders(ctx, filter)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to get providers")
	}

	if len(providers) == 0 {
		return []modelresponses.ProviderWithModelCountResponse{}, nil
	}

	providerIDs := make([]uint, len(providers))
	for i, provider := range providers {
		providerIDs[i] = provider.ID
	}

	modelCounts, err := providerHandler.providerModelService.FindModelCountsByProviderIDs(ctx, providerIDs)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to get model counts")
	}

	activeModelCounts, err := providerHandler.providerModelService.FindActiveModelCountsByProviderIDs(ctx, providerIDs)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to get active model counts")
	}

	result := make([]modelresponses.ProviderWithModelCountResponse, 0, len(providers))
	for _, provider := range providers {
		modelCount := modelCounts[provider.ID]
		activeModelCount := activeModelCounts[provider.ID]
		result = append(result, modelresponses.BuildProviderWithModelCountResponse(provider, modelCount, activeModelCount))
	}

	return result, nil
}

func (providerHandler *ProviderHandler) GetProviderByPublicID(ctx context.Context, publicID string) (*modelresponses.ProviderResponse, error) {
	if strings.TrimSpace(publicID) == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "provider public ID is required", nil, "d5d9dc70-4dd1-4063-b0be-990d69ee7086")
	}

	provider, err := providerHandler.providerService.FindByPublicID(ctx, publicID)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to find provider")
	}
	if provider == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "provider not found", nil, "97728060-34f7-4451-8b9a-5df38ac3364f")
	}

	response := modelresponses.BuildProviderResponse(provider)
	return &response, nil
}

// keepServableProviderModels drops candidates whose parent provider cannot
// actually serve a request: inactive, soft-deleted, or missing.
//
// FindActiveByModelKey / FindActiveByProviderOriginalModelID filter on
// provider_models.active ONLY — they never look at the parent provider. That
// gap is not theoretical: the schema seeds a deliberately INACTIVE
// "Tokamak (in-house)" provider carrying an active provider_models row for
// tokamak-1-preview purely so the cost calculator has an admin-editable
// pricing source. It has no base_url and no endpoints. Because
// routingcost.Select prefers the candidate with the lowest known price, and the
// pricing stub is the only candidate WITH a price, it used to win every
// selection for that model — producing "provider has no endpoints configured"
// while /v1/models happily advertised the live provider (that listing goes
// through BuildAccessibleProviderModels, which does filter on active
// providers). Listing and routing must agree.
//
// Returns the survivors plus the providers it resolved, so callers do not have
// to look the winner up a second time.
func (providerHandler *ProviderHandler) keepServableProviderModels(
	ctx context.Context,
	providerModels []*domainmodel.ProviderModel,
) ([]*domainmodel.ProviderModel, map[uint]*domainmodel.Provider, error) {
	if len(providerModels) == 0 {
		return nil, nil, nil
	}

	ids := make([]uint, 0, len(providerModels))
	seen := make(map[uint]struct{}, len(providerModels))
	for _, pm := range providerModels {
		if pm == nil {
			continue
		}
		if _, dup := seen[pm.ProviderID]; dup {
			continue
		}
		seen[pm.ProviderID] = struct{}{}
		ids = append(ids, pm.ProviderID)
	}

	providers, err := providerHandler.providerService.GetByIDs(ctx, ids)
	if err != nil {
		return nil, nil, err
	}

	return filterServableProviderModels(providerModels, providers), providers, nil
}

// filterServableProviderModels is the pure decision half of
// keepServableProviderModels, split out so it can be unit-tested without a
// ProviderService. Keeps only models whose provider was resolved and is
// active: domainmodel.ServableRows, the rule bring your own key's list price
// shares.
func filterServableProviderModels(
	providerModels []*domainmodel.ProviderModel,
	providers map[uint]*domainmodel.Provider,
) []*domainmodel.ProviderModel {
	return domainmodel.ServableRows(providerModels, providers)
}

func (providerHandler *ProviderHandler) SelectProviderModelForModelPublicID(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	if strings.TrimSpace(modelPublicID) == "" {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "model key is required", nil, "abeb247f-ef80-44bf-921b-6e2c92ffca73")
	}
	res, err := providerHandler.resolveCandidates(ctx, modelPublicID, false)
	if err != nil {
		return nil, nil, err
	}
	return selectFromResolution(ctx, res, "caa8476d-1b95-42a7-a96b-18b0c11b2f64", "265747b1-0aee-4a99-863e-99a7af8ada5e")
}

// SelectProviderModelAtLegacyPrices is SelectProviderModelForModelPublicID
// as PRICE_SOURCE=legacy selects, in EVERY mode: routingcost.Select over
// the servable rows at provider_models.pricing, with no offering price read
// and no route order. Realtime (WebSocket and WebRTC sessions, their
// re-attachment and input transcription, and speech, which runs on a
// realtime session) stays on legacy pricing until its own cutover
// (decision D-6a2): under offerings the catalog admin mirror keeps that
// column at each offering's current sell price (its override, else the
// model default), so realtime charges the sell price of the offering the
// legacy selection picks.
func (providerHandler *ProviderHandler) SelectProviderModelAtLegacyPrices(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	if strings.TrimSpace(modelPublicID) == "" {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "model key is required", nil, "abeb247f-ef80-44bf-921b-6e2c92ffca73")
	}
	res, err := providerHandler.resolveCandidates(ctx, modelPublicID, false)
	if err != nil {
		return nil, nil, err
	}
	return pickFromResolution(ctx, res, legacySelect, "caa8476d-1b95-42a7-a96b-18b0c11b2f64", "265747b1-0aee-4a99-863e-99a7af8ada5e")
}

// legacySelect is routingcost.Select as a pick: what PRICE_SOURCE=legacy
// selects, no price read.
func legacySelect(ctx context.Context, candidates []*domainmodel.ProviderModel) (*domainmodel.ProviderModel, error) {
	return routingcost.Select(ctx, candidates), nil
}

// ModelResolvable reports whether a public model id resolves to at least one
// servable candidate, through the same cache and per-request memo the Select
// methods read. The model gate calls it before traffic-guard; a later Select
// for the same id in the same request then answers from the memo.
func (providerHandler *ProviderHandler) ModelResolvable(ctx context.Context, modelPublicID string, includeInactive bool) (bool, error) {
	if strings.TrimSpace(modelPublicID) == "" {
		return false, nil
	}
	res, err := providerHandler.resolveCandidates(ctx, modelPublicID, includeInactive)
	if err != nil {
		return false, err
	}
	return res.Found(), nil
}

// resolveCandidates is the cached half of public-id resolution: the servable
// candidates after alias resolution, or which kind of miss it was, before
// routingcost.Select (B2, B15). Order of reads: this request's memo, then the
// process-wide cache, then the database. A failed lookup is returned and never
// cached, so the next request asks again.
//
// The key is the trimmed lookup string plus includeInactive. The two
// finders already trim, so "  x " and "x" are one resolution.
func (providerHandler *ProviderHandler) resolveCandidates(ctx context.Context, modelPublicID string, includeInactive bool) (domainmodel.Resolution, error) {
	key := strings.TrimSpace(modelPublicID)
	if res, ok := domainmodel.MemoizedResolution(ctx, key, includeInactive); ok {
		return res, nil
	}
	if res, ok := providerHandler.resolutions.Get(key, includeInactive); ok {
		domainmodel.MemoizeResolution(ctx, key, includeInactive, res)
		return res, nil
	}
	// Read BEFORE the lookups: a catalog write that lands while they run moves
	// the version on, and Put then refuses to store what may be stale.
	version := domainmodel.CatalogVersion()
	res, err := providerHandler.lookupCandidates(ctx, key, includeInactive)
	if err != nil {
		return domainmodel.Resolution{}, err
	}
	providerHandler.resolutions.Put(key, includeInactive, version, res)
	domainmodel.MemoizeResolution(ctx, key, includeInactive, res)
	return res, nil
}

// lookupCandidates reads the catalog: the exact id, then an alias on a miss,
// then (inference only) for an id without a vendor namespace the one catalog
// id carrying it under one, then the servable filter. includeInactive
// selects FindByModelKey (inactive provider MODELS allowed) over
// FindActiveByModelKey; an inactive PROVIDER never serves either way. Only
// the model router's policy catalog check asks for inactive rows; every
// inference route resolves active ones.
func (providerHandler *ProviderHandler) lookupCandidates(ctx context.Context, modelPublicID string, includeInactive bool) (domainmodel.Resolution, error) {
	find := providerHandler.providerModelService.FindActiveByModelKey
	if includeInactive {
		find = providerHandler.providerModelService.FindByModelKey
	}
	providerModels, err := find(ctx, modelPublicID)
	if err != nil {
		return domainmodel.Resolution{}, err
	}

	// The exact id wins; an alias is consulted only when nothing carries the
	// requested spelling. The rows returned are the TARGET's, so everything
	// downstream (pricing, usage, limits) sees the real model_public_id.
	aliased := false
	if len(providerModels) == 0 {
		target, ok, aliasErr := providerHandler.aliasTarget(ctx, modelPublicID)
		if aliasErr != nil {
			return domainmodel.Resolution{}, aliasErr
		}
		if ok {
			aliased = true
			providerModels, err = find(ctx, target)
			if err != nil {
				return domainmodel.Resolution{}, err
			}
		}
	}
	// The bare step serves clients with a built-in model list, so inference
	// only. The policy catalog check (includeInactive) validates ids a routing
	// policy then stores as written; it must name a catalog id, not a bare one
	// a later sync could make ambiguous. A published alias is the admin's
	// answer for its spelling: when its target cannot serve, the request
	// misses rather than reaching another vendor's model of that name.
	if len(providerModels) == 0 && !includeInactive && !aliased {
		return providerHandler.lookupBareCandidates(ctx, modelPublicID)
	}
	if len(providerModels) == 0 {
		return domainmodel.Resolution{Miss: domainmodel.ResolutionNoModel}, nil
	}

	// Drop candidates whose parent provider cannot serve (see
	// keepServableProviderModels) BEFORE ranking, so a cheaper-but-dead
	// provider cannot win the selection.
	providerModels, providers, err := providerHandler.keepServableProviderModels(ctx, providerModels)
	if err != nil {
		return domainmodel.Resolution{}, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to resolve provider details")
	}
	if len(providerModels) == 0 {
		return domainmodel.Resolution{Miss: domainmodel.ResolutionNoActiveProvider}, nil
	}
	return domainmodel.Resolution{Miss: domainmodel.ResolutionFound, Candidates: providerModels, Providers: providers}, nil
}

// lookupBareCandidates is the last step, for an id no model or alias carries:
// a bare id ("gpt-6-astra", which the Codex app's built-in picker sends)
// resolves to the one catalog id carrying it under a vendor namespace
// ("openai/gpt-6-astra"). Vendors are counted AFTER the servable filter, so
// a duplicate under a disabled or deleted provider never hides the model
// that can serve; two servable vendors stay a miss, never a guess. Like an
// alias it returns the target's own rows.
func (providerHandler *ProviderHandler) lookupBareCandidates(ctx context.Context, requested string) (domainmodel.Resolution, error) {
	rows, err := providerHandler.providerModelService.FindByBareModelKey(ctx, requested)
	if err != nil {
		return domainmodel.Resolution{}, err
	}
	if len(rows) == 0 {
		return domainmodel.Resolution{Miss: domainmodel.ResolutionNoModel}, nil
	}
	servable, providers, err := providerHandler.keepServableProviderModels(ctx, rows)
	if err != nil {
		return domainmodel.Resolution{}, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to resolve provider details")
	}
	if _, ok := domainmodel.SingleModelPublicID(servable); ok {
		return domainmodel.Resolution{Miss: domainmodel.ResolutionFound, Candidates: servable, Providers: providers}, nil
	}
	// One id with no provider left answers as that id would.
	if _, ok := domainmodel.SingleModelPublicID(rows); ok && len(servable) == 0 {
		return domainmodel.Resolution{Miss: domainmodel.ResolutionNoActiveProvider}, nil
	}
	return domainmodel.Resolution{Miss: domainmodel.ResolutionNoModel}, nil
}

// selectFromResolution turns a resolution into the (model, provider) pair,
// with the same 404s the uncached path answered: noModelUUID when nothing
// carries the id, noProviderUUID when nothing servable does.
//
// Selection runs per request (it reads this request's units and records its
// decision). The winner and its provider are returned as COPIES: the cached
// values are shared across requests, and a caller that set a field on what it
// was handed must not change the next request's answer.
func selectFromResolution(ctx context.Context, res domainmodel.Resolution, noModelUUID, noProviderUUID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	return pickFromResolution(ctx, res, selectPriced, noModelUUID, noProviderUUID)
}

// pickFromResolution is selectFromResolution with the pick passed in.
func pickFromResolution(ctx context.Context, res domainmodel.Resolution, pick func(context.Context, []*domainmodel.ProviderModel) (*domainmodel.ProviderModel, error), noModelUUID, noProviderUUID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	switch {
	case res.Miss == domainmodel.ResolutionNoModel:
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "model not found in accessible providers", nil, noModelUUID)
	case res.Miss == domainmodel.ResolutionNoActiveProvider || len(res.Candidates) == 0:
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "model has no active provider", nil, noProviderUUID)
	}

	selectedProviderModel, err := pick(ctx, res.Candidates)
	if err != nil {
		return nil, nil, err
	}
	if selectedProviderModel == nil {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "no valid provider found for model", nil, noProviderUUID)
	}
	selected := *selectedProviderModel
	var provider *domainmodel.Provider
	if p := res.Providers[selected.ProviderID]; p != nil {
		copied := *p
		provider = &copied
	}
	return &selected, provider, nil
}

// offeringDisplayRows are the rows /v1/models lists a model from. Until PRICE_SOURCE=offerings they are rows, which MergeModels reduces
// to one per model by their legacy price. From then on each model key's
// eligible rows go through the process's selector
// (pricesource.Source.SelectEach: the admins' route order, one price read
// for every key in the response), and the one row it
// would serve the model from is listed, priced at its sell version, so the
// list shows what a request is charged, not provider_models.pricing. A
// price read failure is returned.
func offeringDisplayRows(ctx context.Context, rows []*domainmodel.ProviderModel) ([]*domainmodel.ProviderModel, error) {
	src := pricesource.Current()
	if !src.Authoritative() {
		return rows, nil
	}
	order := []string{}
	byKey := map[string][]*domainmodel.ProviderModel{}
	for _, pm := range rows {
		if pm == nil || !pm.Eligible() {
			continue
		}
		key := strings.ToLower(pm.ModelPublicID)
		if _, ok := byKey[key]; !ok {
			order = append(order, key)
		}
		byKey[key] = append(byKey[key], pm)
	}
	groups := make([][]*domainmodel.ProviderModel, 0, len(order))
	for _, key := range order {
		groups = append(groups, byKey[key])
	}
	// One price read for every key in the response.
	// Detached: listing a model routes no request.
	selected, err := src.SelectEach(routingcost.Detached(ctx), groups)
	if err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeInternal, "failed to read the offering prices", err, "4d8a2f61-c3e9-4b57-a0d2-96f1e7b34c08")
	}
	out := make([]*domainmodel.ProviderModel, 0, len(order))
	for _, pm := range selected {
		if pm != nil {
			out = append(out, pm)
		}
	}
	return out, nil
}

// offeringProviderRows are the rows the X-PROVIDER-DATA variant of
// /v1/models lists, one per provider model, in the same response shape.
// Until PRICE_SOURCE=offerings they are rows; from then on each row is a
// copy priced at ITS OWN resolved sell version (pricesource.Source
// .Annotate: empty when it has none), never at provider_models.pricing nor
// at another offering's price. A price read failure
// is returned.
func offeringProviderRows(ctx context.Context, rows []*domainmodel.ProviderModel) ([]*domainmodel.ProviderModel, error) {
	src := pricesource.Current()
	if !src.Authoritative() {
		return rows, nil
	}
	priced, err := src.Annotate(ctx, rows)
	if err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeInternal, "failed to read the offering prices", err, "6f0e2b94-1d7a-4c35-8e9b-a2c4d71f5e03")
	}
	return priced, nil
}

// ProviderModelByID reads an offering and its provider by id, whatever
// their state, with NO selection and NO price read: what a realtime call
// recorded on the offering it was created on needs to hang up or re-attach
// to the same offering, whatever the routing (or the price source) would
// pick now. Copies, like every selection.
func (providerHandler *ProviderHandler) ProviderModelByID(ctx context.Context, id uint) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	pm, err := providerHandler.providerModelService.FindByID(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if pm == nil {
		return nil, nil, nil
	}
	p, err := providerHandler.providerService.GetByID(ctx, pm.ProviderID)
	if err != nil {
		return nil, nil, err
	}
	row := *pm
	if p == nil {
		return &row, nil, nil
	}
	provider := *p
	return &row, &provider, nil
}

// CallProviderForModelKey is the provider a realtime call recorded before
// the offering ids were kept was most likely created on: the key's rows
// (inactive provider models included, an inactive provider never) picked
// by the legacy selection (routingcost.LegacySelect), which is what
// created such a call. It reads NO offering price and goes through no
// price source, so ending an old call works the same in every
// PRICE_SOURCE mode, an unpriced or unreadable offering included. Nil when nothing serves the key.
func (providerHandler *ProviderHandler) CallProviderForModelKey(ctx context.Context, modelPublicID string) (*domainmodel.Provider, error) {
	res, err := providerHandler.resolveCandidates(ctx, modelPublicID, true)
	if err != nil {
		return nil, err
	}
	pm := routingcost.LegacySelect(res.Candidates)
	if pm == nil {
		return nil, nil
	}
	p := res.Providers[pm.ProviderID]
	if p == nil {
		return nil, nil
	}
	provider := *p
	return &provider, nil
}

// selectPriced picks the offering a request is routed to through the
// process's price source (pricesource.Current): the legacy selection, or,
// with PRICE_SOURCE=offerings, the admins' route order, the winner carrying
// its offering prices for admission and the usage row. An offering
// price that cannot be read is a retryable error: the request cannot be
// priced.
func selectPriced(ctx context.Context, candidates []*domainmodel.ProviderModel) (*domainmodel.ProviderModel, error) {
	pm, err := pricesource.Current().Select(ctx, candidates)
	if err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeInternal, "failed to read the offering prices", err, "2bf1e00c-5210-4222-85ef-a2d2e287e9be")
	}
	return pm, nil
}

func (providerHandler *ProviderHandler) SelectProviderModelForProviderOriginalModelID(ctx context.Context, modelID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	if strings.TrimSpace(modelID) == "" {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "provider original model id is required", nil, "d4d3a5a9-9cb2-4c28-8d1c-5ce0b5b0e02c")
	}

	providerModels, err := providerHandler.providerModelService.FindActiveByProviderOriginalModelID(ctx, modelID)
	if err != nil {
		return nil, nil, err
	}

	if len(providerModels) == 0 {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "model not found in accessible providers", nil, "7ad98cc6-2d1d-4ed6-9e1b-7b74855958ee")
	}

	// Drop candidates whose parent provider cannot serve (see
	// keepServableProviderModels) BEFORE ranking, so a cheaper-but-dead
	// provider cannot win the selection.
	providerModels, providers, err := providerHandler.keepServableProviderModels(ctx, providerModels)
	if err != nil {
		return nil, nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to resolve provider details")
	}
	if len(providerModels) == 0 {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "model has no active provider", nil, "ca2e22b9-7c5b-42f6-a8b7-22b9c6a533a2")
	}

	selectedProviderModel, err := selectPriced(ctx, providerModels)
	if err != nil {
		return nil, nil, err
	}
	if selectedProviderModel == nil {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "no valid provider found for model", nil, "ca2e22b9-7c5b-42f6-a8b7-22b9c6a533a2")
	}

	// Already resolved above; no second lookup.
	selectedProvider := providers[selectedProviderModel.ProviderID]
	return selectedProviderModel, selectedProvider, nil
}

func (providerHandler *ProviderHandler) SelectProviderModelForModelPublicIDIncludingInactive(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	if strings.TrimSpace(modelPublicID) == "" {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "model key is required", nil, "0eb0c36b-5c68-4a03-9ab5-acde7c967713")
	}
	// Same alias fallback and servable filter as
	// SelectProviderModelForModelPublicID. "IncludingInactive" refers to the
	// provider_MODEL being inactive; an inactive or deleted PROVIDER still
	// cannot serve.
	res, err := providerHandler.resolveCandidates(ctx, modelPublicID, true)
	if err != nil {
		return nil, nil, err
	}
	// It answers whether a model key is known (policy validation, the JEV
	// classifier's catalog check), not which offering serves: the legacy
	// pick, with NO price read and no serving eligibility, in every
	// PRICE_SOURCE mode, so a model with only inactive offerings is known as
	// in legacy.
	return pickFromResolution(ctx, res, legacyPick, "1c8f485c-78b0-4a79-9605-213e96c4ef7a", "2d66c2d4-49ef-4f7d-9136-c27f2a1f6d5f")
}

// legacyPick is routingcost.LegacySelect as a pick: no price read.
func legacyPick(_ context.Context, candidates []*domainmodel.ProviderModel) (*domainmodel.ProviderModel, error) {
	return routingcost.LegacySelect(candidates), nil
}

func (providerHandler *ProviderHandler) SelectProviderModelForProviderOriginalModelIDIncludingInactive(ctx context.Context, modelID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	if strings.TrimSpace(modelID) == "" {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "provider original model id is required", nil, "19c1e63f-0b61-45d5-900b-5dbf2a4950aa")
	}

	providerModels, err := providerHandler.providerModelService.FindByProviderOriginalModelID(ctx, modelID)
	if err != nil {
		return nil, nil, err
	}

	if len(providerModels) == 0 {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "model not found in accessible providers", nil, "83c1c7d6-c9a1-43b0-85b4-e21ef46e33b5")
	}

	// "IncludingInactive" refers to the provider_MODEL being inactive — an
	// inactive or deleted PROVIDER still cannot serve, so filter it out here
	// too (see keepServableProviderModels).
	providerModels, providers, err := providerHandler.keepServableProviderModels(ctx, providerModels)
	if err != nil {
		return nil, nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to resolve provider details")
	}
	if len(providerModels) == 0 {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "model has no active provider", nil, "98af855f-2d3f-47ba-bc8f-5e4d1d45d0a6")
	}

	selectedProviderModel, err := selectPriced(ctx, providerModels)
	if err != nil {
		return nil, nil, err
	}
	if selectedProviderModel == nil {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "no valid provider found for model", nil, "98af855f-2d3f-47ba-bc8f-5e4d1d45d0a6")
	}

	selectedProvider := providers[selectedProviderModel.ProviderID]
	return selectedProviderModel, selectedProvider, nil
}

func (h *ProviderHandler) UpdateProvider(
	ctx context.Context,
	publicID string,
	req requestmodels.UpdateProviderRequest,
) (*modelresponses.ProviderResponse, error) {
	if publicID == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "provider public ID is required", nil, "140e34cf-ed9f-4008-9d9b-c3e7b9d183b8")
	}

	provider, err := h.providerService.FindByPublicID(ctx, publicID)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to find provider")
	}
	if provider == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "provider not found", nil, "0d77a312-f914-492d-8dbc-7f1ba9d14da9")
	}

	endpoints, provided, err := req.GetEndpointList()
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "invalid endpoints")
	}

	updateInput := domainmodel.UpdateProviderInput{
		Name:    req.Name,
		BaseURL: req.BaseURL,
		Endpoints: func() *domainmodel.EndpointList {
			if provided {
				return &endpoints
			}
			return nil
		}(),
		APIKey:   req.APIKey,
		Metadata: req.Metadata,
		Active:   req.Active,
	}

	updatedProvider, err := h.providerService.UpdateProvider(ctx, provider, updateInput)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to update provider")
	}

	response := modelresponses.BuildProviderResponse(updatedProvider)
	return &response, nil
}

// GetModelCatalogByID returns catalog details (used to apply default parameters).
func (providerHandler *ProviderHandler) GetModelCatalogByID(ctx context.Context, id uint) (*domainmodel.ModelCatalog, error) {
	return providerHandler.providerModelService.FindCatalogByID(ctx, id)
}

// GetProviderModelByID returns a provider model and its provider by internal ID.
// This is used for instruct model fallback when enable_thinking=false.
func (providerHandler *ProviderHandler) GetProviderModelByID(ctx context.Context, id uint) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	providerModel, err := providerHandler.providerModelService.FindByID(ctx, id)
	if err != nil {
		return nil, nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to find provider model")
	}
	if providerModel == nil {
		return nil, nil, nil
	}

	provider, err := providerHandler.providerService.GetByID(ctx, providerModel.ProviderID)
	if err != nil {
		return nil, nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to get provider")
	}

	return providerModel, provider, nil
}

func (h *ProviderHandler) DeleteProvider(ctx context.Context, publicID string) error {
	if strings.TrimSpace(publicID) == "" {
		return platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "provider public ID is required", nil, "0c3f68da-0aa4-4a7c-9cec-c22d47c86f8b")
	}

	if err := h.providerService.DeleteProviderByPublicID(ctx, publicID); err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to delete provider")
	}

	return nil
}
