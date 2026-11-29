package postgres

import (
	"testing"
)

// seedOrg inserts an organization and returns its id. archived controls the
// archived_at column so tests can exercise IsOrgMember's archived-org exclusion.
func seedOrg(t *testing.T, store *Store, name string, archived bool) int64 {
	t.Helper()
	var id int64
	archivedAt := "NULL"
	if archived {
		archivedAt = "now()"
	}
	err := store.db.QueryRowContext(ctx(), `
INSERT INTO organizations (public_id, name, archived_at)
VALUES ($1, $2, `+archivedAt+`)
RETURNING id`, "org_"+name, name).Scan(&id)
	if err != nil {
		t.Fatalf("seed org %s: %v", name, err)
	}
	return id
}

// seedMembership inserts a membership row with the given status.
func seedMembership(t *testing.T, store *Store, orgID, userID int64, status string) {
	t.Helper()
	if _, err := store.db.ExecContext(ctx(), `
INSERT INTO memberships (organization_id, user_id, role_name, status)
VALUES ($1, $2, 'admin', $3)`, orgID, userID, status); err != nil {
		t.Fatalf("seed membership: %v", err)
	}
}

// TestIsOrgMember pins the predicate that authorizes pinning a new API key to
// an explicitly-requested org: only an ACTIVE, non-deleted membership in a
// non-archived org counts. Everything else (no row, inactive/soft-deleted
// membership, archived org, non-positive ids) must return false so a caller
// can never mint a key scoped to an org they don't actively belong to.
func TestIsOrgMember(t *testing.T) {
	store := openTestStore(t)

	member := mustUser(t, store, "member", "member@example.com")
	stranger := mustUser(t, store, "stranger", "stranger@example.com")

	activeOrg := seedOrg(t, store, "active", false)
	archivedOrg := seedOrg(t, store, "archived", true)

	seedMembership(t, store, activeOrg, member.ID, "active")
	seedMembership(t, store, archivedOrg, member.ID, "active")

	cases := []struct {
		name   string
		userID int64
		orgID  int64
		want   bool
	}{
		{"active member of active org", member.ID, activeOrg, true},
		{"non-member of org", stranger.ID, activeOrg, false},
		{"member of archived org excluded", member.ID, archivedOrg, false},
		{"zero user id", 0, activeOrg, false},
		{"zero org id", member.ID, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := store.IsOrgMember(ctx(), tc.userID, tc.orgID)
			if err != nil {
				t.Fatalf("IsOrgMember: %v", err)
			}
			if got != tc.want {
				t.Fatalf("IsOrgMember(%d, %d) = %v, want %v", tc.userID, tc.orgID, got, tc.want)
			}
		})
	}

	// An inactive membership must not count, even in an active org.
	inactiveUser := mustUser(t, store, "inactive", "inactive@example.com")
	seedMembership(t, store, activeOrg, inactiveUser.ID, "inactive")
	if got, err := store.IsOrgMember(ctx(), inactiveUser.ID, activeOrg); err != nil || got {
		t.Fatalf("inactive membership IsOrgMember = %v (err %v), want false", got, err)
	}
}
