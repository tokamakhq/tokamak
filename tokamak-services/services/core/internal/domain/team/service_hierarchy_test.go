package team

import (
	"context"
	"errors"
	"testing"

	"tokamak/contract/utils/platformerrors"
)

func seedTree(t *testing.T, store *fakeStore) {
	t.Helper()
	for _, tm := range fixtureTeams() {
		cp := tm
		store.teams[cp.ID] = &cp
		if cp.ID >= store.nextID {
			store.nextID = cp.ID + 1
		}
	}
}

func errType(err error) platformerrors.ErrorType {
	var pe *platformerrors.PlatformError
	if errors.As(err, &pe) {
		return pe.Type
	}
	return ""
}

func TestCreateTeamDefaultsToTheSystemTeamKindAtTheRoot(t *testing.T) {
	svc, store, _ := newService()
	created, err := svc.CreateTeam(context.Background(), 9, 1, "Overall", "")
	if err != nil {
		t.Fatal(err)
	}
	if created.KindID != 3 || created.ParentID != nil || len(created.AncestorIDs) != 0 {
		t.Fatalf("root default: %+v", created)
	}
	if store.teams[created.ID].KindID != 3 {
		t.Fatal("kind not persisted")
	}
}

func TestCreateTeamUnderAParentInheritsTheChainAndSuggestsAKind(t *testing.T) {
	svc, store, _ := newService()
	seedTree(t, store)
	created, err := svc.CreateTeamWithStructure(context.Background(), 9, 1, CreateTeamInput{Name: "Infra", ParentID: uptr(2)})
	if err != nil {
		t.Fatal(err)
	}
	if created.ParentID == nil || *created.ParentID != 2 || !equalIDs(created.AncestorIDs, []uint{1, 2}) {
		t.Fatalf("placement: %+v", created)
	}
	if created.KindID != 3 {
		t.Fatalf("a sub-department's child defaults to team, got kind %d", created.KindID)
	}
	// Under a department the suggested kind is sub-department.
	created, err = svc.CreateTeamWithStructure(context.Background(), 9, 1, CreateTeamInput{Name: "Data", ParentID: uptr(7)})
	if err != nil {
		t.Fatal(err)
	}
	if created.KindID != 2 {
		t.Fatalf("a department's child defaults to sub-department, got kind %d", created.KindID)
	}
}

func TestCreateTeamRefusesAParentFromAnotherOrgAndTooDeep(t *testing.T) {
	svc, store, mirror := newService()
	seedTree(t, store)
	if _, err := svc.CreateTeamWithStructure(context.Background(), 8, 1, CreateTeamInput{Name: "X", ParentID: uptr(2)}); errType(err) != platformerrors.ErrorTypeNotFound {
		t.Fatalf("cross-org parent must be a 404, got %v", err)
	}
	if len(mirror.ownerCalls) != 0 {
		t.Fatal("a refused placement must not seed RBAC")
	}
	// Robot Control is at depth 2; two more levels reach five; a sixth is refused.
	l4, err := svc.CreateTeamWithStructure(context.Background(), 9, 1, CreateTeamInput{Name: "L4", ParentID: uptr(3)})
	if err != nil {
		t.Fatal(err)
	}
	l5, err := svc.CreateTeamWithStructure(context.Background(), 9, 1, CreateTeamInput{Name: "L5", ParentID: uptr(l4.ID)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateTeamWithStructure(context.Background(), 9, 1, CreateTeamInput{Name: "L6", ParentID: uptr(l5.ID)}); errType(err) != platformerrors.ErrorTypeValidation {
		t.Fatalf("sixth level must be refused, got %v", err)
	}
}

func TestCreateTeamRefusesAKindTheOrgDoesNotOwn(t *testing.T) {
	svc, store, _ := newService()
	other := uint(4)
	store.kinds[50] = &Kind{ID: 50, OrganizationID: &other, Key: "squad", Label: "Squad"}
	if _, err := svc.CreateTeamWithStructure(context.Background(), 9, 1, CreateTeamInput{Name: "X", KindID: 50}); errType(err) != platformerrors.ErrorTypeValidation {
		t.Fatalf("foreign kind must be refused, got %v", err)
	}
	mine := uint(9)
	store.kinds[51] = &Kind{ID: 51, OrganizationID: &mine, Key: "squad", Label: "Squad"}
	created, err := svc.CreateTeamWithStructure(context.Background(), 9, 1, CreateTeamInput{Name: "X", KindID: 51})
	if err != nil || created.KindID != 51 {
		t.Fatalf("own kind must be accepted: %v %+v", err, created)
	}
}

func TestMoveTeamRewritesTheWholeSubtree(t *testing.T) {
	svc, store, _ := newService()
	seedTree(t, store)
	// Platform (2) with Robot Control (3) and Brain (4) moves under Business (7).
	moved, err := svc.MoveTeam(context.Background(), 9, 2, uptr(7))
	if err != nil {
		t.Fatal(err)
	}
	if *moved.ParentID != 7 || !equalIDs(moved.AncestorIDs, []uint{7}) {
		t.Fatalf("moved: %+v", moved)
	}
	if !equalIDs(store.teams[3].AncestorIDs, []uint{7, 2}) || !equalIDs(store.teams[4].AncestorIDs, []uint{7, 2}) {
		t.Fatalf("descendants not rewritten: %v %v", store.teams[3].AncestorIDs, store.teams[4].AncestorIDs)
	}
	if len(store.moveCalls) != 1 {
		t.Fatalf("one transactional write expected, got %v", store.moveCalls)
	}
	// Product (5) is untouched.
	if !equalIDs(store.teams[6].AncestorIDs, []uint{1, 5}) {
		t.Fatal("unrelated subtree changed")
	}
}

func TestMoveTeamToTheRootAndNoOpMoves(t *testing.T) {
	svc, store, _ := newService()
	seedTree(t, store)
	moved, err := svc.MoveTeam(context.Background(), 9, 6, nil) // Jan -> root
	if err != nil || moved.ParentID != nil || len(moved.AncestorIDs) != 0 {
		t.Fatalf("root move: %+v %v", moved, err)
	}
	// Zero means root too.
	if _, err := svc.MoveTeam(context.Background(), 9, 6, uptr(0)); err != nil || len(store.moveCalls) != 1 {
		t.Fatalf("a no-op move must not write: %v %v", err, store.moveCalls)
	}
}

func TestMoveTeamRefusesCyclesAndForeignParents(t *testing.T) {
	svc, store, _ := newService()
	seedTree(t, store)
	if _, err := svc.MoveTeam(context.Background(), 9, 1, uptr(4)); errType(err) != platformerrors.ErrorTypeValidation {
		t.Fatalf("cycle must be refused: %v", err)
	}
	if _, err := svc.MoveTeam(context.Background(), 8, 1, uptr(7)); errType(err) != platformerrors.ErrorTypeNotFound {
		t.Fatalf("a team from another org is not found: %v", err)
	}
	if len(store.moveCalls) != 0 {
		t.Fatal("nothing must be written")
	}
}

func TestDeleteAndArchiveRefuseWhileChildrenExist(t *testing.T) {
	svc, store, mirror := newService()
	seedTree(t, store)
	if err := svc.DeleteTeam(context.Background(), 9, 1); errType(err) != platformerrors.ErrorTypeConflict {
		t.Fatalf("delete with children must be a conflict: %v", err)
	}
	if len(mirror.purgeCalls) != 0 {
		t.Fatal("a refused delete must not purge RBAC")
	}
	if _, err := svc.ArchiveTeam(context.Background(), 9, 1); errType(err) != platformerrors.ErrorTypeConflict {
		t.Fatalf("archive with children must be a conflict: %v", err)
	}
	// A leaf deletes fine.
	if err := svc.DeleteTeam(context.Background(), 9, 6); err != nil {
		t.Fatal(err)
	}
	if !store.deleted[6] || len(mirror.purgeCalls) != 1 {
		t.Fatalf("leaf delete: %v %v", store.deleted, mirror.purgeCalls)
	}
}

func TestDeleteImpactCountsDistinctPeopleAcrossTheSubtree(t *testing.T) {
	svc, store, _ := newService()
	seedTree(t, store)
	add := func(teamID, userID uint) {
		_ = store.UpsertTeamMember(context.Background(), &Member{TeamID: teamID, UserID: userID, Role: RoleMember})
	}
	add(2, 100) // direct on Platform
	add(3, 101) // Robot Control
	add(3, 102) // Robot Control
	add(4, 102) // Brain — same person as above
	impact, err := svc.DeleteImpact(context.Background(), 9, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(impact.Children) != 2 || impact.DirectMembers != 1 || impact.DescendantMembers != 3 || !impact.AttributedKeysUnknown {
		t.Fatalf("impact: %+v", impact)
	}
}

func TestSubtreeIDsAndDescendantMemberCounts(t *testing.T) {
	svc, store, _ := newService()
	seedTree(t, store)
	_ = store.UpsertTeamMember(context.Background(), &Member{TeamID: 3, UserID: 1, Role: RoleMember})
	_ = store.UpsertTeamMember(context.Background(), &Member{TeamID: 4, UserID: 1, Role: RoleMember})
	_ = store.UpsertTeamMember(context.Background(), &Member{TeamID: 6, UserID: 2, Role: RoleMember})
	ids, err := svc.SubtreeIDs(context.Background(), 9, 1)
	if err != nil || len(ids) != 6 || ids[0] != 1 {
		t.Fatalf("subtree: %v %v", ids, err)
	}
	if _, err := svc.SubtreeIDs(context.Background(), 8, 1); errType(err) != platformerrors.ErrorTypeNotFound {
		t.Fatalf("cross-org subtree must be 404: %v", err)
	}
	tree, _ := svc.LoadTree(context.Background(), 9)
	counts, err := svc.DescendantMemberCounts(context.Background(), 9, tree)
	if err != nil {
		t.Fatal(err)
	}
	if counts[1] != 2 || counts[2] != 1 || counts[3] != 1 || counts[7] != 0 {
		t.Fatalf("counts: %v", counts)
	}
	direct, desc, err := svc.MemberCountsForTree(context.Background(), 9, tree)
	if err != nil || direct[1] != 0 || direct[3] != 1 || desc[1] != 2 || desc[6] != 1 {
		t.Fatalf("both counts: %v %v %v", direct, desc, err)
	}
}

func TestMemberCountsForTreeSkipsTheFoldWhenNothingIsNested(t *testing.T) {
	svc, store, _ := newService()
	store.teams[1] = &Team{ID: 1, OrganizationID: 9, Name: "A", Slug: "a", KindID: 3, AncestorIDs: []uint{}}
	store.teams[2] = &Team{ID: 2, OrganizationID: 9, Name: "B", Slug: "b", KindID: 3, AncestorIDs: []uint{}}
	_ = store.UpsertTeamMember(context.Background(), &Member{TeamID: 1, UserID: 1, Role: RoleMember})
	_ = store.UpsertTeamMember(context.Background(), &Member{TeamID: 1, UserID: 2, Role: RoleMember})
	tree, _ := svc.LoadTree(context.Background(), 9)
	direct, desc, err := svc.MemberCountsForTree(context.Background(), 9, tree)
	if err != nil || direct[1] != 2 || desc[1] != 2 || direct[2] != 0 || desc[2] != 0 {
		t.Fatalf("flat org: %v %v %v", direct, desc, err)
	}
}

func TestSetKindRelabelsOnly(t *testing.T) {
	svc, store, _ := newService()
	seedTree(t, store)
	_ = store.UpsertTeamMember(context.Background(), &Member{TeamID: 2, UserID: 1, Role: RoleMember})
	updated, err := svc.SetKind(context.Background(), 9, 2, 3)
	if err != nil || updated.KindID != 3 {
		t.Fatalf("set kind: %+v %v", updated, err)
	}
	if store.teams[2].ParentID == nil || len(store.members[2]) != 1 || len(store.teams[3].AncestorIDs) != 2 {
		t.Fatal("a relabel must touch nothing else")
	}
	if _, err := svc.SetKind(context.Background(), 9, 2, 999); errType(err) != platformerrors.ErrorTypeValidation {
		t.Fatalf("unknown kind: %v", err)
	}
}

func TestKindsLifecycle(t *testing.T) {
	svc, store, _ := newService()
	seedTree(t, store)
	k, err := svc.CreateKind(context.Background(), 9, "Squad", "Squad", "A small team", 0)
	if err != nil {
		t.Fatal(err)
	}
	if k.Key != "squad" || k.SortOrder != 100 || k.OrganizationID == nil || *k.OrganizationID != 9 {
		t.Fatalf("created: %+v", k)
	}
	if _, err := svc.CreateKind(context.Background(), 9, "squad", "Again", "", 0); errType(err) != platformerrors.ErrorTypeConflict {
		t.Fatalf("duplicate key must conflict: %v", err)
	}
	// Shadowing a system key is allowed (org label wins on resolution).
	if _, err := svc.CreateKind(context.Background(), 9, KindKeyTeam, "Crew", "", 5); err != nil {
		t.Fatalf("shadowing a system kind: %v", err)
	}
	kinds, _ := svc.ListKinds(context.Background(), 9, false)
	if len(kinds) != 5 {
		t.Fatalf("expected 3 system + 2 own, got %d", len(kinds))
	}
	label := "Pod"
	if u, err := svc.UpdateKind(context.Background(), 9, k.ID, &label, nil, nil); err != nil || u.Label != "Pod" {
		t.Fatalf("update: %+v %v", u, err)
	}
	// System kinds are read-only for the org.
	if _, err := svc.UpdateKind(context.Background(), 9, 1, &label, nil, nil); errType(err) != platformerrors.ErrorTypeNotFound {
		t.Fatalf("system kind must not be editable: %v", err)
	}
	// An in-use kind cannot be archived.
	if _, err := svc.SetKind(context.Background(), 9, 8, k.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.ArchiveKind(context.Background(), 9, k.ID); errType(err) != platformerrors.ErrorTypeConflict {
		t.Fatalf("in-use kind must conflict: %v", err)
	}
	if _, err := svc.SetKind(context.Background(), 9, 8, 3); err != nil {
		t.Fatal(err)
	}
	if err := svc.ArchiveKind(context.Background(), 9, k.ID); err != nil {
		t.Fatal(err)
	}
	if store.kinds[k.ID].ArchivedAt == nil {
		t.Fatal("not archived")
	}
	// An archived kind is no longer assignable.
	if _, err := svc.SetKind(context.Background(), 9, 8, k.ID); errType(err) != platformerrors.ErrorTypeValidation {
		t.Fatalf("archived kind must be refused: %v", err)
	}
}

func TestUnarchiveReturnsToTheRootWhenTheParentIsGone(t *testing.T) {
	svc, store, _ := newService()
	seedTree(t, store)
	// Archive Jan (leaf), then archive its parent Product (now childless), then
	// bring Jan back: Product is archived, so Jan comes back at the root.
	if _, err := svc.ArchiveTeam(context.Background(), 9, 6); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ArchiveTeam(context.Background(), 9, 5); err != nil {
		t.Fatal(err)
	}
	back, err := svc.UnarchiveTeam(context.Background(), 9, 6)
	if err != nil {
		t.Fatal(err)
	}
	if back.ParentID != nil || len(back.AncestorIDs) != 0 {
		t.Fatalf("unarchived under an archived parent must be a root: %+v", back)
	}
}
