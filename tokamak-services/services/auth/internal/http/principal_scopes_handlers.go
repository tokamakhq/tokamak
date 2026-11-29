package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/rbac"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

// handlePrincipalScopesRoutes serves the bulk authorization read peer
// services use for row filtering, authenticated by a service token:
//
//	GET /api/auth/internal/principals/{userId}/scopes?kind=team&permission=team.board.read
//
// Response: {scope_ids, admin_org_ids, platform_admin, rbac_version}.
// Callers cache the result keyed by (principal, rbac_version) — the version
// rides in every delegation JWT, so invalidation is exact.
func handlePrincipalScopesRoutes(c *gin.Context, store *authpostgres.Store, serviceTokenSvc *application.ServiceTokenService) bool {
	path := c.Request.URL.Path
	var rest string
	switch {
	case strings.HasPrefix(path, "/api/auth/internal/principals/"):
		rest = strings.TrimPrefix(path, "/api/auth/internal/principals/")
	case strings.HasPrefix(path, "/auth/internal/principals/"):
		rest = strings.TrimPrefix(path, "/auth/internal/principals/")
	default:
		return false
	}
	if c.Request.Method != http.MethodGet || !strings.HasSuffix(rest, "/scopes") {
		return false
	}
	if _, ok := requireServiceToken(c, serviceTokenSvc, "tokamak-auth"); !ok {
		return true
	}
	if store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return true
	}

	userID, err := strconv.ParseInt(strings.TrimSuffix(rest, "/scopes"), 10, 64)
	if err != nil || userID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid principal id"})
		return true
	}
	kind := strings.TrimSpace(c.Query("kind"))
	permission := strings.TrimSpace(c.Query("permission"))
	if kind == "" || permission == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "kind and permission query params are required"})
		return true
	}

	scopes, err := store.ListPrincipalScopes(c.Request.Context(), userID, kind, permission)
	if err != nil {
		if errors.Is(err, rbac.ErrInvalidScopeKind) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return true
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list principal scopes"})
		return true
	}
	c.JSON(http.StatusOK, scopes)
	return true
}
