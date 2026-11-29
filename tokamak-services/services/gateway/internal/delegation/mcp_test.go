package delegation

import (
	"testing"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/insightsaccess"
)

func TestMCPGrantMintRestrictions(testContext *testing.T) {
	valid := func() MintRequest {
		return MintRequest{Subject: "7", Type: pkgdelegation.PrincipalUser, Audience: contract.AudienceCore, Purpose: contract.PurposeCoreAccess, OrganizationID: 42, RequestID: "request-a", MCPGrant: &insightsaccess.Grant{ID: "grant-a", OrganizationID: 42, Scopes: []string{insightsaccess.UsageRead}, Permissions: []string{insightsaccess.UsagePermission}}}
	}
	if err := validateMintRequest(valid()); err != nil {
		testContext.Fatal(err)
	}
	for _, modify := range []func(*MintRequest){
		func(request *MintRequest) { request.OrganizationID = 43 },
		func(request *MintRequest) { request.MCPGrant.ID = "" },
		func(request *MintRequest) { request.MCPGrant.Scopes = []string{"write"} },
		func(request *MintRequest) { request.MCPGrant.Permissions = []string{"org.delete"} },
		func(request *MintRequest) { request.Type = pkgdelegation.PrincipalAPIKey },
		func(request *MintRequest) { request.Type = pkgdelegation.PrincipalService },
		func(request *MintRequest) { request.Audience = "tokamak-billing" },
		func(request *MintRequest) { request.AdditionalAudiences = []string{"tokamak-billing"} },
	} {
		request := valid()
		modify(&request)
		if err := validateMintRequest(request); err == nil {
			testContext.Fatalf("unsafe binding accepted: %+v", request)
		}
	}
}

func TestMCPServiceGrantMintRestrictions(testContext *testing.T) {
	valid := func() MintRequest {
		return MintRequest{Subject: "88", Type: pkgdelegation.PrincipalUser, Audience: contract.AudienceCore, Purpose: contract.PurposeCoreAccess, OrganizationID: 42, RequestID: "request-a", MCPGrant: &insightsaccess.Grant{ID: "token-a", OrganizationID: 42, Scopes: []string{insightsaccess.UsageRead}, Permissions: []string{insightsaccess.UsagePermission}, ServiceAccountID: "sa_0123456789abcdef", ServiceAccountName: "slack-jan"}}
	}
	if err := validateMintRequest(valid()); err != nil {
		testContext.Fatal(err)
	}
	for name, modify := range map[string]func(*MintRequest){
		"an email on a service grant": func(request *MintRequest) { request.Email = "owner@example.test" },
		"a malformed agent id":        func(request *MintRequest) { request.MCPGrant.ServiceAccountID = "sa_NOT-HEX" },
		"summaries on a service grant": func(request *MintRequest) {
			request.MCPGrant.Scopes = []string{insightsaccess.InsightsRead, insightsaccess.SummariesRead}
		},
		"a malformed agent name":          func(request *MintRequest) { request.MCPGrant.ServiceAccountName = "Not A Slug!" },
		"a name without an agent":         func(request *MintRequest) { request.MCPGrant.ServiceAccountID = "" },
		"an api-key principal":            func(request *MintRequest) { request.Type = pkgdelegation.PrincipalAPIKey },
		"a permission beyond the ceiling": func(request *MintRequest) { request.MCPGrant.Permissions = []string{"org.delete"} },
	} {
		request := valid()
		modify(&request)
		if err := validateMintRequest(request); err == nil {
			testContext.Fatalf("%s accepted: %+v", name, request)
		}
	}
}

func TestMCPDelegatedGrantMintRestrictions(testContext *testing.T) {
	valid := func() MintRequest {
		return MintRequest{Subject: "7", Type: pkgdelegation.PrincipalUser, Audience: contract.AudienceCore, Purpose: contract.PurposeCoreAccess, OrganizationID: 42, RequestID: "request-a", Email: "Ana@example.test", EmailVerified: true,
			MCPGrant: &insightsaccess.Grant{ID: "token-a", OrganizationID: 42, Scopes: []string{insightsaccess.UsageRead}, Permissions: []string{}, ServiceAccountID: "sa_0123456789abcdef", ServiceAccountName: "slack-jan", OnBehalfOf: "ana@example.test"}}
	}
	if err := validateMintRequest(valid()); err != nil {
		testContext.Fatal(err)
	}
	for name, modify := range map[string]func(*MintRequest){
		"no email":               func(request *MintRequest) { request.Email = "" },
		"another member's email": func(request *MintRequest) { request.Email = "member@example.test" },
		"an unverified email":    func(request *MintRequest) { request.EmailVerified = false },
		"a member without an agent": func(request *MintRequest) {
			request.MCPGrant.ServiceAccountID, request.MCPGrant.ServiceAccountName = "", ""
		},
		"summaries": func(request *MintRequest) {
			request.MCPGrant.Scopes = []string{insightsaccess.InsightsRead, insightsaccess.SummariesRead}
		},
		"an alias for another name": func(request *MintRequest) { request.MCPGrant.RequestedAs = "boss@corp.test" },
		"an alias on a person's grant": func(request *MintRequest) {
			request.MCPGrant.ServiceAccountID, request.MCPGrant.ServiceAccountName, request.MCPGrant.OnBehalfOf = "", "", ""
			request.MCPGrant.RequestedAs = "ana@corp.test"
		},
	} {
		request := valid()
		modify(&request)
		if err := validateMintRequest(request); err == nil {
			testContext.Fatalf("%s accepted: %+v", name, request)
		}
	}
	aliased := valid()
	aliased.MCPGrant.RequestedAs = "ana@corp.test"
	if err := validateMintRequest(aliased); err != nil {
		testContext.Fatalf("an identity-domain alias refused: %v", err)
	}
}

// An organization's service token names its organization as
// owner and no agent; it carries no email unless it acts for a member.
func TestMCPOrganizationGrantMintRestrictions(testContext *testing.T) {
	valid := func() MintRequest {
		return MintRequest{Subject: "88", Type: pkgdelegation.PrincipalUser, Audience: contract.AudienceCore, Purpose: contract.PurposeCoreAccess, OrganizationID: 42, RequestID: "request-a", MCPGrant: &insightsaccess.Grant{ID: "token-a", OrganizationID: 42, Scopes: []string{insightsaccess.UsageRead}, Permissions: []string{insightsaccess.UsagePermission}, Owner: insightsaccess.OwnerOrganization, TokenName: "example-app"}}
	}
	delegated := func() MintRequest {
		request := valid()
		request.Subject, request.Email, request.EmailVerified = "7", "Ana@example.test", true
		request.MCPGrant.OnBehalfOf, request.MCPGrant.Permissions = "ana@example.test", []string{}
		return request
	}
	for name, request := range map[string]MintRequest{"as the organization": valid(), "for a member": delegated()} {
		if err := validateMintRequest(request); err != nil {
			testContext.Fatalf("%s: %v", name, err)
		}
	}
	for name, request := range map[string]MintRequest{
		"an email on an organization grant": func() MintRequest { r := valid(); r.Email = "owner@example.test"; return r }(),
		"an agent beside the organization": func() MintRequest {
			r := valid()
			r.MCPGrant.ServiceAccountID = "sa_0123456789abcdef"
			return r
		}(),
		"an agent name beside the organization": func() MintRequest { r := valid(); r.MCPGrant.ServiceAccountName = "slack-jan"; return r }(),
		"an unknown owner":                      func() MintRequest { r := valid(); r.MCPGrant.Owner = "team"; return r }(),
		"a malformed token name":                func() MintRequest { r := valid(); r.MCPGrant.TokenName = "line\nbreak"; return r }(),
		"summaries": func() MintRequest {
			r := valid()
			r.MCPGrant.Scopes = []string{insightsaccess.InsightsRead, insightsaccess.SummariesRead}
			return r
		}(),
		"a token name on a person's grant": func() MintRequest {
			r := valid()
			r.MCPGrant.Owner, r.Email, r.EmailVerified = "", "owner@example.test", true
			return r
		}(),
		"a member it does not match": func() MintRequest { r := delegated(); r.Email = "member@example.test"; return r }(),
		"an unverified member":       func() MintRequest { r := delegated(); r.EmailVerified = false; return r }(),
	} {
		if err := validateMintRequest(request); err == nil {
			testContext.Fatalf("%s accepted: %+v", name, request)
		}
	}
}
