package teamrepo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"testing"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"tokamak/core/internal/domain/team"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/dbschema"
)

// These tests run against a REAL Postgres, because the behaviour they cover is
// the database's, not the repository's: the ON CONFLICT arbiter on
// UpsertTeamMember and the partial unique index on teams.
//
// The in-memory fakeStore the domain tests use is a plain map with no
// constraint enforcement, so it cannot observe either. This closes that blind spot.
//
// Gated on TOKAMAK_CORE_TEST_DB_DSN so `go test ./...` needs no infrastructure,
// mirroring auth's testdb_test.go. Each run gets a throwaway schema with the
// real migrations applied, dropped on cleanup, so repeats never collide.
//
//	TOKAMAK_CORE_TEST_DB_DSN=postgres://tokamak:pass@localhost:5432/tokamak_db?sslmode=disable

func openTestRepo(t *testing.T) (*PostgresRepository, *gorm.DB) {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set; skipping DB-backed repository test")
	}

	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("generate schema suffix: %v", err)
	}
	schema := "core_test_" + hex.EncodeToString(raw)

	sep := "?"
	if containsRune(dsn, '?') {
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
	return NewPostgresRepository(db), db
}

func containsRune(s string, r rune) bool {
	for _, c := range s {
		if c == r {
			return true
		}
	}
	return false
}

// seedOrgAndUser creates the rows teams reference by foreign key.
func seedOrgAndUser(t *testing.T, db *gorm.DB) (orgID, userID uint) {
	t.Helper()
	if err := db.Exec(`INSERT INTO organizations (public_id, name, slug, is_default)
	                   VALUES ('org_pgtest', 'PG Test Org', 'pg-test-org', false)`).Error; err != nil {
		t.Fatalf("seed org: %v", err)
	}
	if err := db.Raw(`SELECT id FROM organizations WHERE public_id = 'org_pgtest'`).Scan(&orgID).Error; err != nil {
		t.Fatalf("read org id: %v", err)
	}
	// users is keyed by (issuer, subject) — it has no public_id.
	if err := db.Exec(`INSERT INTO users (issuer, subject, email, name)
	                   VALUES ('pgtest', 'pgtest-subject', 'pg-test@example.com', 'PG Test')`).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := db.Raw(`SELECT id FROM users WHERE subject = 'pgtest-subject'`).Scan(&userID).Error; err != nil {
		t.Fatalf("read user id: %v", err)
	}
	return orgID, userID
}

// A path that was untested: re-roling an existing member
// carries the row's primary key into an INSERT whose ON CONFLICT arbiter is
// (team_id, user_id). That is safe because both identify the SAME row — but
// only a real database can demonstrate it.
func TestUpsertTeamMemberRerolesInPlaceAgainstPostgres(t *testing.T) {
	repo, db := openTestRepo(t)
	ctx := context.Background()
	orgID, userID := seedOrgAndUser(t, db)

	tm := &team.Team{
		PublicID:       "team_pgtest",
		OrganizationID: orgID,
		Name:           "Platform",
		Slug:           "platform",
		KindID:         systemTeamKind(t, repo),
	}
	if err := repo.CreateTeam(ctx, tm); err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}

	member := &team.Member{
		PublicID: "tm_pgtest",
		TeamID:   tm.ID,
		UserID:   userID,
		Role:     team.RoleMember,
	}
	if err := repo.UpsertTeamMember(ctx, member); err != nil {
		t.Fatalf("initial insert: %v", err)
	}

	// Re-role repeatedly, carrying the primary key back in exactly as
	// team.Service.UpsertMember does.
	for _, role := range []team.Role{team.RoleMember, team.RoleAdmin, team.RoleMember, team.RoleAdmin} {
		existing, err := repo.GetTeamMembership(ctx, tm.ID, userID)
		if err != nil || existing == nil {
			t.Fatalf("GetTeamMembership before %s: %v (nil=%v)", role, err, existing == nil)
		}
		if err := repo.UpsertTeamMember(ctx, &team.Member{
			ID:       existing.ID,
			PublicID: existing.PublicID,
			TeamID:   tm.ID,
			UserID:   userID,
			JoinedAt: existing.JoinedAt,
			Role:     role,
		}); err != nil {
			t.Fatalf("re-role to %s must not raise a duplicate-key error: %v", role, err)
		}

		got, err := repo.GetTeamMembership(ctx, tm.ID, userID)
		if err != nil || got == nil {
			t.Fatalf("GetTeamMembership after %s: %v", role, err)
		}
		if got.Role != role {
			t.Fatalf("role = %s, want %s", got.Role, role)
		}

		var count int64
		if err := db.Model(&dbschema.TeamMember{}).
			Where("team_id = ? AND user_id = ?", tm.ID, userID).
			Count(&count).Error; err != nil {
			t.Fatalf("count: %v", err)
		}
		if count != 1 {
			t.Fatalf("rows for (team,user) = %d, want exactly 1", count)
		}
	}
}

// The partial index is what lets CreateTeam archive a half-made team and still
// let the caller retry with the same name.
func TestArchivedTeamReleasesItsSlugAgainstPostgres(t *testing.T) {
	repo, db := openTestRepo(t)
	kind := systemTeamKind(t, repo)
	ctx := context.Background()
	orgID, _ := seedOrgAndUser(t, db)

	first := &team.Team{PublicID: "team_pg1", OrganizationID: orgID, Name: "Platform", Slug: "platform", KindID: kind}
	if err := repo.CreateTeam(ctx, first); err != nil {
		t.Fatalf("create first: %v", err)
	}

	// While it is live, the slug is taken.
	dupe := &team.Team{PublicID: "team_pg2", OrganizationID: orgID, Name: "Platform", Slug: "platform", KindID: kind}
	if err := repo.CreateTeam(ctx, dupe); err == nil {
		t.Fatal("a second LIVE team with the same slug must be rejected")
	}

	// Archived, it is not.
	if err := repo.SetTeamArchived(ctx, first.ID, true); err != nil {
		t.Fatalf("archive: %v", err)
	}
	retry := &team.Team{PublicID: "team_pg3", OrganizationID: orgID, Name: "Platform", Slug: "platform", KindID: kind}
	if err := repo.CreateTeam(ctx, retry); err != nil {
		t.Fatalf("after archiving, the slug must be reusable: %v", err)
	}
}

// CountMembersByTeam replaced an N+1; it must still return one entry per team
// and omit teams with no members rather than inventing a zero row.
func TestCountMembersByTeamAgainstPostgres(t *testing.T) {
	repo, db := openTestRepo(t)
	kind := systemTeamKind(t, repo)
	ctx := context.Background()
	orgID, userID := seedOrgAndUser(t, db)

	withMember := &team.Team{PublicID: "team_pgA", OrganizationID: orgID, Name: "A", Slug: "a", KindID: kind}
	empty := &team.Team{PublicID: "team_pgB", OrganizationID: orgID, Name: "B", Slug: "b", KindID: kind}
	for _, tm := range []*team.Team{withMember, empty} {
		if err := repo.CreateTeam(ctx, tm); err != nil {
			t.Fatalf("create %s: %v", tm.Slug, err)
		}
	}
	if err := repo.UpsertTeamMember(ctx, &team.Member{
		PublicID: "tm_pgA", TeamID: withMember.ID, UserID: userID, Role: team.RoleOwner,
	}); err != nil {
		t.Fatalf("add member: %v", err)
	}

	counts, err := repo.CountMembersByTeam(ctx, []uint{withMember.ID, empty.ID})
	if err != nil {
		t.Fatalf("CountMembersByTeam: %v", err)
	}
	if counts[withMember.ID] != 1 {
		t.Fatalf("count = %d, want 1", counts[withMember.ID])
	}
	if _, present := counts[empty.ID]; present {
		t.Fatal("a team with no members must be absent from the map, not zero-valued")
	}
	_ = db
}

// ListTeamsForUser is a join the fakeStore cannot exercise: it must return
// only live teams of the given org the user is on, with the role from the
// roster row, and nothing from other orgs or archived teams.
func TestListTeamsForUserAgainstPostgres(t *testing.T) {
	repo, db := openTestRepo(t)
	ctx := context.Background()
	orgID, userID := seedOrgAndUser(t, db)

	if err := db.Exec(`INSERT INTO organizations (public_id, name, slug, is_default)
	                   VALUES ('org_pgtest_other', 'Other Org', 'pg-test-other', false)`).Error; err != nil {
		t.Fatalf("seed other org: %v", err)
	}
	var otherOrgID uint
	if err := db.Raw(`SELECT id FROM organizations WHERE public_id = 'org_pgtest_other'`).Scan(&otherOrgID).Error; err != nil {
		t.Fatalf("read other org id: %v", err)
	}

	mk := func(publicID string, org uint, name string) *team.Team {
		tm := &team.Team{PublicID: publicID, OrganizationID: org, Name: name, Slug: team.Slugify(name), KindID: systemTeamKind(t, repo)}
		if err := repo.CreateTeam(ctx, tm); err != nil {
			t.Fatalf("CreateTeam %s: %v", name, err)
		}
		return tm
	}
	mine := mk("team_pg_mine", orgID, "Mine")
	admin := mk("team_pg_admin", orgID, "Admin Here")
	archived := mk("team_pg_archived", orgID, "Archived")
	notMine := mk("team_pg_notmine", orgID, "Not Mine")
	otherOrg := mk("team_pg_other", otherOrgID, "Other Org Team")
	_ = notMine

	for i, tc := range []struct {
		tm   *team.Team
		role team.Role
	}{{mine, team.RoleMember}, {admin, team.RoleAdmin}, {archived, team.RoleMember}, {otherOrg, team.RoleMember}} {
		if err := repo.UpsertTeamMember(ctx, &team.Member{
			PublicID: fmt.Sprintf("tm_pg_%d", i), TeamID: tc.tm.ID, UserID: userID, Role: tc.role,
		}); err != nil {
			t.Fatalf("UpsertTeamMember: %v", err)
		}
	}
	if err := repo.SetTeamArchived(ctx, archived.ID, true); err != nil {
		t.Fatalf("SetTeamArchived: %v", err)
	}

	got, err := repo.ListTeamsForUser(ctx, orgID, userID)
	if err != nil {
		t.Fatalf("ListTeamsForUser: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected the two live teams the user is on, got %d: %+v", len(got), got)
	}
	// Ordered by name: "Admin Here" then "Mine".
	if got[0].Name != "Admin Here" || got[0].Role != team.RoleAdmin {
		t.Fatalf("first team = %s/%s, want Admin Here/admin", got[0].Name, got[0].Role)
	}
	if got[1].Name != "Mine" || got[1].Role != team.RoleMember || got[1].OrganizationID != orgID {
		t.Fatalf("second team = %+v", got[1])
	}

	none, err := repo.ListTeamsForUser(ctx, orgID, userID+1000)
	if err != nil {
		t.Fatalf("ListTeamsForUser (stranger): %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("a user on no team must get an empty list, got %+v", none)
	}
}

// systemTeamKind resolves the "team" kind the schema seeds; teams.kind_id is NOT
// NULL, so every row the tests insert needs one.
func systemTeamKind(t *testing.T, repo *PostgresRepository) uint {
	t.Helper()
	k, err := repo.GetKindByKey(context.Background(), 0, team.KindKeyTeam)
	if err != nil || k == nil {
		t.Fatalf("system team kind: %v (nil=%v)", err, k == nil)
	}
	return k.ID
}
