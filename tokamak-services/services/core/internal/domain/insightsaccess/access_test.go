package insightsaccess

import (
	"context"
	"errors"
	"testing"

	grantaccess "tokamak/contract/insightsaccess"
)

type testMembers struct{ calls int }

func (m *testMembers) MemberByEmail(_ context.Context, organizationID uint, email string) (uint, error) {
	m.calls++
	if organizationID == 42 && email == "member@example.test" {
		return 102, nil
	}
	return 0, ErrNotFound
}

func TestScopeMatrix(t *testing.T) {
	for _, role := range []struct {
		name        string
		permissions []string
	}{
		{"owner", []string{grantaccess.UsagePermission, grantaccess.InsightsPermission}},
		{"admin", []string{grantaccess.UsagePermission, grantaccess.InsightsPermission}},
		{"billing_admin", []string{grantaccess.UsagePermission}},
		{"member", nil}, {"team_admin", []string{"team.admin"}}, {"platform_only", []string{"admin.workspace.manage"}},
	} {
		for _, category := range []string{grantaccess.UsageRead, grantaccess.InsightsRead, grantaccess.SummariesRead} {
			for _, target := range []string{"self", "organization", "member"} {
				t.Run(role.name+"/"+category+"/"+target, func(t *testing.T) {
					members := &testMembers{}
					resolver := NewResolver(members)
					actor := Actor{UserID: 101, Email: "actor@example.test", Grant: &grantaccess.Grant{ID: "grant", OrganizationID: 42, Scopes: []string{grantaccess.UsageRead, grantaccess.InsightsRead, grantaccess.SummariesRead}, Permissions: role.permissions}}
					request := Target{UserEmail: actor.Email, Scope: target}
					if target == "member" {
						request.MemberEmail = "member@example.test"
					}
					if role.name == "platform_only" {
						actor.Grant = nil
					}
					scope, err := resolver.Resolve(context.Background(), actor, request, category)
					allowed := role.name != "platform_only" && (target == "self" || role.name == "owner" || role.name == "admin" || (role.name == "billing_admin" && category == grantaccess.UsageRead))
					if !allowed {
						if !errors.Is(err, ErrForbidden) || members.calls != 0 {
							t.Fatalf("denied scope resolved: %+v %v calls=%d", scope, err, members.calls)
						}
						return
					}
					if err != nil || scope.OrganizationID == nil || *scope.OrganizationID != 42 {
						t.Fatalf("scope %+v err %v", scope, err)
					}
					if target == "self" && scope.UserID != "101" {
						t.Fatal("self user not pinned")
					}
					if target == "member" && scope.UserID != "102" {
						t.Fatal("member user not pinned")
					}
				})
			}
		}
	}
}

func TestScopeRejectsEmailOrganizationAndConsentOverrides(t *testing.T) {
	actor := Actor{UserID: 101, Email: "member@example.test", Grant: &grantaccess.Grant{ID: "grant", OrganizationID: 42, Scopes: []string{grantaccess.UsageRead}}}
	resolver := NewResolver(&testMembers{})
	for _, target := range []Target{{UserEmail: "owner@example.test"}, {UserEmail: actor.Email, OrganizationID: 99}, {UserEmail: actor.Email, Scope: "self", MemberEmail: "owner@example.test"}, {UserEmail: actor.Email, Scope: "platform"}} {
		if _, err := resolver.Resolve(context.Background(), actor, target, grantaccess.UsageRead); err == nil {
			t.Fatalf("accepted %+v", target)
		}
	}
	if _, err := resolver.Resolve(context.Background(), actor, Target{UserEmail: actor.Email}, grantaccess.InsightsRead); !errors.Is(err, ErrForbidden) {
		t.Fatal("missing consent accepted")
	}
}

// A person's OAuth grant names its account, so a standard MCP client that
// sends no user_email reads as that account; one it does send must match.
func TestPersonGrantEmailIsOptional(t *testing.T) {
	actor := Actor{UserID: 101, Email: "member@example.test", Grant: &grantaccess.Grant{ID: "grant", OrganizationID: 42, Scopes: []string{grantaccess.UsageRead}}}
	resolver := NewResolver(&testMembers{})
	scope, err := resolver.Resolve(context.Background(), actor, Target{}, grantaccess.UsageRead)
	if err != nil || scope.UserID != "101" || scope.OrganizationID == nil || *scope.OrganizationID != 42 {
		t.Fatalf("no email: scope=%+v err=%v", scope, err)
	}
	if _, err := resolver.Resolve(context.Background(), actor, Target{UserEmail: "other@example.test"}, grantaccess.UsageRead); !errors.Is(err, ErrEmail) {
		t.Fatalf("mismatched email accepted: %v", err)
	}
	if _, err := resolver.Resolve(context.Background(), Actor{UserID: 101, Grant: actor.Grant}, Target{}, grantaccess.UsageRead); !errors.Is(err, ErrEmail) {
		t.Fatalf("an actor with no email resolved: %v", err)
	}
	// Supplied but blank is an assertion that names nobody, not omission.
	for _, blank := range []string{"", "   "} {
		if _, err := resolver.Resolve(context.Background(), actor, Target{UserEmail: blank, UserEmailGiven: true}, grantaccess.UsageRead); !errors.Is(err, ErrEmail) {
			t.Fatalf("supplied blank email %q accepted: %v", blank, err)
		}
	}
}

func TestServiceGrantScope(t *testing.T) {
	agent := func(permissions ...string) Actor {
		return Actor{UserID: 88, Grant: &grantaccess.Grant{ID: "token", OrganizationID: 42, Scopes: []string{grantaccess.UsageRead, grantaccess.InsightsRead}, Permissions: permissions, Owner: grantaccess.OwnerOrganization}}
	}
	members := &testMembers{}
	resolver := NewResolver(members)
	ctx := context.Background()

	access, err := resolver.Resolve(ctx, agent(), Target{}, "")
	if err != nil || access.UserID != "" || access.OrganizationID == nil || *access.OrganizationID != 42 {
		t.Fatalf("get_access scope: %+v %v", access, err)
	}
	organization, err := resolver.Resolve(ctx, agent(grantaccess.UsagePermission), Target{}, grantaccess.UsageRead)
	if err != nil || organization.UserID != "" {
		t.Fatalf("default scope must be the organization: %+v %v", organization, err)
	}
	member, err := resolver.Resolve(ctx, agent(grantaccess.UsagePermission), Target{Scope: "member", MemberEmail: "member@example.test"}, grantaccess.UsageRead)
	if err != nil || member.UserID != "102" {
		t.Fatalf("member scope: %+v %v", member, err)
	}
	for name, test := range map[string]struct {
		actor  Actor
		target Target
		cat    string
		want   error
	}{
		"no self":                       {agent(grantaccess.UsagePermission), Target{Scope: "self"}, grantaccess.UsageRead, ErrInvalid},
		"no caller email":               {agent(grantaccess.UsagePermission), Target{UserEmail: "owner@example.test"}, grantaccess.UsageRead, ErrInvalid},
		"usage needs its permission":    {agent(grantaccess.InsightsPermission), Target{}, grantaccess.UsageRead, ErrForbidden},
		"insights need org.admin":       {agent(grantaccess.UsagePermission), Target{Scope: "organization"}, grantaccess.InsightsRead, ErrForbidden},
		"another organization":          {agent(grantaccess.UsagePermission), Target{OrganizationID: 43}, grantaccess.UsageRead, ErrForbidden},
		"another organization (access)": {agent(), Target{OrganizationID: 43}, "", ErrForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := resolver.Resolve(ctx, test.actor, test.target, test.cat); !errors.Is(err, test.want) {
				t.Fatalf("err = %v, want %v", err, test.want)
			}
		})
	}
}

// A service token acting for a member resolves as that member: "self" is
// theirs without the model repeating their email, and the organization or
// another member only through their own (already token-capped) permissions.
func TestDelegatedGrantScope(t *testing.T) {
	delegated := func(permissions ...string) Actor {
		return Actor{UserID: 7, Email: "ana@example.test", Grant: &grantaccess.Grant{ID: "token", OrganizationID: 42, Scopes: []string{grantaccess.UsageRead, grantaccess.InsightsRead}, Permissions: permissions, Owner: grantaccess.OwnerOrganization, OnBehalfOf: "ana@example.test"}}
	}
	resolver := NewResolver(&testMembers{})
	ctx := context.Background()
	for _, target := range []Target{{}, {Scope: "self"}, {UserEmail: "Ana@Example.test"}} {
		self, err := resolver.Resolve(ctx, delegated(), target, grantaccess.UsageRead)
		if err != nil || self.UserID != "7" {
			t.Fatalf("%+v: self scope %+v %v", target, self, err)
		}
	}
	if organization, err := resolver.Resolve(ctx, delegated(grantaccess.UsagePermission), Target{Scope: "organization"}, grantaccess.UsageRead); err != nil || organization.UserID != "" {
		t.Fatalf("an admin member's organization scope: %+v %v", organization, err)
	}
	for name, test := range map[string]struct {
		actor  Actor
		target Target
		cat    string
		want   error
	}{
		"another caller email":            {delegated(), Target{UserEmail: "member@example.test"}, grantaccess.UsageRead, ErrEmail},
		"organization needs the member's": {delegated(), Target{Scope: "organization"}, grantaccess.UsageRead, ErrForbidden},
		"another member needs it too":     {delegated(), Target{Scope: "member", MemberEmail: "member@example.test"}, grantaccess.UsageRead, ErrForbidden},
		"insights need org.admin":         {delegated(grantaccess.UsagePermission), Target{Scope: "organization"}, grantaccess.InsightsRead, ErrForbidden},
		"summaries were never granted":    {delegated(), Target{}, grantaccess.SummariesRead, ErrForbidden},
		"another organization":            {delegated(), Target{OrganizationID: 43}, grantaccess.UsageRead, ErrForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := resolver.Resolve(ctx, test.actor, test.target, test.cat); !errors.Is(err, test.want) {
				t.Fatalf("err = %v, want %v", err, test.want)
			}
		})
	}
}
