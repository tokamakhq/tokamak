package httpapi

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/apikey"
)

type providerAPIKeyService interface {
	StoreProviderAPIKey(ctx context.Context, orgID int64, providerID, apiKey string) error
	GetProviderAPIKey(ctx context.Context, orgID int64, providerID string) (string, error)
	DeleteProviderAPIKey(ctx context.Context, orgID int64, providerID string) error
}

type putProviderAPIKeyRequest struct {
	APIKey string `json:"api_key"`
}

func handleProviderAPIKeyRoutes(c *gin.Context, svc providerAPIKeyService, serviceTokenSvc *application.ServiceTokenService) bool {
	path := c.Request.URL.Path
	method := c.Request.Method

	// Match /api/auth/internal/providers/{provider_id}/api-key
	var providerID string
	if strings.HasPrefix(path, "/api/auth/internal/providers/") && strings.HasSuffix(path, "/api-key") {
		remainder := strings.TrimPrefix(path, "/api/auth/internal/providers/")
		providerID = strings.TrimSuffix(remainder, "/api-key")
	} else if strings.HasPrefix(path, "/auth/internal/providers/") && strings.HasSuffix(path, "/api-key") {
		remainder := strings.TrimPrefix(path, "/auth/internal/providers/")
		providerID = strings.TrimSuffix(remainder, "/api-key")
	} else {
		return false
	}

	providerID = strings.TrimSpace(providerID)
	if providerID == "" || strings.Contains(providerID, "/") {
		return false
	}
	if !regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`).MatchString(providerID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "provider_id must match ^[a-zA-Z0-9_-]{1,64}$"})
		return true
	}

	// Require service token auth (core service token). Audience is
	// "tokamak-auth" — matches the single service token core is actually
	// configured with (cfg.AuthServiceToken), the same one used for the
	// RBAC permission-snapshot calls. PUT/DELETE require provider:write;
	// GET requires provider:read.
	var ok bool
	switch method {
	case http.MethodGet:
		_, ok = requireServiceToken(c, serviceTokenSvc, "tokamak-auth", "provider:read")
	default:
		_, ok = requireServiceToken(c, serviceTokenSvc, "tokamak-auth", "provider:write")
	}
	if !ok {
		return true
	}

	// Org-scoping: the core service token is trusted to act on behalf of any
	// org — it is an internal service-to-service credential issued by the auth
	// service itself. The calling service (core) is responsible for enforcing
	// that the caller's context (e.g. the end-user's session) is authorized for
	// the org_id they pass here before making the request.
	switch method {
	case http.MethodPut:
		handlePutProviderAPIKey(c, svc, providerID)
		return true
	case http.MethodGet:
		handleGetProviderAPIKey(c, svc, providerID)
		return true
	case http.MethodDelete:
		handleDeleteProviderAPIKey(c, svc, providerID)
		return true
	}
	return false
}

func handlePutProviderAPIKey(c *gin.Context, svc providerAPIKeyService, providerID string) {
	var req putProviderAPIKeyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if strings.TrimSpace(req.APIKey) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "api_key is required"})
		return
	}
	orgID, err := orgIDFromRequest(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := svc.StoreProviderAPIKey(c.Request.Context(), orgID, providerID, req.APIKey); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store provider API key"})
		return
	}
	c.Status(http.StatusNoContent)
}

func handleGetProviderAPIKey(c *gin.Context, svc providerAPIKeyService, providerID string) {
	orgID, err := orgIDFromRequest(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	apiKey, err := svc.GetProviderAPIKey(c.Request.Context(), orgID, providerID)
	if err != nil {
		if errors.Is(err, apikey.ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "provider API key not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to retrieve provider API key"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"api_key": apiKey})
}

func handleDeleteProviderAPIKey(c *gin.Context, svc providerAPIKeyService, providerID string) {
	// Returns 204 No Content even if the key did not exist (idempotent delete).
	// The caller (core service) uses upsert semantics so the distinction doesn't matter.
	orgID, err := orgIDFromRequest(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := svc.DeleteProviderAPIKey(c.Request.Context(), orgID, providerID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete provider API key"})
		return
	}
	c.Status(http.StatusNoContent)
}

// orgIDFromRequest extracts org_id from ?org_id= query param.
func orgIDFromRequest(c *gin.Context) (int64, error) {
	raw := strings.TrimSpace(c.Query("org_id"))
	if raw == "" {
		return 0, errors.New("org_id query parameter is required")
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("org_id must be a positive integer")
	}
	return id, nil
}