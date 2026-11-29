package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

// internalUserAdminAudience is the service-token audience for the internal
// user-admin surface. Same audience as the RBAC internal routes — core's
// existing AUTH_SERVICE_TOKEN already carries it, so no new credential wiring.
const internalUserAdminAudience = "tokamak-auth"

// handleUserAdminRoutes serves the service-token-gated user-lifecycle surface
// peer services (tokamak-core's admin People page) call:
//
//	POST /api/auth/internal/users/{id}/deactivate   suspend an account
//	POST /api/auth/internal/users/{id}/activate     re-activate an account
//	GET  /api/auth/internal/users/disabled?ids=1,2  which of ids are suspended
//
// Suspending gates every credential path (API keys + JWT/OIDC bearer), so this
// is the authoritative kill switch — distinct from disabling the account in the
// external IdP, which cannot touch API keys. Returns true once it has handled
// (or rejected) the request; returns false so sibling dispatchers (e.g. the
// api-key system-key route, which shares the /internal/users/ prefix) still run.
func handleUserAdminRoutes(c *gin.Context, store *authpostgres.Store, serviceTokens *application.ServiceTokenService) bool {
	path := c.Request.URL.Path

	if c.Request.Method == http.MethodGet &&
		(path == "/api/auth/internal/users/disabled" || path == "/auth/internal/users/disabled") {
		if _, ok := requireServiceToken(c, serviceTokens, internalUserAdminAudience); !ok {
			return true
		}
		if store == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
			return true
		}
		handleInternalListDisabledUsers(c, store)
		return true
	}

	userID, action, ok := internalUserActionFromPath(path)
	if !ok || c.Request.Method != http.MethodPost {
		return false
	}
	// Leave every other /internal/users/{id}/... verb (e.g. system-key) to its
	// own dispatcher.
	if action != "deactivate" && action != "activate" {
		return false
	}
	if _, ok := requireServiceToken(c, serviceTokens, internalUserAdminAudience); !ok {
		return true
	}
	if store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return true
	}
	handleInternalSetUserDisabled(c, store, userID, action == "deactivate")
	return true
}

func handleInternalSetUserDisabled(c *gin.Context, store *authpostgres.Store, userID int64, disabled bool) {
	found, err := store.SetUserDisabled(c.Request.Context(), userID, disabled)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update user status"})
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"id":       strconv.FormatInt(userID, 10),
		"disabled": disabled,
	})
}

func handleInternalListDisabledUsers(c *gin.Context, store *authpostgres.Store) {
	// ?all=1 asks for every suspended account rather than the intersection
	// with a given page. The People list needs that to apply its Enabled /
	// Disabled filter before it paginates; without it the filter could only
	// hide rows from a page it had already chosen, reporting wrong totals.
	if isTruthy(c.Query("all")) {
		disabled, err := store.AllDisabledUserIDs(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list disabled users"})
			return
		}
		out := make([]string, 0, len(disabled))
		for id := range disabled {
			out = append(out, strconv.FormatInt(id, 10))
		}
		c.JSON(http.StatusOK, gin.H{"disabled_user_ids": out, "complete": true})
		return
	}
	ids := parseUserIDCSV(c.Query("ids"))
	disabled, err := store.DisabledUserIDs(c.Request.Context(), ids)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list disabled users"})
		return
	}
	out := make([]string, 0, len(disabled))
	for id := range disabled {
		out = append(out, strconv.FormatInt(id, 10))
	}
	c.JSON(http.StatusOK, gin.H{"disabled_user_ids": out})
}

// isTruthy reads the conventional query-flag spellings.
func isTruthy(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// internalUserActionFromPath parses /api/auth/internal/users/{id}/{action}.
func internalUserActionFromPath(path string) (int64, string, bool) {
	for _, prefix := range []string{"/api/auth/internal/users/", "/auth/internal/users/"} {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		remainder := strings.Trim(strings.TrimPrefix(path, prefix), "/")
		parts := strings.Split(remainder, "/")
		if len(parts) != 2 {
			return 0, "", false
		}
		userID, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || userID <= 0 {
			return 0, "", false
		}
		return userID, parts[1], true
	}
	return 0, "", false
}

func parseUserIDCSV(raw string) []int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var ids []int64
	for _, part := range strings.Split(raw, ",") {
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	return ids
}
