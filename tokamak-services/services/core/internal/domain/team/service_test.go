package team

import (
	"context"
	"errors"
	"testing"
	"time"
)

// --- fakes -------------------------------------------------------------------

type fakeStore struct {
	teams    map[uint]*Team
	members  map[uint]map[uint]*Member
	nextID   uint
	archived map[uint]bool
	deleted  map[uint]bool
	// Hierarchy.
	kinds      map[uint]*Kind
	nextKindID uint
	moveCalls  []string
}

// systemKinds mirrors the three rows the schema seeds: ids 1..3.
func systemKinds() map[uint]*Kind {
	return map[uint]*Kind{
		1: {ID: 1, Key: KindKeyDepartment, Label: "Department", SortOrder: 10},
		2: {ID: 2, Key: KindKeySubDepartment, Label: "Sub-department", SortOrder: 20},
		3: {ID: 3, Key: KindKeyTeam, Label: "Team", SortOrder: 30},
	}
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		teams:      map[uint]*Team{},
		members:    map[uint]map[uint]*Member{},
		kinds:      systemKinds(),
		nextKindID: 10,
		nextID:     1,
		archived:   map[uint]bool{},
		deleted:    map[uint]bool{},
	}
}

func (f *fakeStore) ListTeams(_ context.Context, orgID uint, includeArchived bool) ([]Team, error) {
	var out []Team
	for _, t := range f.teams {
		if t.OrganizationID != orgID {
			continue
		}
		if !includeArchived && f.archived[t.ID] {
			continue
		}
		out = append(out, *t)
	}
	return out, nil
}

func (f *fakeStore) GetTeamByID(_ context.Context, id uint) (*Team, error) {
	t, ok := f.teams[id]
	if !ok || f.deleted[id] {
		return nil, nil
	}
	copied := *t
	return &copied, nil
}

func (f *fakeStore) GetTeamByPublicID(context.Context, string) (*Team, error) { return nil, nil }

func (f *fakeStore) CreateTeam(_ context.Context, t *Team) error {
	t.ID = f.nextID
	f.nextID++
	copied := *t
	f.teams[t.ID] = &copied
	return nil
}

func (f *fakeStore) UpdateTeam(_ context.Context, t *Team) error {
	copied := *t
	f.teams[t.ID] = &copied
	return nil
}

func (f *fakeStore) SetTeamArchived(_ context.Context, id uint, archived bool) error {
	f.archived[id] = archived
	if t, ok := f.teams[id]; ok {
		if archived {
			now := time.Now()
			t.ArchivedAt = &now
		} else {
			t.ArchivedAt = nil
		}
	}
	return nil
}

func (f *fakeStore) DeleteTeam(_ context.Context, id uint) error {
	f.deleted[id] = true
	delete(f.teams, id)
	return nil
}

func (f *fakeStore) SetTeamOwner(_ context.Context, teamID, ownerUserID uint) error {
	if t, ok := f.teams[teamID]; ok {
		owner := ownerUserID
		t.OwnerID = &owner
	}
	return nil
}

func (f *fakeStore) ListTeamMembers(_ context.Context, teamID uint) ([]MemberView, error) {
	var out []MemberView
	for _, m := range f.members[teamID] {
		out = append(out, MemberView{Member: *m})
	}
	return out, nil
}

func (f *fakeStore) ListTeamsForUser(_ context.Context, organizationID, userID uint) ([]UserTeam, error) {
	var out []UserTeam
	for teamID, members := range f.members {
		m, ok := members[userID]
		t, exists := f.teams[teamID]
		if !ok || !exists || t.OrganizationID != organizationID || f.archived[teamID] {
			continue
		}
		out = append(out, UserTeam{Team: *t, Role: m.Role})
	}
	return out, nil
}

func (f *fakeStore) GetTeamMembership(_ context.Context, teamID, userID uint) (*Member, error) {
	m, ok := f.members[teamID][userID]
	if !ok {
		return nil, nil
	}
	copied := *m
	return &copied, nil
}

func (f *fakeStore) UpsertTeamMember(_ context.Context, m *Member) error {
	if f.members[m.TeamID] == nil {
		f.members[m.TeamID] = map[uint]*Member{}
	}
	copied := *m
	f.members[m.TeamID][m.UserID] = &copied
	return nil
}

func (f *fakeStore) RemoveTeamMember(_ context.Context, teamID, userID uint) error {
	delete(f.members[teamID], userID)
	return nil
}

func (f *fakeStore) CountTeamMembersWithRole(_ context.Context, teamID uint, role Role) (int64, error) {
	var n int64
	for _, m := range f.members[teamID] {
		if m.Role == role {
			n++
		}
	}
	return n, nil
}

// failUpsertAfter makes the Nth UpsertTeamMember call fail, so the
// create-time roster write can be broken without touching anything else.
type failingRosterStore struct {
	*fakeStore
	upsertCalls int
	failOnCall  int
}

func (f *failingRosterStore) UpsertTeamMember(ctx context.Context, m *Member) error {
	f.upsertCalls++
	if f.upsertCalls == f.failOnCall {
		return errors.New("roster write failed")
	}
	return f.fakeStore.UpsertTeamMember(ctx, m)
}

// --- hierarchy -------------------------------------------------------

func (f *fakeStore) SetTeamParent(_ context.Context, teamID uint, parentID *uint, ancestorsByTeam map[uint][]uint) error {
	t, ok := f.teams[teamID]
	if !ok {
		return errors.New("no such team")
	}
	t.ParentID = parentID
	for id, anc := range ancestorsByTeam {
		if x, ok := f.teams[id]; ok {
			x.AncestorIDs = append([]uint{}, anc...)
		}
	}
	p := "root"
	if parentID != nil {
		p = itoa(*parentID)
	}
	f.moveCalls = append(f.moveCalls, itoa(teamID)+"->"+p)
	return nil
}

func (f *fakeStore) SetTeamKind(_ context.Context, teamID, kindID uint) error {
	if t, ok := f.teams[teamID]; ok {
		t.KindID = kindID
	}
	return nil
}

func (f *fakeStore) CountDistinctMembers(_ context.Context, teamIDs []uint) (int, error) {
	seen := map[uint]bool{}
	for _, id := range teamIDs {
		for u := range f.members[id] {
			seen[u] = true
		}
	}
	return len(seen), nil
}

func (f *fakeStore) ListTeamMembersMany(_ context.Context, teamIDs []uint) ([]MemberView, error) {
	var out []MemberView
	for _, id := range teamIDs {
		for _, m := range f.members[id] {
			out = append(out, MemberView{Member: *m})
		}
	}
	return out, nil
}

func (f *fakeStore) ListKinds(_ context.Context, organizationID uint, includeArchived bool) ([]Kind, error) {
	var out []Kind
	for _, k := range f.kinds {
		if k.OrganizationID != nil && *k.OrganizationID != organizationID {
			continue
		}
		if k.ArchivedAt != nil && !includeArchived {
			continue
		}
		out = append(out, *k)
	}
	return out, nil
}

func (f *fakeStore) GetKindByID(_ context.Context, id uint) (*Kind, error) {
	k, ok := f.kinds[id]
	if !ok {
		return nil, nil
	}
	cp := *k
	return &cp, nil
}

func (f *fakeStore) GetKindByKey(_ context.Context, organizationID uint, key string) (*Kind, error) {
	var system *Kind
	for _, k := range f.kinds {
		if k.Key != key {
			continue
		}
		if k.OrganizationID != nil && *k.OrganizationID == organizationID {
			cp := *k
			return &cp, nil
		}
		if k.OrganizationID == nil {
			system = k
		}
	}
	if system == nil {
		return nil, nil
	}
	cp := *system
	return &cp, nil
}

func (f *fakeStore) CreateKind(_ context.Context, k *Kind) error {
	k.ID = f.nextKindID
	f.nextKindID++
	cp := *k
	f.kinds[k.ID] = &cp
	return nil
}

func (f *fakeStore) UpdateKind(_ context.Context, k *Kind) error {
	cp := *k
	f.kinds[k.ID] = &cp
	return nil
}

func (f *fakeStore) SetKindArchived(_ context.Context, id uint, archived bool) error {
	if k, ok := f.kinds[id]; ok {
		if archived {
			now := time.Now()
			k.ArchivedAt = &now
		} else {
			k.ArchivedAt = nil
		}
	}
	return nil
}

func (f *fakeStore) CountTeamsWithKind(_ context.Context, kindID uint) (int64, error) {
	var n int64
	for id, t := range f.teams {
		if t.KindID == kindID && !f.archived[id] {
			n++
		}
	}
	return n, nil
}

func (f *fakeStore) CountMembersByTeam(_ context.Context, teamIDs []uint) (map[uint]int, error) {
	out := map[uint]int{}
	for _, id := range teamIDs {
		if n := len(f.members[id]); n > 0 {
			out[id] = n
		}
	}
	return out, nil
}

type fakeMirror struct {
	ownerCalls  []string
	roleCalls   []string
	removeCalls []string
	purgeCalls  []string
	failOwner   bool
}

func (f *fakeMirror) MirrorTeamOwner(_ context.Context, teamID, userID, orgID uint) error {
	if f.failOwner {
		return errors.New("auth unavailable")
	}
	f.ownerCalls = append(f.ownerCalls, key3(teamID, userID, orgID))
	return nil
}

func (f *fakeMirror) MirrorTeamRole(_ context.Context, teamID, userID, orgID uint, role string) error {
	f.roleCalls = append(f.roleCalls, key3(teamID, userID, orgID)+":"+role)
	return nil
}

func (f *fakeMirror) MirrorTeamMemberRemoval(_ context.Context, teamID, userID uint) error {
	f.removeCalls = append(f.removeCalls, key3(teamID, userID, 0))
	return nil
}

func (f *fakeMirror) PurgeScope(_ context.Context, kind string, id uint) error {
	f.purgeCalls = append(f.purgeCalls, kind+":"+itoa(id))
	return nil
}

// fakeOrgMembers stands in for the organization roster.
type fakeOrgMembers struct {
	members map[uint]bool // userID -> in the org
	err     error
}

func (f *fakeOrgMembers) IsOrgMember(_ context.Context, _ uint, userID uint) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	return f.members[userID], nil
}

// fakeTransferrer stands in for auth's atomic transfer-ownership endpoint.
type fakeTransferrer struct {
	calls []string
	orgs  []uint
	fail  bool
}

func (f *fakeTransferrer) TransferTeamOwnership(_ context.Context, orgID, teamID, from, to, _ uint) error {
	if f.fail {
		return errors.New("auth unavailable")
	}
	f.calls = append(f.calls, key3(teamID, from, to))
	f.orgs = append(f.orgs, orgID)
	return nil
}

func key3(a, b, c uint) string { return itoa(a) + "/" + itoa(b) + "/" + itoa(c) }

func itoa(n uint) string {
	if n == 0 {
		return "0"
	}
	var buf []byte
	for n > 0 {
		buf = append([]byte{byte('0' + n%10)}, buf...)
		n /= 10
	}
	return string(buf)
}

func newService() (*Service, *fakeStore, *fakeMirror) {
	store := newFakeStore()
	mirror := &fakeMirror{}
	return NewService(store, mirror), store, mirror
}

// --- tests -------------------------------------------------------------------

func TestSlugifyCollapsesPunctuationAndCase(t *testing.T) {
	cases := map[string]string{
		"Platform":         "platform",
		"  Platform  ":     "platform",
		"Platform Team":    "platform-team",
		"Platform / Team!": "platform-team",
		"PLATFORM___team":  "platform-team",
	}
	for in, want := range cases {
		if got := Slugify(in); got != want {
			t.Errorf("Slugify(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidateNameRejectsNamesWithNoSluggableCharacters(t *testing.T) {
	if _, err := ValidateName(context.Background(), "!!! ---"); err == nil {
		t.Fatal("a name that slugifies to nothing must be rejected, not stored with an empty slug")
	}
}

// The owner must reach auth BEFORE the roster is written: auth's owner floor
// (R8) rejects the first member write into a scope with no healthy owner.
func TestCreateTeamSeedsOwnerBeforeRoster(t *testing.T) {
	svc, store, mirror := newService()
	created, err := svc.CreateTeam(context.Background(), 42, 7, "Platform", "")
	if err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}
	if len(mirror.ownerCalls) != 1 || mirror.ownerCalls[0] != key3(created.ID, 7, 42) {
		t.Fatalf("owner mirror calls = %v, want one for team %d user 7 org 42", mirror.ownerCalls, created.ID)
	}
	m, _ := store.GetTeamMembership(context.Background(), created.ID, 7)
	if m == nil || m.Role != RoleOwner {
		t.Fatalf("owner membership = %+v, want role owner", m)
	}
}

// A team that is live but ownerless cannot be fixed by an org admin, so a
// failed owner seed must not leave one published.
func TestCreateTeamArchivesWhenOwnerGrantFails(t *testing.T) {
	store := newFakeStore()
	mirror := &fakeMirror{failOwner: true}
	svc := NewService(store, mirror)

	if _, err := svc.CreateTeam(context.Background(), 42, 7, "Platform", ""); err == nil {
		t.Fatal("expected the owner-grant failure to surface")
	}
	if !store.archived[1] {
		t.Fatal("a team whose owner grant failed must be archived, not left live and ownerless")
	}
}

// The nastier half of the create window: the RBAC owner grant has ALREADY
// landed in auth, so a live team here would show an empty roster while its
// owner holds real standing on it — and a retry with the same name would
// collide on the slug rather than resuming.
func TestCreateTeamArchivesWhenTheOwnerRosterWriteFails(t *testing.T) {
	base := newFakeStore()
	store := &failingRosterStore{fakeStore: base, failOnCall: 1}
	mirror := &fakeMirror{}
	svc := NewService(store, mirror)

	if _, err := svc.CreateTeam(context.Background(), 42, 7, "Platform", ""); err == nil {
		t.Fatal("expected the roster failure to surface")
	}
	if len(mirror.ownerCalls) != 1 {
		t.Fatalf("owner mirror calls = %v, want the grant to have landed first", mirror.ownerCalls)
	}
	if !base.archived[1] {
		t.Fatal("a team whose owner-roster write failed must be archived, not left live with an empty roster")
	}
}

// The cross-org check is the security boundary: auth authorized the caller
// against their OWN org, so core must confirm the team actually sits there.
func TestGetTeamRefusesATeamFromAnotherOrg(t *testing.T) {
	svc, _, _ := newService()
	created, err := svc.CreateTeam(context.Background(), 42, 7, "Platform", "")
	if err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}
	if _, err := svc.GetTeam(context.Background(), 9, created.ID); err == nil {
		t.Fatal("an admin of org 9 must not resolve a team owned by org 42")
	}
}

func TestUpsertMemberRejectsOwnerRole(t *testing.T) {
	svc, _, _ := newService()
	created, _ := svc.CreateTeam(context.Background(), 42, 7, "Platform", "")
	if _, err := svc.UpsertMember(context.Background(), 42, created.ID, 8, RoleOwner); err == nil {
		t.Fatal("owner must not be assignable through the member API")
	}
}

// Demoting the owner here would desync core's teams.owner_id from auth's
// owner assignment.
func TestUpsertMemberRefusesToRerollTheOwner(t *testing.T) {
	svc, _, _ := newService()
	created, _ := svc.CreateTeam(context.Background(), 42, 7, "Platform", "")
	if _, err := svc.UpsertMember(context.Background(), 42, created.ID, 7, RoleAdmin); err == nil {
		t.Fatal("the owner's role must not be changed through the member API")
	}
}

func TestRemoveMemberRefusesTheOwner(t *testing.T) {
	svc, _, _ := newService()
	created, _ := svc.CreateTeam(context.Background(), 42, 7, "Platform", "")
	if err := svc.RemoveMember(context.Background(), 42, created.ID, 7); err == nil {
		t.Fatal("the owner must not be removable; transfer or delete instead")
	}
}

func TestUpsertMemberMirrorsBeforeWritingTheRoster(t *testing.T) {
	svc, store, mirror := newService()
	created, _ := svc.CreateTeam(context.Background(), 42, 7, "Platform", "")

	if _, err := svc.UpsertMember(context.Background(), 42, created.ID, 8, RoleMember); err != nil {
		t.Fatalf("UpsertMember: %v", err)
	}
	want := key3(created.ID, 8, 42) + ":member"
	if len(mirror.roleCalls) != 1 || mirror.roleCalls[0] != want {
		t.Fatalf("role mirror calls = %v, want [%s]", mirror.roleCalls, want)
	}
	m, _ := store.GetTeamMembership(context.Background(), created.ID, 8)
	if m == nil || m.Role != RoleMember {
		t.Fatalf("membership = %+v, want role member", m)
	}
}

// Team ids are reissued by a restored sequence; a surviving assignment would
// hand the next team the old one's grants.
func TestDeleteTeamPurgesTheScopeBeforeDropping(t *testing.T) {
	svc, store, mirror := newService()
	created, _ := svc.CreateTeam(context.Background(), 42, 7, "Platform", "")

	if err := svc.DeleteTeam(context.Background(), 42, created.ID); err != nil {
		t.Fatalf("DeleteTeam: %v", err)
	}
	want := "team:" + itoa(created.ID)
	if len(mirror.purgeCalls) != 1 || mirror.purgeCalls[0] != want {
		t.Fatalf("purge calls = %v, want [%s]", mirror.purgeCalls, want)
	}
	if !store.deleted[created.ID] {
		t.Fatal("team should be deleted after a successful purge")
	}
}

// The list view asks once for every team rather than once per team.
func TestMemberCountsIsScopedToTheCallersOrganization(t *testing.T) {
	svc, _, _ := newService()
	mine, _ := svc.CreateTeam(context.Background(), 42, 7, "Mine", "")
	theirs, _ := svc.CreateTeam(context.Background(), 9, 8, "Theirs", "")

	counts, err := svc.MemberCounts(context.Background(), 42, []Team{*mine, *theirs})
	if err != nil {
		t.Fatalf("MemberCounts: %v", err)
	}
	if counts[mine.ID] != 1 {
		t.Fatalf("own team count = %d, want 1", counts[mine.ID])
	}
	if _, leaked := counts[theirs.ID]; leaked {
		t.Fatal("a team from another organization must not be counted")
	}
}

// Leaving the org must leave its teams too — otherwise the departing user
// keeps team-scope RBAC grants inside an org they are no longer in.
func TestRemoveUserFromAllTeamsDropsEveryMembership(t *testing.T) {
	svc, store, mirror := newService()
	a, _ := svc.CreateTeam(context.Background(), 42, 7, "Alpha", "")
	b, _ := svc.CreateTeam(context.Background(), 42, 7, "Bravo", "")
	other, _ := svc.CreateTeam(context.Background(), 9, 7, "Elsewhere", "")
	for _, tm := range []*Team{a, b, other} {
		if _, err := svc.UpsertMember(context.Background(), tm.OrganizationID, tm.ID, 8, RoleAdmin); err != nil {
			t.Fatalf("seed member on %s: %v", tm.Name, err)
		}
	}
	removalsBefore := len(mirror.removeCalls)

	if err := svc.RemoveUserFromAllTeams(context.Background(), 42, 8); err != nil {
		t.Fatalf("RemoveUserFromAllTeams: %v", err)
	}

	for _, tm := range []*Team{a, b} {
		if m, _ := store.GetTeamMembership(context.Background(), tm.ID, 8); m != nil {
			t.Fatalf("%s still lists the departed user", tm.Name)
		}
	}
	// The other org's team is untouched — the cascade is org-scoped.
	if m, _ := store.GetTeamMembership(context.Background(), other.ID, 8); m == nil {
		t.Fatal("a team in ANOTHER organization must not be touched")
	}
	// Each removal must reach auth, or the grant outlives the roster row.
	if got := len(mirror.removeCalls) - removalsBefore; got != 2 {
		t.Fatalf("RBAC removal calls = %d, want 2", got)
	}
}

// Removing a team's owner would leave it ownerless, which auth's owner floor
// refuses — so the org removal is refused up front with a message naming what
// to transfer, rather than half-processing the teams.
func TestRemoveUserFromAllTeamsRefusesWhenTheyStillOwnATeam(t *testing.T) {
	svc, store, _ := newService()
	owned, _ := svc.CreateTeam(context.Background(), 42, 7, "Owned", "")

	err := svc.RemoveUserFromAllTeams(context.Background(), 42, 7)
	if err == nil {
		t.Fatal("removing a team owner from the org must be refused")
	}
	if m, _ := store.GetTeamMembership(context.Background(), owned.ID, 7); m == nil {
		t.Fatal("the refused removal must not have stripped the roster first")
	}
}

func TestTransferOwnershipRequiresAnExistingMember(t *testing.T) {
	svc, _, _ := newService()
	svc.SetOwnershipTransferrer(&fakeTransferrer{})
	created, _ := svc.CreateTeam(context.Background(), 42, 7, "Platform", "")
	if _, err := svc.TransferOwnership(context.Background(), 42, created.ID, 99); err == nil {
		t.Fatal("ownership must not transfer to somebody who is not on the team")
	}
}

// Half a transfer is worse than none: without the atomic path the only
// alternative is the member mirror, which cannot demote an owner.
func TestTransferOwnershipRefusedWithoutTheAtomicPath(t *testing.T) {
	svc, _, _ := newService()
	created, _ := svc.CreateTeam(context.Background(), 42, 7, "Platform", "")
	if _, err := svc.UpsertMember(context.Background(), 42, created.ID, 8, RoleMember); err != nil {
		t.Fatalf("UpsertMember: %v", err)
	}
	if _, err := svc.TransferOwnership(context.Background(), 42, created.ID, 8); err == nil {
		t.Fatal("a transfer with no transferrer wired must be refused, not half-performed")
	}
}

// The regression this replaced: promote-then-demote through the member mirror
// left TWO owners in auth (SyncTeamMember leaves a current owner untouched and
// returns success) against one in core. The RBAC side must be exactly one
// atomic call, and the member mirror must not be involved at all.
func TestTransferOwnershipUsesOneAtomicCallAndNoMemberMirror(t *testing.T) {
	store := newFakeStore()
	mirror := &fakeMirror{}
	transferrer := &fakeTransferrer{}
	svc := NewService(store, mirror)
	svc.SetOwnershipTransferrer(transferrer)

	created, _ := svc.CreateTeam(context.Background(), 42, 7, "Platform", "")
	if _, err := svc.UpsertMember(context.Background(), 42, created.ID, 8, RoleMember); err != nil {
		t.Fatalf("UpsertMember: %v", err)
	}
	mirrorCallsBefore := len(mirror.roleCalls)

	updated, err := svc.TransferOwnership(context.Background(), 42, created.ID, 8)
	if err != nil {
		t.Fatalf("TransferOwnership: %v", err)
	}
	if updated.OwnerID == nil || *updated.OwnerID != 8 {
		t.Fatalf("owner = %v, want 8", updated.OwnerID)
	}
	want := key3(created.ID, 7, 8)
	if len(transferrer.calls) != 1 || transferrer.calls[0] != want {
		t.Fatalf("transfer calls = %v, want [%s]", transferrer.calls, want)
	}
	// Auth locks the memberships in the team's organization.
	if len(transferrer.orgs) != 1 || transferrer.orgs[0] != 42 {
		t.Fatalf("transfer organizations = %v, want [42]", transferrer.orgs)
	}
	// No extra owner-mirror or role-mirror traffic: auth did both sides.
	if len(mirror.ownerCalls) != 1 {
		t.Fatalf("owner mirror calls = %v, want only the create-time seed", mirror.ownerCalls)
	}
	if len(mirror.roleCalls) != mirrorCallsBefore {
		t.Fatalf("role mirror calls = %v, want no demote through the member path", mirror.roleCalls)
	}

	newOwner, _ := store.GetTeamMembership(context.Background(), created.ID, 8)
	if newOwner == nil || newOwner.Role != RoleOwner {
		t.Fatalf("new owner membership = %+v, want role owner", newOwner)
	}
	// core's roster is brought into line with the demote auth already did.
	previous, _ := store.GetTeamMembership(context.Background(), created.ID, 7)
	if previous == nil || previous.Role != RoleAdmin {
		t.Fatalf("previous owner = %+v, want demoted to admin", previous)
	}
}

// The invariant lives on the DOMAIN method, not only in the HTTP handler:
// a stale team roster row must not let ownership land on somebody who has
// left the organization, whichever caller arrives.
func TestTransferOwnershipRefusesANewOwnerWhoLeftTheOrganization(t *testing.T) {
	store := newFakeStore()
	transferrer := &fakeTransferrer{}
	svc := NewService(store, &fakeMirror{})
	svc.SetOwnershipTransferrer(transferrer)
	// User 8 is on the team roster but no longer on the org roster.
	svc.SetOrgMembershipReader(&fakeOrgMembers{members: map[uint]bool{7: true}})

	created, _ := svc.CreateTeam(context.Background(), 42, 7, "Platform", "")
	if _, err := svc.UpsertMember(context.Background(), 42, created.ID, 8, RoleMember); err != nil {
		t.Fatalf("UpsertMember: %v", err)
	}

	if _, err := svc.TransferOwnership(context.Background(), 42, created.ID, 8); err == nil {
		t.Fatal("ownership must not transfer to a user who has left the organization")
	}
	if len(transferrer.calls) != 0 {
		t.Fatalf("auth must not be called at all; got %v", transferrer.calls)
	}
	after, _ := store.GetTeamByID(context.Background(), created.ID)
	if after.OwnerID == nil || *after.OwnerID != 7 {
		t.Fatalf("owner = %v, want the original owner 7", after.OwnerID)
	}
}

// Still allowed when they ARE a current org member.
func TestTransferOwnershipAllowsACurrentOrganizationMember(t *testing.T) {
	store := newFakeStore()
	svc := NewService(store, &fakeMirror{})
	svc.SetOwnershipTransferrer(&fakeTransferrer{})
	svc.SetOrgMembershipReader(&fakeOrgMembers{members: map[uint]bool{7: true, 8: true}})

	created, _ := svc.CreateTeam(context.Background(), 42, 7, "Platform", "")
	if _, err := svc.UpsertMember(context.Background(), 42, created.ID, 8, RoleMember); err != nil {
		t.Fatalf("UpsertMember: %v", err)
	}
	updated, err := svc.TransferOwnership(context.Background(), 42, created.ID, 8)
	if err != nil {
		t.Fatalf("TransferOwnership: %v", err)
	}
	if updated.OwnerID == nil || *updated.OwnerID != 8 {
		t.Fatalf("owner = %v, want 8", updated.OwnerID)
	}
}

// Auth moves first: if it refuses, core must not record a new owner.
func TestTransferOwnershipLeavesCoreUntouchedWhenAuthRefuses(t *testing.T) {
	store := newFakeStore()
	svc := NewService(store, &fakeMirror{})
	svc.SetOwnershipTransferrer(&fakeTransferrer{fail: true})

	created, _ := svc.CreateTeam(context.Background(), 42, 7, "Platform", "")
	if _, err := svc.UpsertMember(context.Background(), 42, created.ID, 8, RoleMember); err != nil {
		t.Fatalf("UpsertMember: %v", err)
	}
	if _, err := svc.TransferOwnership(context.Background(), 42, created.ID, 8); err == nil {
		t.Fatal("expected the auth failure to surface")
	}
	after, _ := store.GetTeamByID(context.Background(), created.ID)
	if after.OwnerID == nil || *after.OwnerID != 7 {
		t.Fatalf("core owner = %v, want the original owner 7", after.OwnerID)
	}
}
