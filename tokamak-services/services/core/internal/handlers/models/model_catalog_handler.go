package models

import (
	"context"

	"tokamak/contract/utils/platformerrors"
	"tokamak/contract/utils/ptr"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
	requestmodels "tokamak/core/internal/requests/models"
	modelresponses "tokamak/core/internal/responses/model"
)

type ModelCatalogHandler struct {
	modelCatalogService  *domainmodel.ModelCatalogService
	providerModelService *domainmodel.ProviderModelService
	providerService      *domainmodel.ProviderService
}

func NewModelCatalogHandler(
	modelCatalogService *domainmodel.ModelCatalogService,
	providerModelService *domainmodel.ProviderModelService,
	providerService *domainmodel.ProviderService,
) *ModelCatalogHandler {
	return &ModelCatalogHandler{
		modelCatalogService:  modelCatalogService,
		providerModelService: providerModelService,
		providerService:      providerService,
	}
}

func (h *ModelCatalogHandler) GetCatalog(ctx context.Context, publicID string) (*modelresponses.ModelCatalogResponse, error) {
	catalog, err := h.findCatalog(ctx, publicID)
	if err != nil {
		return nil, err
	}
	response := modelresponses.BuildModelCatalogResponse(catalog)
	return &response, nil
}

// GetCatalogForClient is GetCatalog for the client-facing catalog route.
//
// It answers only for a catalog /v1/models would list: the catalog is active
// and at least one active model row under an active provider serves it. Any
// other catalog is 404, so an inactive, deleted or unserved model is not
// described to clients here either.
//
// A catalog row with no context window of its own answers with the window of
// those serving rows. A provider whose /v1/models lists ids only (Jan Router's
// carries no limits) leaves every synced catalog without one while its model
// rows carry the real window, and clients read this endpoint first —
// tokamak-cli did, and pinned its 200k built-in for 1M models. The admin route
// keeps GetCatalog, so the console shows and edits what is actually stored,
// inactive catalogs included.
func (h *ModelCatalogHandler) GetCatalogForClient(ctx context.Context, publicID string) (*modelresponses.ModelCatalogResponse, error) {
	catalog, err := h.findCatalog(ctx, publicID)
	if err != nil {
		return nil, err
	}
	if catalog == nil || (catalog.Active != nil && !*catalog.Active) {
		return nil, catalogNotListed(ctx)
	}
	served, err := h.servingRows(ctx, catalog.ID)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to check which models serve the catalog")
	}
	if len(served) == 0 {
		return nil, catalogNotListed(ctx)
	}
	response := modelresponses.BuildModelCatalogResponse(catalog)
	if response.ContextLength == nil || *response.ContextLength <= 0 {
		if window := smallestContextLength(served); window > 0 {
			response.ContextLength = &window
		}
	}
	return &response, nil
}

func catalogNotListed(ctx context.Context) error {
	return platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound,
		"model catalog not found", nil, "5b0f3c1e-8d6a-4e2f-9c47-1a3e6d8b2f90")
}

func (h *ModelCatalogHandler) findCatalog(ctx context.Context, publicID string) (*domainmodel.ModelCatalog, error) {
	if publicID == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "model catalog public ID is required", nil, "c9076125-ba1b-496d-b55f-c1711af98eaa")
	}
	catalog, err := h.modelCatalogService.FindByPublicID(ctx, publicID)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to get model catalog")
	}
	return catalog, nil
}

// servingRows are the catalog's model rows /v1/models lists: active, and under
// a provider that is itself active and not deleted.
//
// A failed lookup is an error, not an empty answer: it decides whether the
// catalog may be shown at all, so guessing either way is wrong.
func (h *ModelCatalogHandler) servingRows(ctx context.Context, catalogID uint) ([]*domainmodel.ProviderModel, error) {
	if h.providerModelService == nil || h.providerService == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeInternal,
			"model catalog handler is not wired with the provider and provider-model services", nil,
			"0f6d2a8b-3c1e-4b7a-9e5d-6c2f8a1b4d73")
	}
	if catalogID == 0 {
		return nil, nil
	}
	rows, err := h.providerModelService.FindByFilter(ctx, domainmodel.ProviderModelFilter{
		ModelCatalogID: &catalogID,
		Active:         ptr.ToBool(true),
	})
	if err != nil {
		return nil, err
	}
	providerIDs := make([]uint, 0, len(rows))
	for _, pm := range rows {
		if pm != nil {
			providerIDs = append(providerIDs, pm.ProviderID)
		}
	}
	providers, err := h.providerService.GetByIDs(ctx, providerIDs)
	if err != nil {
		return nil, err
	}
	return filterServableProviderModels(rows, providers), nil
}

// smallestContextLength is the smallest context window the rows declare, 0
// when none does. The smallest, because a client told the larger of two
// windows would overflow the provider with the smaller one; the auto-model
// listing takes the same minimum.
func smallestContextLength(rows []*domainmodel.ProviderModel) int {
	window := 0
	for _, pm := range rows {
		if pm == nil || pm.TokenLimits == nil {
			continue
		}
		if c := pm.TokenLimits.ContextLength; c > 0 && (window == 0 || c < window) {
			window = c
		}
	}
	return window
}

func (h *ModelCatalogHandler) UpdateCatalog(
	ctx context.Context,
	publicID string,
	req requestmodels.UpdateModelCatalogRequest,
) (*modelresponses.ModelCatalogResponse, error) {
	if publicID == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "model catalog public ID is required", nil, "b371fe0d-7c3e-41b2-b98f-fb7b2b6cf54a")
	}

	catalog, err := h.modelCatalogService.FindByPublicID(ctx, publicID)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to get model catalog")
	}
	// Activation goes through the Models area's lifecycle; an active
	// value equal to the model's is accepted and ignored.
	if req.Active != nil && *req.Active != (catalog.Active == nil || *catalog.Active) {
		return nil, errUseModelsArea(ctx, "a model's activation", "6d2032f5-0284-4287-b78d-0f600a8be8a9")
	}

	// Only the columns this endpoint may still change are written, so the
	// active flag of the read above never undoes a lifecycle change that
	// lands in between.
	var columns []string
	if req.SupportedParameters != nil {
		catalog.SupportedParameters = *req.SupportedParameters
		columns = append(columns, domainmodel.ModelCatalogColumnSupportedParameters)
	}
	if req.Architecture != nil {
		catalog.Architecture = *req.Architecture
		columns = append(columns, domainmodel.ModelCatalogColumnArchitecture)
	}
	if req.Tags != nil {
		catalog.Tags = *req.Tags
		columns = append(columns, domainmodel.ModelCatalogColumnTags)
	}
	if req.Notes != nil {
		catalog.Notes = req.Notes
		columns = append(columns, domainmodel.ModelCatalogColumnNotes)
	}
	if req.Description != nil {
		catalog.Description = req.Description
		columns = append(columns, domainmodel.ModelCatalogColumnDescription)
	}
	if req.IsModerated != nil {
		catalog.IsModerated = req.IsModerated
		columns = append(columns, domainmodel.ModelCatalogColumnIsModerated)
	}
	if req.Extras != nil {
		catalog.Extras = *req.Extras
		columns = append(columns, domainmodel.ModelCatalogColumnExtras)
	}
	if req.Experimental != nil {
		catalog.Experimental = *req.Experimental
		columns = append(columns, domainmodel.ModelCatalogColumnExperimental)
	}
	if req.RequiresFeatureFlag != nil {
		catalog.RequiresFeatureFlag = req.RequiresFeatureFlag
		columns = append(columns, domainmodel.ModelCatalogColumnRequiresFeatureFlag)
	}
	if req.SupportsImages != nil {
		catalog.SupportsImages = *req.SupportsImages
		columns = append(columns, domainmodel.ModelCatalogColumnSupportsImages)
	}
	if req.SupportsEmbeddings != nil {
		catalog.SupportsEmbeddings = *req.SupportsEmbeddings
		columns = append(columns, domainmodel.ModelCatalogColumnSupportsEmbeddings)
	}
	if req.SupportsReasoning != nil {
		catalog.SupportsReasoning = *req.SupportsReasoning
		columns = append(columns, domainmodel.ModelCatalogColumnSupportsReasoning)
	}
	if req.SupportsInstruct != nil {
		catalog.SupportsInstruct = *req.SupportsInstruct
		columns = append(columns, domainmodel.ModelCatalogColumnSupportsInstruct)
	}
	if req.SupportsAudio != nil {
		catalog.SupportsAudio = *req.SupportsAudio
		columns = append(columns, domainmodel.ModelCatalogColumnSupportsAudio)
	}
	if req.SupportsVideo != nil {
		catalog.SupportsVideo = *req.SupportsVideo
		columns = append(columns, domainmodel.ModelCatalogColumnSupportsVideo)
	}
	if req.SupportsTools != nil {
		catalog.SupportsTools = *req.SupportsTools
		columns = append(columns, domainmodel.ModelCatalogColumnSupportsTools)
	}
	if req.SupportsBrowser != nil {
		catalog.SupportsBrowser = *req.SupportsBrowser
		columns = append(columns, domainmodel.ModelCatalogColumnSupportsBrowser)
	}
	if req.Family != nil {
		catalog.Family = *req.Family
		columns = append(columns, domainmodel.ModelCatalogColumnFamily)
	}
	if req.ModelDisplayName != nil {
		catalog.ModelDisplayName = *req.ModelDisplayName
		columns = append(columns, domainmodel.ModelCatalogColumnDisplayName)
		// Update model_display_name in all provider_models that reference this catalog
		if catalog.ID != 0 {
			filter := domainmodel.ProviderModelFilter{
				ModelCatalogID: &catalog.ID,
			}
			_, err := h.providerModelService.BatchUpdateModelDisplayName(ctx, filter, *req.ModelDisplayName)
			if err != nil {
				return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to update provider models display name")
			}
		}
	}
	if req.ContextLength != nil {
		val := int(*req.ContextLength)
		catalog.ContextLength = &val
		columns = append(columns, domainmodel.ModelCatalogColumnContextLength)
	}

	// Mark as updated by admin (prevents auto-sync from overwriting)
	catalog.Status = domainmodel.ModelCatalogStatusUpdated
	columns = append(columns, domainmodel.ModelCatalogColumnStatus)

	if err := h.modelCatalogService.UpdateEditableColumns(ctx, catalog, columns); err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to update model catalog")
	}
	// The response shows the model as stored, including any concurrent write.
	updatedCatalog, err := h.modelCatalogService.FindByID(ctx, catalog.ID)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to get model catalog")
	}

	response := modelresponses.BuildModelCatalogResponse(updatedCatalog)
	return &response, nil
}

func (h *ModelCatalogHandler) ListCatalogs(
	ctx context.Context,
	filterParams requestmodels.ModelCatalogFilterParams,
	pagination *query.Pagination,
) ([]modelresponses.ModelCatalogResponse, int64, error) {
	filter := domainmodel.ModelCatalogFilter{}

	if filterParams.Status != nil {
		status := domainmodel.ModelCatalogStatus(*filterParams.Status)
		filter.Status = &status
	}

	if filterParams.IsModerated != nil {
		filter.IsModerated = filterParams.IsModerated
	}

	if filterParams.Active != nil {
		filter.Active = filterParams.Active
	}

	if filterParams.Experimental != nil {
		filter.Experimental = filterParams.Experimental
	}

	if filterParams.RequiresFeatureFlag != nil {
		filter.RequiresFeatureFlag = filterParams.RequiresFeatureFlag
	}

	if filterParams.SupportsImages != nil {
		filter.SupportsImages = filterParams.SupportsImages
	}

	if filterParams.SupportsEmbeddings != nil {
		filter.SupportsEmbeddings = filterParams.SupportsEmbeddings
	}

	if filterParams.SupportsReasoning != nil {
		filter.SupportsReasoning = filterParams.SupportsReasoning
	}

	if filterParams.SupportsAudio != nil {
		filter.SupportsAudio = filterParams.SupportsAudio
	}

	if filterParams.SupportsVideo != nil {
		filter.SupportsVideo = filterParams.SupportsVideo
	}

	if filterParams.SupportsTools != nil {
		filter.SupportsTools = filterParams.SupportsTools
	}

	if filterParams.Family != nil {
		filter.Family = filterParams.Family
	}

	total, err := h.modelCatalogService.Count(ctx, filter)
	if err != nil {
		return nil, 0, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to count model catalogs")
	}

	catalogs, err := h.modelCatalogService.FindByFilter(ctx, filter, pagination)
	if err != nil {
		return nil, 0, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to list model catalogs")
	}

	result := make([]modelresponses.ModelCatalogResponse, 0, len(catalogs))
	for _, catalog := range catalogs {
		result = append(result, modelresponses.BuildModelCatalogResponse(catalog))
	}

	return result, total, nil
}

// BulkToggleCatalogs no longer changes activation: that goes through the
// Models area, which audits it. A request that would change no catalog
// and no offering is a no-op; one that would change any is refused with 409.
func (h *ModelCatalogHandler) BulkToggleCatalogs(ctx context.Context, req requestmodels.BulkToggleCatalogsRequest) (*modelresponses.BulkOperationResponse, error) {
	if req.Enable == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "enable field is required", nil, "6080cd28-097d-4ba1-b740-9e50a1345461")
	}
	req.Normalize()
	enable := *req.Enable
	except := make(map[string]bool, len(req.ExceptModels))
	for _, key := range req.ExceptModels {
		except[key] = true
	}

	var catalogs []*domainmodel.ModelCatalog
	if len(req.CatalogIDs) > 0 {
		found, err := h.modelCatalogService.FindByPublicIDs(ctx, req.CatalogIDs)
		if err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to find catalogs")
		}
		if len(found) != len(req.CatalogIDs) {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "some catalog(s) not found", nil, "e8b4a9b6-dc74-4b53-9ca5-9652bbd96b80")
		}
		for _, c := range found {
			catalogs = append(catalogs, c)
		}
	} else {
		all, err := h.modelCatalogService.FindByFilter(ctx, domainmodel.ModelCatalogFilter{}, nil)
		if err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to retrieve all catalogs")
		}
		catalogs = all
	}

	checked := 0
	for _, c := range catalogs {
		if (c.Active == nil || *c.Active) != enable {
			return nil, errUseModelsArea(ctx, "activation", "36041bdc-826c-4f87-9381-5a5fe1e7b4cb")
		}
		if enable {
			continue
		}
		id := c.ID
		rows, err := h.providerModelService.FindByFilter(ctx, domainmodel.ProviderModelFilter{ModelCatalogID: &id})
		if err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to retrieve provider models for catalog")
		}
		for _, pm := range rows {
			if !except[pm.ModelPublicID] && pm.Active {
				return nil, errUseModelsArea(ctx, "activation", "b952d3f8-fcbf-4ba8-9094-208d5a6c590c")
			}
		}
		checked += len(rows)
	}
	return &modelresponses.BulkOperationResponse{SkippedCount: checked, TotalChecked: checked}, nil
}
