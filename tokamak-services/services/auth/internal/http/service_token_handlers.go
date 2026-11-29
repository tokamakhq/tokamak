package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/servicetoken"
)

type issueServiceTokenRequest struct {
	ServiceName      string        `json:"service_name"`
	Audience         string        `json:"audience"`
	Scopes           []string      `json:"scopes,omitempty"`
	ExpiresIn        time.Duration `json:"expires_in,omitempty"`
	ExpiresInSeconds int64         `json:"expires_in_seconds,omitempty"`
}

type validateServiceTokenRequest struct {
	Token    string `json:"token"`
	Audience string `json:"audience"`
}

type serviceTokenResponse struct {
	Token  servicetoken.Token `json:"token"`
	Secret string             `json:"secret,omitempty"`
	Status string             `json:"status"`
}

func handleServiceTokenRoutes(c *gin.Context, authz *authorizer, svc *application.ServiceTokenService) bool {
	if svc == nil {
		return false
	}
	path := c.Request.URL.Path
	method := c.Request.Method
	switch path {
	case "/api/auth/service-tokens", "/auth/service-tokens":
		switch method {
		case http.MethodPost:
			handleIssueServiceToken(c, authz, svc)
			return true
		case http.MethodGet:
			handleListServiceTokens(c, authz, svc)
			return true
		}
		return false
	case "/api/auth/service-tokens/validate", "/auth/service-tokens/validate":
		if method != http.MethodPost {
			return false
		}
		handleValidateServiceToken(c, svc)
		return true
	}
	if id, ok := serviceTokenIDFromPath(path); ok {
		if method == http.MethodDelete {
			handleRevokeServiceToken(c, authz, svc, id)
			return true
		}
	}
	return false
}

func handleIssueServiceToken(c *gin.Context, authz *authorizer, svc *application.ServiceTokenService) {
	if !requirePlatformAdmin(c, authz) {
		return
	}
	var req issueServiceTokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	ttl := req.ExpiresIn
	if ttl == 0 && req.ExpiresInSeconds > 0 {
		ttl = time.Duration(req.ExpiresInSeconds) * time.Second
	}
	in := servicetoken.IssueInput{
		ServiceName: req.ServiceName,
		Audience:    req.Audience,
		Scopes:      req.Scopes,
		TTL:         ttl,
	}
	issued, err := svc.Issue(c.Request.Context(), in)
	if err != nil {
		status, payload := serviceTokenErrorResponse(err, "failed to issue service token")
		c.JSON(status, payload)
		return
	}
	c.JSON(http.StatusCreated, serviceTokenResponse{
		Token:  issued.Token,
		Secret: issued.Secret,
		Status: servicetoken.Status(issued.Token, time.Now()),
	})
}

func handleListServiceTokens(c *gin.Context, authz *authorizer, svc *application.ServiceTokenService) {
	if !requirePlatformAdmin(c, authz) {
		return
	}
	tokens, err := svc.List(c.Request.Context(), c.Query("service_name"), c.Query("audience"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list service tokens"})
		return
	}
	out := make([]serviceTokenResponse, 0, len(tokens))
	now := time.Now()
	for _, token := range tokens {
		out = append(out, serviceTokenResponse{Token: token, Status: servicetoken.Status(token, now)})
	}
	c.JSON(http.StatusOK, gin.H{"items": out})
}

func handleRevokeServiceToken(c *gin.Context, authz *authorizer, svc *application.ServiceTokenService, tokenID string) {
	if !requirePlatformAdmin(c, authz) {
		return
	}
	if err := svc.Revoke(c.Request.Context(), tokenID); err != nil {
		status, payload := serviceTokenErrorResponse(err, "failed to revoke service token")
		c.JSON(status, payload)
		return
	}
	c.Status(http.StatusNoContent)
}

// handleValidateServiceToken is called by peer services (e.g. an ingest service) to validate an inbound `svc_*` token. The caller may supply
// the token in JSON body or in the `Authorization: Bearer ...` header. The
// caller does NOT need to be a platform admin — service tokens are exactly
// the credential that does the calling. We treat the presence of the token
// itself as the credential.
func handleValidateServiceToken(c *gin.Context, svc *application.ServiceTokenService) {
	var req validateServiceTokenRequest
	_ = c.ShouldBindJSON(&req)
	raw := strings.TrimSpace(req.Token)
	if raw == "" {
		raw = bearerToken(c.GetHeader("Authorization"))
	}
	if raw == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "service token is required"})
		return
	}
	token, err := svc.Validate(c.Request.Context(), raw)
	if err != nil {
		status, payload := serviceTokenErrorResponse(err, "service token validation failed")
		c.JSON(status, payload)
		return
	}
	if audience := strings.TrimSpace(req.Audience); audience != "" && audience != token.Audience {
		c.JSON(http.StatusForbidden, gin.H{
			"valid":             false,
			"error":             "audience mismatch",
			"expected_audience": audience,
			"token_audience":    token.Audience,
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"valid":        true,
		"service_name": token.ServiceName,
		"audience":     token.Audience,
		"scopes":       token.Scopes,
		"expires_at":   token.ExpiresAt,
		"status":       servicetoken.Status(token, time.Now()),
	})
}

func requireServiceToken(c *gin.Context, svc *application.ServiceTokenService, audience string, requiredScopes ...string) (servicetoken.Token, bool) {
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service token service unavailable"})
		return servicetoken.Token{}, false
	}
	raw := bearerToken(c.GetHeader("Authorization"))
	if raw == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "service token is required"})
		return servicetoken.Token{}, false
	}
	token, err := svc.Validate(c.Request.Context(), raw)
	if err != nil {
		status, payload := serviceTokenErrorResponse(err, "service token validation failed")
		if errors.Is(err, servicetoken.ErrNotFound) {
			status = http.StatusUnauthorized
			payload = gin.H{"error": "service token validation failed", "valid": false}
		}
		c.JSON(status, payload)
		return servicetoken.Token{}, false
	}
	if audience = strings.TrimSpace(audience); audience != "" && token.Audience != audience {
		c.JSON(http.StatusForbidden, gin.H{
			"error":             "audience mismatch",
			"expected_audience": audience,
			"token_audience":    token.Audience,
		})
		return servicetoken.Token{}, false
	}
	for _, scope := range requiredScopes {
		if !serviceTokenHasScope(token, scope) {
			c.JSON(http.StatusForbidden, gin.H{"error": "service token scope denied", "required_scope": scope})
			return servicetoken.Token{}, false
		}
	}
	return token, true
}

func serviceTokenHasScope(token servicetoken.Token, required string) bool {
	required = strings.TrimSpace(required)
	if required == "" {
		return true
	}
	for _, scope := range token.Scopes {
		scope = strings.TrimSpace(scope)
		if scope == required || scope == "*" {
			return true
		}
	}
	return false
}

func serviceTokenErrorResponse(err error, fallback string) (int, gin.H) {
	switch {
	case errors.Is(err, servicetoken.ErrInvalidServiceName),
		errors.Is(err, servicetoken.ErrInvalidAudience),
		errors.Is(err, servicetoken.ErrInvalidTTL):
		return http.StatusBadRequest, gin.H{"error": err.Error()}
	case errors.Is(err, servicetoken.ErrNotFound):
		return http.StatusNotFound, gin.H{"error": err.Error()}
	case errors.Is(err, servicetoken.ErrRevoked), errors.Is(err, servicetoken.ErrExpired):
		return http.StatusUnauthorized, gin.H{"error": err.Error(), "valid": false}
	default:
		return http.StatusInternalServerError, gin.H{"error": fallback}
	}
}

func serviceTokenIDFromPath(path string) (string, bool) {
	for _, prefix := range []string{"/api/auth/service-tokens/", "/auth/service-tokens/"} {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		remainder := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(path, prefix), "/"))
		// Skip the /validate sub-route — it isn't a token id.
		if remainder == "" || strings.Contains(remainder, "/") || remainder == "validate" {
			return "", false
		}
		return remainder, true
	}
	return "", false
}
