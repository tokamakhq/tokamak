package organization

import (
	"context"
	"strings"
	"testing"
)

// TestPersonalOrgSlugRequiresExactlyTheUUIDsHexDigits pins the slug the mint
// can emit to the shape IsPersonalOrgSlug and the schema backfill recognise.
//
// intentIDShape is a character-set check over 32–40 characters, so on its own
// it admits an id that strips to 40 hex digits (dash-free, 40 long) or to 28
// (32 long with the UUID's four dashes). Either would have produced a
// `personal-…` slug that personalSlugShape rejects — an org the mint calls
// personal and the marker does not.
func TestPersonalOrgSlugRequiresExactlyTheUUIDsHexDigits(t *testing.T) {
	for _, bad := range []string{
		strings.Repeat("a", 40),                 // 40 hex, no dashes: passes the set check, too long
		"0f1e2d3c-4b5a-4968-8778-6655443322f",   // 32 chars incl. dashes: only 28 hex
		strings.Repeat("a", 33),                 // 33 hex
		"0f1e2d3c-4b5a-4968-8778-6655443322f1a", // 33 hex with dashes
	} {
		if slug, err := PersonalOrgSlug(bad); err == nil {
			t.Errorf("PersonalOrgSlug(%q) = %q; want a refusal — IsPersonalOrgSlug recognises it: %v",
				bad, slug, IsPersonalOrgSlug(slug))
		}
	}
	// The UUID with and without its dashes are the same id and the same slug.
	dashless := strings.ReplaceAll(testIntentID, "-", "")
	a, err := PersonalOrgSlug(testIntentID)
	if err != nil {
		t.Fatalf("PersonalOrgSlug(uuid): %v", err)
	}
	b, err := PersonalOrgSlug(dashless)
	if err != nil {
		t.Fatalf("PersonalOrgSlug(dashless uuid): %v", err)
	}
	if a != b || !IsPersonalOrgSlug(a) {
		t.Errorf("slugs %q / %q differ or are not recognised as personal", a, b)
	}
}

// TestAPlainMemberOfAnotherUsersPersonalOrgIsNotMadeItsOwner: the PP-4 owner
// lookup (layer 3) used to fall back to ANY personal org the user was a member
// of when they owned none, and step 3 reconciled onto it — granting the user
// RBAC OWNER and rewriting owner_id to them. A user invited as a plain member
// into somebody else's personal org therefore had their own first-key intent
// silently transfer ownership of their host's org to them.
//
// The oracle: user 42 gets a personal org of their OWN, and user 7's org keeps
// its owner and 42's plain membership.
func TestAPlainMemberOfAnotherUsersPersonalOrgIsNotMadeItsOwner(t *testing.T) {
	svc, store, _ := newTestService()
	const hostIntent = "33334444-5555-6666-7777-888899990000"
	ctx := context.Background()

	host, err := svc.EnsurePersonalOrganization(ctx, hostIntent, 7, 0)
	if err != nil {
		t.Fatalf("seed host org: %v", err)
	}
	if host.OwnerID == nil || *host.OwnerID != 7 {
		t.Fatalf("host org owner_id = %v, want 7; the fixture does not test what it claims", host.OwnerID)
	}
	// User 42 was invited into user 7's personal org as an ordinary member.
	store.members[mkey(host.ID, 42)] = &Member{OrganizationID: host.ID, UserID: 42, Role: RoleMember}

	got, err := svc.EnsurePersonalOrganization(ctx, testIntentID, 42, 0)
	if err != nil {
		t.Fatalf("EnsurePersonalOrganization for the invited member: %v", err)
	}
	if got.ID == host.ID {
		t.Fatalf("the invited member's intent resolved to their HOST'S personal org %d; membership is not ownership", host.ID)
	}
	if got.OwnerID == nil || *got.OwnerID != 42 {
		t.Errorf("the member's own personal org has owner_id %v, want 42", got.OwnerID)
	}
	if hostNow := store.orgs[host.ID]; hostNow.OwnerID == nil || *hostNow.OwnerID != 7 {
		t.Errorf("host org owner_id = %v after the member's intent, want 7 — ownership was transferred", hostNow.OwnerID)
	}
	if m := store.members[mkey(host.ID, 42)]; m == nil || m.Role != RoleMember {
		t.Errorf("user 42's membership of the host org = %+v, want an unchanged plain member", m)
	}
	if len(store.orgs) != 2 {
		t.Errorf("store holds %d orgs, want the host's and the member's own", len(store.orgs))
	}
}

// TestKnownOrgIDMustNotAdoptAPersonalOrgTheUserIsMerelyAMemberOf is the
// knownOrgID face of the same hole. assertNamedOrgBelongsToThisHandshake asks
// "is this the user's own personal org" through the same lookup, so the member
// fallback let a corrupted intent naming the host's org pass the binding check.
func TestKnownOrgIDMustNotAdoptAPersonalOrgTheUserIsMerelyAMemberOf(t *testing.T) {
	svc, store, sync := newTestService()
	const hostIntent = "33334444-5555-6666-7777-888899990000"
	ctx := context.Background()

	host, err := svc.EnsurePersonalOrganization(ctx, hostIntent, 7, 0)
	if err != nil {
		t.Fatalf("seed host org: %v", err)
	}
	store.members[mkey(host.ID, 42)] = &Member{OrganizationID: host.ID, UserID: 42, Role: RoleMember}
	grantsBefore := sync.members

	got, err := svc.EnsurePersonalOrganization(ctx, testIntentID, 42, host.ID)
	if err == nil {
		t.Fatal("a corrupted intent naming the host's personal org was accepted because the user is a member of it")
	}
	if got != nil {
		t.Errorf("returned org %+v, want nil", got)
	}
	if hostNow := store.orgs[host.ID]; hostNow.OwnerID == nil || *hostNow.OwnerID != 7 {
		t.Errorf("host org owner_id = %v, want 7", hostNow.OwnerID)
	}
	if m := store.members[mkey(host.ID, 42)]; m == nil || m.Role != RoleMember {
		t.Errorf("user 42's membership of the host org = %+v, want an unchanged plain member", m)
	}
	if sync.members != grantsBefore {
		t.Errorf("an RBAC role was mirrored for the host's org (%d grants, want %d)", sync.members, grantsBefore)
	}
	if len(store.orgs) != 1 {
		t.Errorf("store holds %d orgs, want 1 — the guard must refuse, not fall through into minting", len(store.orgs))
	}
}
