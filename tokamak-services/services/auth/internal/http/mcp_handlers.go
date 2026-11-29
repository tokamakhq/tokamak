package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/mcpgrant"
	"tokamak/auth/internal/domain/rbac"
	"tokamak/contract"
	"tokamak/contract/insightsaccess"
	"tokamak/contract/mcpobserve"
)

var mcpOAuthLimiter = newRateLimiter(120, time.Minute)
var mcpOAuthGlobalLimiter = newRateLimiter(6000, time.Minute)
var mcpApprovalLimiter = newRateLimiter(10, time.Minute)

// Dynamic client registration is unauthenticated: per-address and global
// limits bound how fast anyone can fill the table (cleanup empties unused
// registrations after a day).
var mcpRegisterLimiter = newRateLimiter(20, time.Minute)
var mcpRegisterGlobalLimiter = newRateLimiter(600, time.Minute)

const mcpRegisterMaxBody = 8 << 10

func handleMCPRoutes(c *gin.Context, authz *authorizer, service *application.MCPService) bool {
	path := strings.TrimPrefix(c.Request.URL.Path, "/api")
	if !strings.HasPrefix(path, "/auth/mcp/") && !strings.HasPrefix(path, "/.well-known/oauth-") {
		return false
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
	if path == "/auth/mcp/organization-settings" || (path == "/auth/mcp/config" && c.Request.Method == http.MethodGet) {
		handleMCPSettings(c, authz, service, path == "/auth/mcp/config")
		return true
	}
	if path == mcpServiceTokensPath || strings.HasPrefix(path, mcpServiceTokensPath+"/") {
		handleMCPServiceTokens(c, authz, service, path)
		return true
	}
	if service == nil || !service.Configured() {
		c.JSON(http.StatusNotFound, gin.H{"error": "MCP connection endpoints are not configured", "code": "mcp_unavailable"})
		return true
	}
	switch {
	case c.Request.Method == http.MethodGet && path == "/.well-known/oauth-protected-resource/v1/mcp":
		c.JSON(http.StatusOK, gin.H{"resource": service.Resource(), "authorization_servers": []string{service.PublicURL()}, "scopes_supported": mcpScopes(), "bearer_methods_supported": []string{"header"}})
	case c.Request.Method == http.MethodGet && path == "/.well-known/oauth-authorization-server":
		c.JSON(http.StatusOK, gin.H{"issuer": service.PublicURL(), "authorization_endpoint": service.PublicURL() + "/auth/mcp/authorize", "token_endpoint": service.PublicURL() + "/auth/mcp/token", "registration_endpoint": service.PublicURL() + "/auth/mcp/register", "response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"}, "token_endpoint_auth_methods_supported": []string{"none"}, "code_challenge_methods_supported": []string{"S256"}, "scopes_supported": mcpScopes()})
	case c.Request.Method == http.MethodGet && path == "/auth/mcp/authorize":
		handleMCPAuthorizeRedirect(c, service)
	case c.Request.Method == http.MethodPost && path == "/auth/mcp/authorize":
		handleMCPApprove(c, authz, service)
	case c.Request.Method == http.MethodPost && path == "/auth/mcp/token":
		handleMCPToken(c, service)
	case c.Request.Method == http.MethodPost && path == "/auth/mcp/register":
		handleMCPRegister(c, service)
	case c.Request.Method == http.MethodGet && strings.HasPrefix(path, "/auth/mcp/clients/"):
		handleMCPClient(c, authz, service, strings.TrimPrefix(path, "/auth/mcp/clients/"))
	case c.Request.Method == http.MethodGet && path == "/auth/mcp/identity":
		handleMCPIdentity(c, authz, service)
	case c.Request.Method == http.MethodGet && path == "/auth/mcp/connections":
		handleMCPConnections(c, authz, service)
	case c.Request.Method == http.MethodDelete && strings.HasPrefix(path, "/auth/mcp/connections/"):
		userID, ok := mcpBrowserUser(c, authz)
		if ok {
			if err := service.Revoke(c.Request.Context(), userID, strings.TrimPrefix(path, "/auth/mcp/connections/")); err != nil {
				writeMCPError(c, err)
			} else {
				c.Status(http.StatusNoContent)
			}
		}
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "MCP auth route not found"})
	}
	return true
}

func mcpScopes() []string {
	return []string{insightsaccess.UsageRead, insightsaccess.InsightsRead, insightsaccess.SummariesRead}
}

// mcpAuthorizationQuery reads an authorization request. organization_id is
// optional; one that is present must be a positive integer (-1 refuses it).
func mcpAuthorizationQuery(query url.Values) application.MCPAuthorizeRequest {
	var organizationID int64
	if raw, present := query["organization_id"]; present {
		parsed, err := strconv.ParseInt(raw[0], 10, 64)
		if err != nil || parsed <= 0 {
			parsed = -1
		}
		organizationID = parsed
	}
	return application.MCPAuthorizeRequest{ClientID: query.Get("client_id"), RedirectURI: query.Get("redirect_uri"), ResponseType: query.Get("response_type"), CodeChallenge: query.Get("code_challenge"), CodeChallengeMethod: query.Get("code_challenge_method"), Resource: query.Get("resource"), Scope: query.Get("scope"), State: query.Get("state"), OrganizationID: organizationID}
}

func handleMCPAuthorizeRedirect(c *gin.Context, service *application.MCPService) {
	// Parse the raw query once and refuse it if any pair fails to decode:
	// URL.Query() silently drops such a pair, which would turn a malformed
	// scope into an absent one and hand out the default scope.
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		writeMCPError(c, mcpgrant.ErrInvalidRequest)
		return
	}
	for _, values := range query {
		if len(values) != 1 {
			writeMCPError(c, mcpgrant.ErrInvalidRequest)
			return
		}
	}
	if err := service.ValidateAuthorization(c.Request.Context(), mcpAuthorizationQuery(query)); err != nil {
		writeMCPError(c, err)
		return
	}
	// A client that sends no scope gets the default; the consent page shows
	// what it would grant.
	query.Set("scope", application.MCPRequestedScope(query.Get("scope")))
	redirect := service.AppURL() + "/mcp/authorize?" + query.Encode()
	c.Header("Referrer-Policy", "no-referrer")
	c.Redirect(http.StatusFound, redirect)
}

func mcpBrowserUser(c *gin.Context, authz *authorizer) (int64, bool) {
	if authz == nil || authz.store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "identity unavailable"})
		return 0, false
	}
	actor, valid, err := authz.storeIdentity(c.Request.Context(), c.Request.Header)
	if err != nil && !credentialRejected(err) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "identity unavailable"})
		return 0, false
	}
	userID, parseErr := strconv.ParseInt(actor.ID, 10, 64)
	if err != nil || !valid || parseErr != nil || userID <= 0 || (actor.AuthMethod != "jwt" && actor.AuthMethod != "oidc") || actor.ServiceAccountID != "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "account login required"})
		return 0, false
	}
	return userID, true
}

func handleMCPApprove(c *gin.Context, authz *authorizer, service *application.MCPService) {
	userID, ok := mcpBrowserUser(c, authz)
	if !ok {
		return
	}
	if !mcpApprovalLimiter.allow(strconv.FormatInt(userID, 10)) {
		c.Header("Retry-After", "60")
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "too many authorization attempts"})
		return
	}
	var request struct {
		application.MCPAuthorizeRequest
		Approve *bool `json:"approve"`
	}
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || request.Approve == nil || decoder.Decode(new(any)) != io.EOF {
		writeMCPError(c, mcpgrant.ErrInvalidRequest)
		return
	}
	if err := service.ValidateAuthorization(c.Request.Context(), request.MCPAuthorizeRequest); err != nil {
		writeMCPError(c, err)
		return
	}
	if !*request.Approve {
		c.JSON(http.StatusOK, gin.H{"redirect_uri": application.MCPCallback(request.RedirectURI, url.Values{"error": {"access_denied"}, "state": {request.State}, "iss": {service.PublicURL()}})})
		return
	}
	redirect, err := service.Authorize(c.Request.Context(), userID, request.MCPAuthorizeRequest)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	mcpobserve.FromContext(c.Request.Context()).Identity(userID, request.OrganizationID, "")
	c.JSON(http.StatusOK, gin.H{"redirect_uri": redirect})
}

// handleMCPRegister is RFC 7591 dynamic client registration for public MCP
// clients. It needs no credential: a registration grants nothing until a
// member approves a connection on the consent page.
func handleMCPRegister(c *gin.Context, service *application.MCPService) {
	if !mcpRegisterLimiter.allow(c.ClientIP()) || !mcpRegisterGlobalLimiter.allow("global") {
		c.Header("Retry-After", "60")
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "slow_down"})
		return
	}
	if c.ContentType() != "application/json" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_client_metadata", "error_description": "Content-Type must be application/json"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, mcpRegisterMaxBody)
	var request application.MCPRegistrationRequest
	decoder := json.NewDecoder(c.Request.Body)
	err := decoder.Decode(&request)
	if err == nil {
		// One JSON object and nothing after it. Read on to the end so a
		// body padded past the cap is reported as too large.
		if trailing := decoder.Decode(new(any)); trailing != io.EOF {
			err = trailing
			if err == nil {
				err = errors.New("trailing JSON value")
			}
		}
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "invalid_client_metadata", "error_description": "registration body too large"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_client_metadata", "error_description": "registration body must be one JSON object"})
		return
	}
	registration, err := service.Register(c.Request.Context(), request)
	switch {
	case errors.Is(err, mcpgrant.ErrInvalidRedirectURI):
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_redirect_uri", "error_description": "redirect_uris must be 1 to 10 https URIs or http loopback URIs (127.0.0.1, localhost, [::1]) without fragment; a query may not use code, state, iss or error parameters"})
	case errors.Is(err, mcpgrant.ErrInvalidClientMetadata):
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_client_metadata", "error_description": "only public clients (token_endpoint_auth_method none) using authorization_code and refresh_token with response type code are supported"})
	case err != nil:
		writeMCPError(c, err)
	default:
		c.JSON(http.StatusCreated, registration)
	}
}

// handleMCPClient tells the consent page which client asks for access and
// whether Tokamak vouches for it.
func handleMCPClient(c *gin.Context, authz *authorizer, service *application.MCPService, clientID string) {
	if _, ok := mcpBrowserUser(c, authz); !ok {
		return
	}
	if clientID == "" || len(clientID) > 128 || strings.Contains(clientID, "/") {
		writeMCPError(c, mcpgrant.ErrInvalidRequest)
		return
	}
	client, err := service.Client(c.Request.Context(), clientID)
	if errors.Is(err, mcpgrant.ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "client_not_found"})
		return
	}
	if err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, client)
}

func handleMCPToken(c *gin.Context, service *application.MCPService) {
	if !mcpOAuthLimiter.allow(c.ClientIP()) || !mcpOAuthGlobalLimiter.allow("global") {
		c.Header("Retry-After", "60")
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "slow_down"})
		return
	}
	if c.ContentType() != "application/x-www-form-urlencoded" {
		writeMCPError(c, mcpgrant.ErrInvalidRequest)
		return
	}
	if err := c.Request.ParseForm(); err != nil {
		writeMCPError(c, mcpgrant.ErrInvalidRequest)
		return
	}
	form := c.Request.PostForm
	for _, values := range form {
		if len(values) != 1 {
			writeMCPError(c, mcpgrant.ErrInvalidRequest)
			return
		}
	}
	response, err := service.Exchange(c.Request.Context(), application.MCPTokenRequest{GrantType: form.Get("grant_type"), ClientID: form.Get("client_id"), Resource: form.Get("resource"), Code: form.Get("code"), RedirectURI: form.Get("redirect_uri"), CodeVerifier: form.Get("code_verifier"), RefreshToken: form.Get("refresh_token")})
	if err != nil {
		writeMCPError(c, err)
		return
	}
	mcpobserve.FromContext(c.Request.Context()).Identity(response.UserID, response.OrganizationID, response.GrantID)
	c.JSON(http.StatusOK, response)
}

func handleMCPIdentity(c *gin.Context, authz *authorizer, service *application.MCPService) {
	if token := bearerToken(c.GetHeader("Authorization")); application.IsServiceToken(token) {
		handleMCPServiceIdentity(c, authz, service, token)
		return
	}
	identity, err := service.Resolve(c.Request.Context(), bearerToken(c.GetHeader("Authorization")))
	if err != nil {
		if errors.Is(err, mcpgrant.ErrInvalidGrant) {
			c.Header("WWW-Authenticate", `Bearer resource_metadata="`+service.PublicURL()+`/.well-known/oauth-protected-resource/v1/mcp"`)
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid_token"})
		} else {
			writeMCPError(c, err)
		}
		return
	}
	mcpobserve.FromContext(c.Request.Context()).Identity(identity.UserID, identity.Grant.OrganizationID, identity.Grant.ID)
	// A person's OAuth grant names its account, so a standard MCP client
	// sends no email header; one that is sent must name that account.
	// Presence decides, not content: a supplied blank email is a mismatch.
	if values, present := c.Request.Header[http.CanonicalHeaderKey(insightsaccess.EmailHeader)]; present && (len(values) != 1 || insightsaccess.NormalizeEmail(values[0]) == "" || insightsaccess.NormalizeEmail(values[0]) != insightsaccess.NormalizeEmail(identity.Email)) {
		c.JSON(http.StatusForbidden, gin.H{"error": "caller email must match the authenticated account", "code": "email_mismatch"})
		return
	}
	if authz == nil || authz.store == nil {
		writeMCPError(c, mcpgrant.ErrUnavailable)
		return
	}
	snapshot, ok, err := authz.store.PermissionSnapshot(c.Request.Context(), strconv.FormatInt(identity.UserID, 10))
	if err != nil || !ok {
		writeMCPError(c, mcpgrant.ErrUnavailable)
		return
	}
	grant := &insightsaccess.Grant{ID: identity.Grant.ID, OrganizationID: identity.Grant.OrganizationID, Scopes: identity.Grant.Scopes, Permissions: mcpPermissions(snapshot, identity.Grant.OrganizationID)}
	// Resolve checks the persisted verification state on every HTTP message.
	c.JSON(http.StatusOK, gin.H{"id": strconv.FormatInt(identity.UserID, 10), "subject": identity.Subject, "email": identity.Email, "email_verified": true, "auth_method": "mcp", "organization_id": grant.OrganizationID, "rbac_version": snapshot.Version, "mcp_grant": grant})
}

// mcpPermissions is the organization read authority a member's live roles
// hold on the MCP resource.
func mcpPermissions(snapshot rbac.Snapshot, organizationID int64) []string {
	permissions := []string{}
	for _, permission := range []string{insightsaccess.UsagePermission, insightsaccess.InsightsPermission} {
		request := contract.AuthorizationCheckRequest{Scope: contract.ScopeRef{Kind: contract.ScopeOrg, ID: organizationID}, OrganizationID: organizationID}
		if allowed, _ := rbac.Allows(snapshot, request, []string{permission}); allowed {
			permissions = append(permissions, permission)
		}
	}
	return permissions
}

func handleMCPConnections(c *gin.Context, authz *authorizer, service *application.MCPService) {
	userID, ok := mcpBrowserUser(c, authz)
	if !ok {
		return
	}
	organizationID, _ := strconv.ParseInt(c.Query("organization_id"), 10, 64)
	grants, err := service.List(c.Request.Context(), userID, organizationID)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"organization_id": organizationID, "connections": grants})
}

func writeMCPError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, mcpgrant.ErrConnectionLimit):
		c.JSON(http.StatusConflict, gin.H{"error": "connection_limit", "message": "Revoke an unused MCP connection before creating another."})
	case errors.Is(err, mcpgrant.ErrInvalidRequest):
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
	case errors.Is(err, mcpgrant.ErrInvalidClient):
		// RFC 6749 §5.2: an unknown client is 401 invalid_client. MCP clients
		// drop their cached registration on it and register again.
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid_client", "error_description": "This client's registration is unknown or expired. Reconnect the server in your MCP client to register again."})
	case errors.Is(err, mcpgrant.ErrIdentityDomains):
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_identity_domains", "message": mcpgrant.ErrIdentityDomains.Error()})
	case errors.Is(err, mcpgrant.ErrInvalidGrant):
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_grant"})
	case errors.Is(err, mcpgrant.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "connection_not_found"})
	case errors.Is(err, mcpgrant.ErrDisabled):
		c.JSON(http.StatusForbidden, gin.H{"error": "mcp_disabled", "message": "An organization administrator must enable MCP in Organization settings."})
	case errors.Is(err, mcpgrant.ErrForbidden):
		c.JSON(http.StatusForbidden, gin.H{"error": "access_denied"})
	default:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "temporarily_unavailable"})
	}
}

func startMCPCleanup(ctx context.Context, service *application.MCPService) {
	if !service.Configured() {
		return
	}
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := service.Cleanup(ctx); err != nil && ctx.Err() == nil {
					log.Warn().Err(err).Msg("MCP grant cleanup failed")
				}
			}
		}
	}()
}
