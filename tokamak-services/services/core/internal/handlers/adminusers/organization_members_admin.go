package adminusers

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/responses"
)

// People settings: disable / re-enable, the include=teams roster shape,
// and the refusal mapping shared by every member mutation.

// actingUserID is the authenticated principal's user id (0 when absent). A
// platform operator impersonating the owner carries the owner's id here, which
// is what lets impersonation keep working through authorizeMemberMutation.
func actingUserID(c *gin.Context) uint {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.ID > 0 {
		return uint(ar.Principal.ID)
	}
	return 0
}

// respondMemberMutationError writes a MemberMutationDenied as 403 with its
// typed code ("owner_required", "self_member_mutation") and everything else
// through the ordinary domain-error mapping.
func respondMemberMutationError(c *gin.Context, err error, message string) {
	if refused, ok := organization.IsMemberSyncRefused(err); ok {
		// Auth refused the change (e.g. last_team_owner: disabling would leave
		// a team without a healthy owner). Core undid a refused disable, so
		// the roster is as it was.
		c.AbortWithStatusJSON(http.StatusConflict, responses.ErrorResponse{
			Code:    refused.Code,
			Error:   message,
			Message: memberSyncRefusalMessage(refused.Code),
		})
		return
	}
	if denied, ok := organization.IsMemberMutationDenied(err); ok {
		c.AbortWithStatusJSON(http.StatusForbidden, responses.ErrorResponse{
			Code:    denied.Code,
			Error:   message,
			Message: denied.Message,
		})
		return
	}
	responses.HandleError(c, err, message)
}

func memberSyncRefusalMessage(code string) string {
	switch code {
	case "last_team_owner":
		return "this member is the last owner of a team; transfer the team first"
	case "owner_floor":
		return "this change would leave the organization without an owner"
	default:
		return "the authorization service refused this change"
	}
}

// respondMemberChange answers a People action: 200 with the row when auth
// applied the change, 202 {"state":"pending", "member": row} when it did not
// acknowledge within the bound (the change is committed and will still be
// delivered; the roster shows the row as pending until it is).
func respondMemberChange(c *gin.Context, change *organization.MemberChange) {
	if change == nil || change.Member == nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeNotFound, "organization member not found", "4b8e1c27-9d63-4f05-a2e7-6c1f0d3b8a94")
		return
	}
	dto := toOrganizationMemberDTO(*change.Member)
	if change.Pending {
		dto.SyncState = organization.FactPending
		c.JSON(http.StatusAccepted, gin.H{"state": organization.FactPending, "member": dto})
		return
	}
	c.JSON(http.StatusOK, dto)
}

// attachSyncStates marks rows whose latest membership change auth has not
// applied. A failing read leaves the rows unmarked (logged): the roster
// still renders.
func (h *AdminOrganizationHandler) attachSyncStates(ctx context.Context, orgID uint, data []organizationMemberDTO) {
	ids := make([]uint, len(data))
	for i := range data {
		ids[i] = data[i].UserID
	}
	states, err := h.organizationService.MemberSyncStatesForOrg(ctx, orgID, ids)
	if err != nil {
		log.Warn().Err(err).Msg("member directory: could not read membership sync states")
		return
	}
	for i := range data {
		data[i].SyncState = states[data[i].UserID]
	}
}

// callerAdministersRoster reports whether the caller is the org's owner or an
// enabled admin on this roster. It only decides whether disabled rows are
// listed; it authorizes nothing (writes go through authorizeMemberMutation).
func (h *AdminOrganizationHandler) callerAdministersRoster(ctx context.Context, c *gin.Context, members []organization.Member) bool {
	caller := actingUserID(c)
	if caller == 0 {
		return false
	}
	if org, err := h.organizationService.GetOrganizationByID(ctx, activeOrgID(c)); err == nil && org != nil && org.OwnerID != nil && *org.OwnerID == caller {
		return true
	}
	for i := range members {
		if members[i].UserID == caller {
			return members[i].DisabledAt == nil && members[i].Role.AtLeastAdmin()
		}
	}
	return false
}

// withoutDisabled drops members disabled in this organization.
func withoutDisabled(members []organization.Member) []organization.Member {
	kept := make([]organization.Member, 0, len(members))
	for i := range members {
		if members[i].DisabledAt == nil {
			kept = append(kept, members[i])
		}
	}
	return kept
}

// includesTeams parses ?include=teams (comma-separated include list).
func includesTeams(raw string) bool {
	for _, part := range strings.Split(raw, ",") {
		if strings.EqualFold(strings.TrimSpace(part), "teams") {
			return true
		}
	}
	return false
}

// attachMemberTeams sets every row's teams, [] for a member with none.
func attachMemberTeams(data []organizationMemberDTO, teams map[uint][]organization.MemberTeam) {
	for i := range data {
		places := teams[data[i].UserID]
		out := make([]memberTeamDTO, 0, len(places))
		for _, t := range places {
			out = append(out, memberTeamDTO{ID: t.ID, PublicID: t.PublicID, Name: t.Name, Path: t.Path})
		}
		data[i].Teams = &out
	}
}

func (h *AdminOrganizationHandler) auditMemberAction(c *gin.Context, action string, target uint, payload any, err error) {
	if h.audit == nil {
		return
	}
	ar, _ := contract.AuthorizedRequestFromContext(c)
	status := http.StatusOK
	var perr *platformerrors.PlatformError
	switch {
	case err == nil:
	case errors.As(err, &perr):
		status = platformerrors.ErrorTypeToHTTPStatus(perr.GetErrorType())
	default:
		status = http.StatusInternalServerError
		if _, denied := organization.IsMemberMutationDenied(err); denied {
			status = http.StatusForbidden
		}
	}
	h.audit.Log(c.Request.Context(), audit.AdminAuditEntry{
		AdminUserID: strconv.FormatInt(ar.Principal.ID, 10),
		AdminEmail:  ar.Principal.Email,
		Action:      action,
		Resource:    "organization_member",
		ResourceID:  strconv.FormatUint(uint64(activeOrgID(c)), 10) + ":" + strconv.FormatUint(uint64(target), 10),
		Payload:     payload,
		StatusCode:  status,
		IPAddress:   c.ClientIP(),
		UserAgent:   c.Request.UserAgent(),
		Error:       err,
	})
}

// DisableActiveOrgMember switches a member off in the active organization.
//
//	@Summary		Disable a member in the active organization
//	@Description	Reversible: the role and team places are kept. The member's API keys bound to this organization are disabled (reason org_membership_disabled) and auth treats the membership as absent. Owner target refused; an admin target needs the owner (403 owner_required); acting on yourself is refused (403 self_member_mutation).
//	@Tags			Admin Organization
//	@Produce		json
//	@Param			user_id	path		int	true	"User id"
//	@Success		200		{object}	organizationMemberDTO
//	@Failure		400		{object}	responses.ErrorResponse
//	@Failure		403		{object}	responses.ErrorResponse
//	@Success		202		{object}	map[string]interface{}	"committed, not yet applied by auth: {state: pending, member}"
//	@Failure		404		{object}	responses.ErrorResponse
//	@Failure		409		{object}	responses.ErrorResponse	"auth refused it (code last_team_owner / owner_floor)"
//	@Router			/v1/admin/active-org/members/{user_id}/disable [post]
func (h *AdminOrganizationHandler) DisableActiveOrgMember(c *gin.Context) {
	h.setActiveOrgMemberDisabled(c, true)
}

// EnableActiveOrgMember re-enables a disabled member.
//
//	@Summary		Re-enable a member in the active organization
//	@Description	Restores the membership; only the API keys the disable turned off are re-enabled. Same authority rule as disable.
//	@Tags			Admin Organization
//	@Produce		json
//	@Param			user_id	path		int	true	"User id"
//	@Success		200		{object}	organizationMemberDTO
//	@Failure		400		{object}	responses.ErrorResponse
//	@Failure		403		{object}	responses.ErrorResponse
//	@Success		202		{object}	map[string]interface{}	"committed, not yet applied by auth: {state: pending, member}"
//	@Failure		404		{object}	responses.ErrorResponse
//	@Failure		409		{object}	responses.ErrorResponse	"auth refused it (code last_team_owner / owner_floor)"
//	@Router			/v1/admin/active-org/members/{user_id}/enable [post]
func (h *AdminOrganizationHandler) EnableActiveOrgMember(c *gin.Context) {
	h.setActiveOrgMemberDisabled(c, false)
}

func (h *AdminOrganizationHandler) setActiveOrgMemberDisabled(c *gin.Context, disabled bool) {
	if activeOrgID(c) == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "no active organization", "9c2e5b70-4a18-4d63-8f01-3b7e6d2a9c45")
		return
	}
	userID64, err := strconv.ParseUint(c.Param("user_id"), 10, 64)
	if err != nil || userID64 == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid user_id", "1d7f3a96-5c20-4e84-b7a2-8e0c4f6b1d39")
		return
	}
	ctx := c.Request.Context()
	var change *organization.MemberChange
	action := "org_member_enable"
	if disabled {
		action = "org_member_disable"
		change, err = h.organizationService.DisableMemberAs(ctx, activeOrgID(c), actingUserID(c), uint(userID64))
	} else {
		change, err = h.organizationService.EnableMemberAs(ctx, activeOrgID(c), actingUserID(c), uint(userID64))
	}
	h.auditMemberAction(c, action, uint(userID64), nil, err)
	if err != nil {
		respondMemberMutationError(c, err, "failed to change organization member state")
		return
	}
	respondMemberChange(c, change)
}
