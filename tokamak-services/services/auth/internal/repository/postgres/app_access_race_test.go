package postgres

import (
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"tokamak/auth/internal/domain/appaccess"
	"tokamak/auth/internal/domain/mcpgrant"
)

// TestLeavingAnOrganizationEndsConsent: a delegation does not survive its
// member leaving, by any path, so being restored later needs fresh consent.
func TestLeavingAnOrganizationEndsConsent(t *testing.T) {
	store := openTestStore(t)
	org := seedOrg(t, store, "leave-org", false)
	alice := verifiedHuman(t, store, "leave-alice", "alice@leave.example")
	seedMembership(t, store, org, alice, "active")
	if err := store.SetApplicationEnabled(ctx(), org, "example-app", true, alice); err != nil {
		t.Fatal(err)
	}
	var alicePublic string
	if err := store.db.QueryRowContext(ctx(), `SELECT public_id FROM users WHERE id = $1`, alice).Scan(&alicePublic); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	delegate := func() appaccess.Delegation {
		t.Helper()
		d, err := store.CreateDelegation(ctx(), appaccess.Delegation{ID: uuid.NewString(), OrganizationID: org, UserID: alice, ApplicationID: "example-app",
			Scopes: []string{"tokamak.usage.read"}, CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	revoked := func(id string) bool {
		t.Helper()
		var gone bool
		if err := store.db.QueryRowContext(ctx(), `SELECT revoked_at IS NOT NULL FROM application_delegations WHERE id::text = $1`, id).Scan(&gone); err != nil {
			t.Fatal(err)
		}
		return gone
	}

	// Removed by the core mirror, then restored by it before the consent
	// would have expired: the application may not act for her again.
	first := delegate()
	if err := store.SyncOrgMemberRemoval(ctx(), org, alice); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncMembershipMirror(ctx(), org, alice, "member"); err != nil {
		t.Fatal(err)
	}
	if !revoked(first.ID) {
		t.Fatal("a delegation survived its member's removal")
	}
	if _, err := store.ResolveDelegatedMember(ctx(), org, "example-app", alicePublic, time.Now()); !errors.Is(err, mcpgrant.ErrDelegation) {
		t.Fatalf("restored member acted for without fresh consent: %v", err)
	}

	// A soft removal (status or deleted_at) ends it too.
	second := delegate()
	if _, err := store.db.ExecContext(ctx(), `UPDATE memberships SET status = 'suspended' WHERE organization_id = $1 AND user_id = $2`, org, alice); err != nil {
		t.Fatal(err)
	}
	if !revoked(second.ID) {
		t.Fatal("a delegation survived its membership turning inactive")
	}
}

// TestRoleAssignmentUpdatesAreEvents: renewing an assignment (Store.Assign
// upserts expires_at) and moving its expiry into the past are role changes
// in the feed; an update that changes nothing about the role is not.
func TestRoleAssignmentUpdatesAreEvents(t *testing.T) {
	store := openTestStore(t)
	org := seedOrg(t, store, "roles-org", false)
	u := verifiedHuman(t, store, "roles-u", "u@roles.example")
	seedMembership(t, store, org, u, "active")
	var roleID int64
	if err := store.db.QueryRowContext(ctx(), `SELECT id FROM rbac_role_definitions WHERE scope_kind = 'org' ORDER BY id LIMIT 1`).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	_, start := readAll(t, store, org, appaccess.Cursor{})
	assignment := newRBACPublicID("rba")
	if _, err := store.db.ExecContext(ctx(), `INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, scope_id, organization_id, expires_at)
 VALUES ($1, 'user', $2, $3, 'org', $4, $4, now() - interval '1 hour')`, assignment, strconv.FormatInt(u, 10), roleID, org); err != nil {
		t.Fatal(err)
	}
	update := func(set string) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx(), `UPDATE rbac_assignments SET `+set+` WHERE public_id = $1`, assignment); err != nil {
			t.Fatal(err)
		}
	}
	update(`expires_at = now() + interval '1 day'`)  // renewed after it lapsed
	update(`granted_at = now()`)                     // nothing about the role
	update(`expires_at = now() + interval '2 days'`) // expiry moved
	update(`expires_at = now() - interval '1 minute'`)
	update(`expires_at = NULL`)

	events, _ := readAll(t, store, org, start)
	want := []string{"role.granted", "role.granted", "role.revoked", "role.granted"}
	if got := eventKinds(events); !slices.Equal(got, want) {
		t.Fatalf("assignment updates = %v, want %v (an expired insert is not a grant)", got, want)
	}
	if events[0].Data["assignment_id"] != assignment || events[0].Data["expires_at"] == nil || events[3].Data["expires_at"] != nil {
		t.Fatalf("payloads carry the expiry: %+v / %+v", events[0].Data, events[3].Data)
	}
}

// TestIssuanceSeesTheDisableItWaitedFor: a directory token or a delegation
// requested while the application is being disabled waits for the
// organization lock and then sees the application disabled. Checked in the
// statement that waited, it saw the enablement as of before the wait and
// left a live credential behind the revocation sweep.
func TestIssuanceSeesTheDisableItWaitedFor(t *testing.T) {
	store := openTestStore(t)
	org := seedOrg(t, store, "race-org", false)
	alice := verifiedHuman(t, store, "race-alice", "alice@race.example")
	seedMembership(t, store, org, alice, "active")
	now := time.Now().UTC()

	for _, kind := range []string{"directory token", "delegation"} {
		if err := store.SetApplicationEnabled(ctx(), org, "example-app", true, alice); err != nil {
			t.Fatal(err)
		}
		// The disable, held open: SetApplicationEnabled's own statements.
		disable, err := store.db.BeginTx(ctx(), nil)
		if err != nil {
			t.Fatal(err)
		}
		// A failure below must not leave the lock held under cleanup.
		t.Cleanup(func() { _ = disable.Rollback() })
		for _, q := range []string{
			`SELECT 1 FROM organizations WHERE id = $1 FOR UPDATE`,
			`DELETE FROM organization_applications WHERE organization_id = $1 AND application_id = 'example-app'`,
			`UPDATE directory_tokens SET revoked_at = now() WHERE organization_id = $1 AND revoked_at IS NULL`,
			`UPDATE application_delegations SET revoked_at = now() WHERE organization_id = $1 AND revoked_at IS NULL`,
		} {
			if _, err := disable.ExecContext(ctx(), q, org); err != nil {
				t.Fatal(err)
			}
		}
		done := make(chan error, 1)
		go func() {
			var err error
			if kind == "directory token" {
				_, err = store.CreateDirectoryToken(ctx(), appaccess.DirectoryToken{ID: uuid.NewString(), OrganizationID: org, ApplicationID: "example-app",
					Name: "sync", TokenHash: "race-" + uuid.NewString(), CreatedBy: alice, CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour)})
			} else {
				_, err = store.CreateDelegation(ctx(), appaccess.Delegation{ID: uuid.NewString(), OrganizationID: org, UserID: alice, ApplicationID: "example-app",
					Scopes: []string{"tokamak.usage.read"}, CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour)})
			}
			done <- err
		}()
		select {
		case err := <-done:
			t.Fatalf("%s did not wait for the disable: %v", kind, err)
		case <-time.After(300 * time.Millisecond):
		}
		if err := disable.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, appaccess.ErrNotEnabled) {
			t.Fatalf("%s issued across a disable: %v", kind, err)
		}
	}
	var live int
	if err := store.db.QueryRowContext(ctx(), `SELECT (SELECT count(*) FROM directory_tokens WHERE organization_id = $1 AND revoked_at IS NULL)
 + (SELECT count(*) FROM application_delegations WHERE organization_id = $1 AND revoked_at IS NULL)`, org).Scan(&live); err != nil || live != 0 {
		t.Fatalf("live credentials after the disables: %d %v", live, err)
	}
}

// TestConsentRacingARemoval: a delegation requested while the member is being
// removed waits for the removal and is refused; it is never inserted after the
// removal's revocation ran.
func TestConsentRacingARemoval(t *testing.T) {
	store := openTestStore(t)
	org := seedOrg(t, store, "consent-org", false)
	alice := verifiedHuman(t, store, "consent-alice", "alice@consent.example")
	seedMembership(t, store, org, alice, "active")
	if err := store.SetApplicationEnabled(ctx(), org, "example-app", true, alice); err != nil {
		t.Fatal(err)
	}
	removal, err := store.db.BeginTx(ctx(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removal.Rollback() })
	if _, err := removal.ExecContext(ctx(), `UPDATE memberships SET deleted_at = now() WHERE organization_id = $1 AND user_id = $2`, org, alice); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	done := make(chan error, 1)
	go func() {
		_, err := store.CreateDelegation(ctx(), appaccess.Delegation{ID: uuid.NewString(), OrganizationID: org, UserID: alice, ApplicationID: "example-app",
			Scopes: []string{"tokamak.usage.read"}, CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour)})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("consent did not wait for the removal: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := removal.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, appaccess.ErrNotMember) {
		t.Fatalf("consent recorded across a removal: %v", err)
	}
}
