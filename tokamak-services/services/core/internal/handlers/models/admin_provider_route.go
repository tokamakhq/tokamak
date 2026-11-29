package models

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"

	requestmodels "tokamak/core/internal/requests/models"
	"tokamak/core/internal/responses"
)

type AdminProviderRoute struct {
	providerHandler *ProviderHandler
}

func NewAdminProviderRoute(
	providerHandler *ProviderHandler,
) *AdminProviderRoute {
	return &AdminProviderRoute{
		providerHandler: providerHandler,
	}
}

// RegisterRouter mounts /v1/admin/providers/* — core-owned per plan §4.2.
// AuthzAuthOnly + ScopePlatform; the parent admin group's RequireAdmin
// middleware does the actual gate. :providerPublicId grandfathered
// (rename to :providerPublicId tracked in legacy_param_grandfather.txt).
func (AdminProviderRoute *AdminProviderRoute) RegisterRouter(router *gin.RouterGroup) {
	reg := contract.NewRegistrar(router.Group("providers"), nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopePlatform,
		ScopeSource:     contract.ScopeStatic,
	}
	reg.Register(http.MethodGet, "", policy, AdminProviderRoute.GetAllProviders)
	reg.Register(http.MethodPost, "", policy, AdminProviderRoute.RegisterProvider)
	reg.Register(http.MethodPost, "/preview-models", policy, AdminProviderRoute.PreviewProviderModels)
	reg.Register(http.MethodPost, "/:providerPublicId/models/preview", policy, AdminProviderRoute.PreviewExistingProviderModels)
	reg.Register(http.MethodPost, "/:providerPublicId/sync", policy, AdminProviderRoute.SyncProviderModels)
	reg.Register(http.MethodGet, "/:providerPublicId", policy, AdminProviderRoute.GetProvider)
	reg.Register(http.MethodPatch, "/:providerPublicId", policy, AdminProviderRoute.UpdateProvider)
	reg.Register(http.MethodDelete, "/:providerPublicId", policy, AdminProviderRoute.DeleteProvider)
}

// GetAllProviders
// @Summary Get all providers
// @Description Retrieves all providers with their model counts
// @Tags Admin Provider API
// @Security BearerAuth
// @Produce json
// @Success 200 {array} modelresponses.ProviderWithModelCountResponse "List of providers with model counts"
// @Failure 500 {object} responses.ErrorResponse "Failed to retrieve providers"
// @Router /v1/admin/providers [get]
func (route *AdminProviderRoute) GetAllProviders(reqCtx *gin.Context) {
	ctx := reqCtx.Request.Context()

	search := strings.TrimSpace(reqCtx.Query("search"))
	filter := domainmodel.ProviderFilter{}
	if search != "" {
		filter.SearchText = &search
	}

	providersWithCounts, err := route.providerHandler.GetAllProviders(ctx, filter)
	if err != nil {
		responses.HandleError(reqCtx, err, "Failed to retrieve providers")
		return
	}

	reqCtx.JSON(http.StatusOK, providersWithCounts)
}

// RegisterProvider
// @Summary Register a provider
// @Description Registers a new provider and synchronizes its available models.
// @Tags Admin Provider API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param payload body requestmodels.AddProviderRequest true "Provider registration payload"
// @Success 200 {object} modelresponses.ProviderWithModelsResponse "Registered provider with synced models"
// @Failure 400 {object} responses.ErrorResponse "Invalid request payload"
// @Failure 500 {object} responses.ErrorResponse "Failed to register provider"
// @Router /v1/admin/providers [post]
func (route *AdminProviderRoute) RegisterProvider(reqCtx *gin.Context) {
	ctx := reqCtx.Request.Context()

	var request requestmodels.AddProviderRequest
	if err := reqCtx.ShouldBindJSON(&request); err != nil {
		responses.HandleErrorWithStatus(reqCtx, http.StatusBadRequest, platformerrors.NewError(reqCtx.Request.Context(), platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
			"Invalid request body", err, "357ecde8-ac41-44b9-8aae-ec8fa95d40c6"), "Invalid request body")
		return
	}

	providerWithModels, err := route.providerHandler.RegisterProvider(request, ctx)
	if err != nil {
		responses.HandleError(reqCtx, err, "Failed to register provider")
		return
	}

	reqCtx.JSON(http.StatusOK, providerWithModels)
}

// PreviewProviderModels
// @Summary Preview provider models
// @Description Fetches models from a provider configuration without saving the provider.
// @Tags Admin Provider API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param payload body requestmodels.AddProviderRequest true "Provider configuration payload"
// @Success 200 {object} modelresponses.ProviderModelPreviewListResponse "Discovered provider models"
// @Failure 400 {object} responses.ErrorResponse "Invalid request payload"
// @Failure 500 {object} responses.ErrorResponse "Failed to preview provider models"
// @Router /v1/admin/providers/preview-models [post]
func (route *AdminProviderRoute) PreviewProviderModels(reqCtx *gin.Context) {
	ctx := reqCtx.Request.Context()

	var request requestmodels.AddProviderRequest
	if err := reqCtx.ShouldBindJSON(&request); err != nil {
		responses.HandleErrorWithStatus(reqCtx, http.StatusBadRequest, platformerrors.NewError(reqCtx.Request.Context(), platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
			"Invalid request body", err, "0f634bb5-d6da-4f94-b708-29286a4020aa"), "Invalid request body")
		return
	}

	preview, err := route.providerHandler.PreviewProviderModels(request, ctx)
	if err != nil {
		responses.HandleError(reqCtx, err, "Failed to preview provider models")
		return
	}

	reqCtx.JSON(http.StatusOK, preview)
}

// PreviewExistingProviderModels
// @Summary Preview models for an existing provider
// @Description Fetches current provider models from the upstream provider and marks which are already synced.
// @Tags Admin Provider API
// @Security BearerAuth
// @Produce json
// @Param provider_public_id path string true "Provider public ID"
// @Success 200 {object} modelresponses.ProviderModelPreviewListResponse "Discovered provider models"
// @Failure 404 {object} responses.ErrorResponse "Provider not found"
// @Failure 500 {object} responses.ErrorResponse "Failed to preview provider models"
// @Router /v1/admin/providers/{provider_public_id}/models/preview [post]
func (route *AdminProviderRoute) PreviewExistingProviderModels(reqCtx *gin.Context) {
	ctx := reqCtx.Request.Context()
	publicID := reqCtx.Param("providerPublicId")

	preview, err := route.providerHandler.PreviewProviderModelsForProvider(ctx, publicID)
	if err != nil {
		responses.HandleError(reqCtx, err, "Failed to preview provider models")
		return
	}

	reqCtx.JSON(http.StatusOK, preview)
}

// SyncProviderModels
// @Summary Sync selected provider models
// @Description Synchronizes selected provider models from an existing provider.
// @Tags Admin Provider API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param provider_public_id path string true "Provider public ID"
// @Param payload body requestmodels.SyncProviderModelsRequest true "Provider model sync payload"
// @Success 200 {object} modelresponses.SyncProviderModelsResponse "Sync result"
// @Failure 404 {object} responses.ErrorResponse "Provider not found"
// @Failure 500 {object} responses.ErrorResponse "Failed to sync provider models"
// @Router /v1/admin/providers/{provider_public_id}/sync [post]
func (route *AdminProviderRoute) SyncProviderModels(reqCtx *gin.Context) {
	ctx := reqCtx.Request.Context()
	publicID := reqCtx.Param("providerPublicId")

	var request requestmodels.SyncProviderModelsRequest
	if err := reqCtx.ShouldBindJSON(&request); err != nil {
		responses.HandleErrorWithStatus(reqCtx, http.StatusBadRequest, platformerrors.NewError(reqCtx.Request.Context(), platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
			"Invalid request body", err, "49196fc5-dd7b-4dd3-8962-dad3a58ee089"), "Invalid request body")
		return
	}

	result, err := route.providerHandler.SyncProviderModels(ctx, publicID, request)
	if err != nil {
		responses.HandleError(reqCtx, err, "Failed to sync provider models")
		return
	}

	reqCtx.JSON(http.StatusOK, result)
}

// GetProvider
// @Summary Get a provider
// @Description Retrieves a provider by its public ID
// @Tags Admin Provider API
// @Security BearerAuth
// @Produce json
// @Param provider_public_id path string true "Provider public ID"
// @Success 200 {object} modelresponses.ProviderResponse "Provider details"
// @Failure 404 {object} responses.ErrorResponse "Provider not found"
// @Failure 500 {object} responses.ErrorResponse "Failed to retrieve provider"
// @Router /v1/admin/providers/{provider_public_id} [get]
func (route *AdminProviderRoute) GetProvider(reqCtx *gin.Context) {
	ctx := reqCtx.Request.Context()
	publicID := reqCtx.Param("providerPublicId")

	providerResponse, err := route.providerHandler.GetProviderByPublicID(ctx, publicID)
	if err != nil {
		responses.HandleError(reqCtx, err, "Failed to retrieve provider")
		return
	}

	reqCtx.JSON(http.StatusOK, providerResponse)
}

// UpdateProvider
// @Summary Update a provider
// @Description Updates an existing provider's configuration
// @Tags Admin Provider API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param provider_public_id path string true "Provider public ID"
// @Param payload body requestmodels.UpdateProviderRequest true "Provider update payload"
// @Success 200 {object} modelresponses.ProviderResponse "Updated provider"
// @Failure 400 {object} responses.ErrorResponse "Invalid request payload"
// @Failure 404 {object} responses.ErrorResponse "Provider not found"
// @Failure 500 {object} responses.ErrorResponse "Failed to update provider"
// @Router /v1/admin/providers/{provider_public_id} [patch]
func (route *AdminProviderRoute) UpdateProvider(reqCtx *gin.Context) {
	ctx := reqCtx.Request.Context()
	publicID := reqCtx.Param("providerPublicId")

	var request requestmodels.UpdateProviderRequest
	if err := reqCtx.ShouldBindJSON(&request); err != nil {
		responses.HandleErrorWithStatus(reqCtx, http.StatusBadRequest, platformerrors.NewError(reqCtx.Request.Context(), platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
			"Invalid request body", err, "8e3ef6d2-b26a-47f1-9fd6-3d15b1387aa1"), "Invalid request body")
		return
	}

	providerResponse, err := route.providerHandler.UpdateProvider(ctx, publicID, request)
	if err != nil {
		responses.HandleError(reqCtx, err, "Failed to update provider")
		return
	}

	reqCtx.JSON(http.StatusOK, providerResponse)
}

// DeleteProvider
// @Summary Delete a provider
// @Description Deletes a provider by its public ID along with its provider models
// @Tags Admin Provider API
// @Security BearerAuth
// @Produce json
// @Param provider_public_id path string true "Provider public ID"
// @Success 204 "Provider deleted"
// @Failure 404 {object} responses.ErrorResponse "Provider not found"
// @Failure 500 {object} responses.ErrorResponse "Failed to delete provider"
// @Router /v1/admin/providers/{provider_public_id} [delete]
func (route *AdminProviderRoute) DeleteProvider(reqCtx *gin.Context) {
	ctx := reqCtx.Request.Context()
	publicID := reqCtx.Param("providerPublicId")

	if err := route.providerHandler.DeleteProvider(ctx, publicID); err != nil {
		responses.HandleError(reqCtx, err, "Failed to delete provider")
		return
	}

	reqCtx.Status(http.StatusNoContent)
}
