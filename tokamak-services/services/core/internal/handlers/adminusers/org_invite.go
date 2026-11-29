package adminusers

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/organizationinvite"
	"tokamak/core/internal/domain/team"
	"tokamak/core/internal/domain/user"
	"tokamak/core/internal/responses"
)

// OrgInviteHandler is an organization's front door.
//
// Before it, nothing let an org's own admins bring somebody in. The platform
// invite flow is an ACCESS request — "may this address use Tokamak at all" —
// with no organization on it, and since the Platform -> Organization wall an
// org admin cannot reach the platform user directory to look up the numeric
// id that PUT /v1/admin/active-org/members/:user_id demands. The two paths the
// Members page documented (domain auto-enrollment, an approved invite request)
// both target the single default organization, so neither reaches any other
// org. An organization could be created but never grown.
//
// The invitation record lives in auth; joining is performed here. That split
// is forced by where the writes are: a membership means core's roster row AND
// auth's membership + RBAC rows, and the one proven path that writes all three
// is organization.Service's member upsert with its outbox mirror.
type OrgInviteHandler struct {
	invites     contract.OrgInviteDirectory
	workflow    *organizationinvite.Service
	userService *user.Service
}

func NewOrgInviteHandler(
	invites contract.OrgInviteDirectory,
	organizationService *organization.Service,
	userService *user.Service,
	teamService *team.Service,
) *OrgInviteHandler {
	return &OrgInviteHandler{
		invites:     invites,
		workflow:    organizationinvite.NewService(invites, organizationService, teamService),
		userService: userService,
	}
}

type orgInviteDTO struct {
	AcceptanceCompletedAt string  `json:"acceptance_completed_at,omitempty"`
	ID                    string  `json:"id"`
	Email                 string  `json:"email"`
	Status                string  `json:"status"`
	Role                  string  `json:"role"`
	ExpiresAt             string  `json:"expires_at,omitempty"`
	UsedAt                string  `json:"used_at,omitempty"`
	CreatedAt             string  `json:"created_at"`
	TeamIDs               []int64 `json:"team_ids"`
	DeliveryStatus        string  `json:"delivery_status"`
	DeliveryAttempts      int     `json:"delivery_attempts"`
	DeliveryError         string  `json:"delivery_error,omitempty"`
	DeliveredAt           string  `json:"delivered_at,omitempty"`
	// The create response includes a manual-share fallback; listings omit the credential.
	InviteToken string `json:"invite_token,omitempty"`
	// AcceptURL is the ready-made link, saved from every caller having to
	// reassemble it and get the path wrong.
	AcceptURL string `json:"accept_url,omitempty"`
}

func toOrgInviteDTO(in contract.OrgInvite) orgInviteDTO {
	out := orgInviteDTO{
		AcceptanceCompletedAt: in.AcceptanceCompletedAt,
		ID:                    in.ID,
		Email:                 in.Email,
		Status:                in.Status,
		Role:                  in.Role,
		ExpiresAt:             in.ExpiresAt,
		UsedAt:                in.UsedAt,
		CreatedAt:             in.CreatedAt,
		TeamIDs:               in.TeamIDs, DeliveryStatus: in.DeliveryStatus, DeliveryAttempts: in.DeliveryAttempts,
		DeliveryError: in.DeliveryError, DeliveredAt: in.DeliveredAt,
	}
	if in.InviteToken != "" {
		out.InviteToken = in.InviteToken
		out.AcceptURL = "/invites/" + in.InviteToken
	}
	return out
}

// ListOrgInvites returns the active organization's invitations.
// GET /v1/admin/active-org/invites
func (h *OrgInviteHandler) ListOrgInvites(c *gin.Context) {
	orgID, ok := h.requireActiveOrg(c)
	if !ok {
		return
	}
	rows, err := h.invites.List(c.Request.Context(), int64(orgID)) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	if err != nil {
		h.writeInviteError(c, err, "failed to list invitations")
		return
	}
	out := make([]orgInviteDTO, 0, len(rows))
	for _, row := range rows {
		out = append(out, toOrgInviteDTO(row))
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// CreateOrgInvite invites an address into the active organization.
// POST /v1/admin/active-org/invites
func (h *OrgInviteHandler) CreateOrgInvite(c *gin.Context) {
	orgID, ok := h.requireActiveOrg(c)
	if !ok {
		return
	}
	var req struct {
		Email   string  `json:"email" binding:"required"`
		Role    string  `json:"role"`
		TeamIDs []int64 `json:"team_ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "email is required",
			"3f5a1c78-9d24-4e60-b8a1-7c0e2d4b6a91")
		return
	}
	row, err := h.workflow.Create(c.Request.Context(), orgID, req.Email, req.Role, callerUserID(c), req.TeamIDs)
	if err != nil {
		h.writeInviteError(c, err, "failed to create invitation")
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": toOrgInviteDTO(row)})
}

// RevokeOrgInvite withdraws an outstanding invitation.
// DELETE /v1/admin/active-org/invites/:invite_id
func (h *OrgInviteHandler) RevokeOrgInvite(c *gin.Context) {
	orgID, ok := h.requireActiveOrg(c)
	if !ok {
		return
	}
	id := strings.TrimSpace(c.Param("invite_id"))
	if id == "" {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invite id is required",
			"5b7c3e9a-1f46-4082-bac3-9e2a4f6d8c13")
		return
	}
	if err := h.invites.Revoke(c.Request.Context(), int64(orgID), id); err != nil { //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
		h.writeInviteError(c, err, "failed to revoke invitation")
		return
	}
	c.Status(http.StatusNoContent)
}

// PreviewInvite renders what an invitation offers without consuming it, so the
// acceptance page can name the organization before the recipient commits.
// GET /v1/invites/:token
func (h *OrgInviteHandler) PreviewInvite(c *gin.Context) {
	token := strings.TrimSpace(c.Param("token"))
	if token == "" {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "token is required",
			"6c8d4f0b-2a57-4193-cbd4-0f3b5a7e9d24")
		return
	}
	row, err := h.workflow.Preview(c.Request.Context(), token, h.callerEmail(c, uint(callerUserID(c))), callerUserID(c)) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	if err != nil {
		h.writeInviteError(c, err, "invitation is not valid")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": row})
}

// AcceptInvite grants or resumes the authenticated recipient's invitation.
func (h *OrgInviteHandler) AcceptInvite(c *gin.Context) {
	token := strings.TrimSpace(c.Param("token"))
	if token == "" {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "token is required",
			"7d9e5a1c-3b68-42a4-dce5-1a4c6b8f0e35")
		return
	}
	userID := callerUserID(c)
	if userID == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeUnauthorized, "authentication is required",
			"8e0f6b2d-4c79-43b5-edf6-2b5d7c9a1f46")
		return
	}
	email := h.callerEmail(c, uint(userID)) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	if email == "" {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"your account has no email address, so an invitation cannot be matched to it",
			"9f1a7c3e-5d80-44c6-fea7-3c6e8d0b2a57")
		return
	}

	result, err := h.workflow.Accept(c.Request.Context(), token, email, userID)
	if err != nil {
		h.writeInviteError(c, err, "joining could not finish; retry this invitation to resume safely")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

// requireActiveOrg resolves the org the caller administers. The gateway has
// already bound org.admin to it, so a zero here means an unscoped call rather
// than a permission problem.
func (h *OrgInviteHandler) requireActiveOrg(c *gin.Context) (uint, bool) {
	if h == nil || h.invites == nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeInternal, "invitations are not configured",
			"0a2b8d4f-6e91-45d7-0fb8-4d7f9e1c3b68")
		return 0, false
	}
	orgID := activeOrgID(c)
	if orgID == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"no active organization; switch to an organization first",
			"1b3c9e5a-7f02-46e8-1ac9-5e80af2d4c79")
		return 0, false
	}
	return orgID, true
}

// callerEmail prefers the address on the forwarded principal and falls back to
// the stored account, so an invitation matches whichever the IdP surfaced.
func (h *OrgInviteHandler) callerEmail(c *gin.Context, userID uint) string {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok {
		if email := strings.TrimSpace(ar.Principal.Email); email != "" {
			return email
		}
	}
	if h.userService != nil {
		if u, err := h.userService.GetByID(c.Request.Context(), userID); err == nil && u != nil && u.Email != nil {
			return strings.TrimSpace(*u.Email)
		}
	}
	return ""
}

// writeInviteError translates auth's stable error codes into core's response
// shape, so the frontend never has to match on a message string.
func (h *OrgInviteHandler) writeInviteError(c *gin.Context, err error, fallback string) {
	var coded contract.OrgInviteCoded
	if errors.As(err, &coded) {
		switch coded.OrgInviteCode() {
		// Phrase these for the person filling in the form. coded.Error()
		// carries the transport wrapper ("auth returned 400 (invalid_role):
		// ..."), which is a log line, not something to show an admin.
		case "invalid_email":
			responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
				"enter a valid email address",
				"2c4d0f6b-8a13-47f9-2bd0-6f91b03e5d80")
			return
		case "invalid_teams":
			responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "select valid teams in this organization", "6ff4c94d-2847-4f1e-9530-28f172464c67")
			return
		case "invalid_role":
			responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
				"role must be admin, billing_admin or member",
				"7a9b5c1d-3e60-4f82-8ac4-1d5e7f903b26")
			return
		case "invalid_organization":
			responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
				"no active organization; switch to an organization first",
				"8b0c6d2e-4f71-4093-9bd5-2e6f80a14c37")
			return
		case "already_invited":
			responses.HandleNewError(c, platformerrors.ErrorTypeConflict,
				"an invitation for this address is already outstanding",
				"3d5e1a7c-9b24-480a-3ce1-70a2c14f6e91")
			return
		case "already_used":
			responses.HandleNewError(c, platformerrors.ErrorTypeConflict,
				"this invitation has already been accepted",
				"4e6f2b8d-0c35-491b-4df2-81b3d2507f02")
			return
		case "expired":
			responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
				"this invitation has expired; ask an admin to send a new one",
				"5f703c9e-1d46-4a2c-5e03-92c4e3618a13")
			return
		case "wrong_recipient":
			responses.HandleNewError(c, platformerrors.ErrorTypeForbidden,
				"this invitation was issued to a different address",
				"60814daf-2e57-4b3d-6f14-a3d5f4729b24")
			return
		case "not_found":
			responses.HandleNewError(c, platformerrors.ErrorTypeNotFound, "invitation not found",
				"71925eb0-3f68-4c4e-7025-b4e605830c35")
			return
		}
	}
	responses.HandleError(c, err, fallback)
}

// callerUserID reads the authenticated user id off the forwarded principal.
func callerUserID(c *gin.Context) int64 {
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok || ar.Principal.ID <= 0 {
		return 0
	}
	return ar.Principal.ID
}

// UpdateOrgInviteTeams changes only an outstanding invitation's org-validated teams.
func (h *OrgInviteHandler) UpdateOrgInviteTeams(c *gin.Context) {
	orgID, ok := h.requireActiveOrg(c)
	if !ok {
		return
	}
	id := strings.TrimSpace(c.Param("invite_id"))
	var req struct {
		TeamIDs *[]int64 `json:"team_ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.TeamIDs == nil || id == "" {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invitation and team selection are required", "c43c4b42-8a44-4607-9fd4-3ff4c2d41c09")
		return
	}
	row, err := h.workflow.UpdateTeams(c.Request.Context(), orgID, id, *req.TeamIDs)
	if err != nil {
		h.writeInviteError(c, err, "could not update invitation teams")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": toOrgInviteDTO(row)})
}

// DeliverOrgInvite retries delivery of the same persisted, unexpired invitation.
func (h *OrgInviteHandler) DeliverOrgInvite(c *gin.Context) {
	orgID, ok := h.requireActiveOrg(c)
	if !ok {
		return
	}
	id := strings.TrimSpace(c.Param("invite_id"))
	if id == "" {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invitation is required", "7b6a2a04-e0dd-498d-bc68-848cf9059872")
		return
	}
	row, err := h.invites.Deliver(c.Request.Context(), int64(orgID), id) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	if err != nil {
		h.writeInviteError(c, err, "could not deliver invitation")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": toOrgInviteDTO(row)})
}
