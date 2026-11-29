// Package organizationinvite coordinates auth-owned invitations and core-owned membership grants.
package organizationinvite

import (
	"context"
	"strings"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/team"
)

type Organizations interface {
	GetOrganizationByID(context.Context, uint) (*organization.Organization, error)
	FindUserIDByEmail(context.Context, string) (uint, bool, error)
	GetMembership(context.Context, uint, uint) (*organization.Member, error)
	UpsertMemberForOrgID(context.Context, uint, uint, organization.Role) (*organization.Member, error)
}
type Teams interface {
	GetTeam(context.Context, uint, uint) (*team.Team, error)
	Membership(context.Context, uint, uint) (*team.Member, error)
	UpsertMember(context.Context, uint, uint, uint, team.Role) (*team.Member, error)
}
type Service struct {
	invites contract.OrgInviteDirectory
	orgs    Organizations
	teams   Teams
}

func NewService(invites contract.OrgInviteDirectory, orgs Organizations, teams Teams) *Service {
	return &Service{invites: invites, orgs: orgs, teams: teams}
}
func validation(ctx context.Context, message, id string) error {
	return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, message, nil, id)
}
func (s *Service) liveOrg(ctx context.Context, id uint) (*organization.Organization, error) {
	if s.orgs == nil || id == 0 {
		return nil, validation(ctx, "an organization is required", "280f4640-5477-4b16-95b6-a6ee89d07327")
	}
	org, err := s.orgs.GetOrganizationByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if org == nil || org.IsArchived() {
		return nil, validation(ctx, "this organization is unavailable or archived", "25ad61b8-de20-47b5-842a-d0361c9b74c8")
	}
	return org, nil
}

type TeamPreview struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}
type Preview struct {
	Email              string        `json:"email"`
	Role               string        `json:"role"`
	OrganizationID     int64         `json:"organization_id"`
	OrganizationName   string        `json:"organization_name"`
	ExpiresAt          string        `json:"expires_at,omitempty"`
	Teams              []TeamPreview `json:"teams"`
	UnavailableTeamIDs []int64       `json:"unavailable_team_ids"`
	Completed          bool          `json:"completed"`
}

func (s *Service) selectedTeams(ctx context.Context, orgID uint, ids []int64, allowUnavailable bool) ([]TeamPreview, []int64, error) {
	out := make([]TeamPreview, 0, len(ids))
	missing := []int64{}
	if len(ids) > 100 {
		return nil, nil, validation(ctx, "select at most 100 teams", "3bd95578-3f20-4f53-bc24-153fb4fa0897")
	}
	seen := map[int64]bool{}
	for _, id := range ids {
		if id <= 0 || seen[id] || s.teams == nil {
			return nil, nil, validation(ctx, "select valid, distinct teams in this organization", "eea1196c-2a9a-430a-a8d6-415eb786ef54")
		}
		seen[id] = true
		t, err := s.teams.GetTeam(ctx, orgID, uint(id))
		if err != nil && !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
			return nil, nil, err
		}
		if err != nil || t == nil || t.IsArchived() {
			if !allowUnavailable {
				return nil, nil, validation(ctx, "a selected team is no longer available; ask an administrator to update the invitation", "f7566ccc-aef0-475d-85fa-f1e1b39c239b")
			}
			missing = append(missing, id)
			continue
		}
		out = append(out, TeamPreview{ID: id, Name: t.Name})
	}
	return out, missing, nil
}
func (s *Service) Create(ctx context.Context, orgID uint, email, role string, inviter int64, ids []int64) (contract.OrgInvite, error) {
	org, err := s.liveOrg(ctx, orgID)
	if err != nil {
		return contract.OrgInvite{}, err
	}
	email = strings.ToLower(strings.TrimSpace(email))
	userID, found, err := s.orgs.FindUserIDByEmail(ctx, email)
	if err != nil {
		return contract.OrgInvite{}, err
	}
	if found {
		member, err := s.orgs.GetMembership(ctx, orgID, userID)
		if err != nil {
			return contract.OrgInvite{}, err
		}
		if member != nil {
			return contract.OrgInvite{}, validation(ctx, "that person is already a member of this organization", "5d1f0fbe-7b80-48b5-8bcd-078596d50724")
		}
	}
	if _, _, err := s.selectedTeams(ctx, orgID, ids, false); err != nil {
		return contract.OrgInvite{}, err
	}
	return s.invites.Create(ctx, int64(orgID), email, role, inviter, contract.OrgInviteOptions{OrganizationName: org.Name, TeamIDs: ids}) //nolint:gosec // G115: database-issued id; the conversion cannot overflow
}
func (s *Service) UpdateTeams(ctx context.Context, orgID uint, id string, ids []int64) (contract.OrgInvite, error) {
	if _, err := s.liveOrg(ctx, orgID); err != nil {
		return contract.OrgInvite{}, err
	}
	if _, _, err := s.selectedTeams(ctx, orgID, ids, false); err != nil {
		return contract.OrgInvite{}, err
	}
	return s.invites.UpdateTeams(ctx, int64(orgID), id, ids) //nolint:gosec // G115: database-issued id; the conversion cannot overflow
}
func (s *Service) Preview(ctx context.Context, token, email string, userID int64) (Preview, error) {
	row, err := s.invites.Lookup(ctx, token)
	if err != nil {
		return Preview{}, err
	}
	if userID <= 0 || email == "" || !strings.EqualFold(strings.TrimSpace(email), row.Email) || (row.UsedAt != "" && (row.AcceptedByUserID == nil || *row.AcceptedByUserID != userID)) {
		return Preview{}, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeForbidden, "this invitation was issued to a different account", nil, "2b7d70c4-30f5-459e-9069-c4268e5c1e54")
	}
	org, err := s.liveOrg(ctx, uint(row.OrganizationID)) //nolint:gosec // G115: database-issued id; the conversion cannot overflow
	if err != nil {
		return Preview{}, err
	}
	teams, missing, err := s.selectedTeams(ctx, org.ID, row.TeamIDs, true)
	if err != nil {
		return Preview{}, err
	}
	return Preview{Email: row.Email, Role: row.Role, OrganizationID: row.OrganizationID, OrganizationName: org.Name, ExpiresAt: row.ExpiresAt, Teams: teams, UnavailableTeamIDs: missing, Completed: row.AcceptanceCompletedAt != ""}, nil
}

type Acceptance struct {
	OrganizationID     int64   `json:"organization_id"`
	Role               string  `json:"role"`
	UserID             int64   `json:"user_id"`
	UnavailableTeamIDs []int64 `json:"unavailable_team_ids"`
	Completed          bool    `json:"completed"`
}

// Accept can resume a consumed invite only for its original recipient. Completion
// is written after all grants; an already completed link performs no grant writes.
func (s *Service) Accept(ctx context.Context, token, email string, userID int64) (Acceptance, error) {
	if _, err := s.Preview(ctx, token, email, userID); err != nil {
		return Acceptance{}, err
	}
	preview, err := s.invites.Lookup(ctx, token)
	if err != nil {
		return Acceptance{}, err
	}
	if preview.Role != string(organization.RoleAdmin) && preview.Role != string(organization.RoleBillingAdmin) && preview.Role != string(organization.RoleMember) {
		return Acceptance{}, validation(ctx, "the invitation has an unsupported role", "938cf5f5-e7e8-4c52-b1c1-dd5fb423b6eb")
	}
	if preview.UsedAt == "" {
		if _, _, err := s.selectedTeams(ctx, uint(preview.OrganizationID), preview.TeamIDs, false); err != nil { //nolint:gosec // G115: database-issued id; the conversion cannot overflow
			return Acceptance{}, err
		}
	}
	row, err := s.invites.Accept(ctx, token, email, userID)
	if err != nil {
		return Acceptance{}, err
	}
	result := Acceptance{OrganizationID: row.OrganizationID, Role: row.Role, UserID: userID, UnavailableTeamIDs: []int64{}, Completed: row.AcceptanceCompletedAt != ""}
	if result.Completed {
		return result, nil
	}
	role := organization.Role(row.Role)
	if role != organization.RoleAdmin && role != organization.RoleBillingAdmin && role != organization.RoleMember {
		return Acceptance{}, validation(ctx, "the invitation has an unsupported role", "938cf5f5-e7e8-4c52-b1c1-dd5fb423b6eb")
	}
	orgID, uid := uint(row.OrganizationID), uint(userID) //nolint:gosec // G115: database-issued id; the conversion cannot overflow
	member, err := s.orgs.GetMembership(ctx, orgID, uid)
	if err != nil {
		return Acceptance{}, err
	}
	// Never use a recovery link to change an existing member's current role.
	if member == nil {
		member, err = s.orgs.UpsertMemberForOrgID(ctx, orgID, uid, role)
		if err != nil {
			return Acceptance{}, err
		}
	}
	result.Role = string(member.Role)
	selected, missing, err := s.selectedTeams(ctx, orgID, row.TeamIDs, true)
	if err != nil {
		return Acceptance{}, err
	}
	result.UnavailableTeamIDs = missing
	for _, t := range selected {
		existing, err := s.teams.Membership(ctx, uint(t.ID), uid) //nolint:gosec // G115: database-issued id; the conversion cannot overflow
		if err != nil {
			return Acceptance{}, err
		}
		if existing == nil {
			if _, err := s.teams.UpsertMember(ctx, orgID, uint(t.ID), uid, team.RoleMember); err != nil { //nolint:gosec // G115: database-issued id; the conversion cannot overflow
				return Acceptance{}, err
			}
		}
	}
	if err := s.invites.Complete(ctx, token, userID); err != nil {
		return Acceptance{}, err
	}
	result.Completed = true
	return result, nil
}
