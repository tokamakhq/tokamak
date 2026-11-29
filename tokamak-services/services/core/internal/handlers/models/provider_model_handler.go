package models

import (
	"context"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
	requestmodels "tokamak/core/internal/requests/models"
	modelresponses "tokamak/core/internal/responses/model"
)

type ProviderModelHandler struct {
	providerModelService *domainmodel.ProviderModelService
	providerService      *domainmodel.ProviderService
	modelCatalogService  *domainmodel.ModelCatalogService
}

func NewProviderModelHandler(
	providerModelService *domainmodel.ProviderModelService,
	providerService *domainmodel.ProviderService,
	modelCatalogService *domainmodel.ModelCatalogService,
) *ProviderModelHandler {
	return &ProviderModelHandler{
		providerModelService: providerModelService,
		providerService:      providerService,
		modelCatalogService:  modelCatalogService,
	}
}

func (h *ProviderModelHandler) GetProviderModel(ctx context.Context, publicID string) (*modelresponses.ProviderModelResponse, error) {
	if publicID == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "provider model public ID is required", nil, "14c0d733-6143-4eac-b09f-f5475895fec1")
	}

	providerModel, err := h.providerModelService.FindByPublicID(ctx, publicID)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to get provider model")
	}

	if providerModel == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "provider model not found", nil, "9820aaa1-2f72-4a92-ba9f-e84d4bb103ca")
	}

	provider, err := h.providerService.GetByID(ctx, providerModel.ProviderID)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to get provider")
	}

	var modelCatalog *domainmodel.ModelCatalog
	if providerModel.ModelCatalogID != nil {
		modelCatalog, _ = h.modelCatalogService.FindByID(ctx, *providerModel.ModelCatalogID)
	}

	response := modelresponses.BuildProviderModelResponse(providerModel, provider, modelCatalog)
	return &response, nil
}

func (h *ProviderModelHandler) ListProviderModels(
	ctx context.Context,
	filterParams requestmodels.ProviderModelFilterParams,
	pagination *query.Pagination,
) ([]modelresponses.ProviderModelResponse, int64, error) {
	filter := domainmodel.ProviderModelFilter{}

	if filterParams.ModelKey != nil {
		filter.ModelPublicID = filterParams.ModelKey
	}

	if filterParams.Active != nil {
		filter.Active = filterParams.Active
	}

	if filterParams.SearchText != nil {
		filter.SearchText = filterParams.SearchText
	}

	if filterParams.SupportsImages != nil {
		filter.SupportsImages = filterParams.SupportsImages
	}

	if filterParams.ProviderPublicID != nil {
		provider, err := h.providerService.FindByPublicID(ctx, *filterParams.ProviderPublicID)
		if err != nil {
			return nil, 0, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to find provider")
		}
		if provider != nil {
			filter.ProviderID = &provider.ID
		}
	}

	total, err := h.providerModelService.Count(ctx, filter)
	if err != nil {
		return nil, 0, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to count provider models")
	}

	providerModels, err := h.providerModelService.FindByFilterWithPagination(ctx, filter, pagination)
	if err != nil {
		return nil, 0, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to list provider models")
	}

	providerIDs := make(map[uint]bool)
	catalogIDs := make(map[uint]bool)
	for _, pm := range providerModels {
		providerIDs[pm.ProviderID] = true
		if pm.ModelCatalogID != nil {
			catalogIDs[*pm.ModelCatalogID] = true
		}
	}

	// Convert maps to slices for batch lookup
	providerIDSlice := make([]uint, 0, len(providerIDs))
	for id := range providerIDs {
		providerIDSlice = append(providerIDSlice, id)
	}

	catalogIDSlice := make([]uint, 0, len(catalogIDs))
	for id := range catalogIDs {
		catalogIDSlice = append(catalogIDSlice, id)
	}

	// Batch fetch providers and catalogs
	providerMap, err := h.providerService.GetByIDs(ctx, providerIDSlice)
	if err != nil {
		return nil, 0, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to fetch providers")
	}

	catalogMap, err := h.modelCatalogService.FindByIDs(ctx, catalogIDSlice)
	if err != nil {
		return nil, 0, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to fetch catalogs")
	}

	result := make([]modelresponses.ProviderModelResponse, 0, len(providerModels))
	for _, pm := range providerModels {
		provider := providerMap[pm.ProviderID]
		if provider == nil {
			continue
		}

		var catalog *domainmodel.ModelCatalog
		if pm.ModelCatalogID != nil {
			catalog = catalogMap[*pm.ModelCatalogID]
		}

		result = append(result, modelresponses.BuildProviderModelResponse(pm, provider, catalog))
	}

	return result, total, nil
}

func (h *ProviderModelHandler) UpdateProviderModel(
	ctx context.Context,
	publicID string,
	req requestmodels.UpdateProviderModelRequest,
) (*modelresponses.ProviderModelResponse, error) {
	if publicID == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "provider model public ID is required", nil, "794588fc-4a61-4f1f-bec7-7041091da4d3")
	}
	providerModel, err := h.providerModelService.FindByPublicID(ctx, publicID)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to get provider model")
	}

	if providerModel == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "provider model not found", nil, "bef76423-07b2-438a-9899-c7f8ecac3e09")
	}
	// A price or activation change goes through the Models area, which
	// versions and audits it. The console's edit dialog sends both on
	// every save, so a value equal to the row's is accepted and ignored.
	// An offering with no model has no sell price; its price is written by
	// PUT /v1/admin/models/manage/offerings/:offeringId/price, guarded as a
	// sell-price write.
	if changesPriceOrActivation(providerModel, req) {
		return nil, errUseModelsArea(ctx, "an offering's price or activation", "8dfc8236-5d60-4392-9174-4d00d45e2ac2")
	}

	// Only the columns this endpoint may still change are written, so a
	// Models-area write (a sell price, an activation, a pause) that lands
	// after the read above is not reverted by the stale row.
	var columns []string
	if req.ModelDisplayName != nil {
		providerModel.ModelDisplayName = *req.ModelDisplayName
		columns = append(columns, domainmodel.ProviderModelColumnDisplayName)
	}
	if req.Category != nil {
		providerModel.Category = *req.Category
		columns = append(columns, domainmodel.ProviderModelColumnCategory)
	}
	if req.CategoryOrderNumber != nil {
		providerModel.CategoryOrderNumber = *req.CategoryOrderNumber
		columns = append(columns, domainmodel.ProviderModelColumnCategoryOrderNumber)
	}
	if req.ModelOrderNumber != nil {
		providerModel.ModelOrderNumber = *req.ModelOrderNumber
		columns = append(columns, domainmodel.ProviderModelColumnModelOrderNumber)
	}
	if req.TokenLimits != nil {
		providerModel.TokenLimits = req.TokenLimits
		columns = append(columns, domainmodel.ProviderModelColumnTokenLimits)
	}
	if len(columns) > 0 {
		if err := h.providerModelService.UpdateEditableColumns(ctx, providerModel, columns); err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to update provider model")
		}
	}

	// The response shows the row as stored, including any concurrent write.
	updatedModel, err := h.providerModelService.FindByPublicID(ctx, publicID)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to get provider model")
	}
	if updatedModel == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "provider model not found", nil, "885b4fa7-cc88-4a38-9ba5-f7eb5d76d6d3")
	}

	provider, err := h.providerService.GetByID(ctx, updatedModel.ProviderID)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to get provider")
	}

	var modelCatalog *domainmodel.ModelCatalog
	if updatedModel.ModelCatalogID != nil {
		modelCatalog, _ = h.modelCatalogService.FindByID(ctx, *updatedModel.ModelCatalogID)
	}

	response := modelresponses.BuildProviderModelResponse(updatedModel, provider, modelCatalog)
	return &response, nil
}

// changesPriceOrActivation reports whether the request would change the row's
// price, price source or activation.
func changesPriceOrActivation(pm *domainmodel.ProviderModel, req requestmodels.UpdateProviderModelRequest) bool {
	if req.Pricing != nil && domainmodel.PricingHash(req.Pricing.Lines) != domainmodel.PricingHash(pm.Pricing.Lines) {
		return true
	}
	if req.Active != nil && *req.Active != pm.Active {
		return true
	}
	return req.RevertPricingToSynced && domainmodel.NormalizePricingSource(pm.PricingSource) != domainmodel.PricingSourceSynced
}

// BulkEnableDisableProviderModels no longer changes activation: that goes
// through the Models area, which audits it. A request that would change
// no row is a no-op that reports every row as skipped; one that would change
// any row is refused with 409.
func (h *ProviderModelHandler) BulkEnableDisableProviderModels(
	ctx context.Context,
	req requestmodels.BulkEnableModelsRequest,
) (*modelresponses.BulkOperationResponse, error) {
	if req.Enable == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation, "enable field is required", nil, "3219f31b-1585-4e81-8976-06861cbf4358")
	}
	req.Normalize()

	filter := domainmodel.ProviderModelFilter{}
	if req.ProviderID != nil && *req.ProviderID != "" {
		provider, err := h.providerService.FindByPublicID(ctx, *req.ProviderID)
		if err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to find provider")
		}
		if provider == nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "provider not found", nil, "03a1267a-1daf-499e-b926-343c9429b5f5")
		}
		filter.ProviderID = &provider.ID
	}
	except := make(map[string]bool, len(req.ExceptModels))
	for _, key := range req.ExceptModels {
		except[key] = true
	}
	rows, err := h.providerModelService.FindByFilter(ctx, filter)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to list provider models")
	}
	for _, pm := range rows {
		if !except[pm.ModelPublicID] && pm.Active != *req.Enable {
			return nil, errUseModelsArea(ctx, "activation", "0d85a50b-dc12-463d-8afd-d9296ba45cf0")
		}
	}
	return &modelresponses.BulkOperationResponse{SkippedCount: len(rows), TotalChecked: len(rows)}, nil
}
