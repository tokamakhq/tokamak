package httpapi

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/rbac"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

// handleScopeSyncRoutes serves the internal core→auth scope-lifecycle sync
// endpoint, authenticated by the core service token:
//
//	POST /api/auth/internal/scopes/purge   drop all grants of a deleted scope
//
// The sibling /api/auth/internal/teams/* routes (member upsert/removal, owner
// seed) are served by team_sync_handlers.go.
// Organization membership sync lives in org_sync_handlers.go and is unaffected.
//
// Together with the organization sync routes these are the single write
// channel for membership-driven RBAC. The scoped owner-floor (R8) lives in
// the store methods; a violation surfaces as HTTP 409 so core can bubble the
// same conflict its in-process engine used to raise.
func handleScopeSyncRoutes(c *gin.Context, store *authpostgres.Store, serviceTokenSvc *application.ServiceTokenService) bool {
	path := c.Request.URL.Path
	if path != "/api/auth/internal/scopes/purge" && path != "/auth/internal/scopes/purge" {
		return false
	}
	if c.Request.Method != http.MethodPost {
		return false
	}
	if _, ok := requireServiceToken(c, serviceTokenSvc, "tokamak-auth"); !ok {
		return true
	}
	if store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return true
	}

	handleScopePurge(c, store)
	return true
}

type scopePurgeRequest struct {
	ScopeKind string `json:"scope_kind"`
	ScopeID   int64  `json:"scope_id"`
}

func handleScopePurge(c *gin.Context, store *authpostgres.Store) {
	var req scopePurgeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if err := store.PurgeScopeAssignments(c.Request.Context(), req.ScopeKind, req.ScopeID); err != nil {
		respondMembershipSyncError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// respondMembershipSyncError maps membership-sync domain errors to HTTP.
// The owner floor is a 409 with a stable code so core's outbox dispatcher
// can distinguish "business conflict, drop the event" from transient
// failures it should retry.
func respondMembershipSyncError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, rbac.ErrScopeOwnerFloor):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "owner_floor"})
	case errors.Is(err, authpostgres.ErrMembershipLastTeamOwner):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "last_team_owner"})
	case errors.Is(err, authpostgres.ErrUnknownPrincipal):
		// Pre-consolidation user id with no auth identity: a permanent,
		// recorded skip for the dispatcher — first login mints a fresh id
		// and re-emits enrollment under it.
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error(), "code": "unknown_principal"})
	case errors.Is(err, rbac.ErrInvalidRole),
		errors.Is(err, rbac.ErrInvalidScopeKind),
		errors.Is(err, rbac.ErrInvalidScopeID):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "membership sync failed"})
	}
}
