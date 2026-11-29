package postgres

import (
	"context"
	"testing"

	"tokamak/auth/internal/domain/identity"
)

// TestCatalogSeedMigration pins the RBAC catalog seed: a fresh auth schema must contain the full system catalog without
// any help from core. The counts asserted below are the CURRENT ones for this
// train (10 roles, 26 permissions, 58 grants) — measured, not derived. When a
// migration moves roles, permissions or grants, re-measure and update them.
func TestCatalogSeedMigration(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	counts := map[string]int{}
	for table, query := range map[string]string{
		"roles":  `SELECT COUNT(*) FROM rbac_role_definitions WHERE is_system AND organization_id IS NULL`,
		"perms":  `SELECT COUNT(*) FROM rbac_permission_catalog`,
		"grants": `SELECT COUNT(*) FROM rbac_role_grants`,
	} {
		var n int
		if err := store.db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		counts[table] = n
	}
	// 9 seeded ranks (owner/admin/member at platform, org and team) plus
	// billing_admin at org scope. manager is retired.
	// The agents permission adds no role: a team's agents are managed through team.admin.
	if counts["roles"] != 10 {
		t.Errorf("system roles = %d, want 10", counts["roles"])
	}
	// The fixed-role catalog contains 28 permissions and 62
	// grants, including org.providers.manage for owner and admin (bring your own
	// key) and org.agents.manage for owner and admin; the platform and organization
	// prompt template permissions are absent.
	if counts["perms"] != 28 {
		t.Errorf("permissions = %d, want 28", counts["perms"])
	}
	if counts["grants"] != 62 {
		t.Errorf("role grants = %d, want 62", counts["grants"])
	}

	// The seed must be resolvable by the primitives the store relies on.
	for _, scope := range []string{"platform", "org", "team"} {
		for _, role := range []string{"owner", "admin", "member"} {
			if _, err := store.systemRoleID(ctx, scope, role); err != nil {
				t.Errorf("system role %s/%s not resolvable: %v", scope, role, err)
			}
		}
	}
}

// TestEnsurePlatformOwnerByEmail pins the SYSTEM_ADMIN_EMAIL startup seed:
// allowlisted operators receive a durable platform/owner assignment in the
// authoritative store, idempotently, across duplicate user rows that share
// an email.
func TestEnsurePlatformOwnerByEmail(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	alice, err := store.UpsertUser(ctx, identity.ExternalIdentity{
		Provider: "test", Issuer: "test-idp", Subject: "alice",
		Email: "alice@example.com", Name: "Alice", Username: "alice",
	})
	if err != nil {
		t.Fatalf("upsert alice: %v", err)
	}
	// Duplicate account sharing the email (different subject) — the
	// pre-consolidation identity-sync era produced these; the seed must
	// cover every row so admin standing survives whichever the session hits.
	aliceDup, err := store.UpsertUser(ctx, identity.ExternalIdentity{
		Provider: "test", Issuer: "test-idp", Subject: "alice-duplicate",
		Email: "Alice@Example.com", Name: "Alice Dup", Username: "alice2",
	})
	if err != nil {
		t.Fatalf("upsert alice duplicate: %v", err)
	}

	granted, err := store.EnsurePlatformOwnerByEmail(ctx, "  ALICE@example.com ")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if granted != 2 {
		t.Fatalf("granted = %d, want 2 (both duplicate rows)", granted)
	}

	// Idempotent re-run: nothing new to grant.
	granted, err = store.EnsurePlatformOwnerByEmail(ctx, "alice@example.com")
	if err != nil {
		t.Fatalf("seed rerun: %v", err)
	}
	if granted != 0 {
		t.Fatalf("rerun granted = %d, want 0", granted)
	}

	for _, id := range []int64{alice.ID, aliceDup.ID} {
		isAdmin, err := store.IsPlatformAdmin(ctx, id)
		if err != nil {
			t.Fatalf("IsPlatformAdmin(%d): %v", id, err)
		}
		if !isAdmin {
			t.Errorf("user %d should be platform admin after seed", id)
		}
	}

	// Unknown email: no rows, no error — operator hasn't logged in yet.
	granted, err = store.EnsurePlatformOwnerByEmail(ctx, "nobody@example.com")
	if err != nil {
		t.Fatalf("seed unknown email: %v", err)
	}
	if granted != 0 {
		t.Fatalf("unknown email granted = %d, want 0", granted)
	}
}
