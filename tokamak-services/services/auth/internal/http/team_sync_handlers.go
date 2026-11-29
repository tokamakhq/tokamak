package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

// handleTeamSyncRoutes serves the internal core→auth team sync endpoints,
// authenticated by the core service token:
//
//	POST   /api/auth/internal/teams/{id}/owner              seed the team's Owner
//	POST   /api/auth/internal/teams/{id}/members            upsert a membership + RBAC
//	DELETE /api/auth/internal/teams/{id}/members/{userId}   remove membership + RBAC
//
// The team scope is an organization's grouping of its members. The store
// methods behind these routes are SyncTeamOwner, SyncTeamMember and
// SyncTeamMemberRemoval.
//
// Core calls them from its team business flows via the auth-sync outbox, so
// team membership and the RBAC grants it implies are written exactly once,
// here, in the authoritative store (R7).
//
// The scoped owner-floor (R8) lives in the store methods; a violation
// surfaces as HTTP 409 so core's outbox dispatcher can tell "business
// conflict, drop the event" from a transient failure worth retrying.
func handleTeamSyncRoutes(c *gin.Context, store *authpostgres.Store, serviceTokenSvc *application.ServiceTokenService) bool {
	path := c.Request.URL.Path
	var rest string
	switch {
	case strings.HasPrefix(path, "/api/auth/internal/teams"):
		rest = strings.TrimPrefix(path, "/api/auth/internal/teams")
	case strings.HasPrefix(path, "/auth/internal/teams"):
		rest = strings.TrimPrefix(path, "/auth/internal/teams")
	default:
		return false
	}
	if c.Request.Method != http.MethodPost && c.Request.Method != http.MethodDelete {
		return false
	}
	// Internal service-to-service credential: the core service token, whose
	// audience is the auth service ("tokamak-auth").
	if _, ok := requireServiceToken(c, serviceTokenSvc, "tokamak-auth"); !ok {
		return true
	}
	if store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return true
	}

	switch {
	case c.Request.Method == http.MethodPost && strings.HasSuffix(rest, "/owner"):
		idStr := strings.TrimSuffix(strings.TrimPrefix(rest, "/"), "/owner")
		handleSyncTeamOwner(c, store, idStr)
		return true
	case c.Request.Method == http.MethodPost && strings.HasSuffix(rest, "/members"):
		idStr := strings.TrimSuffix(strings.TrimPrefix(rest, "/"), "/members")
		handleSyncTeamMember(c, store, idStr)
		return true
	case c.Request.Method == http.MethodDelete:
		teamStr, userStr, ok := splitMemberRemovalPath(rest)
		if !ok {
			return false
		}
		handleSyncTeamMemberRemoval(c, store, teamStr, userStr)
		return true
	default:
		return false
	}
}

// syncTeamOwnerRequest seeds the team's Owner. OrganizationID is carried so
// the assignment records the org the team belongs to, matching how org-scope
// assignments are written.
type syncTeamOwnerRequest struct {
	UserID         int64 `json:"user_id"`
	OrganizationID int64 `json:"organization_id"`
}

func handleSyncTeamOwner(c *gin.Context, store *authpostgres.Store, idStr string) {
	teamID, ok := parsePositiveID(c, idStr, "team")
	if !ok {
		return
	}
	var req syncTeamOwnerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if req.UserID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_id is required"})
		return
	}
	if err := store.SyncTeamOwner(c.Request.Context(), teamID, req.UserID, req.OrganizationID); err != nil {
		respondMembershipSyncError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

type syncTeamMemberRequest struct {
	UserID         int64  `json:"user_id"`
	Role           string `json:"role"`
	OrganizationID int64  `json:"organization_id"`
}

func handleSyncTeamMember(c *gin.Context, store *authpostgres.Store, idStr string) {
	teamID, ok := parsePositiveID(c, idStr, "team")
	if !ok {
		return
	}
	var req syncTeamMemberRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if req.UserID <= 0 || strings.TrimSpace(req.Role) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_id and role are required"})
		return
	}
	if err := store.SyncTeamMember(c.Request.Context(), teamID, req.UserID, req.OrganizationID, strings.TrimSpace(req.Role)); err != nil {
		respondMembershipSyncError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func handleSyncTeamMemberRemoval(c *gin.Context, store *authpostgres.Store, teamStr, userStr string) {
	teamID, ok := parsePositiveID(c, teamStr, "team")
	if !ok {
		return
	}
	userID, ok := parsePositiveID(c, userStr, "user")
	if !ok {
		return
	}
	if err := store.SyncTeamMemberRemoval(c.Request.Context(), teamID, userID); err != nil {
		respondMembershipSyncError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// parsePositiveID parses a path id, responding 400 and returning false when it
// is not a positive integer.
func parsePositiveID(c *gin.Context, raw, label string) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid " + label + " id"})
		return 0, false
	}
	return id, true
}
