package team

import (
	"context"
	"regexp"
	"sort"
	"strings"
	"time"
)

// MaxDepth is how many levels a structure may have: a root and up to four
// ancestors beneath it (ck_teams_max_depth). Five is
// what Linear allows on its deepest plan and more than any customer has asked
// for; the constant is here so the domain answers with a clear 400 before
// Postgres answers with a CHECK violation.
const MaxDepth = 5

// Kind is the table-driven label a team carries. A kind with a nil
// OrganizationID is a system kind every organization sees; one with an
// organization id belongs to that organization alone.
//
// Kind is descriptive only. It decides a badge and a default grouping level in
// Insights, never authorization, attribution or where a team may sit.
type Kind struct {
	ID             uint
	OrganizationID *uint
	Key            string
	Label          string
	Description    string
	SortOrder      int
	ArchivedAt     *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// IsSystem reports whether the kind is one of the seeded, org-independent ones.
func (k *Kind) IsSystem() bool { return k != nil && k.OrganizationID == nil }

// The three system kind keys seeded by the schema. KindKeyTeam is what every
// pre-existing team was backfilled to and what a new team without an explicit
// kind gets.
const (
	KindKeyDepartment    = "department"
	KindKeySubDepartment = "sub_department"
	KindKeyTeam          = "team"

	MaxKindKeyLength   = 40
	MaxKindLabelLength = 80
)

var kindKeyRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

// ValidateKindKey checks an organization-defined kind key against the CHECK
// constraint in the schema so the caller gets a 400 and not a 500.
func ValidateKindKey(ctx context.Context, key string) (string, error) {
	key = strings.TrimSpace(strings.ToLower(key))
	if key == "" {
		return "", validationError(ctx, "kind key is required", "b1c1b4c9-6d7e-4b47-9d1b-1b3c2a8f4d01")
	}
	if !kindKeyRE.MatchString(key) {
		return "", validationError(ctx, "kind key must be lowercase letters, digits or underscores, starting with a letter, at most 40 characters", "5a3f9c2e-8e1d-4a6b-9c7f-2d4e6b8a0c13")
	}
	return key, nil
}

// ValidateKindLabel bounds the human-readable label.
func ValidateKindLabel(ctx context.Context, label string) (string, error) {
	label = strings.TrimSpace(label)
	if label == "" {
		return "", validationError(ctx, "kind label is required", "0e7a6d5c-4b3a-4f21-8e9d-7c6b5a4f3e22")
	}
	if len(label) > MaxKindLabelLength {
		return "", validationError(ctx, "kind label is too long", "9d8c7b6a-5f4e-4d3c-b2a1-0f9e8d7c6b35")
	}
	return label, nil
}

// SuggestedChildKindKey is the default kind the UI proposes for a new team
// under a parent of the given kind. A department's child is usually a
// sub-department; anything else's child is usually a team. It is a hint the
// admin may override — nothing enforces it.
func SuggestedChildKindKey(parentKindKey string) string {
	if parentKindKey == KindKeyDepartment {
		return KindKeySubDepartment
	}
	return KindKeyTeam
}

// Node is a team placed in its organization's tree with the derived facts the
// API and the UI need: its path from the root, its children, and the members
// of everything beneath it.
type Node struct {
	Team
	Children []*Node
}

// Tree is an organization's teams indexed for hierarchy questions. Build it
// from ListTeams once per request; every question it answers is then a map
// lookup, so the handlers never ask the database "who is under X" per row.
type Tree struct {
	byID     map[uint]*Node
	children map[uint][]*Node
	roots    []*Node
}

// NewTree indexes the teams. A team whose parent is missing from the list
// (archived, or filtered out by the caller) is treated as a root so the tree
// never loses a node; the service keeps that from happening for live data by
// refusing to archive a parent with live children.
func NewTree(teams []Team) *Tree {
	t := &Tree{byID: make(map[uint]*Node, len(teams)), children: make(map[uint][]*Node)}
	for i := range teams {
		n := &Node{Team: teams[i]}
		t.byID[n.ID] = n
	}
	for _, n := range t.byID {
		if n.ParentID != nil {
			if p, ok := t.byID[*n.ParentID]; ok {
				p.Children = append(p.Children, n)
				t.children[p.ID] = p.Children
				continue
			}
		}
		t.roots = append(t.roots, n)
	}
	sortNodes(t.roots)
	for id, kids := range t.children {
		sortNodes(kids)
		t.children[id] = kids
		t.byID[id].Children = kids
	}
	return t
}

func sortNodes(nodes []*Node) {
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Name != nodes[j].Name {
			return strings.ToLower(nodes[i].Name) < strings.ToLower(nodes[j].Name)
		}
		return nodes[i].ID < nodes[j].ID
	})
}

// Roots returns the top-level nodes, sorted by name.
func (t *Tree) Roots() []*Node { return t.roots }

// Node returns the node for a team id, or nil.
func (t *Tree) Node(id uint) *Node {
	if t == nil {
		return nil
	}
	return t.byID[id]
}

// Children returns the direct children of id, sorted by name.
func (t *Tree) Children(id uint) []*Node {
	if t == nil {
		return nil
	}
	return t.children[id]
}

// Descendants returns every team beneath id, depth-first, EXCLUDING id itself.
func (t *Tree) Descendants(id uint) []*Node {
	var out []*Node
	var walk func(uint)
	walk = func(x uint) {
		for _, c := range t.children[x] {
			out = append(out, c)
			walk(c.ID)
		}
	}
	walk(id)
	return out
}

// SubtreeIDs returns id followed by every descendant id — the set a
// "team and its sub-teams" read filters on.
func (t *Tree) SubtreeIDs(id uint) []uint {
	out := []uint{id}
	for _, d := range t.Descendants(id) {
		out = append(out, d.ID)
	}
	return out
}

// Ancestors returns the path from the root down to id's parent, using the
// tree rather than the stored ancestor_ids so a freshly built tree and the
// column can be checked against each other in tests.
func (t *Tree) Ancestors(id uint) []*Node {
	var chain []*Node
	n := t.byID[id]
	for n != nil && n.ParentID != nil {
		p := t.byID[*n.ParentID]
		if p == nil {
			break
		}
		chain = append([]*Node{p}, chain...)
		n = p
	}
	return chain
}

// Depth is the number of ancestors above id: 0 for a root.
func (t *Tree) Depth(id uint) int { return len(t.Ancestors(id)) }

// PathNames returns the names from the root to id inclusive.
func (t *Tree) PathNames(id uint) []string {
	var out []string
	for _, a := range t.Ancestors(id) {
		out = append(out, a.Name)
	}
	if n := t.byID[id]; n != nil {
		out = append(out, n.Name)
	}
	return out
}

// PathIDs returns the ids from the root to id inclusive.
func (t *Tree) PathIDs(id uint) []uint {
	var out []uint
	for _, a := range t.Ancestors(id) {
		out = append(out, a.ID)
	}
	if n := t.byID[id]; n != nil {
		out = append(out, n.ID)
	}
	return out
}

// PathSlug joins the slugs from the root to id with "/": the spelling the CLI
// accepts for --team and the API-key picker shows under a name.
func (t *Tree) PathSlug(id uint) string {
	var parts []string
	for _, a := range t.Ancestors(id) {
		parts = append(parts, a.Slug)
	}
	if n := t.byID[id]; n != nil {
		parts = append(parts, n.Slug)
	}
	return strings.Join(parts, "/")
}

// IsDescendant reports whether candidate sits anywhere beneath ancestor.
func (t *Tree) IsDescendant(ancestor, candidate uint) bool {
	for _, a := range t.Ancestors(candidate) {
		if a.ID == ancestor {
			return true
		}
	}
	return false
}

// SubtreeHeight is the number of levels in id's subtree counting id itself:
// 1 for a leaf. Used to check that a move keeps the deepest descendant within
// MaxDepth.
func (t *Tree) SubtreeHeight(id uint) int {
	h := 1
	for _, c := range t.children[id] {
		if ch := t.SubtreeHeight(c.ID) + 1; ch > h {
			h = ch
		}
	}
	return h
}

// ResolveBySlugPath finds a team by its "/"-separated slug path
// ("engineering/platform/infra"). Exact from the root; returns nil when no
// team sits at that path.
func (t *Tree) ResolveBySlugPath(path string) *Node {
	parts := strings.Split(strings.Trim(strings.TrimSpace(path), "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return nil
	}
	level := t.roots
	var cur *Node
	for _, p := range parts {
		cur = nil
		for _, n := range level {
			if n.Slug == p {
				cur = n
				break
			}
		}
		if cur == nil {
			return nil
		}
		level = t.children[cur.ID]
	}
	return cur
}

// ValidateMove checks that team may be placed under newParent (nil = root):
// same organization, not itself, not one of its own descendants, and the
// resulting depth of its deepest descendant still within MaxDepth. It returns
// the ancestor ids the moved team would carry.
func (t *Tree) ValidateMove(ctx context.Context, teamID uint, newParent *uint) ([]uint, error) {
	n := t.byID[teamID]
	if n == nil {
		return nil, notFoundError(ctx, "team not found", "3c1d2e4f-5a6b-4c7d-8e9f-0a1b2c3d4e51")
	}
	if newParent == nil {
		return []uint{}, nil
	}
	if *newParent == teamID {
		return nil, validationError(ctx, "a team cannot be its own parent", "7f6e5d4c-3b2a-4190-8f7e-6d5c4b3a2f62")
	}
	p := t.byID[*newParent]
	if p == nil {
		return nil, notFoundError(ctx, "parent team not found", "a9b8c7d6-e5f4-4321-9a8b-7c6d5e4f3a73")
	}
	if p.OrganizationID != n.OrganizationID {
		return nil, notFoundError(ctx, "parent team not found", "c5d4e3f2-a1b0-4987-8c7d-6e5f4a3b2c84")
	}
	if p.IsArchived() {
		return nil, validationError(ctx, "the parent team is archived", "e1f2a3b4-c5d6-4e7f-8a9b-0c1d2e3f4a95")
	}
	if t.IsDescendant(teamID, *newParent) {
		return nil, validationError(ctx, "a team cannot be moved under one of its own sub-teams", "2b3c4d5e-6f7a-4b8c-9d0e-1f2a3b4c5d06")
	}
	ancestors := append(t.PathIDs(*newParent)[:0:0], t.PathIDs(*newParent)...)
	// len(ancestors) is the new parent's level counted from 1 (PathIDs
	// includes the parent itself); SubtreeHeight counts the moved team as 1.
	// Their sum is the level of the deepest team after the move, so exactly
	// MaxDepth passes and MaxDepth+1 is refused (TestValidateMoveEnforcesMaxDepth).
	if len(ancestors)+t.SubtreeHeight(teamID) > MaxDepth {
		return nil, validationError(ctx, "the structure would be deeper than 5 levels", "8c9d0e1f-2a3b-4c5d-8e6f-7a8b9c0d1e17")
	}
	return ancestors, nil
}
