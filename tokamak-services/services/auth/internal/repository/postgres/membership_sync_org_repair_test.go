package postgres

import (
	"context"
	"database/sql"
	"strconv"
	"testing"
)

// TestResyncRepairsAGrantWhoseOrgDegradedToNULL: outbox events are independent
// and unordered, so a team grant can land before its organization mirror row.
// replacePrincipalAtScope deliberately degrades organization_id to NULL in that
// window rather than failing the write on the FK — but the "already exact"
// short-circuit used to match on principal/scope/role alone, which made the
// degradation permanent: a later re-sync of the same role saw an exact match and
// returned without repairing it.
//
// That is not cosmetic. Every reader that scopes by organization — the API key's
// derived default team, and per-org custom roles — requires the column, so such
// a grant silently answers "no team" with nothing to distinguish it from a user
// who genuinely has none.
func TestResyncRepairsAGrantWhoseOrgDegradedToNULL(t *testing.T) {
	s := openTestStore(t)
	c := context.Background()

	owner := mustUser(t, s, "org-repair-owner", "org-repair-owner@example.invalid")
	member := mustUser(t, s, "org-repair-member", "org-repair-member@example.invalid")

	// The grant arrives BEFORE the organization mirror row, which is the whole
	// window this is about.
	if err := s.SyncTeamOwner(c, 80, owner.ID, 950); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncTeamMember(c, 80, member.ID, 950, "member"); err != nil {
		t.Fatal(err)
	}
	orgOf := func(userID int64) sql.NullInt64 {
		t.Helper()
		var got sql.NullInt64
		if err := s.db.QueryRowContext(c, `
SELECT organization_id FROM rbac_assignments
WHERE principal_kind = 'user' AND principal_id = $1 AND scope_kind = 'team' AND scope_id = 80`,
			strconv.FormatInt(userID, 10)).Scan(&got); err != nil {
			t.Fatalf("read assignment: %v", err)
		}
		return got
	}
	if got := orgOf(member.ID); got.Valid {
		t.Fatalf("organization_id = %d before the mirror row exists; want NULL", got.Int64)
	}

	// The org mirror catches up, and the membership is re-synced with the same
	// role — the ordinary steady-state write, and the only chance to repair.
	org := OrgMirror{ID: 950, PublicID: "org_0000000000000950", Slug: "org-repair", Name: "R"}
	if err := s.SyncOrganizationMirror(c, org); err != nil {
		t.Fatal(err)
	}
	for _, userID := range []int64{owner.ID, member.ID} {
		if err := s.SyncMembershipMirror(c, org.ID, userID, "member"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SyncTeamMember(c, 80, member.ID, 950, "member"); err != nil {
		t.Fatal(err)
	}

	got := orgOf(member.ID)
	if !got.Valid || got.Int64 != 950 {
		t.Fatalf("organization_id = %+v after re-sync; want 950", got)
	}

	// And the repair is not a rewrite treadmill: a third identical sync is still
	// recognised as exact and changes nothing.
	before, err := s.rbacVersion(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SyncTeamMember(c, 80, member.ID, 950, "member"); err != nil {
		t.Fatal(err)
	}
	after, err := s.rbacVersion(c)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("an already-exact re-sync bumped the rbac version %d -> %d", before, after)
	}
}
