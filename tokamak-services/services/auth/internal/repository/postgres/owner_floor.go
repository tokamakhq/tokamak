package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// lockScopeOwners is the single owner-floor predicate (R8).
//
// It returned three near-copies before this: Store.Revoke, membership_sync's
// removePrincipalAtScope, and org_sync's SyncMembershipMirror. They had already
// drifted — the org_sync copy shipped without the row lock, and the Revoke copy
// without the principal-kind filter — which is exactly how a floor stops being
// one. Every path calls this now, so the liveness predicate, the principal
// kind and the locking cannot diverge again.
//
// WHY THE LOCK IS PART OF THE PREDICATE, not an optimisation:
//
// FOR UPDATE serializes concurrent owner removals. Without it, two sessions
// removing the scope's last two owners each read the other as "remaining"
// under READ COMMITTED and both proceed, leaving the scope ownerless. With it,
// the second session blocks on the first's rows, re-reads past its committed
// delete, and trips the floor.
//
// A plain SELECT EXISTS is therefore NOT an acceptable substitute, even though
// it reads like one.
//
// WHY r.is_system:
//
// The match is by role NAME, and CreateRole imposes no reserved-name check.
// The partial unique indexes only constrain the organization_id IS NULL row,
// so a tenant can create a per-org custom role literally called "owner" —
// carrying whatever grants they like, including none. Counting it inflates
// otherOwners and lets the REAL last owner be revoked while nothing with
// owner powers remains: the floor satisfied by a role that is only named
// like one.
//
// WHY ONLY principal_kind = 'user', AND ONLY A USABLE ONE:
//
// Assign accepts api_key and service principals too. Counting a non-user owner
// row as "a remaining owner" would let the last human owner be revoked while
// only a machine principal holds the scope — nobody who can log in and fix it.
// All three paths agree on this now.
//
// principal_kind alone is not enough. A row can name a user that no longer
// resolves, or one whose account is deleted or suspended — and auth's own
// identity lookups refuse those (deleted_at IS NULL AND disabled_at IS NULL),
// so such an "owner" cannot authenticate either. Disabling B while A is being
// removed would otherwise leave a scope whose only owner is locked out.
//
// So the count joins users and applies the same predicate the identity path
// does. Joined on u.id::text = a.principal_id rather than casting principal_id
// to bigint: it is TEXT and holds non-numeric values for service principals,
// so the cast would error on those rows and SQL does not promise the
// principal_kind filter runs first.
//
// WHY A DISABLED MEMBERSHIP DOES NOT COUNT:
//
// A membership disabled in the organization is no membership there: the RBAC
// resolvers skip the user's org grants at that org and team grants under it
// (notUnderDisabledMembership). Such an owner cannot administer the scope, so
// counting them would let the last HEALTHY owner be revoked, removed or
// disabled. Every floor path (revoke, transfer, roster demotion, removal and
// the disable itself) shares this one predicate.
//
// WHY TWO STATEMENTS:
//
// The first statement locks every owner row at the scope; the second counts
// the healthy ones. Under READ COMMITTED each statement takes a new snapshot,
// so the count sees everything committed by a transaction this one waited
// for at the lock — including a concurrent DISABLE, which changes a
// memberships row rather than an owner row. A single locking statement would
// re-check only the locked rows after the wait (EvalPlanQual) and evaluate the
// membership subquery against its old snapshot, so two owners disabled
// concurrently would each still count the other and both succeed. The
// transaction must therefore be READ COMMITTED (refused otherwise, see
// requireReadCommitted); SERIALIZABLE would also be safe but is refused too,
// to keep one documented behaviour.
//
// Returns whether principalID itself is a healthy owner at the scope, and how
// many OTHER healthy user owners remain. Callers refuse when the first is
// true and the second is zero.
func lockScopeOwners(
	ctx context.Context,
	tx *sql.Tx,
	principalID, scopeKind string,
	scopeID int64,
) (isOwner bool, otherOwners int, err error) {
	if err := requireReadCommitted(ctx, tx); err != nil {
		return false, 0, err
	}
	if _, err := tx.ExecContext(ctx, `
SELECT a.id
FROM rbac_assignments a
JOIN rbac_role_definitions r ON r.id = a.role_id
WHERE a.scope_kind = $1 AND a.scope_id = $2
  AND r.name = 'owner' AND r.is_system
FOR UPDATE OF a`, scopeKind, scopeID); err != nil {
		return false, 0, fmt.Errorf("lock owner rows at scope: %w", err)
	}
	//nolint:gosec // G202: only package-level column lists and fixed placeholders are concatenated; values are bound parameters
	rows, err := tx.QueryContext(ctx, `
SELECT a.principal_id
FROM rbac_assignments a
JOIN rbac_role_definitions r ON r.id = a.role_id
JOIN users u ON u.id::text = a.principal_id
WHERE a.principal_kind = 'user'
  AND u.deleted_at IS NULL AND u.disabled_at IS NULL
  AND a.scope_kind = $1 AND a.scope_id = $2
  AND r.name = 'owner' AND r.is_system
  AND (a.expires_at IS NULL OR a.expires_at > now())
  AND `+notUnderDisabledMembership("a"), scopeKind, scopeID)
	if err != nil {
		return false, 0, fmt.Errorf("count healthy owners at scope: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var ownerPrincipal string
		if err := rows.Scan(&ownerPrincipal); err != nil {
			return false, 0, fmt.Errorf("scan owner row: %w", err)
		}
		if ownerPrincipal == principalID {
			isOwner = true
		} else {
			otherOwners++
		}
	}
	if err := rows.Err(); err != nil {
		return false, 0, fmt.Errorf("iterate owner rows: %w", err)
	}
	return isOwner, otherOwners, nil
}

// errOwnerFloorIsolation refuses an owner-floor check outside READ COMMITTED.
var errOwnerFloorIsolation = errors.New("owner floor check requires a READ COMMITTED transaction")

// requireReadCommitted refuses to run the owner floor under another isolation
// level: under REPEATABLE READ the counting statement would reuse the
// transaction's first snapshot and miss a concurrent disable (see
// lockScopeOwners).
func requireReadCommitted(ctx context.Context, tx *sql.Tx) error {
	var level string
	if err := tx.QueryRowContext(ctx, `SELECT current_setting('transaction_isolation')`).Scan(&level); err != nil {
		return fmt.Errorf("read transaction isolation: %w", err)
	}
	if level != "read committed" {
		return fmt.Errorf("%w (got %s)", errOwnerFloorIsolation, level)
	}
	return nil
}

// wouldOrphanScope reports whether removing principalID's owner grant at the
// scope would leave it with no healthy owner.
// lockAnyScopeOwners is lockScopeOwners without the principal-kind and
// account-health filters: every LIVE owner assignment at the scope, whoever
// holds it.
//
// It answers a different question from lockScopeOwners, and the floor needs
// both. lockScopeOwners asks "would a human still be able to administer this
// scope"; this asks "would the scope still have an owner ROW at all".
//
// The second matters because ownership moves by TRANSFER, and transfer
// promotes the incoming owner from an incumbent. Drop to zero owner rows and
// there is no incumbent to transfer from, so the scope cannot be given an
// owner through the sanctioned path even though a human could still be
// assigned one directly.
func lockAnyScopeOwners(
	ctx context.Context,
	tx *sql.Tx,
	principalID, scopeKind string,
	scopeID int64,
) (isOwner bool, otherOwners int, err error) {
	rows, err := tx.QueryContext(ctx, `
SELECT a.principal_id
FROM rbac_assignments a
JOIN rbac_role_definitions r ON r.id = a.role_id
WHERE a.scope_kind = $1 AND a.scope_id = $2
  AND r.name = 'owner' AND r.is_system
  AND (a.expires_at IS NULL OR a.expires_at > now())
FOR UPDATE OF a`, scopeKind, scopeID)
	if err != nil {
		return false, 0, fmt.Errorf("lock all owner rows at scope: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var ownerPrincipal string
		if err := rows.Scan(&ownerPrincipal); err != nil {
			return false, 0, fmt.Errorf("scan owner row: %w", err)
		}
		if ownerPrincipal == principalID {
			isOwner = true
		} else {
			otherOwners++
		}
	}
	if err := rows.Err(); err != nil {
		return false, 0, fmt.Errorf("iterate owner rows: %w", err)
	}
	return isOwner, otherOwners, nil
}

// wouldOrphanScope reports whether removing this principal's owner grant would
// break EITHER floor invariant. They are separate, and refusing on either is
// strictly safer than picking one:
//
//  1. at least one USABLE HUMAN owner — the recovery floor. A machine
//     principal cannot log in, so it must not satisfy this one.
//  2. at least one owner ROW of any kind — so transfer keeps an incumbent.
//
// Worked through, because the two look redundant and are not:
//
//	one user owner + one service owner, revoke the USER    -> refused by (1);
//	  a scope whose only remaining owner cannot authenticate is unadministrable
//	only a service owner, revoke it                        -> refused by (2);
//	  (1) does not fire, because the service principal was never counted
//	one user owner + one service owner, revoke the SERVICE  -> allowed;
//	  a usable human owner remains and rows remain
//	two user owners, revoke either                         -> allowed
//
// Checking only (1) let the second row of that table through, which is how a
// scope reached zero owner assignments through the sanctioned admin path.
func wouldOrphanScope(
	ctx context.Context,
	tx *sql.Tx,
	principalID, scopeKind string,
	scopeID int64,
) (bool, error) {
	isOwner, otherOwners, err := lockScopeOwners(ctx, tx, principalID, scopeKind, scopeID)
	if err != nil {
		return false, err
	}
	if isOwner && otherOwners == 0 {
		return true, nil
	}

	isAnyOwner, otherAnyOwners, err := lockAnyScopeOwners(ctx, tx, principalID, scopeKind, scopeID)
	if err != nil {
		return false, err
	}
	return isAnyOwner && otherAnyOwners == 0, nil
}

// countUsablePlatformAdminsExcludingRole counts the live platform-admin
// assignments that would REMAIN if every assignment of excludeRoleID went away.
//
// The platform floor is grant-based, so it is not only Revoke that can empty
// it. Deleting a custom platform role cascades its assignments
// (rbac_assignments references rbac_role_definitions ON DELETE CASCADE), and
// stripping that role's grants stops its holders from being admins at all —
// neither path goes through Revoke, so neither saw the floor.
//
// The sequence that matters: create a custom platform role carrying
// admin.workspace.manage, assign it, use it to revoke the system Owner (the
// floor is satisfied, the custom role holds it), then delete the custom role.
// Nobody can administer the deployment, and every individual step was allowed.
//
// Same predicate as the Revoke floor, including the usable-user join: an
// administrator who cannot authenticate is not a recovery path.
//
// Pass 0 for excludeRoleID to count them all.
func countUsablePlatformAdminsExcludingRole(
	ctx context.Context,
	tx *sql.Tx,
	excludeRoleID int64,
) (int, error) {
	// LOCKED, for the same reason lockScopeOwners is. A lock-free count is not
	// a floor check under READ COMMITTED: two concurrent DeleteRole calls for
	// the only two floor-holding roles — or a DeleteRole racing the Revoke of
	// the last system admin — each read the other as remaining, both commit,
	// and the cascades leave zero usable platform admins.
	//
	// FOR UPDATE lives inside a CTE because Postgres refuses it alongside an
	// aggregate at the same query level; the CTE is a separate level, so the
	// rows are locked and then counted.
	var n int
	err := tx.QueryRowContext(ctx, `
WITH locked AS (
  -- No DISTINCT here: Postgres refuses FOR UPDATE alongside it. The join to
  -- grants can yield a row per matching permission, so the dedup moves to the
  -- outer count.
  SELECT a.id
  FROM rbac_assignments a
  JOIN rbac_role_grants g ON g.role_id = a.role_id
  JOIN rbac_permission_catalog p ON p.id = g.permission_id
  JOIN users u ON u.id::text = a.principal_id
  WHERE a.principal_kind = 'user'
    AND u.deleted_at IS NULL AND u.disabled_at IS NULL
    AND a.scope_kind = 'platform'
    AND p.name IN ('admin.users.manage','admin.workspace.manage','org.admin')
    AND (a.expires_at IS NULL OR a.expires_at > now())
    AND ($1 = 0 OR a.role_id <> $1)
  FOR UPDATE OF a
)
SELECT count(DISTINCT id) FROM locked`, excludeRoleID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count platform admins: %w", err)
	}
	return n, nil
}
