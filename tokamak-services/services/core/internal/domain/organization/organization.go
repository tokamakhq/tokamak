// Package organization owns the singleton Tokamak organization boundary.
package organization

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"tokamak/contract/utils/platformerrors"
)

const (
	PublicIDPrefix                = "org_"
	MemberPublicIDPrefix          = "om_"
	RepositoryPublicIDPrefix      = "orepo_"
	DefaultOrganizationSlug       = "tokamak"
	DefaultOrganizationName       = "Tokamak"
	RoleAdmin                Role = "admin"
	// RoleBillingAdmin may read organization usage and manage spend limits,
	// and nothing else. The one real delegation case an org has: capping
	// spend without handing over members, settings and model config.
	RoleBillingAdmin         Role = "billing_admin"
	RoleMember               Role = "member"
	InstallationSourceImport      = "imported_from_user_link"
	InstallationSourceAdmin       = "admin_connected"
	StatusActive                  = "active"
	StatusUnknown                 = "unknown"
	StatusPermissionLost          = "permission_lost"
	StatusRemoved                 = "removed"
)

type Role string

func (r Role) IsValid() bool {
	return r == RoleAdmin || r == RoleBillingAdmin || r == RoleMember
}

// AtLeastAdmin returns true for the Admin role. It replaces AtLeastManager,
// which existed only to bracket Admin with the retired Manager rank.
func (r Role) AtLeastAdmin() bool {
	return r == RoleAdmin
}

// IsAdmin returns true for the legacy Admin role.
func (r Role) IsAdmin() bool {
	return r == RoleAdmin
}

type Organization struct {
	ID                  uint
	PublicID            string
	Name                string
	Slug                string
	IsDefault           bool
	AllowedEmailDomains []string
	// EnabledFeatures is the per-org feature map (feature key -> enabled).
	// A MISSING key means ENABLED — see features.go for the key catalog,
	// templates, and resolution helpers.
	EnabledFeatures map[string]bool
	// InternalModel is the org's chosen model for server-side "internal"
	// (housekeeping) model calls — e.g. the CLI session summary. It holds a
	// ModelCatalog PublicID (the canonical vendor/model id passed to
	// inference). Empty means "use the platform env default".
	InternalModel string
	// OwnerID is the org's single owner — the principal the platform
	// impersonates to reach this org's internals under the hard-wall, and the
	// user who holds the RBAC org/owner assignment. Nil means the org is
	// ORPHANED (its owner's account was deleted, or it predates migration
	// the schema with no admin to backfill from); the platform can reassign one
	// with SetOrganizationOwner.
	OwnerID *uint
	// IsPersonal marks the personal org D2 auto-provisions for a zero-org user
	// (billing subject contract PP-8). It is the column PP-8
	// asked for so billing never has to pattern-match a slug; the slug's
	// `personal-<intent id>` shape is kept only as belt-and-braces — see
	// IsPersonalOrg. At most one personal org per owner
	// (uq_organizations_personal_owner, PP-4).
	IsPersonal bool
	ArchivedAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// IsArchived reports whether the organization is soft-archived.
func (o *Organization) IsArchived() bool { return o != nil && o.ArchivedAt != nil }

// OrganizationMembershipView pairs an organization with the caller's role in
// it — used by the self-serve org list, which needs both in one response.
type OrganizationMembershipView struct {
	Organization Organization
	Role         Role
}

type Member struct {
	ID             uint
	PublicID       string
	OrganizationID uint
	UserID         uint
	Role           Role
	// DisabledAt is set while the membership is switched off in this
	// organization: the row, role and team places stay,
	// and auth treats the membership as absent. DisabledBy is who did it.
	DisabledAt *time.Time
	DisabledBy *uint
	JoinedAt   time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type Store interface {
	GetDefaultOrganization(ctx context.Context) (*Organization, error)
	// Platform-admin organization management.
	ListOrganizations(ctx context.Context, includeArchived bool) ([]Organization, error)
	ListOrganizationsByEmailDomain(ctx context.Context, domain string) ([]Organization, error)
	GetOrganizationByID(ctx context.Context, id uint) (*Organization, error)
	// GetOrganizationBySlug resolves an org by its UNIQUE slug, returning
	// (nil, nil) when there is none. Backs the personal-org provisioning
	// handshake, whose idempotency key IS the slug (see personal_org.go).
	GetOrganizationBySlug(ctx context.Context, slug string) (*Organization, error)
	// GetOrganizationByPublicID resolves an org by the `org_<16hex>` id every
	// listing hands clients as the stable identifier, returning (nil, nil) when
	// none matches. Routes that take an organization in their path accept this
	// form as well as the numeric internal id, because the public id is what a
	// caller actually holds.
	GetOrganizationByPublicID(ctx context.Context, publicID string) (*Organization, error)
	CreateOrganization(ctx context.Context, org *Organization) error
	UpdateOrganizationName(ctx context.Context, id uint, name string) error
	SetOrganizationArchived(ctx context.Context, id uint, archived bool) error
	GetUserIDByEmail(ctx context.Context, email string) (uint, bool, error)
	// ListAutoJoinDomains returns the organization's verified domains with
	// auto-join on (domain/orgdomain) — the only domains
	// enrollment honours.
	ListAutoJoinDomains(ctx context.Context, organizationID uint) ([]string, error)
	// SetAutoJoinDomains turns auto-join on for exactly the listed verified
	// domains. It changes nothing and returns the offenders when a listed
	// domain is not verified for this organization.
	SetAutoJoinDomains(ctx context.Context, organizationID uint, domains []string) ([]string, error)
	// SetOrganizationInternalModel sets the org's internal/housekeeping model
	// (a ModelCatalog PublicID; empty clears it back to the env default).
	SetOrganizationInternalModel(ctx context.Context, organizationID uint, model string) error
	// SetOrganizationOwner records the org's owner. The RBAC owner grant is a
	// separate write through auth (see OwnershipTransferrer) — this column is
	// core's local answer to "who owns org X".
	SetOrganizationOwner(ctx context.Context, organizationID, ownerUserID uint) error
	// MergeOrganizationFeatures overlays partial onto the org's stored
	// feature map ATOMICALLY (single statement, no read-merge-write) so
	// concurrent partial updates can't overwrite each other.
	MergeOrganizationFeatures(ctx context.Context, organizationID uint, partial map[string]bool) error
	GetMembership(ctx context.Context, organizationID, userID uint) (*Member, error)
	ListOrganizationMembers(ctx context.Context, organizationID uint) ([]Member, error)
	// ListOrganizationsForUser returns the non-archived organizations the
	// given user is a member of, together with their role in each — backs
	// the self-serve org switcher list.
	ListOrganizationsForUser(ctx context.Context, userID uint) ([]OrganizationMembershipView, error)
	UpsertOrganizationMember(ctx context.Context, member *Member) error
	EnrollOrganizationMember(ctx context.Context, member *Member, email string, publish func(context.Context) error) (bool, error)
	RemoveOrganizationMember(ctx context.Context, organizationID, userID uint) error
	// SetMemberDisabled switches the membership off (disabled=true, recording
	// at/by) or back on. It is a conditional write: changed is true only when
	// the row moved from the other state, so concurrent callers cannot both
	// act on one transition.
	SetMemberDisabled(ctx context.Context, organizationID, userID uint, disabled bool, by *uint, at time.Time) (changed bool, err error)
	// LockMemberMutation runs inside the People action's transaction: it sets
	// lock_timeout / statement_timeout, locks the organization row FOR NO KEY
	// UPDATE (its owner_id cannot change until commit) and the caller's and target's
	// roster rows FOR UPDATE in user_id order, and returns what it read.
	LockMemberMutation(ctx context.Context, organizationID, callerID, userID uint) (*MemberMutationRows, error)
	// UndoMemberDisable re-enables the membership only if it is still
	// disabled at exactly `at` (the instant the refused disable wrote).
	UndoMemberDisable(ctx context.Context, organizationID, userID uint, at time.Time) (bool, error)
	// ListMemberTeams returns each user's non-archived team places in the org,
	// keyed by user id, from one team_members ⋈ teams read.
	ListMemberTeams(ctx context.Context, organizationID uint) (map[uint][]MemberTeam, error)
	ListUsersByEmailDomains(ctx context.Context, domains []string) ([]UserEmail, error)
}

type UserEmail struct {
	UserID uint
	Email  string
}

// RBACMirror reports org membership changes to the auth service — the
// single writer of RBAC state — which derives the org-scope assignment
// (replace-at-scope, owner-floor guarded). The live implementation enqueues
// auth-sync outbox events (infra/auth.OutboxSyncAdapter); tests pass a stub.
type RBACMirror interface {
	MirrorOrgRole(ctx context.Context, orgID, userID uint, roleName string) error
	MirrorOrgRoleRemoval(ctx context.Context, orgID, userID uint) error
	// MirrorOrgMemberState reports a per-organization disable/re-enable as a
	// STATE fact: it carries no role, and auth never replaces the role from
	// it.
	MirrorOrgMemberState(ctx context.Context, orgID, userID uint, disabled bool) error
}

// TeamMembershipPurger drops a departing member from every team in the org.
//
// Team membership is a strict SUBSET of org membership — the teams handler
// enforces that on the way in, refusing to add anyone who is not on the org
// roster. Removal has to enforce the same invariant on the way out, or a user
// removed from the organization keeps their team roster rows and, worse, their
// team-scope RBAC grants: they would still hold team.admin on a team inside an
// org they no longer belong to.
//
// Nil is valid (tests, environments without the teams service wired); the
// organization service then skips the cascade rather than failing the removal.
type TeamMembershipPurger interface {
	RemoveUserFromAllTeams(ctx context.Context, organizationID, userID uint) error
}

// OwnershipTransferrer moves the org-scope RBAC owner role from one user to
// another. It exists as its own port because the owner floor (R8) forbids the
// obvious two-step: demoting the incumbent first orphans the scope, and
// promoting first through the membership outbox leaves a window with two
// owners that a failed second event never closes. Auth's transfer-ownership
// endpoint does both sides in ONE transaction, promoting before demoting, so
// the floor is never violated and no partial state can persist.
//
// Optional; nil falls back to a mirror-only promotion (the new owner is
// granted, the incumbent keeps admin standing) so single-store test
// environments still work.
type OwnershipTransferrer interface {
	TransferOrgOwnership(ctx context.Context, orgID, fromUserID, toUserID, grantedBy uint) error
}

// OrgSync reports organization lifecycle changes (create/rename/archive) to
// the auth service's tenancy mirror so a new org is immediately switchable.
// Membership changes travel through RBACMirror — one channel per fact.
// Optional; nil disables sync (tests / single-store environments). The live
// implementation enqueues auth-sync outbox events.
type OrgSync interface {
	SyncOrganization(ctx context.Context, org *Organization) error
}

// OrgLifecycle reports EXPLICIT org lifecycle facts — archived, unarchived,
// deleted, merged — as their own events, separately from the OrgSync upsert
// that carries the resulting row.
//
// Why both: OrgSync's upsert is a STATE SNAPSHOT ("here is the org row as it
// now stands"), and a consumer that stores money cannot derive a transition
// from a snapshot. It certainly cannot derive a deletion from the ABSENCE of
// a snapshot, nor from the scope.purge that RBAC cleanup emits — that event
// is an instruction to auth with no ordering guarantee relative to the org
// row (billing subject contract BS-18 / open question Q5).
//
// Optional; nil disables lifecycle emission (tests, single-store setups). The
// live implementation enqueues auth-sync outbox events.
type OrgLifecycle interface {
	// OrgArchived / OrgUnarchived report the reversible transitions. Both are
	// emitted AFTER the row is written and re-read, so `org` is the state the
	// fact asserts.
	OrgArchived(ctx context.Context, org *Organization, actor string) error
	OrgUnarchived(ctx context.Context, org *Organization, actor string) error
	// OrgDeleted reports the terminal deletion fact (BS-7: the identifier is
	// tombstoned permanently and may never be re-issued).
	OrgDeleted(ctx context.Context, org *Organization, actor string) error
	// OrgMerged reports the terminal merge fact. `from` is the absorbed
	// (losing) org, `into` is the survivor — BS-9 forbids rekeying any
	// financial row, so both sides travel explicitly.
	OrgMerged(ctx context.Context, from, into *Organization, actor string) error
}

// BillingLifecycleEmitter reports organization lifecycle facts to the billing
// service's outbox (A0 BS-16).
//
// It is a THIRD channel alongside OrgSync and RBACMirror rather than a reuse of
// either, and the reason is the consumer rather than tidiness. OrgSync reports
// to auth's tenancy mirror, whose events carry no ordering version and whose
// rows are prunable once delivered; a financial consumer needs the monotone
// per-subject version of BS-11a (without it, at-least-once redelivery of an old
// org.created resurrects a deleted subject) and retention that outlasts the
// disaster-replay window. Bolting billing's needs onto auth's channel would give
// every auth event a version it has no use for, or make the version nullable —
// and a nullable ordering key is not an ordering key.
//
// Optional; nil disables emission (tests, and any environment that has not
// installed the billing outbox).
type BillingLifecycleEmitter interface {
	// OrgCreated is emitted after the org row is durable. isPersonal marks a D2
	// auto-provisioned personal org, whose enrolment path differs from a real
	// organization's.
	OrgCreated(ctx context.Context, publicID string, createdAt time.Time, createdBy string, isPersonal bool) error

	// OrgRenamed carries display metadata only and never touches the key (BS-13).
	OrgRenamed(ctx context.Context, publicID, name, slug string) error

	// OrgArchived and OrgUnarchived move the subject between ARCHIVED and ACTIVE.
	// Archived refuses new admissions while keeping balances readable.
	OrgArchived(ctx context.Context, publicID string, archivedAt time.Time, actor string) error
	OrgUnarchived(ctx context.Context, publicID, actor string) error
}

// UnitOfWork runs a function in one database transaction.
//
// The org service needs it for exactly one reason: a lifecycle fact must commit
// WITH the org write that caused it. Without that, a crash between the two loses
// the fact permanently — core keeps no other journal of org changes — so billing
// would never learn that an org was archived and would keep admitting its
// requests. Optional; nil runs the writes as before, without atomicity.
type UnitOfWork interface {
	Within(ctx context.Context, fn func(ctx context.Context) error) error
}

type Service struct {
	store           Store
	permissionStore PermissionStore
	rbacMirror      RBACMirror              // optional; nil disables mirroring
	orgSync         OrgSync                 // optional; nil disables auth mirror sync
	orgLifecycle    OrgLifecycle            // optional; nil disables auth lifecycle facts
	ownership       OwnershipTransferrer    // optional; nil falls back to mirror-only promotion
	teamPurger      TeamMembershipPurger    // optional; nil disables the team cascade
	billingEmitter  BillingLifecycleEmitter // optional; nil disables billing emission
	uow             UnitOfWork              // optional; nil disables atomic emission
	memberSync      MemberSync              // optional; People actions' outbox facts + delivery
	memberUOW       UnitOfWork              // optional; People actions' transaction (set with memberSync)
}

func NewService(store Store, permissionStore PermissionStore) *Service {
	return &Service{store: store, permissionStore: permissionStore}
}

// SetRBACMirror wires the centralized RBAC mirror onto an existing
// service. Done outside the constructor so the Wire DI graph can
// instantiate organization.Service before rbac.Service (otherwise
// rbac.Service would need to depend on organization.Service for the
// initial GetDefaultOrganization read, which creates a cycle).
func (s *Service) SetRBACMirror(m RBACMirror) {
	if s != nil {
		s.rbacMirror = m
	}
}

// SetTeamMembershipPurger wires the team cascade. Set outside the constructor
// for the same reason as the RBAC mirror: team.Service is built after
// organization.Service in the Wire graph, and making the dependency a
// constructor argument would create a cycle.
func (s *Service) SetTeamMembershipPurger(p TeamMembershipPurger) {
	if s != nil {
		s.teamPurger = p
	}
}

// SetOrgSync wires the auth-mirror sync client onto an existing service
// (outside the constructor for the same DI-ordering reason as SetRBACMirror).
func (s *Service) SetOrgSync(o OrgSync) {
	if s != nil {
		s.orgSync = o
	}
}

// SetOrgLifecycle wires the lifecycle-fact emitter (same DI-ordering reason as
// SetRBACMirror).
func (s *Service) SetOrgLifecycle(l OrgLifecycle) {
	if s != nil {
		s.orgLifecycle = l
	}
}

// SetOwnershipTransferrer wires the atomic org-ownership transfer (auth's
// transfer-ownership endpoint) onto an existing service.
func (s *Service) SetOwnershipTransferrer(t OwnershipTransferrer) {
	if s != nil {
		s.ownership = t
	}
}

// SetBillingLifecycle wires the billing outbox emitter and the transaction
// boundary it needs. Both or neither: an emitter without a unit of work would
// append lifecycle facts that can commit independently of their cause, which is
// the exact failure the outbox pattern exists to prevent.
func (s *Service) SetBillingLifecycle(e BillingLifecycleEmitter, uow UnitOfWork) {
	if s == nil {
		return
	}
	if e == nil || uow == nil {
		return
	}
	s.billingEmitter = e
	s.uow = uow
}

// withinTx runs fn in a transaction when one is available, and directly
// otherwise.
//
// Falling back to a direct call is what keeps every environment that has not
// installed the billing outbox working unchanged. It is safe because the fallback
// only ever happens when there is no emitter either: SetBillingLifecycle refuses
// to install one without the other.
func (s *Service) withinTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if s == nil || s.uow == nil {
		return fn(ctx)
	}
	return s.uow.Within(ctx, fn)
}

// emitBillingLifecycle runs fn against the emitter, or does nothing when billing
// emission is not installed.
func (s *Service) emitBillingLifecycle(ctx context.Context, fn func(e BillingLifecycleEmitter) error) error {
	if s == nil || s.billingEmitter == nil {
		return nil
	}
	return fn(s.billingEmitter)
}

func NewPublicID(prefix string) string {
	return prefix + strings.ReplaceAll(uuid.New().String(), "-", "")[:16]
}

func (s *Service) GetDefaultOrganization(ctx context.Context) (*Organization, error) {
	return s.store.GetDefaultOrganization(ctx)
}

// FindUserIDByEmail resolves an address to a user id. The bool is false when
// nobody holds that address.
//
// Exposed so callers can answer "is this person already in the org?" with two
// indexed lookups instead of walking the roster and fetching each member's
// account — which is O(roster) sequential round trips on a path an admin hits
// every time they invite somebody.
func (s *Service) FindUserIDByEmail(ctx context.Context, email string) (uint, bool, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return 0, false, nil
	}
	return s.store.GetUserIDByEmail(ctx, email)
}

func (s *Service) GetMembership(ctx context.Context, organizationID, userID uint) (*Member, error) {
	return s.store.GetMembership(ctx, organizationID, userID)
}

// IsOrgMember reports whether the user is on the organization's roster and
// not disabled there: a disabled membership is no membership, so a
// disabled member cannot receive a team's ownership. Satisfies
// team.OrgMembershipReader, which is deliberately primitive so the team
// package need not import this one.
func (s *Service) IsOrgMember(ctx context.Context, organizationID, userID uint) (bool, error) {
	member, err := s.store.GetMembership(ctx, organizationID, userID)
	if err != nil {
		return false, err
	}
	return member != nil && member.DisabledAt == nil, nil
}

func (s *Service) RequireOrgMember(ctx context.Context, userID uint) (*Member, error) {
	org, err := s.GetDefaultOrganization(ctx)
	if err != nil {
		return nil, err
	}
	member, err := s.store.GetMembership(ctx, org.ID, userID)
	if err != nil {
		return nil, err
	}
	if member == nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeForbidden,
			"organization membership is required",
			nil,
			"9cf7b8c1-3b44-4f8c-9aa6-c605f35c22b8")
	}
	return member, nil
}

func (s *Service) RequireOrgAdmin(ctx context.Context, userID uint) (*Member, error) {
	member, err := s.RequireOrgMember(ctx, userID)
	if err != nil {
		return nil, err
	}
	if member.Role != RoleAdmin {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeForbidden,
			"organization admin access is required",
			nil,
			"0bd5830f-9c8f-4d1c-b965-fbe3181fd9a1")
	}
	return member, nil
}

// GetPlatformRole resolves the user's effective platform role.
// isPlatformAdmin: treat platform superadmin (passed from the caller) as Admin.
// isAPIKey: API-key principals always collapse to Member regardless of issuer role.
func (s *Service) GetPlatformRole(ctx context.Context, userID uint, isPlatformAdmin bool, isAPIKey bool) (Role, error) {
	if isAPIKey {
		return RoleMember, nil
	}
	if isPlatformAdmin {
		return RoleAdmin, nil
	}
	org, err := s.GetDefaultOrganization(ctx)
	if err != nil {
		return RoleMember, err
	}
	return s.resolveMemberRole(ctx, org.ID, userID)
}

func (s *Service) resolveMemberRole(ctx context.Context, orgID uint, userID uint) (Role, error) {
	member, err := s.store.GetMembership(ctx, orgID, userID)
	if err != nil {
		return RoleMember, err
	}
	if member == nil {
		return RoleMember, nil
	}
	return member.Role, nil
}

// ListPlatformPermissions returns the flat permission list for a user's
// effective platform role.
func (s *Service) ListPlatformPermissions(ctx context.Context, userID uint, isPlatformAdmin bool, isAPIKey bool) ([]string, error) {
	_, perms, err := s.GetPlatformRoleAndPermissions(ctx, userID, isPlatformAdmin, isAPIKey)
	return perms, err
}

// GetPlatformRoleAndPermissions resolves the user's effective role and
// permission list in a single pass — one default-org lookup, one membership
// lookup, one permission lookup.
func (s *Service) GetPlatformRoleAndPermissions(ctx context.Context, userID uint, isPlatformAdmin bool, isAPIKey bool) (Role, []string, error) {
	if isAPIKey {
		return RoleMember, MemberPermissionSet(), nil
	}
	if isPlatformAdmin {
		role := RoleAdmin
		if s.permissionStore == nil {
			return role, fallbackPermissionsForRole(role), nil
		}
		org, err := s.GetDefaultOrganization(ctx)
		if err != nil {
			return role, nil, err
		}
		perms, err := s.permissionStore.ListPermissionsForRole(ctx, org.ID, role)
		if err != nil {
			return role, nil, err
		}
		if len(perms) == 0 {
			return role, fallbackPermissionsForRole(role), nil
		}
		return role, perms, nil
	}
	org, err := s.GetDefaultOrganization(ctx)
	if err != nil {
		return RoleMember, nil, err
	}
	role, err := s.resolveMemberRole(ctx, org.ID, userID)
	if err != nil {
		return RoleMember, nil, err
	}
	if s.permissionStore == nil {
		return role, fallbackPermissionsForRole(role), nil
	}
	perms, err := s.permissionStore.ListPermissionsForRole(ctx, org.ID, role)
	if err != nil {
		return role, nil, err
	}
	if len(perms) == 0 {
		return role, fallbackPermissionsForRole(role), nil
	}
	return role, perms, nil
}

// HasPlatformPermission is the single resolver used by RequirePlatformPermission.
func (s *Service) HasPlatformPermission(ctx context.Context, userID uint, permission string, isPlatformAdmin bool, isAPIKey bool) (bool, error) {
	permission = NormalizePermissionName(permission)
	if permission == "" {
		return false, nil
	}
	perms, err := s.ListPlatformPermissions(ctx, userID, isPlatformAdmin, isAPIKey)
	if err != nil {
		return false, err
	}
	for _, p := range perms {
		if p == permission {
			return true, nil
		}
	}
	return false, nil
}

// GetPlatformRoleAndPermissionsForOrg resolves the user's effective role and
// permission list for an EXPLICIT organizationID, rather than the caller's
// default/active org — for routes that carry the target org in the URL path
// (e.g. /v1/organization/:id/teams) instead of relying on ambient org
// context. Deliberately self-contained (does not share implementation with
// GetPlatformRoleAndPermissions) so this addition cannot alter that
// existing method's behavior.
func (s *Service) GetPlatformRoleAndPermissionsForOrg(ctx context.Context, organizationID, userID uint, isPlatformAdmin bool, isAPIKey bool) (Role, []string, error) {
	if isAPIKey {
		return RoleMember, MemberPermissionSet(), nil
	}
	role := RoleAdmin
	if !isPlatformAdmin {
		r, err := s.resolveMemberRole(ctx, organizationID, userID)
		if err != nil {
			return RoleMember, nil, err
		}
		role = r
	}
	if s.permissionStore == nil {
		return role, fallbackPermissionsForRole(role), nil
	}
	perms, err := s.permissionStore.ListPermissionsForRole(ctx, organizationID, role)
	if err != nil {
		return role, nil, err
	}
	if len(perms) == 0 {
		return role, fallbackPermissionsForRole(role), nil
	}
	return role, perms, nil
}

// HasPlatformPermissionForOrg is HasPlatformPermission scoped to an explicit
// organizationID — the counterpart GetPlatformRoleAndPermissionsForOrg is to
// GetPlatformRoleAndPermissions. Also deliberately self-contained.
func (s *Service) HasPlatformPermissionForOrg(ctx context.Context, organizationID, userID uint, permission string, isPlatformAdmin bool, isAPIKey bool) (bool, error) {
	permission = NormalizePermissionName(permission)
	if permission == "" {
		return false, nil
	}
	_, perms, err := s.GetPlatformRoleAndPermissionsForOrg(ctx, organizationID, userID, isPlatformAdmin, isAPIKey)
	if err != nil {
		return false, err
	}
	for _, p := range perms {
		if p == permission {
			return true, nil
		}
	}
	return false, nil
}

// Hard-coded permission lists that mirror the seed in the schema. Used
// when the permission store is unavailable or returns an empty result (e.g.
// during a partial migration). Treat as read-only.
var (
	memberFallbackPerms = []string{PermOrgView}

	// Formerly managerFallbackPerms. The Manager rank is retired;
	// these permissions were never Manager-specific — Admin is layered on
	// them, which is the only reason the list still exists.
	memberPlusRosterPerms = append(append([]string{}, memberFallbackPerms...),
		PermMembersInvite, PermMembersView,
	)

	// Billing Admin is NOT layered on member: it is a sideways role, not a
	// rank. It sees spend and caps it, and holds nothing else — deliberately
	// not PermOrgView, which is the platform organization list.
	billingAdminFallbackPerms = []string{
		PermOrgBillingView, PermOrgBillingManage, PermOrgUsageLimitsManage,
	}

	adminFallbackPerms = append(append([]string{}, memberPlusRosterPerms...),
		PermMembersManageRoles,
		PermAdminUsers, PermAdminInvites, PermAdminWorkspace, PermAdminModels,
		PermAdminSettings, PermAdminFlags,
	)
)

func fallbackPermissionsForRole(role Role) []string {
	switch role {
	case RoleAdmin:
		return adminFallbackPerms
	case RoleBillingAdmin:
		return billingAdminFallbackPerms
	default:
		return memberFallbackPerms
	}
}

// EmailDomainAllowed reports whether email's domain matches one of the
// organization's configured allow-listed domains. Matching is case-insensitive
// and requires an exact domain suffix after '@'.
func EmailDomainAllowed(email string, domains []string) bool {
	if email == "" || len(domains) == 0 {
		return false
	}
	email = strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndex(email, "@")
	if at <= 0 || at == len(email)-1 || strings.Count(email, "@") != 1 {
		return false
	}
	userDomain := email[at+1:]
	for _, d := range domains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d != "" && d == userDomain {
			return true
		}
	}
	return false
}

// AutoEnrollIfAllowed inserts a default-role member row for userID when the
// email's domain is in the org's allowed list. Returns (enrolled, err). Safe
// to call when the user is already a member — it becomes a no-op.
func (s *Service) AutoEnrollIfAllowed(ctx context.Context, userID uint, email string) (bool, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	local, domain, valid := strings.Cut(email, "@")
	if userID == 0 || !valid || local == "" || domain == "" || strings.Contains(domain, "@") {
		return false, nil
	}
	orgs, err := s.store.ListOrganizationsByEmailDomain(ctx, domain)
	if err != nil {
		return false, err
	}
	enrolled := false
	for _, org := range orgs {
		// The store returned only organizations holding domain as a verified
		// auto-join domain; EnrollOrganizationMember re-checks that under lock.
		if org.IsArchived() || IsPersonalOrg(&org) {
			continue
		}
		member := &Member{PublicID: NewPublicID(MemberPublicIDPrefix), OrganizationID: org.ID, UserID: userID, Role: RoleMember, JoinedAt: time.Now()}
		inserted, err := s.store.EnrollOrganizationMember(ctx, member, email, func(txCtx context.Context) error {
			return s.mirrorRole(txCtx, org.ID, userID, string(RoleMember))
		})
		if err != nil {
			return enrolled, err
		}
		enrolled = enrolled || inserted
	}
	return enrolled, nil
}

// GetAllowedEmailDomainsForOrg returns the organization's auto-join domains:
// its verified domains with auto-join on (orgID==0 -> default org).
func (s *Service) GetAllowedEmailDomainsForOrg(ctx context.Context, orgID uint) ([]string, error) {
	org, err := s.resolveOrgOrDefault(ctx, orgID)
	if err != nil {
		return nil, err
	}
	return s.store.ListAutoJoinDomains(ctx, org.ID)
}

// UpdateAllowedEmailDomainsForOrg sets which of the organization's verified
// domains auto-join (orgID==0 -> default org). A domain the organization has
// not verified is refused: claiming one goes through domain verification
// (/v1/admin/active-org/domains), never through this list.
func (s *Service) UpdateAllowedEmailDomainsForOrg(ctx context.Context, orgID uint, domains []string) ([]string, error) {
	normalized, err := s.normalizeDomains(ctx, domains)
	if err != nil {
		return nil, err
	}
	org, err := s.resolveOrgOrDefault(ctx, orgID)
	if err != nil {
		return nil, err
	}
	notVerified, err := s.store.SetAutoJoinDomains(ctx, org.ID, normalized)
	if err != nil {
		return nil, err
	}
	if len(notVerified) > 0 {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeValidation,
			"verify these domains before enabling auto-join: "+strings.Join(notVerified, ", "),
			nil,
			"4f6b1d2e-8a37-4c95-b0e1-6d3a9f2c7b58")
	}
	return normalized, nil
}

// normalizeDomains lower-cases, trims, de-duplicates, and validates a domain
// allow-list (rejecting entries containing '@' or spaces).
func (s *Service) normalizeDomains(ctx context.Context, domains []string) ([]string, error) {
	normalized := make([]string, 0, len(domains))
	seen := make(map[string]struct{}, len(domains))
	for _, d := range domains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" {
			continue
		}
		if strings.Contains(d, "@") || strings.Contains(d, " ") {
			return nil, platformerrors.NewError(ctx,
				platformerrors.LayerDomain,
				platformerrors.ErrorTypeValidation,
				"invalid domain: "+d,
				nil,
				"c1c6c3b1-4f98-4b7e-9dfb-9a3b7a9d5c11")
		}
		if _, ok := seen[d]; ok {
			continue
		}
		seen[d] = struct{}{}
		normalized = append(normalized, d)
	}
	return normalized, nil
}

// resolveOrgOrDefault returns the org by id, falling back to the default org
// when orgID is zero (no active org pinned — single-org / preview installs).
func (s *Service) resolveOrgOrDefault(ctx context.Context, orgID uint) (*Organization, error) {
	if orgID == 0 {
		return s.GetDefaultOrganization(ctx)
	}
	org, err := s.store.GetOrganizationByID(ctx, orgID)
	if err != nil {
		return nil, err
	}
	// The store reports "no such org" as (nil, nil) — that is its contract, and
	// callers that want the absent case handle it themselves. Every caller of
	// THIS helper immediately dereferences the org, so a nil here panics the
	// request goroutine (net/http recovers per-connection; the client sees the
	// gateway's 502). Convert it to a NotFound the handlers can map to a 404.
	if org == nil {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeNotFound,
			"organization not found",
			nil,
			"3f9d2c81-6b4e-4a17-9d5c-8e2f14b7a063")
	}
	return org, nil
}

// BackfillMembersFromAllowedDomains enrolls every existing user whose email
// domain matches the allow-list. Returns the number of new member rows
// created.
func (s *Service) BackfillMembersFromAllowedDomains(ctx context.Context) (int, error) {
	return s.BackfillMembersForOrg(ctx, 0)
}

// BackfillMembersForOrg enrolls every existing user whose email domain matches
// the given organization's allow-list (orgID==0 -> default org). Returns the
// number of new member rows created.
func (s *Service) BackfillMembersForOrg(ctx context.Context, orgID uint) (int, error) {
	org, err := s.resolveOrgOrDefault(ctx, orgID)
	if err != nil {
		return 0, err
	}
	domains, err := s.store.ListAutoJoinDomains(ctx, org.ID)
	if err != nil {
		return 0, err
	}
	if len(domains) == 0 {
		return 0, nil
	}
	users, err := s.store.ListUsersByEmailDomains(ctx, domains)
	if err != nil {
		return 0, err
	}
	created := 0
	for _, u := range users {
		existing, err := s.store.GetMembership(ctx, org.ID, u.UserID)
		if err != nil {
			return created, err
		}
		if existing != nil {
			continue
		}
		member := &Member{
			PublicID:       NewPublicID(MemberPublicIDPrefix),
			OrganizationID: org.ID,
			UserID:         u.UserID,
			Role:           RoleMember,
			JoinedAt:       time.Now(),
		}
		if err := s.store.UpsertOrganizationMember(ctx, member); err != nil {
			return created, err
		}
		_ = s.mirrorRole(ctx, org.ID, u.UserID, string(RoleMember)) // best-effort RBAC mirror; the membership row is already committed
		created++
	}
	return created, nil
}

// ListMembersForOrg lists the members of the given organization (orgID==0 ->
// default org).
func (s *Service) ListMembersForOrg(ctx context.Context, orgID uint) ([]Member, error) {
	org, err := s.resolveOrgOrDefault(ctx, orgID)
	if err != nil {
		return nil, err
	}
	return s.store.ListOrganizationMembers(ctx, org.ID)
}

// UpsertMemberForOrgID upserts a membership for the given organization (orgID==0
// -> default org), mirroring RBAC and syncing the auth store via
// upsertMemberForOrg.
func (s *Service) UpsertMemberForOrgID(ctx context.Context, orgID, userID uint, role Role) (*Member, error) {
	org, err := s.resolveOrgOrDefault(ctx, orgID)
	if err != nil {
		return nil, err
	}
	// The owner's row is not editable here. Demoting it would leave core's
	// owner_id and the RBAC owner grant pointing at someone the roster calls a
	// member — and auth's owner floor would refuse the RBAC half anyway, so the
	// two stores would drift. Ownership moves through
	// POST /v1/admin/organizations/:id/owner, which does both sides together.
	// The frontend hides the control; this is what makes that non-negotiable.
	if err := s.refuseOwnerRowMutation(ctx, org, userID, "the organization owner's role cannot be changed here; transfer ownership instead"); err != nil {
		return nil, err
	}
	return s.upsertMemberForOrg(ctx, org.ID, userID, role, string(role))
}

// refuseOwnerRowMutation blocks an org-scoped membership write that targets the
// org's recorded owner.
func (s *Service) refuseOwnerRowMutation(ctx context.Context, org *Organization, userID uint, msg string) error {
	if org == nil || org.OwnerID == nil || *org.OwnerID != userID {
		return nil
	}
	return platformerrors.NewError(ctx,
		platformerrors.LayerDomain,
		platformerrors.ErrorTypeValidation,
		msg,
		nil,
		"8d3f5a27-6b19-4c40-9e28-5a7f1b3c6d92")
}

// upsertMemberForOrg upserts a membership for a specific org, mirrors the given
// RBAC role to the centralized RBAC store (rolling back the legacy write on
// failure so the two can't drift), and syncs the membership to the auth mirror
// so the gateway authorizes the member and the org appears in their switcher.
//
// rbacRoleName may differ from the membership role: organization_members.role
// is constrained to admin/manager/member, but the first principal of a new org
// must hold the RBAC owner role to satisfy the owner-floor invariant — so
// AddOrganizationAdmin records membership "admin" while mirroring RBAC "owner".
// upsertMemberRoster writes ONLY the roster row, mirroring nothing. It exists
// for the ownership hand-over, where auth's transfer-ownership endpoint is the
// authority for the RBAC half: a membership mirror there is an asynchronous
// replace-at-scope that lands after the synchronous transfer and overwrites
// the owner grant it just made. Every other caller wants upsertMemberForOrg.
func (s *Service) upsertMemberRoster(ctx context.Context, orgID, userID uint, role Role) (*Member, error) {
	if userID == 0 {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeValidation,
			"user_id is required",
			nil,
			"4f7b2c19-8d05-4e63-9a1f-3c8b7d20e654")
	}
	if !role.IsValid() {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeValidation,
			"invalid organization role",
			nil,
			"5a8c3d20-9e16-4f74-8b2c-4d9e8f31a765")
	}
	member := &Member{
		PublicID:       NewPublicID(MemberPublicIDPrefix),
		OrganizationID: orgID,
		UserID:         userID,
		Role:           role,
		JoinedAt:       time.Now(),
	}
	if err := s.store.UpsertOrganizationMember(ctx, member); err != nil {
		return nil, err
	}
	return member, nil
}

func (s *Service) upsertMemberForOrg(ctx context.Context, orgID, userID uint, role Role, rbacRoleName string) (*Member, error) {
	if userID == 0 {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeValidation,
			"user_id is required",
			nil,
			"1a83e2d1-44a3-4636-a5a5-3db0d918807f")
	}
	if !role.IsValid() {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeValidation,
			"invalid organization role",
			nil,
			"2d9e6174-5108-4b65-b02d-e58c7b44f8f3")
	}

	member := &Member{
		PublicID:       NewPublicID(MemberPublicIDPrefix),
		OrganizationID: orgID,
		UserID:         userID,
		Role:           role,
		JoinedAt:       time.Now(),
	}
	if err := s.store.UpsertOrganizationMember(ctx, member); err != nil {
		return nil, err
	}
	if err := s.mirrorRole(ctx, orgID, userID, rbacRoleName); err != nil {
		// The mirror is an outbox enqueue — it only fails on a database
		// problem. Roll back the roster row so "member visible in core but
		// never granted in auth" can't happen.
		log.Warn().
			Err(err).
			Uint("org_id", orgID).
			Uint("user_id", userID).
			Str("role", rbacRoleName).
			Msg("[organization-service] auth-sync enqueue failed on UpsertOrganizationMember — rolling back roster write")
		if rbErr := s.store.RemoveOrganizationMember(ctx, orgID, userID); rbErr != nil {
			log.Error().
				Err(rbErr).
				Uint("org_id", orgID).
				Uint("user_id", userID).
				Msg("[organization-service] roster rollback failed after enqueue error — organization_members may be ahead of auth; the outbox reconciles on retry")
		}
		return nil, fmt.Errorf("mirror org role: %w", err)
	}
	return s.store.GetMembership(ctx, orgID, userID)
}

// RemoveMemberForOrg removes a membership from the given organization (orgID==0
// -> default org) and mirrors the RBAC removal.
func (s *Service) RemoveMemberForOrg(ctx context.Context, orgID, userID uint) error {
	if userID == 0 {
		return platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeValidation,
			"user_id is required",
			nil,
			"43bd6d7c-06ce-4857-a798-f5ebaa2be410")
	}
	org, err := s.resolveOrgOrDefault(ctx, orgID)
	if err != nil {
		return err
	}
	// Removing the owner from the roster would orphan the org in core while
	// auth still records the owner grant. Transfer ownership first.
	if err := s.refuseOwnerRowMutation(ctx, org, userID, "the organization owner cannot be removed; transfer ownership first"); err != nil {
		return err
	}
	// Capture the roster row first: if the auth-sync enqueue below fails the
	// removal is restored, so core's roster can't run ahead of auth's grants
	// (the same compensation upsertMemberForOrg applies in the other
	// direction).
	prior, err := s.store.GetMembership(ctx, org.ID, userID)
	if err != nil {
		prior = nil
	}
	// Team memberships go BEFORE the org roster row. Team membership is a
	// subset of org membership, so the subset must shrink first — if this
	// fails, the caller still holds org membership and the state is
	// consistent and retryable. Removing the org row first and then failing
	// here would strand team rows (and team-scope grants) belonging to
	// somebody no longer in the organization.
	if err := s.purgeTeamMemberships(ctx, org.ID, userID); err != nil {
		return err
	}
	if err := s.store.RemoveOrganizationMember(ctx, org.ID, userID); err != nil {
		return err
	}
	if err := s.mirrorRoleRemoval(ctx, org.ID, userID); err != nil {
		log.Warn().
			Err(err).
			Uint("org_id", org.ID).
			Uint("user_id", userID).
			Msg("[organization-service] auth-sync enqueue failed on RemoveOrganizationMember — restoring roster row")
		if prior != nil {
			if rbErr := s.store.UpsertOrganizationMember(ctx, prior); rbErr != nil {
				log.Error().
					Err(rbErr).
					Uint("org_id", org.ID).
					Uint("user_id", userID).
					Msg("[organization-service] roster restore failed after enqueue error — member removed in core but auth keeps the grant; re-add and re-remove the member to reconcile")
			}
		}
		return fmt.Errorf("mirror org role removal: %w", err)
	}
	return nil
}

// mirrorRole reports an org-role write to the auth service (via the
// auth-sync outbox). Returns nil when the mirror is unwired (tests /
// disabled environments). The enqueue is required, not best-effort: callers
// (upsertMemberForOrg above) roll back the roster write on error so the
// roster can't run ahead of auth's grants.
func (s *Service) mirrorRole(ctx context.Context, orgID, userID uint, roleName string) error {
	if s == nil || s.rbacMirror == nil {
		return nil
	}
	return s.rbacMirror.MirrorOrgRole(ctx, orgID, userID, roleName)
}

// purgeTeamMemberships drops the user from every team in the org. A nil purger
// (unwired) is a no-op, matching how the RBAC mirror degrades.
func (s *Service) purgeTeamMemberships(ctx context.Context, orgID, userID uint) error {
	if s == nil || s.teamPurger == nil {
		return nil
	}
	return s.teamPurger.RemoveUserFromAllTeams(ctx, orgID, userID)
}

// mirrorRoleRemoval is the removal counterpart.
func (s *Service) mirrorRoleRemoval(ctx context.Context, orgID, userID uint) error {
	if s == nil || s.rbacMirror == nil {
		return nil
	}
	return s.rbacMirror.MirrorOrgRoleRemoval(ctx, orgID, userID)
}

// syncOrganization reports an org lifecycle change to the auth tenancy
// mirror. No-op when sync is unwired.
func (s *Service) syncOrganization(ctx context.Context, org *Organization) error {
	if s == nil || s.orgSync == nil {
		return nil
	}
	return s.orgSync.SyncOrganization(ctx, org)
}

// IsPublicID reports whether raw carries the organization public-id prefix.
// It is a shape test, not a validity test: a caller that passes "org_x" gets a
// lookup that finds nothing, which is the honest answer.
func IsPublicID(raw string) bool {
	return strings.HasPrefix(raw, PublicIDPrefix)
}
