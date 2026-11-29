package httpapi

import (
	"context"
	"errors"
	"testing"

	"tokamak/auth/internal/domain/identity"
)

func TestDefaultSessionOrganizationBindsCanonicalPayer(t *testing.T) {
	for _, method := range []string{"oidc", "jwt"} {
		for _, activeShared := range []bool{false, true} {
			authz := newAuthorizer("", true, nil)
			authz.orgs = &fakeOrgStore{list: []identity.OrganizationMembership{
				{ID: 7, PublicID: "org_0000000000000007", Name: "Shared", Active: activeShared},
				{ID: 9, PublicID: "org_0000000000000009", Name: "Personal", IsPersonal: true, Role: "owner"},
			}}
			got := authz.withDefaultActiveOrg(context.Background(), identityResponse{ID: "5", AuthMethod: method})
			wantOrg, wantPayer := int64(9), "org_0000000000000009"
			if activeShared {
				wantOrg, wantPayer = 7, "org_0000000000000007"
			}
			if got.organizationID() != wantOrg || got.BillingSubjectID != wantPayer {
				t.Fatalf("method=%s shared=%v: org=%d payer=%q", method, activeShared, got.organizationID(), got.BillingSubjectID)
			}
		}
	}
}

func TestDefaultOrganizationDoesNotRebindOtherCredentials(t *testing.T) {
	for _, method := range []string{"api_key", "service", ""} {
		for _, subject := range []string{"", "org_0000000000000042"} {
			authz := newAuthorizer("", true, nil)
			authz.orgs = &fakeOrgStore{list: []identity.OrganizationMembership{{ID: 9, PublicID: "org_0000000000000009"}}}
			got := authz.withDefaultActiveOrg(context.Background(), identityResponse{ID: "5", AuthMethod: method, BillingSubjectID: subject})
			if got.BillingSubjectID != subject {
				t.Fatalf("method=%s: payer=%q, want unchanged %q", method, got.BillingSubjectID, subject)
			}
		}
	}
}

func TestDefaultOrganizationPayerFailsClosed(t *testing.T) {
	for _, test := range []struct {
		name        string
		caller      identityResponse
		memberships []identity.OrganizationMembership
		listErr     error
		wantPayer   string
	}{
		{name: "no live membership"},
		{name: "membership unavailable", listErr: errors.New("database unavailable")},
		{name: "missing public ID", memberships: []identity.OrganizationMembership{{ID: 9}}},
		{name: "explicit inadmissible payer remains unbound", caller: identityResponse{OrganizationID: 7}, memberships: []identity.OrganizationMembership{{ID: 9, PublicID: "org_0000000000000009"}}},
		{name: "existing canonical binding preserved", caller: identityResponse{BillingSubjectID: "org_0000000000000042"}, memberships: []identity.OrganizationMembership{{ID: 9, PublicID: "org_0000000000000009"}}, wantPayer: "org_0000000000000042"},
	} {
		t.Run(test.name, func(t *testing.T) {
			authz := newAuthorizer("", true, nil)
			authz.orgs = &fakeOrgStore{list: test.memberships, listErr: test.listErr}
			test.caller.ID, test.caller.AuthMethod = "5", "oidc"
			got := authz.withDefaultActiveOrg(context.Background(), test.caller)
			if got.BillingSubjectID != test.wantPayer {
				t.Fatalf("payer=%q, want %q", got.BillingSubjectID, test.wantPayer)
			}
		})
	}
}
