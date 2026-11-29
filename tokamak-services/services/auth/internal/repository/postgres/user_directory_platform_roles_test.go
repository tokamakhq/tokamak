package postgres

import (
	"context"
	"reflect"
	"strconv"
	"testing"

	"tokamak/auth/internal/domain/identity"
)

// The People list's Platform role filter and column read DIRECT,
// UNEXPIRED platform-scope assignments. An expired grant must not count, or
// the "Platform staff" filter would list someone whose standing has lapsed.
func TestPlatformRoleHoldersAndSummaries(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	mk := func(subject string) int64 {
		t.Helper()
		u, err := store.UpsertUser(ctx, identity.ExternalIdentity{
			Provider: "test", Issuer: "test-idp", Subject: subject,
			Email: subject + "@example.com", Name: subject, Username: subject,
		})
		if err != nil {
			t.Fatalf("upsert %s: %v", subject, err)
		}
		return u.ID
	}
	// UpsertUser grants the platform/member baseline to each new user.
	alice := mk("alice-pr")
	bob := mk("bob-pr")
	carol := mk("carol-pr")

	grant := func(userID int64, role, expiry string) {
		t.Helper()
		roleID, err := store.systemRoleID(ctx, "platform", role)
		if err != nil {
			t.Fatalf("role %s: %v", role, err)
		}
		if _, err := store.db.ExecContext(ctx, `
INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, expires_at)
VALUES ($1, 'user', $2, $3, 'platform', `+expiry+`)`,
			"asg_pr_"+role+"_"+strconv.FormatInt(userID, 10), strconv.FormatInt(userID, 10), roleID); err != nil {
			t.Fatalf("grant %s to %d: %v", role, userID, err)
		}
	}
	grant(alice, "admin", "NULL")
	grant(bob, "owner", "now() - interval '1 hour'") // lapsed
	if _, err := store.db.ExecContext(ctx,
		`DELETE FROM rbac_assignments WHERE principal_kind = 'user' AND principal_id = $1 AND scope_kind = 'platform'`,
		strconv.FormatInt(carol, 10)); err != nil {
		t.Fatalf("clear carol: %v", err)
	}

	staff, err := store.PlatformRoleHolders(ctx, []string{"owner", "admin"})
	if err != nil {
		t.Fatalf("PlatformRoleHolders(owner,admin): %v", err)
	}
	if got := staff[alice]; !reflect.DeepEqual(got, []string{"admin"}) {
		t.Fatalf("alice staff roles = %v, want [admin]", got)
	}
	if _, ok := staff[bob]; ok {
		t.Fatalf("bob's expired owner grant was reported: %v", staff[bob])
	}

	everyone, err := store.PlatformRoleHolders(ctx, nil)
	if err != nil {
		t.Fatalf("PlatformRoleHolders(any): %v", err)
	}
	if got := everyone[alice]; !reflect.DeepEqual(got, []string{"admin", "member"}) {
		t.Fatalf("alice roles = %v, want [admin member]", got)
	}
	if got := everyone[bob]; !reflect.DeepEqual(got, []string{"member"}) {
		t.Fatalf("bob roles = %v, want [member] (owner expired)", got)
	}
	if _, ok := everyone[carol]; ok {
		t.Fatalf("carol holds no platform role but was reported: %v", everyone[carol])
	}

	sums, err := store.DirectorySummaries(ctx, []int64{alice, bob, carol})
	if err != nil {
		t.Fatalf("DirectorySummaries: %v", err)
	}
	if got := sums[alice].PlatformRoles; !reflect.DeepEqual(got, []string{"admin", "member"}) {
		t.Fatalf("alice summary roles = %v", got)
	}
	if got := sums[bob].PlatformRoles; !reflect.DeepEqual(got, []string{"member"}) {
		t.Fatalf("bob summary roles = %v (expired owner must not show)", got)
	}
	if got := sums[carol].PlatformRoles; len(got) != 0 {
		t.Fatalf("carol summary roles = %v, want none", got)
	}

	names, err := store.PlatformRoleNames(ctx)
	if err != nil {
		t.Fatalf("PlatformRoleNames: %v", err)
	}
	want := map[string]bool{"owner": true, "admin": true, "member": true}
	for _, n := range names {
		delete(want, n)
	}
	if len(want) != 0 {
		t.Fatalf("platform role catalog %v is missing %v", names, want)
	}
}

// A service principal's id is TEXT and non-numeric. Holding a platform role
// must not break the holders read (the join must compare
// u.id::text = a.principal_id, never cast principal_id to bigint), and the
// principal is not a user, so it is never reported.
func TestPlatformRoleHoldersWithANonNumericServicePrincipal(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	u, err := store.UpsertUser(ctx, identity.ExternalIdentity{
		Provider: "test", Issuer: "test-idp", Subject: "dana-pr",
		Email: "dana-pr@example.com", Name: "dana-pr", Username: "dana-pr",
	})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	for _, role := range []string{"admin", "owner"} {
		roleID, err := store.systemRoleID(ctx, "platform", role)
		if err != nil {
			t.Fatalf("role %s: %v", role, err)
		}
		for _, kind := range []string{"service", "api_key"} {
			if _, err := store.db.ExecContext(ctx, `
INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind)
VALUES ($1, $2, $3, $4, 'platform')`,
				"asg_pr_svc_"+kind+"_"+role, kind, "svc-"+kind+"-runner", roleID); err != nil {
				t.Fatalf("grant %s to the %s principal: %v", role, kind, err)
			}
		}
	}
	for _, roles := range [][]string{{"owner", "admin"}, nil} {
		holders, err := store.PlatformRoleHolders(ctx, roles)
		if err != nil {
			t.Fatalf("PlatformRoleHolders(%v) with a non-numeric principal: %v", roles, err)
		}
		if got := holders[u.ID]; roles == nil && !reflect.DeepEqual(got, []string{"member"}) {
			t.Fatalf("dana roles = %v, want [member]", got)
		}
		if len(holders) == 0 && roles == nil {
			t.Fatal("no holders reported")
		}
	}
}
