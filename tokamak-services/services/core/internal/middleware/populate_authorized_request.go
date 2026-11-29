package middlewares

import (
	"strconv"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain"
)

// PopulateAuthorizedRequest bridges the existing domain.Principal +
// gin.Context conventions into a contract.AuthorizedRequest that
// downstream handlers can read via contract.AuthorizedRequestFromContext.
//
// Today the gateway-side auth chain (AuthMiddleware) sets a
// domain.Principal in context. Plan §6.4 expects core handlers to
// read contract.AuthorizedRequest instead. This middleware fills the
// gap without rewriting AuthMiddleware: it runs AFTER the auth chain
// has resolved the principal and BEFORE handlers run.
//
// Once the Phase 2 directory split lands and the gateway becomes the
// only place auth runs, this middleware can be replaced by direct
// AuthorizedRequest population inside the gateway. Until then, mount
// it on the protected gin group right after AuthMiddleware.
func PopulateAuthorizedRequest() gin.HandlerFunc {
	return func(c *gin.Context) {
		if existing, ok := contract.AuthorizedRequestFromContext(c); ok && existing.Permission != "" {
			c.Next()
			return
		}

		dp, ok := PrincipalFromContext(c)
		if !ok {
			c.Next()
			return
		}

		ar := contract.AuthorizedRequest{
			Principal: contract.Principal{
				ID:      parseID(dp.ID),
				Type:    mapPrincipalType(dp.AuthMethod),
				Email:   dp.Email,
				Subject: dp.Subject,
			},
			RequestID: RequestIDFromContext(c),
		}

		// Preserve the org id when something upstream resolved one
		// (e.g. PMRoute's requireOrgMember). Best-effort — empty when
		// not yet resolved.
		if v, exists := c.Get("organization_id"); exists {
			if orgID, ok := v.(uint); ok {
				ar.Principal.OrgID = int64(orgID) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
			}
		}

		contract.SetAuthorizedRequest(c, ar)
		c.Next()
	}
}

func parseID(s string) int64 {
	if s == "" {
		return 0
	}
	id, _ := strconv.ParseInt(s, 10, 64)
	return id
}

func mapPrincipalType(m domain.AuthMethod) contract.PrincipalType {
	switch m {
	case domain.AuthMethodAPIKey:
		return contract.PrincipalAPIKey
	case domain.AuthMethodJWT:
		return contract.PrincipalUser
	default:
		// New domain.AuthMethod added without a contract mapping. The
		// returned PrincipalUnknown is distinguishable from the zero
		// value "" so handlers can refuse the request rather than
		// silently coercing to anonymous.
		return contract.PrincipalUnknown
	}
}
