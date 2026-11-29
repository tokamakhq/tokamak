package postgres

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"tokamak/auth/internal/domain/apikey"
)

// A disabled membership is no membership, enforced at
// the point of use, with the membership row locked first by every writer.
// Real Postgres (TOKAMAK_AUTH_TEST_DB_DSN).

func keyDisabledAt(t *testing.T, s *Store, id string) time.Time {
	t.Helper()
	var at time.Time
	if err := s.db.QueryRowContext(ctx(), `SELECT disabled_at FROM api_keys WHERE id::text = $1`, id).Scan(&at); err != nil {
		t.Fatalf("key disabled_at: %v", err)
	}
	return at
}

// Item 1: a key its owner switched off before the org disabled them cannot be
// switched back on while the membership is disabled (the refusal keeps the
// key's instant and NULL reason), and a user-owned key bound to that org
// never validates while the membership is disabled, whatever its own state.
// The personal-org key is untouched; after the membership is re-enabled the
// owner can switch the key back on and it works.
func TestOwnerReEnabledKeyStaysRefusedWhileMembershipDisabled(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	before := keyDisabledAt(t, s, f.keyEarlyID)
	if err := s.SyncMembershipState(ctx(), f.orgID, f.member, true); err != nil {
		t.Fatalf("disable: %v", err)
	}

	_, ok, err := s.SetAPIKeyDisabled(ctx(), f.keyEarlyID, false)
	if !errors.Is(err, apikey.ErrDisabledByOrganization) || ok {
		t.Fatalf("owner re-enable while the membership is disabled: ok=%v err=%v, want ErrDisabledByOrganization", ok, err)
	}
	if disabled, reason := keyState(t, s, f.keyEarlyID); !disabled || reason != "" {
		t.Fatalf("refused re-enable changed the key: disabled=%v reason=%q", disabled, reason)
	}
	if got := keyDisabledAt(t, s, f.keyEarlyID); !got.Equal(before) {
		t.Fatalf("refused re-enable moved disabled_at from %s to %s", before, got)
	}
	if keyWorks(t, s, f.keyEarly) {
		t.Fatal("the owner-disabled key validates while the membership is disabled")
	}

	// Point of use: the key row switched on behind the store's back (a
	// race, an old writer) still does not validate.
	if _, err := s.db.ExecContext(ctx(), `UPDATE api_keys SET disabled_at = NULL, disabled_reason = NULL WHERE id::text = $1`, f.keyEarlyID); err != nil {
		t.Fatal(err)
	}
	if keyWorks(t, s, f.keyEarly) {
		t.Fatal("a live key bound to an org where its owner's membership is disabled validates")
	}
	if !keyWorks(t, s, f.keyOwn) {
		t.Fatal("the personal-org key stopped working")
	}
	if _, err := s.db.ExecContext(ctx(), `UPDATE api_keys SET disabled_at = $2 WHERE id::text = $1`, f.keyEarlyID, before); err != nil {
		t.Fatal(err)
	}

	if err := s.SyncMembershipState(ctx(), f.orgID, f.member, false); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if keyWorks(t, s, f.keyEarly) {
		t.Fatal("membership re-enable turned on a key its owner had switched off")
	}
	if _, ok, err := s.SetAPIKeyDisabled(ctx(), f.keyEarlyID, false); err != nil || !ok {
		t.Fatalf("owner re-enable after the membership re-enable: ok=%v err=%v", ok, err)
	}
	if !keyWorks(t, s, f.keyEarly) {
		t.Fatal("the owner's key does not work after both re-enables")
	}
}

// Item 1, concurrency: a membership disable that has written but not
// committed when the owner re-enables a key. The re-enable waits on the
// membership row and, once the disable commits, refuses. Without the lock it
// read the old enabled row and switched the key on.
func TestKeyEnableWaitsForAConcurrentMembershipDisable(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	blocker, pid := beginBlocker(t, s)
	if _, err := blocker.ExecContext(ctx(), `
UPDATE memberships SET disabled_at = now(), status = 'disabled', updated_at = now()
WHERE organization_id = $1 AND user_id = $2`, f.orgID, f.member); err != nil {
		t.Fatal(err)
	}
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, _, err := s.SetAPIKeyDisabled(c, f.keyEarlyID, false); done <- err }()
	waitBlockedBy(t, s, pid, 1)
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("key enable did not finish within 30 s")
	}
	if !errors.Is(err, apikey.ErrDisabledByOrganization) {
		t.Fatalf("key enable racing a membership disable: err = %v, want ErrDisabledByOrganization", err)
	}
	if disabled, _ := keyState(t, s, f.keyEarlyID); !disabled {
		t.Fatal("the key was switched on under a disabled membership")
	}
}

func grantTeamRoleNoOrg(t *testing.T, s *Store, userID, teamID int64, role string) {
	t.Helper()
	roleID, err := s.systemRoleID(ctx(), "team", role)
	if err != nil {
		t.Fatalf("team %s role: %v", role, err)
	}
	if _, err := s.db.ExecContext(ctx(), `
INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, scope_id)
VALUES ($1, 'user', $2, $3, 'team', $4)`, newRBACPublicID("rba"), strconv.FormatInt(userID, 10), roleID, teamID); err != nil {
		t.Fatalf("grant team %s: %v", role, err)
	}
}

// Item 2: historical team grants without organization_id, both grants of a
// two-person team. The state fact carries core's team ids; auth fills the
// column before the owner floor and the RBAC filter read it. Team 95: the
// member is its only owner → the disable is refused. Team 96: the member is
// an admin → after the disable they resolve no team permission there.
func TestStateFactReconcilesTeamGrantsWithoutOrganization(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	const ownedTeam, adminTeam int64 = 95, 96
	grantTeamRoleNoOrg(t, s, f.member, ownedTeam, "owner")
	grantTeamRoleNoOrg(t, s, f.owner, ownedTeam, "admin")
	grantTeamRoleNoOrg(t, s, f.owner, adminTeam, "owner")
	grantTeamRoleNoOrg(t, s, f.member, adminTeam, "admin")
	teams := []int64{f.teamID, ownedTeam, adminTeam}

	if err := s.SyncMembershipState(ctx(), f.orgID, f.member, true, teams...); !errors.Is(err, ErrMembershipLastTeamOwner) {
		t.Fatalf("disable of a team's only owner (grants without org): err = %v, want ErrMembershipLastTeamOwner", err)
	}
	if _, _, disabled := membershipRow(t, s, f.orgID, f.member); disabled {
		t.Fatal("the refused disable disabled the membership")
	}

	// Hand team 95 to the owner (core's transfer), then the disable goes
	// through and the admin grant on team 96 stops resolving.
	if err := s.TransferOwnershipInOrg(ctx(), "team", ownedTeam, f.orgID, f.member, f.owner, f.owner); err != nil {
		t.Fatalf("transfer team 95: %v", err)
	}
	adminScope := scopeKey("team", adminTeam)
	if !hasPermissionAt(t, s, f.member, adminScope, "team.view") {
		t.Fatal("fixture: the member holds team.view on team 96")
	}
	if err := s.SyncMembershipState(ctx(), f.orgID, f.member, true, teams...); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if hasPermissionAt(t, s, f.member, adminScope, "team.view") {
		t.Fatal("a member disabled in the org resolves team.view on a team grant that had no organization_id")
	}
	for p, org := range assignmentOrgs(t, s, "team", adminTeam) {
		if !org.Valid || org.Int64 != f.orgID {
			t.Fatalf("team %d grant of %s has organization_id %v after the state fact, want %d", adminTeam, p, org, f.orgID)
		}
	}
}

// Item 3, disable first: a disable of the recipient that has written but not
// committed when a TEAM transfer starts. The transfer waits on the
// recipient's membership row in the team's organization and refuses.
func TestTeamTransferWaitsForAConcurrentDisableOfTheRecipient(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	blocker, pid := beginBlocker(t, s)
	if _, err := blocker.ExecContext(ctx(), `
UPDATE memberships SET disabled_at = now(), status = 'disabled', updated_at = now()
WHERE organization_id = $1 AND user_id = $2`, f.orgID, f.member); err != nil {
		t.Fatal(err)
	}
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- s.TransferOwnershipInOrg(c, "team", f.teamID, f.orgID, f.owner, f.member, f.owner)
	}()
	waitBlockedBy(t, s, pid, 1)
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("team transfer did not finish within 30 s")
	}
	if !errors.Is(err, ErrTransferToDisabledMember) {
		t.Fatalf("team transfer racing the recipient's disable: err = %v, want ErrTransferToDisabledMember", err)
	}
	if got := roleAtScope(t, s, f.owner, "team", f.teamID); got != "owner" {
		t.Fatalf("owner's team role after the refused transfer = %q", got)
	}
	if got := roleAtScope(t, s, f.member, "team", f.teamID); got != "admin" {
		t.Fatalf("recipient's team role after the refused transfer = %q", got)
	}
}

// Item 3, transfer first: a team transfer holding the recipient's membership
// row (parked on rbac_meta, which a blocker holds) when the recipient's
// disable starts. The disable waits for the transfer, then its owner floor
// sees the recipient as the team's only owner and refuses. Without the
// membership lock the disable passed the floor (the recipient owned nothing
// yet) and both committed: a disabled member owning the team.
func TestDisableWaitsForAConcurrentTeamTransferToTheMember(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	blocker, pid := beginBlocker(t, s)
	if _, err := blocker.ExecContext(ctx(), `SELECT 1 FROM rbac_meta WHERE id = 1 FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	transferDone := make(chan error, 1)
	go func() {
		transferDone <- s.TransferOwnershipInOrg(c, "team", f.teamID, f.orgID, f.owner, f.member, f.owner)
	}()
	waitBlockedBy(t, s, pid, 1)
	disableDone := make(chan error, 1)
	go func() { disableDone <- s.SyncMembershipState(c, f.orgID, f.member, true, f.teamID) }()
	waitBlockedBy(t, s, pid, 2)
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	for name, ch := range map[string]chan error{"transfer": transferDone, "disable": disableDone} {
		var err error
		select {
		case err = <-ch:
		case <-time.After(30 * time.Second):
			t.Fatalf("%s did not finish within 30 s", name)
		}
		switch name {
		case "transfer":
			if err != nil {
				t.Fatalf("transfer: %v", err)
			}
		case "disable":
			if !errors.Is(err, ErrMembershipLastTeamOwner) {
				t.Fatalf("disable of the new team owner: err = %v, want ErrMembershipLastTeamOwner", err)
			}
		}
	}
	if _, _, disabled := membershipRow(t, s, f.orgID, f.member); disabled {
		t.Fatal("the new team owner's membership was disabled")
	}
}
