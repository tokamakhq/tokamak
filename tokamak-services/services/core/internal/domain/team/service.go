package team

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
)

// Service is the team business layer. Every method is scoped by an
// organization id supplied by the caller (handlers resolve it from the
// authorized request, never from the body), so a team can only ever be
// reached through the org that owns it.
type Service struct {
	store       Store
	mirror      RBACMirror
	transferrer OwnershipTransferrer
	orgMembers  OrgMembershipReader
}

func NewService(store Store, mirror RBACMirror) *Service {
	return &Service{store: store, mirror: mirror}
}

// SetOrgMembershipReader wires the org-roster check. Set after construction
// because organization.Service and team.Service reference each other (the org
// service holds this one as its team-membership purger), which a constructor
// argument would turn into a cycle.
func (s *Service) SetOrgMembershipReader(r OrgMembershipReader) {
	if s == nil {
		return
	}
	s.orgMembers = r
}

// SetOwnershipTransferrer wires the atomic owner-transfer path. Injected after
// construction (as organization.Service does) because it depends on the RBAC
// admin client, which is not always configured.
func (s *Service) SetOwnershipTransferrer(t OwnershipTransferrer) {
	if s == nil {
		return
	}
	s.transferrer = t
}

// NewPublicID mints a prefixed public id, matching organization.NewPublicID.
func NewPublicID(prefix string) string {
	return prefix + strings.ReplaceAll(uuid.New().String(), "-", "")[:16]
}

// Membership returns the user's membership of the team, or nil when they are
// not on it. It answers a containment question only — the caller decides what
// membership entitles them to.
func (s *Service) Membership(ctx context.Context, teamID, userID uint) (*Member, error) {
	return s.store.GetTeamMembership(ctx, teamID, userID)
}

// ListTeamsForUser returns the organization's live teams the user belongs to,
// with their role in each. Member-facing surfaces (the analytics team picker)
// use this instead of the admin roster: a member sees their own teams, not
// the organization's.
func (s *Service) ListTeamsForUser(ctx context.Context, organizationID, userID uint) ([]UserTeam, error) {
	return s.store.ListTeamsForUser(ctx, organizationID, userID)
}

// ListTeams returns the organization's teams.
func (s *Service) ListTeams(ctx context.Context, organizationID uint, includeArchived bool) ([]Team, error) {
	if organizationID == 0 {
		return nil, validationError(ctx, "organization is required", "433db56e-b976-46d1-bf8e-41aaac6f2f9d")
	}
	return s.store.ListTeams(ctx, organizationID, includeArchived)
}

// MemberCounts returns member counts keyed by team id, in one query.
//
// Scoped by the caller's organization: it counts only teams the org owns, so a
// caller cannot probe another org's team sizes by id.
func (s *Service) MemberCounts(ctx context.Context, organizationID uint, teams []Team) (map[uint]int, error) {
	ids := make([]uint, 0, len(teams))
	for _, t := range teams {
		if t.OrganizationID == organizationID {
			ids = append(ids, t.ID)
		}
	}
	if len(ids) == 0 {
		return map[uint]int{}, nil
	}
	return s.store.CountMembersByTeam(ctx, ids)
}

// GetTeam resolves a team and confirms it belongs to organizationID.
//
// The ownership check is the security boundary for every team route: auth
// authorizes at ('team', id) via the owning org's admin standing, which means
// the caller's ORG is what was checked. If core did not re-check that the team
// actually sits in that org, an admin of org A could name a team id from org B
// and be authorized against their own org while acting on someone else's team.
func (s *Service) GetTeam(ctx context.Context, organizationID, teamID uint) (*Team, error) {
	t, err := s.store.GetTeamByID(ctx, teamID)
	if err != nil {
		return nil, err
	}
	if t == nil || t.OrganizationID != organizationID {
		return nil, notFoundError(ctx, "team not found", "d34463aa-ee8c-42be-8bf6-bfad1c5545d4")
	}
	return t, nil
}

// CreateTeam creates a team owned by ownerUserID and seeds that owner's
// team-scope RBAC assignment.
//
// Owner-first ordering is deliberate and mirrors organizations: the auth-side
// owner floor (R8) rejects the first member write into a scope that has no
// healthy owner, so the owner has to land before anything else. A team left
// live with no owner is the state an org admin cannot fix without platform
// surgery, so a failed owner seed archives the row rather than publishing it.
func (s *Service) CreateTeam(ctx context.Context, organizationID, ownerUserID uint, name, description string) (*Team, error) {
	return s.CreateTeamWithStructure(ctx, organizationID, ownerUserID, CreateTeamInput{Name: name, Description: description})
}

// createTeam is the shared body of CreateTeam and CreateTeamWithStructure;
// decorate sets the hierarchy fields on the row before it is written.
func (s *Service) createTeam(ctx context.Context, organizationID, ownerUserID uint, name, description string, decorate func(*Team)) (*Team, error) {
	if organizationID == 0 {
		return nil, validationError(ctx, "organization is required", "095d3bc4-1642-47f2-bdd4-8e9ae3abf778")
	}
	if ownerUserID == 0 {
		return nil, validationError(ctx, "team owner is required", "2d0de31f-c054-4b10-bbbb-916f560ba8e1")
	}
	slug, err := ValidateName(ctx, name)
	if err != nil {
		return nil, err
	}
	description, err = ValidateDescription(ctx, description)
	if err != nil {
		return nil, err
	}

	owner := ownerUserID
	t := &Team{
		PublicID:       NewPublicID(PublicIDPrefix),
		OrganizationID: organizationID,
		Name:           strings.TrimSpace(name),
		Slug:           slug,
		Description:    description,
		OwnerID:        &owner,
		CreatedBy:      &owner,
		AncestorIDs:    []uint{},
	}
	if decorate != nil {
		decorate(t)
	}
	if err := s.store.CreateTeam(ctx, t); err != nil {
		return nil, err
	}

	if err := s.mirror.MirrorTeamOwner(ctx, t.ID, ownerUserID, organizationID); err != nil {
		s.archiveFailedCreate(ctx, t.ID, "owner-grant")
		return nil, err
	}

	// The owner is a member of their own team. Recorded after the RBAC owner
	// seed so the roster never shows a member the authoritative store has not
	// granted.
	//
	// This write has its own failure path rather than sharing the one above,
	// because the state it can leave behind is worse: the owner already HOLDS
	// the RBAC grant, so a live team here would show an empty roster while its
	// owner has real standing on it — and a retry with the same name would
	// then collide on uq_teams_org_slug instead of resuming. Archiving closes
	// both: the half-made team is not live, and the partial unique index frees
	// its slug for the retry.
	if err := s.store.UpsertTeamMember(ctx, &Member{
		PublicID: NewPublicID(MemberPublicIDPrefix),
		TeamID:   t.ID,
		UserID:   ownerUserID,
		Role:     RoleOwner,
	}); err != nil {
		s.archiveFailedCreate(ctx, t.ID, "owner-roster")
		return nil, err
	}
	return t, nil
}

// archiveFailedCreate takes a half-created team out of circulation.
//
// Best effort by construction: the caller is already returning an error, and
// failing to archive must not mask it. The log line is the operator's signal
// that a team row needs attention.
func (s *Service) archiveFailedCreate(ctx context.Context, teamID uint, stage string) {
	if err := s.store.SetTeamArchived(ctx, teamID, true); err != nil {
		log.Error().Err(err).Uint("team_id", teamID).Str("stage", stage).
			Msg("[team-service] failed to archive team after a failed create")
	}
}

// UpdateTeam renames or re-describes a team.
func (s *Service) UpdateTeam(ctx context.Context, organizationID, teamID uint, name, description *string) (*Team, error) {
	t, err := s.GetTeam(ctx, organizationID, teamID)
	if err != nil {
		return nil, err
	}
	if name != nil {
		slug, err := ValidateName(ctx, *name)
		if err != nil {
			return nil, err
		}
		t.Name = strings.TrimSpace(*name)
		t.Slug = slug
	}
	if description != nil {
		desc, err := ValidateDescription(ctx, *description)
		if err != nil {
			return nil, err
		}
		t.Description = desc
	}
	if err := s.store.UpdateTeam(ctx, t); err != nil {
		return nil, err
	}
	return t, nil
}

// DeleteTeam removes a team and purges its RBAC scope.
//
// The purge is not optional cleanup. Team ids come from a sequence that a
// restored or re-seeded database can reissue; a surviving assignment at
// ('team', 7) would silently grant the next team 7 whatever the old one's
// members held. Purge first, then delete: if the purge fails the team stays
// and the operation is retryable, whereas deleting first would strand grants
// with nothing left to name them.
func (s *Service) DeleteTeam(ctx context.Context, organizationID, teamID uint) error {
	t, err := s.GetTeam(ctx, organizationID, teamID)
	if err != nil {
		return err
	}
	// A parent cannot go while it has sub-teams: parent_team_id is
	// ON DELETE RESTRICT, and refusing here names the children instead of
	// surfacing a foreign-key error after the RBAC purge already ran.
	if err := s.refuseIfChildren(ctx, organizationID, t.ID, "delete"); err != nil {
		return err
	}
	if err := s.mirror.PurgeScope(ctx, "team", t.ID); err != nil {
		return err
	}
	return s.store.DeleteTeam(ctx, t.ID)
}

// ListMembers returns the team's roster with identity fields attached.
func (s *Service) ListMembers(ctx context.Context, organizationID, teamID uint) ([]MemberView, error) {
	t, err := s.GetTeam(ctx, organizationID, teamID)
	if err != nil {
		return nil, err
	}
	return s.store.ListTeamMembers(ctx, t.ID)
}

// UpsertMember adds a user to the team or changes their role.
//
// The user must already belong to the organization — that check is the
// caller's (handlers hold the org membership port). Owner is not assignable
// here; see Role.IsAssignable.
func (s *Service) UpsertMember(ctx context.Context, organizationID, teamID, userID uint, role Role) (*Member, error) {
	t, err := s.GetTeam(ctx, organizationID, teamID)
	if err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, validationError(ctx, "user is required", "c5332428-59ae-45db-ab0d-08b68f9756ae")
	}
	if !role.IsAssignable() {
		return nil, validationError(ctx,
			"role must be one of admin, member", "00af7c9b-337c-428a-ad5b-649af5a0be76")
	}
	// Demoting the owner through the member API would leave core's
	// teams.owner_id pointing at someone auth no longer records as owner.
	// Ownership moves through TransferOwnership, which writes both.
	if t.OwnerID != nil && *t.OwnerID == userID {
		return nil, validationError(ctx,
			"the team owner's role cannot be changed here; transfer ownership instead",
			"e98044c9-97ff-470d-b4e1-267acba9499c")
	}

	existing, err := s.store.GetTeamMembership(ctx, t.ID, userID)
	if err != nil {
		return nil, err
	}
	m := &Member{
		TeamID: t.ID,
		UserID: userID,
		Role:   role,
	}
	if existing != nil {
		m.ID = existing.ID
		m.PublicID = existing.PublicID
		m.JoinedAt = existing.JoinedAt
	} else {
		m.PublicID = NewPublicID(MemberPublicIDPrefix)
	}

	// RBAC first: a roster row the authoritative store has not granted is a
	// member the gateway will refuse, which reads as a broken team rather
	// than a failed write.
	if err := s.mirror.MirrorTeamRole(ctx, t.ID, userID, organizationID, string(role)); err != nil {
		return nil, err
	}
	if err := s.store.UpsertTeamMember(ctx, m); err != nil {
		return nil, err
	}
	return m, nil
}

// RemoveMember drops a user from the team.
//
// Refusing to remove the owner is core's local guard; auth's owner floor (R8)
// is the authoritative one and would answer 409 anyway. Checking here turns
// that into a clear 400 before a cross-service round trip.
func (s *Service) RemoveMember(ctx context.Context, organizationID, teamID, userID uint) error {
	t, err := s.GetTeam(ctx, organizationID, teamID)
	if err != nil {
		return err
	}
	if t.OwnerID != nil && *t.OwnerID == userID {
		return validationError(ctx,
			"the team owner cannot be removed; transfer ownership or delete the team",
			"91e1a24b-00b5-4307-ba8f-89b7c752a460")
	}
	if err := s.mirror.MirrorTeamMemberRemoval(ctx, t.ID, userID); err != nil {
		return err
	}
	return s.store.RemoveTeamMember(ctx, t.ID, userID)
}

// RemoveUserFromAllTeams drops a user from every team in the organization.
//
// Called when they leave the org, because team membership is a subset of org
// membership: leaving the org must shrink the subset too, or the departing
// user keeps team roster rows and — the part that matters — their team-scope
// RBAC grants inside an org they no longer belong to.
//
// Ownership is the one case this cannot resolve on its own. Removing a team's
// owner would leave it ownerless, and auth's owner floor (R8) refuses that, so
// those teams are reported instead of silently half-processed: the org
// member's removal fails with a message naming what needs transferring first.
func (s *Service) RemoveUserFromAllTeams(ctx context.Context, organizationID, userID uint) error {
	if organizationID == 0 || userID == 0 {
		return nil
	}
	teams, err := s.store.ListTeams(ctx, organizationID, true)
	if err != nil {
		return err
	}

	var ownerOf []string
	for i := range teams {
		t := teams[i]
		if t.OwnerID != nil && *t.OwnerID == userID {
			ownerOf = append(ownerOf, t.Name)
		}
	}
	if len(ownerOf) > 0 {
		return validationError(ctx,
			"this member still owns "+strings.Join(ownerOf, ", ")+
				" — transfer or delete those teams before removing them from the organization",
			"6ccf2e95-5e99-4178-8d74-9f03c43e0f33")
	}

	for i := range teams {
		t := teams[i]
		membership, err := s.store.GetTeamMembership(ctx, t.ID, userID)
		if err != nil {
			return err
		}
		if membership == nil {
			continue
		}
		// RBAC first, then the roster — the same order UpsertMember uses, so a
		// failure never leaves a grant without a roster row to explain it.
		if err := s.mirror.MirrorTeamMemberRemoval(ctx, t.ID, userID); err != nil {
			return err
		}
		if err := s.store.RemoveTeamMember(ctx, t.ID, userID); err != nil {
			return err
		}
	}
	return nil
}

// TransferOwnership moves ownership to another member of the team.
//
// The RBAC side is ONE call, not two. Doing it as promote-then-demote through
// the member mirror looks right and is not: auth's SyncTeamMember leaves a
// current owner untouched and returns success, so the demote silently no-ops
// and the team ends up with two owners in auth and one in core. The transfer
// endpoint does both sides in a single transaction (see
// infra/auth.TeamOwnershipTransferrer).
//
// Auth moves first. If it succeeds and core then fails, the operation is
// retryable and the authoritative store is already correct; the reverse order
// would leave core pointing at an owner auth never granted. The new owner must
// already be a member — promoting a non-member would grant team standing to
// somebody the roster never showed.
func (s *Service) TransferOwnership(ctx context.Context, organizationID, teamID, newOwnerUserID uint) (*Team, error) {
	t, err := s.GetTeam(ctx, organizationID, teamID)
	if err != nil {
		return nil, err
	}
	if newOwnerUserID == 0 {
		return nil, validationError(ctx, "new owner is required", "ecd06d2e-a0a3-4795-bed8-7d37fe043d7e")
	}
	if t.OwnerID != nil && *t.OwnerID == newOwnerUserID {
		return t, nil
	}
	membership, err := s.store.GetTeamMembership(ctx, t.ID, newOwnerUserID)
	if err != nil {
		return nil, err
	}
	if membership == nil {
		return nil, validationError(ctx,
			"the new owner must already be a member of the team",
			"07169df0-d5a6-4f8b-91f2-04d280ecc038")
	}
	// The team roster alone is not enough. A stale team_members row — written
	// before the org-leave cascade existed, or racing a concurrent removal —
	// would otherwise let ownership land on somebody who has left the
	// organization. The handler checks this too; keeping it here means the
	// guarantee does not depend on which caller arrives.
	if s.orgMembers != nil {
		inOrg, err := s.orgMembers.IsOrgMember(ctx, organizationID, newOwnerUserID)
		if err != nil {
			return nil, err
		}
		if !inOrg {
			return nil, validationError(ctx,
				"the new owner must still be a member of this organization",
				"31cf379b-bae9-4815-9d32-566788078399")
		}
	}

	if s.transferrer == nil {
		// Refusing beats performing half a transfer. Without the atomic path
		// the only alternative is the member mirror, which cannot demote an
		// owner and would desync the two stores.
		return nil, validationError(ctx,
			"team ownership transfer is unavailable in this deployment",
			"2fe8a84a-a64d-4327-8f55-7e3cf71deaa9")
	}
	var previousOwner uint
	if t.OwnerID != nil {
		previousOwner = *t.OwnerID
	}
	// grantedBy is the AUDIT ACTOR — auth records it as who performed the
	// transfer (rbac_admin_ext.go: ActorID). Passing newOwnerUserID made every
	// transfer say the RECIPIENT did it, so when org admin X hands team
	// ownership from A to B, the durable record names B. An audit trail that
	// attributes an action to the person it was done FOR is worse than one that
	// says nothing, because it reads as authoritative.
	//
	// Taken from the signed principal, which is the only trustworthy answer
	// available here. When there is none — an internal caller with no
	// authenticated request — 0 is passed deliberately: "unknown actor" is
	// legible, an affirmative wrong name is not.
	actor := uint(0)
	if ar, ok := contract.AuthorizedRequestFromRequestContext(ctx); ok && ar.Principal.ID > 0 {
		actor = uint(ar.Principal.ID)
	}
	if err := s.transferrer.TransferTeamOwnership(ctx, t.OrganizationID, t.ID, previousOwner, newOwnerUserID, actor); err != nil {
		return nil, err
	}
	if err := s.store.SetTeamOwner(ctx, t.ID, newOwnerUserID); err != nil {
		return nil, err
	}
	if err := s.store.UpsertTeamMember(ctx, &Member{
		ID:       membership.ID,
		PublicID: membership.PublicID,
		TeamID:   t.ID,
		UserID:   newOwnerUserID,
		JoinedAt: membership.JoinedAt,
		Role:     RoleOwner,
	}); err != nil {
		return nil, err
	}

	// Auth already demoted the previous owner as part of the transfer
	// transaction; this only brings core's roster into line with it. No mirror
	// call — re-reporting the demotion through the member path would hit the
	// leave-the-owner-alone branch and achieve nothing.
	if previousOwner != 0 && previousOwner != newOwnerUserID {
		if prev, err := s.store.GetTeamMembership(ctx, t.ID, previousOwner); err == nil && prev != nil {
			prev.Role = RoleAdmin
			if err := s.store.UpsertTeamMember(ctx, prev); err != nil {
				log.Error().Err(err).Uint("team_id", t.ID).Uint("user_id", previousOwner).
					Msg("[team-service] failed to record previous owner's demotion")
			}
		}
	}

	owner := newOwnerUserID
	t.OwnerID = &owner
	return t, nil
}
