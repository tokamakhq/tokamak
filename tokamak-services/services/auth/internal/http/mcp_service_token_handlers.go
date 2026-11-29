package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/mcpgrant"
	"tokamak/auth/internal/domain/rbac"
	"tokamak/contract"
	"tokamak/contract/insightsaccess"
	"tokamak/contract/mcpobserve"
)

// MCP service tokens over HTTP (organization-owned since that schema change;
// docs/plans/mcp-organization-tokens.md).
//
//	GET    /auth/mcp/service-tokens?organization_id=               list (org.admin there)
//	POST   /auth/mcp/service-tokens                                one-time secret (org.admin there)
//	DELETE /auth/mcp/service-tokens/{tokenId}?organization_id=     revoke (org.admin there)
//
// A token belongs to its organization, not to an agent or a person. Managing
// tokens needs org.admin at that organization. Issuing a scope additionally
// needs the permission it conveys: usage needs org.usage_limits.manage,
// insights needs org.admin.

const mcpServiceTokensPath = "/auth/mcp/service-tokens" //nolint:gosec // G101: a route path, not a credential

type mcpServiceTokenResponse struct {
	mcpgrant.ServiceToken
	Status string `json:"status"`
}

type createMCPServiceTokenRequest struct {
	OrganizationID int64    `json:"organization_id"`
	Name           string   `json:"name"`
	Scopes         []string `json:"scopes"`
	ExpiresInDays  int      `json:"expires_in_days"`
	ApplicationID  string   `json:"application_id"`
}

func toMCPServiceTokenResponses(tokens []mcpgrant.ServiceToken) []mcpServiceTokenResponse {
	now := time.Now()
	out := make([]mcpServiceTokenResponse, 0, len(tokens))
	for _, token := range tokens {
		out = append(out, mcpServiceTokenResponse{ServiceToken: token, Status: token.Status(now)})
	}
	return out
}

// issuableMCPScopes lists the scopes the caller's permissions let them issue.
func issuableMCPScopes(permissions []string) []string {
	out := []string{}
	for _, scope := range []string{insightsaccess.UsageRead, insightsaccess.InsightsRead} {
		allowed := true
		for _, permission := range insightsaccess.ServicePermissions([]string{scope}) {
			allowed = allowed && slices.Contains(permissions, permission)
		}
		if allowed {
			out = append(out, scope)
		}
	}
	return out
}

// handleMCPServiceTokens dispatches the organization token surface.
func handleMCPServiceTokens(c *gin.Context, authz *authorizer, service *application.MCPService, path string) {
	tokenID := strings.TrimPrefix(strings.TrimPrefix(path, mcpServiceTokensPath), "/")
	switch {
	case tokenID == "" && c.Request.Method == http.MethodGet:
		organizationID, ok := mcpTokenQueryOrganization(c)
		if !ok {
			return
		}
		permissions, ok := mcpTokenAdministrator(c, authz, organizationID)
		if !ok {
			return
		}
		tokens, err := service.ListServiceTokens(c.Request.Context(), organizationID)
		if err != nil {
			writeMCPServiceTokenError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"organization_id": organizationID, "tokens": toMCPServiceTokenResponses(tokens), "issuable_scopes": issuableMCPScopes(permissions), "max_active": mcpgrant.MaxActiveServiceTokens})
	case tokenID == "" && c.Request.Method == http.MethodPost:
		var body createMCPServiceTokenRequest
		decoder := json.NewDecoder(c.Request.Body)
		decoder.DisallowUnknownFields()
		if decoder.Decode(&body) != nil || body.OrganizationID <= 0 || c.Query("organization_id") != "" || decoder.Decode(new(any)) != io.EOF {
			writeMCPServiceTokenError(c, mcpgrant.ErrInvalidRequest)
			return
		}
		userID, permissions, ok := mcpTokenAdministratorUser(c, authz, body.OrganizationID)
		if !ok {
			return
		}
		token, secret, err := service.CreateServiceToken(c.Request.Context(), application.MCPServiceTokenInput{
			OrganizationID: body.OrganizationID, ActorID: userID, Name: body.Name, Scopes: body.Scopes,
			ExpiresInDays: body.ExpiresInDays, Permissions: permissions, ApplicationID: body.ApplicationID,
		})
		if err != nil {
			writeMCPServiceTokenError(c, err)
			return
		}
		c.JSON(http.StatusCreated, gin.H{"token": mcpServiceTokenResponse{ServiceToken: token, Status: token.Status(time.Now())}, "secret": secret, "endpoint": service.Resource()})
	case tokenID != "" && !strings.Contains(tokenID, "/") && c.Request.Method == http.MethodDelete:
		organizationID, ok := mcpTokenQueryOrganization(c)
		if !ok {
			return
		}
		userID, _, ok := mcpTokenAdministratorUser(c, authz, organizationID)
		if !ok {
			return
		}
		if err := service.RevokeServiceToken(c.Request.Context(), organizationID, tokenID, userID); err != nil {
			writeMCPServiceTokenError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "MCP auth route not found"})
	}
}

func mcpTokenQueryOrganization(c *gin.Context) (int64, bool) {
	values := c.Request.URL.Query()["organization_id"]
	if len(values) != 1 {
		writeMCPServiceTokenError(c, mcpgrant.ErrInvalidRequest)
		return 0, false
	}
	organizationID, err := strconv.ParseInt(values[0], 10, 64)
	if err != nil || organizationID <= 0 {
		writeMCPServiceTokenError(c, mcpgrant.ErrInvalidRequest)
		return 0, false
	}
	return organizationID, true
}

func mcpTokenAdministrator(c *gin.Context, authz *authorizer, organizationID int64) ([]string, bool) {
	_, permissions, ok := mcpTokenAdministratorUser(c, authz, organizationID)
	return permissions, ok
}

// mcpTokenAdministratorUser admits a signed-in person holding org.admin at the
// organization, and answers which of the permissions a token may convey they
// hold there.
func mcpTokenAdministratorUser(c *gin.Context, authz *authorizer, organizationID int64) (int64, []string, bool) {
	userID, ok := mcpBrowserUser(c, authz)
	if !ok {
		return 0, nil, false
	}
	snapshot, found, err := authz.store.PermissionSnapshot(c.Request.Context(), strconv.FormatInt(userID, 10))
	if err != nil {
		writeMCPError(c, mcpgrant.ErrUnavailable)
		return 0, nil, false
	}
	request := contract.AuthorizationCheckRequest{Scope: contract.ScopeRef{Kind: contract.ScopeOrg, ID: organizationID}, OrganizationID: organizationID}
	if allowed, _ := rbac.Allows(snapshot, request, []string{mcpgrant.ManagePermission}); !found || !allowed {
		c.JSON(http.StatusForbidden, gin.H{"error": "managing MCP tokens needs organization admin", "code": "permission_denied"})
		return 0, nil, false
	}
	mcpobserve.FromContext(c.Request.Context()).Identity(userID, organizationID, "")
	return userID, mcpPermissions(snapshot, organizationID), true
}

// handleMCPServiceIdentity answers the gateway for a service token on the
// MCP resource. Application-bound tokens require Act-For and live delegation.
// An unbound token without an email acts as its organization's MCP
// principal, with its scopes' fixed authority. With one — sent by the trusted
// caller holding the token, never by a model — it acts for that live member:
// the member's identity, and the member's own permissions capped by the
// token's.
func handleMCPServiceIdentity(c *gin.Context, authz *authorizer, service *application.MCPService, token string) {
	identity, err := service.ResolveService(c.Request.Context(), token)
	if err != nil {
		if errors.Is(err, mcpgrant.ErrInvalidGrant) {
			c.Header("WWW-Authenticate", `Bearer resource_metadata="`+service.PublicURL()+`/.well-known/oauth-protected-resource/v1/mcp"`)
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid_token"})
		} else {
			writeMCPError(c, err)
		}
		return
	}
	issued := identity.Token
	mcpobserve.FromContext(c.Request.Context()).Identity(issued.PrincipalUserID, issued.OrganizationID, issued.ID)
	grant := &insightsaccess.Grant{ID: issued.ID, OrganizationID: issued.OrganizationID, Scopes: issued.Scopes,
		Permissions: insightsaccess.ServicePermissions(issued.Scopes), Owner: insightsaccess.OwnerOrganization}
	if insightsaccess.ValidTokenName(issued.Name) {
		grant.TokenName = issued.Name
	}
	email := c.GetHeader(insightsaccess.EmailHeader)
	actFor := c.GetHeader(insightsaccess.ActForHeader)
	switch {
	case email != "" && actFor != "":
		c.JSON(http.StatusBadRequest, gin.H{"error": "send " + insightsaccess.ActForHeader + " or " + insightsaccess.EmailHeader + ", not both", "code": "actor_conflict"})
		return
	case actFor != "":
		handleMCPDelegatedIdentity(c, authz, service, identity, grant, actFor)
		return
	case issued.ApplicationID != "":
		// Application-bound credentials never fall back to organization or
		// legacy email authority: their only authority is live member consent.
		c.JSON(http.StatusForbidden, gin.H{"error": mcpgrant.ErrDelegation.Error(), "code": "delegation_required"})
		return
	case email == "":
		c.JSON(http.StatusOK, gin.H{"id": strconv.FormatInt(issued.PrincipalUserID, 10), "subject": "organization:" + strconv.FormatInt(issued.OrganizationID, 10), "auth_method": insightsaccess.AuthMethodService, "organization_id": issued.OrganizationID, "mcp_grant": grant})
		return
	}
	// Legacy: a member named by email, only while the organization allows it.
	if legacy, err := service.LegacyEmailActor(c.Request.Context(), issued.OrganizationID); err != nil {
		writeMCPError(c, mcpgrant.ErrUnavailable)
		return
	} else if !legacy {
		c.JSON(http.StatusForbidden, gin.H{"error": mcpgrant.ErrLegacyEmailActor.Error(), "code": "email_actor_disabled"})
		return
	}
	member, err := service.ResolveServiceMember(c.Request.Context(), identity, email)
	if err != nil {
		if errors.Is(err, mcpgrant.ErrServiceMember) {
			c.JSON(http.StatusForbidden, gin.H{"error": "no active member of this organization has the email in " + insightsaccess.EmailHeader, "code": "member_not_found"})
		} else {
			writeMCPError(c, err)
		}
		return
	}
	if authz == nil || authz.store == nil {
		writeMCPError(c, mcpgrant.ErrUnavailable)
		return
	}
	snapshot, ok, err := authz.store.PermissionSnapshot(c.Request.Context(), strconv.FormatInt(member.UserID, 10))
	if err != nil || !ok {
		writeMCPError(c, mcpgrant.ErrUnavailable)
		return
	}
	mcpobserve.FromContext(c.Request.Context()).Identity(member.UserID, issued.OrganizationID, issued.ID)
	grant.Permissions = insightsaccess.DelegatedPermissions(issued.Scopes, mcpPermissions(snapshot, issued.OrganizationID))
	grant.OnBehalfOf = insightsaccess.NormalizeEmail(member.Email)
	if requested := insightsaccess.NormalizeEmail(email); requested != grant.OnBehalfOf {
		grant.RequestedAs = requested
	}
	c.JSON(http.StatusOK, gin.H{"id": strconv.FormatInt(member.UserID, 10), "subject": member.Subject, "email": member.Email, "email_verified": true, "auth_method": insightsaccess.AuthMethodService, "organization_id": issued.OrganizationID, "rbac_version": snapshot.Version, "mcp_grant": grant})
}

// handleMCPDelegatedIdentity resolves a service token acting for a member
// by account id. The token must be issued to an application, and the member
// must hold a live delegation to it in the token's organization, which still
// has the application enabled. The grant reads as the member with the
// narrowest of the token's scopes, the delegation's scopes and the member's
// own permissions.
func handleMCPDelegatedIdentity(c *gin.Context, authz *authorizer, service *application.MCPService, identity mcpgrant.ServiceIdentity, grant *insightsaccess.Grant, actFor string) {
	issued := identity.Token
	member, err := service.ResolveDelegatedMember(c.Request.Context(), identity, actFor)
	if err != nil {
		if errors.Is(err, mcpgrant.ErrDelegation) {
			c.JSON(http.StatusForbidden, gin.H{"error": mcpgrant.ErrDelegation.Error(), "code": "delegation_required"})
		} else {
			writeMCPError(c, err)
		}
		return
	}
	scopes := insightsaccess.IntersectScopes(issued.Scopes, member.Scopes)
	if !insightsaccess.ValidServiceScopes(scopes) {
		c.JSON(http.StatusForbidden, gin.H{"error": "the delegation shares no scope with this token", "code": "delegation_scope"})
		return
	}
	if authz == nil || authz.store == nil {
		writeMCPError(c, mcpgrant.ErrUnavailable)
		return
	}
	snapshot, ok, err := authz.store.PermissionSnapshot(c.Request.Context(), strconv.FormatInt(member.UserID, 10))
	if err != nil || !ok {
		writeMCPError(c, mcpgrant.ErrUnavailable)
		return
	}
	mcpobserve.FromContext(c.Request.Context()).Identity(member.UserID, issued.OrganizationID, issued.ID)
	grant.Scopes = scopes
	grant.Permissions = insightsaccess.DelegatedPermissions(scopes, mcpPermissions(snapshot, issued.OrganizationID))
	grant.OnBehalfOf = insightsaccess.NormalizeEmail(member.Email)
	grant.ActingFor = member.PublicID
	grant.DelegationID = member.DelegationID
	grant.ApplicationID = issued.ApplicationID
	c.JSON(http.StatusOK, gin.H{"id": strconv.FormatInt(member.UserID, 10), "subject": member.Subject, "email": member.Email, "email_verified": true, "auth_method": insightsaccess.AuthMethodService, "organization_id": issued.OrganizationID, "rbac_version": snapshot.Version, "mcp_grant": grant})
}

func writeMCPServiceTokenError(c *gin.Context, err error) {
	table := []struct {
		target error
		status int
		code   string
	}{
		{mcpgrant.ErrServiceTokenLimit, http.StatusConflict, "token_limit"},
		{mcpgrant.ErrServiceTokenNotFound, http.StatusNotFound, "token_not_found"},
		{mcpgrant.ErrServiceTokenScope, http.StatusBadRequest, "invalid_scopes"},
		{mcpgrant.ErrServiceTokenIssuer, http.StatusForbidden, "permission_denied"},
		{mcpgrant.ErrServiceTokenExpiry, http.StatusBadRequest, "invalid_expiry"},
		{mcpgrant.ErrServiceTokenName, http.StatusBadRequest, "invalid_name"},
		{mcpgrant.ErrDisabled, http.StatusConflict, "mcp_disabled"},
		{mcpgrant.ErrForbidden, http.StatusConflict, "organization_unavailable"},
		{mcpgrant.ErrInvalidRequest, http.StatusBadRequest, "invalid_request"},
		{mcpgrant.ErrUnavailable, http.StatusServiceUnavailable, "mcp_unavailable"},
	}
	for _, row := range table {
		if errors.Is(err, row.target) {
			c.JSON(row.status, gin.H{"error": err.Error(), "code": row.code})
			return
		}
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": "MCP token request failed", "code": "internal_error"})
}
