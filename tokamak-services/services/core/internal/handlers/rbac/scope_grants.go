// Package rbacadmin — scope_grants.go exposes the admin endpoints for
// the Scope Role Grants feature (attach a role to platform / org / team
// so every member inherits it dynamically).
package rbacadmin

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/rbac"
	"tokamak/core/internal/responses"
)

// listScopeRoleGrantsQuery is the query string for
// GET /v1/admin/rbac/scope-role-grants.
type listScopeRoleGrantsQuery struct {
	ScopeKind string `form:"scope_kind" binding:"required,oneof=platform org"`
	ScopeID   *uint  `form:"scope_id"`
}

// ListScopeRoleGrants returns active entity-attached role grants at a
// scope. Used by the admin UI's "Attached roles" panel.
//
// GET /v1/admin/rbac/scope-role-grants?scope_kind=org&scope_id=21
func (h *Handler) ListScopeRoleGrants(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	var q listScopeRoleGrantsQuery
	if err := c.ShouldBindQuery(&q); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"a3c1f8d4-9e25-4b62-8a17-c4f9e2d1b58a")
		return
	}
	scope := rbac.Scope{Kind: rbac.ScopeKind(q.ScopeKind), ID: q.ScopeID}
	if scope.Kind == rbac.ScopePlatform {
		scope.ID = nil
	} else if scope.ID == nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "scope_id required for non-platform scope",
			"8f4d2b1c-3a76-4d59-9f8c-2b5e7c9a1d4f")
		return
	}
	// scope_id is caller-supplied; without this an admin of one org reads the
	// roles attached to another org.
	if !callerScopeVisibility(c).canSeeScope(scope.Kind, scope.ID) {
		denyScope(c, "rbac: access denied for the requested scope",
			"5b8c3d70-4e16-4f29-a037-1d4e6c9f5b83")
		return
	}
	grants, err := h.svc.ListScopeRoleGrants(c.Request.Context(), scope)
	if err != nil {
		responses.HandleError(c, err, "failed to list scope role grants")
		return
	}
	// Admin reads change every time someone attaches / detaches a grant
	// elsewhere — never serve stale from browser cache.
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"data": grants})
}

// attachScopeRolePayload is the body for POST /v1/admin/rbac/scope-role-grants.
type attachScopeRolePayload struct {
	ScopeKind string     `json:"scope_kind" binding:"required,oneof=platform org"`
	ScopeID   *uint      `json:"scope_id"`
	RoleID    uint       `json:"role_id" binding:"required"`
	ExpiresAt *time.Time `json:"expires_at"`
	Reason    string     `json:"reason"`
}

// AttachScopeRole binds a role to an entity. All current and future
// members of the entity automatically inherit the role's permissions
// on their next snapshot reload.
//
// POST /v1/admin/rbac/scope-role-grants
func (h *Handler) AttachScopeRole(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	var p attachScopeRolePayload
	if err := c.ShouldBindJSON(&p); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"d52c1f9a-7e34-4b85-9a26-3d8f4c1e5b7a")
		return
	}
	scope := rbac.Scope{Kind: rbac.ScopeKind(p.ScopeKind), ID: p.ScopeID}
	if scope.Kind == rbac.ScopePlatform {
		scope.ID = nil
	} else if scope.ID == nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "scope_id required for non-platform scope",
			"6f9d2e8a-1c47-4b35-92c8-7e5f4d1a3b9c")
		return
	}
	// Attaching a role to an entity hands that role to every current and
	// future member of the entity — attaching at platform scope grants it to
	// every authenticated principal. The route gate only proved org.admin
	// SOMEWHERE; the target scope needs its own authority check.
	if !h.authorizeTargetScope(c, scope) {
		return
	}
	var grantedByUserID uint
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.ID > 0 {
		grantedByUserID = uint(ar.Principal.ID)
	}
	grant, err := h.svc.AttachScopeRole(c.Request.Context(), scope, p.RoleID, grantedByUserID, p.ExpiresAt, p.Reason)
	if err != nil {
		responses.HandleError(c, err, "failed to attach scope role")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": grant})
}

// DetachScopeRole removes one grant by id.
//
// DELETE /v1/admin/rbac/scope-role-grants/:grantId
func (h *Handler) DetachScopeRole(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	rawID := c.Param("grantId")
	id64, err := strconv.ParseUint(rawID, 10, 64)
	if err != nil || id64 == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid grantId",
			"3c8d1e9a-5f74-4b62-8d27-1c4f8a2e9d35")
		return
	}
	// The port resolves grants by scope, not by id, so undoing a grant requires
	// the caller to name the scope it was attached at — and to hold the same
	// authority attaching there required. Required of EVERYONE, platform admins
	// included: letting the scope be omitted would detach any grant by id
	// alone, which is the org-scope write the wall exists to prevent.
	scope, hasScope := scopeFromQuery(c)
	if !hasScope {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"scope_kind is required to detach a scope role grant",
			"92ab324a-f57c-4681-1b40-e2847fc1ad59")
		return
	}
	if !h.authorizeScopeGrantTarget(c, scope, uint(id64)) {
		return
	}
	if err := h.svc.DetachScopeRole(c.Request.Context(), uint(id64)); err != nil {
		responses.HandleError(c, err, "failed to detach scope role")
		return
	}
	c.Status(http.StatusNoContent)
}
