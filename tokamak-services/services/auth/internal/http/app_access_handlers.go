package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/appaccess"
)

// Connected applications (domain/appaccess).
//
//	POST /auth/apps/eligibility                 application's realm token
//	GET|PUT /auth/apps/organization             org.admin (session)
//	POST /auth/apps/directory-tokens            org.admin (session)
//	DELETE /auth/apps/directory-tokens/{id}     org.admin (session)
//	GET|POST /auth/apps/delegations             the member (session)
//	DELETE /auth/apps/delegations/{id}          the member (session)
//	GET /auth/directory/v1/members              directory token
//	GET /auth/directory/v1/events               directory token
const (
	appsPrefix      = "/auth/apps/"
	directoryPrefix = "/auth/directory/v1/"
)

func handleAppAccessRoutes(c *gin.Context, authz *authorizer, svc *application.AppAccessService) bool {
	path := strings.TrimPrefix(c.Request.URL.Path, "/api")
	if !strings.HasPrefix(path, appsPrefix) && !strings.HasPrefix(path, directoryPrefix) {
		return false
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
	if !svc.Configured() {
		c.JSON(http.StatusNotFound, gin.H{"error": "no applications are registered on this deployment", "code": "applications_unavailable"})
		return true
	}
	method := c.Request.Method
	switch {
	case path == appsPrefix+"eligibility" && (method == http.MethodPost || method == http.MethodGet):
		handleAppEligibility(c, svc)
	case path == appsPrefix+"organization" && (method == http.MethodGet || method == http.MethodPut):
		handleOrganizationApplications(c, authz, svc)
	case path == appsPrefix+"directory-tokens" && method == http.MethodPost:
		handleCreateDirectoryToken(c, authz, svc)
	case strings.HasPrefix(path, appsPrefix+"directory-tokens/") && method == http.MethodDelete:
		handleRevokeDirectoryToken(c, authz, svc, strings.TrimPrefix(path, appsPrefix+"directory-tokens/"))
	case path == appsPrefix+"delegations" && (method == http.MethodGet || method == http.MethodPost):
		handleDelegations(c, authz, svc)
	case strings.HasPrefix(path, appsPrefix+"delegations/") && method == http.MethodDelete:
		userID, ok := mcpBrowserUser(c, authz)
		if !ok {
			return true
		}
		if err := svc.RevokeDelegation(c.Request.Context(), userID, strings.TrimPrefix(path, appsPrefix+"delegations/")); err != nil {
			writeAppAccessError(c, err)
			return true
		}
		c.Status(http.StatusNoContent)
	case path == directoryPrefix+"members" && method == http.MethodGet:
		handleDirectory(c, svc, func(caller application.DirectoryCaller, limit int) (any, error) {
			return svc.Members(c.Request.Context(), caller, c.Query("page_token"), limit)
		})
	case path == directoryPrefix+"events" && method == http.MethodGet:
		handleDirectory(c, svc, func(caller application.DirectoryCaller, limit int) (any, error) {
			return svc.Events(c.Request.Context(), caller, c.Query("cursor"), limit)
		})
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "application route not found"})
	}
	return true
}

// handleAppEligibility answers for the realm token in Authorization. 401 is
// a token the application must not trust; 503 is "unknown": the application
// must deny until it gets an answer.
func handleAppEligibility(c *gin.Context, svc *application.AppAccessService) {
	org := c.Query("organization_id")
	if c.Request.Method == http.MethodPost && c.Request.ContentLength != 0 {
		var body struct {
			OrganizationID string `json:"organization_id"`
		}
		decoder := json.NewDecoder(c.Request.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeAppAccessError(c, appaccess.ErrInvalid)
			return
		}
		if body.OrganizationID != "" {
			org = body.OrganizationID
		}
	}
	answer, err := svc.Eligibility(c.Request.Context(), bearerToken(c.GetHeader("Authorization")), strings.TrimSpace(org))
	switch {
	case errors.Is(err, application.ErrAppToken):
		c.Header("WWW-Authenticate", `Bearer error="invalid_token"`)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "the token is not valid for a registered application", "code": "invalid_token"})
	case err != nil:
		log.Warn().Err(err).Msg("application eligibility unavailable")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "eligibility is unavailable; deny until it answers", "code": "eligibility_unavailable",
			"decision": gin.H{"result": appaccess.ResultUnknown}})
	default:
		c.JSON(http.StatusOK, answer)
	}
}

func readOrgID(raw string) (int64, bool) {
	id, err := strconv.ParseInt(raw, 10, 64)
	return id, err == nil && id > 0
}

func handleOrganizationApplications(c *gin.Context, authz *authorizer, svc *application.AppAccessService) {
	userID, ok := mcpBrowserUser(c, authz)
	if !ok {
		return
	}
	var orgID int64
	var body struct {
		OrganizationID int64  `json:"organization_id"`
		ApplicationID  string `json:"application_id"`
		Enabled        *bool  `json:"enabled"`
	}
	if c.Request.Method == http.MethodPut {
		if !decodeStrict(c, &body) || body.OrganizationID <= 0 || body.ApplicationID == "" || body.Enabled == nil {
			writeAppAccessError(c, appaccess.ErrInvalid)
			return
		}
		orgID = body.OrganizationID
	} else if orgID, ok = readOrgID(c.Query("organization_id")); !ok {
		writeAppAccessError(c, appaccess.ErrInvalid)
		return
	}
	snapshot, found, err := authz.store.PermissionSnapshot(c.Request.Context(), strconv.FormatInt(userID, 10))
	if err != nil {
		writeAppAccessError(c, err)
		return
	}
	if !found {
		writeAppAccessError(c, appaccess.ErrForbidden)
		return
	}
	if c.Request.Method == http.MethodPut {
		if err := svc.SetApplicationEnabled(c.Request.Context(), userID, orgID, body.ApplicationID, *body.Enabled, snapshot); err != nil {
			writeAppAccessError(c, err)
			return
		}
	}
	apps, tokens, err := svc.OrganizationApplications(c.Request.Context(), userID, orgID, snapshot)
	if err != nil {
		writeAppAccessError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"organization_id": orgID, "applications": apps, "directory_tokens": tokens,
		"max_active_directory_tokens": appaccess.MaxActiveDirectoryTokens, "eligibility_endpoint": "/auth/apps/eligibility",
		"directory_endpoint": strings.TrimSuffix(directoryPrefix, "/")})
}

func handleCreateDirectoryToken(c *gin.Context, authz *authorizer, svc *application.AppAccessService) {
	userID, ok := mcpBrowserUser(c, authz)
	if !ok {
		return
	}
	var body struct {
		OrganizationID int64  `json:"organization_id"`
		ApplicationID  string `json:"application_id"`
		Name           string `json:"name"`
		ExpiresInDays  int    `json:"expires_in_days"`
	}
	if !decodeStrict(c, &body) || body.OrganizationID <= 0 {
		writeAppAccessError(c, appaccess.ErrInvalid)
		return
	}
	snapshot, found, err := authz.store.PermissionSnapshot(c.Request.Context(), strconv.FormatInt(userID, 10))
	if err != nil || !found {
		writeAppAccessError(c, appaccess.ErrForbidden)
		return
	}
	token, secret, err := svc.CreateDirectoryToken(c.Request.Context(), userID, body.OrganizationID, body.ApplicationID, body.Name, body.ExpiresInDays, snapshot)
	if err != nil {
		writeAppAccessError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"token": token, "secret": secret})
}

func handleRevokeDirectoryToken(c *gin.Context, authz *authorizer, svc *application.AppAccessService, tokenID string) {
	userID, ok := mcpBrowserUser(c, authz)
	if !ok {
		return
	}
	orgID, ok := readOrgID(c.Query("organization_id"))
	if !ok || tokenID == "" || strings.Contains(tokenID, "/") {
		writeAppAccessError(c, appaccess.ErrInvalid)
		return
	}
	snapshot, found, err := authz.store.PermissionSnapshot(c.Request.Context(), strconv.FormatInt(userID, 10))
	if err != nil || !found {
		writeAppAccessError(c, appaccess.ErrForbidden)
		return
	}
	if err := svc.RevokeDirectoryToken(c.Request.Context(), userID, orgID, tokenID, snapshot); err != nil {
		writeAppAccessError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func handleDelegations(c *gin.Context, authz *authorizer, svc *application.AppAccessService) {
	userID, ok := mcpBrowserUser(c, authz)
	if !ok {
		return
	}
	if c.Request.Method == http.MethodPost {
		var body struct {
			OrganizationID string   `json:"organization_id"`
			ApplicationID  string   `json:"application_id"`
			Scopes         []string `json:"scopes"`
			ExpiresInDays  int      `json:"expires_in_days"`
		}
		if !decodeStrict(c, &body) || body.OrganizationID == "" {
			writeAppAccessError(c, appaccess.ErrInvalid)
			return
		}
		created, err := svc.CreateDelegation(c.Request.Context(), userID, body.OrganizationID, body.ApplicationID, body.Scopes, body.ExpiresInDays)
		if err != nil {
			writeAppAccessError(c, err)
			return
		}
		c.JSON(http.StatusCreated, gin.H{"delegation": created})
		return
	}
	delegations, err := svc.ListDelegations(c.Request.Context(), userID)
	if err != nil {
		writeAppAccessError(c, err)
		return
	}
	available, err := svc.AvailableApplications(c.Request.Context(), userID)
	if err != nil {
		writeAppAccessError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"delegations": delegations, "available": available, "scopes": appaccess.DelegationScopes(),
		"max_days": appaccess.MaxDelegationDays, "default_days": appaccess.DefaultDelegationDays})
}

func handleDirectory(c *gin.Context, svc *application.AppAccessService, read func(application.DirectoryCaller, int) (any, error)) {
	caller, err := svc.ResolveDirectoryToken(c.Request.Context(), bearerToken(c.GetHeader("Authorization")))
	if err != nil {
		if errors.Is(err, appaccess.ErrForbidden) {
			c.Header("WWW-Authenticate", `Bearer error="invalid_token"`)
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid, expired or revoked directory token, or the application is no longer enabled", "code": "invalid_token"})
			return
		}
		writeAppAccessError(c, err)
		return
	}
	limit := 0
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeAppAccessError(c, appaccess.ErrInvalid)
			return
		}
		limit = n
	}
	page, err := read(caller, limit)
	if err != nil {
		writeAppAccessError(c, err)
		return
	}
	c.JSON(http.StatusOK, page)
}

func decodeStrict(c *gin.Context, dst any) bool {
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst) == nil && decoder.Decode(new(any)) == io.EOF
}

func writeAppAccessError(c *gin.Context, err error) {
	table := []struct {
		target error
		status int
		code   string
	}{
		{appaccess.ErrInvalid, http.StatusBadRequest, "invalid_request"},
		{appaccess.ErrUnknownApplication, http.StatusNotFound, "unknown_application"},
		{appaccess.ErrForbidden, http.StatusForbidden, "permission_denied"},
		{appaccess.ErrNotMember, http.StatusForbidden, "not_a_member"},
		{appaccess.ErrNotEnabled, http.StatusConflict, "application_not_enabled"},
		{appaccess.ErrTokenLimit, http.StatusConflict, "token_limit"},
		{appaccess.ErrNotFound, http.StatusNotFound, "not_found"},
		{appaccess.ErrCursorExpired, http.StatusGone, "cursor_expired"},
	}
	for _, entry := range table {
		if errors.Is(err, entry.target) {
			c.JSON(entry.status, gin.H{"error": err.Error(), "code": entry.code})
			return
		}
	}
	log.Warn().Err(err).Str("path", c.Request.URL.Path).Msg("application access failed")
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "application access is unavailable", "code": "unavailable"})
}

// startAppEventPrune trims the change feed to its retention window, hourly.
func startAppEventPrune(ctx context.Context, svc *application.AppAccessService) {
	if !svc.Configured() {
		return
	}
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			if n, err := svc.PruneEvents(ctx); err != nil {
				log.Warn().Err(err).Msg("identity event prune failed")
			} else if n > 0 {
				log.Info().Int64("events", n).Msg("identity events pruned")
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}
