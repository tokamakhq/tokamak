package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/rbac"
)

// Per-organization member disable / removal side effects.
//
// A membership disabled in an organization (memberships.disabled_at, status
// 'disabled') is NO membership in that organization:
//
//   - every "m.status = 'active'" predicate refuses it (org switch, org-bound
//     key admission, billing subject, MCP, app access, identity events);
//   - the RBAC resolvers skip the user's org-scope grants at that org and
//     team-scope grants under it (notUnderDisabledMembership);
//   - the user's API keys bound to that org are disabled in the same
//     transaction, reason org_membership_disabled;
//   - their sessions recorded against that org end and an active-org
//     selection of it is cleared (see endOrgSessionsTx); account-level
//     sessions keep working for their other organizations.
//
// The rbac_assignments rows are kept, so re-enabling restores everything
// without re-syncing roles. Re-enabling turns back on only the keys carrying
// org_membership_disabled. Removal disables the org-bound keys with
// org_membership_removed, which nothing re-enables.
//
// There is no API-key cache to clear: credential resolution reads api_keys on
// every request (Store.resolveAPIKey, "never cached"), and every permission
// cache — the gateway's, core's snapshot cache, principal-scope callers — is
// keyed by rbac_version, which these transactions bump. A disabled key is
// therefore refused on the very next request.

// memberSyncLockTimeout bounds every lock the membership transactions wait on
// (the membership row, owner rows, the user's api_keys rows, the users row,
// rbac_meta). A blocked sync fails with SQLSTATE 55P03 (lock_not_available),
// which the outbox dispatcher retries, instead of hanging the dispatcher.
const memberSyncLockTimeout = "5s"

func setMemberSyncLockTimeout(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '`+memberSyncLockTimeout+`'`); err != nil {
		return fmt.Errorf("set membership sync lock_timeout: %w", err)
	}
	return nil
}

// lockMembershipsTx is the one membership lock every writer that decides on a
// membership's state takes FIRST: SyncMembershipState,
// SyncOrgMemberRemoval, TransferOwnership (org and team scope) and the API key
// re-enable. It locks the (orgID, user) memberships rows FOR UPDATE in user_id
// order and reports which of them are disabled. A user with no row is absent
// from the map (not disabled). The row lock blocks a concurrent disable,
// enable, removal, org switch or transfer of the same membership until the
// caller commits; after a wait, READ COMMITTED re-reads the newest version,
// so the answer is the committed state. The caller sets lock_timeout first.
func lockMembershipsTx(ctx context.Context, tx *sql.Tx, orgID int64, userIDs ...int64) (map[int64]bool, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT user_id, disabled_at IS NOT NULL FROM memberships
WHERE organization_id = $1 AND user_id = ANY($2::bigint[])
ORDER BY user_id
FOR UPDATE`, orgID, userIDs)
	if err != nil {
		return nil, fmt.Errorf("lock memberships: %w", err)
	}
	defer rows.Close()
	disabled := map[int64]bool{}
	for rows.Next() {
		var userID int64
		var off bool
		if err := rows.Scan(&userID, &off); err != nil {
			return nil, fmt.Errorf("scan locked membership: %w", err)
		}
		disabled[userID] = off
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate locked memberships: %w", err)
	}
	return disabled, nil
}

// reconcileTeamGrantOrgTx writes the organization id core holds for each of
// the org's teams onto every team-scope grant there that lacks one. Auth has no team table: rbac_assignments.organization_id is
// its only link from a team to its organization, and the disable owner floor
// and notUnderDisabledMembership read it. Historical grants without it (both
// grants of a team can be NULL) would escape both, so every state fact carries
// core's authoritative team ids and this runs before the floor. Rows are taken
// in id order; only NULL rows are touched, so a redelivery or a concurrent
// disable in the same org finds nothing left to write.
func reconcileTeamGrantOrgTx(ctx context.Context, tx *sql.Tx, orgID int64, teamIDs []int64) error {
	if len(teamIDs) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE rbac_assignments SET organization_id = $1
WHERE id IN (
  SELECT id FROM rbac_assignments
  WHERE scope_kind = 'team' AND scope_id = ANY($2::bigint[]) AND organization_id IS NULL
  ORDER BY id
  FOR UPDATE)
  AND organization_id IS NULL
  AND EXISTS (SELECT 1 FROM organizations WHERE id = $1)`, orgID, teamIDs); err != nil {
		return fmt.Errorf("reconcile team grant organization: %w", err)
	}
	return nil
}

// notUnderDisabledMembership is a predicate on an rbac_assignments alias: true
// unless the grant is an org-scope grant at, or a team-scope grant under, an
// organization where that user's membership is disabled. Platform grants have
// no organization and always pass.
//
// principal_id is TEXT and may be non-numeric for non-user principals, so the
// comparison casts the membership's user_id to text rather than the other way
// round (the same reasoning as lockScopeOwners).
func notUnderDisabledMembership(alias string) string {
	return `NOT EXISTS (
    SELECT 1 FROM memberships dm
    WHERE dm.organization_id = CASE WHEN ` + alias + `.scope_kind = 'org' THEN ` + alias + `.scope_id ELSE ` + alias + `.organization_id END
      AND dm.user_id::text = ` + alias + `.principal_id
      AND dm.disabled_at IS NOT NULL)`
}

// SyncMembershipState applies a membership STATE fact (disable / re-enable). It carries no role and never touches the role: a role change
// travels as its own role fact (SyncMembershipMirror), so a disable decided on
// an older read can never write that older role back over a newer one.
//
// One READ COMMITTED transaction, lock order shared with SyncOrgMemberRemoval
// and SetActiveOrganization:
//
//  1. the memberships row, FOR UPDATE (lockMembershipsTx; blocks a
//     concurrent state change, removal, org switch, ownership transfer or key
//     re-enable of this membership until commit);
//  2. the team-scope grants of the org's teams that lack organization_id, in
//     id order (reconcileTeamGrantOrgTx, from core's teamIDs);
//  3. for a disable only, the owner rows of every org/team scope under the
//     org where the user holds owner, scope by scope in (kind, id) order
//     (lockScopeOwners) — the owner floor: a disable that would leave a scope
//     with no healthy owner is refused with ErrMembershipLastOwner;
//  4. the user's api_keys rows bound to the org, refresh_tokens, sessions,
//     the users row (endOrgSessionsTx), rbac_meta.
//
// teamIDs are core's ids of every team of the organization (sent on each
// state fact); an older core sends none and nothing is reconciled.
//
// lock_timeout bounds every wait (55P03, retried by the dispatcher).
func (s *Store) SyncMembershipState(ctx context.Context, orgID, userID int64, disabled bool, teamIDs ...int64) error {
	if s == nil {
		return ErrNoCredential
	}
	if orgID <= 0 || userID <= 0 {
		return rbac.ErrInvalidScopeID
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin membership state sync: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	if err := setMemberSyncLockTimeout(ctx, tx); err != nil {
		return err
	}
	locked, err := lockMembershipsTx(ctx, tx, orgID, userID)
	if err != nil {
		return err
	}
	wasDisabled, found := locked[userID]
	if err := reconcileTeamGrantOrgTx(ctx, tx, orgID, teamIDs); err != nil {
		return err
	}
	if disabled && found && !wasDisabled {
		if err := refuseOrphaningDisableTx(ctx, tx, orgID, userID); err != nil {
			return err
		}
	}
	if err := applyMembershipDisabledTx(ctx, tx, orgID, userID, disabled); err != nil {
		return err
	}
	// Always bump: every permission cache keyed by rbac_version drops the
	// member's grants (disable) or picks them back up (enable) at once,
	// although no assignment row changed.
	if err := bumpRBACVersionTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit membership state sync: %w", err)
	}
	tx = nil
	action := "membership.enable"
	if disabled {
		action = "membership.disable"
	}
	s.recordAudit(ctx, auditEntry{Action: action, TargetKind: "org", TargetID: orgID,
		After: jsonObject(map[string]any{"principal_id": strconv.FormatInt(userID, 10)})})
	return nil
}

// refuseOrphaningDisableTx is the owner floor for a disable. A disabled
// membership's owner grants stop counting (lockScopeOwners skips them), so
// disabling the last healthy owner of the org or of any team under it would
// leave that scope with nobody who can administer it. Scopes are taken in
// (kind, id) order so two disables never lock the same scopes in opposite
// orders. Runs while the target is still enabled: lockScopeOwners then counts
// the target as a healthy owner and the OTHER healthy owners separately.
func refuseOrphaningDisableTx(ctx context.Context, tx *sql.Tx, orgID, userID int64) error {
	principalID := strconv.FormatInt(userID, 10)
	rows, err := tx.QueryContext(ctx, `
SELECT a.scope_kind, a.scope_id
FROM rbac_assignments a
JOIN rbac_role_definitions r ON r.id = a.role_id
WHERE a.principal_kind = 'user' AND a.principal_id = $1
  AND r.name = 'owner' AND r.is_system
  AND (a.expires_at IS NULL OR a.expires_at > now())
  AND ((a.scope_kind = 'org' AND a.scope_id = $2)
    OR (a.scope_kind = 'team' AND a.organization_id = $2))
ORDER BY a.scope_kind, a.scope_id`, principalID, orgID)
	if err != nil {
		return fmt.Errorf("list owned scopes: %w", err)
	}
	type scope struct {
		kind string
		id   int64
	}
	owned, err := func() ([]scope, error) {
		defer rows.Close()
		var out []scope
		for rows.Next() {
			var sc scope
			if err := rows.Scan(&sc.kind, &sc.id); err != nil {
				return nil, fmt.Errorf("scan owned scope: %w", err)
			}
			out = append(out, sc)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate owned scopes: %w", err)
		}
		return out, nil
	}()
	if err != nil {
		return err
	}
	for _, sc := range owned {
		isOwner, others, err := lockScopeOwners(ctx, tx, principalID, sc.kind, sc.id)
		if err != nil {
			return err
		}
		if isOwner && others == 0 {
			if sc.kind == "team" {
				return ErrMembershipLastTeamOwner
			}
			return rbac.ErrScopeOwnerFloor
		}
	}
	return nil
}

// ErrMembershipLastTeamOwner refuses a disable that would leave a team under
// the organization without a healthy owner. Auth answers it as 409
// last_team_owner; core returns that to the People page.
var ErrMembershipLastTeamOwner = errors.New("disabling this membership would leave a team without a healthy owner")

// ErrTransferToDisabledMember refuses an organization or team ownership
// transfer to a member disabled in that (the team's) organization. Auth
// answers it as 409 member_disabled; nothing is changed.
var ErrTransferToDisabledMember = errors.New("the recipient's membership in this organization is disabled")

// applyMembershipDisabledTx moves an existing membership to the requested
// state inside the caller's transaction and applies the key side effects.
// Each statement is conditional on the state it changes, so a redelivered
// event is a no-op.
func applyMembershipDisabledTx(ctx context.Context, tx *sql.Tx, orgID, userID int64, disabled bool) error {
	if disabled {
		if _, err := tx.ExecContext(ctx, `
UPDATE memberships
SET disabled_at = COALESCE(disabled_at, now()), status = 'disabled', updated_at = now()
WHERE organization_id = $1 AND user_id = $2`, orgID, userID); err != nil {
			return fmt.Errorf("disable membership: %w", err)
		}
		if err := disableOrgBoundKeysTx(ctx, tx, orgID, userID, apikey.DisabledReasonOrgMembershipDisabled); err != nil {
			return err
		}
		return endOrgSessionsTx(ctx, tx, orgID, userID)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE memberships
SET disabled_at = NULL, status = 'active', updated_at = now()
WHERE organization_id = $1 AND user_id = $2 AND disabled_at IS NOT NULL`, orgID, userID); err != nil {
		return fmt.Errorf("enable membership: %w", err)
	}
	// Only the keys the disable turned off. A key the owner (reason NULL) or
	// anything else disabled before stays off; a removed membership's keys
	// carry org_membership_removed and never match.
	if _, err := tx.ExecContext(ctx, `
UPDATE api_keys
SET disabled_at = NULL, disabled_reason = NULL, updated_at = now()
WHERE user_id = $1 AND organization_id = $2
  AND revoked_at IS NULL
  AND disabled_reason = $3`, userID, orgID, apikey.DisabledReasonOrgMembershipDisabled); err != nil {
		return fmt.Errorf("re-enable org-bound api keys: %w", err)
	}
	return nil
}

// disableOrgBoundKeysTx turns off the user's unrevoked keys bound to the org.
// Keys bound to any other org (their personal org included) are untouched.
//
//   - disable (org_membership_disabled): only live keys. A key already off
//     keeps its instant and reason, so a key the person switched off stays
//     theirs, and re-enable restores only what the disable turned off.
//   - removal (org_membership_removed): EVERY unrevoked key bound to the org
//     takes the permanent reason, keeping its original disabled_at. A key the
//     person had switched off themselves must not be switchable back on after
//     they left the org, and nothing re-enables this reason.
func disableOrgBoundKeysTx(ctx context.Context, tx *sql.Tx, orgID, userID int64, reason string) error {
	query := `
UPDATE api_keys
SET disabled_at = now(), disabled_reason = $3, updated_at = now()
WHERE user_id = $1 AND organization_id = $2 AND revoked_at IS NULL
  AND disabled_at IS NULL`
	if reason == apikey.DisabledReasonOrgMembershipRemoved {
		query = `
UPDATE api_keys
SET disabled_at = COALESCE(disabled_at, now()), disabled_reason = $3, updated_at = now()
WHERE user_id = $1 AND organization_id = $2 AND revoked_at IS NULL
  AND disabled_reason IS DISTINCT FROM $3`
	}
	if _, err := tx.ExecContext(ctx, query, userID, orgID, reason); err != nil {
		return fmt.Errorf("disable org-bound api keys: %w", err)
	}
	return nil
}

// endOrgSessionsTx ends the user's standing in the org, and only there:
//
//   - session rows recorded against this org (sessions.organization_id) are
//     revoked with their refresh tokens; sessions and refresh tokens linked to
//     another org, or to none, are kept;
//   - an active organization pointing at this org is cleared, so the next
//     request resolves no scope here.
//
// Account-level refresh tokens are NOT revoked: the person
// stays signed in and keeps working in their other organizations. Their
// access to this org is refused at once because every org-scoped check reads
// the membership status. MCP organization tokens and application delegations
// follow the membership's status through their own predicates / the
// identity-events trigger.
func endOrgSessionsTx(ctx context.Context, tx *sql.Tx, orgID, userID int64) error {
	if _, err := tx.ExecContext(ctx, `
UPDATE refresh_tokens SET revoked_at = now()
WHERE user_id = $1 AND revoked_at IS NULL
  AND session_id IN (SELECT id FROM sessions WHERE user_id = $1 AND organization_id = $2 AND revoked_at IS NULL)`,
		userID, orgID); err != nil {
		return fmt.Errorf("revoke org session refresh tokens: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE sessions SET revoked_at = now(), updated_at = now()
WHERE user_id = $1 AND organization_id = $2 AND revoked_at IS NULL`, userID, orgID); err != nil {
		return fmt.Errorf("revoke org sessions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE users SET active_organization_id = NULL, updated_at = now()
WHERE id = $1 AND active_organization_id = $2`, userID, orgID); err != nil {
		return fmt.Errorf("clear active organization: %w", err)
	}
	return nil
}

func bumpRBACVersionTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
UPDATE rbac_meta SET schema_version = schema_version + 1, updated_at = now() WHERE id = 1`); err != nil {
		return fmt.Errorf("bump auth rbac version: %w", err)
	}
	return nil
}
