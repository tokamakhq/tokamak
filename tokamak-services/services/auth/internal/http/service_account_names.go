package httpapi

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

func handleServicePrincipalNames(c *gin.Context, store *authpostgres.Store, tokens *application.ServiceTokenService) {
	if _, ok := requireServiceToken(c, tokens, internalUserAdminAudience); !ok {
		return
	}
	after, err := strconv.ParseUint(c.DefaultQuery("after", "0"), 10, 63)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid after cursor"})
		return
	}
	if store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return
	}
	names, err := store.ServicePrincipalNames(c.Request.Context(), uint(after))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read service principal names"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": names})
}
