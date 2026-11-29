package adminusers

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/domain/authz"
	"tokamak/core/internal/domain/rbac"
	"tokamak/core/internal/domain/user"
	middleware "tokamak/core/internal/middleware"
)

// RBACAdmin is the narrow consumer-side port this handler needs on the
// auth-backed RBAC admin client (the auth service is the single RBAC
// store). The production implementation is the HTTP forwarding client in
// internal/infra/auth (RBACAdminClient), bound by Wire — the handler tree
// must not import internal/infra/auth directly (R12 depguard fence).
type RBACAdmin interface {
	ListRoles(ctx context.Context, scopeKind rbac.ScopeKind, organizationID *uint) ([]rbac.Role, error)
	Assign(ctx context.Context, principalKind rbac.PrincipalKind, principalID, roleID uint, scope rbac.Scope, grantedBy uint, expiresAt *time.Time, reason string) (*rbac.Assignment, error)
	ListAssignmentsByPrincipal(ctx context.Context, principalKind rbac.PrincipalKind, principalID uint) ([]rbac.Assignment, error)
	Revoke(ctx context.Context, id uint, principalKind rbac.PrincipalKind, principalID uint) error
	// SetUserDisabled suspends/re-activates a user in the auth store — the
	// authoritative kill switch that gates their API keys and live sessions.
	SetUserDisabled(ctx context.Context, userID uint, disabled bool) error
	// DisabledUserIDs returns which of the given ids are currently suspended,
	// for the People-list "Enabled/Disabled" badge (best-effort display).
	DisabledUserIDs(ctx context.Context, userIDs []uint) (map[uint]bool, error)
}

type AdminUserHandler struct {
	audit       *audit.AdminAuditLogger
	userService *user.Service
	rbacAdmin   RBACAdmin
	access      authz.AccessReader
}

func NewAdminUserHandler(auditLogger *audit.AdminAuditLogger, userService *user.Service, rbacAdmin RBACAdmin, access authz.AccessReader) *AdminUserHandler {
	return &AdminUserHandler{
		audit:       auditLogger,
		userService: userService,
		rbacAdmin:   rbacAdmin,
		access:      access,
	}
}

// platformSystemRole resolves the seeded system role for (platform,
// name) through the auth-backed role list. Returns nil when the seed is
// missing.
func (h *AdminUserHandler) platformSystemRole(ctx context.Context, name rbac.RoleName) (*rbac.Role, error) {
	roles, err := h.rbacAdmin.ListRoles(ctx, rbac.ScopePlatform, nil)
	if err != nil {
		return nil, err
	}
	for i := range roles {
		if roles[i].IsSystem && roles[i].Name == name {
			return &roles[i], nil
		}
	}
	return nil, nil
}

// ListUsers and GetUser moved to person.go (PersonHandler). The list is the
// same contract plus the directory columns; GetUser used to answer 501 and
// now returns the person page's payload. They are gone from this file rather
// than kept as thin shims so there is one implementation of each route.

func (h *AdminUserHandler) CreateUser(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "user management via external IdP removed"})
}

func (h *AdminUserHandler) UpdateUser(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "user management via external IdP removed"})
}

func (h *AdminUserHandler) DeleteUser(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "user management via external IdP removed"})
}

// ActivateUser clears a user's suspension so their credentials work again.
func (h *AdminUserHandler) ActivateUser(c *gin.Context) {
	h.setUserDisabled(c, false)
}

// DeactivateUser suspends a user. Unlike disabling the account in the external
// IdP (which only blocks new interactive logins), this gates the account in
// tokamak_auth — so the user's long-lived API keys AND any live session are
// rejected on their next request.
func (h *AdminUserHandler) DeactivateUser(c *gin.Context) {
	h.setUserDisabled(c, true)
}

// setUserDisabled is the shared body for (de)activation. Auth is the single
// source of truth for the suspend flag; core just forwards the toggle and
// audit-logs it.
func (h *AdminUserHandler) setUserDisabled(c *gin.Context, disabled bool) {
	userID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || userID == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid user ID"})
		return
	}
	if h.rbacAdmin == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "auth service not configured"})
		return
	}

	action := "activate_user"
	if disabled {
		action = "deactivate_user"
		// Guard against self-lockout: an admin suspending their own account
		// would immediately lose the session they need to undo it.
		if principal, ok := middleware.PrincipalFromContext(c); ok {
			if selfID, perr := strconv.ParseUint(principal.ID, 10, 64); perr == nil && selfID == userID {
				c.JSON(http.StatusBadRequest, gin.H{"error": "cannot deactivate your own account"})
				return
			}
		}
	}

	if err := h.rbacAdmin.SetUserDisabled(c.Request.Context(), uint(userID), disabled); err != nil {
		h.logAudit(c, action, "user", fmt.Sprintf("%d", userID), gin.H{"disabled": disabled}, http.StatusInternalServerError, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update user status"})
		return
	}

	h.logAudit(c, action, "user", fmt.Sprintf("%d", userID), gin.H{"disabled": disabled}, http.StatusOK, nil)
	message := "user activated"
	if disabled {
		message = "user deactivated"
	}
	c.JSON(http.StatusOK, gin.H{"message": message, "enabled": !disabled})
}

// AssignRole grants the user a platform-scope admin role via the
// centralized RBAC engine. Replaces the legacy users.is_admin toggle
// (the column no longer exists).
func (h *AdminUserHandler) AssignRole(c *gin.Context) {
	role := c.Param("role")
	if role != "admin" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "only 'admin' role is supported"})
		return
	}

	userID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid user ID"})
		return
	}

	if h.rbacAdmin == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "rbac service not configured"})
		return
	}
	ctx := c.Request.Context()
	systemRole, err := h.platformSystemRole(ctx, rbac.RoleAdmin)
	if err != nil || systemRole == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve platform admin role"})
		return
	}
	grantedBy := uint(0)
	if principal, ok := middleware.PrincipalFromContext(c); ok {
		if id, perr := strconv.ParseUint(principal.ID, 10, 64); perr == nil {
			grantedBy = uint(id)
		}
	}
	if _, err := h.rbacAdmin.Assign(ctx, rbac.PrincipalUser, uint(userID), systemRole.ID,
		rbac.Scope{Kind: rbac.ScopePlatform},
		grantedBy, nil, "admin handler: assign_role admin"); err != nil {
		h.logAudit(c, "assign_role", "user", fmt.Sprintf("%d", userID), gin.H{"role": role}, http.StatusInternalServerError, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to assign role"})
		return
	}

	h.logAudit(c, "assign_role", "user", fmt.Sprintf("%d", userID), gin.H{"role": role}, http.StatusOK, nil)
	c.JSON(http.StatusOK, gin.H{"message": "admin role assigned"})
}

// RemoveRole revokes the user's platform-scope admin assignment via RBAC.
// Looks up the existing assignment by listing the user's principal-side
// grants and matching scope=platform + role=admin/owner. Returns 404 if
// no such assignment exists; surfaces 409 from the engine when the
// revoke would leave the platform without a healthy owner.
func (h *AdminUserHandler) RemoveRole(c *gin.Context) {
	role := c.Param("role")
	if role != "admin" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "only 'admin' role is supported"})
		return
	}

	userID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid user ID"})
		return
	}
	if h.rbacAdmin == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "rbac service not configured"})
		return
	}

	ctx := c.Request.Context()
	assigns, err := h.rbacAdmin.ListAssignmentsByPrincipal(ctx, rbac.PrincipalUser, uint(userID))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list assignments"})
		return
	}
	var assignmentID uint
	for _, a := range assigns {
		if a.ScopeKind == rbac.ScopePlatform && a.RoleName == rbac.RoleAdmin {
			assignmentID = a.ID
			break
		}
	}
	if assignmentID == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "user is not a platform admin"})
		return
	}
	if err := h.rbacAdmin.Revoke(ctx, assignmentID, rbac.PrincipalUser, uint(userID)); err != nil {
		h.logAudit(c, "remove_role", "user", fmt.Sprintf("%d", userID), gin.H{"role": role}, http.StatusInternalServerError, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to remove role"})
		return
	}

	h.logAudit(c, "remove_role", "user", fmt.Sprintf("%d", userID), gin.H{"role": role}, http.StatusOK, nil)
	c.JSON(http.StatusOK, gin.H{"message": "admin role removed"})
}

// silenceUnusedTime keeps the time import wired in if RemoveRole's
// expires_at handling is added later; harmless and avoids churn.
var _ = time.Time{}

func (h *AdminUserHandler) logAudit(c *gin.Context, action, resourceType, resourceID string, payload any, status int, err error) {
	if h.audit == nil {
		return
	}
	principal, _ := middleware.PrincipalFromContext(c)
	h.audit.Log(c.Request.Context(), audit.AdminAuditEntry{
		AdminUserID: principal.ID,
		AdminEmail:  principal.Email,
		Action:      action,
		Resource:    resourceType,
		ResourceID:  resourceID,
		Payload:     payload,
		StatusCode:  status,
		IPAddress:   c.ClientIP(),
		UserAgent:   c.Request.UserAgent(),
		Error:       err,
	})
}
