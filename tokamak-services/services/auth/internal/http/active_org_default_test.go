package httpapi

import (
	"context"
	"testing"

	"tokamak/auth/internal/domain/identity"
)

// TestWithDefaultActiveOrg pins the data-isolation fix: a caller with no
// explicit active organization (active_organization_id NULL → org 0) must
// default to their first active membership, so core's org-scoped repositories
// apply a real organization_id filter instead of falling open to a cross-org
// read. A caller who already has an org resolved is left untouched.
func TestWithDefaultActiveOrg(t *testing.T) {
	t.Run("defaults to first membership when no active org", func(t *testing.T) {
		a := newAuthorizer("", true, nil)
		a.orgs = &fakeOrgStore{list: []identity.OrganizationMembership{
			{ID: 7, Name: "Acme"},
			{ID: 9, Name: "Globex"},
		}}
		got := a.withDefaultActiveOrg(context.Background(), identityResponse{ID: "5"})
		if got.organizationID() != 7 {
			t.Fatalf("organizationID() = %d, want 7 (first membership)", got.organizationID())
		}
	})

	t.Run("prefers the org already flagged active", func(t *testing.T) {
		a := newAuthorizer("", true, nil)
		a.orgs = &fakeOrgStore{list: []identity.OrganizationMembership{
			{ID: 7, Name: "Acme"},
			{ID: 9, Name: "Globex", Active: true},
		}}
		got := a.withDefaultActiveOrg(context.Background(), identityResponse{ID: "5"})
		if got.organizationID() != 9 {
			t.Fatalf("organizationID() = %d, want 9 (active membership)", got.organizationID())
		}
	})

	t.Run("leaves an already-resolved org untouched", func(t *testing.T) {
		fake := &fakeOrgStore{list: []identity.OrganizationMembership{{ID: 7}}}
		a := newAuthorizer("", true, nil)
		a.orgs = fake
		got := a.withDefaultActiveOrg(context.Background(), identityResponse{ID: "5", ActiveOrganizationID: 3})
		if got.organizationID() != 3 {
			t.Fatalf("organizationID() = %d, want 3 (unchanged)", got.organizationID())
		}
		if fake.gotUserID != 0 {
			t.Errorf("membership lookup ran for an already-scoped caller (gotUserID=%d)", fake.gotUserID)
		}
	})

	t.Run("no memberships leaves org unset", func(t *testing.T) {
		a := newAuthorizer("", true, nil)
		a.orgs = &fakeOrgStore{list: nil}
		got := a.withDefaultActiveOrg(context.Background(), identityResponse{ID: "5"})
		if got.organizationID() != 0 {
			t.Fatalf("organizationID() = %d, want 0 (no memberships)", got.organizationID())
		}
	})
}
