package adminusers

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/user"
	middleware "tokamak/core/internal/middleware"
)

// ImpersonateHandler handles admin user impersonation.
type ImpersonateHandler struct {
	cfg         *config.Config
	tokenIssuer contract.ImpersonationTokenIssuer
	userService *user.Service
	orgService  *organization.Service
	audit       *audit.AdminAuditLogger
	logger      zerolog.Logger
}

// NewImpersonateHandler creates a new impersonation handler.
//
// The contract.ImpersonationTokenIssuer dependency keeps the handler off
// the gateway/auth + infra/auth imports (depguard fence — plan §6.2);
// wire binds the gateway-side adapter at the composition root.
func NewImpersonateHandler(
	cfg *config.Config,
	tokenIssuer contract.ImpersonationTokenIssuer,
	userService *user.Service,
	orgService *organization.Service,
	auditLogger *audit.AdminAuditLogger,
	logger zerolog.Logger,
) *ImpersonateHandler {
	return &ImpersonateHandler{
		cfg:         cfg,
		tokenIssuer: tokenIssuer,
		userService: userService,
		orgService:  orgService,
		audit:       auditLogger,
		logger:      logger.With().Str("handler", "impersonate").Logger(),
	}
}

type impersonateRequest struct {
	Email string `json:"email" binding:"required,email"`
}

type impersonateResponse struct {
	AccessToken  string           `json:"access_token"`
	RefreshToken string           `json:"refresh_token"`
	ExpiresIn    int              `json:"expires_in"`
	TokenType    string           `json:"token_type"`
	User         impersonatedUser `json:"user"`
	// OrganizationID is the organization this session was opened to act on.
	//
	// Impersonation mints a session for the target USER, and that user's
	// active organization is whichever one they last used — not necessarily
	// the org the operator entered. Without this field the caller had no way
	// to tell the difference: entering org A through impersonate-owner handed
	// back a session sitting in org B, so an operator who came to fix org A
	// edited org B's roster and settings while the audit row said org A.
	//
	// Set only on the organization-owner path; email impersonation names a
	// user, not an org, and omits it.
	OrganizationID *uint `json:"organization_id,omitempty"`
}

type impersonatedUser struct {
	ID       string  `json:"id"`
	Email    *string `json:"email,omitempty"`
	Name     *string `json:"name,omitempty"`
	Username *string `json:"username,omitempty"`
	Picture  *string `json:"picture,omitempty"`
}

// Impersonate generates a token pair for the target user, allowing the admin
// to act as that user. Gated by ADMIN_IMPERSONATION_ENABLED config.
func (h *ImpersonateHandler) Impersonate(c *gin.Context) {
	if !h.impersonationEnabled(c) {
		return
	}

	var req impersonateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		h.logger.Warn().
			Err(err).
			Str("client_ip", c.ClientIP()).
			Msg("Impersonation request has invalid body")
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "bad_request",
			"message": "A valid email address is required in the request body",
		})
		return
	}

	principal, ok := h.requirePrincipal(c)
	if !ok {
		return
	}

	targetEmail := strings.ToLower(strings.TrimSpace(req.Email))

	h.logger.Info().
		Str("admin_id", principal.ID).
		Str("admin_email", principal.Email).
		Str("target_email", targetEmail).
		Msg("Admin impersonation requested")

	// Look up target user by email
	targetUser, err := h.userService.FindByEmail(c.Request.Context(), targetEmail)
	if err != nil {
		h.logger.Error().
			Err(err).
			Str("admin_id", principal.ID).
			Str("target_email", targetEmail).
			Msg("Failed to look up target user by email")
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "not_found",
			"message": fmt.Sprintf("User with email %q not found", targetEmail),
		})
		return
	}
	if targetUser == nil {
		h.logger.Warn().
			Str("admin_id", principal.ID).
			Str("target_email", targetEmail).
			Msg("Target user not found for impersonation")
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "not_found",
			"message": fmt.Sprintf("User with email %q not found", targetEmail),
		})
		return
	}

	// Prevent self-impersonation
	targetID := fmt.Sprintf("%d", targetUser.ID)
	if targetID == principal.ID {
		h.logger.Warn().
			Str("admin_id", principal.ID).
			Str("target_email", targetEmail).
			Msg("Admin attempted to impersonate themselves")
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "bad_request",
			"message": "Cannot impersonate yourself",
		})
		return
	}

	// Email impersonation names a user, not an organization — no org entered.
	h.issueImpersonation(c, principal, targetUser, gin.H{
		"target_email": targetEmail,
		"target_id":    targetID,
	}, nil)
}

// ImpersonateOrganizationOwner mints an impersonation session for the OWNER of
// the given organization — the one sanctioned way for a platform operator to
// reach an org's internals once the Platform -> Organization wall is in force.
//
// Everything about it is deliberate: the target is resolved from the org's
// recorded owner rather than named by the caller (so the audit trail says
// which org was entered, not merely which user), it is gated by the same
// ADMIN_IMPERSONATION_ENABLED flag as email impersonation, and an org with no
// owner answers 400 no_owner instead of silently picking someone — an org
// nobody owns is a state to fix, not to work around.
//
// POST /v1/admin/organizations/:id/impersonate-owner
func (h *ImpersonateHandler) ImpersonateOrganizationOwner(c *gin.Context) {
	if !h.impersonationEnabled(c) {
		return
	}
	orgID, ok := parseOrgID(c)
	if !ok {
		return
	}
	principal, ok := h.requirePrincipal(c)
	if !ok {
		return
	}
	if h.orgService == nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error":   "internal_error",
			"message": "organization service unavailable",
		})
		return
	}

	org, err := h.orgService.GetOrganizationByID(c.Request.Context(), orgID)
	if err != nil {
		h.logger.Warn().Err(err).Uint("org_id", orgID).Str("admin_id", principal.ID).
			Msg("Owner impersonation failed: organization lookup failed")
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "not_found",
			"message": "Organization not found",
		})
		return
	}
	if org.OwnerID == nil || *org.OwnerID == 0 {
		h.logger.Warn().Uint("org_id", orgID).Str("admin_id", principal.ID).
			Msg("Owner impersonation failed: organization has no owner")
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "no_owner",
			"message": "organization has no owner to impersonate; assign an owner first",
		})
		return
	}

	targetUser, err := h.userService.GetByID(c.Request.Context(), *org.OwnerID)
	if err != nil || targetUser == nil {
		h.logger.Error().Err(err).Uint("org_id", orgID).Uint("owner_id", *org.OwnerID).
			Msg("Owner impersonation failed: owner account not found")
		c.JSON(http.StatusNotFound, gin.H{
			"error":   "not_found",
			"message": "The organization's owner account no longer exists; assign a new owner first",
		})
		return
	}

	// Self-impersonation guard, compared as ids rather than formatted strings:
	// a principal id that isn't a plain integer would otherwise never match and
	// silently defeat the check.
	if principalID, ok := parsePrincipalUserID(principal.ID); ok && principalID == targetUser.ID {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "bad_request",
			"message": "Cannot impersonate yourself",
		})
		return
	}

	// Hand the entered org back with the session. The audit row already
	// records it; the caller needs it too, or it cannot tell that the owner's
	// own active organization is a different one.
	enteredOrg := orgID
	h.issueImpersonation(c, principal, targetUser, gin.H{
		"target_id":  fmt.Sprintf("%d", targetUser.ID),
		"target_org": orgID,
		"via":        "organization_owner",
	}, &enteredOrg)
}

// impersonationEnabled writes the 403 and returns false when impersonation is
// switched off for this deployment.
func (h *ImpersonateHandler) impersonationEnabled(c *gin.Context) bool {
	if h.cfg.AdminImpersonationEnabled {
		return true
	}
	h.logger.Warn().
		Str("client_ip", c.ClientIP()).
		Str("user_agent", c.Request.UserAgent()).
		Msg("Impersonation attempt rejected: ADMIN_IMPERSONATION_ENABLED is false")
	c.JSON(http.StatusForbidden, gin.H{
		"error":   "forbidden",
		"message": "Admin impersonation is disabled. Set ADMIN_IMPERSONATION_ENABLED=true to enable.",
	})
	return false
}

// requirePrincipal writes the 401 and returns false when no caller identity
// reached the handler.
func (h *ImpersonateHandler) requirePrincipal(c *gin.Context) (domain.Principal, bool) {
	principal, ok := middleware.PrincipalFromContext(c)
	if !ok {
		h.logger.Error().Str("client_ip", c.ClientIP()).Msg("Impersonation failed: no principal in context")
		c.JSON(http.StatusUnauthorized, gin.H{
			"error":   "unauthorized",
			"message": "Authentication required",
		})
		return principal, false
	}
	return principal, true
}

// parsePrincipalUserID parses a principal id into the core user id space.
// Reports false for a non-numeric id (service principals), which cannot match
// a user row.
func parsePrincipalUserID(id string) (uint, bool) {
	parsed, err := strconv.ParseUint(strings.TrimSpace(id), 10, 64)
	if err != nil || parsed == 0 {
		return 0, false
	}
	return uint(parsed), true
}

// issueImpersonation mints the access + refresh pair for targetUser, stores the
// refresh hash, audits the act, and writes the session response. Shared by both
// doors (email-targeted and organization-owner) so they cannot drift in what
// they issue or what they record.
// enteredOrgID is the organization the session was opened to act on, or nil
// for email impersonation which targets a user rather than an org.
func (h *ImpersonateHandler) issueImpersonation(c *gin.Context, principal domain.Principal, targetUser *user.User, auditPayload gin.H, enteredOrgID *uint) {
	targetID := fmt.Sprintf("%d", targetUser.ID)

	// Determine roles for the target user from RBAC (platform-scope admin).
	var roles []string
	if middleware.HasCentralPlatformAdminUserID(c.Request.Context(), targetUser.ID) {
		roles = append(roles, "admin")
	}

	targetAppUser := toContractAppUser(targetUser)

	accessToken, err := h.tokenIssuer.IssueImpersonationAccessToken(
		targetAppUser, roles, principal.ID, principal.Email,
	)
	if err != nil {
		h.logger.Error().Err(err).
			Str("admin_id", principal.ID).
			Str("target_id", targetID).
			Msg("Failed to issue impersonation access token")
		c.JSON(http.StatusInternalServerError, gin.H{
			"error":   "internal_error",
			"message": "Failed to issue impersonation token",
		})
		return
	}

	refreshToken, err := h.tokenIssuer.IssueRefreshToken(targetAppUser)
	if err != nil {
		h.logger.Error().Err(err).
			Str("admin_id", principal.ID).
			Str("target_id", targetID).
			Msg("Failed to issue impersonation refresh token")
		c.JSON(http.StatusInternalServerError, gin.H{
			"error":   "internal_error",
			"message": "Failed to issue refresh token",
		})
		return
	}

	// Store the refresh token (issuer hashes server-side).
	if err := h.tokenIssuer.StoreRefreshToken(c.Request.Context(), targetUser.ID, refreshToken, time.Now().Add(h.tokenIssuer.RefreshTTL())); err != nil {
		h.logger.Error().Err(err).
			Str("admin_id", principal.ID).
			Str("target_id", targetID).
			Msg("Failed to store impersonation refresh token hash")
		c.JSON(http.StatusInternalServerError, gin.H{
			"error":   "internal_error",
			"message": "Failed to store refresh token",
		})
		return
	}

	h.logAudit(c, "impersonate_user", "user", targetID, auditPayload, http.StatusOK, nil)

	h.logger.Info().
		Str("admin_id", principal.ID).
		Str("admin_email", principal.Email).
		Str("target_id", targetID).
		Msg("Admin impersonation successful")

	c.JSON(http.StatusOK, impersonateResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresIn:    int(h.tokenIssuer.AccessTTL().Seconds()),
		TokenType:    "Bearer",
		User: impersonatedUser{
			ID:       targetID,
			Email:    targetUser.Email,
			Name:     targetUser.Name,
			Username: targetUser.Username,
			Picture:  targetUser.Picture,
		},
		OrganizationID: enteredOrgID,
	})
}

func (h *ImpersonateHandler) logAudit(c *gin.Context, action, resourceType, resourceID string, payload any, status int, err error) {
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

// toContractAppUser is a field-for-field copy from the domain user to
// the contract boundary type. Used at the impersonation handler's
// edges so the contract.ImpersonationTokenIssuer interface stays free
// of domain imports.
func toContractAppUser(u *user.User) *contract.AppUser {
	if u == nil {
		return nil
	}
	return &contract.AppUser{
		ID:           u.ID,
		AuthProvider: u.AuthProvider,
		Issuer:       u.Issuer,
		Subject:      u.Subject,
		Username:     u.Username,
		Email:        u.Email,
		Name:         u.Name,
		Picture:      u.Picture,
		LastLoginAt:  u.LastLoginAt,
		CreatedAt:    u.CreatedAt,
		UpdatedAt:    u.UpdatedAt,
	}
}
