package rbac

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ptr(v uint) *uint { return &v }

func TestRoleNameRank_HighestWins(t *testing.T) {
	cases := []struct {
		a, b RoleName
		want RoleName
	}{
		{RoleOwner, RoleAdmin, RoleOwner},
		{RoleAdmin, RoleMember, RoleAdmin},
		{RoleMember, RoleMember, RoleMember},
		{"qa_reviewer", RoleMember, RoleMember}, // custom role rank 0 loses to Member
		{"qa_reviewer", "qa_reviewer", "qa_reviewer"},
	}
	for _, c := range cases {
		t.Run(string(c.a)+"_vs_"+string(c.b), func(t *testing.T) {
			ar, br := c.a.Rank(), c.b.Rank()
			if ar >= br {
				assert.Equal(t, c.want, c.a)
			} else {
				assert.Equal(t, c.want, c.b)
			}
		})
	}
}

func TestScopeKey_StableAcrossNilAndZero(t *testing.T) {
	require.Equal(t, "platform:", Scope{Kind: ScopePlatform}.Key())
	require.Equal(t, "team:42", Scope{Kind: ScopeTeam, ID: ptr(42)}.Key())
	// Nil ID at non-platform scope is still distinct from id=0 — the
	// engine doesn't enforce that here; it's a DB invariant.
	require.Equal(t, "team:0", Scope{Kind: ScopeTeam, ID: ptr(0)}.Key())
}

func TestScopeEqual(t *testing.T) {
	require.True(t, Scope{Kind: ScopePlatform}.Equal(Scope{Kind: ScopePlatform}))
	require.True(t, Scope{Kind: ScopeTeam, ID: ptr(7)}.Equal(Scope{Kind: ScopeTeam, ID: ptr(7)}))
	require.False(t, Scope{Kind: ScopeTeam, ID: ptr(7)}.Equal(Scope{Kind: ScopeTeam, ID: ptr(8)}))
	require.False(t, Scope{Kind: ScopeTeam, ID: ptr(7)}.Equal(Scope{Kind: ScopeOrg, ID: ptr(7)}))
}

func TestSnapshot_Can_TruthTable(t *testing.T) {
	teamScope := Scope{Kind: ScopeTeam, ID: ptr(1)}
	otherTeam := Scope{Kind: ScopeTeam, ID: ptr(2)}
	snap := &Snapshot{
		Assignments: []Assignment{
			{RoleID: 10, RoleName: RoleAdmin, ScopeKind: ScopeTeam, ScopeID: ptr(1)},
		},
		Permissions: map[string]map[string]bool{
			teamScope.Key(): {
				"team.wiki.read":          true,
				"team.wiki.write":         true,
				"team.automation.execute": true,
			},
		},
	}

	assert.True(t, snap.Can(teamScope, "team.wiki.read"))
	assert.True(t, snap.Can(teamScope, "team.automation.execute"))
	assert.False(t, snap.Can(teamScope, "team.delete"))          // not granted
	assert.False(t, snap.Can(otherTeam, "team.wiki.read"))       // wrong team
	assert.False(t, (*Snapshot)(nil).Can(teamScope, "anything")) // nil safety
	assert.True(t, snap.CanAny(teamScope, "team.delete", "team.wiki.read"))
	assert.False(t, snap.CanAny(teamScope, "team.delete", "team.x.y"))
}

func TestSnapshot_Resolve_HighestWins(t *testing.T) {
	teamScope := Scope{Kind: ScopeTeam, ID: ptr(1)}
	snap := &Snapshot{
		Assignments: []Assignment{
			{RoleID: 1, RoleName: RoleMember, ScopeKind: ScopeTeam, ScopeID: ptr(1)},
			{RoleID: 2, RoleName: RoleAdmin, ScopeKind: ScopeTeam, ScopeID: ptr(1)},
			{RoleID: 3, RoleName: RoleAdmin, ScopeKind: ScopeTeam, ScopeID: ptr(2)},
		},
	}
	require.Equal(t, RoleAdmin, snap.Resolve(teamScope))
	require.Equal(t, RoleAdmin, snap.Resolve(Scope{Kind: ScopeTeam, ID: ptr(2)}))
	require.Equal(t, RoleName(""), snap.Resolve(Scope{Kind: ScopeTeam, ID: ptr(99)}))
}

func TestSnapshot_HasMinimumRole(t *testing.T) {
	teamScope := Scope{Kind: ScopeTeam, ID: ptr(1)}
	snap := &Snapshot{
		Assignments: []Assignment{
			{RoleName: RoleAdmin, ScopeKind: ScopeTeam, ScopeID: ptr(1)},
		},
	}
	require.True(t, snap.HasMinimumRole(teamScope, RoleAdmin))
	require.True(t, snap.HasMinimumRole(teamScope, RoleMember))
	require.False(t, snap.HasMinimumRole(teamScope, RoleOwner))
	// Custom role names are never accepted as a minimum gate.
	require.False(t, snap.HasMinimumRole(teamScope, "qa_reviewer"))
}

func TestSnapshot_AssignmentsAt(t *testing.T) {
	teamScope := Scope{Kind: ScopeTeam, ID: ptr(1)}
	snap := &Snapshot{
		Assignments: []Assignment{
			{ID: 1, RoleName: RoleAdmin, ScopeKind: ScopeTeam, ScopeID: ptr(1)},
			{ID: 2, RoleName: RoleMember, ScopeKind: ScopeTeam, ScopeID: ptr(2)},
			{ID: 3, RoleName: RoleAdmin, ScopeKind: ScopeTeam, ScopeID: ptr(1)},
		},
	}
	got := snap.AssignmentsAt(teamScope)
	require.Len(t, got, 2)
	require.ElementsMatch(t, []uint{1, 3}, []uint{got[0].ID, got[1].ID})
}

func TestSnapshot_Scopes_DeduplicatesAndIncludesAll(t *testing.T) {
	snap := &Snapshot{
		Assignments: []Assignment{
			{ScopeKind: ScopeTeam, ScopeID: ptr(1)},
			{ScopeKind: ScopeTeam, ScopeID: ptr(1)},
			{ScopeKind: ScopeOrg, ScopeID: ptr(7)},
			{ScopeKind: ScopePlatform, ScopeID: nil},
		},
	}
	got := snap.Scopes()
	require.Len(t, got, 3)
}
