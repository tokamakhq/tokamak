package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/rbac"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

// handleInternalRBACRoutes serves the service-token-gated RBAC surface peer
// services consume. Core's /v1/admin/rbac/* handlers forward here after
// enforcing the caller's own authorization (gateway permission + delegation
// JWT), so auth stays the single RBAC writer while public URL shapes are
// preserved:
//
//	GET    /api/auth/internal/principals/{userId}/permission-snapshot
//	GET    /api/auth/internal/rbac/roles?scope_kind=&organization_id=
//	GET    /api/auth/internal/rbac/permissions
//	GET    /api/auth/internal/rbac/assignments?principal_kind=&principal_id=&scope_kind=&scope_id=
//	POST   /api/auth/internal/rbac/assignments
//	DELETE /api/auth/internal/rbac/assignments/{publicId}
//	GET    /api/auth/internal/rbac/scope-role-grants?scope_kind=&scope_id=
//	POST   /api/auth/internal/rbac/scope-role-grants
//	DELETE /api/auth/internal/rbac/scope-role-grants/{publicId}
func handleInternalRBACRoutes(c *gin.Context, store *authpostgres.Store, serviceTokenSvc *application.ServiceTokenService) bool {
	path := c.Request.URL.Path
	var rest string
	switch {
	case strings.HasPrefix(path, "/api/auth/internal/rbac/"):
		rest = strings.TrimPrefix(path, "/api/auth/internal/rbac/")
	case strings.HasPrefix(path, "/auth/internal/rbac/"):
		rest = strings.TrimPrefix(path, "/auth/internal/rbac/")
	default:
		return handlePermissionSnapshotRoute(c, store, serviceTokenSvc)
	}
	if _, ok := requireServiceToken(c, serviceTokenSvc, "tokamak-auth"); !ok {
		return true
	}
	if store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return true
	}

	method := c.Request.Method
	switch {
	case method == http.MethodGet && rest == "roles":
		handleInternalListRoles(c, store)
	case method == http.MethodGet && rest == "role-details":
		handleInternalListRoleDetails(c, store)
	case method == http.MethodPost && rest == "roles":
		handleInternalCreateRole(c, store)
	case method == http.MethodGet && strings.HasPrefix(rest, "roles/") && strings.HasSuffix(rest, "/detail"):
		handleInternalRoleDetail(c, store, strings.TrimSuffix(strings.TrimPrefix(rest, "roles/"), "/detail"))
	case (method == http.MethodPatch || method == http.MethodPut) && strings.HasPrefix(rest, "roles/") && !strings.Contains(strings.TrimPrefix(rest, "roles/"), "/"):
		handleInternalUpdateRole(c, store, strings.TrimPrefix(rest, "roles/"))
	case method == http.MethodDelete && strings.HasPrefix(rest, "roles/") && !strings.Contains(strings.TrimPrefix(rest, "roles/"), "/"):
		handleInternalDeleteRole(c, store, strings.TrimPrefix(rest, "roles/"))
	case method == http.MethodPut && strings.HasPrefix(rest, "roles/") && strings.HasSuffix(rest, "/grants"):
		handleInternalReplaceRoleGrants(c, store, strings.TrimSuffix(strings.TrimPrefix(rest, "roles/"), "/grants"))
	case method == http.MethodPost && strings.HasPrefix(rest, "roles/") && strings.HasSuffix(rest, "/inheritance"):
		handleInternalAddInheritance(c, store, strings.TrimSuffix(strings.TrimPrefix(rest, "roles/"), "/inheritance"))
	case method == http.MethodDelete && strings.HasPrefix(rest, "roles/") && strings.Contains(rest, "/inheritance/"):
		handleInternalDeleteInheritance(c, store, strings.TrimPrefix(rest, "roles/"))
	case method == http.MethodGet && rest == "permissions":
		handleInternalListPermissions(c, store)
	case method == http.MethodGet && strings.HasPrefix(rest, "permissions/") && strings.HasSuffix(rest, "/roles"):
		handleInternalPermissionRoles(c, store, strings.TrimSuffix(strings.TrimPrefix(rest, "permissions/"), "/roles"))
	case method == http.MethodGet && rest == "assignments":
		handleInternalListAssignments(c, store)
	case method == http.MethodPost && rest == "assignments":
		handleInternalAssign(c, store)
	case method == http.MethodDelete && strings.HasPrefix(rest, "assignments/"):
		handleInternalRevoke(c, store, strings.TrimPrefix(rest, "assignments/"))
	case method == http.MethodGet && rest == "scope-role-grants":
		handleInternalListScopeGrants(c, store)
	case method == http.MethodPost && rest == "scope-role-grants":
		handleInternalAttachScopeGrant(c, store)
	case method == http.MethodDelete && strings.HasPrefix(rest, "scope-role-grants/"):
		handleInternalDetachScopeGrant(c, store, strings.TrimPrefix(rest, "scope-role-grants/"))
	case method == http.MethodGet && rest == "audit-log":
		handleInternalAuditLog(c, store)
	case method == http.MethodPost && rest == "transfer-ownership":
		handleInternalTransferOwnership(c, store)
	case method == http.MethodPost && rest == "reassign-grants":
		handleInternalReassignGrants(c, store)
	default:
		return false
	}
	return true
}

// optionalInt64Query parses an optional integer query parameter. Absent
// means 0 ("no filter"). A present but malformed value responds 400 and
// returns ok=false: a typo'd filter must not silently widen the result set
// to the unfiltered list.
func optionalInt64Query(c *gin.Context, name string) (int64, bool) {
	raw := strings.TrimSpace(c.Query(name))
	if raw == "" {
		return 0, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid " + name})
		return 0, false
	}
	return v, true
}

func handleInternalListRoleDetails(c *gin.Context, store *authpostgres.Store) {
	orgID, ok := optionalInt64Query(c, "organization_id")
	if !ok {
		return
	}
	details, err := store.ListRoleDetails(c.Request.Context(), strings.TrimSpace(c.Query("scope_kind")), orgID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list role details"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"roles": details})
}

type internalCreateRoleRequest struct {
	Name           string `json:"name"`
	DisplayName    string `json:"display_name"`
	Description    string `json:"description"`
	ScopeKind      string `json:"scope_kind"`
	OrganizationID *int64 `json:"organization_id"`
}

func handleInternalCreateRole(c *gin.Context, store *authpostgres.Store) {
	var req internalCreateRoleRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	in := rbac.CreateRoleInput{
		Name:           req.Name,
		DisplayName:    req.DisplayName,
		Description:    req.Description,
		ScopeKind:      req.ScopeKind,
		OrganizationID: req.OrganizationID,
	}
	if err := in.Validate(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	role, err := store.CreateRole(c.Request.Context(), in)
	if err != nil {
		respondInternalRBACError(c, err)
		return
	}
	c.JSON(http.StatusCreated, role)
}

func handleInternalRoleDetail(c *gin.Context, store *authpostgres.Store, idStr string) {
	roleID, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil || roleID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid role id"})
		return
	}
	detail, err := store.GetRoleDetail(c.Request.Context(), roleID)
	if err != nil {
		respondInternalRBACError(c, err)
		return
	}
	c.JSON(http.StatusOK, detail)
}

type internalUpdateRoleRequest struct {
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
}

func handleInternalUpdateRole(c *gin.Context, store *authpostgres.Store, idStr string) {
	roleID, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil || roleID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid role id"})
		return
	}
	var req internalUpdateRoleRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	role, err := store.UpdateRole(c.Request.Context(), roleID, rbac.UpdateRoleInput{
		DisplayName: req.DisplayName,
		Description: req.Description,
	})
	if err != nil {
		respondInternalRBACError(c, err)
		return
	}
	c.JSON(http.StatusOK, role)
}

func handleInternalDeleteRole(c *gin.Context, store *authpostgres.Store, idStr string) {
	roleID, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil || roleID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid role id"})
		return
	}
	if err := store.DeleteRole(c.Request.Context(), roleID); err != nil {
		respondInternalRBACError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

type internalReplaceGrantsRequest struct {
	PermissionIDs []int64 `json:"permission_ids"`
}

func handleInternalReplaceRoleGrants(c *gin.Context, store *authpostgres.Store, idStr string) {
	roleID, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil || roleID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid role id"})
		return
	}
	var req internalReplaceGrantsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if err := store.ReplaceRoleGrants(c.Request.Context(), roleID, req.PermissionIDs); err != nil {
		respondInternalRBACError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

type internalInheritanceRequest struct {
	InheritsFromRoleID int64 `json:"inherits_from_role_id"`
}

func handleInternalAddInheritance(c *gin.Context, store *authpostgres.Store, idStr string) {
	roleID, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil || roleID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid role id"})
		return
	}
	var req internalInheritanceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	edge, err := store.AddRoleInheritance(c.Request.Context(), roleID, req.InheritsFromRoleID)
	if err != nil {
		if errors.Is(err, authpostgres.ErrRoleHierarchyCycle) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "hierarchy_cycle"})
			return
		}
		respondInternalRBACError(c, err)
		return
	}
	c.JSON(http.StatusCreated, edge)
}

func handleInternalDeleteInheritance(c *gin.Context, store *authpostgres.Store, rest string) {
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 3 || parts[1] != "inheritance" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid inheritance path"})
		return
	}
	roleID, err1 := strconv.ParseInt(parts[0], 10, 64)
	parentID, err2 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil || roleID <= 0 || parentID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid role ids"})
		return
	}
	if err := store.DeleteRoleInheritance(c.Request.Context(), roleID, parentID); err != nil {
		respondInternalRBACError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func handleInternalPermissionRoles(c *gin.Context, store *authpostgres.Store, idStr string) {
	permissionID, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil || permissionID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid permission id"})
		return
	}
	direct, inherited, err := store.PermissionRoles(c.Request.Context(), permissionID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve permission roles"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"direct": direct, "inherited": inherited})
}

func handleInternalAuditLog(c *gin.Context, store *authpostgres.Store) {
	query := authpostgres.AuditLogQuery{
		ActorKind:  c.Query("actor_kind"),
		Action:     c.Query("action"),
		TargetKind: c.Query("target_kind"),
	}
	if v, err := strconv.ParseInt(c.Query("actor_id"), 10, 64); err == nil && v > 0 {
		query.ActorID = &v
	}
	if v, err := strconv.ParseInt(c.Query("target_id"), 10, 64); err == nil && v > 0 {
		query.TargetID = &v
	}
	if v, err := time.Parse(time.RFC3339, c.Query("from")); err == nil {
		query.From = &v
	}
	if v, err := time.Parse(time.RFC3339, c.Query("to")); err == nil {
		query.To = &v
	}
	query.Page, _ = strconv.Atoi(c.Query("page"))
	query.PageSize, _ = strconv.Atoi(c.Query("page_size"))
	page, err := store.ListAuditLog(c.Request.Context(), query)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list audit log"})
		return
	}
	c.JSON(http.StatusOK, page)
}

type internalReassignGrantsRequest struct {
	FromUserID int64 `json:"from_user_id"`
	ToUserID   int64 `json:"to_user_id"`
}

// handleInternalReassignGrants moves a user's grants onto another user —
// the RBAC half of an admin user merge in core.
func handleInternalReassignGrants(c *gin.Context, store *authpostgres.Store) {
	var req internalReassignGrantsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	moved, err := store.ReassignPrincipalGrants(c.Request.Context(), req.FromUserID, req.ToUserID)
	if err != nil {
		respondInternalRBACError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"moved": moved})
}

type internalTransferOwnershipRequest struct {
	ScopeKind  string `json:"scope_kind"`
	ScopeID    int64  `json:"scope_id"`
	FromUserID int64  `json:"from_user_id"`
	ToUserID   int64  `json:"to_user_id"`
	GrantedBy  int64  `json:"granted_by"`
	// OrganizationID is the team's organization as core knows it (team
	// scope; ignored at org scope). Optional for an older core.
	OrganizationID int64 `json:"organization_id"`
}

func handleInternalTransferOwnership(c *gin.Context, store *authpostgres.Store) {
	var req internalTransferOwnershipRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	err := store.TransferOwnershipInOrg(c.Request.Context(), req.ScopeKind, req.ScopeID, req.OrganizationID, req.FromUserID, req.ToUserID, req.GrantedBy)
	if err != nil {
		if errors.Is(err, rbac.ErrAssignmentNotFound) {
			c.JSON(http.StatusConflict, gin.H{"error": "from_user is not the current owner", "code": "not_owner"})
			return
		}
		if errors.Is(err, authpostgres.ErrTransferToDisabledMember) {
			c.JSON(http.StatusConflict, gin.H{"error": "to_user's membership in this organization is disabled", "code": "member_disabled"})
			return
		}
		respondInternalRBACError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// handlePermissionSnapshotRoute serves the full permission snapshot peer
// services build their authorization context from. Callers cache it keyed
// by (principal, rbac_version) — the version rides in every delegation JWT.
func handlePermissionSnapshotRoute(c *gin.Context, store *authpostgres.Store, serviceTokenSvc *application.ServiceTokenService) bool {
	path := c.Request.URL.Path
	var rest string
	switch {
	case strings.HasPrefix(path, "/api/auth/internal/principals/"):
		rest = strings.TrimPrefix(path, "/api/auth/internal/principals/")
	case strings.HasPrefix(path, "/auth/internal/principals/"):
		rest = strings.TrimPrefix(path, "/auth/internal/principals/")
	default:
		return false
	}
	if rest == "register" && c.Request.Method == http.MethodPost {
		handleRegisterPrincipal(c, store, serviceTokenSvc)
		return true
	}
	isSnapshot := strings.HasSuffix(rest, "/permission-snapshot")
	isEffective := strings.HasSuffix(rest, "/effective-permissions")
	if c.Request.Method != http.MethodGet || (!isSnapshot && !isEffective) {
		return false
	}
	if _, ok := requireServiceToken(c, serviceTokenSvc, "tokamak-auth"); !ok {
		return true
	}
	if store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return true
	}
	idStr := strings.TrimSuffix(strings.TrimSuffix(rest, "/permission-snapshot"), "/effective-permissions")
	userID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || userID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid principal id"})
		return true
	}
	if isEffective {
		permissions, err := store.EffectivePermissionsForPrincipal(c.Request.Context(), c.Query("principal_kind"), userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list effective permissions"})
			return true
		}
		c.JSON(http.StatusOK, gin.H{"permissions": permissions})
		return true
	}
	snapshot, _, err := store.PermissionSnapshot(c.Request.Context(), strconv.FormatInt(userID, 10))
	if err != nil && !errors.Is(err, authpostgres.ErrPermissionSnapshotEmpty) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load permission snapshot"})
		return true
	}
	c.JSON(http.StatusOK, snapshot)
	return true
}

type registerPrincipalRequest struct {
	AuthProvider string `json:"auth_provider"`
	Issuer       string `json:"issuer"`
	Subject      string `json:"subject"`
	Username     string `json:"username"`
	Email        string `json:"email"`
	Name         string `json:"name"`
}

// handleRegisterPrincipal mints (or resolves) a principal identity for a
// peer service. Auth owns ALL principal ids — core's synthetic agent users
// register here first so the agent's id is an auth id and credentials
// minted for it (API keys) validate without any identity copying.
func handleRegisterPrincipal(c *gin.Context, store *authpostgres.Store, serviceTokenSvc *application.ServiceTokenService) {
	if _, ok := requireServiceToken(c, serviceTokenSvc, "tokamak-auth"); !ok {
		return
	}
	if store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth store unavailable"})
		return
	}
	var req registerPrincipalRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	if strings.TrimSpace(req.Issuer) == "" || strings.TrimSpace(req.Subject) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "issuer and subject are required"})
		return
	}
	principal, err := store.UpsertUser(c.Request.Context(), identity.ExternalIdentity{
		Provider: req.AuthProvider,
		Issuer:   req.Issuer,
		Subject:  req.Subject,
		Username: req.Username,
		Email:    req.Email,
		Name:     req.Name,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to register principal"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"id": principal.ID, "public_id": principal.PublicID})
}

func handleInternalListRoles(c *gin.Context, store *authpostgres.Store) {
	orgID, ok := optionalInt64Query(c, "organization_id")
	if !ok {
		return
	}
	roles, err := store.ListRoles(c.Request.Context(), strings.TrimSpace(c.Query("scope_kind")), orgID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list roles"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"roles": roles})
}

func handleInternalListPermissions(c *gin.Context, store *authpostgres.Store) {
	permissions, err := store.ListRBACPermissions(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list permissions"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"permissions": permissions})
}

func handleInternalListAssignments(c *gin.Context, store *authpostgres.Store) {
	scopeID, ok := optionalInt64Query(c, "scope_id")
	if !ok {
		return
	}
	assignments, err := store.ListAssignments(c.Request.Context(),
		rbac.PrincipalKind(strings.TrimSpace(c.Query("principal_kind"))),
		strings.TrimSpace(c.Query("principal_id")),
		strings.TrimSpace(c.Query("scope_kind")),
		scopeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list assignments"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"assignments": assignments})
}

type internalAssignRequest struct {
	PrincipalKind   string     `json:"principal_kind"`
	PrincipalID     string     `json:"principal_id"`
	RoleID          int64      `json:"role_id"`
	ScopeKind       string     `json:"scope_kind"`
	ScopeID         *int64     `json:"scope_id"`
	OrganizationID  *int64     `json:"organization_id"`
	GrantedByUserID *int64     `json:"granted_by_user_id"`
	ExpiresAt       *time.Time `json:"expires_at"`
}

func handleInternalAssign(c *gin.Context, store *authpostgres.Store) {
	var req internalAssignRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	in := rbac.AssignInput{
		PrincipalKind:   rbac.PrincipalKind(req.PrincipalKind),
		PrincipalID:     req.PrincipalID,
		RoleID:          req.RoleID,
		ScopeKind:       req.ScopeKind,
		ScopeID:         req.ScopeID,
		OrganizationID:  req.OrganizationID,
		GrantedByUserID: req.GrantedByUserID,
		ExpiresAt:       req.ExpiresAt,
	}
	if err := in.Validate(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	assignment, err := store.Assign(c.Request.Context(), in)
	if err != nil {
		respondInternalRBACError(c, err)
		return
	}
	c.JSON(http.StatusCreated, assignment)
}

func handleInternalRevoke(c *gin.Context, store *authpostgres.Store, publicID string) {
	if err := store.Revoke(c.Request.Context(), publicID); err != nil {
		respondInternalRBACError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func handleInternalListScopeGrants(c *gin.Context, store *authpostgres.Store) {
	scopeID, ok := optionalInt64Query(c, "scope_id")
	if !ok {
		return
	}
	// id narrows to one grant — the numeric-id → public_id resolution path
	// core's admin forwarding uses for detach.
	grantID, ok := optionalInt64Query(c, "id")
	if !ok {
		return
	}
	grants, err := store.ListScopeRoleGrants(c.Request.Context(), c.Query("scope_kind"), scopeID, grantID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list scope role grants"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"grants": grants})
}

type internalAttachScopeGrantRequest struct {
	ScopeKind       string     `json:"scope_kind"`
	ScopeID         *int64     `json:"scope_id"`
	RoleID          int64      `json:"role_id"`
	GrantedByUserID *int64     `json:"granted_by_user_id"`
	ExpiresAt       *time.Time `json:"expires_at"`
	Reason          string     `json:"reason"`
}

func handleInternalAttachScopeGrant(c *gin.Context, store *authpostgres.Store) {
	var req internalAttachScopeGrantRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	grant, err := store.AttachScopeRole(c.Request.Context(), authpostgres.AttachScopeRoleInput{
		ScopeKind:       req.ScopeKind,
		ScopeID:         req.ScopeID,
		RoleID:          req.RoleID,
		GrantedByUserID: req.GrantedByUserID,
		ExpiresAt:       req.ExpiresAt,
		Reason:          req.Reason,
	})
	if err != nil {
		respondInternalRBACError(c, err)
		return
	}
	c.JSON(http.StatusCreated, grant)
}

func handleInternalDetachScopeGrant(c *gin.Context, store *authpostgres.Store, publicID string) {
	if err := store.DetachScopeRole(c.Request.Context(), publicID); err != nil {
		respondInternalRBACError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// respondInternalRBACError maps RBAC domain errors onto the statuses core's
// forwarding handlers translate back to the caller.
func respondInternalRBACError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, rbac.ErrAssignmentNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, rbac.ErrSystemRoleImmutable):
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error(), "code": "system_role_immutable"})
	case errors.Is(err, rbac.ErrLastPlatformAdminFloor), errors.Is(err, rbac.ErrScopeOwnerFloor):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "owner_floor"})
	case errors.Is(err, rbac.ErrOwnerNotAssignable):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "owner_not_assignable"})
	case errors.Is(err, rbac.ErrRoleModelFrozen):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "role_model_frozen"})
	case errors.Is(err, rbac.ErrRecoveryRoleCannotExpire):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "recovery_role_cannot_expire"})
	case errors.Is(err, rbac.ErrInvalidRole),
		errors.Is(err, rbac.ErrInvalidScopeKind),
		errors.Is(err, rbac.ErrInvalidScopeID),
		errors.Is(err, rbac.ErrInvalidPrincipalKind):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "rbac operation failed"})
	}
}
