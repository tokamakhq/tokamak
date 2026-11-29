package postgres

import (
	"context"
	"strconv"
	"testing"
	"time"

	"tokamak/auth/internal/domain/apikey"
)

// TestPersonalKeyDerivesFirstTeamWhenNoneChosen covers the read-side
// attribution for keys minted without a default_team_id: the identity carries
// the owner's lowest-numbered team in the key's OWN organization, chosen fresh
// on every authentication and never written to api_keys. The contract is the
// mirror image of the explicit path — an explicit team refuses the key when its
// grant disappears; a derived team simply moves or goes away, because nothing
// was ever promised.
func TestPersonalKeyDerivesFirstTeamWhenNoneChosen(t *testing.T) {
	s := openTestStore(t)
	c := context.Background()

	owner := mustUser(t, s, "derived-team-owner", "derived-team-owner@example.invalid")
	member := mustUser(t, s, "derived-team-member", "derived-team-member@example.invalid")
	for _, org := range []OrgMirror{
		{ID: 910, PublicID: "org_0000000000000910", Slug: "derive-a", Name: "A"},
		{ID: 911, PublicID: "org_0000000000000911", Slug: "derive-b", Name: "B"},
	} {
		if err := s.SyncOrganizationMirror(c, org); err != nil {
			t.Fatal(err)
		}
		for _, userID := range []int64{owner.ID, member.ID} {
			if err := s.SyncMembershipMirror(c, org.ID, userID, "member"); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Two teams in org 910 (31 sorts after 30) and one in org 911.
	for _, team := range []struct{ id, org int64 }{{30, 910}, {31, 910}, {40, 911}} {
		if err := s.SyncTeamOwner(c, team.id, owner.ID, team.org); err != nil {
			t.Fatal(err)
		}
		if err := s.SyncTeamMember(c, team.id, member.ID, team.org, "member"); err != nil {
			t.Fatal(err)
		}
	}

	secret := "sk_test_derived_team_fixture"
	key := apikey.Key{UserID: member.ID, OrganizationID: 910, Name: "Unpinned", Prefix: "sk_test", Suffix: "ture",
		Hash: apikey.Hash(secret), Kind: apikey.KindInference, Source: apikey.SourceManual,
		ExpiresAt: time.Now().Add(time.Hour), BillingSubjectID: "org_0000000000000910"}
	created, err := s.CreateAPIKey(c, key)
	if err != nil {
		t.Fatal(err)
	}
	if created.DefaultTeamID != 0 {
		t.Fatalf("derivation must not be persisted on the key: default_team_id=%d", created.DefaultTeamID)
	}
	// Backdated behind rbac_meta.team_derivation_cutoff, because derivation is
	// for keys that PREDATE the team question. A key minted today was asked and
	// its NULL is an answer — see
	// TestDerivationRespectsAnExplicitDeclineAfterTheCutoff.
	if _, err := s.db.ExecContext(c,
		`UPDATE api_keys SET created_at = (SELECT team_derivation_cutoff FROM rbac_meta WHERE id = 1) - interval '1 day'
		 WHERE hash = $1`, apikey.Hash(secret)); err != nil {
		t.Fatal(err)
	}

	validate := func(want int64, why string) {
		t.Helper()
		identity, ok, err := s.ValidateAPIKey(c, secret)
		if err != nil || !ok {
			t.Fatalf("%s: ok=%v err=%v", why, ok, err)
		}
		if identity.TeamID != want || identity.OrganizationID != 910 {
			t.Fatalf("%s: team=%d org=%d, want team %d in org 910", why, identity.TeamID, identity.OrganizationID, want)
		}
		// The owner-facing listing must report the SAME team the claim will
		// carry — that is the whole point of attributed_team_id — while the
		// stored column stays NULL so nothing about derivation is frozen.
		listed := listedKey(t, s, member.ID, created.ID)
		if listed.AttributedTeamID != want || listed.DefaultTeamID != 0 {
			t.Fatalf("%s: listing reports attributed=%d default=%d, want attributed %d and no stored team",
				why, listed.AttributedTeamID, listed.DefaultTeamID, want)
		}
	}
	validate(30, "lowest team id in the key's org")

	// The key is pinned to org 910; the owner's active org must not pull team
	// 40 (org 911) into the derivation.
	if err := s.SetActiveOrganization(c, member.ID, 911); err != nil {
		t.Fatal(err)
	}
	validate(30, "active org switched away")

	// Losing the derived team moves attribution instead of refusing the key.
	if err := s.SyncTeamMemberRemoval(c, 30, member.ID); err != nil {
		t.Fatal(err)
	}
	validate(31, "first team removed")
	if err := s.SyncTeamMemberRemoval(c, 31, member.ID); err != nil {
		t.Fatal(err)
	}
	validate(0, "no team left in the key's org")

	// Rejoining picks the derivation straight back up.
	if err := s.SyncTeamMember(c, 31, member.ID, 910, "member"); err != nil {
		t.Fatal(err)
	}
	validate(31, "rejoined a team")

	// A stored grant persists in api_keys even when it no longer authorises
	// anything: an expired team grant must not be derived either.
	if _, err := s.db.ExecContext(c,
		`UPDATE rbac_assignments SET expires_at = now() - interval '1 minute'
		 WHERE principal_id = $1 AND scope_kind = 'team' AND scope_id = 31`, strconv.FormatInt(member.ID, 10)); err != nil {
		t.Fatal(err)
	}
	validate(0, "only an expired grant remains")
}

// TestExplicitDefaultTeamOutranksDerivation: a chosen team is honoured even
// when the owner's lowest-numbered team is a different one, and it keeps the
// explicit path's refusal semantics.
func TestExplicitDefaultTeamOutranksDerivation(t *testing.T) {
	s := openTestStore(t)
	c := context.Background()

	owner := mustUser(t, s, "explicit-team-owner", "explicit-team-owner@example.invalid")
	member := mustUser(t, s, "explicit-team-member", "explicit-team-member@example.invalid")
	org := OrgMirror{ID: 920, PublicID: "org_0000000000000920", Slug: "explicit", Name: "E"}
	if err := s.SyncOrganizationMirror(c, org); err != nil {
		t.Fatal(err)
	}
	for _, userID := range []int64{owner.ID, member.ID} {
		if err := s.SyncMembershipMirror(c, org.ID, userID, "member"); err != nil {
			t.Fatal(err)
		}
	}
	for _, teamID := range []int64{50, 51} {
		if err := s.SyncTeamOwner(c, teamID, owner.ID, 920); err != nil {
			t.Fatal(err)
		}
		if err := s.SyncTeamMember(c, teamID, member.ID, 920, "member"); err != nil {
			t.Fatal(err)
		}
	}
	secret := "sk_test_explicit_over_derived"
	created, err := s.CreateAPIKey(c, apikey.Key{UserID: member.ID, OrganizationID: 920, DefaultTeamID: 51, Name: "Pinned",
		Prefix: "sk_test", Suffix: "ived", Hash: apikey.Hash(secret), Kind: apikey.KindInference, Source: apikey.SourceManual,
		ExpiresAt: time.Now().Add(time.Hour), BillingSubjectID: "org_0000000000000920"})
	if err != nil {
		t.Fatal(err)
	}
	// The create response (INSERT ... RETURNING) and the listing both report
	// the explicit team as the attributed one, equal to default_team_id — the
	// shape the UI reads as "fixed at creation".
	if created.AttributedTeamID != 51 || created.DefaultTeamID != 51 {
		t.Fatalf("create reported attributed=%d default=%d, want 51/51", created.AttributedTeamID, created.DefaultTeamID)
	}
	if listed := listedKey(t, s, member.ID, created.ID); listed.AttributedTeamID != 51 {
		t.Fatalf("listing reported attributed team %d, want the explicit 51", listed.AttributedTeamID)
	}
	identity, ok, err := s.ValidateAPIKey(c, secret)
	if err != nil || !ok || identity.TeamID != 51 {
		t.Fatalf("explicit team lost to derivation: team=%d ok=%v err=%v", identity.TeamID, ok, err)
	}
}

// TestManagementKeyNeverDerivesATeam: derivation is limited to the keys that
// could have carried an explicit default_team_id (ck_api_keys_default_team),
// so a control-plane key stays unattributed however many teams its owner is on.
func TestManagementKeyNeverDerivesATeam(t *testing.T) {
	s := openTestStore(t)
	c := context.Background()

	owner := mustUser(t, s, "mgmt-team-owner", "mgmt-team-owner@example.invalid")
	org := OrgMirror{ID: 930, PublicID: "org_0000000000000930", Slug: "mgmt", Name: "M"}
	if err := s.SyncOrganizationMirror(c, org); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncMembershipMirror(c, org.ID, owner.ID, "member"); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncTeamOwner(c, 60, owner.ID, 930); err != nil {
		t.Fatal(err)
	}
	secret := "sk_test_management_no_team"
	if _, err := s.CreateAPIKey(c, apikey.Key{UserID: owner.ID, OrganizationID: 930, Name: "Console",
		Prefix: "sk_test", Suffix: "team", Hash: apikey.Hash(secret), Kind: apikey.KindManagement, Source: apikey.SourceManual,
		ExpiresAt: time.Now().Add(time.Hour), BillingSubjectID: "org_0000000000000930"}); err != nil {
		t.Fatal(err)
	}
	identity, ok, err := s.ValidateAPIKey(c, secret)
	if err != nil || !ok {
		t.Fatalf("management key refused: ok=%v err=%v", ok, err)
	}
	if identity.TeamID != 0 {
		t.Fatalf("management key derived team %d", identity.TeamID)
	}
}

// TestDerivationRespectsAnExplicitDeclineAfterTheCutoff: every creation path now
// ASKS for a team and "no team attribution" is one of the answers, so on a key
// minted after rbac_meta.team_derivation_cutoff a NULL default_team_id records a
// decision rather than a gap. Deriving anyway would override it — and because
// the team travels into the delegation claim and core selects team rate-limit
// buckets and shared budgets from it, the decline is about enforcement, not only
// reporting.
func TestDerivationRespectsAnExplicitDeclineAfterTheCutoff(t *testing.T) {
	s := openTestStore(t)
	c := context.Background()

	owner := mustUser(t, s, "cutoff-owner", "cutoff-owner@example.invalid")
	member := mustUser(t, s, "cutoff-member", "cutoff-member@example.invalid")
	org := OrgMirror{ID: 940, PublicID: "org_0000000000000940", Slug: "cutoff", Name: "C"}
	if err := s.SyncOrganizationMirror(c, org); err != nil {
		t.Fatal(err)
	}
	for _, userID := range []int64{owner.ID, member.ID} {
		if err := s.SyncMembershipMirror(c, org.ID, userID, "member"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SyncTeamOwner(c, 70, owner.ID, 940); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncTeamMember(c, 70, member.ID, 940, "member"); err != nil {
		t.Fatal(err)
	}

	mint := func(secret, suffix string) {
		t.Helper()
		if _, err := s.CreateAPIKey(c, apikey.Key{UserID: member.ID, OrganizationID: 940, Name: secret,
			Prefix: "sk_test", Suffix: suffix, Hash: apikey.Hash(secret), Kind: apikey.KindInference,
			Source: apikey.SourceManual, ExpiresAt: time.Now().Add(time.Hour),
			BillingSubjectID: "org_0000000000000940"}); err != nil {
			t.Fatal(err)
		}
	}
	teamOf := func(secret string) int64 {
		t.Helper()
		identity, ok, err := s.ValidateAPIKey(c, secret)
		if err != nil || !ok {
			t.Fatalf("validate %s: ok=%v err=%v", secret, ok, err)
		}
		return identity.TeamID
	}

	// A key minted now is "after the cutoff" — the migration stamped it when it
	// ran, which is before this test created anything.
	mint("sk_test_after_cutoff", "tarc")
	if got := teamOf("sk_test_after_cutoff"); got != 0 {
		t.Fatalf("a post-cutoff key derived team %d; declining a team must stick", got)
	}
	attributedOf := func(secret string) int64 {
		t.Helper()
		keys, err := s.ListAPIKeys(c, member.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			if k.Hash == apikey.Hash(secret) {
				return k.AttributedTeamID
			}
		}
		t.Fatalf("%s not listed", secret)
		return 0
	}
	if got := attributedOf("sk_test_after_cutoff"); got != 0 {
		t.Fatalf("listing attributed a declined key to team %d", got)
	}

	// The same key, backdated to before the cutoff: it could not have been
	// asked, so it derives.
	mint("sk_test_before_cutoff", "tbrc")
	if _, err := s.db.ExecContext(c,
		`UPDATE api_keys SET created_at = (SELECT team_derivation_cutoff FROM rbac_meta WHERE id = 1) - interval '1 day'
		 WHERE hash = $1`, apikey.Hash("sk_test_before_cutoff")); err != nil {
		t.Fatal(err)
	}
	if got := teamOf("sk_test_before_cutoff"); got != 70 {
		t.Fatalf("a pre-cutoff key derived team %d, want 70", got)
	}
	if got := attributedOf("sk_test_before_cutoff"); got != 70 {
		t.Fatalf("listing reported attributed team %d for a derived key, want 70", got)
	}

	// No cutoff recorded is the world before the attribution cutoff: derive for everything.
	if _, err := s.db.ExecContext(c, `UPDATE rbac_meta SET team_derivation_cutoff = NULL WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if got := teamOf("sk_test_after_cutoff"); got != 70 {
		t.Fatalf("with no cutoff recorded the post-cutoff key derived %d, want 70", got)
	}
	if got := attributedOf("sk_test_after_cutoff"); got != 70 {
		t.Fatalf("with no cutoff recorded the listing reported %d, want 70", got)
	}
}

// listedKey returns the owner's view of one key through ListAPIKeys — the
// projection the /auth/api-keys handlers serve.
func listedKey(t *testing.T, s *Store, userID int64, keyID string) apikey.Key {
	t.Helper()
	keys, err := s.ListAPIKeys(context.Background(), userID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if k.ID == keyID {
			return k
		}
	}
	t.Fatalf("key %s not listed for user %d", keyID, userID)
	return apikey.Key{}
}
