package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/sso"
)

// ssoDiscoverLimiter bounds the unauthenticated discovery probe, which tells
// a caller whether a domain uses single sign-on.
var ssoDiscoverLimiter = newRateLimiter(60, time.Minute)

type ssoConnectionResponse struct {
	ID              string                          `json:"id"`
	Alias           string                          `json:"alias"`
	Protocol        string                          `json:"protocol"`
	DisplayName     string                          `json:"display_name"`
	MetadataURL     string                          `json:"metadata_url"`
	ClientID        string                          `json:"client_id,omitempty"`
	Domains         []string                        `json:"domains"`
	Enabled         bool                            `json:"enabled"`
	Enforced        bool                            `json:"enforced"`
	ServiceProvider application.ServiceProviderInfo `json:"service_provider"`
	CreatedAt       time.Time                       `json:"created_at"`
	UpdatedAt       time.Time                       `json:"updated_at"`
}

func toSSOResponse(svc *application.SSOService, c *sso.Connection) ssoConnectionResponse {
	domains := c.Domains
	if domains == nil {
		domains = []string{}
	}
	return ssoConnectionResponse{
		ID: c.PublicID, Alias: c.Alias, Protocol: c.Protocol, DisplayName: c.DisplayName, MetadataURL: c.MetadataURL,
		ClientID: c.ClientID, Domains: domains, Enabled: c.Enabled, Enforced: c.Enforced,
		ServiceProvider: svc.ServiceProvider(c.OrganizationID), CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
	}
}

func writeSSOError(c *gin.Context, err error) {
	status, code := http.StatusInternalServerError, "sso_request_failed"
	msg := "single sign-on request failed"
	switch {
	case errors.Is(err, sso.ErrInvalid):
		status, code, msg = http.StatusBadRequest, "invalid_sso_connection", strings.TrimPrefix(err.Error(), sso.ErrInvalid.Error()+": ")
	case errors.Is(err, sso.ErrNotFound):
		status, code, msg = http.StatusNotFound, "not_found", "this organization has no single sign-on connection"
	case errors.Is(err, sso.ErrDomainTaken):
		status, code, msg = http.StatusConflict, "sso_domain_taken", err.Error()
	case errors.Is(err, sso.ErrProvider):
		status, code, msg = http.StatusBadGateway, "sso_provider_failed", err.Error()
	}
	c.JSON(status, gin.H{"error": msg, "code": code})
}

// handleSSORoutes serves organization single sign-on:
//
//	POST /auth/sso/discover {"email"}               public: which provider a domain uses
//	GET|PUT|DELETE /api/auth/internal/sso-connections/{orgId}
//	DELETE /api/auth/internal/sso-connections/{orgId}/domains/{domain}
//
// The internal routes take core's service token. Core has already checked the
// caller is the organization's admin and that every domain is verified for it.
func handleSSORoutes(c *gin.Context, svc *application.SSOService, tokens *application.ServiceTokenService) bool {
	if svc == nil {
		return false
	}
	path := strings.TrimPrefix(c.Request.URL.Path, "/api")
	if path == "/auth/sso/discover" && c.Request.Method == http.MethodPost {
		handleSSODiscover(c, svc)
		return true
	}
	const prefix = "/auth/internal/sso-connections/"
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(path, prefix), "/")
	orgID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || orgID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "organization id must be a positive integer"})
		return true
	}
	if _, ok := requireServiceToken(c, tokens, "tokamak-auth"); !ok {
		return true
	}
	ctx := c.Request.Context()
	switch {
	case len(parts) == 1 && c.Request.Method == http.MethodGet:
		conn, err := svc.Get(ctx, orgID)
		if err != nil {
			writeSSOError(c, err)
			return true
		}
		if conn == nil {
			c.JSON(http.StatusOK, gin.H{"connection": nil, "service_provider": svc.ServiceProvider(orgID)})
			return true
		}
		c.JSON(http.StatusOK, gin.H{"connection": toSSOResponse(svc, conn), "service_provider": svc.ServiceProvider(orgID)})
	case len(parts) == 1 && c.Request.Method == http.MethodPut:
		var in application.SSOInput
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid single sign-on body", "code": "invalid_sso_connection"})
			return true
		}
		conn, err := svc.Save(ctx, orgID, in)
		if err != nil {
			writeSSOError(c, err)
			return true
		}
		c.JSON(http.StatusOK, gin.H{"connection": toSSOResponse(svc, conn), "service_provider": svc.ServiceProvider(orgID)})
	case len(parts) == 1 && c.Request.Method == http.MethodDelete:
		if err := svc.Delete(ctx, orgID); err != nil {
			writeSSOError(c, err)
			return true
		}
		c.Status(http.StatusNoContent)
	case len(parts) == 3 && parts[1] == "domains" && c.Request.Method == http.MethodDelete:
		if err := svc.RemoveDomain(ctx, orgID, parts[2]); err != nil {
			writeSSOError(c, err)
			return true
		}
		c.Status(http.StatusNoContent)
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "auth route not found"})
	}
	return true
}

func handleSSODiscover(c *gin.Context, svc *application.SSOService) {
	credentialCacheHeaders(c)
	if !ssoDiscoverLimiter.allow(c.ClientIP()) {
		rateLimited(c)
		return
	}
	var req struct {
		Email string `json:"email"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<10)
	if err := c.ShouldBindJSON(&req); err != nil || sso.EmailDomain(req.Email) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "enter your work email address", "code": "invalid_email"})
		return
	}
	conn, err := svc.Discover(c.Request.Context(), req.Email)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "single sign-on lookup failed", "code": "sso_unavailable"})
		return
	}
	if conn == nil {
		c.JSON(http.StatusOK, gin.H{"sso": false})
		return
	}
	c.JSON(http.StatusOK, gin.H{"sso": true, "provider": conn.Alias, "display_name": conn.DisplayName, "enforced": conn.Enforced})
}

// handleSSOLoginGuard refuses a password sign-in or an emailed-code request
// for a domain whose organization requires its own SSO, with the provider to
// use instead. The session check in the store refuses such credentials anyway;
// this only answers early and explains. It never consumes the request: on
// anything but a refusal the body is restored for the real handler.
func handleSSOLoginGuard(c *gin.Context, svc *application.SSOService) bool {
	if svc == nil || c.Request.Method != http.MethodPost {
		return false
	}
	path := strings.TrimPrefix(c.Request.URL.Path, "/api")
	if path != "/auth/password/login" && path != "/auth/email-code/start" {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 16<<10))
	c.Request.Body = io.NopCloser(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	var req struct {
		Email string `json:"email"`
	}
	if json.Unmarshal(raw, &req) != nil {
		return false
	}
	if checkErr := svc.CheckLogin(c.Request.Context(), req.Email, ""); errors.Is(checkErr, sso.ErrRequired) {
		conn, _ := svc.Discover(c.Request.Context(), req.Email)
		body := gin.H{"error": "Your organization requires single sign-on for this email address.", "code": "sso_required"}
		if conn != nil {
			body["provider"], body["display_name"] = conn.Alias, conn.DisplayName
		}
		credentialCacheHeaders(c)
		c.JSON(http.StatusForbidden, body)
		return true
	}
	return false
}
