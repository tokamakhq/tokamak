package postgres

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// These tests need a real Postgres (TOKAMAK_AUTH_TEST_DB_DSN) because what is
// under test IS the SQL: the conditional predicates that make each write
// idempotent and that keep a tombstone terminal. A fake store would prove
// nothing about them.

func seedOrgKey(t *testing.T, store *Store, userID, orgID int64, raw string) {
	t.Helper()
	if _, err := store.db.ExecContext(ctx(), `
INSERT INTO api_keys (user_id, organization_id, name, prefix, suffix, hash, source, expires_at, billing_subject_id)
VALUES ($1, $2, 'lifecycle', 'sk_test', 'tail', $3, 'manual', now() + interval '1 hour', (SELECT public_id FROM organizations WHERE id=$2))`,
		userID, orgID, hashAPIKey(raw)); err != nil {
		t.Fatalf("seed org-bound api key: %v", err)
	}
}

// seedLifecycleOrg wraps seedOrg with two defenses this file needs and the
// borrowed helper does not provide: a per-run unique name, so re-running the
// suite against a persistent database cannot collide on public_id; and a
// sequence bump first, because the org-sync mirror path (org_sync.go) inserts
// organizations with explicit ids from core without advancing the serial
// sequence, so a serial insert after those tests would collide on the pkey.
// Returns the id and the public_id it seeded.
func seedLifecycleOrg(t *testing.T, store *Store, name string) (int64, string) {
	t.Helper()
	if _, err := store.db.ExecContext(ctx(), `
SELECT setval(pg_get_serial_sequence('organizations', 'id'),
              (SELECT COALESCE(MAX(id), 1) FROM organizations), true)`); err != nil {
		t.Fatalf("advance organizations id sequence: %v", err)
	}
	unique := fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
	orgID := seedOrg(t, store, unique, false)
	subject := fmt.Sprintf("org_%016x", orgID)
	if _, err := store.db.ExecContext(ctx(), `UPDATE organizations SET public_id=$1 WHERE id=$2`, subject, orgID); err != nil {
		t.Fatal(err)
	}
	return orgID, subject
}

func liveKeyCount(t *testing.T, store *Store, orgID int64) int64 {
	t.Helper()
	var count int64
	if err := store.db.QueryRowContext(ctx(),
		`SELECT count(*) FROM api_keys WHERE organization_id = $1 AND revoked_at IS NULL`,
		orgID).Scan(&count); err != nil {
		t.Fatalf("count live keys: %v", err)
	}
	return count
}

func mirrorTimes(t *testing.T, store *Store, orgID int64) (archived, deleted *time.Time) {
	t.Helper()
	if err := store.db.QueryRowContext(ctx(),
		`SELECT archived_at, deleted_at FROM organizations WHERE id = $1`, orgID).
		Scan(&archived, &deleted); err != nil {
		t.Fatalf("read mirror times: %v", err)
	}
	return archived, deleted
}

func TestSetOrganizationMirrorArchivedIsIdempotentAndReversible(t *testing.T) {
	store := openTestStore(t)
	orgID, _ := seedLifecycleOrg(t, store, "lifecycle-archive")
	at := time.Date(2026, 8, 23, 9, 0, 0, 0, time.UTC)

	out, err := store.SetOrganizationMirrorArchived(ctx(), orgID, "", true, at)
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	if !out.Applied || !out.MirrorFound {
		t.Fatalf("first archive outcome = %+v, want applied", out)
	}
	archived, deleted := mirrorTimes(t, store, orgID)
	if archived == nil || !archived.UTC().Equal(at) {
		t.Errorf("archived_at = %v, want %s", archived, at)
	}
	if deleted != nil {
		t.Errorf("deleted_at = %v, want NULL — archival is reversible", deleted)
	}

	// A replay must not re-stamp with a later timestamp: the first fact's
	// moment is the one that becomes durable.
	later := at.Add(time.Hour)
	out, err = store.SetOrganizationMirrorArchived(ctx(), orgID, "", true, later)
	if err != nil {
		t.Fatalf("replay archive: %v", err)
	}
	if out.Applied {
		t.Error("replayed archive reported applied; it must be a no-op")
	}
	archived, _ = mirrorTimes(t, store, orgID)
	if !archived.UTC().Equal(at) {
		t.Errorf("archived_at = %s after replay, want the original %s", archived, at)
	}

	out, err = store.SetOrganizationMirrorArchived(ctx(), orgID, "", false, later)
	if err != nil {
		t.Fatalf("unarchive: %v", err)
	}
	if !out.Applied {
		t.Error("unarchive should apply")
	}
	if archived, _ = mirrorTimes(t, store, orgID); archived != nil {
		t.Errorf("archived_at = %v after unarchive, want NULL", archived)
	}
}

// TestReversibleTransitionsRefuseATombstonedMirror pins BS-11c on the SQL
// itself: DELETED is terminal, so a redelivered org.unarchived cannot make a
// tombstoned org switchable again. At-least-once delivery makes that
// redelivery a certainty rather than a risk.
func TestReversibleTransitionsRefuseATombstonedMirror(t *testing.T) {
	store := openTestStore(t)
	orgID, _ := seedLifecycleOrg(t, store, "lifecycle-terminal")
	at := time.Date(2026, 8, 23, 9, 0, 0, 0, time.UTC)

	if _, err := store.TerminalizeOrganizationMirror(ctx(), orgID, "", at); err != nil {
		t.Fatalf("tombstone: %v", err)
	}
	for _, archived := range []bool{false, true} {
		out, err := store.SetOrganizationMirrorArchived(ctx(), orgID, "", archived, at.Add(time.Hour))
		if err != nil {
			t.Fatalf("archived=%v on tombstoned org: %v", archived, err)
		}
		if out.Refusal != RefusalSubjectTerminal {
			t.Errorf("archived=%v refusal = %q, want %q", archived, out.Refusal, RefusalSubjectTerminal)
		}
		if out.Applied {
			t.Errorf("archived=%v was applied to a tombstoned org", archived)
		}
	}
	_, deleted := mirrorTimes(t, store, orgID)
	if deleted == nil {
		t.Fatal("the tombstone was cleared")
	}
}

func TestTombstoneOrganizationMirrorStampsBothColumnsAndIsIdempotent(t *testing.T) {
	store := openTestStore(t)
	orgID, _ := seedLifecycleOrg(t, store, "lifecycle-tombstone")
	at := time.Date(2026, 8, 23, 9, 0, 0, 0, time.UTC)

	out, err := store.TerminalizeOrganizationMirror(ctx(), orgID, "", at)
	if err != nil {
		t.Fatalf("tombstone: %v", err)
	}
	if !out.Applied {
		t.Fatal("first tombstone should apply")
	}
	archived, deleted := mirrorTimes(t, store, orgID)
	if deleted == nil || !deleted.UTC().Equal(at) {
		t.Errorf("deleted_at = %v, want %s", deleted, at)
	}
	// archived_at matters as much as deleted_at: SetActiveOrganization and
	// IsOrgMember gate on archived_at ONLY, so a row tombstoned without it
	// would still be switchable and still bindable by a new key.
	if archived == nil || !archived.UTC().Equal(at) {
		t.Errorf("archived_at = %v, want %s stamped alongside the tombstone", archived, at)
	}

	out, err = store.TerminalizeOrganizationMirror(ctx(), orgID, "", at.Add(time.Hour))
	if err != nil {
		t.Fatalf("replay tombstone: %v", err)
	}
	if out.Applied {
		t.Error("replayed tombstone reported applied")
	}
	_, deleted = mirrorTimes(t, store, orgID)
	if !deleted.UTC().Equal(at) {
		t.Errorf("deleted_at = %s after replay, want the original %s", deleted, at)
	}

	// The row survives: BS-7 wants a permanent tombstone, and a revoked key's
	// binding must stay resolvable for audit.
	var exists bool
	if err := store.db.QueryRowContext(ctx(),
		`SELECT EXISTS (SELECT 1 FROM organizations WHERE id = $1)`, orgID).Scan(&exists); err != nil {
		t.Fatalf("check row survival: %v", err)
	}
	if !exists {
		t.Error("the mirror row was removed; it must be tombstoned in place")
	}
}

func TestLifecycleWritesReportAnAbsentMirror(t *testing.T) {
	store := openTestStore(t)
	const missing = int64(987654)

	out, err := store.SetOrganizationMirrorArchived(ctx(), missing, "", true, time.Now())
	if err != nil {
		t.Fatalf("archive missing org: %v", err)
	}
	if out.MirrorFound || out.Applied {
		t.Errorf("outcome = %+v, want mirror_found=false applied=false", out)
	}
	out, err = store.TerminalizeOrganizationMirror(ctx(), missing, "", time.Now())
	if err != nil {
		t.Fatalf("tombstone missing org: %v", err)
	}
	if out.MirrorFound || out.Applied {
		t.Errorf("outcome = %+v, want mirror_found=false applied=false", out)
	}
}

// TestTerminalizeRevokesRatherThanUnbinds is the Q8 hazard in test form:
// clearing organization_id (the old ON DELETE SET NULL behaviour) would
// silently turn a paying org's keys into free-tier unbound ones. The binding
// must survive; only the credential dies.
//
// It also pins that the revocation and the tombstone are ONE transaction, which
// is what closes the window where a key bound between two separate statements
// stayed live on an org already recorded as terminal.
func TestTerminalizeRevokesRatherThanUnbinds(t *testing.T) {
	store := openTestStore(t)
	orgID, _ := seedLifecycleOrg(t, store, "lifecycle-keys")
	otherOrgID, _ := seedLifecycleOrg(t, store, "lifecycle-keys-other")
	userID := seedUser(t, store, "lifecycle-key-owner", "keys@example.com")
	seedOrgKey(t, store, userID, orgID, "raw-one")
	seedOrgKey(t, store, userID, orgID, "raw-two")
	seedOrgKey(t, store, userID, otherOrgID, "raw-other")

	out, err := store.TerminalizeOrganizationMirror(ctx(), orgID, "", time.Now().UTC())
	if err != nil {
		t.Fatalf("terminalize: %v", err)
	}
	if out.KeysRevoked != 2 {
		t.Errorf("revoked = %d, want 2", out.KeysRevoked)
	}
	if got := liveKeyCount(t, store, orgID); got != 0 {
		t.Errorf("live keys for the deleted org = %d, want 0", got)
	}
	if got := liveKeyCount(t, store, otherOrgID); got != 1 {
		t.Errorf("another org's keys were revoked (live = %d, want 1)", got)
	}
	// The same transaction must have stamped the tombstone — a revocation
	// without it would leave the org bindable by a NEW key.
	archived, deleted := mirrorTimes(t, store, orgID)
	if deleted == nil || archived == nil {
		t.Errorf("archived_at = %v deleted_at = %v, want both stamped in the same transaction", archived, deleted)
	}

	var boundStillSet int64
	if err := store.db.QueryRowContext(ctx(),
		`SELECT count(*) FROM api_keys WHERE organization_id = $1`, orgID).Scan(&boundStillSet); err != nil {
		t.Fatalf("count bound keys: %v", err)
	}
	if boundStillSet != 2 {
		t.Errorf("bound rows = %d, want 2 — revocation must NOT clear organization_id (PB-2)", boundStillSet)
	}

	// Idempotent: a replay revokes nothing and re-stamps nothing.
	out, err = store.TerminalizeOrganizationMirror(ctx(), orgID, "", time.Now().UTC())
	if err != nil {
		t.Fatalf("replay terminalize: %v", err)
	}
	if out.KeysRevoked != 0 || out.Applied {
		t.Errorf("replay outcome = %+v, want nothing revoked and applied=false", out)
	}
}

// TestTerminalizeRefusesASubjectMismatch: the numeric org id and the canonical
// subject in one fact name DIFFERENT organizations. Nothing may be tombstoned
// or revoked on either reading — this is the corruption BS-3 exists to prevent.
func TestTerminalizeRefusesASubjectMismatch(t *testing.T) {
	store := openTestStore(t)
	orgID, _ := seedLifecycleOrg(t, store, "lifecycle-mismatch")
	userID := seedUser(t, store, "lifecycle-mismatch-owner", "mismatch@example.com")
	seedOrgKey(t, store, userID, orgID, "raw-mismatch")

	// seedOrg writes public_id = "org_" + name, so any other value mismatches.
	out, err := store.TerminalizeOrganizationMirror(ctx(), orgID, "org_ffffffffffffffff", time.Now().UTC())
	if err != nil {
		t.Fatalf("terminalize: %v", err)
	}
	if out.Refusal != RefusalSubjectMismatch {
		t.Fatalf("refusal = %q, want %q", out.Refusal, RefusalSubjectMismatch)
	}
	if out.Applied || out.KeysRevoked != 0 {
		t.Errorf("outcome = %+v, want nothing applied", out)
	}
	if got := liveKeyCount(t, store, orgID); got != 1 {
		t.Errorf("live keys = %d, want 1 — a mismatched fact must not revoke", got)
	}
	if _, deleted := mirrorTimes(t, store, orgID); deleted != nil {
		t.Error("a mismatched fact must not tombstone")
	}
}

// TestArchiveRefusesASubjectMismatch is the same guard on the reversible path.
func TestArchiveRefusesASubjectMismatch(t *testing.T) {
	store := openTestStore(t)
	orgID, _ := seedLifecycleOrg(t, store, "lifecycle-mismatch-archive")

	out, err := store.SetOrganizationMirrorArchived(ctx(), orgID, "org_ffffffffffffffff", true, time.Now().UTC())
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	if out.Refusal != RefusalSubjectMismatch {
		t.Fatalf("refusal = %q, want %q", out.Refusal, RefusalSubjectMismatch)
	}
	if archived, _ := mirrorTimes(t, store, orgID); archived != nil {
		t.Error("a mismatched fact must not archive")
	}
}

// TestLifecycleWritesAcceptAMatchingSubject: the mismatch guard must not refuse
// the normal path. seedOrg sets public_id to "org_" + the name it was given.
func TestLifecycleWritesAcceptAMatchingSubject(t *testing.T) {
	store := openTestStore(t)
	orgID, publicID := seedLifecycleOrg(t, store, "lifecycle-match")

	out, err := store.SetOrganizationMirrorArchived(ctx(), orgID, publicID, true, time.Now().UTC())
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	if out.Refusal != "" || !out.Applied {
		t.Fatalf("outcome = %+v, want applied with no refusal", out)
	}
}

// TestRecordOrgLifecycleFactIsDurable: the audit row is the "nothing is
// silently dropped" guarantee, and it must exist even for the merge alias auth
// cannot resolve.
func TestRecordOrgLifecycleFactIsDurable(t *testing.T) {
	store := openTestStore(t)
	orgID, _ := seedLifecycleOrg(t, store, "lifecycle-audit")

	if err := store.RecordOrgLifecycleFact(ctx(), OrgLifecycleFact{
		Kind:                 "org.merged",
		OrgID:                orgID,
		BillingSubjectID:     "org_00000000000000a7",
		SubjectVersion:       404,
		OccurredAt:           time.Now().UTC(),
		IntoOrgID:            orgID + 1,
		IntoBillingSubjectID: "org_00000000000000a8",
		Actor:                "usr_42",
	}, OrgLifecycleOutcome{Applied: true, MirrorFound: true, KeysRevoked: 2}); err != nil {
		t.Fatalf("RecordOrgLifecycleFact: %v", err)
	}

	var action, after string
	if err := store.db.QueryRowContext(ctx(), `
SELECT action, COALESCE(after::text, '') FROM rbac_audit_log
WHERE target_kind = 'org' AND target_id = $1
ORDER BY id DESC LIMIT 1`, orgID).Scan(&action, &after); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if action != "org.merged" {
		t.Errorf("action = %q, want org.merged", action)
	}
	// The merge ALIAS lives only in this row — auth has no alias table — so
	// both sides and the actor must be present or the direction is lost.
	for _, want := range []string{"org_00000000000000a7", "org_00000000000000a8", "subject_version", "usr_42"} {
		if !strings.Contains(after, want) {
			t.Errorf("audit payload %q is missing %q", after, want)
		}
	}
}
