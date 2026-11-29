package postgres

import (
	"context"
	"testing"
	"time"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/contract/agentattr"
)

func futureExpiry() time.Time { return time.Now().UTC().Add(time.Hour) }

// TestAgentClassificationRoundTripsThroughStoreAndCredential drives the agent classification
// end to end against a real Postgres: mint with an agent, the CAS edit, the
// revision audit written by trigger, and — the part that makes attribution
// request-time — the classification surfacing on ValidateAPIKey exactly as it
// stands for the NEXT request.
func TestAgentClassificationRoundTripsThroughStoreAndCredential(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-agent-owner", "agent-owner@example.com")
	orgID := seedOrgWithPublicID(t, store, "org_00000000000000a6", "Agents org")
	const subject = "org_00000000000000a6"

	// Mint with a custom agent: revision 1, identity derived from the label.
	typ, label, key := "custom", "Support assistant", agentattr.Identity(agentattr.TypeCustom, "Support assistant")
	minted, err := store.CreateAPIKey(ctx, apikey.Key{
		UserID: uid, OrganizationID: orgID, BillingSubjectID: subject,
		Name: "support", Prefix: "sk_test", Suffix: "tail", Hash: hashAPIKey("sk_test_agent_custom"),
		Source: apikey.SourceManual, Kind: apikey.KindInference,
		ExpiresAt: futureExpiry(), AgentType: typ, AgentLabel: label, AgentID: key,
	})
	if err != nil {
		t.Fatalf("mint with agent: %v", err)
	}
	if minted.AgentType != typ || minted.AgentLabel != label || minted.AgentID != key || minted.AgentRevision != 1 || minted.AgentAssignedAt == nil {
		t.Fatalf("minted key did not carry the classification: %+v", minted)
	}

	// A plain mint stays unassigned at revision 0 and writes no audit row.
	plain, err := store.CreateAPIKey(ctx, apikey.Key{
		UserID: uid, OrganizationID: orgID, BillingSubjectID: subject,
		Name: "plain", Prefix: "sk_test", Suffix: "tail", Hash: hashAPIKey("sk_test_agent_plain"),
		Source: apikey.SourceManual, Kind: apikey.KindInference, ExpiresAt: futureExpiry(),
	})
	if err != nil {
		t.Fatalf("plain mint: %v", err)
	}
	if plain.AgentType != "" || plain.AgentRevision != 0 || plain.AgentAssignedAt != nil {
		t.Fatalf("plain mint must be unassigned: %+v", plain)
	}

	// The credential path reports the live classification.
	identity, ok, err := store.ValidateAPIKey(ctx, "sk_test_agent_custom")
	if err != nil || !ok {
		t.Fatalf("validate: ok=%v err=%v", ok, err)
	}
	if identity.AgentType != typ || identity.AgentID != key || identity.AgentRevision != 1 {
		t.Fatalf("identity did not carry the classification: %+v", identity)
	}
	plainIdentity, ok, err := store.ValidateAPIKey(ctx, "sk_test_agent_plain")
	if err != nil || !ok || plainIdentity.AgentType != "" || plainIdentity.AgentID != "" || plainIdentity.AgentRevision != 0 {
		t.Fatalf("unassigned key must validate with no agent: ok=%v err=%v %+v", ok, err, plainIdentity)
	}

	// CAS edit: reassign to a built-in type at revision 1 → 2.
	updated, ok, err := store.SetAPIKeyAgent(ctx, minted.ID, 1, "codex", "", "codex", uid)
	if err != nil || !ok {
		t.Fatalf("set agent: ok=%v err=%v", ok, err)
	}
	if updated.AgentType != "codex" || updated.AgentLabel != "" || updated.AgentID != "codex" || updated.AgentRevision != 2 {
		t.Fatalf("reassignment not applied: %+v", updated)
	}
	if updated.BillingSubjectID != subject || updated.OrganizationID != orgID || updated.Kind != apikey.KindInference {
		t.Fatalf("classification edit touched binding or class: %+v", updated)
	}
	// The NEXT credential validation observes the new revision.
	identity, _, _ = store.ValidateAPIKey(ctx, "sk_test_agent_custom")
	if identity.AgentID != "codex" || identity.AgentRevision != 2 {
		t.Fatalf("credential path did not observe the reassignment: %+v", identity)
	}

	// A stale expectation matches nothing and writes nothing.
	if _, ok, err := store.SetAPIKeyAgent(ctx, minted.ID, 1, "opencode", "", "opencode", uid); err != nil || ok {
		t.Fatalf("stale CAS must not match: ok=%v err=%v", ok, err)
	}
	// Clearing → revision 3, unassigned.
	cleared, ok, err := store.SetAPIKeyAgent(ctx, minted.ID, 2, "", "", "", uid)
	if err != nil || !ok || cleared.AgentType != "" || cleared.AgentID != "" || cleared.AgentRevision != 3 {
		t.Fatalf("clear: ok=%v err=%v %+v", ok, err, cleared)
	}

	// The audit trail has one row per revision, append-only.
	var revisions int64
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM api_key_agent_revisions WHERE api_key_id = $1::uuid`, minted.ID).Scan(&revisions); err != nil {
		t.Fatal(err)
	}
	if revisions != 3 {
		t.Fatalf("expected 3 audit rows, got %d", revisions)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM api_key_agent_revisions WHERE api_key_id = $1::uuid`, minted.ID); err == nil {
		t.Fatal("the revision audit must be append-only")
	}

	// A revoked key is excluded from the write.
	if err := store.RevokeAPIKey(ctx, minted.ID, futureExpiry().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.SetAPIKeyAgent(ctx, minted.ID, 3, "codex", "", "codex", uid); err != nil || ok {
		t.Fatalf("revoked key must not be classified: ok=%v err=%v", ok, err)
	}

	// The shape CHECK refuses a direct write that bypasses the Go normaliser.
	if _, err := store.db.ExecContext(ctx, `UPDATE api_keys SET agent_type = 'custom', agent_key = 'custom:zz', agent_revision = agent_revision + 1 WHERE id = $1::uuid`, plain.ID); err == nil {
		t.Fatal("ck_api_keys_agent_shape must refuse a malformed classification")
	}
	// And a silent change without a revision bump is refused by trigger.
	if _, err := store.db.ExecContext(ctx, `UPDATE api_keys SET agent_type = 'codex', agent_key = 'codex' WHERE id = $1::uuid`, plain.ID); err == nil {
		t.Fatal("an assignment change without a new revision must be refused")
	}

	// The organization projection sees both keys; the historical view knows
	// the retired custom identity even though no key carries it any more.
	views, err := store.ListOrganizationAgentKeys(ctx, orgID)
	if err != nil || len(views) != 2 {
		t.Fatalf("org keys: %v %d", err, len(views))
	}
	own, err := store.ListUserAgentKeys(ctx, uid, orgID)
	if err != nil || len(own) != 2 {
		t.Fatalf("own keys: %v %d", err, len(own))
	}
	history, err := store.ListOrganizationAgentIdentities(ctx, orgID)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, h := range history {
		seen[h.AgentKey] = h.AgentLabel
	}
	if seen[key] != label || seen["codex"] != "" {
		t.Fatalf("historical identities = %+v", seen)
	}
}
