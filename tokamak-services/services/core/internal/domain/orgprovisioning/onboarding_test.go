package orgprovisioning

import (
	"context"
	"testing"

	"tokamak/core/internal/domain/organization"
)

func TestActiveBootstrapWaitsForEveryAuthMembership(t *testing.T) {
	owner := uint(7)
	lister := &fakeLister{orgs: map[uint][]organization.OrganizationMembershipView{7: {
		{Organization: organization.Organization{ID: 21}, Role: organization.RoleMember},
		{Organization: organization.Organization{ID: 55, IsPersonal: true, OwnerID: &owner}, Role: organization.RoleAdmin},
	}}}
	requester := &fakeRequester{byUser: map[uint]Intent{7: {ID: "one", State: StateActive, OrganizationID: 55, Memberships: []OnboardingMembership{{ID: 55, Role: "owner", IsPersonal: true}}}}}
	svc := NewBootstrapService(true, lister, requester, testLogger())
	status, err := svc.EnsurePersonalOrg(context.Background(), 7)
	if err != nil || status.State != PersonalOrgPending {
		t.Fatalf("premature readiness: %+v %v", status, err)
	}
	intent := requester.byUser[7]
	intent.Memberships = append(intent.Memberships, OnboardingMembership{ID: 21, Role: "member"})
	requester.byUser[7] = intent
	status, err = svc.EnsurePersonalOrg(context.Background(), 7)
	if err != nil || status.State != PersonalOrgActive {
		t.Fatalf("converged: %+v %v", status, err)
	}
}

func TestDriverDoesNotMintForAnIneligibleExistingIntent(t *testing.T) {
	intents := newFakeIntents(requestedIntent("intent-1"))
	intents.eligibilityErr = ErrOnboardingIneligible
	orgs := newFakeProvisioner()
	driver := newTestDriver(intents, orgs, &fakeSyncProbe{}, nil)
	_, _ = driver.RunOnce(context.Background())
	if orgs.creates != 0 || intents.state("intent-1") != StateRequested {
		t.Fatal("ineligible owner acquired a tenant")
	}
}
