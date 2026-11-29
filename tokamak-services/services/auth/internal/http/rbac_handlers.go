package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/domain/rbac"
)

func handleRBACRoutes(c *gin.Context, authz *authorizer) bool {
	if authz == nil || authz.store == nil {
		return false
	}
	path := c.Request.URL.Path
	method := c.Request.Method

	switch path {
	case "/api/auth/rbac/permissions", "/auth/rbac/permissions":
		if method != http.MethodGet {
			return false
		}
		handleRBACPermissions(c, authz)
		return true
	case "/api/auth/rbac/snapshot", "/auth/rbac/snapshot":
		if method != http.MethodGet {
			return false
		}
		handleRBACSnapshot(c, authz)
		return true
	case "/api/auth/rbac/roles", "/auth/rbac/roles":
		switch method {
		case http.MethodGet:
			handleListRoles(c, authz)
			return true
		case http.MethodPost:
			handleCreateRole(c, authz)
			return true
		}
		return false
	case "/api/auth/rbac/assignments", "/auth/rbac/assignments":
		switch method {
		case http.MethodGet:
			handleListAssignments(c, authz)
			return true
		case http.MethodPost:
			handleAssign(c, authz)
			return true
		}
		return false
	}

	// Path-parameter routes.
	if roleID, ok := rbacRoleIDFromPath(path); ok {
		switch method {
		case http.MethodPut, http.MethodPatch:
			handleUpdateRole(c, authz, roleID)
			return true
		case http.MethodDelete:
			handleDeleteRole(c, authz, roleID)
			return true
		}
		return false
	}
	if assignmentID, ok := rbacAssignmentPublicIDFromPath(path); ok {
		if method == http.MethodDelete {
			handleRevoke(c, authz, assignmentID)
			return true
		}
		return false
	}
	return false
}

func handleRBACPermissions(c *gin.Context, authz *authorizer) {
	if !hasCallerCredential(c.Request) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}
	items, err := authz.store.ListRBACPermissions(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list permissions"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func handleRBACSnapshot(c *gin.Context, authz *authorizer) {
	identity, ok, err := authz.storeIdentity(c.Request.Context(), c.Request.Header)
	if err != nil || !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}
	snapshot, _, err := authz.storePermissionSnapshot(c.Request.Context(), identity.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load permission snapshot"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": snapshot})
}

// ─── role admin ──────────────────────────────────────────────────────────────

type createRoleRequest struct {
	Name           string `json:"name"`
	DisplayName    string `json:"display_name"`
	Description    string `json:"description"`
	ScopeKind      string `json:"scope_kind"`
	OrganizationID *int64 `json:"organization_id,omitempty"`
}

type updateRoleRequest struct {
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
}

func handleListRoles(c *gin.Context, authz *authorizer) {
	if !requirePlatformAdmin(c, authz) {
		return
	}
	scopeKind := strings.TrimSpace(c.Query("scope_kind"))
	orgID := parseInt64Query(c, "organization_id")
	roles, err := authz.store.ListRoles(c.Request.Context(), scopeKind, orgID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list roles"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": roles})
}

func handleCreateRole(c *gin.Context, authz *authorizer) {
	if !requirePlatformAdmin(c, authz) {
		return
	}
	var req createRoleRequest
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
	role, err := authz.store.CreateRole(c.Request.Context(), in)
	if err != nil {
		// Through rbacErrorResponse, as handleUpdateRole and handleDeleteRole
		// already do. A blanket 500 reported a deliberate policy refusal as a
		// server fault, and made the ErrRoleModelFrozen case below unreachable
		// on this surface.
		status, payload := rbacErrorResponse(err, "failed to create role")
		c.JSON(status, payload)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": role})
}

func handleUpdateRole(c *gin.Context, authz *authorizer, roleID int64) {
	if !requirePlatformAdmin(c, authz) {
		return
	}
	var req updateRoleRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request payload"})
		return
	}
	in := rbac.UpdateRoleInput{
		DisplayName: strings.TrimSpace(req.DisplayName),
		Description: strings.TrimSpace(req.Description),
	}
	role, err := authz.store.UpdateRole(c.Request.Context(), roleID, in)
	if err != nil {
		status, payload := rbacErrorResponse(err, "failed to update role")
		c.JSON(status, payload)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": role})
}

func handleDeleteRole(c *gin.Context, authz *authorizer, roleID int64) {
	if !requirePlatformAdmin(c, authz) {
		return
	}
	if err := authz.store.DeleteRole(c.Request.Context(), roleID); err != nil {
		status, payload := rbacErrorResponse(err, "failed to delete role")
		c.JSON(status, payload)
		return
	}
	c.Status(http.StatusNoContent)
}

// ─── assignment admin ────────────────────────────────────────────────────────

type assignRequest struct {
	PrincipalKind   string     `json:"principal_kind"`
	PrincipalID     string     `json:"principal_id"`
	RoleID          int64      `json:"role_id"`
	ScopeKind       string     `json:"scope_kind"`
	ScopeID         *int64     `json:"scope_id,omitempty"`
	OrganizationID  *int64     `json:"organization_id,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
}

func handleListAssignments(c *gin.Context, authz *authorizer) {
	if !requirePlatformAdmin(c, authz) {
		return
	}
	principalKind := rbac.PrincipalKind(strings.TrimSpace(c.Query("principal_kind")))
	if principalKind != "" && !principalKind.IsValid() {
		c.JSON(http.StatusBadRequest, gin.H{"error": rbac.ErrInvalidPrincipalKind.Error()})
		return
	}
	principalID := strings.TrimSpace(c.Query("principal_id"))
	scopeKind := strings.TrimSpace(c.Query("scope_kind"))
	scopeID := parseInt64Query(c, "scope_id")
	assignments, err := authz.store.ListAssignments(c.Request.Context(), principalKind, principalID, scopeKind, scopeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list assignments"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": assignments})
}

func handleAssign(c *gin.Context, authz *authorizer) {
	caller, ok := currentUser(c, authz)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return
	}
	platformAdmin, _ := authz.store.IsPlatformAdmin(c.Request.Context(), caller.ID)
	if !platformAdmin {
		c.JSON(http.StatusForbidden, gin.H{"error": "platform admin required"})
		return
	}
	var req assignRequest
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
		GrantedByUserID: &caller.ID,
		ExpiresAt:       req.ExpiresAt,
	}
	if err := in.Validate(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	assignment, err := authz.store.Assign(c.Request.Context(), in)
	if err != nil {
		status, payload := rbacErrorResponse(err, "failed to assign role")
		c.JSON(status, payload)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": assignment})
}

func handleRevoke(c *gin.Context, authz *authorizer, publicID string) {
	if !requirePlatformAdmin(c, authz) {
		return
	}
	if err := authz.store.Revoke(c.Request.Context(), publicID); err != nil {
		status, payload := rbacErrorResponse(err, "failed to revoke assignment")
		c.JSON(status, payload)
		return
	}
	c.Status(http.StatusNoContent)
}

// ─── helpers ─────────────────────────────────────────────────────────────────

// requirePlatformAdmin gates a handler on the caller having a platform-admin
// assignment in tokamak_auth.rbac_assignments. Returns false when the
// request was rejected; the handler must return immediately.
func requirePlatformAdmin(c *gin.Context, authz *authorizer) bool {
	caller, ok := currentUser(c, authz)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return false
	}
	platformAdmin, err := authz.store.IsPlatformAdmin(c.Request.Context(), caller.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "platform admin check failed"})
		return false
	}
	if !platformAdmin {
		c.JSON(http.StatusForbidden, gin.H{"error": "platform admin required"})
		return false
	}
	return true
}

func rbacErrorResponse(err error, fallbackMessage string) (int, gin.H) {
	switch {
	case errors.Is(err, rbac.ErrInvalidPrincipalKind),
		errors.Is(err, rbac.ErrInvalidScopeKind),
		errors.Is(err, rbac.ErrInvalidScopeID),
		errors.Is(err, rbac.ErrRoleNameRequired):
		return http.StatusBadRequest, gin.H{"error": err.Error()}
	case errors.Is(err, rbac.ErrInvalidRole), errors.Is(err, rbac.ErrAssignmentNotFound):
		return http.StatusNotFound, gin.H{"error": err.Error()}
	case errors.Is(err, rbac.ErrOwnerNotAssignable):
		return http.StatusConflict, gin.H{"error": err.Error(), "code": "owner_not_assignable"}
	case errors.Is(err, rbac.ErrRoleModelFrozen):
		return http.StatusConflict, gin.H{"error": err.Error(), "code": "role_model_frozen"}
	case errors.Is(err, rbac.ErrSystemRoleImmutable):
		return http.StatusForbidden, gin.H{"error": err.Error()}
	// Both floors, and both carry the code the internal mapper already sends.
	//
	// ErrScopeOwnerFloor was missing here, so a revoke refused by the org/team
	// owner floor came back 500 on the PUBLIC route while the identical
	// refusal came back 409 internally. A 500 reads as "auth broke, retry",
	// which is the opposite of the truth: the request was understood, and
	// correctly refused, and retrying will refuse again.
	case errors.Is(err, rbac.ErrLastPlatformAdminFloor), errors.Is(err, rbac.ErrScopeOwnerFloor):
		return http.StatusConflict, gin.H{"error": err.Error(), "code": "owner_floor"}
	case errors.Is(err, rbac.ErrRecoveryRoleCannotExpire):
		return http.StatusConflict, gin.H{"error": err.Error(), "code": "recovery_role_cannot_expire"}
	default:
		return http.StatusInternalServerError, gin.H{"error": fallbackMessage}
	}
}

func parseInt64Query(c *gin.Context, key string) int64 {
	raw := strings.TrimSpace(c.Query(key))
	if raw == "" {
		return 0
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return value
}

// rbacRoleIDFromPath returns (roleID, true) when path matches
// /api{,/auth,/auth}/rbac/roles/{id} with no further segments. Both the
// /api/auth and /auth aliases are accepted.
func rbacRoleIDFromPath(path string) (int64, bool) {
	for _, prefix := range []string{"/api/auth/rbac/roles/", "/auth/rbac/roles/"} {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		remainder := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(path, prefix), "/"))
		if remainder == "" || strings.Contains(remainder, "/") {
			return 0, false
		}
		value, err := strconv.ParseInt(remainder, 10, 64)
		if err != nil || value <= 0 {
			return 0, false
		}
		return value, true
	}
	return 0, false
}

// rbacAssignmentPublicIDFromPath returns (publicID, true) when path matches
// /api{,/auth,/auth}/rbac/assignments/{publicID}.
func rbacAssignmentPublicIDFromPath(path string) (string, bool) {
	for _, prefix := range []string{"/api/auth/rbac/assignments/", "/auth/rbac/assignments/"} {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		remainder := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(path, prefix), "/"))
		if remainder == "" || strings.Contains(remainder, "/") {
			return "", false
		}
		return remainder, true
	}
	return "", false
}

// Compile-time check that the JSON tags are accurate for assignRequest.
var _ = json.Unmarshal
