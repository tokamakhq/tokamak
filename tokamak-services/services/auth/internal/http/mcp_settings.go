package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/mcpgrant"
	"tokamak/contract/insightsaccess"
	"tokamak/contract/mcpobserve"
)

// Both reads and writes bind an explicit organization. A member may read its
// switch; only org.admin at that same organization may change it.
func handleMCPSettings(c *gin.Context, authz *authorizer, service *application.MCPService, configuration bool) {
	userID, ok := mcpBrowserUser(c, authz)
	if !ok {
		return
	}
	var orgID int64
	var err error
	var settings mcpgrant.OrganizationSettings
	switch c.Request.Method {
	case http.MethodGet:
		values := c.Request.URL.Query()["organization_id"]
		if len(values) != 1 {
			writeMCPError(c, mcpgrant.ErrInvalidRequest)
			return
		}
		orgID, err = strconv.ParseInt(values[0], 10, 64)
		if err != nil || orgID <= 0 {
			writeMCPError(c, mcpgrant.ErrInvalidRequest)
			return
		}
		settings, err = service.OrganizationSettings(c.Request.Context(), userID, orgID)
	case http.MethodPut:
		var body struct {
			Enabled          *bool     `json:"enabled"`
			IdentityDomains  *[]string `json:"identity_domains"`
			LegacyEmailActor *bool     `json:"legacy_email_actor"`
			OrganizationID   int64     `json:"organization_id"`
		}
		decoder := json.NewDecoder(c.Request.Body)
		decoder.DisallowUnknownFields()
		if decoder.Decode(&body) != nil || (body.Enabled == nil && body.IdentityDomains == nil && body.LegacyEmailActor == nil) || body.OrganizationID <= 0 || c.Query("organization_id") != "" || decoder.Decode(new(any)) != io.EOF {
			writeMCPError(c, mcpgrant.ErrInvalidRequest)
			return
		}
		orgID = body.OrganizationID
		snapshot, found, snapshotErr := authz.store.PermissionSnapshot(c.Request.Context(), strconv.FormatInt(userID, 10))
		if snapshotErr != nil {
			writeMCPError(c, mcpgrant.ErrUnavailable)
			return
		}
		if !found {
			writeMCPError(c, mcpgrant.ErrForbidden)
			return
		}
		if body.IdentityDomains != nil {
			settings, err = service.SetIdentityDomains(c.Request.Context(), userID, orgID, *body.IdentityDomains, snapshot)
		}
		if err == nil && body.LegacyEmailActor != nil {
			settings, err = service.SetLegacyEmailActor(c.Request.Context(), userID, orgID, *body.LegacyEmailActor, snapshot)
		}
		if err == nil && body.Enabled != nil {
			settings, err = service.SetOrganizationSettings(c.Request.Context(), userID, orgID, *body.Enabled, snapshot)
			if err == nil {
				settings, err = service.OrganizationSettings(c.Request.Context(), userID, orgID)
			}
		}
	default:
		c.Header("Allow", "GET, PUT")
		c.Status(http.StatusMethodNotAllowed)
		return
	}
	if err != nil {
		writeMCPError(c, err)
		return
	}
	mcpobserve.FromContext(c.Request.Context()).Identity(userID, settings.OrganizationID, "")
	if configuration {
		c.JSON(http.StatusOK, gin.H{"organization_id": settings.OrganizationID, "enabled": settings.Enabled,
			"configured": service.Configured(), "resource": service.Resource(), "authorization_endpoint": service.PublicURL() + "/auth/mcp/authorize", "registration_endpoint": service.PublicURL() + "/auth/mcp/register",
			"scopes": mcpScopes(), "email_header": insightsaccess.EmailHeader})
		return
	}
	c.JSON(http.StatusOK, settings)
}
