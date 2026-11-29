package persondirectory

import (
	"context"
	"reflect"
	"sort"
	"testing"
)

func (f *fakeRepo) ResolveOrganization(context.Context, string) (uint, error) { return 0, nil }
func (f *fakeRepo) ResolveTeam(context.Context, uint, string) (uint, error)   { return 0, nil }
func (f *fakeRepo) OrgTeams(context.Context, uint) ([]OrgTeam, error)         { return nil, nil }
func (f *fakeRepo) TeamsForUsers(_ context.Context, orgID uint, _ []uint) (map[uint][]TeamRef, error) {
	f.teamsOrg = orgID
	f.teamsCalls++
	return f.userTeams, nil
}

func sortedIDs(f PlatformRoleFilter) []uint {
	out := append([]uint{}, f.IDs...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// holders is auth's complete map. 4 holds nothing and is absent, as auth
// leaves people with no platform role out of the answer.
var holders = map[uint][]string{
	1: {"owner"},
	2: {"admin", "member"},
	3: {"member"},
}

func TestResolvePlatformRoleFilterRolesOnly(t *testing.T) {
	f := ResolvePlatformRoleFilter([]string{"owner", "admin"}, holders)
	if f.Exclude || !reflect.DeepEqual(sortedIDs(f), []uint{1, 2}) {
		t.Fatalf("owner,admin = %+v, want IN [1 2]", f)
	}
}

func TestResolvePlatformRoleFilterNoneOnly(t *testing.T) {
	// "none" is everybody who is NOT a holder: exclude every holder.
	f := ResolvePlatformRoleFilter([]string{"none"}, holders)
	if !f.Exclude || !reflect.DeepEqual(sortedIDs(f), []uint{1, 2, 3}) {
		t.Fatalf("none = %+v, want NOT IN [1 2 3]", f)
	}
}

func TestResolvePlatformRoleFilterRolesAndNone(t *testing.T) {
	// owner OR none: exclude only holders of other roles (2 and 3).
	f := ResolvePlatformRoleFilter([]string{"owner", "none"}, holders)
	if !f.Exclude || !reflect.DeepEqual(sortedIDs(f), []uint{2, 3}) {
		t.Fatalf("owner,none = %+v, want NOT IN [2 3]", f)
	}
}

func TestResolvePlatformRoleFilterNobodyMatches(t *testing.T) {
	f := ResolvePlatformRoleFilter([]string{"auditor"}, holders)
	if f.Exclude || len(f.IDs) != 0 || f.IDs == nil {
		t.Fatalf("unheld role = %+v, want IN [] (matches nobody)", f)
	}
}

// OrgTeams are fetched only when the list is narrowed to one organization,
// and only for that organization.
func TestListAddsOrgTeamsOnlyWithOrgFilter(t *testing.T) {
	repo := &fakeRepo{
		listResult: ListResult{People: []Person{{ID: 5}}, Total: 1},
		userTeams:  map[uint][]TeamRef{5: {{ID: 9, Name: "Research", Path: "Engineering / Research"}}},
	}
	svc := NewService(repo)

	res, err := svc.List(context.Background(), ListQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if res.People[0].OrgTeams != nil || repo.teamsCalls != 0 {
		t.Fatalf("teams fetched without an org filter: %+v (%d calls)", res.People[0].OrgTeams, repo.teamsCalls)
	}

	res, err = svc.List(context.Background(), ListQuery{OrgID: 7})
	if err != nil {
		t.Fatal(err)
	}
	if repo.teamsOrg != 7 || len(res.People[0].OrgTeams) != 1 || res.People[0].OrgTeams[0].Path != "Engineering / Research" {
		t.Fatalf("org-filtered row teams = %+v (org %d)", res.People[0].OrgTeams, repo.teamsOrg)
	}
}

func TestJoinTeamPath(t *testing.T) {
	if got := JoinTeamPath("", "Eng"); got != "Eng" {
		t.Fatalf("root path = %q", got)
	}
	if got := JoinTeamPath("Eng", "Research"); got != "Eng / Research" {
		t.Fatalf("child path = %q", got)
	}
}
