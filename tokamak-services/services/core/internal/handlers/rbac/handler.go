// Package rbacadminhandler exposes the admin REST surface for the
// centralized RBAC engine. Auth is the single RBAC store: every method
// forwards through the RBACAdmin port (implemented by the HTTP client in
// internal/infra/auth) to auth's service-token-gated internal API, so
// core no longer reads or writes its own rbac tables on the admin path.
// The frontend "Admin → RBAC" tabs and the per-team admin pages call
// these endpoints to list/CRUD roles, view the permission catalog, and
// manage role assignments at any scope — the public URL shapes and JSON
// envelopes are unchanged by the forwarding.
//
// All methods require an Owner or Admin assignment at the relevant
// scope; the route layer enforces that with permission middlewares.
// This handler trusts the request has cleared those
// gates and only adds payload validation + client plumbing on top.
package rbacadmin

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/rbac"
	middlewares "tokamak/core/internal/middleware"
	"tokamak/core/internal/responses"
)

// RBACAdmin is the consumer-side port this handler package depends on.
// Auth is the single RBAC store; the production implementation is the
// HTTP forwarding client in internal/infra/auth (RBACAdminClient), which
// translates these calls onto auth's service-token-gated internal API.
// Method signatures intentionally mirror the legacy rbac.Service so the
// handler bodies (and their JSON response shapes) stay unchanged.
type RBACAdmin interface {
	// Roles
	ListRoles(ctx context.Context, scopeKind rbac.ScopeKind, organizationID *uint) ([]rbac.Role, error)
	ListRoleDetails(ctx context.Context, scopeKind rbac.ScopeKind, organizationID *uint) ([]rbac.RoleDetail, error)
	GetRoleDetail(ctx context.Context, id uint) (*rbac.RoleDetail, error)
	CreateRole(ctx context.Context, role *rbac.Role, permissionIDs []uint) error
	UpdateRole(ctx context.Context, id uint, displayName string, description *string, permissionIDs []uint) error
	DeleteRole(ctx context.Context, id uint) error
	AddRoleInheritance(ctx context.Context, roleID, inheritsFromRoleID uint) (*rbac.RoleHierarchyEdge, error)
	DeleteRoleInheritance(ctx context.Context, roleID, inheritsFromRoleID uint) error

	// Permissions
	ListPermissions(ctx context.Context) ([]rbac.Permission, error)
	RolesForPermission(ctx context.Context, permissionID uint) ([]rbac.PermissionRoleGrant, error)
	InheritedRolesForPermission(ctx context.Context, permissionID uint) ([]rbac.PermissionInheritedRoleGrant, error)

	// Assignments + principals
	ListAssignmentsByPrincipal(ctx context.Context, principalKind rbac.PrincipalKind, principalID uint) ([]rbac.Assignment, error)
	EffectivePermissionsForPrincipal(ctx context.Context, principalKind rbac.PrincipalKind, principalID uint) ([]rbac.EffectivePermission, error)
	ListAssignmentsByScope(ctx context.Context, scope rbac.Scope) ([]rbac.Assignment, error)
	Assign(ctx context.Context, principalKind rbac.PrincipalKind, principalID, roleID uint, scope rbac.Scope, grantedBy uint, expiresAt *time.Time, reason string) (*rbac.Assignment, error)
	Revoke(ctx context.Context, id uint, principalKind rbac.PrincipalKind, principalID uint) error
	TransferOwnership(ctx context.Context, scope rbac.Scope, fromUserID, toUserID, grantedBy uint) error

	// Scope role grants
	ListScopeRoleGrants(ctx context.Context, scope rbac.Scope) ([]rbac.ScopeRoleGrant, error)
	AttachScopeRole(ctx context.Context, scope rbac.Scope, roleID uint, grantedByUserID uint, expiresAt *time.Time, reason string) (*rbac.ScopeRoleGrant, error)
	DetachScopeRole(ctx context.Context, id uint) error

	// Audit
	ListAuditLog(ctx context.Context, query rbac.AuditLogQuery) (*rbac.AuditLogPage, error)
}

// Handler bundles the admin endpoint methods. It is constructed by Wire
// against the auth-backed RBAC admin client.
type Handler struct {
	svc RBACAdmin
}

// NewHandler wires the admin handler against the RBAC admin port.
func NewHandler(svc RBACAdmin) *Handler {
	return &Handler{svc: svc}
}

// requireSvc emits a 500 and returns false when the RBAC admin client
// wasn't wired. Used by every handler method as a constructor-time
// sanity guard.
func (h *Handler) requireSvc(c *gin.Context) bool {
	if h.svc != nil {
		return true
	}
	responses.HandleNewError(c, platformerrors.ErrorTypeInternal,
		"rbac service unavailable",
		"5d20a31f-8a1c-4b7d-9034-c0a1f23e4b09")
	return false
}

// AuditContextMiddleware attaches RBAC audit metadata to the request context
// for write handlers that eventually open audited database transactions.
func AuditContextMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request = c.Request.WithContext(auditContext(c))
		c.Next()
	}
}

func auditContext(c *gin.Context) context.Context {
	ctx := c.Request.Context()
	actorKind := "system"
	var actorID *uint
	if u, ok := contract.AppUserFromContext(c); ok && u != nil {
		actorKind = "user"
		if middlewares.IsAPIKeyPrincipal(c) {
			actorKind = "api_key"
		}
		actorID = &u.ID
	}
	reason := strings.TrimSpace(c.GetHeader("X-RBAC-Reason"))
	if reason == "" {
		reason = strings.TrimSpace(c.Query("reason"))
	}
	return rbac.ContextWithAudit(ctx, rbac.AuditContext{
		ActorKind: actorKind,
		ActorID:   actorID,
		Reason:    reason,
		IPAddress: c.ClientIP(),
		RequestID: strings.TrimSpace(c.GetHeader("X-Request-ID")),
	})
}

// ── Roles ────────────────────────────────────────────────────────────

// listRolesQuery is the optional filter accepted by GET /admin/rbac/roles.
// detail=true returns the same shape as GET /admin/rbac/roles/:id for
// every row, saving the admin UI an N+1 fan-out.
type listRolesQuery struct {
	ScopeKind      string `form:"scope_kind"`
	OrganizationID *uint  `form:"organization_id"`
	Detail         bool   `form:"detail"`
}

// ListRoles returns all role definitions matching the optional
// scope_kind / organization_id filter. System roles are always included
// in the result. When detail=true, each row is returned as a
// rbac.RoleDetail (with hierarchy + permission_ids).
func (h *Handler) ListRoles(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	var q listRolesQuery
	_ = c.ShouldBindQuery(&q)
	// Reads leak as surely as writes: the route gate proves org.admin at SOME
	// org, so an unchecked organization_id would hand one tenant another
	// tenant's custom roles. Refuse a filter the caller cannot see, then filter
	// what comes back — a caller who names no org must not receive everyone's.
	visibility := callerScopeVisibility(c)
	if q.OrganizationID != nil && !visibility.canSeeScope(rbac.ScopeOrg, q.OrganizationID) {
		denyScope(c, "rbac: org access denied for target scope",
			"3f6a1b58-2c94-4d07-8e15-9b2c4a7d3f61")
		return
	}
	if q.Detail {
		details, err := h.svc.ListRoleDetails(c.Request.Context(), rbac.ScopeKind(q.ScopeKind), q.OrganizationID)
		if err != nil {
			responses.HandleError(c, err, "failed to list roles")
			return
		}
		filtered := details[:0:0]
		for _, d := range details {
			if visibility.canSeeRole(d.Role) {
				filtered = append(filtered, d)
			}
		}
		c.JSON(http.StatusOK, gin.H{"data": filtered})
		return
	}
	roles, err := h.svc.ListRoles(c.Request.Context(), rbac.ScopeKind(q.ScopeKind), q.OrganizationID)
	if err != nil {
		responses.HandleError(c, err, "failed to list roles")
		return
	}
	filtered := roles[:0:0]
	for _, r := range roles {
		if visibility.canSeeRole(r) {
			filtered = append(filtered, r)
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": filtered})
}

// GetRole returns one role definition with hierarchy and permission metadata.
func (h *Handler) GetRole(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	id, err := strconv.ParseUint(c.Param("roleId"), 10, 64)
	if err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid role id",
			"b24d3f80-397d-4eb8-b2ff-b202f23488f4")
		return
	}
	role, err := h.svc.GetRoleDetail(c.Request.Context(), uint(id))
	if err != nil {
		responses.HandleError(c, err, "failed to get role")
		return
	}
	// Same visibility rule the listings apply — otherwise this endpoint is a
	// way to walk role ids and read another organization's custom roles, their
	// permission sets and their inheritance edges, one id at a time. The read
	// predicate is canSeeRole rather than the write-authority check, so the
	// shared catalog (system roles, no organization_id) stays readable: an org
	// admin has to see those to assign them.
	if role != nil && !callerScopeVisibility(c).canSeeRole(role.Role) {
		responses.HandleNewError(c, platformerrors.ErrorTypeNotFound, "role not found",
			"7e0b4c93-8a51-4d26-b039-4f6a2c8e1d75")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": role})
}

type addRoleInheritancePayload struct {
	InheritsFromRoleID uint `json:"inherits_from_role_id" binding:"required"`
}

// AddRoleInheritance godoc
//
//	@Summary  Add a role inheritance edge
//	@Tags     admin-rbac
//	@Accept   json
//	@Produce  json
//	@Param    id    path  int  true  "Role ID"
//	@Success  201   {object}  map[string]interface{}
//	@Router   /v1/admin/rbac/roles/{id}/inherits [post]
func (h *Handler) AddRoleInheritance(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	id, err := strconv.ParseUint(c.Param("roleId"), 10, 64)
	if err != nil || id == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid role id",
			"9ad2076a-6d1e-4e45-9c56-7bc5cd37dd87")
		return
	}
	var body addRoleInheritancePayload
	if err := c.ShouldBindJSON(&body); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"59cd3018-f5f0-404b-ae33-030f0db15730")
		return
	}
	// Both ends of the edge: the role receiving it, and the role being
	// inherited FROM — inheriting a platform role into an org role would pull
	// platform permissions across the wall. Auth's store rejects a scope
	// mismatch too, but core owns this check rather than relying on a
	// downstream service as its only backstop.
	if !h.authorizeRoleTarget(c, uint(id)) || !h.authorizeRoleTarget(c, body.InheritsFromRoleID) {
		return
	}
	edge, err := h.svc.AddRoleInheritance(auditContext(c), uint(id), body.InheritsFromRoleID)
	if err != nil {
		responses.HandleError(c, err, "failed to add role inheritance")
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": edge})
}

// DeleteRoleInheritance godoc
//
//	@Summary  Delete a role inheritance edge
//	@Tags     admin-rbac
//	@Param    id                      path  int  true  "Role ID"
//	@Param    inherits_from_role_id   path  int  true  "Inherited role ID"
//	@Success  204
//	@Router   /v1/admin/rbac/roles/{id}/inherits/{inherits_from_role_id} [delete]
func (h *Handler) DeleteRoleInheritance(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	id, err := strconv.ParseUint(c.Param("roleId"), 10, 64)
	if err != nil || id == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid role id",
			"6be738e6-5721-4283-a6a9-8d28f1925fb2")
		return
	}
	parentID, err := strconv.ParseUint(c.Param("parentRoleId"), 10, 64)
	if err != nil || parentID == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid parentRoleId",
			"8bf95a83-d5bc-4373-a922-7834f77a49ac")
		return
	}
	if !h.authorizeRoleTarget(c, uint(id)) || !h.authorizeRoleTarget(c, uint(parentID)) {
		return
	}
	if err := h.svc.DeleteRoleInheritance(auditContext(c), uint(id), uint(parentID)); err != nil {
		responses.HandleError(c, err, "failed to delete role inheritance")
		return
	}
	c.Status(http.StatusNoContent)
}

// createRolePayload is the body for POST /admin/rbac/roles. CRUD on
// custom roles may omit `organization_id`; the handler defaults it from
// the caller's authenticated organization context when possible.
type createRolePayload struct {
	Name           string `json:"name" binding:"required,min=2,max=64"`
	DisplayName    string `json:"display_name" binding:"required,min=1,max=120"`
	Description    string `json:"description"`
	ScopeKind      string `json:"scope_kind" binding:"required,oneof=platform org"`
	OrganizationID *uint  `json:"organization_id"`
	PermissionIDs  []uint `json:"permission_ids"`
}

// CreateRole authors a new custom role + grants in one call.
func (h *Handler) CreateRole(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	var body createRolePayload
	if err := c.ShouldBindJSON(&body); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"7e9c1d20-4f3a-4d8e-9b80-2c4f0a35ed11")
		return
	}
	scopeKind := rbac.ScopeKind(body.ScopeKind)
	if body.OrganizationID == nil && scopeKind != rbac.ScopePlatform {
		orgID, ok := callerOrganizationID(c)
		if !ok {
			responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "organization_id is required (caller has assignments at multiple orgs)",
				"5526525d-6124-4e9e-b760-2b1bb60c46ce")
			return
		}
		body.OrganizationID = &orgID
	}
	// A platform-scope role owned by an organization is incoherent, and it
	// would authorize as an ORG target (roleScope keys off organization_id)
	// while granting at platform scope. Refuse the combination outright.
	if scopeKind == rbac.ScopePlatform && body.OrganizationID != nil && *body.OrganizationID != 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"a platform-scope role cannot belong to an organization",
			"6c9d4e81-5f27-4a30-b148-2e5f7d0a6c94")
		return
	}
	role := &rbac.Role{
		Name:           rbac.RoleName(body.Name),
		DisplayName:    body.DisplayName,
		Description:    body.Description,
		ScopeKind:      scopeKind,
		OrganizationID: body.OrganizationID,
	}
	if !h.authorizeTargetScope(c, roleScope(*role)) {
		return
	}
	if err := h.svc.CreateRole(auditContext(c), role, body.PermissionIDs); err != nil {
		responses.HandleError(c, err, "failed to create role")
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": role})
}

// callerOrganizationID returns the caller's org id when it's unambiguous —
// either supplied via the resolved org middleware, or the caller holds
// standing at exactly one org. Returns (0, false) when ambiguous so
// the handler refuses to write to a non-deterministic org.
//
// Org standing is read off the snapshot's org-scope permission buckets:
// auth-built snapshots carry effective permissions only (no assignment
// rows), and the engine denormalized one bucket per assignment scope, so
// the org-scope keys are the same org set the assignment walk produced.
func callerOrganizationID(c *gin.Context) (uint, bool) {
	if raw, ok := c.Get("organization_id"); ok {
		if id, ok := uintFromContextValue(raw); ok {
			return id, true
		}
	}
	snap, ok := middlewares.SnapshotFromContext(c)
	if !ok || snap == nil {
		return 0, false
	}
	seen := make(map[uint]struct{})
	for key := range snap.Permissions {
		if id, ok := orgIDFromScopeKey(key); ok {
			seen[id] = struct{}{}
		}
	}
	if len(seen) != 1 {
		return 0, false
	}
	for id := range seen {
		return id, true
	}
	return 0, false
}

// orgIDFromScopeKey parses a Scope.Key()-format map key ("org:5") back to
// the org id. Returns false for non-org scopes.
func orgIDFromScopeKey(key string) (uint, bool) {
	orgPrefix := string(rbac.ScopeOrg) + ":"
	if !strings.HasPrefix(key, orgPrefix) {
		return 0, false
	}
	id, err := strconv.ParseUint(key[len(orgPrefix):], 10, 64)
	if err != nil || id == 0 {
		return 0, false
	}
	return uint(id), true
}

func uintFromContextValue(raw any) (uint, bool) {
	switch v := raw.(type) {
	case uint:
		return v, v > 0
	case uint64:
		if v == 0 {
			return 0, false
		}
		return uint(v), true
	case int:
		if v <= 0 {
			return 0, false
		}
		return uint(v), true
	case string:
		id, err := strconv.ParseUint(v, 10, 64)
		if err != nil || id == 0 {
			return 0, false
		}
		return uint(id), true
	default:
		return 0, false
	}
}

// updateRolePayload mirrors createRolePayload minus the immutable fields.
type updateRolePayload struct {
	DisplayName   string  `json:"display_name" binding:"required,min=1,max=120"`
	Description   *string `json:"description"`
	PermissionIDs []uint  `json:"permission_ids"`
}

// UpdateRole rewrites a custom role's display fields and grants.
// System roles return 403 from the engine.
func (h *Handler) UpdateRole(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	id, err := strconv.ParseUint(c.Param("roleId"), 10, 64)
	if err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid role id",
			"c9d8e7f6-1234-4567-89ab-cdef01234567")
		return
	}
	var body updateRolePayload
	if err := c.ShouldBindJSON(&body); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"d0e9f8a7-2345-4567-89ab-cdef01234567")
		return
	}
	if !h.authorizeRoleTarget(c, uint(id)) {
		return
	}
	if err := h.svc.UpdateRole(auditContext(c), uint(id), body.DisplayName, body.Description, body.PermissionIDs); err != nil {
		responses.HandleError(c, err, "failed to update role")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"id": id}})
}

// DeleteRole removes a custom role; system rows return 403.
func (h *Handler) DeleteRole(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	id, err := strconv.ParseUint(c.Param("roleId"), 10, 64)
	if err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid role id",
			"f2a1b0c9-4567-4789-90ab-cdef01234567")
		return
	}
	if !h.authorizeRoleTarget(c, uint(id)) {
		return
	}
	if err := h.svc.DeleteRole(auditContext(c), uint(id)); err != nil {
		responses.HandleError(c, err, "failed to delete role")
		return
	}
	c.Status(http.StatusNoContent)
}

// ── Permissions ──────────────────────────────────────────────────────

// ListPermissions returns the entire permission catalog. Used by the
// admin UI to render the role-permission matrix.
func (h *Handler) ListPermissions(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	perms, err := h.svc.ListPermissions(c.Request.Context())
	if err != nil {
		responses.HandleError(c, err, "failed to list permissions")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": perms})
}

// ListPermissionRoles godoc
//
//	@Summary      List roles that directly grant a permission
//	@Description  Returns direct role grants plus inherited grants through role hierarchy.
//	@Tags         admin-rbac
//	@Produce      json
//	@Param        id   path  int  true  "Permission ID"
//	@Success      200  {object}  map[string]interface{}
//	@Router       /v1/admin/rbac/permissions/{id}/roles [get]
func (h *Handler) ListPermissionRoles(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	id, err := strconv.ParseUint(c.Param("permissionId"), 10, 64)
	if err != nil || id == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid permission id",
			"47c5b216-29de-4f19-9ca7-ee88968e76d0")
		return
	}
	direct, err := h.svc.RolesForPermission(c.Request.Context(), uint(id))
	if err != nil {
		responses.HandleError(c, err, "failed to list permission roles")
		return
	}
	inherited, err := h.svc.InheritedRolesForPermission(c.Request.Context(), uint(id))
	if err != nil {
		responses.HandleError(c, err, "failed to list inherited permission roles")
		return
	}
	// NOTE: these rows carry role id, name and scope KIND but no owning
	// organization, so there is nothing here to filter a custom role by. The
	// exposure is role names across organizations — no assignments, no
	// principals. Closing it properly means adding organization_id to the
	// grant DTO auth returns; tracked as follow-up rather than faked here.
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"direct": direct, "inherited": inherited}})
}

// ListPrincipalAssignments godoc
//
//	@Summary      List RBAC assignments for one principal
//	@Description  Returns active direct assignments for the principal, filtered to scopes the caller is authorized to see.
//	@Tags         admin-rbac
//	@Produce      json
//	@Param        kind  path  string  true  "Principal kind"  Enums(user, api_key)
//	@Param        id    path  int     true  "Principal ID"
//	@Success      200   {object}  map[string]interface{}
//	@Router       /v1/admin/rbac/principals/{kind}/{id}/assignments [get]
func (h *Handler) ListPrincipalAssignments(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	kind, id, ok := parsePrincipalParams(c)
	if !ok {
		return
	}
	assignments, err := h.svc.ListAssignmentsByPrincipal(c.Request.Context(), kind, id)
	if err != nil {
		responses.HandleError(c, err, "failed to list principal assignments")
		return
	}
	visibility := callerScopeVisibility(c)
	filtered := assignments[:0:0]
	for _, a := range assignments {
		if visibility.canSeeScope(a.ScopeKind, a.ScopeID) {
			filtered = append(filtered, a)
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": filtered})
}

// ListPrincipalEffectivePermissions godoc
//
//	@Summary      List direct effective permissions for one principal
//	@Description  Flattens active assignments x direct role permissions. Phase C will add inherited scope resolution.
//	@Tags         admin-rbac
//	@Produce      json
//	@Param        kind  path  string  true  "Principal kind"  Enums(user, api_key)
//	@Param        id    path  int     true  "Principal ID"
//	@Success      200   {object}  map[string]interface{}
//	@Router       /v1/admin/rbac/principals/{kind}/{id}/effective-permissions [get]
func (h *Handler) ListPrincipalEffectivePermissions(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	kind, id, ok := parsePrincipalParams(c)
	if !ok {
		return
	}
	perms, err := h.svc.EffectivePermissionsForPrincipal(c.Request.Context(), kind, id)
	if err != nil {
		responses.HandleError(c, err, "failed to list principal effective permissions")
		return
	}
	visibility := callerScopeVisibility(c)
	filtered := perms[:0:0]
	for _, p := range perms {
		if visibility.canSeeScope(p.ScopeKind, p.ScopeID) {
			filtered = append(filtered, p)
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": filtered})
}

// scopeVisibility represents the set of scopes a caller is authorized
// to inspect via the principal-first endpoints. Org admins see only
// assignments at orgs they administer. Platform admins (any platform-
// scope assignment) see everything; team-scope rows in multi-org installs
// are deferred to platform admins until the rbacadmin handler gains a
// team→org resolver.
type scopeVisibility struct {
	platformAdmin bool
	orgIDs        map[uint]struct{}
}

// canSeeScope answers who may READ rows at a scope, and it deliberately mirrors
// authorizeTargetScope's write rule rather than being laxer.
//
// Platform standing is a pass at PLATFORM scope only. It is not a pass into an
// organization: an org's role assignments name its principals and are exactly
// the access-control data the wall protects, and this surface is the one
// org-scoped prefix a platform admin can reach at all. Letting the read side
// through would hand them every organization's roster with none of the
// attribution the impersonate-owner door records — reopening for reads the
// leak the write side refuses.
func (v scopeVisibility) canSeeScope(kind rbac.ScopeKind, id *uint) bool {
	switch kind {
	case rbac.ScopePlatform:
		return v.platformAdmin
	case rbac.ScopeOrg:
		if id == nil {
			return false
		}
		_, ok := v.orgIDs[*id]
		return ok
	case rbac.ScopeTeam:
		// Team→org mapping isn't resolved here; refusing to show team
		// rows to non-platform admins prevents cross-org leaks at the
		// cost of hiding intra-org team rows. The team-scope endpoints
		// (which run ResolveTeamRef) remain the right surface for that.
		return false
	default:
		return false
	}
}

// canSeeRole reports whether a role definition may be shown. Roles with no
// organization_id are the shared catalog (the seeded system roles an org admin
// must see in order to assign them); a role owned by an organization is
// visible only to someone who can see that organization.
func (v scopeVisibility) canSeeRole(role rbac.Role) bool {
	if role.OrganizationID == nil || *role.OrganizationID == 0 {
		return true
	}
	return v.canSeeScope(rbac.ScopeOrg, role.OrganizationID)
}

// callerScopeVisibility derives the caller's visibility from the request
// snapshot's permission buckets. Auth-built snapshots carry no assignment rows,
// so platform standing is resolved via the admin-tier permission check (the
// same invariant IsCentralPlatformAdmin enforces across the handler layer).
//
// An org is visible only where the caller holds org.admin there — the same bar
// the write path applies. Being a plain member of an org does not make its
// role assignments readable.
func callerScopeVisibility(c *gin.Context) scopeVisibility {
	v := scopeVisibility{orgIDs: map[uint]struct{}{}}
	snap, ok := middlewares.SnapshotFromContext(c)
	if !ok || snap == nil {
		return v
	}
	v.platformAdmin = middlewares.IsCentralPlatformAdmin(snap)
	for key := range snap.Permissions {
		id, ok := orgIDFromScopeKey(key)
		if !ok {
			continue
		}
		if middlewares.SnapshotCanOrgPermission(snap, id, rbac.PermOrgAdmin) {
			v.orgIDs[id] = struct{}{}
		}
	}
	return v
}

func parsePrincipalParams(c *gin.Context) (rbac.PrincipalKind, uint, bool) {
	kind := rbac.PrincipalKind(c.Param("principalKind"))
	if kind != rbac.PrincipalUser && kind != rbac.PrincipalAPIKey {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid principal kind",
			"c26327a0-619d-4d49-8ce0-40cd57018a0e")
		return "", 0, false
	}
	id, err := strconv.ParseUint(c.Param("principalId"), 10, 64)
	if err != nil || id == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid principal id",
			"eff52ed4-7a01-4b2d-b712-ea133b2f1437")
		return "", 0, false
	}
	return kind, uint(id), true
}

// ── Assignments ──────────────────────────────────────────────────────

type listAssignmentsQuery struct {
	ScopeKind string `form:"scope_kind" binding:"required,oneof=platform org"`
	ScopeID   *uint  `form:"scope_id"`
}

// ListAssignments returns every active role assignment at a scope.
func (h *Handler) ListAssignments(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	var q listAssignmentsQuery
	if err := c.ShouldBindQuery(&q); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"f52e45d1-3f15-45c2-884a-c8cae0c8acfb")
		return
	}
	// The scope is caller-supplied, so it needs the same visibility check the
	// per-principal listings already run — otherwise an admin of one org reads
	// another org's assignment rows, principal ids included.
	if !callerScopeVisibility(c).canSeeScope(rbac.ScopeKind(q.ScopeKind), q.ScopeID) {
		denyScope(c, "rbac: access denied for the requested scope",
			"4a7b2c69-3d05-4e18-9f26-0c3d5b8e4a72")
		return
	}
	assignments, err := h.svc.ListAssignmentsByScope(c.Request.Context(), rbac.Scope{
		Kind: rbac.ScopeKind(q.ScopeKind),
		ID:   q.ScopeID,
	})
	if err != nil {
		responses.HandleError(c, err, "failed to list assignments")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": assignments})
}

type listAuditQuery struct {
	Actor      string `form:"actor"`
	ActorKind  string `form:"actor_kind"`
	ActorID    *uint  `form:"actor_id"`
	Action     string `form:"action"`
	TargetKind string `form:"target_kind"`
	TargetID   *uint  `form:"target_id"`
	From       string `form:"from"`
	To         string `form:"to"`
	Page       int    `form:"page"`
	PageSize   int    `form:"page_size"`
}

// ListAudit returns paginated append-only RBAC audit rows.
func (h *Handler) ListAudit(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	// The audit stream is platform-wide and its rows carry no scope, so there
	// is nothing to filter an organization's slice by: served to an org admin
	// it hands over every grant, revoke and role change on the deployment,
	// other organizations' included. Platform-only until the rows record the
	// scope they happened at, at which point this can become a filter.
	if !middlewares.HasPlatformAdminSignal(c) {
		denyScope(c, "rbac: the audit log is platform-scoped",
			"1c7e4b90-3d62-4f85-a147-6b09d2e5c831")
		return
	}
	var q listAuditQuery
	_ = c.ShouldBindQuery(&q)
	actorKind, actorID, ok := parseAuditActor(q.Actor, q.ActorKind, q.ActorID)
	if !ok {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid actor filter",
			"2fb1c21b-8e92-4cb0-b2d1-aadab4d98b1f")
		return
	}
	from, ok := parseAuditTimeParam(q.From, false)
	if !ok {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid from timestamp",
			"f4a7d223-2dd8-43e4-b3ff-12b1bfbdbd04")
		return
	}
	to, ok := parseAuditTimeParam(q.To, true)
	if !ok {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid to timestamp",
			"0f4421c1-9736-4461-a1d9-acda6e7e5584")
		return
	}
	page, err := h.svc.ListAuditLog(c.Request.Context(), rbac.AuditLogQuery{
		ActorKind:  actorKind,
		ActorID:    actorID,
		Action:     strings.TrimSpace(q.Action),
		TargetKind: strings.TrimSpace(q.TargetKind),
		TargetID:   q.TargetID,
		From:       from,
		To:         to,
		Page:       q.Page,
		PageSize:   q.PageSize,
	})
	if err != nil {
		responses.HandleError(c, err, "failed to list audit log")
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"data":      page.Rows,
		"page":      page.Page,
		"page_size": page.PageSize,
		"total":     page.Total,
	})
}

// assignPayload is the body for POST /admin/rbac/assignments.
type assignPayload struct {
	PrincipalKind string     `json:"principal_kind" binding:"required,oneof=user api_key"`
	PrincipalID   uint       `json:"principal_id" binding:"required"`
	RoleID        uint       `json:"role_id" binding:"required"`
	ScopeKind     string     `json:"scope_kind" binding:"required,oneof=platform org"`
	ScopeID       *uint      `json:"scope_id"`
	ExpiresAt     *time.Time `json:"expires_at"`
	Reason        string     `json:"reason" binding:"omitempty,max=500"`
}

func parseAuditActor(actor, actorKind string, actorID *uint) (string, *uint, bool) {
	actor = strings.TrimSpace(actor)
	if actor != "" {
		normalized := strings.ReplaceAll(actor, "#", ":")
		parts := strings.SplitN(normalized, ":", 2)
		actorKind = strings.TrimSpace(parts[0])
		actorID = nil
		if len(parts) == 2 && strings.TrimSpace(parts[1]) != "" {
			id, err := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 64)
			if err != nil || id == 0 {
				return "", nil, false
			}
			parsedID := uint(id)
			actorID = &parsedID
		}
	}
	actorKind = strings.TrimSpace(actorKind)
	if actorKind == "" {
		return "", actorID, true
	}
	if actorKind != "user" && actorKind != "api_key" && actorKind != "system" {
		return "", nil, false
	}
	if actorKind == "system" {
		return actorKind, nil, true
	}
	return actorKind, actorID, true
}

// parseAuditTimeParam accepts RFC3339 (with offset) or a YYYY-MM-DD date.
// Bare dates are interpreted as UTC; clients in other zones should send
// RFC3339 to avoid the boundary shift.
func parseAuditTimeParam(value string, endOfDay bool) (*time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, true
	}
	if ts, err := time.Parse(time.RFC3339, value); err == nil {
		return &ts, true
	}
	date, err := time.ParseInLocation("2006-01-02", value, time.UTC)
	if err != nil {
		return nil, false
	}
	if endOfDay {
		date = date.Add(24*time.Hour - time.Nanosecond)
	}
	return &date, true
}

// Assign grants a role to a principal at a scope.
func (h *Handler) Assign(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	var body assignPayload
	if err := c.ShouldBindJSON(&body); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"c5d4e3f2-789a-4bcd-ef01-234567890123")
		return
	}
	grantedBy := uint(0)
	if u, ok := contract.AppUserFromContext(c); ok && u != nil {
		grantedBy = u.ID
	}
	scope := rbac.Scope{Kind: rbac.ScopeKind(body.ScopeKind), ID: body.ScopeID}
	if !h.authorizeTargetScope(c, scope) {
		return
	}
	ctx := auditContext(c)
	if reason := strings.TrimSpace(body.Reason); reason != "" {
		audit := rbac.AuditFromContext(ctx)
		if audit.Reason == "" {
			audit.Reason = reason
			ctx = rbac.ContextWithAudit(ctx, audit)
		}
	}
	a, err := h.svc.Assign(ctx,
		rbac.PrincipalKind(body.PrincipalKind), body.PrincipalID, body.RoleID, scope, grantedBy, body.ExpiresAt, body.Reason)
	if err != nil {
		responses.HandleError(c, err, "failed to assign role")
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": a})
}

// Revoke deletes a single assignment by id. The principal_kind +
// principal_id query params let the engine invalidate the caller's
// snapshot cache; without them the cache stays stale until TTL expiry.
func (h *Handler) Revoke(c *gin.Context) {
	if !h.requireSvc(c) {
		return
	}
	id, err := strconv.ParseUint(c.Param("assignmentId"), 10, 64)
	if err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid assignment id",
			"e7f6a5b4-9abc-4def-0123-456789012345")
		return
	}
	kind := c.Query("principal_kind")
	if kind == "" {
		kind = string(rbac.PrincipalUser)
	}
	if kind != string(rbac.PrincipalUser) && kind != string(rbac.PrincipalAPIKey) {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid principal_kind",
			"81f8c6da-7ad2-4d34-b2a3-f3d3d6f7b1a4")
		return
	}
	pidRaw := strings.TrimSpace(c.Query("principal_id"))
	if pidRaw == "" {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "principal_id is required for cache invalidation",
			"d4c2c45e-2c4e-4bc7-b6a9-8aa3f57b81c3")
		return
	}
	pid, err := strconv.ParseUint(pidRaw, 10, 64)
	if err != nil || pid == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid principal_id",
			"6a4cdd1c-c25b-4cf0-94de-ec5b3aa1f42d")
		return
	}
	if !h.authorizeAssignmentTarget(c, uint(id), rbac.PrincipalKind(kind), uint(pid)) {
		return
	}
	if err := h.svc.Revoke(auditContext(c), uint(id), rbac.PrincipalKind(kind), uint(pid)); err != nil {
		responses.HandleError(c, err, "failed to revoke assignment")
		return
	}
	c.Status(http.StatusNoContent)
}

// ── Ownership transfer ───────────────────────────────────────────────

// ── Caller's own permissions ────────────────────────────────────────

// MyPermissions returns the snapshot for the calling user. The frontend
// uses this to gate UI affordances (hide buttons the user can't click)
// without requesting a separate permission per gate.
//
// The snapshot is the one LoadAccessIntoContext already resolved from the
// auth service for this request — no engine reload happens here. When the
// middleware produced no snapshot (auth unreachable, misconfigured chain)
// an empty snapshot is served so the response shape stays stable.
func (h *Handler) MyPermissions(c *gin.Context) {
	u, ok := contract.AppUserFromContext(c)
	if !ok || u == nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeUnauthorized, "authentication required",
			"e3f2a1b0-f012-4345-6789-012345678901")
		return
	}
	snap, ok := middlewares.SnapshotForUserFromContext(c, u.ID)
	if !ok || snap == nil {
		snap = rbac.NewEmptySnapshot(u.ID, middlewares.IsAPIKeyPrincipal(c))
	}
	c.JSON(http.StatusOK, gin.H{"data": snap})
}
