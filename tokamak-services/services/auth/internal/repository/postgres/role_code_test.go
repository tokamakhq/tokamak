package postgres

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"tokamak/auth/internal/domain/rbac"
)

// TestRoleCodeStaysInStepWithoutWriterChanges pins the transitional trigger.
//
// The obvious Phase 7 sequence — add role_code, rebuild the uniqueness indexes
// on it, drop the FK — breaks every writer the moment the indexes change:
// Store.Assign upserts with ON CONFLICT on role_id, and the membership-sync
// paths INSERT raw SQL that has never heard of role_code. Both fail outright.
//
// So the migration is non-breaking: a trigger fills role_code in, and the
// role_id indexes keep owning uniqueness until writers are converted.
func TestRoleCodeStaysInStepWithoutWriterChanges(t *testing.T) {
	store := openTestStore(t)
	c := ctx()

	user := mustUser(t, store, "rolecode", "rolecode@example.com")
	roleID, err := store.systemRoleID(c, "platform", "member")
	if err != nil {
		t.Fatal(err)
	}

	// Store.Assign knows nothing about role_code.
	if _, err := store.Assign(c, rbac.AssignInput{
		PrincipalKind: rbac.PrincipalKindUser,
		PrincipalID:   strconv.FormatInt(user.ID, 10),
		RoleID:        roleID,
		ScopeKind:     "platform",
	}); err != nil {
		t.Fatalf("assign must keep working unchanged: %v", err)
	}

	var code string
	if err := store.db.QueryRowContext(c, `
SELECT role_code FROM rbac_assignments
WHERE principal_id = $1 AND scope_kind = 'platform'`,
		strconv.FormatInt(user.ID, 10)).Scan(&code); err != nil {
		t.Fatalf("read role_code: %v", err)
	}
	if code != "platform:member" {
		t.Errorf("role_code = %q, want platform:member", code)
	}
}

// TestRecoveryRolesCannotExpire pins Q16.
//
// Assignments carry expires_at and permission resolution simply stops reading
// the row once it passes — there is no revoke transaction for the owner floor
// or the platform-admin floor to intercept. An expiring sole Owner therefore
// lapses silently, and the scope is then stuck: transfer rejects an expired
// incumbent, and the orphan-claim path does not apply because owner_id is
// still set. Refusing where the expiry would be SET is the only place this can
// be caught.
func TestRecoveryRolesCannotExpire(t *testing.T) {
	store := openTestStore(t)
	c := ctx()
	user := mustUser(t, store, "expiry", "expiry@example.com")
	soon := time.Now().Add(24 * time.Hour)

	platformAdmin, err := store.systemRoleID(c, "platform", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Assign(c, rbac.AssignInput{
		PrincipalKind: rbac.PrincipalKindUser,
		PrincipalID:   strconv.FormatInt(user.ID, 10),
		RoleID:        platformAdmin,
		ScopeKind:     "platform",
		ExpiresAt:     &soon,
	}); !errors.Is(err, rbac.ErrRecoveryRoleCannotExpire) {
		t.Fatalf("expiring platform admin err = %v, want ErrRecoveryRoleCannotExpire", err)
	}

	// A non-recovery role may still expire — temporary access is a real use
	// case and this guard must not swallow it.
	member, err := store.systemRoleID(c, "platform", "member")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Assign(c, rbac.AssignInput{
		PrincipalKind: rbac.PrincipalKindUser,
		PrincipalID:   strconv.FormatInt(user.ID, 10),
		RoleID:        member,
		ScopeKind:     "platform",
		ExpiresAt:     &soon,
	}); err != nil {
		t.Fatalf("an expiring non-recovery role must still be allowed: %v", err)
	}
}

// TestRecoveryRoleGuardIsGrantBased pins a review finding: matching by role
// NAME missed custom platform-scope roles that carry the floor's permissions.
//
// The platform floor is grant-based — it counts any assignment whose role
// grants admin.users.manage / admin.workspace.manage / org.admin at platform
// scope. ReplaceRoleGrants lets a role take those, so a role not literally
// named "admin" can hold the floor. A name comparison would let it be assigned
// with an expiry and silently lapse out, which is the exact failure the guard
// exists to prevent.
func TestRecoveryRoleGuardIsGrantBased(t *testing.T) {
	store := openTestStore(t)
	c := ctx()
	user := mustUser(t, store, "grantguard", "grantguard@example.com")
	soon := time.Now().Add(24 * time.Hour)

	// A platform role that is NOT named "admin" but grants a floor permission.
	var roleID int64
	if err := store.db.QueryRowContext(c, `
INSERT INTO rbac_role_definitions (public_id, name, display_name, scope_kind, is_system)
VALUES ($1, 'break_glass', 'Break Glass', 'platform', false) RETURNING id`,
		newRBACPublicID("role")).Scan(&roleID); err != nil {
		t.Fatalf("seed role: %v", err)
	}
	if _, err := store.db.ExecContext(c, `
INSERT INTO rbac_role_grants (role_id, permission_id)
SELECT $1, id FROM rbac_permission_catalog WHERE name = 'admin.users.manage'`, roleID); err != nil {
		t.Fatalf("grant floor permission: %v", err)
	}

	if _, err := store.Assign(c, rbac.AssignInput{
		PrincipalKind: rbac.PrincipalKindUser,
		PrincipalID:   strconv.FormatInt(user.ID, 10),
		RoleID:        roleID,
		ScopeKind:     "platform",
		ExpiresAt:     &soon,
	}); !errors.Is(err, rbac.ErrRecoveryRoleCannotExpire) {
		t.Fatalf("expiring a floor-holding role err = %v, want ErrRecoveryRoleCannotExpire", err)
	}
}

// TestReplaceRoleGrantsCannotCreateALapsingFloor pins the same guard from the
// OTHER direction.
//
// Assign refuses to give an expiry to a role that already holds the floor.
// That closes one order and leaves its mirror open: assign a harmless custom
// role WITH an expiry first, then grant it a floor permission. Both writes are
// individually legal, and the result is the state Assign exists to prevent —
// a floor holder whose only assignment silently lapses.
func TestReplaceRoleGrantsCannotCreateALapsingFloor(t *testing.T) {
	store := openTestStore(t)
	c := ctx()
	user := mustUser(t, store, "lapsefloor", "lapsefloor@example.com")
	soon := time.Now().Add(24 * time.Hour)

	// A platform role carrying nothing interesting yet.
	var roleID int64
	if err := store.db.QueryRowContext(c, `
INSERT INTO rbac_role_definitions (public_id, name, display_name, scope_kind, is_system)
VALUES ($1, 'later_break_glass', 'Later Break Glass', 'platform', false) RETURNING id`,
		newRBACPublicID("role")).Scan(&roleID); err != nil {
		t.Fatalf("seed role: %v", err)
	}

	// Legal today: the role holds no floor permission, so an expiry is fine.
	if _, err := store.Assign(c, rbac.AssignInput{
		PrincipalKind: rbac.PrincipalKindUser,
		PrincipalID:   strconv.FormatInt(user.ID, 10),
		RoleID:        roleID,
		ScopeKind:     "platform",
		ExpiresAt:     &soon,
	}); err != nil {
		t.Fatalf("expiring a non-floor role must be allowed: %v", err)
	}

	// Now make it a floor holder. This is the write that must be refused.
	var permID int64
	if err := store.db.QueryRowContext(c,
		`SELECT id FROM rbac_permission_catalog WHERE name = 'admin.workspace.manage'`).Scan(&permID); err != nil {
		t.Fatalf("load permission: %v", err)
	}
	if err := store.ReplaceRoleGrants(c, roleID, []int64{permID}); !errors.Is(err, rbac.ErrRecoveryRoleCannotExpire) {
		t.Fatalf("granting a floor permission to a role with a live expiring assignment err = %v, want ErrRecoveryRoleCannotExpire", err)
	}

	// And the refusal must have rolled the grant back, not just reported it.
	var granted int
	if err := store.db.QueryRowContext(c,
		`SELECT count(*) FROM rbac_role_grants WHERE role_id = $1`, roleID).Scan(&granted); err != nil {
		t.Fatalf("count grants: %v", err)
	}
	if granted != 0 {
		t.Errorf("grants after refusal = %d, want 0 — the transaction did not roll back", granted)
	}
}

// TestRecoveryRoleGuardOwnerCannotExpire covers the owner side of the Q16
// guard, which the other tests in this file leave to the grant-based arm.
//
// The guard's owner arm matches the floor exactly — r.name = 'owner' AND
// r.is_system (lockScopeOwners) — rather than by name alone, so a custom role
// a tenant happens to call "owner" is not swept in. That distinction is not
// reachable through a realistic Assign: org/team owners are refused earlier by
// ErrOwnerNotAssignable, and a platform-scope custom role named "owner" would
// need an owning org to dodge the (scope_kind, name) uniqueness of the system
// owner — a fixture that represents nothing real. What IS realistic, and what
// this asserts, is that the seeded system platform owner cannot be handed an
// expiry. (Holding the platform floor it also trips the grant arm; the point
// here is the invariant, not which arm enforces it — the is_system alignment
// itself is pinned by the migration/guard comments and the shared floor.)
func TestRecoveryRoleGuardOwnerCannotExpire(t *testing.T) {
	store := openTestStore(t)
	c := ctx()
	user := mustUser(t, store, "ownerarm", "ownerarm@example.com")
	soon := time.Now().Add(24 * time.Hour)

	systemOwner, err := store.systemRoleID(c, "platform", "owner")
	if err != nil {
		t.Fatalf("load system platform owner: %v", err)
	}
	if _, err := store.Assign(c, rbac.AssignInput{
		PrincipalKind: rbac.PrincipalKindUser,
		PrincipalID:   strconv.FormatInt(user.ID, 10),
		RoleID:        systemOwner,
		ScopeKind:     "platform",
		ExpiresAt:     &soon,
	}); !errors.Is(err, rbac.ErrRecoveryRoleCannotExpire) {
		t.Fatalf("expiring the system platform owner err = %v, want ErrRecoveryRoleCannotExpire", err)
	}
}
