package postgres

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/orgprovisioning"
	"tokamak/contract/billingcontract"
)

// seedOrgWithPublicID inserts an organization mirror row with an EXPLICIT
// public_id and returns its numeric id.
//
// The sibling seedOrg (store_is_org_member_test.go) derives public_id from the
// name, which is fine for membership tests but not here: the public_id IS the
// billing subject, so these tests need to state it verbatim and assert on that
// exact string.
func seedOrgWithPublicID(t *testing.T, store *Store, publicID, name string) int64 {
	t.Helper()
	var id int64
	if err := store.db.QueryRowContext(context.Background(), `
INSERT INTO organizations (public_id, name) VALUES ($1, $2) RETURNING id`,
		publicID, name).Scan(&id); err != nil {
		t.Fatalf("seed org %s: %v", publicID, err)
	}
	return id
}

// seedOwnerView writes the two rows PP-3's read-back requires beyond the
// organizations mirror: the owner's ACTIVE OWNER MEMBERSHIP and the org/owner
// RBAC assignment. Core writes both from the same outbox event in production.
//
// Activation refuses without them, which is the point — a mirror row alone does
// not mean "the auth view is complete", and blessing it would hand the user a
// usable key for an org they cannot act in.
func seedOwnerView(t *testing.T, store *Store, orgID, userID int64) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO memberships (organization_id, user_id, role_name, status, created_at, updated_at)
VALUES ($1, $2, 'owner', 'active', now(), now())
ON CONFLICT (organization_id, user_id) DO UPDATE SET role_name = 'owner', status = 'active'`,
		orgID, userID); err != nil {
		t.Fatalf("seed owner membership: %v", err)
	}
	var roleID int64
	if err := store.db.QueryRowContext(ctx, `
SELECT id FROM rbac_role_definitions
WHERE scope_kind = 'org' AND name = 'owner'
ORDER BY COALESCE(is_system, false) DESC, id ASC
LIMIT 1`).Scan(&roleID); err != nil {
		t.Fatalf("resolve org/owner role: %v", err)
	}
	// principal_id is TEXT in rbac_assignments, so the numeric user id is
	// formatted in Go rather than cast in SQL — the driver has no encode plan
	// from int64 to a text column.
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, scope_id, organization_id)
VALUES ($1, 'user', $2, $3, 'org', $4, $4)`,
		newRBACPublicID("rba"), strconv.FormatInt(userID, 10), roleID, orgID); err != nil {
		t.Fatalf("seed owner rbac assignment: %v", err)
	}
}

// seedBoundKey inserts a key already bound to org/subject, bypassing the
// service so the DB-level guards are tested rather than the application ones.
func seedBoundKey(t *testing.T, store *Store, userID, orgID int64, subject, raw string) string {
	t.Helper()
	var id string
	insert := func() error {
		return store.db.QueryRowContext(context.Background(), `
INSERT INTO api_keys (user_id, organization_id, billing_subject_id, name, prefix, suffix, hash, source, expires_at)
VALUES ($1, NULLIF($2, 0), NULLIF($3, ''), 'bind-test', 'sk_test', 'tail', $4, 'manual', now() + interval '1 hour')
RETURNING id::text`, userID, orgID, subject, hashAPIKey(raw)).Scan(&id)
	}
	if subject == "" {
		// An unbound fixture is a PRE-MIGRATION row by definition — the PB-4
		// guard refuses to create one otherwise.
		insertBypassingBindingGuard(t, store, insert)
		return id
	}
	if err := insert(); err != nil {
		t.Fatalf("seed bound key: %v", err)
	}
	return id
}

// TestOrgDeleteIsRefusedUntilKeysAreRevoked is the Q8 acceptance test, and the
// order of the assertions IS the contract: the database refuses the delete
// while a bound key exists, the explicit revocation path clears the block, and
// only then does the delete succeed.
//
// The pre-A2b behaviour it replaces was silent: ON DELETE SET NULL let the
// delete through and quietly un-bound the keys, turning a paying org's
// credentials into free-tier ones (PB-3) with no audit record. So the test
// also asserts what must NOT happen — that no key is left un-bound-but-alive.
func TestOrgDeleteIsRefusedUntilKeysAreRevoked(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-bind-1", "bind@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_00000000000000f1", "Bind Co")
	keyID := seedBoundKey(t, store, uid, orgID, "org_00000000000000f1", "sk_test_bound_1")

	// 1. The FK refuses the delete. This is the whole point of RESTRICT: a
	//    referential action cannot be forgotten, whereas an application-level
	//    "revoke first" step can.
	if _, err := store.db.ExecContext(ctx, `DELETE FROM organizations WHERE id = $1`, orgID); err == nil {
		t.Fatal("deleting an org with a live bound key must be refused by the FK")
	}

	// The key must still be bound after the refused delete — the failure mode
	// being fixed is precisely a key that survives with organization_id NULL.
	key, ok, err := store.FindAPIKeyByID(ctx, keyID)
	if err != nil || !ok {
		t.Fatalf("FindAPIKeyByID = (%v, %v)", ok, err)
	}
	if key.OrganizationID != orgID || key.BillingSubjectID != "org_00000000000000f1" {
		t.Fatalf("key lost its binding after a refused delete: org=%d subject=%q",
			key.OrganizationID, key.BillingSubjectID)
	}

	// 2. Count reports the blocker so a caller can explain it instead of
	//    surfacing a raw constraint violation.
	if live, err := store.CountLiveAPIKeysForOrganization(ctx, orgID); err != nil || live != 1 {
		t.Fatalf("CountLiveAPIKeysForOrganization = (%d, %v), want (1, nil)", live, err)
	}

	// 3. The explicit revocation path clears it.
	revoked, err := store.RevokeAPIKeysForOrganization(ctx, orgID)
	if err != nil || revoked != 1 {
		t.Fatalf("RevokeAPIKeysForOrganization = (%d, %v), want (1, nil)", revoked, err)
	}
	// Idempotent: a redelivered call revokes nothing and reports 0, which is
	// what lets core poll it as a gate.
	if again, err := store.RevokeAPIKeysForOrganization(ctx, orgID); err != nil || again != 0 {
		t.Fatalf("second revoke = (%d, %v), want (0, nil)", again, err)
	}
	if live, err := store.CountLiveAPIKeysForOrganization(ctx, orgID); err != nil || live != 0 {
		t.Fatalf("live keys after revoke = (%d, %v), want (0, nil)", live, err)
	}

	// The revoked key keeps its binding for audit (PB-2) — revocation is not
	// un-binding.
	revokedKey, _, err := store.FindAPIKeyByID(ctx, keyID)
	if err != nil {
		t.Fatalf("re-read revoked key: %v", err)
	}
	if revokedKey.RevokedAt == nil {
		t.Fatal("key was not revoked")
	}
	if revokedKey.OrganizationID != orgID {
		t.Fatalf("revoked key lost its binding: org=%d", revokedKey.OrganizationID)
	}

	// 4. The audit trail NAMES the key, one row per credential. An aggregate
	//    "revoked: 1" cannot answer which keys an org deletion killed, and
	//    correlating by revoked_at afterwards is inference rather than audit —
	//    an owner revoking their own key in the same second is
	//    indistinguishable. The summary row is kept as well, so both must exist.
	var perKey int
	if err := store.db.QueryRowContext(ctx, `
SELECT count(*) FROM rbac_audit_log
WHERE action = 'api_keys.revoked' AND target_kind = 'org' AND target_id = $1
  AND after->>'api_key_id' = $2
  AND after->>'reason' = 'organization_deleted'`, orgID, keyID).Scan(&perKey); err != nil {
		t.Fatalf("count per-key revocation audit rows: %v", err)
	}
	if perKey != 1 {
		t.Fatalf("per-key revocation audit rows for key %s = %d, want 1", keyID, perKey)
	}
	var summary int
	if err := store.db.QueryRowContext(ctx, `
SELECT count(*) FROM rbac_audit_log
WHERE action = 'api_keys.org_revoked' AND target_id = $1`, orgID).Scan(&summary); err != nil {
		t.Fatalf("count summary audit rows: %v", err)
	}
	if summary != 1 {
		t.Fatalf("summary audit rows = %d, want exactly 1 (the idempotent second revoke must not add one)", summary)
	}

	// 5. Now the delete is legal. A revoked key still references the org, so
	//    this also proves the revocation path — not the FK — is what unblocks
	//    it, i.e. the row is deleted by cascading through the revoked keys.
	if _, err := store.db.ExecContext(ctx, `DELETE FROM api_keys WHERE id::text = $1`, keyID); err != nil {
		t.Fatalf("hard-delete revoked key: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM organizations WHERE id = $1`, orgID); err != nil {
		t.Fatalf("delete org after revocation: %v", err)
	}
}

// TestAPIKeyBindingIsImmutable drives the migration's trigger, which is the
// enforcement PB-2 asks for. Application discipline is not enough here: a
// backfill migration or a repair script is exactly the actor that re-points a
// binding, and the consequences are un-attributable spend plus a cost-shifting
// escalation (bind to a funded org, spend, rebind).
func TestAPIKeyBindingIsImmutable(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-immutable-1", "immutable@example.com")
	orgA := seedOrgWithPublicID(t, store, "org_0000000000000a01", "Org A")
	orgB := seedOrgWithPublicID(t, store, "org_0000000000000b01", "Org B")
	keyID := seedBoundKey(t, store, uid, orgA, "org_0000000000000a01", "sk_test_immutable")

	// Re-point to another org: refused.
	if _, err := store.db.ExecContext(ctx,
		`UPDATE api_keys SET organization_id = $2 WHERE id::text = $1`, keyID, orgB); err == nil {
		t.Error("re-pointing a bound key to another org must be refused")
	}
	// Un-bind: refused. This is the Q8 hazard again, now blocked even if some
	// future referential action tried to reintroduce it.
	if _, err := store.db.ExecContext(ctx,
		`UPDATE api_keys SET organization_id = NULL WHERE id::text = $1`, keyID); err == nil {
		t.Error("un-binding a bound key must be refused")
	}
	// Re-point the subject: refused.
	if _, err := store.db.ExecContext(ctx,
		`UPDATE api_keys SET billing_subject_id = $2 WHERE id::text = $1`, keyID, "org_0000000000000b01"); err == nil {
		t.Error("re-pointing a bound key's billing subject must be refused")
	}
	// Writing the SAME values is a no-op and must be allowed: an idempotent
	// repair or a redelivered activation must not fail.
	if _, err := store.db.ExecContext(ctx,
		`UPDATE api_keys SET organization_id = $2, billing_subject_id = $3 WHERE id::text = $1`,
		keyID, orgA, "org_0000000000000a01"); err != nil {
		t.Errorf("re-writing the same binding must be permitted: %v", err)
	}
	// Unrelated columns still update — the trigger's WHEN clause must not make
	// the whole row read-only. disable/enable and last_used_at run through here
	// on the hot path.
	if _, ok, err := store.SetAPIKeyDisabled(ctx, keyID, true); err != nil || !ok {
		t.Errorf("disabling a bound key must still work: (ok=%v, err=%v)", ok, err)
	}

	// An UNBOUND key may acquire a binding exactly once (NULL -> value), which
	// is what keeps the migration window and the provisioning activation legal.
	unboundID := seedBoundKey(t, store, uid, 0, "", "sk_test_unbound_bind")
	bound, ok, err := store.BindAPIKey(ctx, unboundID, orgB, "org_0000000000000b01")
	if err != nil || !ok {
		t.Fatalf("BindAPIKey on an unbound key = (%v, %v)", ok, err)
	}
	if bound.OrganizationID != orgB || bound.BillingSubjectID != "org_0000000000000b01" {
		t.Fatalf("bound key = org %d subject %q", bound.OrganizationID, bound.BillingSubjectID)
	}
	// A second bind finds no unbound row — the conditional UPDATE is what makes
	// two racing binds resolve to one winner rather than last-write-wins.
	if _, ok, err := store.BindAPIKey(ctx, unboundID, orgA, "org_0000000000000a01"); ok || err != nil {
		t.Fatalf("second BindAPIKey = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
}

// TestUnboundKeyCannotBeCreated is PB-4 at the database layer, and it is the
// assertion that makes PB-1a's "closed set" true rather than aspirational.
//
// Before the guard, runtime classification never consulted the cutover
// watermark, so ANY insert with no subject and no intent produced a key that
// read as grandfathered — a permanent free-tier credential. The concrete path
// was a rolling deploy, where an old auth pod keeps running its old INSERT
// after the new columns exist. Metrics could observe that; only a constraint
// can prevent it.
func TestUnboundKeyCannotBeCreated(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-pb4-1", "pb4@example.com")

	_, err := store.db.ExecContext(ctx, `
INSERT INTO api_keys (user_id, name, prefix, suffix, hash, source, expires_at)
VALUES ($1, 'unbound', 'sk_test', 'tail', $2, 'manual', now() + interval '1 hour')`,
		uid, hashAPIKey("sk_test_pb4_unbound"))
	if err == nil {
		t.Fatal("inserting a key with neither a billing subject nor a provisioning intent must be refused (PB-4)")
	}

	// A key with an intent is fine (pending_org), and so is one with a
	// subject (bound). The guard closes the unbound case only.
	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO api_keys (user_id, name, prefix, suffix, hash, source, expires_at, provisioning_intent_id)
VALUES ($1, 'pending', 'sk_test', 'tail', $2, 'manual', now() + interval '1 hour', $3::uuid)`,
		uid, hashAPIKey("sk_test_pb4_pending"), intent.ID); err != nil {
		t.Errorf("a key with a provisioning intent must be permitted: %v", err)
	}
}

// activateIntent walks an intent all the way to ACTIVE, seeding the owner view
// PP-3 requires. Returns the activated intent.
func activateIntent(t *testing.T, store *Store, intent orgprovisioning.Intent, orgID int64, subject string) orgprovisioning.Intent {
	t.Helper()
	ctx := context.Background()
	seedOwnerView(t, store, orgID, intent.OwnerUserID)
	current := intent
	for _, step := range []orgprovisioning.Transition{
		{State: billingcontract.ProvisioningCore, BillingSubjectID: subject},
		{State: billingcontract.ProvisioningBoth, OrganizationID: orgID},
		{State: billingcontract.ProvisioningActive},
	} {
		step.ExpectedVersion = current.StateVersion
		if err := orgprovisioning.Validate(current, step); err != nil {
			t.Fatalf("validate %s: %v", step.State, err)
		}
		next := orgprovisioning.Merge(current, step, time.Now().UTC(), time.Time{})
		updated, ok, err := store.TransitionProvisioningIntent(ctx, current.ID, next, current.StateVersion)
		if err != nil || !ok {
			t.Fatalf("transition to %s = (%v, %v)", step.State, ok, err)
		}
		current = updated
	}
	return current
}

// insertUnboundKeyReferencing attempts the raw INSERT the PB-4 guard governs,
// WITHOUT disabling the guard. Returns the error so callers can assert it.
func insertUnboundKeyReferencing(store *Store, userID int64, intentID, raw string) error {
	_, err := store.db.ExecContext(context.Background(), `
INSERT INTO api_keys (user_id, name, prefix, suffix, hash, source, expires_at, provisioning_intent_id)
VALUES ($1, 'race', 'sk_test', 'tail', $2, 'manual', now() + interval '1 hour', $3::uuid)`,
		userID, hashAPIKey(raw), intentID)
	return err
}

// TestUnboundKeyRequiresItsOwnLiveIntent closes the hole that "some non-null
// intent" left open. Requiring only non-nullness let a key be inserted against
// somebody else's intent, or against an ACTIVE or terminal one, with both
// binding columns null — an unbound key no activation would ever bind, i.e.
// exactly the permanent free-tier credential PB-4 exists to prevent.
func TestUnboundKeyRequiresItsOwnLiveIntent(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	owner := seedUser(t, store, "uuid-ownintent-1", "ownintent@example.com")
	stranger := seedUser(t, store, "uuid-ownintent-2", "ownintent2@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_0000000000003a01", "Own Intent")

	intent, err := store.EnsureLiveProvisioningIntent(ctx, owner, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}

	// A live intent belonging to the key's own owner is the one accepted case.
	if err := insertUnboundKeyReferencing(store, owner, intent.ID, "sk_test_own_live"); err != nil {
		t.Fatalf("own live intent must be accepted: %v", err)
	}

	// Somebody ELSE'S live intent is refused: activation binds the intent's
	// keys, so this would bind a stranger's key to the owner's personal org.
	if err := insertUnboundKeyReferencing(store, stranger, intent.ID, "sk_test_foreign"); err == nil {
		t.Error("an unbound key referencing another user's intent must be refused")
	}

	// A non-existent intent is refused with our message rather than a raw FK
	// violation.
	if err := insertUnboundKeyReferencing(store, owner, "00000000-0000-0000-0000-000000000000", "sk_test_ghost"); err == nil {
		t.Error("an unbound key referencing a non-existent intent must be refused")
	}

	// Once the intent is ACTIVE it is no longer a valid target: activation has
	// already bound the keys it could see, so a later unbound key attached to
	// it is never revisited.
	activated := activateIntent(t, store, intent, orgID, "org_0000000000003a01")
	if activated.State != billingcontract.ProvisioningActive {
		t.Fatalf("intent state = %q, want ACTIVE", activated.State)
	}
	if err := insertUnboundKeyReferencing(store, owner, intent.ID, "sk_test_after_active"); err == nil {
		t.Error("an unbound key referencing an ACTIVE intent must be refused")
	}

	// Terminal states likewise.
	terminalOwner := seedUser(t, store, "uuid-ownintent-3", "ownintent3@example.com")
	terminal, err := store.EnsureLiveProvisioningIntent(ctx, terminalOwner, time.Now().UTC().Add(-time.Minute))
	if err != nil {
		t.Fatalf("ensure terminal intent: %v", err)
	}
	if _, err := store.ExpireProvisioningIntents(ctx, time.Now().UTC(), 0); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if err := insertUnboundKeyReferencing(store, terminalOwner, terminal.ID, "sk_test_after_failed"); err == nil {
		t.Error("an unbound key referencing a FAILED intent must be refused")
	}
}

// insertBoundKeyReferencing attempts the shape that is now forbidden outright:
// a key carrying BOTH a provisioning intent and a binding.
func insertBoundKeyReferencing(store *Store, userID, orgID int64, subject, intentID, raw string) error {
	_, err := store.db.ExecContext(context.Background(), `
INSERT INTO api_keys (user_id, organization_id, billing_subject_id, name, prefix, suffix, hash, source, expires_at, provisioning_intent_id)
VALUES ($1, $2, $3, 'bound-intent', 'sk_test', 'tail', $4, 'manual', now() + interval '1 hour', $5::uuid)`,
		userID, orgID, subject, hashAPIKey(raw), intentID)
	return err
}

// TestBoundKeyWithIntentIsRefused closes the last route past activation's
// post-binding verification.
//
// The guard used to return early on ANY non-null billing_subject_id and never
// look at the intent, so a key carrying an intent PLUS an arbitrary payer could
// be inserted into an intent's key set at any moment — including after
// activation had finished verifying that every key in that set carries the
// activated org and subject. Activation cannot check a row that does not exist
// yet, so the verification was not a closure over the set; it was a snapshot.
//
// The combination has no legitimate producer (resolveBinding yields either a
// subject or an intent, never both; provisioning keys are bound by activation's
// UPDATE), so the shape is rejected rather than validated — there is no
// ordering in which a late insert can smuggle a second payer through.
func TestBoundKeyWithIntentIsRefused(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-boundintent-1", "boundintent@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_0000000000009a01", "Bound Intent")
	other := seedOrgWithPublicID(t, store, "org_0000000000009b01", "Other Payer")

	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}

	// While the intent is LIVE: refused, even though every other constraint
	// would be satisfied.
	if err := insertBoundKeyReferencing(store, uid, other, "org_0000000000009b01", intent.ID, "sk_test_bi_live"); err == nil {
		t.Error("a key carrying both an intent and a binding must be refused while the intent is live")
	}
	// Even with the intent's OWN org/subject — the shape is what is rejected,
	// so there is no read-time agreement check to get wrong.
	if err := insertBoundKeyReferencing(store, uid, orgID, "org_0000000000009a01", intent.ID, "sk_test_bi_same"); err == nil {
		t.Error("a key carrying both an intent and its own org must still be refused")
	}
	// And organization_id alone, with no subject, is refused too (it would
	// otherwise be a half-binding smuggled in beside an intent).
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO api_keys (user_id, organization_id, name, prefix, suffix, hash, source, expires_at, provisioning_intent_id)
VALUES ($1, $2, 'org-only', 'sk_test', 'tail', $3, 'manual', now() + interval '1 hour', $4::uuid)`,
		uid, orgID, hashAPIKey("sk_test_bi_orgonly"), intent.ID); err == nil {
		t.Error("a key carrying an intent plus an organization_id must be refused")
	}

	// AFTER activation, the same insert is still refused — this is the case the
	// post-binding verification could not see.
	activated := activateIntent(t, store, intent, orgID, "org_0000000000009a01")
	if activated.State != billingcontract.ProvisioningActive {
		t.Fatalf("intent state = %q, want ACTIVE", activated.State)
	}
	if err := insertBoundKeyReferencing(store, uid, other, "org_0000000000009b01", intent.ID, "sk_test_bi_post"); err == nil {
		t.Fatal("a wrong-payer key carrying the activated intent must be refused after activation")
	}
	// The intent's key set is unchanged: nothing with a foreign payer got in.
	var wrong int
	if err := store.db.QueryRowContext(ctx, `
SELECT count(*) FROM api_keys
WHERE provisioning_intent_id = $1::uuid AND billing_subject_id IS DISTINCT FROM $2`,
		intent.ID, "org_0000000000009a01").Scan(&wrong); err != nil {
		t.Fatalf("count wrong-payer keys: %v", err)
	}
	if wrong != 0 {
		t.Errorf("%d key(s) of the activated intent carry a foreign payer", wrong)
	}
}

// TestBoundKeyWithIntentRefusedDuringActivation forces the interleaving the
// snapshot problem depended on: the insert is attempted WHILE activation holds
// the intent locked, i.e. after activation has verified its key set.
//
// The shape rejection fires before the intent is ever consulted, so this insert
// does not even block — which is the strongest possible outcome, and worth
// asserting explicitly rather than leaving as an inference.
func TestBoundKeyWithIntentRefusedDuringActivation(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-bi-race-1", "birace@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_000000000000aa01", "BI Race")
	other := seedOrgWithPublicID(t, store, "org_000000000000ab01", "BI Other")
	seedOwnerView(t, store, orgID, uid)

	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}

	// Hold the intent locked as an activation mid-verification would.
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin activation tx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE org_provisioning_intents
SET state = 'ACTIVE', organization_id = $2, billing_subject_id = $3,
    activated_at = now(), state_version = state_version + 1, updated_at = now()
WHERE id = $1::uuid`, intent.ID, orgID, "org_000000000000aa01"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("hold activation: %v", err)
	}

	insertErr := make(chan error, 1)
	go func() {
		insertErr <- insertBoundKeyReferencing(store, uid, other, "org_000000000000ab01", intent.ID, "sk_test_bi_concurrent")
	}()

	select {
	case err := <-insertErr:
		if err == nil {
			_ = tx.Rollback()
			t.Fatal("a bound+intent key must be refused even while activation is in flight")
		}
		// Refused without waiting on the lock: the shape is rejected before
		// the intent is read at all.
	case <-time.After(2 * time.Second):
		_ = tx.Rollback()
		t.Fatal("the insert blocked; the forbidden shape should be rejected before the intent lock is taken")
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit activation: %v", err)
	}
}

// TestCreateActivateRaceIsSerialized is the race the FOR SHARE lock exists for,
// and it is the reason the ownership/state check alone was not enough.
//
// The sequence with no misuse at all: key creation resolves a LIVE intent,
// activation commits in between, and the insert then lands referencing a
// now-ACTIVE intent. The FK, the pair CHECK and a lock-free state check all
// pass, and activation has already bound the keys it could see — so the key is
// unbound forever.
//
// The test pins the interleaving deterministically: activation is held open in
// one transaction (holding the intent's row lock), the insert is attempted from
// another connection and must BLOCK, then activation commits and the insert must
// wake and be REFUSED.
func TestCreateActivateRaceIsSerialized(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-race-1", "race@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_0000000000004a01", "Race Co")
	seedOwnerView(t, store, orgID, uid)

	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}

	// Hold the intent row locked as an in-flight activation would.
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin activation tx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE org_provisioning_intents
SET state = 'ACTIVE', organization_id = $2, billing_subject_id = $3,
    activated_at = now(), state_version = state_version + 1, updated_at = now()
WHERE id = $1::uuid`, intent.ID, orgID, "org_0000000000004a01"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("hold activation: %v", err)
	}

	insertErr := make(chan error, 1)
	go func() {
		insertErr <- insertUnboundKeyReferencing(store, uid, intent.ID, "sk_test_race_insert")
	}()

	// The insert must be BLOCKED on the intent's row lock, not racing past it.
	select {
	case err := <-insertErr:
		_ = tx.Rollback()
		t.Fatalf("insert completed while activation held the intent lock (err=%v); it must block", err)
	case <-time.After(300 * time.Millisecond):
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("commit activation: %v", err)
	}

	select {
	case err := <-insertErr:
		if err == nil {
			t.Fatal("after activation committed, the unbound insert must be refused — otherwise the key is never bound")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("insert did not complete after the activation lock was released")
	}
}

// TestNullToNonNullIntentAttachIsRefused: the intent link is insert-only in
// BOTH directions. Permitting NULL -> non-NULL contradicted the claim and was
// exploitable — a key already bound to org A could be attached to another
// user's intent for org B, unseen by the insert guard (this is an UPDATE) and
// skipped by activation (its binding columns are not null).
func TestNullToNonNullIntentAttachIsRefused(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-attach-1", "attach@example.com")
	orgA := seedOrgWithPublicID(t, store, "org_0000000000005a01", "Attach A")
	keyID := seedBoundKey(t, store, uid, orgA, "org_0000000000005a01", "sk_test_attach_bound")

	victim := seedUser(t, store, "uuid-attach-2", "attach2@example.com")
	intent, err := store.EnsureLiveProvisioningIntent(ctx, victim, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}

	if _, err := store.db.ExecContext(ctx,
		`UPDATE api_keys SET provisioning_intent_id = $2::uuid WHERE id = $1::uuid`,
		keyID, intent.ID); err == nil {
		t.Error("attaching an already-bound key to an intent must be refused (the link is insert-only)")
	}

	// And a legacy unbound key cannot be attached either.
	legacyID := seedBoundKey(t, store, uid, 0, "", "sk_test_attach_legacy")
	if _, err := store.db.ExecContext(ctx,
		`UPDATE api_keys SET provisioning_intent_id = $2::uuid WHERE id = $1::uuid`,
		legacyID, intent.ID); err == nil {
		t.Error("attaching a legacy unbound key to an intent must be refused")
	}
}

// TestActivationCatchesWrongPayerKey covers the post-binding invariant in its
// strong form. Counting "rows still lacking a subject" passed a key already
// bound to a DIFFERENT payer; asserting that every live key carries EXACTLY the
// activated org and subject catches it, whatever route it took.
func TestActivationCatchesWrongPayerKey(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-wrongpayer-1", "wrongpayer@example.com")
	target := seedOrgWithPublicID(t, store, "org_0000000000006a01", "Target")
	other := seedOrgWithPublicID(t, store, "org_0000000000006b01", "Other")
	seedOwnerView(t, store, target, uid)

	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}
	// One correctly-pending key...
	if _, err := store.CreateAPIKey(ctx, apikey.Key{
		UserID: uid, Name: "pending", Prefix: "sk_test", Suffix: "tail",
		Hash: apikey.Hash("sk_test_wrongpayer_pending"), Source: "manual",
		ExpiresAt:            time.Now().UTC().Add(time.Hour),
		ProvisioningIntentID: intent.ID,
	}); err != nil {
		t.Fatalf("create pending key: %v", err)
	}
	// ...and one that is in the intent's key set carrying the WRONG payer.
	//
	// This shape is now rejected at insert (intent + binding together), the
	// intent link is insert-only, and the binding is immutable — so it is
	// unreachable through every supported path AND through the raw INSERT.
	// It is fabricated with the guard suspended precisely because the point of
	// the post-binding check is that activation does not have to TRUST those
	// other guards: it asserts its own end state.
	insertBypassingBindingGuard(t, store, func() error {
		_, err := store.db.ExecContext(ctx, `
INSERT INTO api_keys (user_id, organization_id, billing_subject_id, name, prefix, suffix, hash, source, expires_at, provisioning_intent_id)
VALUES ($1, $2, $3, 'wrong', 'sk_test', 'tail', $4, 'manual', now() + interval '1 hour', $5::uuid)`,
			uid, other, "org_0000000000006b01", hashAPIKey("sk_test_wrongpayer_bad"), intent.ID)
		return err
	})

	current := intent
	for _, step := range []orgprovisioning.Transition{
		{State: billingcontract.ProvisioningCore, BillingSubjectID: "org_0000000000006a01"},
		{State: billingcontract.ProvisioningBoth, OrganizationID: target},
	} {
		step.ExpectedVersion = current.StateVersion
		next := orgprovisioning.Merge(current, step, time.Now().UTC(), time.Time{})
		updated, ok, err := store.TransitionProvisioningIntent(ctx, current.ID, next, current.StateVersion)
		if err != nil || !ok {
			t.Fatalf("transition to %s = (%v, %v)", step.State, ok, err)
		}
		current = updated
	}

	step := orgprovisioning.Transition{ExpectedVersion: current.StateVersion, State: billingcontract.ProvisioningActive}
	next := orgprovisioning.Merge(current, step, time.Now().UTC(), time.Time{})
	_, _, err = store.TransitionProvisioningIntent(ctx, current.ID, next, current.StateVersion)
	if !errors.Is(err, orgprovisioning.ErrKeyBindingInconsistent) {
		t.Fatalf("activation with a wrong-payer key: err = %v, want ErrKeyBindingInconsistent", err)
	}
	// The whole activation must have rolled back.
	reread, _, rerr := store.FindProvisioningIntent(ctx, current.ID)
	if rerr != nil {
		t.Fatalf("re-read intent: %v", rerr)
	}
	if reread.State != billingcontract.ProvisioningBoth {
		t.Errorf("intent state = %q, want PROVISIONED_BOTH (the aborted activation must roll back)", reread.State)
	}
}

// TestRevivalRacesConcurrentProgression: two callers reviving the same
// org-bearing intent must converge, and the loser must NOT clobber the winner's
// state.
//
// The bug this pins: the non-live predicate used to sit in an uncorrelated
// scalar subquery, already evaluated by the time the waiter acquired the lock.
// The outer UPDATE then re-checked only the id, so the loser dragged a
// freshly-REQUESTED intent back to REQUESTED and reset its deadline — or worse,
// pulled back one a concurrent driver had already advanced.
func TestRevivalRacesConcurrentProgression(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-revrace-1", "revrace@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_0000000000007a01", "Revive Race")

	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}
	// Give it an org, then fail it retryably, so it is a revival candidate.
	current := intent
	for _, step := range []orgprovisioning.Transition{
		{State: billingcontract.ProvisioningCore, BillingSubjectID: "org_0000000000007a01", OrganizationID: orgID},
		{State: billingcontract.ProvisioningFailed, Reason: billingcontract.ReasonCoreInsert},
	} {
		step.ExpectedVersion = current.StateVersion
		next := orgprovisioning.Merge(current, step, time.Now().UTC(), time.Time{})
		updated, ok, err := store.TransitionProvisioningIntent(ctx, current.ID, next, current.StateVersion)
		if err != nil || !ok {
			t.Fatalf("transition to %s = (%v, %v)", step.State, ok, err)
		}
		current = updated
	}

	// The interleaving is FORCED rather than hoped for. Two bare goroutines
	// almost always serialize so that the second one's findLive() succeeds and
	// never reaches the revive UPDATE at all — the test then passes with or
	// without the CAS and proves nothing. (Verified: it passed 5/5 runs against
	// the broken query.)
	//
	// So: hold the intent row locked, advance it to ACTIVE inside that
	// transaction, let the revival block on the lock, then commit. The revival
	// wakes to find a state it must not touch.
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin progression tx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE org_provisioning_intents
SET state = 'ACTIVE', failure_reason = NULL, activated_at = now(),
    state_version = state_version + 1, updated_at = now()
WHERE id = $1::uuid`, intent.ID); err != nil {
		_ = tx.Rollback()
		t.Fatalf("hold progression: %v", err)
	}

	type result struct {
		intent orgprovisioning.Intent
		err    error
	}
	revived := make(chan result, 1)
	go func() {
		got, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
		revived <- result{got, err}
	}()

	// It must be BLOCKED on the row lock, not racing past it.
	select {
	case r := <-revived:
		_ = tx.Rollback()
		t.Fatalf("revival completed while the intent was locked (intent=%q err=%v); it must block", r.intent.ID, r.err)
	case <-time.After(300 * time.Millisecond):
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("commit progression: %v", err)
	}

	var r result
	select {
	case r = <-revived:
	case <-time.After(10 * time.Second):
		t.Fatal("revival did not complete after the lock was released")
	}
	if r.err != nil {
		t.Fatalf("revival after progression: %v", r.err)
	}

	// THE ASSERTION. The concurrently-progressed intent must be untouched: the
	// loser re-checked the state after acquiring the lock and matched no row.
	// Without the outer predicate it would have dragged this ACTIVE intent back
	// to REQUESTED and reset its deadline.
	final, _, err := store.FindProvisioningIntent(ctx, intent.ID)
	if err != nil {
		t.Fatalf("re-read intent: %v", err)
	}
	if final.State != billingcontract.ProvisioningActive {
		t.Fatalf("the progressed intent was clobbered: state = %q, want ACTIVE", final.State)
	}
	if final.OrganizationID != orgID {
		t.Errorf("progressed intent lost its org: %d, want %d", final.OrganizationID, orgID)
	}

	// NO RIVAL INTENT. After the CAS miss the caller re-reads instead of
	// inserting, so the user still has exactly ONE intent and it is the
	// org-bearing one. Previously the miss fell straight through to the INSERT:
	// the rival could never acquire an org (the durable anchor forbids it), but
	// a PENDING KEY was minted against it, and that key waits on an intent
	// nobody will ever drive — 503 until the reaper revokes it, for a user
	// whose personal org already exists.
	if r.intent.ID != intent.ID {
		t.Errorf("a rival intent %q was created; want the existing org-bearing intent %q", r.intent.ID, intent.ID)
	}
	var intents int
	if err := store.db.QueryRowContext(ctx,
		`SELECT count(*) FROM org_provisioning_intents WHERE owner_user_id = $1`, uid).Scan(&intents); err != nil {
		t.Fatalf("count intents: %v", err)
	}
	if intents != 1 {
		t.Errorf("user has %d intents, want exactly 1", intents)
	}
	// The ACTIVE intent is returned so the caller BINDS to its org rather than
	// parking a key: it carries the resolved org and subject.
	if r.intent.OrganizationID != orgID || r.intent.BillingSubjectID != "org_0000000000007a01" {
		t.Errorf("returned intent = org %d subject %q, want the activated org/subject",
			r.intent.OrganizationID, r.intent.BillingSubjectID)
	}
}

// TestConcurrentRevivalsBumpStateVersionOnce is the IDEMPOTENCY oracle for the
// revival CAS: when two revivals race for the SAME org-bearing intent, exactly
// ONE revival write may be durably applied, and the losing caller must converge
// on it rather than re-applying it.
//
// It is deliberately a different race from TestRevivalRacesConcurrentProgression
// above, and the difference is what the winner does. There the winner advances
// the intent to ACTIVE — a state whose loss is visible in `state` alone. Here
// the winner performs the REVIVAL ITSELF, so the loser wakes to find a row
// already in exactly the state it was going to write. That is the interleaving
// an uncorrelated subquery cannot see: the outer `WHERE id = <constant>` still
// matches a row that is already REQUESTED, so the loser re-applies the same
// write — bumping state_version a SECOND time and overwriting the winner's
// deadline_at with its own (last-writer-wins). Nothing about `state` looks wrong
// afterwards, which is why the oracle here has to be the version counter and the
// deadline rather than the state.
//
// state_version is not cosmetic: it is the CAS token every
// TransitionProvisioningIntent carries (ExpectedVersion), so a spurious bump
// invalidates the version a concurrent driver is holding and turns its next
// legal transition into a version conflict.
//
// SCOPE, stated precisely so the test is not read as more than it is. The winner
// is a held transaction executing the revival's effect by hand, not a second
// call through EnsureLiveProvisioningIntent. That is sufficient for what is
// under test — once the loser reaches its revive statement the database sees
// exactly the two-reviver conditions (the old committed terminal version visible
// to the loser's snapshot; the new REQUESTED version and its row lock
// uncommitted) — but it exercises only the LOSING call's SQL path.
func TestConcurrentRevivalsBumpStateVersionOnce(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-revonce-1", "revonce@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_0000000000007b01", "Revive Once")

	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}
	// Give it an org, then fail it retryably: an org-bearing terminal intent is
	// precisely the revival candidate PP-6's operator retry lands on.
	current := intent
	for _, step := range []orgprovisioning.Transition{
		{State: billingcontract.ProvisioningCore, BillingSubjectID: "org_0000000000007b01", OrganizationID: orgID},
		{State: billingcontract.ProvisioningFailed, Reason: billingcontract.ReasonCoreInsert},
	} {
		step.ExpectedVersion = current.StateVersion
		next := orgprovisioning.Merge(current, step, time.Now().UTC(), time.Time{})
		updated, ok, err := store.TransitionProvisioningIntent(ctx, current.ID, next, current.StateVersion)
		if err != nil || !ok {
			t.Fatalf("transition to %s = (%v, %v)", step.State, ok, err)
		}
		current = updated
	}
	baseline := current.StateVersion

	// The two deadlines are hours apart so a last-writer-wins overwrite cannot
	// be mistaken for clock skew. Truncated to microseconds because that is
	// timestamptz's resolution — an untruncated nanosecond value would not
	// round-trip and the comparison would fail for the wrong reason.
	winnerDeadline := time.Now().UTC().Add(3 * time.Hour).Truncate(time.Microsecond)
	loserDeadline := time.Now().UTC().Add(9 * time.Hour).Truncate(time.Microsecond)

	// The interleaving is FORCED, for the reason spelled out in the test above:
	// two bare goroutines serialize so that the second one's findLive() succeeds
	// and it never reaches the revive UPDATE at all. So the WINNER is a held
	// transaction performing the revival's exact effect, and the loser is the
	// real code path racing into it.
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin winning revival tx: %v", err)
	}
	// Unconditional, because several assertions below can t.Fatal while this
	// transaction still holds the intent's row lock — including inside
	// waitUntilBlockedBy. Rollback after a successful Commit returns
	// sql.ErrTxDone and is a no-op, so this is safe on the happy path too.
	defer func() { _ = tx.Rollback() }()
	var winnerPID int
	if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&winnerPID); err != nil {
		_ = tx.Rollback()
		t.Fatalf("read winner backend pid: %v", err)
	}
	res, err := tx.ExecContext(ctx, `
UPDATE org_provisioning_intents
SET state = 'REQUESTED',
    failure_reason = NULL,
    deadline_at = $2,
    state_version = state_version + 1,
    updated_at = now()
WHERE id = $1::uuid`, intent.ID, winnerDeadline)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("hold winning revival: %v", err)
	}
	if affected, err := res.RowsAffected(); err != nil || affected != 1 {
		_ = tx.Rollback()
		t.Fatalf("winning revival affected (%d, %v) rows, want exactly 1 — the setup did not lock the intended row", affected, err)
	}

	// The loser's context is cancellable so a timed-out assertion below cannot
	// leave a query running against the shared schema after the test returns.
	loserCtx, cancelLoser := context.WithCancel(ctx)
	defer cancelLoser()

	type result struct {
		intent orgprovisioning.Intent
		err    error
	}
	loser := make(chan result, 1)
	go func() {
		got, err := store.EnsureLiveProvisioningIntent(loserCtx, uid, loserDeadline)
		loser <- result{got, err}
	}()

	// POSITIVE SYNCHRONIZATION, not a sleep. "It did not finish in 300ms" would
	// also be true of a goroutine that has not been scheduled yet, or one still
	// waiting on a pool connection — and such a caller, resumed AFTER the commit,
	// finds the row already live in findLiveProvisioningIntent and returns
	// without ever reaching the revive statement. Every assertion below would
	// then pass against the broken query too: a false green.
	//
	// So the test waits until Postgres itself reports a backend BLOCKED BY THIS
	// TRANSACTION's backend, which can only be the loser waiting on the intent's
	// row lock inside the revive statement. Reaching that state is the
	// precondition the rest of the test asserts on, so failing to reach it is a
	// test failure, not a pass.
	waitUntilBlockedBy(t, store, winnerPID)

	select {
	case r := <-loser:
		_ = tx.Rollback()
		t.Fatalf("the second reviver completed while the row was locked (intent=%q err=%v); it must block", r.intent.ID, r.err)
	default:
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("commit winning revival: %v", err)
	}

	var r result
	select {
	case r = <-loser:
	case <-time.After(10 * time.Second):
		t.Fatal("the second reviver did not complete after the lock was released")
	}
	if r.err != nil {
		t.Fatalf("second reviver: %v", r.err)
	}

	final, found, err := store.FindProvisioningIntent(ctx, intent.ID)
	if err != nil || !found {
		t.Fatalf("re-read intent = (%v, %v)", found, err)
	}

	// THE ORACLE. Exactly one transition happened.
	if final.StateVersion != baseline+1 {
		t.Errorf("state_version = %d, want %d (exactly ONE of the two revivals may bump it; %d means the loser re-applied the write)",
			final.StateVersion, baseline+1, baseline+2)
	}
	// ...and it was the WINNER's, not the loser's. This is the half that a
	// state-only assertion cannot see, since both writers write REQUESTED.
	if skew := absDuration(final.DeadlineAt.UTC().Sub(winnerDeadline)); skew > time.Millisecond {
		t.Errorf("deadline_at = %s, want the winner's %s (the loser's was %s; last-writer-wins means the CAS did not hold)",
			final.DeadlineAt.UTC(), winnerDeadline, loserDeadline)
	}
	if final.State != billingcontract.ProvisioningRequested {
		t.Errorf("state = %q, want REQUESTED", final.State)
	}
	if final.OrganizationID != orgID {
		t.Errorf("intent lost its org: %d, want %d", final.OrganizationID, orgID)
	}

	// The loser CONVERGES on the winner's row rather than creating a rival, and
	// reports what the winner actually left behind — a caller acting on a stale
	// view here would fail its own next transition (or bind against the wrong
	// deadline).
	if r.intent.ID != intent.ID {
		t.Errorf("the loser returned intent %q, want the existing org-bearing intent %q", r.intent.ID, intent.ID)
	}
	if r.intent.StateVersion != final.StateVersion {
		t.Errorf("the loser observed state_version %d, want the durable %d", r.intent.StateVersion, final.StateVersion)
	}
	if r.intent.State != final.State {
		t.Errorf("the loser observed state %q, want the durable %q", r.intent.State, final.State)
	}
	if r.intent.OrganizationID != final.OrganizationID {
		t.Errorf("the loser observed org %d, want the durable %d", r.intent.OrganizationID, final.OrganizationID)
	}
	if skew := absDuration(r.intent.DeadlineAt.UTC().Sub(final.DeadlineAt.UTC())); skew > time.Millisecond {
		t.Errorf("the loser observed deadline_at %s, want the durable %s", r.intent.DeadlineAt.UTC(), final.DeadlineAt.UTC())
	}
	var intents int
	if err := store.db.QueryRowContext(ctx,
		`SELECT count(*) FROM org_provisioning_intents WHERE owner_user_id = $1`, uid).Scan(&intents); err != nil {
		t.Fatalf("count intents: %v", err)
	}
	if intents != 1 {
		t.Errorf("user has %d intents, want exactly 1", intents)
	}
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// waitUntilBlockedBy blocks until Postgres reports at least one backend waiting
// on a lock held by blockerPID, and FAILS the test if that never happens.
//
// This is the difference between a concurrency test and a concurrency-shaped
// sleep. `pg_blocking_pids` is the server's own answer to "who is stuck behind
// whom", so a green here means the racing statement really did reach the row
// lock — not that a goroutine merely had not been scheduled yet. A caller that
// never blocks would sail past the lock, find the row already live after the
// commit, and satisfy every downstream assertion without ever executing the
// statement under test.
func waitUntilBlockedBy(t *testing.T, store *Store, blockerPID int) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var blocked int
		if err := store.db.QueryRowContext(ctx, `
SELECT count(*)
FROM pg_stat_activity
WHERE pid <> pg_backend_pid()
  AND $1 = ANY(pg_blocking_pids(pid))`, blockerPID).Scan(&blocked); err != nil {
			t.Fatalf("probe pg_blocking_pids: %v", err)
		}
		if blocked > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no backend ever blocked on the held row lock; the racing statement was never reached, so this test would prove nothing")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestActiveIntentBindsInsteadOfParkingAKey is change 2 seen from the service
// layer: when the user's personal org is already provisioned, a mint must bind
// to it rather than create a rival intent and park a doomed key on it.
//
// This is reachable whenever the membership is briefly invisible to
// resolveBinding — outbox lag on the membership row, or a stale active-org
// fall-through — which is precisely when the old code minted a key that could
// only ever 503.
func TestActiveIntentBindsInsteadOfParkingAKey(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-activebind-1", "activebind@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_000000000000ba01", "Active Bind")

	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}
	activated := activateIntent(t, store, intent, orgID, "org_000000000000ba01")

	// Asking again must return the SAME, already-ACTIVE intent — not a rival.
	again, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure after activation: %v", err)
	}
	if again.ID != activated.ID {
		t.Fatalf("returned intent %q, want the activated intent %q (no rival)", again.ID, activated.ID)
	}
	if again.State != billingcontract.ProvisioningActive {
		t.Errorf("returned state = %q, want ACTIVE (the caller binds to its org)", again.State)
	}
	if again.OrganizationID != orgID || again.BillingSubjectID != "org_000000000000ba01" {
		t.Errorf("returned intent = org %d subject %q, want the activated pair",
			again.OrganizationID, again.BillingSubjectID)
	}
	var intents int
	if err := store.db.QueryRowContext(ctx,
		`SELECT count(*) FROM org_provisioning_intents WHERE owner_user_id = $1`, uid).Scan(&intents); err != nil {
		t.Fatalf("count intents: %v", err)
	}
	if intents != 1 {
		t.Errorf("user has %d intents, want exactly 1", intents)
	}
}

// TestActivationRequiresOwnerMembershipAndGrant is the other half of PP-3's
// read-back. A mirror row alone does not mean "the auth view is complete": the
// membership and the org/owner RBAC grant are separate rows written by the same
// outbox event, and activating without them hands the user a usable key for an
// org they cannot act in.
func TestActivationRequiresOwnerMembershipAndGrant(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	toBoth := func(t *testing.T, uid, orgID int64, subject string) orgprovisioning.Intent {
		t.Helper()
		intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
		if err != nil {
			t.Fatalf("ensure intent: %v", err)
		}
		current := intent
		for _, step := range []orgprovisioning.Transition{
			{State: billingcontract.ProvisioningCore, BillingSubjectID: subject},
			{State: billingcontract.ProvisioningBoth, OrganizationID: orgID},
		} {
			step.ExpectedVersion = current.StateVersion
			next := orgprovisioning.Merge(current, step, time.Now().UTC(), time.Time{})
			updated, ok, err := store.TransitionProvisioningIntent(ctx, current.ID, next, current.StateVersion)
			if err != nil || !ok {
				t.Fatalf("transition to %s = (%v, %v)", step.State, ok, err)
			}
			current = updated
		}
		return current
	}
	activate := func(intent orgprovisioning.Intent) error {
		step := orgprovisioning.Transition{ExpectedVersion: intent.StateVersion, State: billingcontract.ProvisioningActive}
		next := orgprovisioning.Merge(intent, step, time.Now().UTC(), time.Time{})
		_, _, err := store.TransitionProvisioningIntent(ctx, intent.ID, next, intent.StateVersion)
		return err
	}

	t.Run("no membership and no grant", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-readback-1", "readback1@example.com")
		orgID := seedOrgWithPublicID(t, store, "org_0000000000008a01", "No View")
		if err := activate(toBoth(t, uid, orgID, "org_0000000000008a01")); !errors.Is(err, orgprovisioning.ErrReadBackIncomplete) {
			t.Fatalf("err = %v, want ErrReadBackIncomplete", err)
		}
	})

	t.Run("membership without the owner grant", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-readback-2", "readback2@example.com")
		orgID := seedOrgWithPublicID(t, store, "org_0000000000008b01", "Membership Only")
		if _, err := store.db.ExecContext(ctx, `
INSERT INTO memberships (organization_id, user_id, role_name, status, created_at, updated_at)
VALUES ($1, $2, 'owner', 'active', now(), now())`, orgID, uid); err != nil {
			t.Fatalf("seed membership: %v", err)
		}
		if err := activate(toBoth(t, uid, orgID, "org_0000000000008b01")); !errors.Is(err, orgprovisioning.ErrReadBackIncomplete) {
			t.Fatalf("err = %v, want ErrReadBackIncomplete", err)
		}
	})

	t.Run("archived org", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-readback-3", "readback3@example.com")
		orgID := seedOrgWithPublicID(t, store, "org_0000000000008c01", "Archived")
		seedOwnerView(t, store, orgID, uid)
		intent := toBoth(t, uid, orgID, "org_0000000000008c01")
		if _, err := store.db.ExecContext(ctx,
			`UPDATE organizations SET archived_at = now() WHERE id = $1`, orgID); err != nil {
			t.Fatalf("archive org: %v", err)
		}
		if err := activate(intent); !errors.Is(err, orgprovisioning.ErrReadBackIncomplete) {
			t.Fatalf("err = %v, want ErrReadBackIncomplete", err)
		}
	})

	t.Run("complete view activates", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-readback-4", "readback4@example.com")
		orgID := seedOrgWithPublicID(t, store, "org_0000000000008d01", "Complete")
		seedOwnerView(t, store, orgID, uid)
		if err := activate(toBoth(t, uid, orgID, "org_0000000000008d01")); err != nil {
			t.Fatalf("a complete auth view must activate: %v", err)
		}
	})
}

// boundMintKey is the row the ACTIVE-intent shortcut asks the store to insert:
// bound at insert and carrying NO intent link, since a key holding both is a
// shape the schema refuses outright.
func boundMintKey(userID, orgID int64, subject, raw string) apikey.Key {
	return apikey.Key{
		UserID: userID, OrganizationID: orgID, Name: "bound-mint",
		Prefix: "sk_test", Suffix: "tail", Hash: apikey.Hash(raw), Source: "manual",
		ExpiresAt:        time.Now().UTC().Add(time.Hour),
		BillingSubjectID: subject,
	}
}

func countUserAPIKeys(t *testing.T, store *Store, userID int64) int {
	t.Helper()
	var keys int
	if err := store.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM api_keys WHERE user_id = $1`, userID).Scan(&keys); err != nil {
		t.Fatalf("count api keys: %v", err)
	}
	return keys
}

// TestBoundMintVerifiesOwnerViewInItsInsertTransaction is change 1: the
// bind-instead-of-park shortcut re-proves PP-3's four facts and writes the key in
// ONE transaction, because activation proved them ONCE and "once" is not
// "still".
//
// Between activation and a later mint the org can be archived, the owner's
// membership removed, or their owner grant revoked. The binding written by that
// mint is IMMUTABLE (PB-2), so a key created against a stale fact can never be
// repaired — the user ends up owning a permanently unusable credential bound to
// an org they no longer belong to.
//
// Each refusal therefore asserts TWO things: the error, and that NO key row
// survives it. A refusal that still left a row would be the same defect wearing
// a 503.
func TestBoundMintVerifiesOwnerViewInItsInsertTransaction(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	newActivated := func(t *testing.T, tag, subject string) (int64, int64) {
		t.Helper()
		uid := seedUser(t, store, "uuid-ownerview-"+tag, "ownerview"+tag+"@example.com")
		orgID := seedOrgWithPublicID(t, store, subject, "Owner View "+tag)
		intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
		if err != nil {
			t.Fatalf("ensure intent: %v", err)
		}
		activateIntent(t, store, intent, orgID, subject)
		return uid, orgID
	}
	// The activation above binds the intent's own keys, so every count below is
	// of keys minted by THIS path only.
	refused := func(t *testing.T, uid, orgID int64, subject, raw string, want error) {
		t.Helper()
		before := countUserAPIKeys(t, store, uid)
		_, err := store.CreateAPIKeyVerifyingOwnerView(ctx, boundMintKey(uid, orgID, subject, raw))
		if !errors.Is(err, want) {
			t.Fatalf("err = %v, want %v", err, want)
		}
		if after := countUserAPIKeys(t, store, uid); after != before {
			t.Errorf("a refused mint wrote %d key row(s)", after-before)
		}
	}

	t.Run("complete view mints a bound key", func(t *testing.T) {
		uid, orgID := newActivated(t, "ok", "org_000000000000ca01")
		created, err := store.CreateAPIKeyVerifyingOwnerView(ctx,
			boundMintKey(uid, orgID, "org_000000000000ca01", "sk_test_ownerview_ok"))
		if err != nil {
			t.Fatalf("a complete owner view must mint: %v", err)
		}
		if created.OrganizationID != orgID || created.BillingSubjectID != "org_000000000000ca01" {
			t.Errorf("minted key = org %d subject %q, want the activated pair",
				created.OrganizationID, created.BillingSubjectID)
		}
		if created.ProvisioningIntentID != "" {
			t.Errorf("bound key carries intent %q; the shape is forbidden", created.ProvisioningIntentID)
		}
	})

	t.Run("removed membership", func(t *testing.T) {
		uid, orgID := newActivated(t, "nomember", "org_000000000000cb01")
		if _, err := store.db.ExecContext(ctx,
			`UPDATE memberships SET deleted_at = now() WHERE organization_id = $1 AND user_id = $2`,
			orgID, uid); err != nil {
			t.Fatalf("remove membership: %v", err)
		}
		refused(t, uid, orgID, "org_000000000000cb01", "sk_test_ownerview_nomember",
			orgprovisioning.ErrReadBackIncomplete)
	})

	t.Run("downgraded membership", func(t *testing.T) {
		// Still a member, no longer the OWNER. The personal org's payer
		// relationship is an ownership one, so this must fail too.
		uid, orgID := newActivated(t, "downgrade", "org_000000000000cc01")
		if _, err := store.db.ExecContext(ctx,
			`UPDATE memberships SET role_name = 'member' WHERE organization_id = $1 AND user_id = $2`,
			orgID, uid); err != nil {
			t.Fatalf("downgrade membership: %v", err)
		}
		refused(t, uid, orgID, "org_000000000000cc01", "sk_test_ownerview_downgrade",
			orgprovisioning.ErrReadBackIncomplete)
	})

	t.Run("archived org", func(t *testing.T) {
		uid, orgID := newActivated(t, "archived", "org_000000000000cd01")
		if _, err := store.db.ExecContext(ctx,
			`UPDATE organizations SET archived_at = now() WHERE id = $1`, orgID); err != nil {
			t.Fatalf("archive org: %v", err)
		}
		refused(t, uid, orgID, "org_000000000000cd01", "sk_test_ownerview_archived",
			orgprovisioning.ErrReadBackIncomplete)
	})

	t.Run("revoked owner grant", func(t *testing.T) {
		uid, orgID := newActivated(t, "nogrant", "org_000000000000ce01")
		if _, err := store.db.ExecContext(ctx,
			`DELETE FROM rbac_assignments WHERE scope_kind = 'org' AND scope_id = $1 AND principal_id = $2`,
			orgID, strconv.FormatInt(uid, 10)); err != nil {
			t.Fatalf("revoke grant: %v", err)
		}
		refused(t, uid, orgID, "org_000000000000ce01", "sk_test_ownerview_nogrant",
			orgprovisioning.ErrReadBackIncomplete)
	})

	t.Run("diverged public id", func(t *testing.T) {
		// Never retryable: this is the BS-3 corruption, distinct from an
		// incomplete view.
		uid, orgID := newActivated(t, "diverged", "org_000000000000cf01")
		refused(t, uid, orgID, "org_00000000000fffff", "sk_test_ownerview_diverged",
			orgprovisioning.ErrSubjectMismatch)
	})
}

// waitForBlockedAPIKeyInsert blocks until another backend is WAITING for a
// relation lock on api_keys.
//
// That wait is the observable "the mint has finished its owner-view read-back
// and is now inside its INSERT" — it cannot be anywhere else, because the
// read-back touches no api_keys row and nothing else in the test does either.
// Polling pg_locks rather than sleeping is what makes the interleaving below
// FORCED instead of hoped for: without this the invalidating statement could win
// the org row lock first, and the test would then be asserting the opposite
// ordering while still passing.
func waitForBlockedAPIKeyInsert(t *testing.T, store *Store) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := store.db.QueryRowContext(ctx, `
SELECT count(*) FROM pg_locks
WHERE NOT granted AND locktype = 'relation' AND relation = 'api_keys'::regclass`).Scan(&waiting); err != nil {
			t.Fatalf("poll pg_locks: %v", err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the mint never reached its INSERT; it should be blocked on the api_keys table lock")
}

// waitForBlockedStatement blocks until some other backend is WAITING on a lock
// while running a statement containing `fragment`.
//
// This is what turns "it did not finish within 300ms" into an assertion. A
// non-result proves nothing on its own: it is equally consistent with the
// statement being blocked (what the test claims) and with the goroutine not
// having reached that statement yet, or being slow, or the pool handing it a
// fresh connection. Reading the WAITING state out of pg_stat_activity states the
// claim directly.
//
// The fragment must be specific enough to name one statement — the contended one
// — because other backends in the same database are running their own queries.
func waitForBlockedStatement(t *testing.T, store *Store, fragment string) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var blocked int
		if err := store.db.QueryRowContext(ctx, `
SELECT count(*) FROM pg_stat_activity
WHERE datname = current_database()
  AND backend_type = 'client backend'
  AND pid <> pg_backend_pid()
  AND state = 'active'
  AND wait_event_type = 'Lock'
  AND query LIKE '%' || $1 || '%'`, fragment).Scan(&blocked); err != nil {
			t.Fatalf("poll pg_stat_activity: %v", err)
		}
		if blocked > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no backend is blocked on a lock while running a statement containing %q", fragment)
}

// TestOwnerViewCannotBeInvalidatedBetweenReadBackAndInsert forces both orderings.
//
// The defect: the revalidation ran as its own statement and the INSERT followed
// as another. Everything the read-back proved was therefore true at some
// instant BEFORE the row was written, and the interval between them was wide
// enough for the org to be archived, the membership removed or the owner grant
// revoked. The binding the INSERT then wrote is immutable (PB-2), so the key it
// produced is permanently unusable and unrepairable — 503 for as long as its
// owner keeps it.
//
//	ordering 1 (below): the mint verifies FIRST, and the invalidation arrives
//	while its INSERT is in flight. The share locks the read-back holds must make
//	that invalidation WAIT for the commit.
//
//	ordering 2: the invalidation gets there first. The read-back must SEE it and
//	refuse, leaving no row.
//
// Neither is left to chance. Ordering 1 parks the mint inside its INSERT with a
// table lock and waits for pg_locks to confirm it; ordering 2 holds the
// invalidation uncommitted so the mint provably blocks on it.
func TestOwnerViewCannotBeInvalidatedBetweenReadBackAndInsert(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	newActivated := func(t *testing.T, tag, subject string) (int64, int64) {
		t.Helper()
		uid := seedUser(t, store, "uuid-window-"+tag, "window"+tag+"@example.com")
		orgID := seedOrgWithPublicID(t, store, subject, "Window "+tag)
		intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
		if err != nil {
			t.Fatalf("ensure intent: %v", err)
		}
		activateIntent(t, store, intent, orgID, subject)
		return uid, orgID
	}

	// The invalidators used for ordering 1 all touch rows api_keys has no foreign
	// key to, so the only thing that can make them wait is the mint's FOR SHARE.
	// (Archiving the org is the remaining fact and is used for ordering 2, where
	// the mint never reaches its INSERT.)
	//
	// `waitingOn` is the statement fragment the blocked invalidator must be
	// found running: naming it is what makes "it is blocked" an assertion rather
	// than an inference from a timeout.
	invalidators := []struct {
		name       string
		subject    string
		waitingOn  string
		invalidate func(orgID, userID int64) error
		// restore undoes an invalidation that outlives its subtest. Only the
		// role-definition case needs it: that row is the shared catalog row every
		// later subtest's owner view depends on.
		restore func() error
	}{
		{"owner grant revoked", "org_000000000000d101", "DELETE FROM rbac_assignments", func(orgID, userID int64) error {
			_, err := store.db.ExecContext(ctx,
				`DELETE FROM rbac_assignments WHERE scope_kind = 'org' AND scope_id = $1 AND principal_id = $2`,
				orgID, strconv.FormatInt(userID, 10))
			return err
		}, nil},
		{"membership removed", "org_000000000000d201", "UPDATE memberships", func(orgID, userID int64) error {
			_, err := store.db.ExecContext(ctx,
				`UPDATE memberships SET deleted_at = now() WHERE organization_id = $1 AND user_id = $2`,
				orgID, userID)
			return err
		}, nil},
		// The fact the assignment lock alone did NOT cover: what makes that row an
		// org/owner grant is the role DEFINITION's name and scope_kind, and
		// UpdateRole can rename it while DeleteRole removes it and lets the FK
		// cascade take the assignment along. Neither touches the assignment row
		// this read-back used to be the only thing locking.
		{"org/owner role definition renamed", "org_000000000000d301", "UPDATE rbac_role_definitions",
			func(int64, int64) error {
				_, err := store.db.ExecContext(ctx,
					`UPDATE rbac_role_definitions SET name = 'owner_renamed', updated_at = now()
					 WHERE scope_kind = 'org' AND name = 'owner'`)
				return err
			},
			func() error {
				_, err := store.db.ExecContext(ctx,
					`UPDATE rbac_role_definitions SET name = 'owner', updated_at = now()
					 WHERE scope_kind = 'org' AND name = 'owner_renamed'`)
				return err
			}},
	}
	for i, invalidator := range invalidators {
		invalidator := invalidator
		t.Run("an invalidation after the read-back waits for the commit: "+invalidator.name, func(t *testing.T) {
			subject := invalidator.subject
			uid, orgID := newActivated(t, strconv.Itoa(i), subject)

			// Park the mint inside its INSERT: an EXCLUSIVE table lock blocks
			// INSERT (ROW EXCLUSIVE) while leaving the read-back's SELECTs — which
			// touch other tables entirely — free to run and take their share locks.
			hold, err := store.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("begin table-lock tx: %v", err)
			}
			// Registered immediately, so a FAILING assertion still releases the
			// table lock. Without it the mint goroutine stays blocked on it until
			// the pool is closed, which turns a one-line failure into a
			// two-minute hang — and hides the failure message behind the timeout.
			t.Cleanup(func() { _ = hold.Rollback() })
			if _, err := hold.ExecContext(ctx, `LOCK TABLE api_keys IN EXCLUSIVE MODE`); err != nil {
				t.Fatalf("lock api_keys: %v", err)
			}
			if invalidator.restore != nil {
				t.Cleanup(func() {
					if err := invalidator.restore(); err != nil {
						t.Errorf("restore %s: %v", invalidator.name, err)
					}
				})
			}

			type mint struct {
				key apikey.Key
				err error
			}
			minted := make(chan mint, 1)
			go func() {
				key, err := store.CreateAPIKeyVerifyingOwnerView(ctx,
					boundMintKey(uid, orgID, subject, "sk_test_window_"+strconv.Itoa(i)))
				minted <- mint{key, err}
			}()
			waitForBlockedAPIKeyInsert(t, store)

			// THE ASSERTION. The mint has proved the four facts and is writing the
			// row. Invalidating one of them now must not be possible until it
			// commits — otherwise the row lands bound to a fact that stopped
			// holding while the INSERT was in flight.
			//
			// Asserted as an OBSERVED WAIT, not as a timeout: the invalidator must
			// be found in pg_stat_activity waiting on a lock while running its own
			// statement. "It did not return within 300ms" would also be satisfied
			// by a goroutine that had not started, and would pass against a mint
			// that took no locks at all if the scheduler were slow enough.
			invalidated := make(chan error, 1)
			go func() { invalidated <- invalidator.invalidate(orgID, uid) }()
			waitForBlockedStatement(t, store, invalidator.waitingOn)
			select {
			case err := <-invalidated:
				_ = hold.Rollback()
				t.Fatalf("%s completed while the mint held its read-back locks (err=%v); it must wait for the commit",
					invalidator.name, err)
			default:
			}

			// Release the INSERT. The mint commits against facts that were still
			// true, and only then does the invalidation land.
			if err := hold.Rollback(); err != nil {
				t.Fatalf("release table lock: %v", err)
			}
			var got mint
			select {
			case got = <-minted:
			case <-time.After(10 * time.Second):
				t.Fatal("the mint did not complete after the table lock was released")
			}
			if got.err != nil {
				t.Fatalf("mint after the lock was released: %v", got.err)
			}
			if got.key.OrganizationID != orgID || got.key.BillingSubjectID != subject {
				t.Errorf("minted key = org %d subject %q, want the verified pair",
					got.key.OrganizationID, got.key.BillingSubjectID)
			}
			select {
			case err := <-invalidated:
				if err != nil {
					t.Fatalf("invalidation after the mint committed: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the invalidation never completed after the mint committed")
			}
		})
	}

	t.Run("an invalidation that commits first refuses the mint", func(t *testing.T) {
		subject := "org_000000000000d901"
		uid, orgID := newActivated(t, "first", subject)

		// Hold the archive uncommitted: it owns the org row's exclusive lock, so
		// the mint's FOR SHARE must block on it rather than reading the stale
		// pre-archive snapshot and minting against it.
		hold, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin archive tx: %v", err)
		}
		t.Cleanup(func() { _ = hold.Rollback() })
		if _, err := hold.ExecContext(ctx,
			`UPDATE organizations SET archived_at = now() WHERE id = $1`, orgID); err != nil {
			t.Fatalf("hold archive: %v", err)
		}

		refusal := make(chan error, 1)
		go func() {
			_, err := store.CreateAPIKeyVerifyingOwnerView(ctx,
				boundMintKey(uid, orgID, subject, "sk_test_window_archived"))
			refusal <- err
		}()
		// Observed, again: the mint must be found waiting on a lock inside the
		// read-back's own SELECT of the organizations row.
		waitForBlockedStatement(t, store, "FROM organizations")
		select {
		case err := <-refusal:
			_ = hold.Rollback()
			t.Fatalf("the mint completed while the archive was uncommitted (err=%v); its read-back must block on it", err)
		default:
		}
		if err := hold.Commit(); err != nil {
			t.Fatalf("commit archive: %v", err)
		}
		select {
		case err := <-refusal:
			if !errors.Is(err, orgprovisioning.ErrReadBackIncomplete) {
				t.Fatalf("err = %v, want ErrReadBackIncomplete", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the mint did not complete after the archive committed")
		}
		if keys := countUserAPIKeys(t, store, uid); keys != 0 {
			t.Errorf("the refused mint left %d key row(s) bound to an archived org", keys)
		}
	})
}

// TestRivalIntentIsRefusedByTheDatabaseAnchor is change 2, and it targets the
// window the application convergence path could not close on its own.
//
// Two SEPARATE partial unique indexes (org-bearing, live) each hold only within
// their own predicate, so an ACTIVE org-bearing intent and an org-LESS live
// rival satisfied different predicates and could coexist. The application
// re-reads to avoid creating such a rival, but a concurrent progression landing
// between that final read and the INSERT reopened it — and a key minted against
// the rival waits on an intent nobody will drive.
//
// The interleaving is FORCED: a rival INSERT is held uncommitted in one
// transaction so it owns the anchor's index entry, the real caller's INSERT
// blocks on that entry, and on commit it must get a unique violation and
// CONVERGE on the winner rather than creating a second row.
func TestRivalIntentIsRefusedByTheDatabaseAnchor(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-anchor-race-1", "anchorrace@example.com")

	// Hold an uncommitted REQUESTED intent: it occupies the anchor entry for
	// this user without being visible to any reader.
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin rival tx: %v", err)
	}
	// So a failing assertion releases the anchor entry instead of leaving the
	// ensure goroutine blocked on it until the pool closes.
	t.Cleanup(func() { _ = tx.Rollback() })
	var rivalID string
	if err := tx.QueryRowContext(ctx, `
INSERT INTO org_provisioning_intents (owner_user_id, state, deadline_at)
VALUES ($1, 'REQUESTED', now() + interval '1 hour') RETURNING id::text`, uid).Scan(&rivalID); err != nil {
		t.Fatalf("insert rival: %v", err)
	}

	type result struct {
		intent orgprovisioning.Intent
		err    error
	}
	ensured := make(chan result, 1)
	go func() {
		got, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
		ensured <- result{got, err}
	}()

	// It must BLOCK on the uncommitted unique index entry, proving the anchor
	// is what serializes the two — not luck. Asserted as an OBSERVED wait on
	// that INSERT, because a 300ms non-result is also what a goroutine still
	// sitting in its preliminary reads looks like.
	waitForBlockedStatement(t, store, "INSERT INTO org_provisioning_intents")
	select {
	case r := <-ensured:
		_ = tx.Rollback()
		t.Fatalf("ensure completed while the rival insert was uncommitted (intent=%q err=%v); the anchor must serialize it",
			r.intent.ID, r.err)
	default:
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("commit rival: %v", err)
	}

	var r result
	select {
	case r = <-ensured:
	case <-time.After(10 * time.Second):
		t.Fatal("ensure did not complete after the rival committed")
	}
	if r.err != nil {
		t.Fatalf("ensure after rival: %v", r.err)
	}
	// CONVERGENCE, not a second row: the unique violation is handled by
	// re-reading the winner.
	if r.intent.ID != rivalID {
		t.Errorf("ensure returned %q, want the committed winner %q", r.intent.ID, rivalID)
	}
	var intents int
	if err := store.db.QueryRowContext(ctx,
		`SELECT count(*) FROM org_provisioning_intents WHERE owner_user_id = $1`, uid).Scan(&intents); err != nil {
		t.Fatalf("count intents: %v", err)
	}
	if intents != 1 {
		t.Errorf("user has %d intents, want exactly 1", intents)
	}
}

// TestOrgLessLiveRivalCannotCoexistWithAnOrgBearingIntent is the invariant the
// COMBINED anchor adds over two separate partial indexes: the pair that used to
// be legal is now refused outright.
func TestOrgLessLiveRivalCannotCoexistWithAnOrgBearingIntent(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-coexist-1", "coexist@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_000000000000da01", "Coexist")

	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}
	activated := activateIntent(t, store, intent, orgID, "org_000000000000da01")
	if activated.State != billingcontract.ProvisioningActive {
		t.Fatalf("intent state = %q, want ACTIVE", activated.State)
	}

	// ACTIVE + org-bearing is in the anchor's predicate; a live org-less rival
	// is too, so the two cannot coexist. Under two separate indexes this
	// INSERT succeeded.
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO org_provisioning_intents (owner_user_id, state, deadline_at)
VALUES ($1, 'REQUESTED', now() + interval '1 hour')`, uid); err == nil {
		t.Error("an org-less LIVE rival must not coexist with an ACTIVE org-bearing intent")
	}

	// A terminal ORG-LESS intent for a different user stays legal: nothing was
	// provisioned for them, so there is no second org to fear.
	other := seedUser(t, store, "uuid-coexist-2", "coexist2@example.com")
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO org_provisioning_intents (owner_user_id, state, deadline_at, failure_reason)
VALUES ($1, 'FAILED', now() - interval '1 minute', 'core_insert')`, other); err != nil {
		t.Fatalf("a terminal org-less intent must remain insertable: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO org_provisioning_intents (owner_user_id, state, deadline_at)
VALUES ($1, 'REQUESTED', now() + interval '1 hour')`, other); err != nil {
		t.Fatalf("a fresh intent after an org-less failure must be permitted: %v", err)
	}
}

// TestAnchorConflictsAllConvergeIdentically is change 2. Every statement that
// can take the combined anchor's unique violation must answer with the SAME
// convergence — live intent first, then the org-bearing/ACTIVE one — instead of
// each losing statement inventing its own outcome.
//
// The gap this closes: the fresh INSERT's 23505 handler re-read only the LIVE
// intent. When the winner was an ACTIVE org-bearing intent — the user's personal
// org, already provisioned and usable — there was no live row to find, so the
// mint came back as a bare version conflict. The caller retried into the same
// wall instead of binding to the org it already had, and the CAS-miss path one
// statement earlier would have converged on it correctly.
func TestAnchorConflictsAllConvergeIdentically(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	t.Run("an ACTIVE org-bearing winner is converged on, not conflicted with", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-conv-active-1", "convactive@example.com")
		orgID := seedOrgWithPublicID(t, store, "org_000000000000ea01", "Converge Active")

		// The winner is held UNCOMMITTED, so every read the ensure performs sees
		// nothing and it genuinely reaches its INSERT — which is the only way to
		// exercise the anchor's unique violation rather than the read paths in
		// front of it.
		tx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin winner tx: %v", err)
		}
		// So a failing assertion cannot leave the ensure goroutine blocked on the
		// anchor entry until the pool closes.
		t.Cleanup(func() { _ = tx.Rollback() })
		var winnerID string
		if err := tx.QueryRowContext(ctx, `
INSERT INTO org_provisioning_intents
  (owner_user_id, state, organization_id, billing_subject_id, deadline_at, activated_at)
VALUES ($1, 'ACTIVE', $2, $3, now() + interval '1 hour', now())
RETURNING id::text`, uid, orgID, "org_000000000000ea01").Scan(&winnerID); err != nil {
			_ = tx.Rollback()
			t.Fatalf("insert ACTIVE winner: %v", err)
		}

		type result struct {
			intent orgprovisioning.Intent
			err    error
		}
		ensured := make(chan result, 1)
		go func() {
			got, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
			ensured <- result{got, err}
		}()

		// THE ORDERING THIS TEST DEPENDS ON, asserted rather than assumed: the
		// ensure must be found BLOCKED inside its own INSERT, waiting on the
		// winner's uncommitted anchor entry.
		//
		// A 300ms non-result would not do. It is equally consistent with the
		// goroutine still being in its preliminary READS — and if the winner then
		// commits while it is there, those reads find the ACTIVE intent and return
		// it without the INSERT ever running. The test would pass with the 23505
		// handler completely broken, which is the one thing it exists to check.
		waitForBlockedStatement(t, store, "INSERT INTO org_provisioning_intents")
		select {
		case r := <-ensured:
			_ = tx.Rollback()
			t.Fatalf("ensure completed while the ACTIVE winner was uncommitted (intent=%q err=%v)", r.intent.ID, r.err)
		default:
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit winner: %v", err)
		}

		var r result
		select {
		case r = <-ensured:
		case <-time.After(10 * time.Second):
			t.Fatal("ensure did not complete after the winner committed")
		}
		if r.err != nil {
			t.Fatalf("ensure after the ACTIVE winner committed: %v", r.err)
		}
		if r.intent.ID != winnerID {
			t.Fatalf("ensure returned %q, want the ACTIVE winner %q", r.intent.ID, winnerID)
		}
		// Returned ACTIVE and resolved, which is what makes the caller BIND to
		// the existing personal org instead of parking a key.
		if r.intent.State != billingcontract.ProvisioningActive ||
			r.intent.OrganizationID != orgID || r.intent.BillingSubjectID != "org_000000000000ea01" {
			t.Errorf("converged intent = %q org %d subject %q, want the activated triple",
				r.intent.State, r.intent.OrganizationID, r.intent.BillingSubjectID)
		}
		// NO RIVAL, and nothing waiting on a dead intent.
		var intents int
		if err := store.db.QueryRowContext(ctx,
			`SELECT count(*) FROM org_provisioning_intents WHERE owner_user_id = $1`, uid).Scan(&intents); err != nil {
			t.Fatalf("count intents: %v", err)
		}
		if intents != 1 {
			t.Errorf("user has %d intents, want exactly 1", intents)
		}
		if keys := countUserAPIKeys(t, store, uid); keys != 0 {
			t.Errorf("%d key(s) were minted against the losing insert", keys)
		}
		// And a key cannot be parked on the winner either: it is no longer live,
		// so the PB-4 guard refuses the shape outright. "Converged" therefore
		// means "bind", with no route back to a doomed pending key.
		if err := insertUnboundKeyReferencing(store, uid, winnerID, "sk_test_conv_dead"); err == nil {
			t.Error("a pending key attached to the ACTIVE winner must be refused")
		}
	})

	t.Run("a transition refused by the anchor reports a conflict, not a 500", func(t *testing.T) {
		// The third statement that can hit the anchor. An org-LESS terminal
		// intent sits OUTSIDE the anchor's predicate, so it may legally coexist
		// with a live one (nothing was provisioned for it, so there is no second
		// org to fear) — but PP-6's operator retry would drag it back in.
		uid := seedUser(t, store, "uuid-conv-retry-1", "convretry@example.com")
		var terminalID string
		if err := store.db.QueryRowContext(ctx, `
INSERT INTO org_provisioning_intents (owner_user_id, state, failure_reason, deadline_at)
VALUES ($1, 'FAILED', 'core_insert', now() + interval '1 hour')
RETURNING id::text`, uid).Scan(&terminalID); err != nil {
			t.Fatalf("seed terminal intent: %v", err)
		}
		live, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
		if err != nil {
			t.Fatalf("ensure live intent: %v", err)
		}

		terminal, ok, err := store.FindProvisioningIntent(ctx, terminalID)
		if err != nil || !ok {
			t.Fatalf("find terminal intent = (%v, %v)", ok, err)
		}
		step := orgprovisioning.Transition{
			ExpectedVersion: terminal.StateVersion,
			State:           billingcontract.ProvisioningRequested,
		}
		next := orgprovisioning.Merge(terminal, step, time.Now().UTC(), time.Now().UTC().Add(time.Hour))
		_, _, err = store.TransitionProvisioningIntent(ctx, terminalID, next, terminal.StateVersion)
		if !errors.Is(err, orgprovisioning.ErrVersionConflict) {
			t.Fatalf("retry of a terminal intent behind a live one: err = %v, want ErrVersionConflict", err)
		}
		// The message names the survivor, so an operator is not left guessing
		// which intent reserved the anchor.
		if !strings.Contains(err.Error(), live.ID) {
			t.Errorf("conflict %q does not name the anchored intent %q", err, live.ID)
		}
		// And the refused transition changed nothing.
		reread, _, rerr := store.FindProvisioningIntent(ctx, terminalID)
		if rerr != nil {
			t.Fatalf("re-read terminal intent: %v", rerr)
		}
		if reread.State != billingcontract.ProvisioningFailed || reread.StateVersion != terminal.StateVersion {
			t.Errorf("terminal intent moved to %q v%d despite the refusal", reread.State, reread.StateVersion)
		}
	})
}

// TestBindingPairAndShapeAreEnforced covers the constraint that stops a
// half-populated or malformed binding from existing at all.
//
// The whitespace case is the one that mattered most: Go trims the subject and
// would call " " unbound, while a naive non-empty check in the trigger saw a
// value and locked it forever — producing a key that reports unbound, refuses
// every mutation, and cannot be bound because it is already "bound".
func TestBindingPairAndShapeAreEnforced(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-pair-1", "pair@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_0000000000000f01", "Pair Co")

	for _, tc := range []struct {
		name    string
		org     any
		subject any
	}{
		{"subject without an org", nil, "org_0000000000000f01"},
		{"org without a subject", orgID, nil},
		{"whitespace subject", orgID, "   "},
		{"malformed subject", orgID, "not-an-org-id"},
		{"uppercase subject", orgID, "org_0000000000000F01"},
		{"short subject", orgID, "org_0000000000000f0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := store.db.ExecContext(ctx, `
INSERT INTO api_keys (user_id, organization_id, billing_subject_id, name, prefix, suffix, hash, source, expires_at)
VALUES ($1, $2, $3, 'pair', 'sk_test', 'tail', $4, 'manual', now() + interval '1 hour')`,
				uid, tc.org, tc.subject, hashAPIKey("sk_test_pair_"+tc.name))
			if err == nil {
				t.Errorf("%s must be refused by the binding-pair constraint", tc.name)
			}
		})
	}

	// The well-formed pair is accepted.
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO api_keys (user_id, organization_id, billing_subject_id, name, prefix, suffix, hash, source, expires_at)
VALUES ($1, $2, $3, 'pair-ok', 'sk_test', 'tail', $4, 'manual', now() + interval '1 hour')`,
		uid, orgID, "org_0000000000000f01", hashAPIKey("sk_test_pair_ok")); err != nil {
		t.Errorf("a well-formed binding pair must be accepted: %v", err)
	}
}

// TestProvisioningIntentLinkIsImmutable: the intent link is part of the
// binding's provenance, not a scratch field. Activation binds BY intent id, so
// re-pointing it is a second route to the org switch PB-2 forbids.
func TestProvisioningIntentLinkIsImmutable(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-intentlink-1", "intentlink@example.com")

	first, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}
	created, err := store.CreateAPIKey(ctx, apikey.Key{
		UserID: uid, Name: "linked", Prefix: "sk_test", Suffix: "tail",
		Hash: apikey.Hash("sk_test_intent_link"), Source: "manual",
		ExpiresAt:            time.Now().UTC().Add(time.Hour),
		ProvisioningIntentID: first.ID,
	})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	otherUID := seedUser(t, store, "uuid-intentlink-2", "intentlink2@example.com")
	second, err := store.EnsureLiveProvisioningIntent(ctx, otherUID, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure second intent: %v", err)
	}

	if _, err := store.db.ExecContext(ctx,
		`UPDATE api_keys SET provisioning_intent_id = $2::uuid WHERE id = $1::uuid`,
		created.ID, second.ID); err == nil {
		t.Error("re-pointing a key's provisioning intent must be refused")
	}
	if _, err := store.db.ExecContext(ctx,
		`UPDATE api_keys SET provisioning_intent_id = NULL WHERE id = $1::uuid`, created.ID); err == nil {
		t.Error("clearing a key's provisioning intent must be refused")
	}
}

// TestOnePersonalOrgPerUserIsDurable is the PP-4 hole Codex found: the
// live-intent index alone only guarantees "one in flight now", so a FAILED
// intent that had already caused core to mint an org left the door open for a
// SECOND personal org — unrecoverable, since BS-4/BS-5 forbid retiring either
// public_id.
func TestOnePersonalOrgPerUserIsDurable(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-onepersonal-1", "onepersonal@example.com")
	orgA := seedOrgWithPublicID(t, store, "org_0000000000001a01", "Personal A")
	orgB := seedOrgWithPublicID(t, store, "org_0000000000001b01", "Personal B")

	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}
	// Core reports the org, then the intent fails for a retryable reason.
	current := intent
	for _, step := range []orgprovisioning.Transition{
		{State: billingcontract.ProvisioningCore, BillingSubjectID: "org_0000000000001a01", OrganizationID: orgA},
		{State: billingcontract.ProvisioningFailed, Reason: billingcontract.ReasonAuthPermanent},
	} {
		step.ExpectedVersion = current.StateVersion
		if err := orgprovisioning.Validate(current, step); err != nil {
			t.Fatalf("validate %s: %v", step.State, err)
		}
		next := orgprovisioning.Merge(current, step, time.Now().UTC(), time.Time{})
		updated, ok, err := store.TransitionProvisioningIntent(ctx, current.ID, next, current.StateVersion)
		if err != nil || !ok {
			t.Fatalf("transition to %s = (%v, %v)", step.State, ok, err)
		}
		current = updated
	}

	// The next key creation must REVIVE the org-bearing intent, not start a
	// rival one — otherwise core mints a second personal org.
	revived, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure after failure: %v", err)
	}
	if revived.ID != intent.ID {
		t.Fatalf("a new intent %q was created; want the org-bearing intent %q revived", revived.ID, intent.ID)
	}
	if revived.State != billingcontract.ProvisioningRequested {
		t.Errorf("revived state = %q, want REQUESTED", revived.State)
	}
	if revived.OrganizationID != orgA {
		t.Errorf("revival lost the org: %d, want %d (PP-6 reuses the same org row)", revived.OrganizationID, orgA)
	}
	if revived.FailureReason != billingcontract.ReasonNone {
		t.Errorf("revived intent still carries reason %q", revived.FailureReason)
	}
	// And the deadline was extended, or the reaper would close it again on its
	// very next sweep — which made PP-6's retry useless for the failure mode
	// most likely to need it.
	if !revived.DeadlineAt.After(time.Now().UTC()) {
		t.Errorf("revived deadline %v is not in the future", revived.DeadlineAt)
	}

	// The durable anchor: even a hand-crafted second intent cannot acquire an
	// organization for the same user.
	var rivalID string
	if err := store.db.QueryRowContext(ctx, `
INSERT INTO org_provisioning_intents (owner_user_id, state, deadline_at, failure_reason)
VALUES ($1, 'FAILED', now() + interval '1 hour', 'core_insert') RETURNING id::text`, uid).Scan(&rivalID); err != nil {
		t.Fatalf("seed rival intent: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`UPDATE org_provisioning_intents SET organization_id = $2, billing_subject_id = $3 WHERE id = $1::uuid`,
		rivalID, orgB, "org_0000000000001b01"); err == nil {
		t.Error("a second org-bearing intent for one user must be refused (durable one-personal-org anchor)")
	}
}

// TestActivationVerifiesSubjectAgainstTheMirror is PP-3's divergence check on
// the auth side. Without it, an authorized transition caller could activate an
// intent with any well-shaped payer string and that value would be stamped
// onto every key of the intent as an IMMUTABLE binding.
func TestActivationVerifiesSubjectAgainstTheMirror(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-divergence-1", "divergence@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_0000000000002a01", "Real Org")

	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}
	// Walk to PROVISIONED_BOTH carrying a subject that does NOT match the
	// mirror's public_id for that org.
	current := intent
	for _, step := range []orgprovisioning.Transition{
		{State: billingcontract.ProvisioningCore, BillingSubjectID: "org_00000000000fffff"},
		{State: billingcontract.ProvisioningBoth, OrganizationID: orgID},
	} {
		step.ExpectedVersion = current.StateVersion
		if err := orgprovisioning.Validate(current, step); err != nil {
			t.Fatalf("validate %s: %v", step.State, err)
		}
		next := orgprovisioning.Merge(current, step, time.Now().UTC(), time.Time{})
		updated, ok, err := store.TransitionProvisioningIntent(ctx, current.ID, next, current.StateVersion)
		if err != nil || !ok {
			t.Fatalf("transition to %s = (%v, %v)", step.State, ok, err)
		}
		current = updated
	}

	step := orgprovisioning.Transition{ExpectedVersion: current.StateVersion, State: billingcontract.ProvisioningActive}
	next := orgprovisioning.Merge(current, step, time.Now().UTC(), time.Time{})
	if _, _, err := store.TransitionProvisioningIntent(ctx, current.ID, next, current.StateVersion); !errors.Is(err, orgprovisioning.ErrSubjectMismatch) {
		t.Fatalf("activation with a divergent subject: err = %v, want ErrSubjectMismatch", err)
	}
	// The intent must NOT have advanced — the whole transaction rolled back.
	reread, ok, err := store.FindProvisioningIntent(ctx, current.ID)
	if err != nil || !ok {
		t.Fatalf("re-read intent = (%v, %v)", ok, err)
	}
	if reread.State != billingcontract.ProvisioningBoth {
		t.Errorf("intent state = %q, want PROVISIONED_BOTH (the failed activation must roll back)", reread.State)
	}
}

// TestValidateAPIKeyResolvesPayerIndependentlyOfScope is the PB-8/PB-3 pair on
// a real database, and it is the assertion that most easily regresses: a
// floating (unbound) key resolves a numeric org for RBAC and must resolve NO
// payer, because the alternative is silently spending whichever org its owner
// last switched to.
func TestValidateAPIKeyResolvesPayerIndependentlyOfScope(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-payer-1", "payer@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_0000000000000c01", "Payer Co")
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO memberships (organization_id, user_id, role_name, status) VALUES ($1, $2, 'owner', 'active')`,
		orgID, uid); err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	if err := store.SetActiveOrganization(ctx, uid, orgID); err != nil {
		t.Fatalf("set active org: %v", err)
	}

	// Floating legacy key: no binding at all.
	const floatingRaw = "sk_test_floating_payer"
	seedBoundKey(t, store, uid, 0, "", floatingRaw)
	ident, ok, err := store.ValidateAPIKey(ctx, floatingRaw)
	if err != nil || !ok {
		t.Fatalf("floating key: ValidateAPIKey = (%v, %v)", ok, err)
	}
	// The RBAC scope still resolves through the owner's active org — that
	// behaviour is unchanged and load-bearing for authorization.
	if ident.OrganizationID != orgID {
		t.Fatalf("floating key organization_id = %d, want %d (the owner's active org)", ident.OrganizationID, orgID)
	}
	// The PAYER must be empty. If this ever reports the active org's public_id,
	// an unbound key has silently become a spending credential.
	if ident.BillingSubjectID != "" {
		t.Fatalf("floating key billing subject = %q, want empty (unbound ⇒ free-models-only)", ident.BillingSubjectID)
	}

	// Bound key: payer resolves.
	const boundRaw = "sk_test_bound_payer"
	seedBoundKey(t, store, uid, orgID, "org_0000000000000c01", boundRaw)
	boundIdent, ok, err := store.ValidateAPIKey(ctx, boundRaw)
	if err != nil || !ok {
		t.Fatalf("bound key: ValidateAPIKey = (%v, %v)", ok, err)
	}
	if boundIdent.BillingSubjectID != "org_0000000000000c01" {
		t.Fatalf("bound key billing subject = %q", boundIdent.BillingSubjectID)
	}
}

// TestSessionBillingSubjectRequiresLiveMembership pins the payer rule for
// SESSION credentials, which the OIDC bearer path resolves through
// sessionBillingSubject rather than through sessionIdentityColumns.
//
// The rule under test is admissibility, not authentication.
// users.active_organization_id is a plain FK with no membership invariant: it
// survives the org being archived AND it survives the caller's membership being
// removed. Resolving the payer from that column alone (which the OIDC path did
// before this test existed, via organizationPublicID) let a FORMER member keep
// charging an organization indefinitely — they selected it while a member, lost
// access, and every later delegation token still named that org as payer. PB-5
// was satisfied and admissibility was not.
//
// Each case below is one way the membership or the org can stop being
// admissible while active_organization_id keeps pointing at it. Every one must
// answer empty (unbound ⇒ free-models-only, PB-3), never the public_id.
func TestSessionBillingSubjectRequiresLiveMembership(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	t.Run("active member resolves the payer", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-sess-ok", "sess-ok@example.com")
		orgID := seedOrgWithPublicID(t, store, "org_0000000000000d01", "Session Co")
		seedMembership(t, store, orgID, uid, "active")
		if err := store.SetActiveOrganization(ctx, uid, orgID); err != nil {
			t.Fatalf("set active org: %v", err)
		}
		subject, err := store.sessionBillingSubject(ctx, uid, orgID)
		if err != nil {
			t.Fatalf("sessionBillingSubject: %v", err)
		}
		if subject != "org_0000000000000d01" {
			t.Fatalf("subject = %q, want org_0000000000000d01", subject)
		}
	})

	t.Run("removed membership drops the payer", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-sess-gone", "sess-gone@example.com")
		orgID := seedOrgWithPublicID(t, store, "org_0000000000000d02", "Ex Member Co")
		seedMembership(t, store, orgID, uid, "active")
		if err := store.SetActiveOrganization(ctx, uid, orgID); err != nil {
			t.Fatalf("set active org: %v", err)
		}
		// Soft-delete the membership, leaving active_organization_id pointing at
		// the org. This is the former-member case.
		if _, err := store.db.ExecContext(ctx,
			`UPDATE memberships SET deleted_at = now() WHERE organization_id = $1 AND user_id = $2`,
			orgID, uid); err != nil {
			t.Fatalf("soft-delete membership: %v", err)
		}
		subject, err := store.sessionBillingSubject(ctx, uid, orgID)
		if err != nil {
			t.Fatalf("sessionBillingSubject: %v", err)
		}
		if subject != "" {
			t.Fatalf("subject = %q, want empty: a former member must not keep charging the org", subject)
		}
	})

	t.Run("inactive membership drops the payer", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-sess-inactive", "sess-inactive@example.com")
		orgID := seedOrgWithPublicID(t, store, "org_0000000000000d03", "Suspended Member Co")
		seedMembership(t, store, orgID, uid, "invited")
		subject, err := store.sessionBillingSubject(ctx, uid, orgID)
		if err != nil {
			t.Fatalf("sessionBillingSubject: %v", err)
		}
		if subject != "" {
			t.Fatalf("subject = %q, want empty for a non-active membership", subject)
		}
	})

	t.Run("archived org drops the payer", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-sess-archived", "sess-archived@example.com")
		orgID := seedOrgWithPublicID(t, store, "org_0000000000000d04", "Archived Co")
		seedMembership(t, store, orgID, uid, "active")
		if _, err := store.db.ExecContext(ctx,
			`UPDATE organizations SET archived_at = now() WHERE id = $1`, orgID); err != nil {
			t.Fatalf("archive org: %v", err)
		}
		subject, err := store.sessionBillingSubject(ctx, uid, orgID)
		if err != nil {
			t.Fatalf("sessionBillingSubject: %v", err)
		}
		if subject != "" {
			t.Fatalf("subject = %q, want empty: an archived org refuses admission (§1.3)", subject)
		}
	})

	t.Run("no active org is unbound, not an error", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-sess-orgless", "sess-orgless@example.com")
		subject, err := store.sessionBillingSubject(ctx, uid, 0)
		if err != nil {
			t.Fatalf("sessionBillingSubject: %v", err)
		}
		if subject != "" {
			t.Fatalf("subject = %q, want empty", subject)
		}
	})

	// The HMAC session path must agree with the OIDC one. sessionIdentityColumns
	// encodes the same rule inline, so this asserts the two projections cannot
	// drift apart without a test failing.
	t.Run("the HMAC projection agrees", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-sess-hmac", "sess-hmac@example.com")
		orgID := seedOrgWithPublicID(t, store, "org_0000000000000d05", "Hmac Co")
		seedMembership(t, store, orgID, uid, "active")
		if err := store.SetActiveOrganization(ctx, uid, orgID); err != nil {
			t.Fatalf("set active org: %v", err)
		}
		ident, err := store.findUserForToken(ctx, "", strconv.FormatInt(uid, 10))
		if err != nil {
			t.Fatalf("findUserForToken: %v", err)
		}
		viaHelper, err := store.sessionBillingSubject(ctx, uid, orgID)
		if err != nil {
			t.Fatalf("sessionBillingSubject: %v", err)
		}
		if ident.BillingSubjectID != viaHelper {
			t.Fatalf("HMAC projection = %q, helper = %q: the two session payer rules have drifted",
				ident.BillingSubjectID, viaHelper)
		}
		if _, err := store.db.ExecContext(ctx,
			`UPDATE memberships SET deleted_at = now() WHERE organization_id = $1 AND user_id = $2`,
			orgID, uid); err != nil {
			t.Fatalf("soft-delete membership: %v", err)
		}
		after, err := store.findUserForToken(ctx, "", strconv.FormatInt(uid, 10))
		if err != nil {
			t.Fatalf("findUserForToken after removal: %v", err)
		}
		if after.BillingSubjectID != "" {
			t.Fatalf("HMAC projection kept the payer (%q) after the membership was removed", after.BillingSubjectID)
		}
	})
}

// TestPendingProvisioningKeyIsRefusedDistinctly is contract PP-2 end to end: a
// key waiting on provisioning is LIVE (not revoked, not disabled, not expired)
// so it passes every credential predicate, and it must still be refused — with
// an answer that says "not yet" rather than "invalid".
func TestPendingProvisioningKeyIsRefusedDistinctly(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-pending-1", "pending@example.com")

	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(15*time.Minute))
	if err != nil {
		t.Fatalf("EnsureLiveProvisioningIntent: %v", err)
	}
	if intent.State != billingcontract.ProvisioningRequested {
		t.Fatalf("new intent state = %q, want REQUESTED", intent.State)
	}
	// PP-4: a second call converges on the SAME intent. Two personal orgs for
	// one user is unrecoverable — BS-4/BS-5 forbid retiring either public_id.
	again, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(15*time.Minute))
	if err != nil {
		t.Fatalf("second EnsureLiveProvisioningIntent: %v", err)
	}
	if again.ID != intent.ID {
		t.Fatalf("second intent id = %q, want the same intent %q", again.ID, intent.ID)
	}

	const raw = "sk_test_pending_org"
	created, err := store.CreateAPIKey(ctx, apikey.Key{
		UserID: uid, Name: "pending", Prefix: "sk_test", Suffix: "tail",
		Hash: apikey.Hash(raw), Source: "manual",
		ExpiresAt:            time.Now().UTC().Add(time.Hour),
		ProvisioningIntentID: intent.ID,
	})
	if err != nil {
		t.Fatalf("create pending key: %v", err)
	}
	if got := created.BindingState(); got != billingcontract.BindingPendingOrg {
		t.Fatalf("binding state = %q, want pending_org", got)
	}
	// The provisioning state is resolved through a CORRELATED SUBQUERY in the
	// shared api_keys projection, which has to work in three different
	// syntactic positions — INSERT ... RETURNING, a plain SELECT, and a list
	// query. Asserting all three matters because BindingState() would report
	// "pending_org" even if the subquery silently returned nothing (an unknown
	// state is not usable-for-inference either), so a broken projection would
	// pass every other assertion in this file.
	if created.ProvisioningState != string(billingcontract.ProvisioningRequested) {
		t.Fatalf("INSERT..RETURNING provisioning_state = %q, want REQUESTED", created.ProvisioningState)
	}
	if created.ProvisioningIntentID != intent.ID {
		t.Fatalf("INSERT..RETURNING intent id = %q, want %q", created.ProvisioningIntentID, intent.ID)
	}
	fetched, _, err := store.FindAPIKeyByID(ctx, created.ID)
	if err != nil {
		t.Fatalf("find pending key: %v", err)
	}
	if fetched.ProvisioningState != string(billingcontract.ProvisioningRequested) {
		t.Fatalf("SELECT provisioning_state = %q, want REQUESTED", fetched.ProvisioningState)
	}
	listed, err := store.ListAPIKeys(ctx, uid, true)
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListAPIKeys = (%d keys, %v)", len(listed), err)
	}
	if listed[0].ProvisioningState != string(billingcontract.ProvisioningRequested) {
		t.Fatalf("LIST provisioning_state = %q, want REQUESTED", listed[0].ProvisioningState)
	}

	// REQUESTED -> 503-class refusal, distinct from a bad credential.
	if _, ok, err := store.ValidateAPIKey(ctx, raw); ok || !errors.Is(err, apikey.ErrOrgProvisioningPending) {
		t.Fatalf("pending key: ValidateAPIKey = (ok=%v, err=%v), want ErrOrgProvisioningPending", ok, err)
	}
	// A refused attempt must not stamp last_used_at, exactly as for a disabled
	// key — a credential that was refused was not used.
	if used := lastUsedAt(t, store, created.ID); used != nil {
		t.Fatalf("refused pending attempt stamped last_used_at = %v", used)
	}
}

// TestProvisioningActivationBindsKeysAtomically walks the happy path of the
// state machine and asserts the side effect that makes it meaningful: at
// ACTIVE, the keys waiting on the intent acquire their binding.
// TestDisabledPendingKeyStillBindsAndRevokes pins the seam where the two review
// lines meet.
//
// One line made an UNBOUND key disableable (only the re-enable is gated), and
// `pending_org` keys are unbound — so a key awaiting provisioning can now be
// switched off by its owner, which was previously refused. The other line owns
// what happens to that key when the intent finishes. Nothing had asserted that
// the two agree.
//
// They do, and the reason is structural rather than lucky: activation's binding
// UPDATE filters on `revoked_at IS NULL` and the two binding columns being NULL
// and never looks at disabled_at; the immutability trigger's WHEN clause fires
// only when a binding or intent column changes, so a disable write does not trip
// it; and the post-binding verification counts by binding columns alone. A
// disabled pending key is therefore bound like any other, and a closed intent
// revokes it like any other. Asserting it means neither line can quietly change
// that without the other noticing.
func TestDisabledPendingKeyStillBindsAndRevokes(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	pendingKey := func(t *testing.T, uid int64, intentID, raw string) apikey.Key {
		t.Helper()
		key, err := store.CreateAPIKey(ctx, apikey.Key{
			UserID: uid, Name: "pending-disabled", Prefix: "sk_test", Suffix: "tail",
			Hash: apikey.Hash(raw), Source: "manual",
			ExpiresAt:            time.Now().UTC().Add(time.Hour),
			ProvisioningIntentID: intentID,
		})
		if err != nil {
			t.Fatalf("create pending key: %v", err)
		}
		disabled, ok, err := store.SetAPIKeyDisabled(ctx, key.ID, true)
		if err != nil || !ok {
			t.Fatalf("disable pending key = (%v, %v)", ok, err)
		}
		if disabled.DisabledAt == nil {
			t.Fatal("disable did not set disabled_at on the pending key")
		}
		return disabled
	}

	t.Run("activation binds it and leaves it off", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-disabled-pending-1", "disabledpending1@example.com")
		orgID := seedOrgWithPublicID(t, store, "org_000000000000fa01", "Disabled Pending")
		intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(time.Hour))
		if err != nil {
			t.Fatalf("ensure intent: %v", err)
		}
		key := pendingKey(t, uid, intent.ID, "sk_test_disabled_pending_bind")

		activateIntent(t, store, intent, orgID, "org_000000000000fa01")

		bound, ok, err := store.FindAPIKeyByID(ctx, key.ID)
		if err != nil || !ok {
			t.Fatalf("re-read key = (%v, %v)", ok, err)
		}
		if bound.OrganizationID != orgID || bound.BillingSubjectID != "org_000000000000fa01" {
			t.Errorf("disabled pending key = org %d subject %q, want the activated pair",
				bound.OrganizationID, bound.BillingSubjectID)
		}
		if bound.DisabledAt == nil {
			t.Error("activation re-enabled a key its owner had switched off")
		}
		if bound.RevokedAt != nil {
			t.Error("activation revoked a disabled key instead of binding it")
		}
	})

	t.Run("a closed intent revokes it", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-disabled-pending-2", "disabledpending2@example.com")
		intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(-time.Minute))
		if err != nil {
			t.Fatalf("ensure intent: %v", err)
		}
		key := pendingKey(t, uid, intent.ID, "sk_test_disabled_pending_revoke")

		if _, err := store.ExpireProvisioningIntents(ctx, time.Now().UTC(), 0); err != nil {
			t.Fatalf("expire: %v", err)
		}
		closed, ok, err := store.FindAPIKeyByID(ctx, key.ID)
		if err != nil || !ok {
			t.Fatalf("re-read key = (%v, %v)", ok, err)
		}
		if closed.RevokedAt == nil {
			t.Error("the timed-out intent left its disabled key live (PP-7a must not skip disabled keys)")
		}
	})
}

func TestProvisioningActivationBindsKeysAtomically(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-activate-1", "activate@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_0000000000000d01", "Personal")
	seedOwnerView(t, store, orgID, uid)

	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(15*time.Minute))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}
	const raw = "sk_test_activate"
	created, err := store.CreateAPIKey(ctx, apikey.Key{
		UserID: uid, Name: "activate", Prefix: "sk_test", Suffix: "tail",
		Hash: apikey.Hash(raw), Source: "manual",
		ExpiresAt:            time.Now().UTC().Add(time.Hour),
		ProvisioningIntentID: intent.ID,
	})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}

	current := intent
	for _, step := range []orgprovisioning.Transition{
		{State: billingcontract.ProvisioningCore, OrganizationID: orgID, BillingSubjectID: "org_0000000000000d01"},
		{State: billingcontract.ProvisioningBoth},
		{State: billingcontract.ProvisioningActive},
	} {
		step.ExpectedVersion = current.StateVersion
		if err := orgprovisioning.Validate(current, step); err != nil {
			t.Fatalf("validate %s: %v", step.State, err)
		}
		next := orgprovisioning.Merge(current, step, time.Now().UTC(), time.Time{})
		updated, ok, err := store.TransitionProvisioningIntent(ctx, current.ID, next, current.StateVersion)
		if err != nil || !ok {
			t.Fatalf("transition to %s = (%v, %v)", step.State, ok, err)
		}
		if updated.StateVersion != current.StateVersion+1 {
			t.Fatalf("state_version did not advance: %d -> %d", current.StateVersion, updated.StateVersion)
		}
		current = updated
	}
	if current.ActivatedAt == nil {
		t.Error("activated_at was not stamped")
	}

	// The key is now bound, and usable.
	bound, _, err := store.FindAPIKeyByID(ctx, created.ID)
	if err != nil {
		t.Fatalf("re-read key: %v", err)
	}
	if bound.OrganizationID != orgID || bound.BillingSubjectID != "org_0000000000000d01" {
		t.Fatalf("activated key not bound: org=%d subject=%q", bound.OrganizationID, bound.BillingSubjectID)
	}
	if got := bound.BindingState(); got != billingcontract.BindingBound {
		t.Fatalf("binding state = %q, want bound", got)
	}
	ident, ok, err := store.ValidateAPIKey(ctx, raw)
	if err != nil || !ok {
		t.Fatalf("activated key: ValidateAPIKey = (%v, %v)", ok, err)
	}
	if ident.BillingSubjectID != "org_0000000000000d01" {
		t.Fatalf("activated key billing subject = %q", ident.BillingSubjectID)
	}

	// The version conditional makes a redelivered command a no-op rather than
	// a second application: replaying the activation at the STALE version
	// matches no row.
	stale := orgprovisioning.Merge(current, orgprovisioning.Transition{State: billingcontract.ProvisioningActive}, time.Now().UTC(), time.Time{})
	if _, ok, err := store.TransitionProvisioningIntent(ctx, current.ID, stale, current.StateVersion-1); ok || err != nil {
		t.Fatalf("stale-version transition = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
}

// TestProvisioningFailureRevokesKeys covers the two closing paths PP-5/PP-7a
// require, because they differ and the difference is easy to get wrong:
// BLOCKED revokes through the state's own effect, while the deadline sweep
// revokes on the way to FAILED (which is NOT a revoking state, so that PP-6's
// operator retry stays possible).
func TestProvisioningFailureRevokesKeys(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	t.Run("blocked revokes the key", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-blocked-1", "blocked@example.com")
		orgID := seedOrgWithPublicID(t, store, "org_0000000000000e01", "Blocked")
		intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(15*time.Minute))
		if err != nil {
			t.Fatalf("ensure intent: %v", err)
		}
		const raw = "sk_test_blocked"
		created, err := store.CreateAPIKey(ctx, apikey.Key{
			UserID: uid, Name: "blocked", Prefix: "sk_test", Suffix: "tail",
			Hash: apikey.Hash(raw), Source: "manual",
			ExpiresAt:            time.Now().UTC().Add(time.Hour),
			ProvisioningIntentID: intent.ID,
		})
		if err != nil {
			t.Fatalf("create key: %v", err)
		}
		// REQUESTED -> PROVISIONED_CORE -> PROVISIONED_BOTH -> BLOCKED
		current := intent
		for _, step := range []orgprovisioning.Transition{
			{State: billingcontract.ProvisioningCore, OrganizationID: orgID, BillingSubjectID: "org_0000000000000e01"},
			{State: billingcontract.ProvisioningBoth},
			{State: billingcontract.ProvisioningBlocked, Reason: billingcontract.ReasonSubjectNotAdmissible},
		} {
			step.ExpectedVersion = current.StateVersion
			if err := orgprovisioning.Validate(current, step); err != nil {
				t.Fatalf("validate %s: %v", step.State, err)
			}
			next := orgprovisioning.Merge(current, step, time.Now().UTC(), time.Time{})
			updated, ok, err := store.TransitionProvisioningIntent(ctx, current.ID, next, current.StateVersion)
			if err != nil || !ok {
				t.Fatalf("transition to %s = (%v, %v)", step.State, ok, err)
			}
			current = updated
		}
		key, _, err := store.FindAPIKeyByID(ctx, created.ID)
		if err != nil {
			t.Fatalf("re-read key: %v", err)
		}
		if key.RevokedAt == nil {
			t.Error("a BLOCKED intent must revoke its keys (PP-7a) — a permanently-403 key is worse than none")
		}
		// The revocation is audited PER KEY, and the reason carries the intent's
		// own failure reason so an investigation can tell a BLOCKED subject apart
		// from a timeout sweep without joining back to the intent.
		var audited int
		if err := store.db.QueryRowContext(ctx, `
SELECT count(*) FROM rbac_audit_log
WHERE action = 'api_keys.revoked'
  AND after->>'api_key_id' = $1
  AND after->>'reason' = $2`, created.ID,
			"provisioning_"+string(billingcontract.ReasonSubjectNotAdmissible)).Scan(&audited); err != nil {
			t.Fatalf("count per-key provisioning revocation audit rows: %v", err)
		}
		if audited != 1 {
			t.Errorf("per-key audit rows for the BLOCKED intent's key = %d, want 1", audited)
		}
	})

	// A retryable failure must NOT revoke: PP-6 lets an operator return the
	// intent to REQUESTED, and the key has to survive that. This is the other
	// half of the reason-sensitive rule, and getting it wrong destroys keys a
	// retry was about to revive.
	t.Run("a retryable failure keeps the key", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-retryable-1", "retryable@example.com")
		intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(15*time.Minute))
		if err != nil {
			t.Fatalf("ensure intent: %v", err)
		}
		created, err := store.CreateAPIKey(ctx, apikey.Key{
			UserID: uid, Name: "retryable", Prefix: "sk_test", Suffix: "tail",
			Hash: apikey.Hash("sk_test_retryable"), Source: "manual",
			ExpiresAt:            time.Now().UTC().Add(time.Hour),
			ProvisioningIntentID: intent.ID,
		})
		if err != nil {
			t.Fatalf("create key: %v", err)
		}
		req := orgprovisioning.Transition{
			ExpectedVersion: intent.StateVersion,
			State:           billingcontract.ProvisioningFailed,
			Reason:          billingcontract.ReasonCoreInsert,
		}
		if err := orgprovisioning.Validate(intent, req); err != nil {
			t.Fatalf("validate: %v", err)
		}
		next := orgprovisioning.Merge(intent, req, time.Now().UTC(), time.Time{})
		if _, ok, err := store.TransitionProvisioningIntent(ctx, intent.ID, next, intent.StateVersion); err != nil || !ok {
			t.Fatalf("transition = (%v, %v)", ok, err)
		}
		key, _, err := store.FindAPIKeyByID(ctx, created.ID)
		if err != nil {
			t.Fatalf("re-read key: %v", err)
		}
		if key.RevokedAt != nil {
			t.Error("FAILED(core_insert) must NOT revoke — PP-6 allows an operator retry that revives this key")
		}
	})

	t.Run("deadline revokes the key and fails the intent", func(t *testing.T) {
		uid := seedUser(t, store, "uuid-timeout-1", "timeout@example.com")
		// A deadline in the past: the reaper must pick it up on the next sweep.
		intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(-time.Minute))
		if err != nil {
			t.Fatalf("ensure intent: %v", err)
		}
		const raw = "sk_test_timeout"
		created, err := store.CreateAPIKey(ctx, apikey.Key{
			UserID: uid, Name: "timeout", Prefix: "sk_test", Suffix: "tail",
			Hash: apikey.Hash(raw), Source: "manual",
			ExpiresAt:            time.Now().UTC().Add(time.Hour),
			ProvisioningIntentID: intent.ID,
		})
		if err != nil {
			t.Fatalf("create key: %v", err)
		}
		closed, err := store.ExpireProvisioningIntents(ctx, time.Now().UTC(), 0)
		if err != nil {
			t.Fatalf("ExpireProvisioningIntents: %v", err)
		}
		var found bool
		for _, c := range closed {
			if c.ID == intent.ID {
				found = true
				if c.State != billingcontract.ProvisioningFailed {
					t.Errorf("timed-out intent state = %q, want FAILED", c.State)
				}
				if c.FailureReason != billingcontract.ReasonTimeout {
					t.Errorf("timed-out intent reason = %q, want timeout", c.FailureReason)
				}
			}
		}
		if !found {
			t.Fatalf("expired intent %q was not closed by the sweep", intent.ID)
		}
		key, _, err := store.FindAPIKeyByID(ctx, created.ID)
		if err != nil {
			t.Fatalf("re-read key: %v", err)
		}
		if key.RevokedAt == nil {
			t.Error("a timed-out intent must revoke its keys (PP-5: not silently left pending)")
		}
		// ATOMICITY. The revocation must happen inside the state transition,
		// not in a follow-up statement. A crash between two statements would
		// commit FAILED with the keys still live, and because the intent is no
		// longer live the next sweep never re-examines it — leaving a key that
		// answers 403 forever while reporting status "active".
		//
		// Asserted by driving the transition DIRECTLY (no sweep wrapper): if
		// the revoke lived in ExpireProvisioningIntents, this would not revoke.
		uid2 := seedUser(t, store, "uuid-timeout-2", "timeout2@example.com")
		intent2, err := store.EnsureLiveProvisioningIntent(ctx, uid2, time.Now().UTC().Add(-time.Minute))
		if err != nil {
			t.Fatalf("ensure second intent: %v", err)
		}
		created2, err := store.CreateAPIKey(ctx, apikey.Key{
			UserID: uid2, Name: "timeout-direct", Prefix: "sk_test", Suffix: "tail",
			Hash: apikey.Hash("sk_test_timeout_direct"), Source: "manual",
			ExpiresAt:            time.Now().UTC().Add(time.Hour),
			ProvisioningIntentID: intent2.ID,
		})
		if err != nil {
			t.Fatalf("create second key: %v", err)
		}
		req := orgprovisioning.Transition{
			ExpectedVersion: intent2.StateVersion,
			State:           billingcontract.ProvisioningFailed,
			Reason:          billingcontract.ReasonTimeout,
		}
		next := orgprovisioning.Merge(intent2, req, time.Now().UTC(), time.Time{})
		if _, ok, err := store.TransitionProvisioningIntent(ctx, intent2.ID, next, intent2.StateVersion); err != nil || !ok {
			t.Fatalf("direct timeout transition = (%v, %v)", ok, err)
		}
		direct, _, err := store.FindAPIKeyByID(ctx, created2.ID)
		if err != nil {
			t.Fatalf("re-read direct key: %v", err)
		}
		if direct.RevokedAt == nil {
			t.Error("FAILED(timeout) must revoke inside the transition, not in a separate statement the reaper adds")
		}
		// The refusal is now terminal rather than retryable.
		if _, ok, err := store.ValidateAPIKey(ctx, raw); ok || err == nil {
			t.Fatalf("timed-out key still resolves: ok=%v err=%v", ok, err)
		}
		// A second sweep is a no-op: the intent is no longer live.
		if again, err := store.ExpireProvisioningIntents(ctx, time.Now().UTC(), 0); err != nil {
			t.Fatalf("second sweep: %v", err)
		} else {
			for _, c := range again {
				if c.ID == intent.ID {
					t.Error("sweep re-closed an already-failed intent")
				}
			}
		}
	})
}

// TestUnboundAPIKeyCountsSplitLegacyFromPostCutover pins the two-counter shape
// of the migration-window check. One combined counter could not tell a benign
// rolling-deploy artefact (post-cutover, transient) from a closed population
// that is failing to shrink (legacy, PB-4) — it would go up for a harmless
// reason and stay up for a serious one.
func TestUnboundAPIKeyCountsSplitLegacyFromPostCutover(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-counts-1", "counts@example.com")

	cutover, err := store.LegacyBindingCutover(ctx)
	if err != nil {
		t.Fatalf("LegacyBindingCutover: %v", err)
	}
	if cutover.IsZero() {
		t.Fatal("migration 000015 must seed the binding-policy watermark row")
	}

	// A key created "before" the cutover is grandfathered. Backdating the row
	// is the only way to simulate it: in a real database these are the rows
	// that already existed when the migration ran.
	legacyID := seedBoundKey(t, store, uid, 0, "", "sk_test_legacy_count")
	if _, err := store.db.ExecContext(ctx,
		`UPDATE api_keys SET created_at = $2 WHERE id::text = $1`, legacyID, cutover.Add(-time.Hour)); err != nil {
		t.Fatalf("backdate legacy key: %v", err)
	}
	// A key created after the cutover with no binding is the bug/deploy-window
	// case.
	seedBoundKey(t, store, uid, 0, "", "sk_test_post_cutover_count")

	legacy, post, err := store.UnboundAPIKeyCounts(ctx)
	if err != nil {
		t.Fatalf("UnboundAPIKeyCounts: %v", err)
	}
	if legacy != 1 {
		t.Errorf("legacy unbound count = %d, want 1", legacy)
	}
	if post != 1 {
		t.Errorf("post-cutover unbound count = %d, want 1", post)
	}

	// A pending_org key is NOT counted in either bucket: PB-12 keeps it
	// distinct from legacy_unbound, and counting it would make the migration
	// backlog look like it was growing every time somebody created a first key.
	intent, err := store.EnsureLiveProvisioningIntent(ctx, uid, time.Now().UTC().Add(15*time.Minute))
	if err != nil {
		t.Fatalf("ensure intent: %v", err)
	}
	if _, err := store.CreateAPIKey(ctx, apikey.Key{
		UserID: uid, Name: "pending-count", Prefix: "sk_test", Suffix: "tail",
		Hash: apikey.Hash("sk_test_pending_count"), Source: "manual",
		ExpiresAt:            time.Now().UTC().Add(time.Hour),
		ProvisioningIntentID: intent.ID,
	}); err != nil {
		t.Fatalf("create pending key: %v", err)
	}
	legacyAfter, postAfter, err := store.UnboundAPIKeyCounts(ctx)
	if err != nil {
		t.Fatalf("UnboundAPIKeyCounts after pending: %v", err)
	}
	if legacyAfter != legacy || postAfter != post {
		t.Errorf("a pending_org key moved the unbound counts: (%d,%d) -> (%d,%d)",
			legacy, post, legacyAfter, postAfter)
	}
}
