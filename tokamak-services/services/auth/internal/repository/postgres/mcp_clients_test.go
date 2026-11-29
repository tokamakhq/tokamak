package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/mcpgrant"
	"tokamak/auth/internal/repository/postgres"
	"tokamak/contract/insightsaccess"
)

// mcpOrganization mirrors one organization with an owner and no MCP settings
// row, so its default decides.
func mcpOrganization(t *testing.T, store *mcpSQLStore, id int64, personal bool, subject string) identity.User {
	t.Helper()
	ctx := context.Background()
	if err := store.SyncOrganizationMirror(ctx, postgres.OrgMirror{ID: id, PublicID: "org_" + subject, Slug: subject, Name: subject, IsPersonal: personal}); err != nil {
		t.Fatal(err)
	}
	user, err := store.UpsertUser(ctx, identity.ExternalIdentity{EmailVerified: true, Provider: "test", Issuer: "test", Subject: subject, Email: subject + "@example.test", Name: subject})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SyncMembershipMirror(ctx, id, user.ID, "owner"); err != nil {
		t.Fatal(err)
	}
	return user
}

// AC4: a personal organization is on with no settings row; an explicit row
// decides; a shared (team) organization stays off until enabled.
func TestMCPPersonalOrganizationDefaultsOn(t *testing.T) {
	store, service, _, request, verifier := mcpTestService(t)
	ctx := context.Background()

	personal := mcpOrganization(t, store, 911, true, "personal-owner")
	personalRequest := request
	personalRequest.OrganizationID = 911
	if settings, err := service.OrganizationSettings(ctx, personal.ID, 911); err != nil || !settings.Enabled {
		t.Fatalf("personal settings: %+v %v", settings, err)
	}
	token, _ := mcpTestToken(t, service, personal.ID, personalRequest, verifier)
	if resolved, err := service.Resolve(ctx, token.AccessToken); err != nil || resolved.Grant.OrganizationID != 911 {
		t.Fatalf("personal grant: %+v %v", resolved, err)
	}

	// Another setting creating the row keeps the personal default on.
	if settings, err := store.SetMCPIdentityDomains(ctx, personal.ID, 911, []string{}); err != nil || !settings.Enabled {
		t.Fatalf("identity domains flipped the default: %+v %v", settings, err)
	}

	// The owner can still switch it off: the explicit row decides, and
	// switching off revokes the grant.
	if _, err := store.SetMCPOrganizationSettings(ctx, personal.ID, 911, false); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Authorize(ctx, personal.ID, personalRequest); !errors.Is(err, mcpgrant.ErrDisabled) {
		t.Fatalf("explicitly disabled personal organization: %v", err)
	}
	if _, err := service.Resolve(ctx, token.AccessToken); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("disabled personal organization still resolves: %v", err)
	}

	team := mcpOrganization(t, store, 912, false, "team-owner")
	teamRequest := request
	teamRequest.OrganizationID = 912
	if settings, err := service.OrganizationSettings(ctx, team.ID, 912); err != nil || settings.Enabled {
		t.Fatalf("team settings: %+v %v", settings, err)
	}
	if _, err := service.Authorize(ctx, team.ID, teamRequest); !errors.Is(err, mcpgrant.ErrDisabled) {
		t.Fatalf("team organization without settings: %v", err)
	}
	// Even a grant row written behind the service's back cannot be created
	// for a shared organization without a settings row.
	if err := store.CreateMCPGrant(ctx, mcpgrant.Grant{ID: "00000000-0000-4000-8000-000000000912", UserID: team.ID, OrganizationID: 912, ClientID: "tokamak-cli", Scopes: []string{insightsaccess.UsageRead}, Resource: service.Resource(), RedirectURI: request.RedirectURI, CodeHash: "x", CodeChallenge: "y", CodeExpiresAt: time.Now().Add(time.Minute), CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}); !errors.Is(err, mcpgrant.ErrForbidden) {
		t.Fatalf("team grant without settings: %v", err)
	}
}

// A personal organization's owner can issue a service token without first
// switching MCP on: the default is written down with the token's principal.
func TestMCPPersonalOrganizationServiceToken(t *testing.T) {
	store, service, _, _, _ := mcpTestService(t)
	ctx := context.Background()
	personal := mcpOrganization(t, store, 921, true, "personal-token-owner")
	token, secret, err := service.CreateServiceToken(ctx, application.MCPServiceTokenInput{OrganizationID: 921, ActorID: personal.ID, Name: "laptop", Scopes: []string{insightsaccess.UsageRead}, Permissions: insightsaccess.ServicePermissions([]string{insightsaccess.UsageRead})})
	if err != nil || secret == "" || token.PrincipalUserID == 0 {
		t.Fatalf("personal service token: %+v %v", token, err)
	}
	var enabled bool
	if err := store.db.QueryRow(`SELECT enabled FROM mcp_organization_settings WHERE organization_id = 921`).Scan(&enabled); err != nil || !enabled {
		t.Fatalf("default not recorded: %v %v", enabled, err)
	}
	team := mcpOrganization(t, store, 922, false, "team-token-owner")
	if _, _, err := service.CreateServiceToken(ctx, application.MCPServiceTokenInput{OrganizationID: 922, ActorID: team.ID, Name: "laptop", Scopes: []string{insightsaccess.UsageRead}, Permissions: insightsaccess.ServicePermissions([]string{insightsaccess.UsageRead})}); !errors.Is(err, mcpgrant.ErrDisabled) {
		t.Fatalf("team service token without settings: %v", err)
	}
}

func TestMCPClientStoreAndCleanup(t *testing.T) {
	store, service, _, _, _ := mcpTestService(t)
	ctx := context.Background()
	now := time.Now().UTC()
	register := func(created time.Time, used *time.Time) string {
		registration, err := service.Register(ctx, application.MCPRegistrationRequest{ClientName: "client", RedirectURIs: []string{"http://127.0.0.1/cb"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`UPDATE mcp_clients SET created_at = $2, last_used_at = $3 WHERE id = $1`, registration.ClientID, created, used); err != nil {
			t.Fatal(err)
		}
		return registration.ClientID
	}
	recent := now.Add(-time.Hour)
	old := now.Add(-100 * 24 * time.Hour)
	fresh := register(now, nil)
	neverUsed := register(now.Add(-25*time.Hour), nil)
	stale := register(old, &old)
	active := register(old, &recent)

	client, err := store.MCPClient(ctx, fresh)
	if err != nil || client.Name != "client" || len(client.RedirectURIs) != 1 || client.LastUsedAt != nil {
		t.Fatalf("read client: %+v %v", client, err)
	}
	if err := service.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	for id, kept := range map[string]bool{fresh: true, neverUsed: false, stale: false, active: true} {
		_, err := store.MCPClient(ctx, id)
		if kept && err != nil || !kept && !errors.Is(err, mcpgrant.ErrNotFound) {
			t.Errorf("%s kept=%v: %v", id, kept, err)
		}
	}
	if live, err := store.TouchMCPClient(ctx, neverUsed, now); err != nil || live {
		t.Fatalf("touch of a removed client: %v %v", live, err)
	}
	if live, err := store.TouchMCPClient(ctx, fresh, now); err != nil || !live {
		t.Fatalf("touch: %v %v", live, err)
	}
}

// Concurrency guard: cleanup and a use of the same client. Cleanup picks the
// rows it deletes with FOR UPDATE SKIP LOCKED, so a client whose use is in
// flight (row locked by the touching transaction) is skipped without waiting,
// and once that use commits the client is young again and kept. Without SKIP
// LOCKED the cleanup DELETE waits on the row lock and this test fails on its
// 30-second deadline instead of returning.
func TestMCPClientCleanupKeepsAClientBeingUsed(t *testing.T) {
	store, service, _, _, _ := mcpTestService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	registration, err := service.Register(ctx, application.MCPRegistrationRequest{RedirectURIs: []string{"http://127.0.0.1/cb"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE mcp_clients SET created_at = now() - interval '2 days' WHERE id = $1`, registration.ClientID); err != nil {
		t.Fatal(err)
	}
	// An approval in flight: the use is written but not committed.
	use, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = use.Rollback() }()
	if _, err := use.ExecContext(ctx, `UPDATE mcp_clients SET last_used_at = now() WHERE id = $1`, registration.ClientID); err != nil {
		t.Fatal(err)
	}
	// Cleanup runs while the row is locked and must neither block nor delete.
	if err := service.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MCPClient(ctx, registration.ClientID); err != nil {
		t.Fatalf("client deleted under an in-flight use: %v", err)
	}
	if err := use.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := service.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MCPClient(ctx, registration.ClientID); err != nil {
		t.Fatalf("used client deleted: %v", err)
	}
}
