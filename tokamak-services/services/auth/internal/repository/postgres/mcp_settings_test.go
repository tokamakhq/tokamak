package postgres_test

import (
	"context"
	"errors"
	"net/url"
	"testing"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/mcpgrant"
	"tokamak/auth/internal/domain/rbac"
	"tokamak/auth/internal/repository/postgres"
)

func TestMCPOrganizationOptInAndRevocation(t *testing.T) {
	store, service, user, request, verifier := mcpTestService(t)
	ctx := context.Background()
	if err := store.SyncOrganizationMirror(ctx, postgres.OrgMirror{ID: 902, PublicID: "org_mcp_second", Slug: "mcp-second", Name: "Second"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncMembershipMirror(ctx, 902, user.ID, "owner"); err != nil {
		t.Fatal(err)
	}
	second := request
	second.OrganizationID = 902
	settings, err := service.OrganizationSettings(ctx, user.ID, 902)
	if err != nil || settings.Enabled || settings.OrganizationID != 902 {
		t.Fatalf("default settings: %+v %v", settings, err)
	}
	if _, err := service.OrganizationSettings(ctx, user.ID+999, 902); !errors.Is(err, mcpgrant.ErrForbidden) {
		t.Fatalf("foreign settings read: %v", err)
	}
	if _, err := service.Authorize(ctx, user.ID, second); !errors.Is(err, mcpgrant.ErrDisabled) {
		t.Fatalf("authorization without opt-in: %v", err)
	}
	for _, bucket := range []string{"platform:", "org:902", "team:901"} {
		snapshot := rbac.Snapshot{UserID: uint(user.ID), Permissions: map[string]map[string]bool{bucket: {"org.admin": true, "admin.workspace.manage": true}}}
		if _, err := service.SetOrganizationSettings(ctx, user.ID, 901, false, snapshot); !errors.Is(err, mcpgrant.ErrForbidden) {
			t.Fatalf("%s changed org settings: %v", bucket, err)
		}
	}
	snapshot := rbac.Snapshot{UserID: uint(user.ID), Permissions: map[string]map[string]bool{"org:901": {"org.admin": true}, "org:902": {"org.admin": true}}}
	if _, err := service.SetOrganizationSettings(ctx, user.ID, 902, true, snapshot); err != nil {
		t.Fatal(err)
	}
	firstToken, _ := mcpTestToken(t, service, user.ID, request, verifier)
	secondToken, _ := mcpTestToken(t, service, user.ID, second, verifier)
	pending, err := service.Authorize(ctx, user.ID, request)
	if err != nil {
		t.Fatal(err)
	}
	callback, err := url.Parse(pending)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetOrganizationSettings(ctx, user.ID, 901, false, snapshot); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Resolve(ctx, firstToken.AccessToken); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("disabled token resolved: %v", err)
	}
	for _, exchange := range []application.MCPTokenRequest{
		{GrantType: "refresh_token", ClientID: request.ClientID, Resource: request.Resource, RefreshToken: firstToken.RefreshToken},
		{GrantType: "authorization_code", ClientID: request.ClientID, Resource: request.Resource, Code: callback.Query().Get("code"), RedirectURI: request.RedirectURI, CodeVerifier: verifier},
	} {
		if _, err := service.Exchange(ctx, exchange); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
			t.Fatalf("disabled %s accepted: %v", exchange.GrantType, err)
		}
	}
	if _, err := service.Authorize(ctx, user.ID, request); !errors.Is(err, mcpgrant.ErrDisabled) {
		t.Fatalf("disabled authorization accepted: %v", err)
	}
	if _, err := service.Resolve(ctx, secondToken.AccessToken); err != nil {
		t.Fatalf("another organization affected: %v", err)
	}
	connections, err := service.List(ctx, user.ID, 901)
	if err != nil || len(connections) == 0 || connections[0].RevokedAt == nil {
		t.Fatalf("disabled connections not revocable/listable: %+v %v", connections, err)
	}
	if err := service.Revoke(ctx, user.ID, firstToken.GrantID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetOrganizationSettings(ctx, user.ID, 901, true, snapshot); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Resolve(ctx, firstToken.AccessToken); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("re-enable resurrected token: %v", err)
	}
	mcpTestToken(t, service, user.ID, request, verifier)
}
