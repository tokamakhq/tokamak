package organization

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"tokamak/contract/utils/platformerrors"
)

// --- fakeStore / fakeSync additions for the People-settings methods ---

func (f *fakeStore) LockMemberMutation(_ context.Context, orgID, callerID, userID uint) (*MemberMutationRows, error) {
	f.locks++
	out := &MemberMutationRows{Caller: f.members[mkey(orgID, callerID)], Target: f.members[mkey(orgID, userID)]}
	if o := f.orgs[orgID]; o != nil && o.OwnerID != nil {
		out.OwnerID = *o.OwnerID
	}
	if f.afterLock != nil {
		f.afterLock()
	}
	return out, nil
}

func (f *fakeStore) UndoMemberDisable(_ context.Context, orgID, userID uint, at time.Time) (bool, error) {
	m := f.members[mkey(orgID, userID)]
	if m == nil || m.DisabledAt == nil || !m.DisabledAt.Equal(at) {
		return false, nil
	}
	m.DisabledAt, m.DisabledBy = nil, nil
	return true, nil
}

func (f *fakeStore) SetMemberDisabled(_ context.Context, orgID, userID uint, disabled bool, by *uint, at time.Time) (bool, error) {
	m := f.members[mkey(orgID, userID)]
	if m == nil {
		return false, nil
	}
	if disabled == (m.DisabledAt != nil) {
		return false, nil
	}
	if disabled {
		t := at
		m.DisabledAt, m.DisabledBy = &t, by
	} else {
		m.DisabledAt, m.DisabledBy = nil, nil
	}
	return true, nil
}

func (f *fakeStore) ListMemberTeams(context.Context, uint) (map[uint][]MemberTeam, error) {
	return map[uint][]MemberTeam{}, nil
}

func (f *fakeSync) MirrorOrgMemberState(_ context.Context, _, _ uint, disabled bool) error {
	if f.failNext != nil {
		err := f.failNext
		f.failNext = nil
		return err
	}
	f.disabled = append(f.disabled, disabled)
	return nil
}

// Roster used by the matrix: 1 is the owner, 2 and 3 admins, 4 a billing
// admin, 5 and 6 members.
const (
	uOwner        uint = 1
	uAdmin        uint = 2
	uAdmin2       uint = 3
	uBillingAdmin uint = 4
	uMember       uint = 5
	uMember2      uint = 6
)

func newPeopleService(t *testing.T) (*Service, *fakeStore, *fakeSync, uint) {
	t.Helper()
	svc, store, sync := newTestService()
	owner := uOwner
	store.orgs[70] = &Organization{ID: 70, Name: "Acme", OwnerID: &owner}
	for id, role := range map[uint]Role{
		uOwner: RoleAdmin, uAdmin: RoleAdmin, uAdmin2: RoleAdmin,
		uBillingAdmin: RoleBillingAdmin, uMember: RoleMember, uMember2: RoleMember,
	} {
		store.members[mkey(70, id)] = &Member{OrganizationID: 70, UserID: id, Role: role}
	}
	return svc, store, sync, 70
}

type memberAction string

const (
	actRoleToMember memberAction = "role->member"
	actRoleToAdmin  memberAction = "role->admin"
	actDisable      memberAction = "disable"
	actEnable       memberAction = "enable"
	actRemove       memberAction = "remove"
)

func runAction(ctx context.Context, svc *Service, store *fakeStore, orgID, caller, target uint, a memberAction) error {
	switch a {
	case actRoleToMember:
		_, err := svc.ChangeMemberRoleAs(ctx, orgID, caller, target, RoleMember)
		return err
	case actRoleToAdmin:
		_, err := svc.ChangeMemberRoleAs(ctx, orgID, caller, target, RoleAdmin)
		return err
	case actDisable:
		_, err := svc.DisableMemberAs(ctx, orgID, caller, target)
		return err
	case actEnable:
		// Enable acts on a disabled member: put the target in that state.
		if m := store.members[mkey(orgID, target)]; m != nil {
			now := time.Now()
			m.DisabledAt = &now
		}
		_, err := svc.EnableMemberAs(ctx, orgID, caller, target)
		return err
	case actRemove:
		_, err := svc.RemoveMemberAs(ctx, orgID, caller, target)
		return err
	}
	return fmt.Errorf("unknown action %s", a)
}

// outcome is what the rule says: ok, 400 owner row, or a 403 code.
type outcome string

const (
	okOutcome     outcome = "ok"
	ownerRowError outcome = "owner_row"
)

func classify(err error) outcome {
	if err == nil {
		return okOutcome
	}
	if denied, ok := IsMemberMutationDenied(err); ok {
		return outcome(denied.Code)
	}
	var perr *platformerrors.PlatformError
	if errors.As(err, &perr) && perr.GetUUID() == "8d3f5a27-6b19-4c40-9e28-5a7f1b3c6d92" {
		return ownerRowError
	}
	return outcome("unexpected: " + err.Error())
}

// TestAuthorizeMemberMutationMatrix walks callers (owner, admin, billing
// admin, member) × targets (owner, admin, billing admin, member) × every
// action, against the member-administration decisions matrix.
func TestAuthorizeMemberMutationMatrix(t *testing.T) {
	callers := map[string]uint{"owner": uOwner, "admin": uAdmin, "billing_admin": uBillingAdmin, "member": uMember}
	targets := map[string]uint{"owner": uOwner, "admin": uAdmin2, "billing_admin": uBillingAdmin, "member": uMember2}
	actions := []memberAction{actRoleToMember, actRoleToAdmin, actDisable, actEnable, actRemove}

	want := func(caller, target string, a memberAction) outcome {
		switch {
		case target == "owner":
			return ownerRowError
		case caller == target && callers[caller] == targets[target]:
			return MemberMutationSelf
		case caller == "billing_admin" || caller == "member":
			return MemberMutationAdminRequired
		case caller == "owner":
			return okOutcome
		// caller is an admin from here on
		case target == "admin" || a == actRoleToAdmin:
			return MemberMutationOwnerRequired
		default:
			return okOutcome
		}
	}

	for cName, caller := range callers {
		for tName, target := range targets {
			for _, a := range actions {
				name := fmt.Sprintf("%s->%s/%s", cName, tName, a)
				t.Run(name, func(t *testing.T) {
					svc, store, _, org := newPeopleService(t)
					got := classify(runAction(context.Background(), svc, store, org, caller, target, a))
					if exp := want(cName, tName, a); got != exp {
						t.Fatalf("%s: got %q, want %q", name, got, exp)
					}
				})
			}
		}
	}
}

func TestAuthorizeMemberMutationSelfIsRefused(t *testing.T) {
	for _, self := range []uint{uAdmin, uBillingAdmin, uMember} {
		for _, a := range []memberAction{actRoleToMember, actDisable, actEnable, actRemove} {
			svc, store, _, org := newPeopleService(t)
			err := runAction(context.Background(), svc, store, org, self, self, a)
			if got := classify(err); got != MemberMutationSelf {
				t.Fatalf("user %d %s on self: got %q, want %q", self, a, got, MemberMutationSelf)
			}
		}
	}
}

func TestAdminCannotPromoteToAdmin(t *testing.T) {
	svc, store, sync, org := newPeopleService(t)
	_, err := svc.ChangeMemberRoleAs(context.Background(), org, uAdmin, uMember, RoleAdmin)
	if got := classify(err); got != MemberMutationOwnerRequired {
		t.Fatalf("admin promoting a member to admin: got %q, want owner_required", got)
	}
	if store.members[mkey(org, uMember)].Role != RoleMember {
		t.Fatal("refused promotion still changed the roster")
	}
	if len(sync.roles) != 0 {
		t.Fatalf("refused promotion still mirrored roles %v", sync.roles)
	}
	// The owner may.
	if _, err := svc.ChangeMemberRoleAs(context.Background(), org, uOwner, uMember, RoleAdmin); err != nil {
		t.Fatalf("owner promotion: %v", err)
	}
	// An admin may set member / billing admin.
	if _, err := svc.ChangeMemberRoleAs(context.Background(), org, uAdmin, uMember2, RoleBillingAdmin); err != nil {
		t.Fatalf("admin setting billing_admin: %v", err)
	}
}

// A platform operator impersonating the owner carries the owner's user id;
// they act as the owner, so the owner-only branch admits them.
func TestImpersonatedOwnerMayChangeAnAdmin(t *testing.T) {
	svc, store, _, org := newPeopleService(t)
	if _, err := svc.ChangeMemberRoleAs(context.Background(), org, uOwner, uAdmin, RoleMember); err != nil {
		t.Fatalf("owner (impersonated) demoting an admin: %v", err)
	}
	if store.members[mkey(org, uAdmin)].Role != RoleMember {
		t.Fatal("demotion not applied")
	}
}

// A disabled admin is no admin: their own rows stay, but they cannot act.
func TestDisabledAdminCannotAct(t *testing.T) {
	svc, store, _, org := newPeopleService(t)
	now := time.Now()
	store.members[mkey(org, uAdmin)].DisabledAt = &now
	_, err := svc.RemoveMemberAs(context.Background(), org, uAdmin, uMember)
	if got := classify(err); got != MemberMutationAdminRequired {
		t.Fatalf("disabled admin removing a member: got %q", got)
	}
}

func TestDisableEnableMirrorsTheStateOnce(t *testing.T) {
	svc, store, sync, org := newPeopleService(t)
	ctx := context.Background()
	ch, err := svc.DisableMemberAs(ctx, org, uOwner, uMember)
	if err != nil || ch == nil || ch.Member == nil || ch.Member.DisabledAt == nil {
		t.Fatalf("disable: change=%+v err=%v", ch, err)
	}
	if ch.Member.DisabledBy == nil || *ch.Member.DisabledBy != uOwner {
		t.Fatalf("disabled_by = %v, want owner", ch.Member.DisabledBy)
	}
	// Idempotent: a second disable changes nothing and emits nothing.
	if _, err := svc.DisableMemberAs(ctx, org, uOwner, uMember); err != nil {
		t.Fatalf("second disable: %v", err)
	}
	if fmt.Sprint(sync.disabled) != "[true]" {
		t.Fatalf("mirrored states = %v, want exactly [true]", sync.disabled)
	}
	// Role and roster row are kept.
	if got := store.members[mkey(org, uMember)]; got == nil || got.Role != RoleMember {
		t.Fatalf("disable lost the roster row/role: %+v", got)
	}
	ch, err = svc.EnableMemberAs(ctx, org, uOwner, uMember)
	if err != nil || ch.Member.DisabledAt != nil {
		t.Fatalf("enable: change=%+v err=%v", ch, err)
	}
	if fmt.Sprint(sync.disabled) != "[true false]" {
		t.Fatalf("mirrored states = %v, want [true false]", sync.disabled)
	}
}

func TestMemberActionsOnAStrangerAreNotFound(t *testing.T) {
	svc, _, _, org := newPeopleService(t)
	ctx := context.Background()
	for name, run := range map[string]func() error{
		"disable": func() error { _, err := svc.DisableMemberAs(ctx, org, uOwner, 999); return err },
		"enable":  func() error { _, err := svc.EnableMemberAs(ctx, org, uOwner, 999); return err },
		"remove":  func() error { _, err := svc.RemoveMemberAs(ctx, org, uOwner, 999); return err },
	} {
		var perr *platformerrors.PlatformError
		if err := run(); !errors.As(err, &perr) || perr.GetErrorType() != platformerrors.ErrorTypeNotFound {
			t.Fatalf("%s on a non-member: err=%v, want not found", name, err)
		}
	}
}

// --- the membership unit of work ---

// fakeUOW runs fn as one "transaction" over the fake store: on error every
// roster row is restored, as a database rollback would.
type fakeUOW struct{ store *fakeStore }

func (u fakeUOW) Within(ctx context.Context, fn func(context.Context) error) error {
	saved := make(map[string]Member, len(u.store.members))
	for k, m := range u.store.members {
		saved[k] = *m
	}
	if err := fn(ctx); err != nil {
		u.store.members = make(map[string]*Member, len(saved))
		for k, m := range saved {
			m := m
			u.store.members[k] = &m
		}
		return err
	}
	return nil
}

type fakeMemberSync struct {
	facts      []string
	nextID     uint
	awaited    []uint
	outcome    FactOutcome
	failRecord error
}

func (f *fakeMemberSync) record(fact string) (uint, error) {
	if f.failRecord != nil {
		return 0, f.failRecord
	}
	f.nextID++
	f.facts = append(f.facts, fact)
	return f.nextID, nil
}
func (f *fakeMemberSync) RecordMemberRole(_ context.Context, _, userID uint, role string) (uint, error) {
	return f.record(fmt.Sprintf("role:%d:%s", userID, role))
}
func (f *fakeMemberSync) RecordMemberState(_ context.Context, _, userID uint, disabled bool) (uint, error) {
	return f.record(fmt.Sprintf("state:%d:%v", userID, disabled))
}
func (f *fakeMemberSync) RecordMemberRemoval(_ context.Context, _, userID uint) (uint, error) {
	return f.record(fmt.Sprintf("remove:%d", userID))
}
func (f *fakeMemberSync) AwaitApplied(_ context.Context, id uint) (FactOutcome, error) {
	f.awaited = append(f.awaited, id)
	if f.outcome.State == "" {
		return FactOutcome{State: FactApplied}, nil
	}
	return f.outcome, nil
}
func (f *fakeMemberSync) MemberSyncStates(context.Context, uint, []uint) (map[uint]string, error) {
	return nil, nil
}
func (f *fakeMemberSync) LatestMemberStateFact(_ context.Context, _, userID uint, disabled bool) (uint, error) {
	want := fmt.Sprintf("state:%d:%v", userID, disabled)
	for i := len(f.facts) - 1; i >= 0; i-- {
		if f.facts[i] == want {
			return uint(i + 1), nil
		}
	}
	return 0, nil
}

func newUnitPeopleService(t *testing.T) (*Service, *fakeStore, *fakeMemberSync, uint) {
	t.Helper()
	svc, store, _, org := newPeopleService(t)
	ms := &fakeMemberSync{}
	svc.SetMemberSync(ms, fakeUOW{store: store})
	return svc, store, ms, org
}

// Each action records exactly its fact and awaits THAT fact; a refused or
// idempotent action records and awaits nothing. A state fact carries no role.
func TestPeopleActionsRecordAndAwaitTheirOwnFact(t *testing.T) {
	svc, _, ms, org := newUnitPeopleService(t)
	ctx := context.Background()
	if _, err := svc.DisableMemberAs(ctx, org, uAdmin, uAdmin2); err == nil {
		t.Fatal("admin disabling an admin was allowed")
	}
	if len(ms.facts) != 0 || len(ms.awaited) != 0 {
		t.Fatalf("a refused action recorded %v / awaited %v", ms.facts, ms.awaited)
	}
	if _, err := svc.DisableMemberAs(ctx, org, uOwner, uMember); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DisableMemberAs(ctx, org, uOwner, uMember); err != nil { // idempotent
		t.Fatal(err)
	}
	if _, err := svc.EnableMemberAs(ctx, org, uOwner, uMember); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ChangeMemberRoleAs(ctx, org, uOwner, uMember, RoleBillingAdmin); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RemoveMemberAs(ctx, org, uOwner, uMember2); err != nil {
		t.Fatal(err)
	}
	want := []string{"state:5:true", "state:5:false", "role:5:billing_admin", "remove:6"}
	if fmt.Sprint(ms.facts) != fmt.Sprint(want) {
		t.Fatalf("facts = %v, want %v", ms.facts, want)
	}
	// The idempotent repeat records nothing and awaits the disable's fact (1)
	// again, so its answer is auth's.
	if fmt.Sprint(ms.awaited) != "[1 1 2 3 4]" {
		t.Fatalf("awaited = %v, want each action's own fact, the repeat awaiting the disable's [1 1 2 3 4]", ms.awaited)
	}
}

// Item 3: the roster write and its fact are one unit. An outbox insert that
// fails leaves no roster change, for every action, with no compensation
// write.
func TestPeopleActionsLeaveNoRosterChangeWhenTheFactCannotBeRecorded(t *testing.T) {
	for _, a := range []memberAction{actDisable, actRoleToMember, actRemove} {
		svc, store, ms, org := newUnitPeopleService(t)
		ms.failRecord = errors.New("outbox insert blocked")
		before := *store.members[mkey(org, uBillingAdmin)]
		if err := runAction(context.Background(), svc, store, org, uOwner, uBillingAdmin, a); err == nil {
			t.Fatalf("%s succeeded although its fact could not be recorded", a)
		}
		after := store.members[mkey(org, uBillingAdmin)]
		if after == nil || after.Role != before.Role || (after.DisabledAt == nil) != (before.DisabledAt == nil) {
			t.Fatalf("%s: roster row changed to %+v although the fact failed", a, after)
		}
	}
}

// D1: not acknowledged within the bound -> committed, reported pending.
func TestPeopleActionsReportPendingWhenAuthDoesNotAcknowledge(t *testing.T) {
	svc, store, ms, org := newUnitPeopleService(t)
	ms.outcome = FactOutcome{State: FactPending}
	ch, err := svc.DisableMemberAs(context.Background(), org, uOwner, uMember)
	if err != nil || ch == nil || !ch.Pending {
		t.Fatalf("disable with auth silent: change=%+v err=%v, want pending", ch, err)
	}
	if store.members[mkey(org, uMember)].DisabledAt == nil {
		t.Fatal("a pending disable must stay committed (the dispatcher still delivers it)")
	}
	pending, err := svc.RemoveMemberAs(context.Background(), org, uOwner, uMember2)
	if err != nil || !pending {
		t.Fatalf("remove with auth silent: pending=%v err=%v", pending, err)
	}
}

// Item 4: auth refuses the disable (last_team_owner) -> core undoes its own
// write and returns the code; nothing else is undone.
func TestRefusedDisableIsUndoneAndReportsTheCode(t *testing.T) {
	svc, store, ms, org := newUnitPeopleService(t)
	ms.outcome = FactOutcome{State: FactRejected, Code: "last_team_owner"}
	_, err := svc.DisableMemberAs(context.Background(), org, uOwner, uMember)
	refused, ok := IsMemberSyncRefused(err)
	if !ok || refused.Code != "last_team_owner" {
		t.Fatalf("err = %v, want MemberSyncRefused last_team_owner", err)
	}
	if store.members[mkey(org, uMember)].DisabledAt != nil {
		t.Fatal("core still shows the member disabled after auth refused it")
	}
	if len(ms.facts) != 1 {
		t.Fatalf("the undo emitted facts: %v", ms.facts)
	}
}

// The undo matches its own instant only: a newer disable by someone else is
// kept.
func TestUndoMemberDisableMatchesOnlyItsOwnInstant(t *testing.T) {
	_, store, _, org := newUnitPeopleService(t)
	newer := time.Now().UTC().Truncate(time.Microsecond)
	store.members[mkey(org, uMember)].DisabledAt = &newer
	older := newer.Add(-time.Second)
	if undone, _ := store.UndoMemberDisable(context.Background(), org, uMember, older); undone {
		t.Fatal("an older instant undid a newer disable")
	}
}

// D1: authorization uses the values LockMemberMutation returned, and every
// action takes that lock.
func TestPeopleActionsAuthorizeOnTheLockedRows(t *testing.T) {
	svc, store, _, org := newUnitPeopleService(t)
	ctx := context.Background()
	for _, a := range []memberAction{actRoleToMember, actDisable, actEnable, actRemove} {
		before := store.locks
		_ = runAction(ctx, svc, store, org, uOwner, uBillingAdmin, a)
		if store.locks != before+1 {
			t.Fatalf("%s did not take the member mutation lock", a)
		}
		store.members[mkey(org, uBillingAdmin)] = &Member{OrganizationID: org, UserID: uBillingAdmin, Role: RoleBillingAdmin}
	}
	// The locked row says the target is an admin now: an admin caller is refused.
	store.members[mkey(org, uMember)].Role = RoleAdmin
	if _, err := svc.DisableMemberAs(ctx, org, uAdmin, uMember); classify(err) != MemberMutationOwnerRequired {
		t.Fatalf("admin disabling a (locked) admin: %v", err)
	}
}
