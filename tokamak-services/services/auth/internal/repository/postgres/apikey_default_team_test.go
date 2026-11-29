package postgres

import (
	"context"
	"errors"
	"testing"
	"time"
	"tokamak/auth/internal/domain/apikey"
)

func TestPersonalDefaultTeamKeyLifecycle(t *testing.T) {
	s := openTestStore(t)
	c := context.Background()
	var validated bool
	if err := s.db.QueryRowContext(c, `SELECT convalidated FROM pg_constraint WHERE conrelid='api_keys'::regclass AND conname='ck_api_keys_default_team'`).Scan(&validated); err != nil || validated {
		t.Fatalf("hot-table constraint must defer scanning historical rows: validated=%v err=%v", validated, err)
	}
	var conditional bool
	if err := s.db.QueryRowContext(c, `SELECT tgqual IS NOT NULL FROM pg_trigger WHERE tgrelid='api_keys'::regclass AND tgname='trg_api_keys_default_team_immutable'`).Scan(&conditional); err != nil || !conditional {
		t.Fatalf("last_used_at updates must bypass the immutability function: conditional=%v err=%v", conditional, err)
	}
	owner := mustUser(t, s, "team-key-owner", "team-key-owner@example.invalid")
	member := mustUser(t, s, "team-key-member", "team-key-member@example.invalid")
	for _, org := range []OrgMirror{{ID: 900, PublicID: "org_0000000000000900", Slug: "key-a", Name: "A"}, {ID: 901, PublicID: "org_0000000000000901", Slug: "key-b", Name: "B"}} {
		if err := s.SyncOrganizationMirror(c, org); err != nil {
			t.Fatal(err)
		}
		for _, userID := range []int64{owner.ID, member.ID} {
			if err := s.SyncMembershipMirror(c, org.ID, userID, "member"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.SyncTeamOwner(c, 20, owner.ID, 900); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncTeamMember(c, 20, member.ID, 900, "member"); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncTeamOwner(c, 21, owner.ID, 901); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncTeamMember(c, 21, member.ID, 901, "member"); err != nil {
		t.Fatal(err)
	}
	secret := "sk_test_default_team_fixture"
	key := apikey.Key{UserID: member.ID, OrganizationID: 900, DefaultTeamID: 20, Name: "Research", Prefix: "sk_test", Suffix: "ture", Hash: apikey.Hash(secret), Kind: apikey.KindInference, Source: apikey.SourceManual, ExpiresAt: time.Now().Add(time.Hour), BillingSubjectID: "org_0000000000000900"}
	created, err := s.CreateAPIKey(c, key)
	if err != nil {
		t.Fatal(err)
	}
	if created.DefaultTeamID != 20 || created.UserID != member.ID {
		t.Fatal("personal attribution lost its owner or team")
	}
	if err := s.SetActiveOrganization(c, member.ID, 901); err != nil {
		t.Fatal(err)
	}
	identity, ok, err := s.ValidateAPIKey(c, secret)
	if err != nil || !ok || identity.TeamID != 20 || identity.OrganizationID != 900 || identity.BillingSubjectID != "org_0000000000000900" {
		t.Fatalf("fixed team/payer lost: ok=%v err=%v", ok, err)
	}
	for _, teamID := range []int64{21, 999} {
		invalid := key
		invalid.DefaultTeamID = teamID
		invalid.Hash = "invalid-team-key"
		if _, err := s.CreateAPIKey(c, invalid); !errors.Is(err, apikey.ErrDefaultTeamUnavailable) {
			t.Fatalf("foreign/nonmember team %d accepted: %v", teamID, err)
		}
	}
	if _, err := s.db.ExecContext(c, `UPDATE api_keys SET default_team_id = NULL WHERE id=$1`, created.ID); err == nil {
		t.Fatal("team attribution cleared")
	}
	if _, err := s.db.ExecContext(c, `UPDATE api_keys SET default_team_id = 21 WHERE id=$1`, created.ID); err == nil {
		t.Fatal("team attribution moved")
	}
	if err := s.SyncTeamMemberRemoval(c, 20, member.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ValidateAPIKey(c, secret); ok || !errors.Is(err, apikey.ErrDefaultTeamUnavailable) {
		t.Fatalf("removed member used team key: %v", err)
	}
	if err := s.SyncTeamMember(c, 20, member.ID, 900, "member"); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeScopeAssignments(c, "team", 20); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ValidateAPIKey(c, secret); ok || !errors.Is(err, apikey.ErrDefaultTeamUnavailable) {
		t.Fatal("deleted team key authenticated")
	}
	// Refused attribution must never prevent revocation.
	if err := s.RevokeAPIKey(c, created.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ValidateAPIKey(c, secret); ok || !errors.Is(err, ErrIdentityNotFound) {
		t.Fatal("revoked key authenticated")
	}
}
