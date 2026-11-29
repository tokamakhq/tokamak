package persondirectoryrepo

// filters_pg_test.go — the People filters against a REAL Postgres with
// the real core migrations applied into a throwaway schema. The predicates
// are SQL (an array containment, an owner_id leg, a bigint[] bind), so a fake
// cannot observe them.
//
//	TOKAMAK_CORE_TEST_DB_DSN=postgres://user:pass@localhost:5432/db?sslmode=disable \
//	  go test ./internal/infra/database/repository/persondirectoryrepo/ -run TestFilterPG -v

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"tokamak/core/internal/domain/persondirectory"
	"tokamak/core/internal/infra/database"
)

type filterFixture struct {
	repo  *Repository
	db    *gorm.DB
	users map[string]uint
	orgs  map[string]uint
	teams map[string]uint
}

func openFilterFixture(t *testing.T) *filterFixture {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set; skipping DB-backed directory filter test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("schema suffix: %v", err)
	}
	schema := "core_test_" + hex.EncodeToString(raw)
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := database.Connect(database.Config{
		DatabaseURL: fmt.Sprintf("%s%ssearch_path=%s", dsn, sep, schema),
		MaxIdle:     2,
		MaxOpen:     4,
		LogLevel:    gormlogger.Silent,
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := database.AutoMigrate(db, schema); err != nil {
		t.Fatalf("migrate into %s: %v", schema, err)
	}
	t.Cleanup(func() {
		db.Exec(fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schema))
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	f := &filterFixture{
		repo: &Repository{db: db}, db: db,
		users: map[string]uint{}, orgs: map[string]uint{}, teams: map[string]uint{},
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if err := db.Exec(sql, args...).Error; err != nil {
			t.Fatalf("seed %q: %v", strings.SplitN(strings.TrimSpace(sql), "\n", 2)[0], err)
		}
	}
	for _, name := range []string{"olga", "ava", "ben", "carla", "dmitri", "ema", "zed"} {
		exec(`INSERT INTO users (issuer, subject, username, email, name) VALUES ('fpg', ?, ?, ?, ?)`,
			"fpg-"+name, name, name+"@example.com", name)
		var id uint
		db.Raw(`SELECT id FROM users WHERE subject = ?`, "fpg-"+name).Scan(&id)
		f.users[name] = id
	}
	org := func(key, owner string, personal bool) {
		exec(`INSERT INTO organizations (public_id, name, slug, is_default, is_personal, owner_id) VALUES (?, ?, ?, false, ?, ?)`,
			"org_fpg_"+key, "FPG "+key, "fpg-"+key, personal, f.users[owner])
		var id uint
		db.Raw(`SELECT id FROM organizations WHERE public_id = ?`, "org_fpg_"+key).Scan(&id)
		f.orgs[key] = id
	}
	org("acme", "olga", false)
	org("globex", "ema", false)
	org("carla_personal", "carla", true)

	member := func(orgKey, user, role string) {
		exec(`INSERT INTO organization_members (public_id, organization_id, user_id, role) VALUES (?, ?, ?, ?)`,
			"om_fpg_"+orgKey+"_"+user, f.orgs[orgKey], f.users[user], role)
	}
	// olga owns acme; her legacy roster row says admin and must not make
	// her match "admin" (owner is owner_id's answer).
	member("acme", "olga", "admin")
	member("acme", "ava", "admin")
	member("acme", "ben", "billing_admin")
	member("acme", "carla", "member")
	member("acme", "dmitri", "member")
	member("globex", "ema", "member")
	member("carla_personal", "carla", "owner")

	team := func(key, orgKey, parent string) {
		parentID := any(nil)
		ancestors := "{}"
		if parent != "" {
			parentID = f.teams[parent]
			ancestors = fmt.Sprintf("{%d}", f.teams[parent])
		}
		exec(`INSERT INTO teams (public_id, organization_id, name, slug, kind_id, parent_team_id, ancestor_ids)
VALUES (?, ?, ?, ?, (SELECT id FROM team_kinds WHERE organization_id IS NULL AND key = 'team'), ?, CAST(? AS bigint[]))`,
			"team_fpg_"+key, f.orgs[orgKey], strings.ToUpper(key[:1])+key[1:], key, parentID, ancestors)
		var id uint
		db.Raw(`SELECT id FROM teams WHERE public_id = ?`, "team_fpg_"+key).Scan(&id)
		f.teams[key] = id
	}
	team("engineering", "acme", "")
	team("research", "acme", "engineering")
	team("support", "acme", "")
	team("ops", "globex", "")

	teamMember := func(teamKey, user string) {
		exec(`INSERT INTO team_members (public_id, team_id, user_id, role) VALUES (?, ?, ?, 'member')`,
			"tm_fpg_"+teamKey+"_"+user, f.teams[teamKey], f.users[user])
	}
	teamMember("engineering", "ava")
	teamMember("research", "carla")
	teamMember("support", "ben")
	teamMember("ops", "ema")
	return f
}

// names lists the matching people by name, sorted, with the total.
func (f *filterFixture) names(t *testing.T, q persondirectory.ListQuery) ([]string, int64) {
	t.Helper()
	if q.Limit == 0 {
		q.Limit = 50
	}
	q.Sort = persondirectory.SortName
	q.Window = testWindow()
	res, err := f.repo.List(context.Background(), q)
	if err != nil {
		t.Fatalf("List(%+v): %v", q, err)
	}
	byID := map[uint]string{}
	for n, id := range f.users {
		byID[id] = n
	}
	out := []string{}
	for _, p := range res.People {
		if n, ok := byID[p.ID]; ok {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, res.Total
}

func want(t *testing.T, label string, got []string, expected ...string) {
	t.Helper()
	if expected == nil {
		expected = []string{}
	}
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("%s = %v, want %v", label, got, expected)
	}
}

func TestFilterPGOrgRoleOwnerViaOwnerID(t *testing.T) {
	f := openFilterFixture(t)
	acme := f.orgs["acme"]

	got, _ := f.names(t, persondirectory.ListQuery{OrgID: acme, OrgRoles: []string{"owner"}})
	want(t, "acme owners", got, "olga")

	// Olga's roster row says admin; she is the owner, so only Ava matches.
	got, _ = f.names(t, persondirectory.ListQuery{OrgID: acme, OrgRoles: []string{"admin"}})
	want(t, "acme admins", got, "ava")

	got, _ = f.names(t, persondirectory.ListQuery{OrgID: acme, OrgRoles: []string{"billing_admin", "member"}})
	want(t, "acme billing admins + members", got, "ben", "carla", "dmitri")

	// No org: owners of real companies only — Carla owns her personal org
	// and must not appear.
	got, _ = f.names(t, persondirectory.ListQuery{OrgRoles: []string{"owner"}})
	want(t, "company owners", got, "ema", "olga")
}

func TestFilterPGTeamAndDescendants(t *testing.T) {
	f := openFilterFixture(t)
	acme := f.orgs["acme"]

	got, _ := f.names(t, persondirectory.ListQuery{OrgID: acme, TeamID: f.teams["engineering"]})
	want(t, "engineering direct", got, "ava")

	got, _ = f.names(t, persondirectory.ListQuery{OrgID: acme, TeamID: f.teams["engineering"], IncludeDescendants: true})
	want(t, "engineering incl. sub-teams", got, "ava", "carla")

	// A team of another organization cannot match inside acme even if a
	// caller skipped the handler's check.
	got, _ = f.names(t, persondirectory.ListQuery{OrgID: acme, TeamID: f.teams["ops"]})
	want(t, "globex team inside acme", got)
}

func TestFilterPGPlatformRole(t *testing.T) {
	f := openFilterFixture(t)
	u := f.users

	// "none": everybody except the holders.
	none := persondirectory.PlatformRoleFilter{Exclude: true, IDs: []uint{u["olga"], u["ava"]}}
	got, _ := f.names(t, persondirectory.ListQuery{PlatformRole: &none})
	want(t, "platform none", got, "ben", "carla", "dmitri", "ema", "zed")

	in := persondirectory.PlatformRoleFilter{IDs: []uint{u["olga"], u["zed"]}}
	got, _ = f.names(t, persondirectory.ListQuery{PlatformRole: &in})
	want(t, "platform in", got, "olga", "zed")

	nobody := persondirectory.PlatformRoleFilter{IDs: []uint{}}
	got, total := f.names(t, persondirectory.ListQuery{PlatformRole: &nobody})
	if total != 0 {
		t.Fatalf("empty IN set total = %d, want 0", total)
	}
	want(t, "platform in (empty)", got)
}

func TestFilterPGCombinedWithPagination(t *testing.T) {
	f := openFilterFixture(t)
	acme := f.orgs["acme"]
	u := f.users

	got, _ := f.names(t, persondirectory.ListQuery{
		OrgID: acme, OrgRoles: []string{"member"},
		TeamID: f.teams["engineering"], IncludeDescendants: true,
	})
	want(t, "acme members under engineering", got, "carla")

	// All five acme people, then the platform filter drops Ava; the total
	// counts the whole filtered set while the page holds two of them.
	staffless := persondirectory.PlatformRoleFilter{Exclude: true, IDs: []uint{u["ava"]}}
	all, total := f.names(t, persondirectory.ListQuery{OrgID: acme, PlatformRole: &staffless})
	want(t, "acme without ava", all, "ben", "carla", "dmitri", "olga")
	if total != 4 {
		t.Fatalf("total = %d, want 4", total)
	}
	page, total := f.names(t, persondirectory.ListQuery{OrgID: acme, PlatformRole: &staffless, Limit: 2, Offset: 2})
	if total != 4 || len(page) != 2 {
		t.Fatalf("page 2 = %v total %d, want 2 rows of 4", page, total)
	}
	// Sorted by name: ben, carla | dmitri, olga.
	want(t, "page 2", page, "dmitri", "olga")
}

func TestFilterPGTeamReads(t *testing.T) {
	f := openFilterFixture(t)
	ctx := context.Background()
	acme := f.orgs["acme"]

	if id, err := f.repo.ResolveOrganization(ctx, "org_fpg_acme"); err != nil || id != acme {
		t.Fatalf("resolve by public id = %d, %v", id, err)
	}
	if id, _ := f.repo.ResolveOrganization(ctx, fmt.Sprint(acme)); id != acme {
		t.Fatalf("resolve by id = %d", id)
	}
	if id, _ := f.repo.ResolveOrganization(ctx, "org_missing"); id != 0 {
		t.Fatalf("unknown org resolved to %d", id)
	}
	if id, _ := f.repo.ResolveTeam(ctx, acme, "team_fpg_research"); id != f.teams["research"] {
		t.Fatalf("resolve team = %d", id)
	}
	if id, _ := f.repo.ResolveTeam(ctx, acme, "team_fpg_ops"); id != 0 {
		t.Fatalf("globex team resolved inside acme: %d", id)
	}

	teams, err := f.repo.OrgTeams(ctx, acme)
	if err != nil {
		t.Fatalf("OrgTeams: %v", err)
	}
	paths := []string{}
	for _, tm := range teams {
		paths = append(paths, tm.Path)
	}
	want(t, "acme team paths", paths, "Engineering", "Engineering / Research", "Support")
	if teams[1].ParentID == nil || *teams[1].ParentID != f.teams["engineering"] || teams[1].Depth != 1 {
		t.Fatalf("research parent/depth = %v/%d", teams[1].ParentID, teams[1].Depth)
	}

	byUser, err := f.repo.TeamsForUsers(ctx, acme, []uint{f.users["carla"], f.users["ema"]})
	if err != nil {
		t.Fatalf("TeamsForUsers: %v", err)
	}
	if got := byUser[f.users["carla"]]; len(got) != 1 || got[0].Path != "Engineering / Research" {
		t.Fatalf("carla teams = %+v", got)
	}
	if got := byUser[f.users["ema"]]; len(got) != 0 {
		t.Fatalf("ema's globex team leaked into acme: %+v", got)
	}
}

// M1: an ARCHIVED sub-team whose only member sits nowhere else
// does not widen "include sub-teams" — Dmitri belongs only to an archived
// child of Engineering and must not be listed.
func TestFilterPGArchivedSubTeamDoesNotWidenDescendants(t *testing.T) {
	f := openFilterFixture(t)
	acme, eng := f.orgs["acme"], f.teams["engineering"]
	if err := f.db.Exec(`INSERT INTO teams (public_id, organization_id, name, slug, kind_id, parent_team_id, ancestor_ids, archived_at)
VALUES ('team_fpg_legacy', ?, 'Legacy', 'legacy', (SELECT id FROM team_kinds WHERE organization_id IS NULL AND key = 'team'), ?, CAST(? AS bigint[]), now())`,
		acme, eng, fmt.Sprintf("{%d}", eng)).Error; err != nil {
		t.Fatalf("seed archived sub-team: %v", err)
	}
	if err := f.db.Exec(`INSERT INTO team_members (public_id, team_id, user_id, role)
VALUES ('tm_fpg_legacy_dmitri', (SELECT id FROM teams WHERE public_id = 'team_fpg_legacy'), ?, 'member')`, f.users["dmitri"]).Error; err != nil {
		t.Fatalf("seed archived sub-team member: %v", err)
	}
	got, _ := f.names(t, persondirectory.ListQuery{OrgID: acme, TeamID: eng, IncludeDescendants: true})
	want(t, "engineering incl. live sub-teams", got, "ava", "carla")
}

// With an org filter, members DISABLED in that org are
// hidden by default (org_role and team filters included); include_disabled
// lists them, flagged with the date. Without an org filter nothing changes
// and rows carry no org state.
func TestFilterPGOrgDisabledHiddenUnlessIncluded(t *testing.T) {
	f := openFilterFixture(t)
	acme := f.orgs["acme"]
	if err := f.db.Exec(`UPDATE organization_members SET disabled_at = NOW() WHERE organization_id = ? AND user_id IN ?`,
		acme, []uint{f.users["carla"], f.users["dmitri"]}).Error; err != nil {
		t.Fatal(err)
	}

	got, total := f.names(t, persondirectory.ListQuery{OrgID: acme})
	want(t, "acme default", got, "ava", "ben", "olga")
	if total != 3 {
		t.Fatalf("default total = %d, want 3 (the count excludes disabled members too)", total)
	}
	got, _ = f.names(t, persondirectory.ListQuery{OrgID: acme, OrgRoles: []string{"member"}})
	want(t, "acme members default", got)
	got, _ = f.names(t, persondirectory.ListQuery{OrgID: acme, TeamID: f.teams["engineering"], IncludeDescendants: true})
	want(t, "engineering incl. sub-teams default", got, "ava")

	got, total = f.names(t, persondirectory.ListQuery{OrgID: acme, IncludeDisabled: true})
	want(t, "acme include_disabled", got, "ava", "ben", "carla", "dmitri", "olga")
	if total != 5 {
		t.Fatalf("include_disabled total = %d, want 5", total)
	}
	got, _ = f.names(t, persondirectory.ListQuery{OrgID: acme, OrgRoles: []string{"member"}, IncludeDisabled: true})
	want(t, "acme members include_disabled", got, "carla", "dmitri")

	// The flag and date are on the row, and only for the disabled members.
	res, err := f.repo.List(context.Background(), persondirectory.ListQuery{
		OrgID: acme, IncludeDisabled: true, Limit: 50, Sort: persondirectory.SortName, Window: testWindow(),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range res.People {
		disabled := p.ID == f.users["carla"] || p.ID == f.users["dmitri"]
		if p.OrgState == nil || p.OrgState.Disabled != disabled || (p.OrgState.DisabledAt != nil) != disabled {
			t.Fatalf("person %d org state = %+v, want disabled=%v with a date", p.ID, p.OrgState, disabled)
		}
	}

	// Disabled in acme says nothing about globex, and no org filter means no
	// narrowing and no org state (Carla and Dmitri are still listed).
	got, _ = f.names(t, persondirectory.ListQuery{})
	want(t, "no org filter", got, "ava", "ben", "carla", "dmitri", "ema", "olga", "zed")
	res, err = f.repo.List(context.Background(), persondirectory.ListQuery{Limit: 50, Sort: persondirectory.SortName, Window: testWindow()})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range res.People {
		if p.OrgState != nil {
			t.Fatalf("person %d carries org state %+v without an org filter", p.ID, p.OrgState)
		}
	}
	// include_disabled without an org filter has no effect.
	got, _ = f.names(t, persondirectory.ListQuery{IncludeDisabled: true})
	want(t, "include_disabled without org", got, "ava", "ben", "carla", "dmitri", "ema", "olga", "zed")
}
