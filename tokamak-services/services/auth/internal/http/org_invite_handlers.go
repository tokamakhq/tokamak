package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/invite"
)

// Organization invitations, exposed to trusted services only.
//
// Every route here is service-token gated and never reachable with a user
// credential. The user-facing surface lives in Core, under
// /v1/admin/active-org/invites (org.admin at org scope, so the Platform ->
// Organization wall applies unchanged) and /v1/invites/:token/accept.
//
// The split is not arbitrary: acceptance has to write Core's roster AND Auth's
// membership + RBAC rows, and the only proven path that does all three is
// Core's upsertMemberForOrg with its outbox mirror. Auth owns the invitation
// record; Core owns the act of joining. Auth therefore exposes the record over
// this internal API rather than trying to grant membership itself.

// orgInviteView is the wire shape for an invitation. The token is included
// only where the caller is entitled to it — see handleInternalCreateOrgInvite.
type orgInviteView struct {
	ID                    string  `json:"id"`
	Email                 string  `json:"email"`
	Status                string  `json:"status"`
	Role                  string  `json:"role"`
	OrganizationID        int64   `json:"organization_id"`
	InviteToken           string  `json:"invite_token,omitempty"`
	InvitedBy             *int64  `json:"invited_by_user_id,omitempty"`
	ExpiresAt             string  `json:"expires_at,omitempty"`
	UsedAt                string  `json:"used_at,omitempty"`
	CreatedAt             string  `json:"created_at"`
	TeamIDs               []int64 `json:"team_ids"`
	DeliveryStatus        string  `json:"delivery_status"`
	DeliveryAttempts      int     `json:"delivery_attempts"`
	DeliveryError         string  `json:"delivery_error,omitempty"`
	DeliveredAt           string  `json:"delivered_at,omitempty"`
	AcceptedBy            *int64  `json:"accepted_by_user_id,omitempty"`
	AcceptanceCompletedAt string  `json:"acceptance_completed_at,omitempty"`
}

func toOrgInviteView(row invite.Invite, includeToken bool) orgInviteView {
	out := orgInviteView{
		ID:               row.ID,
		Email:            row.Email,
		Status:           string(row.Status),
		Role:             string(row.RoleName),
		InvitedBy:        row.InvitedByUserID,
		CreatedAt:        row.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
		TeamIDs:          append([]int64{}, row.TeamIDs...),
		DeliveryStatus:   row.DeliveryStatus,
		DeliveryAttempts: row.DeliveryAttempts,
		DeliveryError:    row.DeliveryError,
		AcceptedBy:       row.AcceptedByUserID,
	}
	if row.DeliveredAt != nil {
		out.DeliveredAt = row.DeliveredAt.UTC().Format("2006-01-02T15:04:05Z07:00")
	}
	if row.AcceptanceCompletedAt != nil {
		out.AcceptanceCompletedAt = row.AcceptanceCompletedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
	}
	if row.OrganizationID != nil {
		out.OrganizationID = *row.OrganizationID
	}
	if includeToken {
		out.InviteToken = row.InviteToken
	}
	if row.ExpiresAt != nil {
		out.ExpiresAt = row.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z07:00")
	}
	if row.UsedAt != nil {
		out.UsedAt = row.UsedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
	}
	return out
}

// handleOrgInviteRoutes dispatches the internal organization-invite surface.
// Returns false when the path is not ours so the caller keeps matching.
func handleOrgInviteRoutes(c *gin.Context, svc *application.InviteService, serviceTokens *application.ServiceTokenService) bool {
	if svc == nil {
		return false
	}
	path := c.Request.URL.Path
	method := c.Request.Method

	trimmed, ok := internalOrgInvitePath(path)
	if !ok {
		return false
	}

	switch {
	case trimmed == "" && method == http.MethodPost:
		handleInternalCreateOrgInvite(c, svc, serviceTokens)
		return true
	case trimmed == "" && method == http.MethodGet:
		handleInternalListOrgInvites(c, svc, serviceTokens)
		return true
	case trimmed == "lookup" && method == http.MethodGet:
		handleInternalLookupOrgInvite(c, svc, serviceTokens)
		return true
	case trimmed == "accept" && method == http.MethodPost:
		handleInternalAcceptOrgInvite(c, svc, serviceTokens)
		return true
	case trimmed == "complete" && method == http.MethodPost:
		handleInternalCompleteOrgInvite(c, svc, serviceTokens)
		return true
	case strings.HasPrefix(trimmed, "teams/") && method == http.MethodPatch:
		handleInternalUpdateOrgInviteTeams(c, svc, serviceTokens, strings.TrimPrefix(trimmed, "teams/"))
		return true
	case strings.HasPrefix(trimmed, "deliver/") && method == http.MethodPost:
		handleInternalDeliverOrgInvite(c, svc, serviceTokens, strings.TrimPrefix(trimmed, "deliver/"))
		return true
	case strings.HasPrefix(trimmed, "revoke/") && method == http.MethodDelete:
		handleInternalRevokeOrgInvite(c, svc, serviceTokens, strings.TrimPrefix(trimmed, "revoke/"))
		return true
	}
	return false
}

// internalOrgInvitePath matches both mount points the auth service answers on
// and returns the remainder after /org-invites.
func internalOrgInvitePath(path string) (string, bool) {
	for _, prefix := range []string{"/api/auth/internal/org-invites", "/auth/internal/org-invites"} {
		if path == prefix {
			return "", true
		}
		if strings.HasPrefix(path, prefix+"/") {
			return strings.TrimPrefix(path, prefix+"/"), true
		}
	}
	return "", false
}

// handleInternalCreateOrgInvite issues an invitation. The response carries the
// token: the caller is Core acting for an authenticated org admin, and there
// is no mail sender in this deployment, so the admin shares the link
// out-of-band. Listings deliberately omit it (see handleInternalListOrgInvites).
func handleInternalCreateOrgInvite(c *gin.Context, svc *application.InviteService, serviceTokens *application.ServiceTokenService) {
	if _, ok := requireServiceToken(c, serviceTokens, internalInviteAudience); !ok {
		return
	}
	var req struct {
		Email            string  `json:"email"`
		OrganizationID   int64   `json:"organization_id"`
		Role             string  `json:"role"`
		InvitedBy        int64   `json:"invited_by_user_id"`
		OrganizationName string  `json:"organization_name"`
		TeamIDs          []int64 `json:"team_ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	row, err := svc.CreateOrgInvite(c.Request.Context(), invite.CreateOrgInviteInput{
		Email:            req.Email,
		OrganizationID:   req.OrganizationID,
		Role:             invite.Role(strings.ToLower(strings.TrimSpace(req.Role))),
		InvitedBy:        req.InvitedBy,
		OrganizationName: req.OrganizationName,
		TeamIDs:          req.TeamIDs,
	})
	if err != nil {
		status, payload := orgInviteErrorResponse(err, "failed to create invitation")
		c.JSON(status, payload)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": toOrgInviteView(row, true)})
}

// handleInternalListOrgInvites lists one organization's invitations WITHOUT
// their tokens. A roster page is read by more people than may redeem an
// invitation, and a token in a list response is a credential sitting in every
// admin's browser cache.
func handleInternalListOrgInvites(c *gin.Context, svc *application.InviteService, serviceTokens *application.ServiceTokenService) {
	if _, ok := requireServiceToken(c, serviceTokens, internalInviteAudience); !ok {
		return
	}
	orgID, ok := orgIDQuery(c)
	if !ok {
		return
	}
	rows, err := svc.ListOrgInvites(c.Request.Context(), orgID)
	if err != nil {
		status, payload := orgInviteErrorResponse(err, "failed to list invitations")
		c.JSON(status, payload)
		return
	}
	out := make([]orgInviteView, 0, len(rows))
	for _, row := range rows {
		out = append(out, toOrgInviteView(row, false))
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// handleInternalRevokeOrgInvite withdraws an invitation. organization_id is
// required and enforced in the UPDATE, so an id belonging to another
// organization cannot be revoked by guessing it.
func handleInternalRevokeOrgInvite(c *gin.Context, svc *application.InviteService, serviceTokens *application.ServiceTokenService, id string) {
	if _, ok := requireServiceToken(c, serviceTokens, internalInviteAudience); !ok {
		return
	}
	orgID, ok := orgIDQuery(c)
	if !ok {
		return
	}
	if err := svc.RevokeOrgInvite(c.Request.Context(), orgID, id); err != nil {
		status, payload := orgInviteErrorResponse(err, "failed to revoke invitation")
		c.JSON(status, payload)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// handleInternalLookupOrgInvite previews an invitation without consuming it,
// so an acceptance page can show who is inviting whom before the recipient
// commits. No token is echoed back — the caller already holds it.
func handleInternalLookupOrgInvite(c *gin.Context, svc *application.InviteService, serviceTokens *application.ServiceTokenService) {
	if _, ok := requireServiceToken(c, serviceTokens, internalInviteAudience); !ok {
		return
	}
	token := strings.TrimSpace(c.Query("token"))
	if token == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "token is required"})
		return
	}
	row, err := svc.InspectOrgInviteToken(c.Request.Context(), token)
	if err != nil {
		status, payload := orgInviteErrorResponse(err, "invitation is not valid")
		c.JSON(status, payload)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": toOrgInviteView(row, false)})
}

// handleInternalAcceptOrgInvite consumes an invitation on behalf of the
// authenticated acceptor Core resolved. Auth verifies the recipient matches
// and burns the token; Core then writes the membership.
func handleInternalAcceptOrgInvite(c *gin.Context, svc *application.InviteService, serviceTokens *application.ServiceTokenService) {
	if _, ok := requireServiceToken(c, serviceTokens, internalInviteAudience); !ok {
		return
	}
	var req struct {
		Token  string `json:"token"`
		Email  string `json:"email"`
		UserID int64  `json:"user_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	row, err := svc.AcceptOrgInvite(c.Request.Context(), req.Token, req.Email, req.UserID)
	if err != nil {
		status, payload := orgInviteErrorResponse(err, "failed to accept invitation")
		c.JSON(status, payload)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": toOrgInviteView(row, false)})
}

func orgIDQuery(c *gin.Context) (int64, bool) {
	raw := strings.TrimSpace(c.Query("organization_id"))
	if raw == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "organization_id is required"})
		return 0, false
	}
	orgID, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || orgID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "organization_id must be a positive integer"})
		return 0, false
	}
	return orgID, true
}

// orgInviteErrorResponse maps the domain's sentinels to status codes. Each
// carries a stable `code` so Core can translate without string-matching.
func orgInviteErrorResponse(err error, fallback string) (int, gin.H) {
	switch {
	case errors.Is(err, invite.ErrInvalidEmail):
		return http.StatusBadRequest, gin.H{"code": "invalid_email", "error": "a valid email address is required"}
	case errors.Is(err, invite.ErrInvalidRole):
		return http.StatusBadRequest, gin.H{"code": "invalid_role", "error": invite.ErrInvalidRole.Error()}
	case errors.Is(err, invite.ErrInvalidTeams):
		return http.StatusBadRequest, gin.H{"code": "invalid_teams", "error": invite.ErrInvalidTeams.Error()}
	case errors.Is(err, invite.ErrInvalidOrg):
		return http.StatusBadRequest, gin.H{"code": "invalid_organization", "error": "organization_id is required"}
	case errors.Is(err, invite.ErrAlreadyExists):
		return http.StatusConflict, gin.H{"code": "already_invited", "error": "an invitation for this address is already outstanding"}
	case errors.Is(err, invite.ErrAlreadyUsed):
		return http.StatusConflict, gin.H{"code": "already_used", "error": "this invitation has already been accepted"}
	case errors.Is(err, invite.ErrExpired):
		return http.StatusGone, gin.H{"code": "expired", "error": "this invitation has expired"}
	case errors.Is(err, invite.ErrWrongRecipient):
		return http.StatusForbidden, gin.H{"code": "wrong_recipient", "error": "this invitation was issued to a different address"}
	case errors.Is(err, invite.ErrNotFound), errors.Is(err, invite.ErrNotOrgInvite), errors.Is(err, invite.ErrInvalidToken):
		return http.StatusNotFound, gin.H{"code": "not_found", "error": "invitation not found"}
	default:
		return http.StatusInternalServerError, gin.H{"code": "internal", "error": fallback}
	}
}
