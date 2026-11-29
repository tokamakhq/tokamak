package teamrepo

import (
	"context"
	"strconv"
	"testing"

	"tokamak/core/internal/domain/team"
)

// The hierarchy behaviour that only Postgres can demonstrate: the sibling
// unique index, SetTeamParent's single transaction over a subtree,
// and DISTINCT member counting across teams.
func TestHierarchyAgainstPostgres(t *testing.T) {
	repo, db := openTestRepo(t)
	ctx := context.Background()
	orgID, userID := seedOrgAndUser(t, db)
	kind := systemTeamKind(t, repo)

	seq := uint(0)
	mk := func(name, slug string, parent *uint, ancestors []uint) *team.Team {
		seq++
		tm := &team.Team{PublicID: "team_h_" + slug + "_" + strconv.FormatUint(uint64(seq), 10), OrganizationID: orgID, Name: name, Slug: slug, KindID: kind, ParentID: parent, AncestorIDs: ancestors}
		if err := repo.CreateTeam(ctx, tm); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return tm
	}
	eng := mk("Engineering", "engineering", nil, []uint{})
	platform := mk("Platform", "platform", &eng.ID, []uint{eng.ID})
	infra := mk("Infra", "infra", &platform.ID, []uint{eng.ID, platform.ID})
	business := mk("Business", "business", nil, []uint{})
	// Same slug under a different parent is fine.
	mk("Infra", "infra", &business.ID, []uint{business.ID})
	// Same slug under the same parent is not.
	dup := &team.Team{PublicID: "team_h_dup", OrganizationID: orgID, Name: "Infra", Slug: "infra", KindID: kind, ParentID: &platform.ID, AncestorIDs: []uint{eng.ID, platform.ID}}
	if err := repo.CreateTeam(ctx, dup); err == nil {
		t.Fatal("duplicate sibling slug must be refused")
	}

	// Round-trip of the array column.
	got, err := repo.GetTeamByID(ctx, infra.ID)
	if err != nil || got == nil || len(got.AncestorIDs) != 2 || got.AncestorIDs[0] != eng.ID || got.AncestorIDs[1] != platform.ID || got.ParentID == nil || *got.ParentID != platform.ID {
		t.Fatalf("round trip: %+v %v", got, err)
	}

	// Move Platform (with Infra) under Business in one transaction.
	if err := repo.SetTeamParent(ctx, platform.ID, &business.ID, map[uint][]uint{
		platform.ID: {business.ID},
		infra.ID:    {business.ID, platform.ID},
	}); err != nil {
		t.Fatalf("SetTeamParent: %v", err)
	}
	got, _ = repo.GetTeamByID(ctx, platform.ID)
	if got.ParentID == nil || *got.ParentID != business.ID || len(got.AncestorIDs) != 1 || got.AncestorIDs[0] != business.ID {
		t.Fatalf("moved parent: %+v", got)
	}
	got, _ = repo.GetTeamByID(ctx, infra.ID)
	if len(got.AncestorIDs) != 2 || got.AncestorIDs[0] != business.ID {
		t.Fatalf("moved child: %+v", got)
	}
	// Back to the root.
	if err := repo.SetTeamParent(ctx, platform.ID, nil, map[uint][]uint{platform.ID: {}, infra.ID: {platform.ID}}); err != nil {
		t.Fatalf("SetTeamParent root: %v", err)
	}
	got, _ = repo.GetTeamByID(ctx, platform.ID)
	if got.ParentID != nil || len(got.AncestorIDs) != 0 {
		t.Fatalf("root move: %+v", got)
	}

	// Distinct members across two teams: one person on both counts once.
	for _, id := range []uint{platform.ID, infra.ID} {
		if err := repo.UpsertTeamMember(ctx, &team.Member{PublicID: "tm_h_" + strconv.FormatUint(uint64(id), 10), TeamID: id, UserID: userID, Role: team.RoleMember}); err != nil {
			t.Fatalf("member: %v", err)
		}
	}
	n, err := repo.CountDistinctMembers(ctx, []uint{platform.ID, infra.ID})
	if err != nil || n != 1 {
		t.Fatalf("distinct members = %d %v", n, err)
	}
	rows, err := repo.ListTeamMembersMany(ctx, []uint{platform.ID, infra.ID})
	if err != nil || len(rows) != 2 {
		t.Fatalf("members many = %d %v", len(rows), err)
	}

	// Kinds: system rows visible, an org row scoped, shadowing resolves to the org's.
	kinds, err := repo.ListKinds(ctx, orgID, false)
	if err != nil || len(kinds) != 3 {
		t.Fatalf("system kinds = %d %v", len(kinds), err)
	}
	own := &team.Kind{OrganizationID: &orgID, Key: team.KindKeyTeam, Label: "Crew", SortOrder: 1}
	if err := repo.CreateKind(ctx, own); err != nil {
		t.Fatalf("create kind: %v", err)
	}
	k, err := repo.GetKindByKey(ctx, orgID, team.KindKeyTeam)
	if err != nil || k == nil || k.OrganizationID == nil || k.Label != "Crew" {
		t.Fatalf("shadowed kind must resolve to the org's: %+v %v", k, err)
	}
	k, _ = repo.GetKindByKey(ctx, orgID+1, team.KindKeyTeam)
	if k == nil || k.OrganizationID != nil {
		t.Fatalf("another org still sees the system kind: %+v", k)
	}
	if n, _ := repo.CountTeamsWithKind(ctx, kind); n != 5 {
		t.Fatalf("teams with system kind = %d", n)
	}
	if err := repo.SetTeamKind(ctx, infra.ID, own.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := repo.CountTeamsWithKind(ctx, own.ID); n != 1 {
		t.Fatalf("teams with own kind = %d", n)
	}
}
