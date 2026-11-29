// Package team owns an organization's teams — a named subset of one org's
// members.
//
// A team here is a grouping of members, not a work-tracking container: it exists so an org admin can attribute spend and hand out
// access by group rather than one user at a time.
//
// Core owns the entity; tokamak-auth owns what a team role may DO (auth
// seeds the team-scope vocabulary, and R7 makes auth the
// single RBAC store). The split is exactly the one organizations already use.
package team

import (
	"context"
	"regexp"
	"strings"
	"time"

	"tokamak/contract/utils/platformerrors"
)

const (
	PublicIDPrefix       = "team_"
	MemberPublicIDPrefix = "tm_"

	// MaxNameLength / MaxDescriptionLength mirror the column widths in
	// the schema so a too-long value is a 400 from the domain rather
	// than a 500 from Postgres.
	MaxNameLength        = 255
	MaxSlugLength        = 100
	MaxDescriptionLength = 2000
)

// Role is a team-scope role. The four ranks mirror the system roles seeded at
// team scope by the schema, and the CHECK constraint on
// team_members.role.
type Role string

const (
	RoleOwner  Role = "owner"
	RoleAdmin  Role = "admin"
	RoleMember Role = "member"
)

// IsValid reports whether the role is one of the three team-scope ranks.
func (r Role) IsValid() bool {
	switch r {
	case RoleOwner, RoleAdmin, RoleMember:
		return true
	}
	return false
}

// IsAssignable reports whether the role may be set through the member API.
//
// Owner is deliberately excluded. Ownership moves through the transfer path
// so core's teams.owner_id and auth's owner assignment change together; a
// plain member upsert that could mint a second owner would put the two out of
// step and give the owner floor (R8) two answers.
func (r Role) IsAssignable() bool {
	switch r {
	case RoleAdmin, RoleMember:
		return true
	default:
		// values not listed above need no handling here
	}
	return false
}

// Team is an organization's named group of members.
type Team struct {
	ID             uint
	PublicID       string
	OrganizationID uint
	Name           string
	Slug           string
	Description    string
	// OwnerID is the team's single owner. Nil means the team is ORPHANED —
	// its owner's account was deleted (the FK is ON DELETE SET NULL) — and an
	// org admin can reassign one.
	OwnerID    *uint
	CreatedBy  *uint
	ArchivedAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time

	// ParentID places the team under another team of the same organization.
	// Nil is a root. KindID names the table-driven label the team
	// carries; AncestorIDs is the materialized root-first chain of ancestors,
	// excluding the team itself, so len(AncestorIDs) is the depth. The service
	// writes both parent and ancestors in one transaction (Store.SetTeamParent).
	ParentID    *uint
	KindID      uint
	AncestorIDs []uint
}

// Depth is how many ancestors sit above the team: 0 for a root.
func (t *Team) Depth() int {
	if t == nil {
		return 0
	}
	return len(t.AncestorIDs)
}

// IsArchived reports whether the team is soft-archived.
func (t *Team) IsArchived() bool { return t != nil && t.ArchivedAt != nil }

// Member is one user's membership of one team.
type Member struct {
	ID        uint
	PublicID  string
	TeamID    uint
	UserID    uint
	Role      Role
	JoinedAt  time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

// MemberView pairs a membership with the identity fields the roster UI needs,
// so listing a team's members does not require a second round trip per user.
type MemberView struct {
	Member
	Email string
	Name  string
}

// UserTeam is a team together with the role one user holds in it — the shape
// "which teams am I on" answers with, so a member-facing picker does not need
// a roster read per team.
type UserTeam struct {
	Team
	Role Role
}

// validationError and notFoundError keep R4's stable-UUID discipline in one
// place: each call site names its own id, so a report from the field points at
// exactly one line.
func validationError(ctx context.Context, message, id string) error {
	return platformerrors.NewError(ctx, platformerrors.LayerDomain,
		platformerrors.ErrorTypeValidation, message, nil, id)
}

func notFoundError(ctx context.Context, message, id string) error {
	return platformerrors.NewError(ctx, platformerrors.LayerDomain,
		platformerrors.ErrorTypeNotFound, message, nil, id)
}

var slugSanitizer = regexp.MustCompile(`[^a-z0-9]+`)

// Slugify derives a URL-safe slug from a team name. Teams are unique by
// (organization_id, slug), so this is what decides collisions — two names
// that differ only in punctuation or case are the same team.
func Slugify(name string) string {
	s := slugSanitizer.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-")
	s = strings.Trim(s, "-")
	if len(s) > MaxSlugLength {
		s = strings.Trim(s[:MaxSlugLength], "-")
	}
	return s
}

// ValidateName checks a team name and returns the slug it will be stored
// under. A name that slugifies to nothing (punctuation or emoji only) is
// rejected here rather than colliding on an empty slug in the database.
func ValidateName(ctx context.Context, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", validationError(ctx, "team name is required", "2999219e-7be4-4212-afd3-14c23065ac6c")
	}
	if len(name) > MaxNameLength {
		return "", validationError(ctx, "team name is too long", "60b6060b-e0fc-417e-a460-4b6ad79c62ee")
	}
	slug := Slugify(name)
	if slug == "" {
		return "", validationError(ctx, "team name must contain at least one letter or number", "ac0d0434-b76c-448f-a9de-a1f9d1d911f4")
	}
	return slug, nil
}

// ValidateDescription bounds the free-text description.
func ValidateDescription(ctx context.Context, description string) (string, error) {
	description = strings.TrimSpace(description)
	if len(description) > MaxDescriptionLength {
		return "", validationError(ctx, "team description is too long", "056fd9a7-e41c-4097-9873-6dbd172a4973")
	}
	return description, nil
}

// Store is the persistence port for teams. No HTTP or DB types cross it (R1).
type Store interface {
	ListTeams(ctx context.Context, organizationID uint, includeArchived bool) ([]Team, error)
	GetTeamByID(ctx context.Context, id uint) (*Team, error)
	GetTeamByPublicID(ctx context.Context, publicID string) (*Team, error)
	CreateTeam(ctx context.Context, t *Team) error
	UpdateTeam(ctx context.Context, t *Team) error
	SetTeamArchived(ctx context.Context, id uint, archived bool) error
	DeleteTeam(ctx context.Context, id uint) error
	SetTeamOwner(ctx context.Context, teamID, ownerUserID uint) error

	ListTeamMembers(ctx context.Context, teamID uint) ([]MemberView, error)
	GetTeamMembership(ctx context.Context, teamID, userID uint) (*Member, error)
	// ListTeamsForUser returns the organization's live (non-archived) teams the
	// user is a member of, with their role in each.
	ListTeamsForUser(ctx context.Context, organizationID, userID uint) ([]UserTeam, error)
	UpsertTeamMember(ctx context.Context, m *Member) error
	RemoveTeamMember(ctx context.Context, teamID, userID uint) error
	// CountTeamMembersWithRole backs the local owner check; the authoritative
	// owner floor lives in auth (R8).
	CountTeamMembersWithRole(ctx context.Context, teamID uint, role Role) (int64, error)
	// CountMembersByTeam returns member counts for many teams in ONE grouped
	// query. The list view needs a count per team; asking per team turned the
	// Teams page into N+1 round trips that grew with the org.
	CountMembersByTeam(ctx context.Context, teamIDs []uint) (map[uint]int, error)

	// --- hierarchy -------------------------------------------------

	// SetTeamParent re-parents one team and rewrites the ancestor chain of
	// every team in ancestorsByTeam, in ONE transaction. The map always
	// contains the moved team itself and each of its descendants, so a
	// subtree can never be left half-moved.
	SetTeamParent(ctx context.Context, teamID uint, parentID *uint, ancestorsByTeam map[uint][]uint) error
	// SetTeamKind relabels a team.
	SetTeamKind(ctx context.Context, teamID, kindID uint) error
	// CountDistinctMembers counts the DISTINCT live users on any of the teams,
	// so a department's "people including sub-teams" does not double-count
	// someone who is on two of its teams.
	CountDistinctMembers(ctx context.Context, teamIDs []uint) (int, error)
	// ListTeamMembersMany returns the rosters of many teams in one query;
	// each row carries its TeamID so the caller can say which team a
	// transitive member came through.
	ListTeamMembersMany(ctx context.Context, teamIDs []uint) ([]MemberView, error)

	// --- kinds ----------------------------------------------------

	// ListKinds returns the system kinds plus the organization's own, live
	// ones, ordered by sort_order then label.
	ListKinds(ctx context.Context, organizationID uint, includeArchived bool) ([]Kind, error)
	GetKindByID(ctx context.Context, id uint) (*Kind, error)
	GetKindByKey(ctx context.Context, organizationID uint, key string) (*Kind, error)
	CreateKind(ctx context.Context, k *Kind) error
	UpdateKind(ctx context.Context, k *Kind) error
	SetKindArchived(ctx context.Context, id uint, archived bool) error
	// CountTeamsWithKind reports how many live teams carry the kind, so an
	// in-use kind cannot be archived out from under them.
	CountTeamsWithKind(ctx context.Context, kindID uint) (int64, error)
}

// RBACMirror reports team membership changes to the auth service — the single
// writer of RBAC state — which derives the team-scope assignment
// (replace-at-scope, owner-floor guarded). The live implementation enqueues
// auth-sync outbox events; tests pass a stub.
//
// Mirrors organization.RBACMirror deliberately: same contract, same failure
// semantics, so the two membership paths behave alike.
type RBACMirror interface {
	MirrorTeamOwner(ctx context.Context, teamID, userID, orgID uint) error
	MirrorTeamRole(ctx context.Context, teamID, userID, orgID uint, roleName string) error
	MirrorTeamMemberRemoval(ctx context.Context, teamID, userID uint) error
	// PurgeScope drops every assignment at a deleted team's scope. Called on
	// delete so a recycled scope id cannot inherit the old team's grants.
	PurgeScope(ctx context.Context, scopeKind string, scopeID uint) error
}

// OrgMembershipReader answers "is this user still in the organization?".
//
// Team membership is a subset of org membership, so both the add and the
// ownership-transfer paths need that answer. The handler checks it too, but
// the invariant belongs on the domain method: a future caller — a job, the
// CLI, an admin tool — that reaches TransferOwnership directly must not be
// able to skip it.
//
// Deliberately primitive in and out so the team package does not depend on the
// organization package. Nil is valid (tests, unwired environments) and the
// service then falls back to the team-roster check alone.
type OrgMembershipReader interface {
	IsOrgMember(ctx context.Context, organizationID, userID uint) (bool, error)
}

// OwnershipTransferrer moves the team-scope owner role atomically.
//
// Ownership deliberately does NOT travel RBACMirror. The owner floor (R8)
// refuses demote-then-promote, and promote-then-demote through the member
// path is worse than it looks: auth's SyncTeamMember leaves a current owner
// untouched and returns SUCCESS, so the demote silently does nothing and the
// two stores drift — core showing one owner, auth holding two. Auth's
// transfer endpoint does both sides in one transaction.
//
// Nil is a valid value: deployments without the RBAC admin client wired fall
// back to refusing transfers rather than performing a half of one.
type OwnershipTransferrer interface {
	// organizationID is the team's organization: auth locks both members'
	// memberships there and refuses a recipient disabled in it.
	TransferTeamOwnership(ctx context.Context, organizationID, teamID, fromUserID, toUserID, grantedBy uint) error
}
