package team

import (
	"context"
	"testing"
)

func uptr(v uint) *uint { return &v }

// fixtureTree builds
//
//	Engineering (1, department)
//	├── Platform (2, sub_department)
//	│   ├── Robot Control (3)
//	│   └── Brain (4)
//	└── Product (5, sub_department)
//	    └── Jan (6)
//	Business (7, department)
//	Overall (8)
func fixtureTeams() []Team {
	return []Team{
		{ID: 1, OrganizationID: 9, Name: "Engineering", Slug: "engineering", KindID: 1, AncestorIDs: []uint{}},
		{ID: 2, OrganizationID: 9, Name: "Platform", Slug: "platform", KindID: 2, ParentID: uptr(1), AncestorIDs: []uint{1}},
		{ID: 3, OrganizationID: 9, Name: "Robot Control", Slug: "robot-control", KindID: 3, ParentID: uptr(2), AncestorIDs: []uint{1, 2}},
		{ID: 4, OrganizationID: 9, Name: "Brain", Slug: "brain", KindID: 3, ParentID: uptr(2), AncestorIDs: []uint{1, 2}},
		{ID: 5, OrganizationID: 9, Name: "Product", Slug: "product", KindID: 2, ParentID: uptr(1), AncestorIDs: []uint{1}},
		{ID: 6, OrganizationID: 9, Name: "Jan", Slug: "jan", KindID: 3, ParentID: uptr(5), AncestorIDs: []uint{1, 5}},
		{ID: 7, OrganizationID: 9, Name: "Business", Slug: "business", KindID: 1, AncestorIDs: []uint{}},
		{ID: 8, OrganizationID: 9, Name: "Overall", Slug: "overall", KindID: 3, AncestorIDs: []uint{}},
	}
}

func ids(nodes []*Node) []uint {
	out := make([]uint, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.ID)
	}
	return out
}

func equalIDs(a, b []uint) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestTreeRootsChildrenAndDescendants(t *testing.T) {
	tr := NewTree(fixtureTeams())
	if got := ids(tr.Roots()); !equalIDs(got, []uint{7, 1, 8}) { // Business, Engineering, Overall — by name
		t.Fatalf("roots = %v", got)
	}
	if got := ids(tr.Children(1)); !equalIDs(got, []uint{2, 5}) {
		t.Fatalf("children(Engineering) = %v", got)
	}
	if got := ids(tr.Descendants(1)); !equalIDs(got, []uint{2, 4, 3, 5, 6}) { // Platform, Brain, Robot Control, Product, Jan
		t.Fatalf("descendants(Engineering) = %v", got)
	}
	if got := tr.SubtreeIDs(2); !equalIDs(got, []uint{2, 4, 3}) {
		t.Fatalf("subtree(Platform) = %v", got)
	}
	if got := tr.SubtreeIDs(8); !equalIDs(got, []uint{8}) {
		t.Fatalf("subtree(leaf) = %v", got)
	}
}

func TestTreePathsAndDepth(t *testing.T) {
	tr := NewTree(fixtureTeams())
	if got := tr.PathNames(3); len(got) != 3 || got[0] != "Engineering" || got[1] != "Platform" || got[2] != "Robot Control" {
		t.Fatalf("path names = %v", got)
	}
	if got := tr.PathSlug(3); got != "engineering/platform/robot-control" {
		t.Fatalf("path slug = %q", got)
	}
	if tr.Depth(3) != 2 || tr.Depth(1) != 0 || tr.Depth(8) != 0 {
		t.Fatalf("depths: %d %d %d", tr.Depth(3), tr.Depth(1), tr.Depth(8))
	}
	if n := tr.ResolveBySlugPath("engineering/platform/brain"); n == nil || n.ID != 4 {
		t.Fatalf("resolve path: %+v", n)
	}
	if n := tr.ResolveBySlugPath("/engineering/"); n == nil || n.ID != 1 {
		t.Fatalf("resolve trims slashes: %+v", n)
	}
	if tr.ResolveBySlugPath("platform") != nil {
		t.Fatal("a non-root slug must not resolve from the root")
	}
	if tr.SubtreeHeight(1) != 3 || tr.SubtreeHeight(8) != 1 {
		t.Fatalf("heights: %d %d", tr.SubtreeHeight(1), tr.SubtreeHeight(8))
	}
}

func TestTreeTreatsAMissingParentAsARoot(t *testing.T) {
	teams := fixtureTeams()[2:3] // Robot Control alone, parent 2 absent
	tr := NewTree(teams)
	if got := ids(tr.Roots()); !equalIDs(got, []uint{3}) {
		t.Fatalf("roots = %v", got)
	}
	if tr.Depth(3) != 0 {
		t.Fatalf("an orphan is a root, depth %d", tr.Depth(3))
	}
}

func TestValidateMoveRules(t *testing.T) {
	ctx := context.Background()
	tr := NewTree(fixtureTeams())

	if _, err := tr.ValidateMove(ctx, 1, uptr(1)); err == nil {
		t.Fatal("self-parent must be refused")
	}
	if _, err := tr.ValidateMove(ctx, 1, uptr(3)); err == nil {
		t.Fatal("moving under a descendant must be refused")
	}
	if _, err := tr.ValidateMove(ctx, 1, uptr(999)); err == nil {
		t.Fatal("unknown parent must be refused")
	}
	anc, err := tr.ValidateMove(ctx, 4, uptr(5)) // Brain -> Product
	if err != nil {
		t.Fatal(err)
	}
	if !equalIDs(anc, []uint{1, 5}) {
		t.Fatalf("ancestors = %v", anc)
	}
	anc, err = tr.ValidateMove(ctx, 4, nil) // Brain -> root
	if err != nil || len(anc) != 0 {
		t.Fatalf("root move: %v %v", anc, err)
	}
}

func TestValidateMoveEnforcesMaxDepth(t *testing.T) {
	ctx := context.Background()
	// A chain 10 -> 11 -> 12 -> 13 (depth 3 at the leaf) plus a two-level
	// subtree 20 -> 21. Moving 20 under 13 would put 21 at depth 5 (six
	// levels), which exceeds MaxDepth; moving 20 under 12 fits exactly.
	teams := []Team{
		{ID: 10, OrganizationID: 1, Name: "a", Slug: "a", AncestorIDs: []uint{}},
		{ID: 11, OrganizationID: 1, Name: "b", Slug: "b", ParentID: uptr(10), AncestorIDs: []uint{10}},
		{ID: 12, OrganizationID: 1, Name: "c", Slug: "c", ParentID: uptr(11), AncestorIDs: []uint{10, 11}},
		{ID: 13, OrganizationID: 1, Name: "d", Slug: "d", ParentID: uptr(12), AncestorIDs: []uint{10, 11, 12}},
		{ID: 20, OrganizationID: 1, Name: "x", Slug: "x", AncestorIDs: []uint{}},
		{ID: 21, OrganizationID: 1, Name: "y", Slug: "y", ParentID: uptr(20), AncestorIDs: []uint{20}},
	}
	tr := NewTree(teams)
	if _, err := tr.ValidateMove(ctx, 20, uptr(13)); err == nil {
		t.Fatal("six levels must be refused")
	}
	if _, err := tr.ValidateMove(ctx, 20, uptr(12)); err != nil {
		t.Fatalf("five levels must be allowed: %v", err)
	}
}

func TestSuggestedChildKind(t *testing.T) {
	if SuggestedChildKindKey(KindKeyDepartment) != KindKeySubDepartment {
		t.Fatal("a department's child defaults to sub-department")
	}
	if SuggestedChildKindKey(KindKeySubDepartment) != KindKeyTeam || SuggestedChildKindKey("") != KindKeyTeam {
		t.Fatal("anything else defaults to team")
	}
}

func TestValidateKindKey(t *testing.T) {
	ctx := context.Background()
	if k, err := ValidateKindKey(ctx, " Squad_2 "); err != nil || k != "squad_2" {
		t.Fatalf("got %q %v", k, err)
	}
	for _, bad := range []string{"", "2squad", "Squad-2", "has space", "x_________________________________________"} {
		if _, err := ValidateKindKey(ctx, bad); err == nil {
			t.Fatalf("%q must be refused", bad)
		}
	}
}
