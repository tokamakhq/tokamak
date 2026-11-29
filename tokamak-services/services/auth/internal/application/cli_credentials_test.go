package application

import (
	"context"
	"errors"
	"testing"
	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/clisession"
	"tokamak/auth/internal/domain/identity"
)

func TestCLIApprovalSelectsAndFreezesOrganization(t *testing.T) {
	svc, _, keys := newCLILoginFixture()
	keys.withOrg(7, 9, "org_00000000000000c9")
	ctx := context.Background()
	session, err := svc.Create(ctx, s256Challenge(testVerifier), "server", CLICreateOptions{InstallationID: "11111111-1111-4111-8111-111111111111"})
	if err != nil {
		t.Fatal(err)
	}
	user := identity.User{ID: 7, ActiveOrganizationID: 3}
	if err = svc.Decide(ctx, user, session.UserCode, true); !errors.Is(err, apikey.ErrOrganizationRequired) {
		t.Fatalf("multiple orgs silently defaulted: %v", err)
	}
	if err = svc.Decide(ctx, user, session.UserCode, true, clisession.Approval{OrganizationID: 99}); !errors.Is(err, apikey.ErrNotOrgMember) {
		t.Fatalf("foreign org accepted: %v", err)
	}
	if err = svc.Decide(ctx, user, session.UserCode, true, clisession.Approval{OrganizationID: 9}); err != nil {
		t.Fatal(err)
	}
	// User resolver still says active org 3, but the approved key must bind to 9.
	claim, err := svc.Claim(ctx, session.ID, testVerifier)
	if err != nil {
		t.Fatal(err)
	}
	if claim.Key.Key.OrganizationID != 9 || claim.Key.Key.InstallationID == "" {
		t.Fatal("approval binding or installation lost")
	}
}
func TestCLIApprovalCannotChangeRequestedOrganization(t *testing.T) {
	svc, _, keys := newCLILoginFixture()
	keys.withOrg(7, 9, "org_00000000000000c9")
	ctx := context.Background()
	session, err := svc.Create(ctx, s256Challenge(testVerifier), "server", CLICreateOptions{OrganizationID: 9})
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.Decide(ctx, identity.User{ID: 7}, session.UserCode, true, clisession.Approval{OrganizationID: 3}); err == nil {
		t.Fatal("requested org changed")
	}
	if err = svc.Decide(ctx, identity.User{ID: 7}, session.UserCode, true); err != nil {
		t.Fatal(err)
	}
	// Revoking membership between approval and claim must block issuance.
	keys.orgs[7] = []identity.OrganizationMembership{{ID: 3, PublicID: "org_00000000000000c1"}}
	if _, err = svc.Claim(ctx, session.ID, testVerifier); !errors.Is(err, apikey.ErrNotOrgMember) {
		t.Fatalf("removed membership minted: %v", err)
	}
}
