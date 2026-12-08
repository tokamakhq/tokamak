package adminusers

import (
	"context"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/contract/serviceruntime"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/domain/capture"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/user"
	"tokamak/core/internal/responses"
)

// activeOrgID returns the caller's active organization id as forwarded by the
// gateway (contract.Principal.OrgID). Returns 0 when none is pinned, in which
// case the organization service falls back to the default org.
func activeOrgID(c *gin.Context) uint {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.OrgID > 0 {
		return uint(ar.Principal.OrgID)
	}
	return 0
}

// SuspendedAccounts is the consumer-side port for auth's suspension flag.
// Auth is the single source of truth for it (tokamak_auth.users.disabled_at);
// core's users table has no such column, so a suspended member is
// indistinguishable from an active one without asking. The production
// implementation is internal/infra/auth.RBACAdminClient, bound by Wire.
//
// It asks for the whole suspended set rather than the roster's intersection
// with it: the set is small (a suspension is a deliberate operator action) and
// the request stays one fixed-size call, where an id list in the query string
// grows with the roster until a proxy's URL limit refuses it.
type SuspendedAccounts interface {
	AllDisabledUserIDs(ctx context.Context) (map[uint]bool, error)
}

type AdminOrganizationHandler struct {
	workspaceOrganization string
	organizationService   *organization.Service
	userService           *user.Service
	suspended             SuspendedAccounts
	audit                 *audit.AdminAuditLogger
	capture               *capture.Service
}

// NewAdminOrganizationHandler wires the handler. auditLogger and captureSvc may
// be nil; with them a feature toggle is audit-logged and data capture drops its
// cached decision for the organization at once.
func NewAdminOrganizationHandler(organizationService *organization.Service, userService *user.Service, suspended SuspendedAccounts, auditLogger *audit.AdminAuditLogger, captureSvc *capture.Service) *AdminOrganizationHandler {
	return &AdminOrganizationHandler{organizationService: organizationService, userService: userService, suspended: suspended,
		audit: auditLogger, capture: captureSvc, workspaceOrganization: serviceruntime.Env("WORKSPACE_ORGANIZATION", "")}
}

type organizationMemberDTO struct {
	ID             string `json:"id"`
	InternalID     uint   `json:"internal_id"`
	OrganizationID uint   `json:"organization_id"`
	UserID         uint   `json:"user_id"`
	Role           string `json:"role"`
	// IsOwner marks the org's single owner. The roster row still carries role
	// "admin" (organization_members.role is what the CHECK allows and what the
	// service writes) — ownership lives on organizations.owner_id and in the
	// RBAC owner grant, so it has to be reported separately or the UI cannot
	// tell an owner from any other admin.
	IsOwner bool `json:"is_owner,omitempty"`
	// Suspended marks rows from the suspended-members listing; the roster
	// itself leaves suspended accounts out.
	Suspended bool `json:"suspended,omitempty"`
	// DisabledAt is set while the member is disabled in this organization;
	// null otherwise.
	DisabledAt *string `json:"disabled_at"`
	// Teams is present only with ?include=teams: the member's non-archived
	// team places in this org, [] when none.
	Teams *[]memberTeamDTO `json:"teams,omitempty"`
	// LastLoginAt is the member's last sign-in (users.last_login_at), listed
	// only for the owner and admins (People settings' "Never signed in" and
	// "Idle 14d+" filters); omitted for everyone else.
	LastLoginAt *string `json:"last_login_at,omitempty"`
	// IsSelf marks the caller's own row on the active-org roster, so a client
	// never has to compare its own identity token's subject (a Keycloak UUID
	// on real logins) with the numeric user_id.
	IsSelf bool `json:"is_self,omitempty"`
	// SyncState is "pending" while the member's latest membership change has
	// not reached auth yet, "rejected" when auth refused it; omitted when
	// applied. Listed for the owner and admins only.
	SyncState string `json:"sync_state,omitempty"`
	Email     string `json:"email,omitempty"`
	Name      string `json:"name,omitempty"`
	JoinedAt  string `json:"joined_at"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// memberTeamDTO is one team place on the roster (include=teams).
type memberTeamDTO struct {
	ID       uint   `json:"id"`
	PublicID string `json:"public_id"`
	Name     string `json:"name"`
	Path     string `json:"path"`
}

func toOrganizationMemberDTO(m organization.Member) organizationMemberDTO {
	var disabledAt *string
	if m.DisabledAt != nil {
		v := m.DisabledAt.UTC().Format("2006-01-02T15:04:05Z")
		disabledAt = &v
	}
	return organizationMemberDTO{
		DisabledAt:     disabledAt,
		ID:             m.PublicID,
		InternalID:     m.ID,
		OrganizationID: m.OrganizationID,
		UserID:         m.UserID,
		Role:           string(m.Role),
		JoinedAt:       m.JoinedAt.Format("2006-01-02T15:04:05Z"),
		CreatedAt:      m.CreatedAt.Format("2006-01-02T15:04:05Z"),
		UpdatedAt:      m.UpdatedAt.Format("2006-01-02T15:04:05Z"),
	}
}

// ---------------------------------------------------------------------------
// Active-organization variants (Organization Admin surface).
//
// These operate on the caller's ACTIVE organization (contract.Principal.OrgID
// via activeOrgID) rather than the singleton/default org, and are mounted on
// the org-scoped admin group gated by org.admin at org scope. An org admin can
// therefore maintain & control the members of THEIR org only — the gateway
// binds org.admin to the active org and rejects cross-org admins.
// ---------------------------------------------------------------------------

// enrichMemberDTOs fills email/display-name from the user service so the org
// Members page can show people by name without requiring platform user-read.
//
// Profiles are fetched in ONE batched read (user.ListParams.IDs), not one
// lookup per row: a 300-member roster used to cost 300 round trips per page
// load. A failed batch is not fatal either — the roster still renders, only
// without names, exactly as it did when a single lookup failed.
func (h *AdminOrganizationHandler) enrichMemberDTOs(ctx context.Context, members []organization.Member) []organizationMemberDTO {
	// Resolve the org's owner once so each row can be marked. A failure here
	// is not fatal: the roster still renders, just without the owner marker.
	var ownerID uint
	if len(members) > 0 {
		if org, err := h.organizationService.GetOrganizationByID(ctx, members[0].OrganizationID); err == nil && org != nil && org.OwnerID != nil {
			ownerID = *org.OwnerID
		}
	}
	profiles := h.memberProfiles(ctx, members)
	data := make([]organizationMemberDTO, len(members))
	for i := range members {
		dto := toOrganizationMemberDTO(members[i])
		dto.IsOwner = ownerID != 0 && members[i].UserID == ownerID
		if u := profiles[members[i].UserID]; u != nil {
			if u.Email != nil {
				dto.Email = *u.Email
			}
			if u.LastLoginAt != nil {
				v := u.LastLoginAt.UTC().Format("2006-01-02T15:04:05Z")
				dto.LastLoginAt = &v
			}
			switch {
			case u.Name != nil && *u.Name != "":
				dto.Name = *u.Name
			case u.Username != nil:
				dto.Name = *u.Username
			}
		}
		data[i] = dto
	}
	return data
}

// memberProfiles loads the profile of every distinct user on the roster in one
// query, keyed by user id. Soft-deleted users are absent from the result (the
// user repository scopes them out), so a stale roster row still renders as a
// placeholder rather than resurrecting a dead account's name.
func (h *AdminOrganizationHandler) memberProfiles(ctx context.Context, members []organization.Member) map[uint]*user.User {
	if h.userService == nil || len(members) == 0 {
		return nil
	}
	ids := make([]uint, 0, len(members))
	seen := make(map[uint]struct{}, len(members))
	for i := range members {
		if _, dup := seen[members[i].UserID]; dup {
			continue
		}
		seen[members[i].UserID] = struct{}{}
		ids = append(ids, members[i].UserID)
	}
	res, err := h.userService.List(ctx, user.ListParams{IDs: ids})
	if err != nil {
		// Degrade, but say so: a roster of bare rows caused by a failing
		// profile read must not look like "no user service configured".
		log.Warn().Err(err).Int("members", len(ids)).Msg("member directory: profile batch failed; rendering the roster without names")
		return nil
	}
	if res == nil {
		return nil
	}
	profiles := make(map[uint]*user.User, len(res.Users))
	for _, u := range res.Users {
		if u != nil {
			profiles[u.ID] = u
		}
	}
	return profiles
}

func (h *AdminOrganizationHandler) ListActiveOrgMembers(c *gin.Context) {
	if activeOrgID(c) == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "no active organization", "f3c0a180-8288-4782-8d14-c71b009e6f0f")
		return
	}
	ctx := c.Request.Context()
	members, err := h.organizationService.ListMembersForOrg(ctx, activeOrgID(c))
	if err != nil {
		responses.HandleError(c, err, "failed to list organization members")
		return
	}
	// Disabled members are shown to the owner and admins (who re-enable them)
	// and hidden from everyone else, the same treatment suspended accounts get.
	administers := h.callerAdministersRoster(ctx, c, members)
	if !administers {
		members = withoutDisabled(members)
	}
	data := h.enrichMemberDTOs(ctx, withoutSuspended(members, h.suspendedMembers(ctx, members)))
	caller := actingUserID(c)
	for i := range data {
		data[i].IsSelf = caller != 0 && data[i].UserID == caller
		if !administers {
			data[i].LastLoginAt = nil
		}
	}
	if administers {
		h.attachSyncStates(ctx, activeOrgID(c), data)
	}
	if includesTeams(c.Query("include")) {
		teams, err := h.organizationService.ListMemberTeamsForOrg(ctx, activeOrgID(c))
		if err != nil {
			responses.HandleError(c, err, "failed to list member teams")
			return
		}
		attachMemberTeams(data, teams)
	}
	c.JSON(http.StatusOK, gin.H{"data": data})
}

// ListActiveOrgSuspendedMembers lists the members the default roster leaves
// out because auth has suspended their account, each flagged "suspended", so
// an org admin can still remove one or change its role. It is a path of its
// own rather than a flag on the roster: the roster is readable with
// org.members.view, which ordinary members hold, while who is suspended is an
// administrator's business, and the gateway authorizes by path — this one
// falls under the /v1/admin/active-org org.admin rule.
//
// Unlike the roster it does not degrade: an auth that cannot answer would make
// an empty list read as "nobody is suspended", so that is an error.
func (h *AdminOrganizationHandler) ListActiveOrgSuspendedMembers(c *gin.Context) {
	if activeOrgID(c) == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "no active organization", "5a9d3e71-2c48-4b6f-8e15-7f0c2d9b4a63")
		return
	}
	if h.suspended == nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeExternal, "auth service not configured", "c4f81b2e-9d37-4a05-b6e2-1e8a7d3f5c90")
		return
	}
	ctx := c.Request.Context()
	members, err := h.organizationService.ListMembersForOrg(ctx, activeOrgID(c))
	if err != nil {
		responses.HandleError(c, err, "failed to list organization members")
		return
	}
	disabled, err := h.suspended.AllDisabledUserIDs(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("suspended members: auth did not say which accounts are suspended")
		responses.HandleNewError(c, platformerrors.ErrorTypeExternal, "auth did not answer which accounts are suspended", "e2b7a4c9-6f13-4d80-a5e1-8c3f9b0d7e24")
		return
	}
	kept := make([]organization.Member, 0, len(disabled))
	for i := range members {
		if disabled[members[i].UserID] {
			kept = append(kept, members[i])
		}
	}
	data := h.enrichMemberDTOs(ctx, kept)
	for i := range data {
		data[i].Suspended = true
	}
	c.JSON(http.StatusOK, gin.H{"data": data})
}

// suspendedMembers returns which roster members auth has suspended. Every
// reader of this roster — the People directory and its member count, the team
// member picker, the usage-limit pickers — wants the accounts that can act; a
// suspended one cannot sign in or use a key, so the roster leaves it out. The
// rows themselves stay: re-activating the account brings the member back with
// their role intact, and ListActiveOrgSuspendedMembers lists them for admins.
//
// Suspension is a refinement of the roster, not its source, so an auth that
// cannot answer yields an empty set (logged) and the full roster is listed
// rather than the page failing.
func (h *AdminOrganizationHandler) suspendedMembers(ctx context.Context, members []organization.Member) map[uint]bool {
	if h.suspended == nil || len(members) == 0 {
		return nil
	}
	disabled, err := h.suspended.AllDisabledUserIDs(ctx)
	if err != nil {
		log.Warn().Err(err).Int("members", len(members)).Msg("member directory: auth did not say which accounts are suspended; listing every member")
		return nil
	}
	return disabled
}

// withoutSuspended drops the members in the suspended set.
func withoutSuspended(members []organization.Member, suspended map[uint]bool) []organization.Member {
	if len(suspended) == 0 {
		return members
	}
	kept := make([]organization.Member, 0, len(members))
	for i := range members {
		if !suspended[members[i].UserID] {
			kept = append(kept, members[i])
		}
	}
	return kept
}

func (h *AdminOrganizationHandler) UpsertActiveOrgMember(c *gin.Context) {
	userID64, err := strconv.ParseUint(c.Param("user_id"), 10, 64)
	if err != nil || userID64 == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid user_id", "4c1d9e2a-6b70-4f31-8a2e-0d5b7c9e1f20")
		return
	}
	var req struct {
		Role organization.Role `json:"role" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(), "5d2e0f3b-7c81-4a42-9b3f-1e6c8da0f231")
		return
	}
	change, err := h.organizationService.ChangeMemberRoleAs(c.Request.Context(), activeOrgID(c), actingUserID(c), uint(userID64), req.Role)
	h.auditMemberAction(c, "org_member_role_change", uint(userID64), gin.H{"role": req.Role}, err)
	if err != nil {
		respondMemberMutationError(c, err, "failed to upsert organization member")
		return
	}
	respondMemberChange(c, change)
}

func (h *AdminOrganizationHandler) RemoveActiveOrgMember(c *gin.Context) {
	userID64, err := strconv.ParseUint(c.Param("user_id"), 10, 64)
	if err != nil || userID64 == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid user_id", "6e3f1a4c-8d92-4b53-ac40-2f7d9eb1a342")
		return
	}
	pending, err := h.organizationService.RemoveMemberAs(c.Request.Context(), activeOrgID(c), actingUserID(c), uint(userID64))
	h.auditMemberAction(c, "org_member_remove", uint(userID64), nil, err)
	if err != nil {
		respondMemberMutationError(c, err, "failed to remove organization member")
		return
	}
	if pending {
		c.JSON(http.StatusAccepted, gin.H{"state": organization.FactPending})
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *AdminOrganizationHandler) GetActiveOrgSettings(c *gin.Context) {
	ctx := c.Request.Context()
	orgID := activeOrgID(c)
	domains, err := h.organizationService.GetAllowedEmailDomainsForOrg(ctx, orgID)
	if err != nil {
		responses.HandleError(c, err, "failed to get organization settings")
		return
	}
	if domains == nil {
		domains = []string{}
	}
	c.JSON(http.StatusOK, gin.H{
		"allowed_email_domains": domains,
	})
}

func (h *AdminOrganizationHandler) UpdateActiveOrgSettings(c *gin.Context) {
	ctx := c.Request.Context()
	orgID := activeOrgID(c)
	var req struct {
		AllowedEmailDomains *[]string `json:"allowed_email_domains"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(), "7f401b5d-9ea3-4c64-bd51-3a8e0fc2b453")
		return
	}

	var domains []string
	var err error
	if req.AllowedEmailDomains != nil {
		domains, err = h.organizationService.UpdateAllowedEmailDomainsForOrg(ctx, orgID, *req.AllowedEmailDomains)
	} else {
		domains, err = h.organizationService.GetAllowedEmailDomainsForOrg(ctx, orgID)
	}
	if err != nil {
		responses.HandleError(c, err, "failed to update organization settings")
		return
	}
	if domains == nil {
		domains = []string{}
	}

	c.JSON(http.StatusOK, gin.H{
		"allowed_email_domains": domains,
	})
}

func (h *AdminOrganizationHandler) BackfillActiveOrgMembers(c *gin.Context) {
	created, err := h.organizationService.BackfillMembersForOrg(c.Request.Context(), activeOrgID(c))
	if err != nil {
		responses.HandleError(c, err, "failed to backfill organization members")
		return
	}
	c.JSON(http.StatusOK, gin.H{"created": created})
}
