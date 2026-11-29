package models

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"

	"tokamak/core/internal/responses"
	modelresponses "tokamak/core/internal/responses/model"
)

type ModelProviderRoute struct {
	modelHandler *ModelHandler
}

func NewModelProviderRoute(modelHandler *ModelHandler) *ModelProviderRoute {
	return &ModelProviderRoute{
		modelHandler: modelHandler,
	}
}

// RegisterRouter mounts /v1/models/providers — core-owned per plan §4.2.
// Accepts a *contract.Registrar for the parent /models group; the
// signature change is the only place the package-internal coupling
// shows up.
func (modelProviderRoute *ModelProviderRoute) RegisterRouter(parent *contract.Registrar) {
	reg := parent.Group("providers")
	reg.Register(http.MethodGet, "", contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}, modelProviderRoute.listProviders)
}

// listProviders godoc
// @Summary List model providers
// @Description Retrieves a list of available model providers that can be used for inference.
// @Tags Model API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Success 200 {object} modelresponses.ProviderResponseList "List of providers"
// @Failure 500 {object} responses.ErrorResponse "Failed to retrieve providers"
// @Router /v1/models/providers [get]
func (modelProviderRoute *ModelProviderRoute) listProviders(reqCtx *gin.Context) {
	accessibleModels, err := modelProviderRoute.modelHandler.BuildAccessibleProviderModels(reqCtx)
	if err != nil || accessibleModels == nil {
		responses.HandleError(reqCtx, err, "Failed to retrieve providers")
		return
	}
	reqCtx.JSON(http.StatusOK, modelresponses.BuildProviderResponseList(accessibleModels.Providers))
}
