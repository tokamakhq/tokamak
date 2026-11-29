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
	modelresponses "tokamak/core/internal/responses/model"
)

// registerAliasRoutes mounts /v1/admin/models/aliases under the same
// platform-scope policy as the rest of the admin model surface. The model id
// is a wildcard because catalog ids contain '/'.
func (route *AdminModelRoute) registerAliasRoutes(reg *contract.Registrar, policy contract.RoutePolicy) {
	aliasReg := reg.Group("aliases")
	aliasReg.Register(http.MethodGet, "", policy, route.ListModelAliases)
	aliasReg.Register(http.MethodPut, "/*modelPublicId", policy, route.SetModelAlias)
	aliasReg.Register(http.MethodDelete, "/*modelPublicId", policy, route.ClearModelAlias)
}

// ListModelAliases
// @Summary List model aliases
// @Description Lists every published model alias: the client-visible name /v1/models shows in place of a model's id.
// @Tags Admin Model API
// @Security BearerAuth
// @Produce json
// @Success 200 {object} modelresponses.ModelAliasListResponse "Aliases"
// @Failure 500 {object} responses.ErrorResponse "Internal server error"
// @Router /v1/admin/models/aliases [get]
func (route *AdminModelRoute) ListModelAliases(reqCtx *gin.Context) {
	ctx := reqCtx.Request.Context()
	if route.modelAliasService == nil {
		reqCtx.JSON(http.StatusOK, modelresponses.BuildModelAliasListResponse(nil))
		return
	}
	aliases, err := route.modelAliasService.List(ctx)
	if err != nil {
		responses.HandleError(reqCtx, err, "Failed to list model aliases")
		return
	}
	reqCtx.JSON(http.StatusOK, modelresponses.BuildModelAliasListResponse(aliases))
}

// SetModelAlias
// @Summary Publish or replace a model's alias
// @Description Sets the one client-visible alias of a model (for example anthropic/claude-opus-5-5[1m] for anthropic/claude-opus-5-5). /v1/models then lists the alias instead of the id; requests naming either resolve to the model, and usage is recorded on the id.
// @Tags Admin Model API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param model_public_id path string true "Model public ID (can contain slashes)"
// @Param payload body requestmodels.SetModelAliasRequest true "Alias"
// @Success 200 {object} modelresponses.ModelAliasResponse "Saved alias"
// @Failure 400 {object} responses.ErrorResponse "Invalid alias"
// @Failure 404 {object} responses.ErrorResponse "Model not found"
// @Failure 409 {object} responses.ErrorResponse "Alias collides with a model id or another model's alias"
// @Failure 500 {object} responses.ErrorResponse "Internal server error"
// @Router /v1/admin/models/aliases/{model_public_id} [put]
func (route *AdminModelRoute) SetModelAlias(reqCtx *gin.Context) {
	ctx := reqCtx.Request.Context()
	modelPublicID := strings.TrimSpace(strings.TrimPrefix(reqCtx.Param("modelPublicId"), "/"))
	if modelPublicID == "" {
		responses.HandleNewError(reqCtx, platformerrors.ErrorTypeValidation, "model public id is required", "9a3e7c10-5d2b-4f8e-b1c6-0e4d7a2f9b01")
		return
	}
	var request requestmodels.SetModelAliasRequest
	if err := reqCtx.ShouldBindJSON(&request); err != nil {
		responses.HandleErrorWithStatus(reqCtx, http.StatusBadRequest, platformerrors.NewError(reqCtx.Request.Context(), platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
			"Invalid request body", err, "aa854e18-5027-488b-b154-d4a70d675285"), "Invalid request body")
		return
	}
	if err := domainmodel.ValidateAlias(request.Alias); err != nil {
		responses.HandleNewError(reqCtx, platformerrors.ErrorTypeValidation, err.Error(), "9a3e7c10-5d2b-4f8e-b1c6-0e4d7a2f9b02")
		return
	}
	if route.modelAliasService == nil {
		responses.HandleNewError(reqCtx, platformerrors.ErrorTypeInternal, "model aliases are not configured", "9a3e7c10-5d2b-4f8e-b1c6-0e4d7a2f9b03")
		return
	}
	alias, err := route.modelAliasService.Set(ctx, modelPublicID, request.Alias)
	if err != nil {
		responses.HandleError(reqCtx, err, "Failed to set model alias")
		return
	}
	reqCtx.JSON(http.StatusOK, modelresponses.BuildModelAliasResponse(alias))
}

// ClearModelAlias
// @Summary Remove a model's alias
// @Description Removes the alias so /v1/models lists the model's own id again. Requests that still name the alias stop resolving.
// @Tags Admin Model API
// @Security BearerAuth
// @Produce json
// @Param model_public_id path string true "Model public ID (can contain slashes)"
// @Success 204 "Alias removed"
// @Failure 404 {object} responses.ErrorResponse "The model has no alias"
// @Failure 500 {object} responses.ErrorResponse "Internal server error"
// @Router /v1/admin/models/aliases/{model_public_id} [delete]
func (route *AdminModelRoute) ClearModelAlias(reqCtx *gin.Context) {
	ctx := reqCtx.Request.Context()
	modelPublicID := strings.TrimSpace(strings.TrimPrefix(reqCtx.Param("modelPublicId"), "/"))
	if modelPublicID == "" {
		responses.HandleNewError(reqCtx, platformerrors.ErrorTypeValidation, "model public id is required", "9a3e7c10-5d2b-4f8e-b1c6-0e4d7a2f9b04")
		return
	}
	if route.modelAliasService == nil {
		responses.HandleNewError(reqCtx, platformerrors.ErrorTypeInternal, "model aliases are not configured", "9a3e7c10-5d2b-4f8e-b1c6-0e4d7a2f9b05")
		return
	}
	if err := route.modelAliasService.Clear(ctx, modelPublicID); err != nil {
		responses.HandleError(reqCtx, err, "Failed to remove model alias")
		return
	}
	reqCtx.Status(http.StatusNoContent)
}
