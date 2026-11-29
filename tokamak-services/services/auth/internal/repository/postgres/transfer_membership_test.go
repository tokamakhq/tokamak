package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"testing"
	"time"

	"tokamak/auth/internal/domain/rbac"
)

// Ownership transfer and per-organization disable.
// Needs a real Postgres (TOKAMAK_AUTH_TEST_DB_DSN).

func assignmentOrgs(t *testing.T, s *Store, scopeKind string, scopeID int64) map[string]sql.NullInt64 {
	t.Helper()
	rows, err := s.db.QueryContext(ctx(), `
SELECT principal_id, organization_id FROM rbac_assignments
WHERE scope_kind = $1 AND scope_id = $2`, scopeKind, scopeID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]sql.NullInt64{}
	for rows.Next() {
		var p string
		var org sql.NullInt64
		if err := rows.Scan(&p, &org); err != nil {
			t.Fatal(err)
		}
		out[p] = org
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// Item 1: a team ownership transfer keeps the team's organization on both
// replacement grants, so the disable owner floor still protects the new owner
// and a disabled former owner resolves no team permission. Also covers a
// legacy incumbent grant without the id (taken from another grant on the team).
func TestTeamTransferKeepsTheOrganizationForDisable(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	const team, legacyTeam int64 = 90, 91
	former := mustUser(t, s, "acme-former", "former@example.com").ID
	if err := s.SyncMembershipMirror(ctx(), f.orgID, former, "member"); err != nil {
		t.Fatal(err)
	}
	grantTeamOwner(t, s, former, team, f.orgID)
	if err := s.TransferOwnership(ctx(), "team", team, former, f.member, f.owner); err != nil {
		t.Fatalf("transfer: %v", err)
	}
	for p, org := range assignmentOrgs(t, s, "team", team) {
		if !org.Valid || org.Int64 != f.orgID {
			t.Fatalf("team %d grant of %s has organization_id %v, want %d", team, p, org, f.orgID)
		}
	}

	// Floor: the new owner is the team's only healthy owner.
	if err := s.SyncMembershipState(ctx(), f.orgID, f.member, true); !errors.Is(err, ErrMembershipLastTeamOwner) {
		t.Fatalf("disable of the transferred team's only owner: err = %v, want ErrMembershipLastTeamOwner", err)
	}
	// The former owner (now team admin) disabled: no team permission left.
	teamScope := scopeKey("team", team)
	if !hasPermissionAt(t, s, former, teamScope, "team.view") {
		t.Fatal("fixture: the former owner holds team.view as team admin")
	}
	if err := s.SyncMembershipState(ctx(), f.orgID, former, true); err != nil {
		t.Fatalf("disable former owner: %v", err)
	}
	if hasPermissionAt(t, s, former, teamScope, "team.view") {
		t.Fatal("a member disabled in the org still resolves team.view on a transferred team grant")
	}

	// Legacy incumbent grant without organization_id.
	legacyOwner := mustUser(t, s, "acme-legacy", "legacy@example.com").ID
	if err := s.SyncMembershipMirror(ctx(), f.orgID, legacyOwner, "member"); err != nil {
		t.Fatal(err)
	}
	roleID, err := s.systemRoleID(ctx(), "team", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx(), `
INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, scope_id)
VALUES ($1, 'user', $2, $3, 'team', $4)`, newRBACPublicID("rba"), strconv.FormatInt(legacyOwner, 10), roleID, legacyTeam); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncTeamMember(ctx(), legacyTeam, f.owner, f.orgID, "member"); err != nil {
		t.Fatal(err)
	}
	// Without core's organization id the team's organization is unknown:
	// refused, nothing written.
	if err := s.TransferOwnership(ctx(), "team", legacyTeam, legacyOwner, f.owner, f.owner); !errors.Is(err, rbac.ErrInvalidScopeID) {
		t.Fatalf("legacy transfer without the organization: err = %v, want ErrInvalidScopeID", err)
	}
	if got := roleAtScope(t, s, legacyOwner, "team", legacyTeam); got != "owner" {
		t.Fatalf("refused legacy transfer changed the owner's role to %q", got)
	}
	// Core's id (the path core takes) is written on both grants.
	if err := s.TransferOwnershipInOrg(ctx(), "team", legacyTeam, f.orgID, legacyOwner, f.owner, f.owner); err != nil {
		t.Fatalf("legacy transfer: %v", err)
	}
	orgs := assignmentOrgs(t, s, "team", legacyTeam)
	for _, p := range []int64{legacyOwner, f.owner} {
		if org := orgs[strconv.FormatInt(p, 10)]; !org.Valid || org.Int64 != f.orgID {
			t.Fatalf("legacy team grant of %d has organization_id %v, want %d", p, org, f.orgID)
		}
	}
}

func membershipRow(t *testing.T, s *Store, orgID, userID int64) (role, status string, disabled bool) {
	t.Helper()
	if err := s.db.QueryRowContext(ctx(), `
SELECT role_name, status, disabled_at IS NOT NULL FROM memberships WHERE organization_id = $1 AND user_id = $2`,
		orgID, userID).Scan(&role, &status, &disabled); err != nil {
		t.Fatal(err)
	}
	return role, status, disabled
}

// Item 2: an org ownership transfer to a member disabled in that org is
// refused and changes nothing; to an enabled member it still works.
func TestOrgTransferToADisabledMemberIsRefused(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	if err := s.SyncMembershipState(ctx(), f.orgID, f.member, true); err != nil {
		t.Fatalf("disable: %v", err)
	}
	version := rbacVersion(t, s)
	err := s.TransferOwnership(ctx(), "org", f.orgID, f.owner, f.member, f.owner)
	if !errors.Is(err, ErrTransferToDisabledMember) {
		t.Fatalf("transfer to a disabled member: err = %v, want ErrTransferToDisabledMember", err)
	}
	if got := roleAtScope(t, s, f.owner, "org", f.orgID); got != "owner" {
		t.Fatalf("refused transfer changed the owner's role to %q", got)
	}
	if got := roleAtScope(t, s, f.member, "org", f.orgID); got != "admin" {
		t.Fatalf("refused transfer changed the recipient's role to %q", got)
	}
	if _, status, disabled := membershipRow(t, s, f.orgID, f.member); status != "disabled" || !disabled {
		t.Fatalf("refused transfer re-enabled the recipient: status=%q disabled=%v", status, disabled)
	}
	if rbacVersion(t, s) != version {
		t.Fatal("a refused transfer bumped the rbac version")
	}

	if err := s.SyncMembershipState(ctx(), f.orgID, f.member, false); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if err := s.TransferOwnership(ctx(), "org", f.orgID, f.owner, f.member, f.owner); err != nil {
		t.Fatalf("transfer to an enabled member: %v", err)
	}
	if roleAtScope(t, s, f.member, "org", f.orgID) != "owner" || roleAtScope(t, s, f.owner, "org", f.orgID) != "admin" {
		t.Fatal("transfer to an enabled member did not move ownership")
	}
	if role, status, _ := membershipRow(t, s, f.orgID, f.member); role != "owner" || status != "active" {
		t.Fatalf("new owner's membership = (%q, %q)", role, status)
	}
}

// Item 2: the transfer never writes 'active' over a disabled membership. An
// incumbent owner disabled in the org (another healthy owner exists) hands
// ownership over; their membership is demoted to admin and stays disabled.
func TestOrgTransferFromADisabledOwnerKeepsThemDisabled(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	second := mustUser(t, s, "acme-second-owner", "second-owner@example.com").ID
	if err := s.SyncMembershipMirror(ctx(), f.orgID, second, "owner"); err != nil {
		t.Fatal(err)
	}
	grantTeamOwner(t, s, second, f.teamID, f.orgID)
	if err := s.SyncMembershipState(ctx(), f.orgID, f.owner, true); err != nil {
		t.Fatalf("disable the first owner: %v", err)
	}
	if err := s.TransferOwnership(ctx(), "org", f.orgID, f.owner, f.member, second); err != nil {
		t.Fatalf("transfer from the disabled owner: %v", err)
	}
	if role, status, disabled := membershipRow(t, s, f.orgID, f.owner); role != "admin" || status != "disabled" || !disabled {
		t.Fatalf("former owner's membership = (%q, %q, disabled=%v), want admin and still disabled", role, status, disabled)
	}
	if member, _ := s.IsOrgMember(ctx(), f.owner, f.orgID); member {
		t.Fatal("the transfer made the disabled former owner a member again")
	}
}

// Item 2, concurrency: a disable of the recipient that has written but not
// committed when the transfer starts. The transfer waits on the recipient's
// membership row and, once the disable commits, sees it and refuses. Without
// the membership lock the transfer read the old enabled row, made the member
// owner and wrote status 'active' back over the disable.
func TestOrgTransferWaitsForAConcurrentDisableOfTheRecipient(t *testing.T) {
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
	go func() { done <- s.TransferOwnership(c, "org", f.orgID, f.owner, f.member, f.owner) }()
	waitBlockedBy(t, s, pid, 1)
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("transfer did not finish within 30 s")
	}
	if !errors.Is(err, ErrTransferToDisabledMember) {
		t.Fatalf("transfer racing the recipient's disable: err = %v, want ErrTransferToDisabledMember", err)
	}
	if _, status, disabled := membershipRow(t, s, f.orgID, f.member); status != "disabled" || !disabled {
		t.Fatalf("the transfer overwrote the disable: status=%q disabled=%v", status, disabled)
	}
	if got := roleAtScope(t, s, f.owner, "org", f.orgID); got != "owner" {
		t.Fatalf("owner role after the refused transfer = %q", got)
	}
}
