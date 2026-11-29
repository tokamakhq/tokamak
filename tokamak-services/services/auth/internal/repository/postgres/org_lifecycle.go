package postgres

// Auth's receiving side for the explicit org lifecycle facts core emits on the
// auth-sync outbox: org.archived, org.unarchived, org.deleted, org.merged
// (billing subject contract BS-16/BS-18, open question Q5).
//
// WHAT AUTH CAN AND CANNOT MATERIALIZE, stated plainly, because the honest
// answer differs per kind:
//
//   - archived / unarchived: FULLY materialized. organizations.archived_at
//     is the column the org switcher and
//     SetActiveOrganization already gate on.
//   - deleted: materialized as a TOMBSTONE IN PLACE — deleted_at is stamped
//     and the row stays. Auth's mirror row is never hard-deleted (BS-7 wants
//     a permanent tombstone, and a revoked key's binding must stay resolvable
//     for audit). archived_at is stamped in the same statement because
//     SetActiveOrganization and IsOrgMember gate on archived_at, NOT on
//     deleted_at — a row tombstoned without it would still be switchable to.
//   - merged: PARTIALLY materialized. The absorbed side is tombstoned exactly
//     like a delete, but auth has no alias table, so the "A → B" mapping is
//     recorded in rbac_audit_log rather than resolved. The alias belongs to
//     billing's subject projection (BS-12), which does not exist yet.
//
// Everything is recorded in rbac_audit_log regardless of how much was
// materialized, so a fact auth cannot act on is durable rather than dropped.
// A silently-dropped lifecycle event is indistinguishable from one that never
// arrived (BS-11).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// OrgLifecycleFact is one lifecycle fact received from core.
//
// SubjectVersion is the monotone order-carrier of BS-11a (core stamps it from
// the outbox row id).
//
// AUTH DOES NOT ORDER ON IT, and that is a real limitation rather than a
// design choice. Recording a last-applied version per org needs a column, and
// this change adds no migration. Auth's writes are individually IDEMPOTENT
// (stamp-if-null, clear-if-set, revoke-if-live) but they are NOT commutative:
// archive and unarchive are reversible toggles, so applying an older
// unarchive after a newer archive would clear archived_at and make an
// archived organization admissible again.
//
// What closes that today is the PRODUCER, not this receiver: the dispatcher
// delivers strictly in outbox-id order and stops at a backed-off row rather
// than skipping it (see authsync.Dispatcher.drainLocked). The residual hole is
// the commit-order inversion documented on authsync.StampSubjectVersion. When
// the per-org counter migration lands, this receiver should store the version
// and no-op anything `<=` it, in the same transaction as the materializing
// write.
//
// The version is recorded on every fact regardless, so an operator can
// reconstruct the order auth actually saw.
type OrgLifecycleFact struct {
	Kind             string
	OrgID            int64
	BillingSubjectID string
	SubjectVersion   int64
	OccurredAt       time.Time
	Actor            string
	// IntoOrgID / IntoBillingSubjectID name the merge SURVIVOR. Set only for
	// org.merged, where OrgID/BillingSubjectID are the absorbed side.
	IntoOrgID            int64
	IntoBillingSubjectID string
}

// OrgLifecycleOutcome reports what auth actually did, so the caller can answer
// with it instead of an opaque 204. It is the difference between "applied" and
// "recorded but not applied", which an operator needs and a bare status code
// cannot carry.
type OrgLifecycleOutcome struct {
	// Applied is true when the mirror row was changed by this fact. False
	// covers both a duplicate (already in that state) and a refusal.
	Applied bool
	// Refusal names why the fact was not applied, empty when it was. The only
	// value today is "subject_terminal": an archive/unarchive arriving for a
	// row already tombstoned. DELETED is terminal (BS-11c), so a reordered
	// or replayed reversible transition must not resurrect it.
	Refusal string
	// KeysRevoked counts credentials terminally revoked by this fact.
	KeysRevoked int64
	// MirrorFound is false when auth has no mirror row for the org at all —
	// the delete-before-create ordering of BS-11b. The fact is still recorded.
	MirrorFound bool
}

const (
	// RefusalSubjectTerminal is returned when a reversible transition arrives
	// for an already-tombstoned mirror row.
	RefusalSubjectTerminal = "subject_terminal"

	// RefusalSubjectMismatch is returned when the fact's billing_subject_id
	// disagrees with the public_id on the mirror row it names.
	//
	// This is the corruption BS-3 exists to prevent, seen from auth: the
	// numeric org id and the canonical subject are two independent
	// identifiers, and a fact that pairs them wrongly would revoke org A's
	// credentials while the audit trail claims subject B. FAIL CLOSED — do
	// not apply either interpretation.
	RefusalSubjectMismatch = "subject_mismatch"
)

// SetOrganizationMirrorArchived stamps or clears archived_at on the mirror
// row. archived reports the direction.
//
// Both directions are conditional on the row NOT being tombstoned, which is
// what makes DELETED terminal on the auth side: a redelivered org.unarchived
// (at-least-once delivery makes that a certainty, not a risk) cannot make a
// deleted org switchable again.
//
// Both are also conditional on the current value, so a replay is a no-op
// rather than a re-stamp with a later timestamp — the first fact's moment is
// the one that becomes durable.
func (s *Store) SetOrganizationMirrorArchived(ctx context.Context, orgID int64, billingSubjectID string, archived bool, at time.Time) (OrgLifecycleOutcome, error) {
	out := OrgLifecycleOutcome{}
	if s == nil {
		return out, ErrNoCredential
	}
	if orgID <= 0 {
		return out, fmt.Errorf("organization id is required")
	}
	state, found, err := s.mirrorState(ctx, orgID)
	if err != nil {
		return out, err
	}
	out.MirrorFound = found
	if !found {
		return out, nil
	}
	if state.mismatched(billingSubjectID) {
		out.Refusal = RefusalSubjectMismatch
		return out, nil
	}
	if state.deleted {
		out.Refusal = RefusalSubjectTerminal
		return out, nil
	}

	var result sql.Result
	if archived {
		result, err = s.db.ExecContext(ctx, `
UPDATE organizations SET archived_at = $2, updated_at = now()
WHERE id = $1 AND deleted_at IS NULL AND archived_at IS NULL`, orgID, at.UTC())
	} else {
		result, err = s.db.ExecContext(ctx, `
UPDATE organizations SET archived_at = NULL, updated_at = now()
WHERE id = $1 AND deleted_at IS NULL AND archived_at IS NOT NULL`, orgID)
	}
	if err != nil {
		return out, fmt.Errorf("set organization mirror archived: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return out, fmt.Errorf("set organization mirror archived rows: %w", err)
	}
	out.Applied = rows > 0
	return out, nil
}

// TerminalizeOrganizationMirror tombstones the mirror row AND revokes every
// live key bound to the org, in ONE transaction. It backs both org.deleted and
// org.merged, which have the same auth-side materialization.
//
// The row is never removed: BS-7 requires a permanent tombstone, and auth's
// api_keys still reference the org, so a hard delete would either fail on the
// FK or destroy the ability to attribute historical spend.
//
// WHY ONE TRANSACTION rather than revoke-then-tombstone as two statements.
// Two statements leave a window in which a key can be bound after the
// revocation UPDATE and before archived_at is stamped — and that key stays
// LIVE on an organization the caller has just been told is terminal. It is the
// PB-3 downgrade hazard in a different shape, and it survives any ordering of
// the two statements. Inside one transaction the window closes at COMMIT, and
// after the commit `archived_at IS NOT NULL` makes the org unbindable: both
// IsOrgMember and SetActiveOrganization — the predicates that authorize
// pinning a new key to an org — filter on archived_at.
//
// A residual anomaly remains under READ COMMITTED: a key-creation transaction
// that read `archived_at IS NULL` before this commit can still insert
// afterwards. Closing that requires the key-creation path to re-check the org
// under a row lock it takes itself, which is A2b's territory (it owns the
// binding path and the fail-closed FK).
func (s *Store) TerminalizeOrganizationMirror(ctx context.Context, orgID int64, billingSubjectID string, at time.Time) (OrgLifecycleOutcome, error) {
	out := OrgLifecycleOutcome{}
	if s == nil {
		return out, ErrNoCredential
	}
	if orgID <= 0 {
		return out, fmt.Errorf("organization id is required")
	}
	stamp := at.UTC()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return out, fmt.Errorf("begin organization terminalize: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	// Read the row under a lock so a concurrent lifecycle fact for the same
	// org cannot interleave between the check and the writes.
	var deleted bool
	var publicID string
	err = tx.QueryRowContext(ctx, `
SELECT deleted_at IS NOT NULL, COALESCE(public_id, '')
FROM organizations WHERE id = $1 FOR UPDATE`, orgID).Scan(&deleted, &publicID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// BS-11b's delete-before-create ordering. Nothing to materialize;
			// the caller still records the fact.
			return out, nil
		}
		return out, fmt.Errorf("lock organization mirror: %w", err)
	}
	out.MirrorFound = true
	if mirrorSubjectMismatch(publicID, billingSubjectID) {
		out.Refusal = RefusalSubjectMismatch
		return out, nil
	}

	// Revoked inside the same transaction as the tombstone. Idempotent: a
	// replay revokes nothing and reports 0.
	revoked, err := tx.ExecContext(ctx, `
UPDATE api_keys SET revoked_at = $2, updated_at = now()
WHERE organization_id = $1 AND revoked_at IS NULL`, orgID, stamp)
	if err != nil {
		return out, fmt.Errorf("revoke organization api keys: %w", err)
	}
	revokedRows, err := revoked.RowsAffected()
	if err != nil {
		return out, fmt.Errorf("revoke organization api keys rows: %w", err)
	}

	// archived_at is set alongside deleted_at deliberately: the org-switcher
	// query filters on both, but SetActiveOrganization and IsOrgMember filter
	// on archived_at ONLY, so a row with deleted_at alone would still be
	// switchable and still bindable by a new key.
	//
	// COALESCE, not assignment: a replay must not re-stamp with a later
	// timestamp. The first fact's moment is the one that becomes durable.
	tombstoned, err := tx.ExecContext(ctx, `
UPDATE organizations
SET deleted_at = COALESCE(deleted_at, $2),
    archived_at = COALESCE(archived_at, $2),
    updated_at = now()
WHERE id = $1 AND deleted_at IS NULL`, orgID, stamp)
	if err != nil {
		return out, fmt.Errorf("tombstone organization mirror: %w", err)
	}
	tombstonedRows, err := tombstoned.RowsAffected()
	if err != nil {
		return out, fmt.Errorf("tombstone organization mirror rows: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return OrgLifecycleOutcome{}, fmt.Errorf("commit organization terminalize: %w", err)
	}
	tx = nil

	out.KeysRevoked = revokedRows
	// Applied reports whether THIS delivery changed anything. A replay of an
	// already-tombstoned org revokes nothing and tombstones nothing.
	out.Applied = tombstonedRows > 0 || revokedRows > 0
	return out, nil
}

// RecordOrgLifecycleFact appends the fact to rbac_audit_log and RETURNS AN
// ERROR when it cannot.
//
// This is the "nothing is silently dropped" guarantee, and it only holds if the
// write is allowed to fail the request. It deliberately does NOT use the
// best-effort recordAudit helper the RBAC paths use: those describe a mutation
// that already committed and whose loss costs an audit line, whereas this row
// is the ONLY durable record that a financial fact arrived and what auth
// decided about it. A swallowed failure here plus a 200 response makes the
// fact vanish — core marks the outbox row dispatched and never re-sends it.
//
// It runs for every fact: applied, duplicate, refused, malformed, and for facts
// about organizations auth has never mirrored. The caller returns 500 on error
// so core retries; the materializing writes are idempotent, so a retry is safe.
//
// The merge alias lives here too, under explicit `into_*` keys. Auth has no
// alias table (BS-12 belongs to billing's projection), so this row is the only
// place the A->B direction is recorded on the auth side — another reason it
// cannot be best-effort.
func (s *Store) RecordOrgLifecycleFact(ctx context.Context, fact OrgLifecycleFact, outcome OrgLifecycleOutcome) error {
	if s == nil {
		return ErrNoCredential
	}
	after := map[string]any{
		"billing_subject_id": fact.BillingSubjectID,
		"subject_version":    fact.SubjectVersion,
		"occurred_at":        fact.OccurredAt.UTC(),
		"actor":              fact.Actor,
		"applied":            outcome.Applied,
		"mirror_found":       outcome.MirrorFound,
		"keys_revoked":       outcome.KeysRevoked,
	}
	if outcome.Refusal != "" {
		after["refusal"] = outcome.Refusal
	}
	if fact.IntoOrgID != 0 || fact.IntoBillingSubjectID != "" {
		// The surviving side of a merge. Recorded under explicit keys rather
		// than as a second target so a reader can never mistake which
		// direction the merge ran.
		after["into_organization_id"] = fact.IntoOrgID
		after["into_billing_subject_id"] = fact.IntoBillingSubjectID
	}
	raw, err := json.Marshal(after)
	if err != nil {
		return fmt.Errorf("encode org lifecycle audit payload: %w", err)
	}
	reason := outcome.Refusal
	if reason == "" && !outcome.MirrorFound {
		// BS-11b's delete-before-create ordering: the fact arrived for an org
		// auth has never mirrored. Recorded, not an error.
		//
		// NOTE: recording it is all auth can do. BS-11b's requirement to
		// create a TERMINAL SUBJECT TOMBSTONE for an unseen delete/merge is
		// addressed to billing's subject projection, which owns the state
		// machine and the table; auth has neither. The residual auth-side
		// hazard — a later org.upsert creating a live mirror for an org whose
		// delete already arrived — is bounded by the fact that both events
		// come from the same id-ordered outbox and core creates before it
		// deletes, so the create cannot arrive second. SyncOrganizationMirror
		// also never clears deleted_at, so an existing tombstone survives an
		// upsert.
		reason = "mirror_absent"
	}
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO rbac_audit_log (actor_kind, actor_id, action, target_kind, target_id, before, after, reason)
VALUES ('system', NULL, $1, 'org', $2, NULL, $3, NULLIF($4, ''))`,
		strings.TrimSpace(fact.Kind), fact.OrgID, raw, reason); err != nil {
		return fmt.Errorf("record org lifecycle fact: %w", err)
	}
	return nil
}

// orgMirrorState is what a lifecycle write needs to know about the row before
// touching it.
type orgMirrorState struct {
	deleted  bool
	publicID string
}

// mismatched reports whether the fact's billing subject disagrees with the
// mirror row's public_id.
func (s orgMirrorState) mismatched(billingSubjectID string) bool {
	return mirrorSubjectMismatch(s.publicID, billingSubjectID)
}

// mirrorSubjectMismatch compares the mirror's public_id against the subject a
// fact claims for it.
//
// An EMPTY mirror public_id is not a mismatch: auth's mirror is filled from
// core's org.upsert, and a row that predates it (or a partially-synced row) has
// nothing to compare against. Refusing those would strand real facts. A
// non-empty disagreement, on the other hand, is the BS-3 corruption — two
// identifiers for two different organizations paired in one event — and is
// refused.
func mirrorSubjectMismatch(mirrorPublicID, billingSubjectID string) bool {
	mirrorPublicID = strings.TrimSpace(mirrorPublicID)
	billingSubjectID = strings.TrimSpace(billingSubjectID)
	if mirrorPublicID == "" || billingSubjectID == "" {
		return false
	}
	return mirrorPublicID != billingSubjectID
}

// mirrorState reads the row's tombstone flag and public_id.
func (s *Store) mirrorState(ctx context.Context, orgID int64) (orgMirrorState, bool, error) {
	var state orgMirrorState
	err := s.db.QueryRowContext(ctx, `
SELECT deleted_at IS NOT NULL, COALESCE(public_id, '')
FROM organizations WHERE id = $1`, orgID).Scan(&state.deleted, &state.publicID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return orgMirrorState{}, false, nil
		}
		return orgMirrorState{}, false, fmt.Errorf("read organization mirror state: %w", err)
	}
	return state, true, nil
}
