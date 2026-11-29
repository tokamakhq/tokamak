package organization

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/contract/utils/platformerrors"
)

// Member administration from an organization's own People settings.
//
// The gateway admits these writes at org.admin, so the caller is the owner or
// an admin of the active organization (a platform operator reaches here only by
// impersonating the owner, and then acts AS the owner). Inside that, who may
// act on whom is decided by ONE function, authorizeMemberMutation, used by role
// change, disable, enable and remove alike:
//
//	actor \ target   owner              admin                 billing admin / member
//	owner            refused (transfer) change, disable, ...  change, disable, ...
//	admin            refused            refused (owner_required) change (not to admin), disable, ...
//
// and nobody acts on themselves from here (leaving is a separate action).
// The customer app greys out the same rows from the same table
// (tokamak-web people-model.ts); this is what makes it binding.

// Member mutation refusal codes. They travel as the response "code" so the UI
// can tell an authority refusal from a validation error.
const (
	// MemberMutationOwnerRequired: the target is an admin, or the new role is
	// admin, and the caller is not the organization's owner.
	MemberMutationOwnerRequired = "owner_required"
	// MemberMutationSelf: the caller targeted their own membership.
	MemberMutationSelf = "self_member_mutation"
	// MemberMutationAdminRequired: the caller is neither the owner nor an
	// enabled admin of the organization. The gateway's org.admin gate refuses
	// these first; this is the domain's own floor behind it.
	MemberMutationAdminRequired = "org_admin_required"
)

// MemberMutationDenied is the 403 refusal authorizeMemberMutation returns.
type MemberMutationDenied struct {
	Code    string
	Message string
}

func (e *MemberMutationDenied) Error() string { return e.Code + ": " + e.Message }

// IsMemberMutationDenied unwraps a MemberMutationDenied.
func IsMemberMutationDenied(err error) (*MemberMutationDenied, bool) {
	var denied *MemberMutationDenied
	if errors.As(err, &denied) {
		return denied, true
	}
	return nil, false
}

// MemberActor is who is acting: the authenticated principal's user id,
// whether that user is the organization's recorded owner
// (organizations.owner_id), and their roster role and state.
type MemberActor struct {
	UserID   uint
	IsOwner  bool
	Role     Role
	Disabled bool
}

// MemberTarget is the membership being acted on.
type MemberTarget struct {
	UserID  uint
	Role    Role
	IsOwner bool
}

// ownerRowMessage keeps refuseOwnerRowMutation's wording per action.
func ownerRowMessage(newRole Role) string {
	if newRole != "" {
		return "the organization owner's role cannot be changed here; transfer ownership instead"
	}
	return "the organization owner cannot be removed or disabled; transfer ownership first"
}

// authorizeMemberMutation is the single rule for role change, disable, enable
// and remove. newRole is the requested role for a role change and "" for the
// other actions. The caller has already passed the org.admin gate.
//
// Order matters and is part of the contract:
//  1. the owner row is never editable here (400, refuseOwnerRowMutation's
//     semantics: ownership moves only through transfer);
//  2. acting on yourself is refused (403 self_member_mutation);
//  3. the caller must be the owner or an enabled admin (403
//     org_admin_required; the gateway's org.admin gate refuses first);
//  4. an admin target, or promotion to admin, needs the owner (403
//     owner_required).
func authorizeMemberMutation(ctx context.Context, caller MemberActor, target MemberTarget, newRole Role) error {
	if target.IsOwner {
		return platformerrors.NewError(ctx,
			platformerrors.LayerDomain,
			platformerrors.ErrorTypeValidation,
			ownerRowMessage(newRole),
			nil,
			"8d3f5a27-6b19-4c40-9e28-5a7f1b3c6d92")
	}
	if caller.UserID != 0 && caller.UserID == target.UserID {
		return &MemberMutationDenied{Code: MemberMutationSelf,
			Message: "you cannot change, disable or remove your own membership here"}
	}
	if !caller.IsOwner && (caller.Disabled || !caller.Role.AtLeastAdmin()) {
		return &MemberMutationDenied{Code: MemberMutationAdminRequired,
			Message: "only the organization owner or an admin can manage members"}
	}
	if (target.Role.AtLeastAdmin() || newRole.AtLeastAdmin()) && !caller.IsOwner {
		return &MemberMutationDenied{Code: MemberMutationOwnerRequired,
			Message: "only the organization owner can change an admin or make someone an admin"}
	}
	return nil
}

// MemberMutationRows is what Store.LockMemberMutation read under its locks:
// the organization's recorded owner and the caller's and target's roster rows
// (nil when absent).
type MemberMutationRows struct {
	OwnerID uint
	Caller  *Member
	Target  *Member
}

// MemberChange is the outcome of a People action. Pending is true when the
// change committed in core but auth did not acknowledge its fact within the
// delivery bound: the dispatcher still delivers it, and the caller answers
// 202 instead of 200.
type MemberChange struct {
	Member  *Member
	Pending bool
}

// FactOutcome is what MemberSync.AwaitApplied observed for one outbox fact.
type FactOutcome struct {
	// State is FactApplied, FactPending or FactRejected.
	State string
	// Code is auth's refusal code for a rejected fact (last_team_owner,
	// owner_floor, unknown_principal), when auth sent one.
	Code   string
	Detail string
}

const (
	FactApplied  = "applied"
	FactPending  = "pending"
	FactRejected = "rejected"
)

// MemberSync records the People actions' facts in the caller's transaction
// and delivers one recorded fact to auth synchronously. The
// live implementation is the auth-sync outbox (infra/auth.MemberFactSync).
type MemberSync interface {
	// RecordMemberRole / RecordMemberState / RecordMemberRemoval append the
	// fact inside ctx's transaction and return its outbox id. A STATE fact
	// carries no role (D2).
	RecordMemberRole(ctx context.Context, orgID, userID uint, role string) (uint, error)
	RecordMemberState(ctx context.Context, orgID, userID uint, disabled bool) (uint, error)
	RecordMemberRemoval(ctx context.Context, orgID, userID uint) (uint, error)
	// AwaitApplied delivers pending facts up to and including factID and
	// reports, within its own bound, whether auth applied or refused it, or
	// whether it is still pending. Called after the transaction committed.
	AwaitApplied(ctx context.Context, factID uint) (FactOutcome, error)
	// MemberSyncStates reports, per user, the state of the latest membership
	// fact for the org that is not applied: FactPending or FactRejected.
	// Users with nothing outstanding are absent.
	MemberSyncStates(ctx context.Context, orgID uint, userIDs []uint) (map[uint]string, error)
	// LatestMemberStateFact returns the newest STATE fact recorded for the
	// member with this disabled state, 0 when there is none. A disable or
	// enable that changes nothing awaits it, so its answer reflects what auth
	// did with the write it repeats.
	LatestMemberStateFact(ctx context.Context, orgID, userID uint, disabled bool) (uint, error)
}

// MemberSyncRefused is returned when auth refused a People action's fact.
// For a disable the roster change has been undone; the code travels to the
// UI (409).
type MemberSyncRefused struct {
	Code   string
	Detail string
}

func (e *MemberSyncRefused) Error() string {
	return "auth refused the membership change: " + e.Code + " " + e.Detail
}

// IsMemberSyncRefused unwraps a MemberSyncRefused.
func IsMemberSyncRefused(err error) (*MemberSyncRefused, bool) {
	var refused *MemberSyncRefused
	if errors.As(err, &refused) {
		return refused, true
	}
	return nil, false
}

// SetMemberSync wires the People actions' unit of work: the transaction the
// lock, the roster write and the outbox fact share, and the synchronous
// delivery after it. Independent of billing: the
// billing unit of work is installed only when billing jobs are on, which left
// the roster write and its fact committing separately. Both or neither.
func (s *Service) SetMemberSync(sync MemberSync, uow UnitOfWork) {
	if s == nil || sync == nil || uow == nil {
		return
	}
	s.memberSync = sync
	s.memberUOW = uow
}

func (s *Service) withinMemberTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if s.memberUOW == nil {
		return fn(ctx)
	}
	return s.memberUOW.Within(ctx, fn)
}

// memberWrite performs an action's roster write and records its fact inside
// the locked transaction. It returns the fact's outbox id, 0 when the write
// changed nothing (no fact).
type memberWrite func(ctx context.Context, orgID uint, target *Member) (uint, error)

// mutateMember is the ONE membership unit of work every People action runs:
// in one core transaction it locks the organization row
// (owner_id) and the caller's and target's roster rows, applies
// authorizeMemberMutation to those LOCKED values, writes the roster change
// and inserts the outbox fact. A concurrent role change, disable or ownership
// transfer of the same rows waits for this commit, so the decision can never
// rest on a stale read. The fact's id is returned for delivery after commit.
func (s *Service) mutateMember(ctx context.Context, orgID, callerID, userID uint, newRole Role, requireTarget bool, write memberWrite) (*Organization, uint, error) {
	if userID == 0 {
		return nil, 0, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"user_id is required", nil, "0b6f2d84-3e51-4a7c-9d10-6c2e8f4a1b37")
	}
	org, err := s.resolveOrgOrDefault(ctx, orgID)
	if err != nil {
		return nil, 0, err
	}
	var factID uint
	err = s.withinMemberTx(ctx, func(ctx context.Context) error {
		rows, err := s.store.LockMemberMutation(ctx, org.ID, callerID, userID)
		if err != nil {
			return err
		}
		target := MemberTarget{UserID: userID, IsOwner: rows.OwnerID != 0 && rows.OwnerID == userID}
		if rows.Target != nil {
			target.Role = rows.Target.Role
		}
		caller := MemberActor{UserID: callerID, IsOwner: rows.OwnerID != 0 && callerID == rows.OwnerID}
		if !caller.IsOwner && rows.Caller != nil {
			caller.Role, caller.Disabled = rows.Caller.Role, rows.Caller.DisabledAt != nil
		}
		if err := authorizeMemberMutation(ctx, caller, target, newRole); err != nil {
			return err
		}
		if requireTarget && rows.Target == nil {
			return memberNotFound(ctx)
		}
		factID, err = write(ctx, org.ID, rows.Target)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	return org, factID, nil
}

// awaitFact delivers a committed fact and maps the outcome. 0 (no fact) is
// applied by definition.
func (s *Service) awaitFact(ctx context.Context, factID uint) (FactOutcome, error) {
	if factID == 0 || s.memberSync == nil {
		return FactOutcome{State: FactApplied}, nil
	}
	return s.memberSync.AwaitApplied(ctx, factID)
}

func memberNotFound(ctx context.Context) error {
	return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound,
		"organization member not found", nil, "5e2c7a91-4b08-4f63-a1d7-3c9e0b6f8d24")
}

func refusedByAuth(o FactOutcome) error {
	code := o.Code
	if code == "" {
		code = "auth_refused"
	}
	return &MemberSyncRefused{Code: code, Detail: o.Detail}
}

// ChangeMemberRoleAs is the People-settings role change. Invite acceptance
// keeps using UpsertMemberForOrgID, which is not an administrator acting on
// someone.
func (s *Service) ChangeMemberRoleAs(ctx context.Context, orgID, callerID, userID uint, role Role) (*MemberChange, error) {
	if !role.IsValid() {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"invalid organization role", nil, "7a1e4c02-8b35-4d96-b2f1-0e9c5d3a6f48")
	}
	org, factID, err := s.mutateMember(ctx, orgID, callerID, userID, role, false,
		func(ctx context.Context, orgID uint, _ *Member) (uint, error) {
			member := &Member{
				PublicID:       NewPublicID(MemberPublicIDPrefix),
				OrganizationID: orgID,
				UserID:         userID,
				Role:           role,
				JoinedAt:       time.Now(),
			}
			if err := s.store.UpsertOrganizationMember(ctx, member); err != nil {
				return 0, err
			}
			return s.recordRole(ctx, orgID, userID, string(role))
		})
	if err != nil {
		return nil, err
	}
	return s.finishMemberChange(ctx, org.ID, userID, factID)
}

// RemoveMemberAs is the People-settings removal: team places, roster row and
// the removal fact in the one unit of work. Auth then drops the membership and
// grants, disables the person's keys bound to this org (permanently) and ends
// their sessions linked to it — see auth SyncOrgMemberRemoval. Pending reports
// that auth has not acknowledged it yet.
func (s *Service) RemoveMemberAs(ctx context.Context, orgID, callerID, userID uint) (pending bool, err error) {
	org, factID, err := s.mutateMember(ctx, orgID, callerID, userID, "", true,
		func(ctx context.Context, orgID uint, _ *Member) (uint, error) {
			// Team places first: team membership is a subset of org membership.
			if err := s.purgeTeamMemberships(ctx, orgID, userID); err != nil {
				return 0, err
			}
			if err := s.store.RemoveOrganizationMember(ctx, orgID, userID); err != nil {
				return 0, err
			}
			return s.recordRemoval(ctx, orgID, userID)
		})
	if err != nil {
		return false, err
	}
	_ = org
	out, err := s.awaitFact(ctx, factID)
	if err != nil {
		return false, err
	}
	switch out.State {
	case FactRejected:
		return false, refusedByAuth(out)
	case FactPending:
		return true, nil
	}
	return false, nil
}

// DisableMemberAs switches a membership off in this organization only. The
// roster row, role and team places stay; auth treats the membership as absent
// and disables the person's org-bound keys (reason org_membership_disabled).
// Idempotent: disabling a disabled member changes nothing and emits nothing.
func (s *Service) DisableMemberAs(ctx context.Context, orgID, callerID, userID uint) (*MemberChange, error) {
	return s.setMemberDisabledAs(ctx, orgID, callerID, userID, true)
}

// EnableMemberAs reverses DisableMemberAs. Auth re-enables only the keys the
// disable turned off.
func (s *Service) EnableMemberAs(ctx context.Context, orgID, callerID, userID uint) (*MemberChange, error) {
	return s.setMemberDisabledAs(ctx, orgID, callerID, userID, false)
}

func (s *Service) setMemberDisabledAs(ctx context.Context, orgID, callerID, userID uint, disabled bool) (*MemberChange, error) {
	var by *uint
	if callerID != 0 {
		id := callerID
		by = &id
	}
	// Microsecond precision, the column's: the undo below matches this exact
	// instant to recognise its own write.
	at := time.Now().UTC().Truncate(time.Microsecond)
	org, factID, err := s.mutateMember(ctx, orgID, callerID, userID, "", true,
		func(ctx context.Context, orgID uint, _ *Member) (uint, error) {
			// Conditional write; under the row lock it changes the row unless
			// it is already in the requested state, and then emits nothing.
			changed, err := s.store.SetMemberDisabled(ctx, orgID, userID, disabled, by, at)
			if err != nil {
				return 0, err
			}
			if !changed {
				// A repeat (e.g. a retry of a 202): no new fact, but the
				// answer is still auth's. Await the newest fact that set this
				// state, so a pending one answers 202 again and a refused one
				// 409; 200 only once auth applied it. None recorded (outbox
				// not wired, or pruned) awaits nothing: applied.
				if s.memberSync == nil {
					return 0, nil
				}
				return s.memberSync.LatestMemberStateFact(ctx, orgID, userID, disabled)
			}
			return s.recordState(ctx, orgID, userID, disabled)
		})
	if err != nil {
		return nil, err
	}
	out, err := s.awaitFact(ctx, factID)
	if err != nil {
		return nil, err
	}
	if out.State == FactRejected {
		if disabled {
			// Auth refused the disable (e.g. last_team_owner): auth's state is
			// unchanged, so put core's back. Conditional on OUR instant, so a
			// later enable/disable by someone else is never undone, and no fact
			// is emitted (auth never applied ours).
			if _, uerr := s.store.UndoMemberDisable(ctx, org.ID, userID, at); uerr != nil {
				log.Error().Err(uerr).Uint("org_id", org.ID).Uint("user_id", userID).
					Msg("[organization-service] auth refused a member disable and the roster undo failed")
			}
		}
		return nil, refusedByAuth(out)
	}
	m, err := s.store.GetMembership(ctx, org.ID, userID)
	if err != nil {
		return nil, err
	}
	return &MemberChange{Member: m, Pending: out.State == FactPending}, nil
}

func (s *Service) finishMemberChange(ctx context.Context, orgID, userID, factID uint) (*MemberChange, error) {
	out, err := s.awaitFact(ctx, factID)
	if err != nil {
		return nil, err
	}
	if out.State == FactRejected {
		return nil, refusedByAuth(out)
	}
	m, err := s.store.GetMembership(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	return &MemberChange{Member: m, Pending: out.State == FactPending}, nil
}

// recordRole / recordState / recordRemoval append the fact through MemberSync
// when wired, else through the legacy mirror (tests and single-store setups
// without an outbox; no id, nothing to await).
func (s *Service) recordRole(ctx context.Context, orgID, userID uint, role string) (uint, error) {
	if s.memberSync != nil {
		return s.memberSync.RecordMemberRole(ctx, orgID, userID, role)
	}
	return 0, s.mirrorRole(ctx, orgID, userID, role)
}

func (s *Service) recordState(ctx context.Context, orgID, userID uint, disabled bool) (uint, error) {
	if s.memberSync != nil {
		return s.memberSync.RecordMemberState(ctx, orgID, userID, disabled)
	}
	if s.rbacMirror == nil {
		return 0, nil
	}
	return 0, s.rbacMirror.MirrorOrgMemberState(ctx, orgID, userID, disabled)
}

func (s *Service) recordRemoval(ctx context.Context, orgID, userID uint) (uint, error) {
	if s.memberSync != nil {
		return s.memberSync.RecordMemberRemoval(ctx, orgID, userID)
	}
	return 0, s.mirrorRoleRemoval(ctx, orgID, userID)
}

// MemberSyncStatesForOrg reports which members have a membership fact auth
// has not applied (pending) or refused (rejected); nil when the outbox is
// not wired.
func (s *Service) MemberSyncStatesForOrg(ctx context.Context, orgID uint, userIDs []uint) (map[uint]string, error) {
	if s == nil || s.memberSync == nil || len(userIDs) == 0 {
		return nil, nil
	}
	org, err := s.resolveOrgOrDefault(ctx, orgID)
	if err != nil {
		return nil, err
	}
	return s.memberSync.MemberSyncStates(ctx, org.ID, userIDs)
}

// ListMemberTeamsForOrg returns, per user, the non-archived teams of the org
// they belong to (one team_members ⋈ teams read).
func (s *Service) ListMemberTeamsForOrg(ctx context.Context, orgID uint) (map[uint][]MemberTeam, error) {
	org, err := s.resolveOrgOrDefault(ctx, orgID)
	if err != nil {
		return nil, err
	}
	return s.store.ListMemberTeams(ctx, org.ID)
}

// MemberTeam is one team place on the roster: the team and its path from the
// root ("Engineering / Research").
type MemberTeam struct {
	ID       uint
	PublicID string
	Name     string
	Path     string
}
