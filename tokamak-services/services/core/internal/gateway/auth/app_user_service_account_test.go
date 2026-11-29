package auth

import (
	"context"
	"testing"

	"github.com/rs/zerolog"

	"tokamak/contract"
	coredomain "tokamak/core/internal/domain"
	"tokamak/core/internal/domain/user"
)

// An agent key reaches core as its agent's backing principal,
// which has no email. The gateway-signed service account id admits it, and it
// is mirrored WITHOUT the person bootstrap hooks.
func TestEnsureAppUser_AdmitsAgentPrincipalWithoutPersonBootstrap(t *testing.T) {
	repo := &fakeProvisionRepo{}
	svc := user.NewService(repo)
	hooks := 0
	svc.AddPostUpsertHook(func(context.Context, *user.User) error { hooks++; return nil })
	h := NewAuthHandler(svc, zerolog.Nop())

	c, rec := newTestContext(t, coredomain.Principal{
		ID:          "4242",
		Subject:     "4242",
		Issuer:      "tokamak-gateway",
		AuthMethod:  coredomain.AuthMethodJWT,
		Credentials: map[string]string{"auth_method": "gateway_delegation"},
	})
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
		Type: contract.PrincipalAPIKey, ServiceAccountID: "sa_0123456789abcdef0123",
	}})

	h.ensureAppUser()(c)

	if c.IsAborted() {
		t.Fatalf("agent principal must be admitted, aborted with %d", rec.Code)
	}
	if repo.provisionCalls != 1 || repo.provisioned.ID != 4242 || repo.provisioned.AuthProvider != "service_account" {
		t.Fatalf("expected one service provision of 4242, calls=%d got=%+v", repo.provisionCalls, repo.provisioned)
	}
	if repo.provisioned.Email != nil {
		t.Fatalf("agent principal must have no email, got %v", *repo.provisioned.Email)
	}
	if hooks != 0 {
		t.Fatalf("person bootstrap hooks must not run for an agent, ran %d", hooks)
	}
}

// The service account id only admits an api_key principal: a session
// delegation claiming one is still refused without an email.
func TestEnsureAppUser_ServiceAccountClaimNeedsAPIKeyPrincipal(t *testing.T) {
	repo := &fakeProvisionRepo{}
	h := NewAuthHandler(user.NewService(repo), zerolog.Nop())
	c, _ := newTestContext(t, coredomain.Principal{
		ID:          "4243",
		Subject:     "4243",
		Issuer:      "tokamak-gateway",
		AuthMethod:  coredomain.AuthMethodJWT,
		Credentials: map[string]string{"auth_method": "gateway_delegation"},
	})
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
		Type: contract.PrincipalUser, ServiceAccountID: "sa_0123456789abcdef0123",
	}})
	h.ensureAppUser()(c)
	if !c.IsAborted() || repo.provisionCalls != 0 {
		t.Fatalf("session principal with a service account id must be refused, aborted=%v calls=%d", c.IsAborted(), repo.provisionCalls)
	}
}

// A newly mirrored agent row is named after the agent the gateway signed, so
// analytics label its usage "invoice-reader" rather than its sa_… id.
func TestEnsureAppUser_NamesAgentPrincipalAfterTheAgent(t *testing.T) {
	repo := &fakeProvisionRepo{}
	h := NewAuthHandler(user.NewService(repo), zerolog.Nop())
	c, _ := newTestContext(t, coredomain.Principal{
		ID: "4244", Subject: "4244", Issuer: "tokamak-gateway", AuthMethod: coredomain.AuthMethodJWT,
		Credentials: map[string]string{"auth_method": "gateway_delegation"},
	})
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
		Type: contract.PrincipalAPIKey, ServiceAccountID: "sa_0123456789abcdef0123", ServiceAccountName: "invoice-reader",
	}})
	h.ensureAppUser()(c)
	if c.IsAborted() || repo.provisioned == nil || repo.provisioned.Name == nil || *repo.provisioned.Name != "invoice-reader" {
		t.Fatalf("agent row must be named after the agent, got %+v", repo.provisioned)
	}
	if len(repo.renames) != 0 {
		t.Fatalf("a freshly named row needs no rename, got %v", repo.renames)
	}
}

// A row mirrored before the name claim existed (named sa_…), or an agent
// renamed since, is renamed on the agent's next request, and only when the
// name differs.
func TestEnsureAppUser_RenamesExistingAgentPrincipal(t *testing.T) {
	old := "sa_0123456789abcdef0123"
	repo := &fakeProvisionRepo{provisioned: &user.User{ID: 4245, AuthProvider: "service_account", Name: &old}}
	h := NewAuthHandler(user.NewService(repo), zerolog.Nop())
	run := func(name string) {
		c, _ := newTestContext(t, coredomain.Principal{
			ID: "4245", Subject: "4245", Issuer: "tokamak-gateway", AuthMethod: coredomain.AuthMethodJWT,
			Credentials: map[string]string{"auth_method": "gateway_delegation"},
		})
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
			Type: contract.PrincipalAPIKey, ServiceAccountID: old, ServiceAccountName: name,
		}})
		h.ensureAppUser()(c)
		if c.IsAborted() {
			t.Fatalf("agent request aborted")
		}
	}
	run("invoice-reader")
	run("invoice-reader")
	run("") // an older gateway signs no name: keep the current one
	run("bill-reader")
	if got := repo.renames; len(got) != 2 || got[0] != "invoice-reader" || got[1] != "bill-reader" {
		t.Fatalf("renames = %v, want [invoice-reader bill-reader]", got)
	}
	if repo.provisionCalls != 0 {
		t.Fatalf("an existing row must not be re-provisioned")
	}
}

// A person's row is never renamed, whatever the claims say.
func TestEnsureAppUser_NeverRenamesAPerson(t *testing.T) {
	name := "Ada"
	repo := &fakeProvisionRepo{provisioned: &user.User{ID: 4246, AuthProvider: "jwt", Name: &name}}
	h := NewAuthHandler(user.NewService(repo), zerolog.Nop())
	c, _ := newTestContext(t, coredomain.Principal{
		ID: "4246", Subject: "4246", Issuer: "tokamak-gateway", AuthMethod: coredomain.AuthMethodJWT,
		Credentials: map[string]string{"auth_method": "gateway_delegation"},
	})
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
		Type: contract.PrincipalAPIKey, ServiceAccountID: "sa_0123456789abcdef0123", ServiceAccountName: "invoice-reader",
	}})
	h.ensureAppUser()(c)
	if len(repo.renames) != 0 || *repo.provisioned.Name != "Ada" {
		t.Fatalf("a person must never be renamed, renames=%v name=%s", repo.renames, *repo.provisioned.Name)
	}
}
