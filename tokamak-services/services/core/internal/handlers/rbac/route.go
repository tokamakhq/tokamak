// Package rbacadmin mounts the centralized-RBAC admin REST endpoints
// under /v1/admin/rbac/... and the caller-self introspection at
// /v1/me/permissions. It also registers the team-admin transfer-
// ownership endpoint at /v1/pm/teams/:id/admin/transfer-ownership.
//
// Mounting strategy: every admin endpoint runs under
// authHandler.WithAppUserAuthChain so the app_user context key is
// populated before the RBAC snapshot middleware fires; the org-level
// admin gate uses org.admin. The transfer-ownership endpoint
// additionally runs ResolveTeamRef + team.transfer_ownership.
package rbacadmin

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/rbac"

	middlewares "tokamak/core/internal/middleware"
)

// Route bundles the dependencies needed to register the RBAC admin
// endpoints. Constructed by Wire DI.
type Route struct {
	handler     *Handler
	authHandler contract.AuthGate
	rbacMW      *middlewares.RBACMiddlewares
}

// NewRoute wires the route registrar.
func NewRoute(
	handler *Handler,
	authH contract.AuthGate,
	rbacMW *middlewares.RBACMiddlewares,
) *Route {
	return &Route{handler: handler, authHandler: authH, rbacMW: rbacMW}
}

// RegisterAdminRouter mounts /v1/admin/rbac/... + /v1/me/permissions.
// Caller passes the protected /v1 subrouter (already auth-gated by
// http_server.go).
//
// Plan §4.1 puts /v1/admin/rbac/* on the gateway side (RBAC policy
// management is intrinsic to the auth/identity surface) and so is
// /v1/me/permissions (caller-self identity). Permission gate is real
// — every endpoint in the admin tree honors `org.admin` via the
// central RBAC middleware.
//
// Path-param naming under /admin/rbac/* (`:id`, `:kind`,
// `:inherits_from_role_id`) is recorded in legacy_param_grandfather.txt
// for a coordinated rename (each `:id` carries a different entity
// meaning per route, so the rename must be done per handler).
func (r *Route) RegisterAdminRouter(v1 gin.IRouter) {
	if r == nil || r.handler == nil {
		return
	}
	loadAccess := r.rbacMW.LoadAccessIntoContext()
	requireAdmin := r.rbacMW.RequirePermission(rbac.PermOrgAdmin)
	auditCtx := AuditContextMiddleware()
	authChain := r.authHandler.RequireAuth()

	gw := contract.NewRegistrar(v1, nil, contract.ServiceGateway, nil)
	admin := gw.Group("/admin/rbac")

	readPolicy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzPermission,
		TargetAuthzKind: contract.AuthzPermission,
		ScopeKind:       contract.ScopeOrg,
		ScopeSource:     contract.ScopeStatic,
		Permission:      rbac.PermOrgAdmin,
	}
	writePolicy := readPolicy // same permission gate, different audit posture handled by middleware chain

	mwRead := []gin.HandlerFunc{authChain, loadAccess, requireAdmin}
	mwWrite := []gin.HandlerFunc{authChain, loadAccess, requireAdmin, auditCtx}

	admin.Register(http.MethodGet, "/audit", readPolicy, r.handler.ListAudit, mwRead...)

	admin.Register(http.MethodGet, "/roles", readPolicy, r.handler.ListRoles, mwRead...)
	admin.Register(http.MethodGet, "/roles/:roleId", readPolicy, r.handler.GetRole, mwRead...)
	admin.Register(http.MethodPost, "/roles", writePolicy, r.handler.CreateRole, mwWrite...)
	admin.Register(http.MethodPut, "/roles/:roleId", writePolicy, r.handler.UpdateRole, mwWrite...)
	admin.Register(http.MethodDelete, "/roles/:roleId", writePolicy, r.handler.DeleteRole, mwWrite...)
	admin.Register(http.MethodPost, "/roles/:roleId/inherits", writePolicy, r.handler.AddRoleInheritance, mwWrite...)
	admin.Register(http.MethodDelete, "/roles/:roleId/inherits/:parentRoleId", writePolicy, r.handler.DeleteRoleInheritance, mwWrite...)

	admin.Register(http.MethodGet, "/permissions", readPolicy, r.handler.ListPermissions, mwRead...)
	admin.Register(http.MethodGet, "/permissions/:permissionId/roles", readPolicy, r.handler.ListPermissionRoles, mwRead...)

	admin.Register(http.MethodGet, "/principals/:principalKind/:principalId/assignments", readPolicy, r.handler.ListPrincipalAssignments, mwRead...)
	admin.Register(http.MethodGet, "/principals/:principalKind/:principalId/effective-permissions", readPolicy, r.handler.ListPrincipalEffectivePermissions, mwRead...)

	admin.Register(http.MethodGet, "/assignments", readPolicy, r.handler.ListAssignments, mwRead...)
	admin.Register(http.MethodPost, "/assignments", writePolicy, r.handler.Assign, mwWrite...)
	admin.Register(http.MethodDelete, "/assignments/:assignmentId", writePolicy, r.handler.Revoke, mwWrite...)

	// Scope Role Grants — attach a role to an ENTITY (platform / org /
	// team) so every member inherits the role's permissions dynamically.
	// Added to fix the "give Team A the Environment
	// feature" UX problem (one click instead of per-user fan-out).
	admin.Register(http.MethodGet, "/scope-role-grants", readPolicy, r.handler.ListScopeRoleGrants, mwRead...)
	admin.Register(http.MethodPost, "/scope-role-grants", writePolicy, r.handler.AttachScopeRole, mwWrite...)
	admin.Register(http.MethodDelete, "/scope-role-grants/:grantId", writePolicy, r.handler.DetachScopeRole, mwWrite...)

	// Caller-self introspection. No org-admin gate — every authenticated
	// user can read their own permissions; that's how the UI knows
	// which buttons to show.
	gw.Register(http.MethodGet, "/me/permissions", contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}, r.handler.MyPermissions, authChain, loadAccess)
}
