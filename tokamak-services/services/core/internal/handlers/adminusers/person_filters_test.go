package adminusers

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/persondirectory"
)

// ── stubRepo: the People reads ─────────────────────────────────────────

func (s *stubRepo) ResolveOrganization(_ context.Context, ref string) (uint, error) {
	return s.orgRefs[ref], nil
}
func (s *stubRepo) ResolveTeam(_ context.Context, orgID uint, ref string) (uint, error) {
	return s.teamRefs[orgID][ref], nil
}
func (s *stubRepo) OrgTeams(context.Context, uint) ([]persondirectory.OrgTeam, error) {
	return s.orgTeams, nil
}
func (s *stubRepo) TeamsForUsers(context.Context, uint, []uint) (map[uint][]persondirectory.TeamRef, error) {
	return s.userTeams, nil
}

// fakeRoleAuthDir is a fakeAuthDir that also answers the platform-role reads.
type fakeRoleAuthDir struct {
	fakeAuthDir
	holders    map[uint][]string
	holdersErr error
	asked      [][]string
	names      []string
}

func (f *fakeRoleAuthDir) PlatformRoleHolders(_ context.Context, roles []string) (map[uint][]string, error) {
	f.asked = append(f.asked, roles)
	return f.holders, f.holdersErr
}
func (f *fakeRoleAuthDir) PlatformRoleNames(context.Context) ([]string, error) {
	return f.names, f.holdersErr
}

func filterRepo() *stubRepo {
	return &stubRepo{
		people: []persondirectory.Person{{ID: 2}},
		total:  1,
		orgRefs: map[string]uint{
			"1": 1, "org_acme": 1,
			"2": 2,
		},
		teamRefs: map[uint]map[string]uint{
			1: {"11": 11, "team_eng": 11},
			2: {"21": 21},
		},
	}
}

func TestListUsersOrgIDAcceptsPublicID(t *testing.T) {
	repo := filterRepo()
	h := newTestHandler(repo, &fakeAuthDir{})
	rec := doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users?org_id=org_acme", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if repo.lastQuery.OrgID != 1 {
		t.Fatalf("org public id resolved to %d, want 1", repo.lastQuery.OrgID)
	}
}

func TestListUsersUnknownOrgIsEmptyNotEverybody(t *testing.T) {
	repo := filterRepo()
	h := newTestHandler(repo, &fakeAuthDir{})
	rec := doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users?org_id=org_nope", nil)
	body := decode(t, rec)
	if rec.Code != http.StatusOK || body["total"].(float64) != 0 || repo.listCalls != 0 {
		t.Fatalf("unknown org: status %d total %v listCalls %d", rec.Code, body["total"], repo.listCalls)
	}
}

func TestListUsersTeamFilter(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		status      int
		team        uint
		desc        bool
	}{
		{"team needs org", "team_id=11", http.StatusBadRequest, 0, false},
		{"team of another org", "org_id=2&team_id=11", http.StatusBadRequest, 0, false},
		{"team with unknown org", "org_id=org_nope&team_id=11", http.StatusBadRequest, 0, false},
		{"team by id", "org_id=1&team_id=11", http.StatusOK, 11, false},
		{"team by public id with descendants", "org_id=org_acme&team_id=team_eng&include_descendants=true", http.StatusOK, 11, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := filterRepo()
			h := newTestHandler(repo, &fakeAuthDir{})
			rec := doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users?"+tc.query, nil)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.name == "team needs org" && decode(t, rec)["error"] != "team_id requires org_id" {
				t.Fatalf("team without org: error = %v", rec.Body.String())
			}
			if tc.status != http.StatusOK {
				if repo.listCalls != 0 {
					t.Fatalf("refused request still queried the store")
				}
				return
			}
			if repo.lastQuery.TeamID != tc.team || repo.lastQuery.IncludeDescendants != tc.desc {
				t.Fatalf("query team=%d desc=%v, want %d %v", repo.lastQuery.TeamID, repo.lastQuery.IncludeDescendants, tc.team, tc.desc)
			}
		})
	}
}

func TestListUsersOrgRole(t *testing.T) {
	repo := filterRepo()
	h := newTestHandler(repo, &fakeAuthDir{})
	rec := doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users?org_id=1&org_role=Owner,billing_admin,owner", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if !reflect.DeepEqual(repo.lastQuery.OrgRoles, []string{"owner", "billing_admin"}) {
		t.Fatalf("org roles = %v", repo.lastQuery.OrgRoles)
	}

	repo = filterRepo()
	h = newTestHandler(repo, &fakeAuthDir{})
	rec = doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users?org_role=manager", nil)
	if rec.Code != http.StatusBadRequest || repo.listCalls != 0 {
		t.Fatalf("unknown org_role: status %d listCalls %d", rec.Code, repo.listCalls)
	}
}

// The Platform role filter must never degrade to an unfiltered page.
func TestListUsersPlatformRoleAuthUnavailableIs502(t *testing.T) {
	for name, authDir := range map[string]AuthDirectory{
		"auth fails":          &fakeRoleAuthDir{holdersErr: errors.New("connection refused")},
		"auth lacks the read": &fakeAuthDir{},
		"auth not configured": nil,
	} {
		t.Run(name, func(t *testing.T) {
			repo := filterRepo()
			h := newTestHandler(repo, authDir)
			rec := doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users?platform_role=admin", nil)
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502: %s", rec.Code, rec.Body.String())
			}
			if repo.listCalls != 0 {
				t.Fatalf("store was queried although the filter could not be applied")
			}
		})
	}
}

func TestListUsersPlatformRoleFilter(t *testing.T) {
	auth := &fakeRoleAuthDir{holders: map[uint][]string{1: {"owner"}, 2: {"admin"}, 3: {"member"}}}
	repo := filterRepo()
	h := newTestHandler(repo, auth)

	rec := doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users?platform_role=owner,admin", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	f := repo.lastQuery.PlatformRole
	if f == nil || f.Exclude || !reflect.DeepEqual(f.IDs, []uint{1, 2}) {
		t.Fatalf("owner,admin filter = %+v", f)
	}
	if !reflect.DeepEqual(auth.asked[0], []string{"owner", "admin"}) {
		t.Fatalf("auth asked for %v, want only the named roles", auth.asked[0])
	}

	rec = doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users?platform_role=none", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	f = repo.lastQuery.PlatformRole
	if f == nil || !f.Exclude || !reflect.DeepEqual(f.IDs, []uint{1, 2, 3}) {
		t.Fatalf("none filter = %+v", f)
	}
	if auth.asked[1] != nil {
		t.Fatalf("none must ask auth for every holder, asked %v", auth.asked[1])
	}

	rec = doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users?platform_role=adm'in", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed role: status %d", rec.Code)
	}
}

func TestListUsersRowsCarryPlatformRolesAndOrgTeams(t *testing.T) {
	repo := filterRepo()
	repo.userTeams = map[uint][]persondirectory.TeamRef{2: {{ID: 11, PublicID: "team_eng", Name: "Eng", Path: "Eng"}}}
	auth := &fakeRoleAuthDir{fakeAuthDir: fakeAuthDir{summaries: map[uint]persondirectory.AuthSummary{
		2: {UserID: "2", PlatformRoles: []string{"admin", "member"}},
	}}}
	h := newTestHandler(repo, auth)

	rec := doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users?org_id=1", nil)
	body := decode(t, rec)
	row := body["data"].([]any)[0].(map[string]any)
	if !reflect.DeepEqual(row["platform_roles"], []any{"admin", "member"}) {
		t.Fatalf("platform_roles = %v", row["platform_roles"])
	}
	teams, _ := row["org_teams"].([]any)
	if len(teams) != 1 || teams[0].(map[string]any)["path"] != "Eng" {
		t.Fatalf("org_teams = %v", row["org_teams"])
	}

	// A fresh stub: the service enriches the rows it is handed in place.
	repo2 := filterRepo()
	repo2.userTeams = repo.userTeams
	h = newTestHandler(repo2, auth)
	rec = doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users", nil)
	row = decode(t, rec)["data"].([]any)[0].(map[string]any)
	if _, present := row["org_teams"]; present {
		t.Fatalf("org_teams present without an org filter: %v", row["org_teams"])
	}
}

func TestListOrganizationTeams(t *testing.T) {
	repo := filterRepo()
	parent := uint(11)
	repo.orgTeams = []persondirectory.OrgTeam{
		{ID: 11, PublicID: "team_eng", Name: "Eng", Path: "Eng"},
		{ID: 12, PublicID: "team_res", Name: "Research", ParentID: &parent, Path: "Eng / Research", Depth: 1},
	}
	h := newTestHandler(repo, &fakeAuthDir{})

	rec := doRequest(h.ListOrganizationTeams, http.MethodGet, "/v1/admin/organizations/org_acme/teams", gin.Params{{Key: "id", Value: "org_acme"}})
	body := decode(t, rec)
	if rec.Code != http.StatusOK || body["total"].(float64) != 2 {
		t.Fatalf("status %d body %v", rec.Code, body)
	}
	second := body["data"].([]any)[1].(map[string]any)
	if second["parent_id"].(float64) != 11 || second["path"] != "Eng / Research" {
		t.Fatalf("child team = %v", second)
	}
	for _, forbidden := range []string{"members", "usage", "member_count"} {
		if _, ok := second[forbidden]; ok {
			t.Fatalf("team read leaked %q", forbidden)
		}
	}

	rec = doRequest(h.ListOrganizationTeams, http.MethodGet, "/v1/admin/organizations/org_nope/teams", gin.Params{{Key: "id", Value: "org_nope"}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown org: status %d", rec.Code)
	}
}

func TestListPlatformRoles(t *testing.T) {
	h := newTestHandler(filterRepo(), &fakeRoleAuthDir{names: []string{"admin", "member", "owner"}})
	rec := doRequest(h.ListPlatformRoles, http.MethodGet, "/v1/admin/directory/platform-roles", nil)
	body := decode(t, rec)
	if rec.Code != http.StatusOK || !reflect.DeepEqual(body["data"], []any{"admin", "member", "owner"}) {
		t.Fatalf("status %d body %v", rec.Code, body)
	}
	h = newTestHandler(filterRepo(), &fakeAuthDir{})
	if rec := doRequest(h.ListPlatformRoles, http.MethodGet, "/x", nil); rec.Code != http.StatusBadGateway {
		t.Fatalf("auth without the read: status %d", rec.Code)
	}
}

func TestFilterOrganizationsForThePicker(t *testing.T) {
	orgs := []organization.Organization{
		{ID: 1, PublicID: "org_acme", Name: "Acme Labs", Slug: "acme"},
		{ID: 2, PublicID: "org_pers", Name: "Acme's workspace", Slug: "acme-ws", IsPersonal: true},
		{ID: 3, PublicID: "org_globex", Name: "Globex", Slug: "globex"},
		{ID: 4, PublicID: "org_acme2", Name: "Zeta", Slug: "acme-zeta"},
	}
	if got := filterOrganizations(orgs, "", 0); len(got) != 4 {
		t.Fatalf("no search must return the list unchanged, got %d", len(got))
	}
	got := filterOrganizations(orgs, "ACME", 0)
	ids := []uint{}
	for _, o := range got {
		ids = append(ids, o.ID)
	}
	// Companies first (1, 4 by slug), the personal org last.
	if !reflect.DeepEqual(ids, []uint{1, 4, 2}) {
		t.Fatalf("search acme = %v", ids)
	}
	if got := filterOrganizations(orgs, "org_glo", 0); len(got) != 1 || got[0].ID != 3 {
		t.Fatalf("public id search = %+v", got)
	}
	if got := filterOrganizations(orgs, "a", 2); len(got) != 2 {
		t.Fatalf("limit ignored: %d", len(got))
	}
}

// The by-id lookup ignores every list filter, so a filter whose read is
// unavailable must not fail it: ids + platform_role with
// auth's role read down is still a 200 with exactly the asked-for person.
func TestListUsersByIDIgnoresFiltersEvenWhenTheirReadFails(t *testing.T) {
	repo := filterRepo()
	repo.person = &persondirectory.Person{ID: 7}
	h := newTestHandler(repo, &fakeRoleAuthDir{holdersErr: errors.New("connection refused")})
	rec := doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users?ids=7&platform_role=admin&org_id=org_unknown&team_id=9", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if repo.listCalls != 0 {
		t.Fatalf("the by-id lookup ran the filtered list query")
	}
	if !strings.Contains(rec.Body.String(), `"total":1`) {
		t.Fatalf("body = %s, want exactly the one asked-for person", rec.Body.String())
	}
}

// Include_disabled reaches the query only with org_id
// (default false: disabled members hidden), and a row's org state is on the
// wire as org_disabled / org_disabled_at only when the repository set it.
func TestListUsersIncludeDisabledAndOrgDisabledFlag(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  bool
	}{
		{"/v1/admin/users?org_id=1", false},
		{"/v1/admin/users?org_id=1&include_disabled=true", true},
		{"/v1/admin/users?org_id=1&include_disabled=false", false},
		{"/v1/admin/users?include_disabled=true", false},
	} {
		repo := filterRepo()
		h := newTestHandler(repo, &fakeAuthDir{})
		rec := doRequest(h.ListUsers, http.MethodGet, tc.query, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", tc.query, rec.Code, rec.Body.String())
		}
		if repo.lastQuery.IncludeDisabled != tc.want {
			t.Fatalf("%s: IncludeDisabled = %v, want %v", tc.query, repo.lastQuery.IncludeDisabled, tc.want)
		}
	}

	at := time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC)
	repo := filterRepo()
	repo.people = []persondirectory.Person{
		{ID: 2, OrgState: &persondirectory.OrgMemberState{Disabled: true, DisabledAt: &at}},
		{ID: 3, OrgState: &persondirectory.OrgMemberState{}},
	}
	repo.total = 2
	h := newTestHandler(repo, &fakeAuthDir{})
	rows := decode(t, doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users?org_id=1&include_disabled=true", nil))["data"].([]any)
	first, second := rows[0].(map[string]any), rows[1].(map[string]any)
	if first["org_disabled"] != true || first["org_disabled_at"] != "2026-11-24T03:00:00Z" {
		t.Fatalf("disabled row = org_disabled %v org_disabled_at %v", first["org_disabled"], first["org_disabled_at"])
	}
	if second["org_disabled"] != false {
		t.Fatalf("active row org_disabled = %v, want false", second["org_disabled"])
	}
	if _, present := second["org_disabled_at"]; present {
		t.Fatalf("active row carries org_disabled_at %v", second["org_disabled_at"])
	}

	// No org filter: no org state on the wire.
	repo = filterRepo()
	h = newTestHandler(repo, &fakeAuthDir{})
	row := decode(t, doRequest(h.ListUsers, http.MethodGet, "/v1/admin/users", nil))["data"].([]any)[0].(map[string]any)
	if _, present := row["org_disabled"]; present {
		t.Fatalf("org_disabled present without an org filter: %v", row["org_disabled"])
	}
}
