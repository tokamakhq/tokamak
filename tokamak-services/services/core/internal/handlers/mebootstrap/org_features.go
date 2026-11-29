package mebootstrap

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/responses"
)

// OrgFeaturesHandler serves the current user's resolved per-org feature map
// so the frontend can gate navigation and routes. Kept separate from the
// bootstrap Handler so wiring stays additive.
type OrgFeaturesHandler struct {
	organizations *organization.Service
}

func NewOrgFeaturesHandler(organizations *organization.Service) *OrgFeaturesHandler {
	return &OrgFeaturesHandler{organizations: organizations}
}

// OrgFeatures returns the active organization's resolved feature map. The
// org is pinned in the gin context by the auth middleware; a missing/zero
// org resolves to the default org inside the service.
func (h *OrgFeaturesHandler) OrgFeatures(c *gin.Context) {
	orgID := uint(0)
	if v, ok := c.Get("organization_id"); ok {
		if id, ok := v.(uint); ok {
			orgID = id
		}
	}
	features, err := h.organizations.GetOrganizationFeatures(c.Request.Context(), orgID)
	if err != nil {
		responses.HandleError(c, err, "failed to resolve organization features")
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"organization_id": orgID,
		"features":        features,
	})
}
