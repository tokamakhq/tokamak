package middlewares

import (
	"context"

	"github.com/gin-gonic/gin"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/responses"
)

// OrgFeatureSource resolves whether a per-organization feature is enabled.
// Implemented by organization.Service (orgID==0 resolves to the default org).
type OrgFeatureSource interface {
	FeatureEnabled(ctx context.Context, orgID uint, key string) (bool, error)
}

// RequireOrgFeature blocks the request with 403 when the caller's active
// organization has the feature disabled. Mount AFTER the auth middleware so
// "organization_id" is pinned in the gin context (a missing/zero org falls
// back to the default org inside the source). A nil source disables the gate
// (tests / partial wiring).
func RequireOrgFeature(src OrgFeatureSource, key string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if src == nil {
			c.Next()
			return
		}
		orgID := uint(0)
		if v, ok := c.Get("organization_id"); ok {
			if id, ok := v.(uint); ok {
				orgID = id
			}
		}
		enabled, err := src.FeatureEnabled(c.Request.Context(), orgID, key)
		if err != nil {
			responses.HandleError(c, err, "failed to resolve organization features")
			return
		}
		if !enabled {
			responses.HandleError(c, platformerrors.NewError(
				c.Request.Context(),
				platformerrors.LayerRoute,
				platformerrors.ErrorTypeForbidden,
				key+" is disabled for this organization",
				nil,
				"5b9e2d7c-1a48-4f3b-8e6d-9c0a4b7f2e15",
			), key+" is disabled for this organization")
			return
		}
		c.Next()
	}
}
