package insightsaccess

import (
	"slices"
	"strings"
	"testing"
)

func TestServiceScopesAndPermissions(t *testing.T) {
	for _, scopes := range [][]string{{UsageRead}, {InsightsRead}, {UsageRead, InsightsRead}} {
		if !ValidServiceScopes(scopes) {
			t.Fatalf("%v refused", scopes)
		}
	}
	for _, scopes := range [][]string{nil, {SummariesRead}, {InsightsRead, SummariesRead}, {UsageRead, UsageRead}, {"tokamak.admin"}} {
		if ValidServiceScopes(scopes) {
			t.Fatalf("%v accepted", scopes)
		}
	}
	if got := ServicePermissions([]string{InsightsRead, UsageRead}); !slices.Equal(got, []string{UsagePermission, InsightsPermission}) {
		t.Fatalf("permissions: %v", got)
	}
	if got := ServicePermissions([]string{SummariesRead}); len(got) != 0 {
		t.Fatalf("summaries conveyed %v", got)
	}
	var person *Grant
	if person.Service() || (&Grant{ID: "g"}).Service() || !(&Grant{ServiceAccountID: "sa_0123456789abcdef"}).Service() {
		t.Fatal("Service() misclassified a grant")
	}
}

func TestDelegatedGrant(t *testing.T) {
	delegated := &Grant{ServiceAccountID: "sa_0123456789abcdef", OnBehalfOf: "ana@example.com"}
	if delegated.Service() || !delegated.Delegated() {
		t.Fatal("a service token acting for a member is not an agent read")
	}
	if (&Grant{OnBehalfOf: "ana@example.com"}).Delegated() || (&Grant{ServiceAccountID: "sa_0123456789abcdef"}).Delegated() {
		t.Fatal("Delegated() needs both an agent and a member")
	}
	both := []string{UsageRead, InsightsRead}
	for _, tc := range []struct {
		scopes, member, want []string
	}{
		{both, []string{UsagePermission, InsightsPermission}, []string{UsagePermission, InsightsPermission}},
		{both, nil, []string{}},
		{both, []string{InsightsPermission, "org.billing.manage"}, []string{InsightsPermission}},
		// The member's authority never widens the token's.
		{[]string{UsageRead}, []string{UsagePermission, InsightsPermission}, []string{UsagePermission}},
	} {
		if got := DelegatedPermissions(tc.scopes, tc.member); !slices.Equal(got, tc.want) {
			t.Fatalf("DelegatedPermissions(%v, %v) = %v, want %v", tc.scopes, tc.member, got, tc.want)
		}
	}
}

func TestDelegatedGrantAlias(t *testing.T) {
	grant := &Grant{ServiceAccountID: "sa_0123456789abcdef", OnBehalfOf: "casey@example.com"}
	if !grant.NamedBy("Casey@Example.com") || grant.NamedBy("casey@corp.test") || !grant.AliasConsistent() {
		t.Fatal("a grant without an alias answers only the member's own address")
	}
	grant.RequestedAs = "casey@corp.test"
	if !grant.NamedBy("casey@corp.test") || !grant.NamedBy("casey@example.com") || grant.NamedBy("other@corp.test") || grant.NamedBy("") || !grant.AliasConsistent() {
		t.Fatal("an aliased grant answers the member and the alias, nobody else")
	}
	for _, bad := range []*Grant{
		{ServiceAccountID: "sa_0123456789abcdef", OnBehalfOf: "casey@example.com", RequestedAs: "boss@corp.test"},
		{ServiceAccountID: "sa_0123456789abcdef", OnBehalfOf: "casey@example.com", RequestedAs: "casey@example.com"},
		{ServiceAccountID: "sa_0123456789abcdef", OnBehalfOf: "casey@example.com", RequestedAs: "Casey@corp.test"},
		{ServiceAccountID: "sa_0123456789abcdef", RequestedAs: "casey@corp.test"},
		{OnBehalfOf: "casey@example.com", RequestedAs: "casey@corp.test"},
	} {
		if bad.AliasConsistent() {
			t.Fatalf("inconsistent alias accepted: %+v", bad)
		}
	}
	if (&Grant{OnBehalfOf: "casey@example.com"}).NamedBy("casey@example.com") {
		t.Fatal("a grant without an agent is not delegated")
	}
}

func TestOrganizationOwnedGrant(t *testing.T) {
	organization := &Grant{ID: "t", OrganizationID: 1, Scopes: []string{UsageRead}, Owner: OwnerOrganization, TokenName: "example-app"}
	if !organization.Service() || organization.Delegated() || !organization.OrganizationOwned() || !organization.ValidOwner() {
		t.Fatalf("organization grant: %+v", organization)
	}
	delegated := *organization
	delegated.OnBehalfOf = "ana@example.test"
	if delegated.Service() || !delegated.Delegated() || !delegated.NamedBy("ANA@example.test") {
		t.Fatalf("delegated organization grant: %+v", delegated)
	}
	for name, grant := range map[string]*Grant{
		"an agent beside the organization": {Owner: OwnerOrganization, ServiceAccountID: "sa_0123456789abcdef"},
		"an agent name":                    {Owner: OwnerOrganization, ServiceAccountName: "slack-jan"},
		"an unknown owner":                 {Owner: "team"},
		"a token name without an owner":    {TokenName: "example-app"},
		"nothing":                          nil,
	} {
		if grant.ValidOwner() {
			t.Fatalf("%s: valid owner", name)
		}
	}
	if person := (&Grant{ID: "g"}); person.Service() || person.Delegated() || person.OrganizationOwned() || !person.ValidOwner() {
		t.Fatalf("person's grant: %+v", person)
	}
	for _, name := range []string{"example-app", "Slack — Jan", strings.Repeat("é", MaxTokenName)} {
		if !ValidTokenName(name) {
			t.Fatalf("%q refused", name)
		}
	}
	for _, name := range []string{"", " padded", "line\nbreak", "tab\there", strings.Repeat("a", MaxTokenName+1), "\xff"} {
		if ValidTokenName(name) {
			t.Fatalf("%q accepted", name)
		}
	}
}

func TestGrantByDelegation(t *testing.T) {
	account := "usr_0123456789abcdef0123456789abcdef"
	grant := &Grant{ID: "t", OrganizationID: 1, Owner: OwnerOrganization, OnBehalfOf: "a@example.test",
		ActingFor: account, DelegationID: "d", ApplicationID: "example-app"}
	if !grant.ByDelegation() || !grant.ActsFor(account) || grant.ActsFor("usr_ffffffffffffffffffffffffffffffff") || grant.ActsFor("") {
		t.Fatalf("delegated grant: %+v", grant)
	}
	for name, g := range map[string]*Grant{
		"no consent":     {Owner: OwnerOrganization, OnBehalfOf: "a@example.test", ActingFor: account, ApplicationID: "example-app"},
		"no application": {Owner: OwnerOrganization, OnBehalfOf: "a@example.test", ActingFor: account, DelegationID: "d"},
		"email alias":    {Owner: OwnerOrganization, OnBehalfOf: "a@example.test", ActingFor: account, DelegationID: "d", ApplicationID: "example-app", RequestedAs: "a@alias.test"},
		"person's grant": {OnBehalfOf: "a@example.test", ActingFor: account, DelegationID: "d", ApplicationID: "example-app"},
	} {
		if g.ByDelegation() || g.ActsFor(account) {
			t.Errorf("%s: treated as a delegation", name)
		}
	}
	for _, bad := range []string{"usr_0123", "usr_0123456789ABCDEF0123456789ABCDEF", "org_0123456789abcdef0123456789abcdef", "a@example.test"} {
		if ValidAccountID(bad) {
			t.Errorf("%q accepted as an account id", bad)
		}
	}
	if got := IntersectScopes([]string{UsageRead, InsightsRead}, []string{InsightsRead, SummariesRead}); len(got) != 1 || got[0] != InsightsRead {
		t.Fatalf("intersect: %v", got)
	}
}
