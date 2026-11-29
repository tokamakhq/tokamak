package rbacadmin

import (
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/rbac"
	middlewares "tokamak/core/internal/middleware"
	"tokamak/core/internal/responses"
)

// authorizeTargetScope is the authority check the route-level permission gate
// cannot perform: `RequirePermission(org.admin)` only proves the caller is an
// admin of SOME org, while every write on this surface names its own target
// scope in the request body or in the row being mutated. Without this check a
// principal holding org.admin at one org could grant any role at any scope —
// including platform — which combined with self-serve org creation
// (POST /v1/organizations makes the creator that org's owner) turned any
// authenticated user into a platform owner.
//
// Authority required per target scope:
//
//   - platform : platform-admin standing (admin-tier permission at platform
//     scope, or the auth-issued admin principal signal).
//   - org      : org.admin at THAT org — INCLUDING for platform admins.
//   - anything else (retired vocabulary: team/project/...): refused outright.
//
// Platform standing is deliberately NOT a universal pass here. This surface is
// the one org-scoped prefix the auth-side wall lets a platform admin reach
// (rbac.isRBACAdminPath), so a blanket platform short-circuit would hand them
// `POST /v1/admin/rbac/assignments {scope_kind: org, scope_id: <any org>}` —
// self-granting org.admin anywhere, with none of the attribution the
// impersonate-owner door records. Reaching the surface and being allowed to
// write into an organization are two different questions, and this function
// answers the second one.
//
// Returns false and writes a 403 when the caller falls short.
func (h *Handler) authorizeTargetScope(c *gin.Context, scope rbac.Scope) bool {
	snap, hasSnap := middlewares.SnapshotFromContext(c)

	switch scope.Kind {
	case rbac.ScopePlatform:
		// Read from both signals core can see (RBAC snapshot + auth-issued
		// principal roles) so a SYSTEM_ADMIN_EMAIL operator whose durable
		// grant isn't seeded yet is not locked out of platform roles.
		if middlewares.HasPlatformAdminSignal(c) {
			return true
		}
		denyScope(c, "rbac: platform-scope grants require platform-admin standing",
			"9c4d1e77-52b8-4a6f-8d0b-3f7e1a5c2d84")
		return false

	case rbac.ScopeOrg:
		if scope.ID == nil || *scope.ID == 0 {
			denyScope(c, "rbac: org-scope target requires scope_id",
				"1f8a3b62-7d94-4e05-b3c8-6a0d9e4f2571")
			return false
		}
		if !hasSnap || snap == nil {
			denyScope(c, "rbac: target-scope authorization requires an authenticated principal",
				"6b0e8f4a-1c53-4f7c-9c1e-8a2f5d3b9e70")
			return false
		}
		if middlewares.SnapshotCanOrgPermission(snap, *scope.ID, rbac.PermOrgAdmin) {
			return true
		}
		// A platform admin lands here too. To act inside an organization they
		// impersonate its owner; the platform-scoped org lifecycle endpoints
		// (/v1/admin/organizations/:id/{admins,owner}) are how the first
		// admin of an org is seeded without one.
		denyScope(c, "rbac: org access denied for target scope",
			"2a9b4c73-8e05-4f16-a4d9-7b1e0f5a3682")
		return false

	default:
		denyScope(c, "rbac: unsupported target scope kind",
			"5dc7ef06-b138-4249-d70c-ae403c8d6915")
		return false
	}
}

// authorizeRoleTarget authorizes a write against an existing role definition:
// the caller must have authority at the role's own scope. A platform-scope
// role, or an org-scope role belonging to another org, is off limits.
func (h *Handler) authorizeRoleTarget(c *gin.Context, roleID uint) bool {
	if !h.requireSvc(c) {
		return false
	}
	detail, err := h.svc.GetRoleDetail(c.Request.Context(), roleID)
	if err != nil {
		responses.HandleError(c, err, "failed to resolve role")
		return false
	}
	if detail == nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeNotFound, "role not found",
			"6ed80f17-c249-435a-e81d-bf514d9e7a26")
		return false
	}
	return h.authorizeTargetScope(c, roleScope(detail.Role))
}

// roleScope projects a role definition onto the scope a caller must have
// authority at in order to mutate it. Org-scoped custom roles are owned by
// their organization; a role without an organization_id is platform property
// regardless of the scope kind it grants at.
func roleScope(role rbac.Role) rbac.Scope {
	if role.OrganizationID != nil && *role.OrganizationID != 0 {
		return rbac.Scope{Kind: rbac.ScopeOrg, ID: role.OrganizationID}
	}
	return rbac.Scope{Kind: rbac.ScopePlatform}
}

// authorizeAssignmentTarget authorizes a revoke by resolving the assignment
// row's own scope — undoing a grant needs the authority the grant itself
// needed. The caller supplies the principal (required for cache
// invalidation), so the lookup is a single principal-scoped list.
func (h *Handler) authorizeAssignmentTarget(c *gin.Context, id uint, kind rbac.PrincipalKind, principalID uint) bool {
	if !h.requireSvc(c) {
		return false
	}
	assignments, err := h.svc.ListAssignmentsByPrincipal(c.Request.Context(), kind, principalID)
	if err != nil {
		responses.HandleError(c, err, "failed to resolve assignment")
		return false
	}
	for i := range assignments {
		if assignments[i].ID != id {
			continue
		}
		return h.authorizeTargetScope(c, rbac.Scope{
			Kind: assignments[i].ScopeKind,
			ID:   assignments[i].ScopeID,
		})
	}
	// Nothing to revoke for this principal. Answer 404 rather than leaking
	// whether the id exists at some other principal/scope.
	responses.HandleNewError(c, platformerrors.ErrorTypeNotFound, "assignment not found",
		"7fe91028-d35a-446b-f92e-c0625eaf8b37")
	return false
}

// authorizeScopeGrantTarget authorizes a detach against the scope the caller
// named (?scope_kind=&scope_id=), then confirms the grant actually lives there.
//
// Order matters: authorize the named scope BEFORE reading it. Looking up first
// would answer 403 when the id exists at a scope the caller can't touch and 404
// when it doesn't, so an unauthorized caller could probe grant ids across
// tenants — and it would read another org's grant list to do it. Authorizing
// first means a caller only ever lists a scope they administer, and a grant id
// belonging to somewhere else is simply absent (404).
func (h *Handler) authorizeScopeGrantTarget(c *gin.Context, scope rbac.Scope, id uint) bool {
	if !h.requireSvc(c) {
		return false
	}
	if !h.authorizeTargetScope(c, scope) {
		return false
	}
	grants, err := h.svc.ListScopeRoleGrants(c.Request.Context(), scope)
	if err != nil {
		responses.HandleError(c, err, "failed to resolve scope role grant")
		return false
	}
	for i := range grants {
		if grants[i].ID == id {
			return true
		}
	}
	responses.HandleNewError(c, platformerrors.ErrorTypeNotFound, "scope role grant not found",
		"80fa2139-e46b-4570-0a3f-d1736fb09c48")
	return false
}

// scopeFromQuery reads a scope_kind/scope_id pair off the query string.
func scopeFromQuery(c *gin.Context) (rbac.Scope, bool) {
	kind := strings.TrimSpace(c.Query("scope_kind"))
	if kind == "" {
		return rbac.Scope{}, false
	}
	scope := rbac.Scope{Kind: rbac.ScopeKind(kind)}
	if raw := strings.TrimSpace(c.Query("scope_id")); raw != "" {
		if id, ok := uintFromContextValue(raw); ok {
			scope.ID = &id
		}
	}
	return scope, true
}

func denyScope(c *gin.Context, msg, uuid string) {
	responses.HandleNewError(c, platformerrors.ErrorTypeForbidden, msg, uuid)
}
