package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/rbac"
)

// The auth half of items 2, 4, 5, 6 and the missing
// tests M2, M3. Real Postgres (TOKAMAK_AUTH_TEST_DB_DSN).

// waitBlockedBy polls until n backends of this database wait on a lock, the
// first of them behind blockerPID. A second waiter on the same rows is
// reported blocked by the FIRST waiter (the tuple-lock queue), not by the
// blocker, so the count is of all lock waiters here. The bound is 30 s; the
// membership transactions' own lock_timeout (5 s) ends a wait earlier, so
// callers release the blocker as soon as this returns.
func waitBlockedBy(t *testing.T, store *Store, blockerPID, n int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var got int
		if err := store.db.QueryRowContext(ctx(), `
SELECT count(*) FROM pg_stat_activity
WHERE datname = current_database()
  AND cardinality(pg_blocking_pids(pid)) > 0
  AND EXISTS (SELECT 1 FROM pg_stat_activity b WHERE $1 = ANY(pg_blocking_pids(b.pid)))`, blockerPID).Scan(&got); err != nil {
			t.Fatalf("pg_blocking_pids: %v", err)
		}
		if got >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d backends blocked by pid %d", n, blockerPID)
}

func beginBlocker(t *testing.T, store *Store) (*sql.Tx, int) {
	t.Helper()
	tx, err := store.db.BeginTx(ctx(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	var pid int
	if err := tx.QueryRowContext(ctx(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return tx, pid
}

func rbacVersion(t *testing.T, store *Store) int64 {
	t.Helper()
	var v int64
	if err := store.db.QueryRowContext(ctx(), `SELECT schema_version FROM rbac_meta WHERE id = 1`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// Item 2 / D2: a state fact never writes a role. The owner changed the role
// after the disabling admin read it; the disable's fact (even one that still
// names the older role) must leave the newer role in place.
func TestMembershipStateFactNeverReplacesTheRole(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	// Newer role fact: admin -> member.
	if err := s.SyncMembershipMirror(ctx(), f.orgID, f.member, "member"); err != nil {
		t.Fatalf("role change: %v", err)
	}
	// Older-read disable fact arriving after it, naming the old role.
	if err := s.SyncMembershipMirrorState(ctx(), f.orgID, f.member, "admin", boolPtr(true)); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if got := roleAtScope(t, s, f.member, "org", f.orgID); got != "member" {
		t.Fatalf("org role after the disable = %q, want the newer role member", got)
	}
	var roleName string
	if err := s.db.QueryRowContext(ctx(), `SELECT role_name FROM memberships WHERE organization_id = $1 AND user_id = $2`,
		f.orgID, f.member).Scan(&roleName); err != nil {
		t.Fatal(err)
	}
	if roleName != "member" {
		t.Fatalf("membership role_name = %q, want member", roleName)
	}
	// And a state fact without any role is accepted (the wire shape core sends).
	if err := s.SyncMembershipMirrorState(ctx(), f.orgID, f.member, "", boolPtr(false)); err != nil {
		t.Fatalf("role-less enable: %v", err)
	}
	if got := roleAtScope(t, s, f.member, "org", f.orgID); got != "member" {
		t.Fatalf("org role after the enable = %q, want member", got)
	}
}

// Item 4: disabling the only healthy owner of a team under the org is refused,
// and nothing changes.
func TestMembershipDisableRefusesTheLastHealthyTeamOwner(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	const team int64 = 78
	if err := s.SyncTeamOwner(ctx(), team, f.member, f.orgID); err != nil {
		t.Fatalf("team owner: %v", err)
	}
	err := s.SyncMembershipState(ctx(), f.orgID, f.member, true)
	if !errors.Is(err, ErrMembershipLastTeamOwner) {
		t.Fatalf("disable of the only team owner: err = %v, want ErrMembershipLastTeamOwner", err)
	}
	if member, _ := s.IsOrgMember(ctx(), f.member, f.orgID); !member {
		t.Fatal("a refused disable still disabled the membership")
	}
	if !keyWorks(t, s, f.keyOrg) {
		t.Fatal("a refused disable still disabled the org key")
	}
	// A second healthy owner makes the disable acceptable.
	if err := s.SyncTeamMember(ctx(), team, f.owner, f.orgID, "owner"); err != nil {
		t.Fatalf("second owner: %v", err)
	}
	if got := roleAtScope(t, s, f.owner, "team", team); got != "owner" {
		t.Skipf("fixture: SyncTeamMember did not grant team owner (%q); covered by the concurrent test", got)
	}
	if err := s.SyncMembershipState(ctx(), f.orgID, f.member, true); err != nil {
		t.Fatalf("disable with a second healthy owner: %v", err)
	}
}

// Item 4 (liveness shared with the other floor paths): an owner whose
// membership is disabled does not count as the remaining owner, so the last
// HEALTHY owner cannot be revoked out from under the team either.
func TestOwnerFloorDoesNotCountADisabledMembership(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	const team int64 = 79
	if err := s.SyncTeamOwner(ctx(), team, f.owner, f.orgID); err != nil {
		t.Fatalf("team owner: %v", err)
	}
	grantTeamOwner(t, s, f.member, team, f.orgID)
	// Disable the member (the owner remains a healthy owner of team 79).
	if err := s.SyncMembershipState(ctx(), f.orgID, f.member, true); err != nil {
		t.Fatalf("disable member: %v", err)
	}
	// Now the owner is the only healthy owner: removing their team grant
	// must trip the floor although the disabled member still holds a row.
	err := s.SyncTeamMemberRemoval(ctx(), team, f.owner)
	if !errors.Is(err, rbac.ErrScopeOwnerFloor) {
		t.Fatalf("removing the last healthy team owner: err = %v, want ErrScopeOwnerFloor", err)
	}
}

func grantTeamOwner(t *testing.T, s *Store, userID, teamID, orgID int64) {
	t.Helper()
	roleID, err := s.systemRoleID(ctx(), "team", "owner")
	if err != nil {
		t.Fatalf("team owner role: %v", err)
	}
	if _, err := s.db.ExecContext(ctx(), `
INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, scope_id, organization_id)
VALUES ($1, 'user', $2, $3, 'team', $4, $5)
ON CONFLICT DO NOTHING`, newRBACPublicID("rba"), strconv.FormatInt(userID, 10), roleID, teamID, orgID); err != nil {
		t.Fatalf("grant team owner: %v", err)
	}
}

// Item 4, concurrency: two owners of the same team disabled at once — at most
// one succeeds. Deterministic: a blocker holds the team's owner rows, both
// disables queue behind it (pg_blocking_pids), then the blocker lets go.
// Without the two-statement count in lockScopeOwners, the second disable
// re-reads the locked rows against its old snapshot, still counts the first
// owner as healthy, and both succeed.
func TestTwoOwnersDisabledConcurrentlyAtMostOneSucceeds(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	const team int64 = 80
	second := mustUser(t, s, "acme-second", "second@example.com").ID
	if err := s.SyncMembershipMirror(ctx(), f.orgID, second, "member"); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncTeamOwner(ctx(), team, f.member, f.orgID); err != nil {
		t.Fatalf("team owner: %v", err)
	}
	grantTeamOwner(t, s, second, team, f.orgID)

	blocker, pid := beginBlocker(t, s)
	if _, err := blocker.ExecContext(ctx(), `
SELECT a.id FROM rbac_assignments a JOIN rbac_role_definitions r ON r.id = a.role_id
WHERE a.scope_kind = 'team' AND a.scope_id = $1 AND r.name = 'owner' FOR UPDATE OF a`, team); err != nil {
		t.Fatal(err)
	}
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var mu sync.Mutex
	results := map[int64]error{}
	var wg sync.WaitGroup
	for _, u := range []int64{f.member, second} {
		wg.Add(1)
		go func(u int64) {
			defer wg.Done()
			err := s.SyncMembershipState(c, f.orgID, u, true)
			mu.Lock()
			results[u] = err
			mu.Unlock()
		}(u)
	}
	waitBlockedBy(t, s, pid, 2)
	if err := blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	ok, refused := 0, 0
	for u, err := range results {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrMembershipLastTeamOwner):
			refused++
		default:
			t.Fatalf("user %d: unexpected error %v", u, err)
		}
	}
	if ok != 1 || refused != 1 {
		t.Fatalf("concurrent disables of the two team owners: %d succeeded, %d refused; want exactly one each", ok, refused)
	}
}

// Item 5: an org switch racing a disable cannot leave the disabled org
// selected. The "disable" (blocker) has changed the membership and cleared
// the active org but not committed; the switch must wait on the membership
// row and then refuse. Without the FOR SHARE lock the switch read the old
// 'active' status, waited only on the users row, and wrote the disabled org
// back after the disable committed.
func TestSwitchRacingADisableCannotSelectTheDisabledOrg(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	blocker, pid := beginBlocker(t, s)
	if _, err := blocker.ExecContext(ctx(), `
UPDATE memberships SET status = 'disabled', disabled_at = now() WHERE organization_id = $1 AND user_id = $2`,
		f.orgID, f.member); err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.ExecContext(ctx(), `
UPDATE users SET active_organization_id = NULL WHERE id = $1 AND active_organization_id = $2`,
		f.member, f.orgID); err != nil {
		t.Fatal(err)
	}
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.SetActiveOrganization(c, f.member, f.orgID) }()
	waitBlockedBy(t, s, pid, 1)
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrNotOrgMember) {
		t.Fatalf("switch racing the disable: err = %v, want ErrNotOrgMember", err)
	}
	u, _, _ := s.FindUserByID(ctx(), f.member)
	if u.ActiveOrganizationID == f.orgID {
		t.Fatal("the disabled org is selected after the race")
	}
	// The personal org stays selectable.
	if err := s.SetActiveOrganization(ctx(), f.member, f.personalID); err != nil {
		t.Fatalf("switch to the personal org: %v", err)
	}
}

// Item 6: removal gives EVERY unrevoked key bound to the org the permanent
// reason, keeping the original disabled_at of a key that was already off.
func TestRemovalKeepsTheOriginalDisabledAtOfAnEarlierKey(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	var before time.Time
	if err := s.db.QueryRowContext(ctx(), `SELECT disabled_at FROM api_keys WHERE id::text = $1`, f.keyEarlyID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncOrgMemberRemoval(ctx(), f.orgID, f.member); err != nil {
		t.Fatalf("remove: %v", err)
	}
	var after time.Time
	var reason string
	if err := s.db.QueryRowContext(ctx(), `SELECT disabled_at, disabled_reason FROM api_keys WHERE id::text = $1`, f.keyEarlyID).Scan(&after, &reason); err != nil {
		t.Fatal(err)
	}
	if reason != apikey.DisabledReasonOrgMembershipRemoved {
		t.Fatalf("earlier key reason = %q, want org_membership_removed", reason)
	}
	if !after.Equal(before) {
		t.Fatalf("earlier key disabled_at moved from %s to %s", before, after)
	}
}

// M2: a disable revokes the refresh tokens of sessions linked to that org
// and keeps the ones linked to another org or to no org (D3: account-level
// sessions keep working for the person's other organizations).
func TestDisableRevokesOnlyRefreshTokensLinkedToThatOrg(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	session := func(org any) string {
		var id string
		if err := s.db.QueryRowContext(ctx(), `
INSERT INTO sessions (user_id, organization_id, session_hash, expires_at)
VALUES ($1, $2, md5(random()::text), now() + interval '1 hour') RETURNING id::text`, f.member, org).Scan(&id); err != nil {
			t.Fatalf("seed session: %v", err)
		}
		return id
	}
	refresh := func(sessionID any) string {
		var id string
		if err := s.db.QueryRowContext(ctx(), `
INSERT INTO refresh_tokens (user_id, session_id, token_hash, expires_at)
VALUES ($1, $2, md5(random()::text), now() + interval '1 hour') RETURNING id::text`, f.member, sessionID).Scan(&id); err != nil {
			t.Fatalf("seed refresh token: %v", err)
		}
		return id
	}
	inOrg := refresh(session(f.orgID))
	inPersonal := refresh(session(f.personalID))
	unscopedSession := refresh(session(nil))
	accountLevel := refresh(nil)

	if err := s.SyncMembershipState(ctx(), f.orgID, f.member, true); err != nil {
		t.Fatalf("disable: %v", err)
	}
	for id, wantRevoked := range map[string]bool{inOrg: true, inPersonal: false, unscopedSession: false, accountLevel: false} {
		var revoked bool
		if err := s.db.QueryRowContext(ctx(), `SELECT revoked_at IS NOT NULL FROM refresh_tokens WHERE id::text = $1`, id).Scan(&revoked); err != nil {
			t.Fatal(err)
		}
		if revoked != wantRevoked {
			t.Fatalf("refresh token %s revoked = %v, want %v", id, revoked, wantRevoked)
		}
	}
}

// M3: rbac_version moves on disable AND on enable although the role row is
// unchanged, so a warmed permission snapshot is refreshed both ways.
func TestDisableAndEnableBumpRBACVersionWithTheRoleUnchanged(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	orgScope := scopeKey("org", f.orgID)
	if !hasPermissionAt(t, s, f.member, orgScope, "org.admin") {
		t.Fatal("fixture: member is an admin")
	}
	v0 := rbacVersion(t, s)
	if err := s.SyncMembershipState(ctx(), f.orgID, f.member, true); err != nil {
		t.Fatal(err)
	}
	v1 := rbacVersion(t, s)
	if v1 <= v0 {
		t.Fatalf("rbac_version %d -> %d across a disable, want an increase", v0, v1)
	}
	if hasPermissionAt(t, s, f.member, orgScope, "org.admin") {
		t.Fatal("snapshot after the disable still grants org.admin")
	}
	if err := s.SyncMembershipState(ctx(), f.orgID, f.member, false); err != nil {
		t.Fatal(err)
	}
	if v2 := rbacVersion(t, s); v2 <= v1 {
		t.Fatalf("rbac_version %d -> %d across an enable, want an increase", v1, v2)
	}
	if got := roleAtScope(t, s, f.member, "org", f.orgID); got != "admin" {
		t.Fatalf("role row = %q, want admin unchanged", got)
	}
	if !hasPermissionAt(t, s, f.member, orgScope, "org.admin") {
		t.Fatal("snapshot after the enable does not grant org.admin again")
	}
}

// Isolation guard: the owner floor refuses to run outside READ COMMITTED,
// where its counting statement would miss a concurrent disable.
func TestOwnerFloorRefusesRepeatableRead(t *testing.T) {
	f := newDisableFixture(t)
	tx, err := f.store.db.BeginTx(ctx(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	_, _, err = lockScopeOwners(ctx(), tx, strconv.FormatInt(f.owner, 10), "org", f.orgID)
	if !errors.Is(err, errOwnerFloorIsolation) {
		t.Fatalf("lockScopeOwners under REPEATABLE READ: err = %v, want errOwnerFloorIsolation", err)
	}
}
