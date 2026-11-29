package httpapi

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

// handleOrgSyncRoutes serves the internal core→auth organization sync
// endpoints, authenticated by the core service token:
//
//	POST   /api/auth/internal/organizations                        upsert an org row
//	POST   /api/auth/internal/organizations/{id}/members           upsert a membership + RBAC
//	DELETE /api/auth/internal/organizations/{id}/members/{userId}  remove membership + RBAC
//
// Core calls these from its organization business flows (via the auth-sync
// outbox) so org tenancy and the RBAC grants it implies are written exactly
// once, here, in the authoritative store.
func handleOrgSyncRoutes(c *gin.Context, store *authpostgres.Store, serviceTokenSvc *application.ServiceTokenService) bool {
	path := c.Request.URL.Path
	var rest string
	switch {
	case strings.HasPrefix(path, "/api/auth/internal/organizations"):
		rest = strings.TrimPrefix(path, "/api/auth/internal/organizations")
	case strings.HasPrefix(path, "/auth/internal/organizations"):
		rest = strings.TrimPrefix(path, "/auth/internal/organizations")
	default:
		return false
	}
	if c.Request.Method != http.MethodPost && c.Request.Method != http.MethodDelete {
		return false
	}
	// Internal service-to-service credential: the core service token, whose
	// audience is the auth service ("tokamak-auth"). No extra scope is required
	// beyond presenting a valid auth-audience service token.
	if _, ok := requireServiceToken(c, serviceTokenSvc, "tokamak-auth"); !ok {
		return true
	}
	if store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return true
	}

	switch {
	case c.Request.Method == http.MethodPost && (rest == "" || rest == "/"):
		handleSyncOrganization(c, store)
		return true
	case c.Request.Method == http.MethodPost && strings.HasSuffix(rest, "/members"):
		idStr := strings.TrimSuffix(strings.TrimPrefix(rest, "/"), "/members")
		handleSyncMembership(c, store, idStr)
		return true
	case c.Request.Method == http.MethodDelete:
		orgStr, userStr, ok := splitMemberRemovalPath(rest)
		if !ok {
			return false
		}
		handleSyncOrgMemberRemoval(c, store, orgStr, userStr)
		return true
	default:
		return false
	}
}

// splitMemberRemovalPath parses "/{id}/members/{userId}" into its two ids.
func splitMemberRemovalPath(rest string) (scopeID, userID string, ok bool) {
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 3 || parts[1] != "members" {
		return "", "", false
	}
	return parts[0], parts[2], true
}

func handleSyncOrgMemberRemoval(c *gin.Context, store *authpostgres.Store, orgStr, userStr string) {
	orgID, err := strconv.ParseInt(strings.TrimSpace(orgStr), 10, 64)
	if err != nil || orgID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid organization id"})
		return
	}
	userID, err := strconv.ParseInt(strings.TrimSpace(userStr), 10, 64)
	if err != nil || userID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid user id"})
		return
	}
	if err := store.SyncOrgMemberRemoval(c.Request.Context(), orgID, userID); err != nil {
		respondMembershipSyncError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

type syncOrganizationRequest struct {
	ID         int64      `json:"id"`
	PublicID   string     `json:"public_id"`
	Slug       string     `json:"slug"`
	Name       string     `json:"name"`
	ArchivedAt *time.Time `json:"archived_at"`
	// IsPersonal is a POINTER so "absent" is distinguishable from "false": a
	// core older than the schema sends no field at all, and for that
	// payload the mirror falls back to the slug shape core's PersonalOrgSlug
	// mints. A core that sends the field is believed as-is.
	IsPersonal *bool `json:"is_personal"`
}

// personalOrgSlugShape is the exact slug core's PersonalOrgSlug produces
// (`personal-` + the intent UUID's 32 hex digits). NOT a bare prefix match: a
// customer who named their org "Personal" has the slug `personal-<8 hex>`.
var personalOrgSlugShape = regexp.MustCompile(`^personal-[0-9a-f]{32}$`)

// isPersonalOrg resolves the mirror's is_personal from the payload, falling
// back to the slug shape when the field is absent (older core).
func isPersonalOrg(req syncOrganizationRequest) bool {
	if req.IsPersonal != nil {
		return *req.IsPersonal
	}
	return personalOrgSlugShape.MatchString(strings.TrimSpace(req.Slug))
}

func handleSyncOrganization(c *gin.Context, store *authpostgres.Store) {
	var req syncOrganizationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if req.ID <= 0 || strings.TrimSpace(req.PublicID) == "" || strings.TrimSpace(req.Name) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id, public_id and name are required"})
		return
	}
	if err := store.SyncOrganizationMirror(c.Request.Context(), authpostgres.OrgMirror{
		ID:         req.ID,
		PublicID:   req.PublicID,
		Slug:       req.Slug,
		Name:       req.Name,
		ArchivedAt: req.ArchivedAt,
		IsPersonal: isPersonalOrg(req),
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to sync organization"})
		return
	}
	c.Status(http.StatusNoContent)
}

type syncMembershipRequest struct {
	UserID int64  `json:"user_id"`
	Role   string `json:"role"`
	// Disabled is the per-organization disable state. Set, the
	// request is a STATE fact: the role is ignored. Absent, it is a role fact
	// and the state is left as it is.
	Disabled *bool `json:"disabled"`
	// TeamIDs are core's ids of every team of the organization, sent with a
	// state fact so auth can give their team grants the organization id the
	// disabled-membership checks read.
	TeamIDs []int64 `json:"team_ids"`
}

func handleSyncMembership(c *gin.Context, store *authpostgres.Store, idStr string) {
	orgID, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil || orgID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid organization id"})
		return
	}
	var req syncMembershipRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	// A state fact (disabled set, disable / re-enable) carries no role
	// and auth never takes one from it; a role fact needs its role.
	if req.UserID <= 0 || (req.Disabled == nil && strings.TrimSpace(req.Role) == "") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_id and role are required"})
		return
	}
	if err := store.SyncMembershipMirrorState(c.Request.Context(), orgID, req.UserID, strings.TrimSpace(req.Role), req.Disabled, req.TeamIDs...); err != nil {
		respondMembershipSyncError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}
