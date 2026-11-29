package postgres_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/mcpgrant"
	"tokamak/auth/internal/domain/serviceaccount"
	"tokamak/auth/internal/repository/postgres"
	"tokamak/contract/insightsaccess"
)

func allMCPPermissions() []string {
	return []string{insightsaccess.UsagePermission, insightsaccess.InsightsPermission}
}

func mcpTestTokenInput(actorID int64) application.MCPServiceTokenInput {
	return application.MCPServiceTokenInput{OrganizationID: 901, ActorID: actorID, Name: "example-app", Scopes: []string{insightsaccess.UsageRead}, Permissions: allMCPPermissions()}
}

func TestMCPServiceTokenLifecycle(t *testing.T) {
	store, service, user, _, _ := mcpTestService(t)
	ctx := context.Background()
	token, secret, err := service.CreateServiceToken(ctx, mcpTestTokenInput(user.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, insightsaccess.ServiceTokenPrefix) || token.PrincipalUserID <= 0 || token.OrganizationID != 901 {
		t.Fatalf("token: %+v", token)
	}
	if days := token.ExpiresAt.Sub(token.CreatedAt).Hours() / 24; days < 89.9 || days > 90.1 {
		t.Fatalf("default expiry: %v days", days)
	}
	var stored string
	if err := store.db.QueryRowContext(ctx, `SELECT token_hash FROM mcp_service_tokens WHERE id = $1`, token.ID).Scan(&stored); err != nil || stored == secret || strings.Contains(stored, insightsaccess.ServiceTokenPrefix) {
		t.Fatalf("secret stored in clear or missing: %v", err)
	}
	// The organization's MCP principal: a service row with the organization's
	// MCP issuer, no email, no membership, no role and no agent.
	var kind, issuer, provider, email string
	var memberships, assignments, agents int
	if err := store.db.QueryRowContext(ctx, `SELECT principal_kind, issuer, auth_provider, COALESCE(email, ''),
 (SELECT COUNT(*) FROM memberships WHERE user_id = u.id), (SELECT COUNT(*) FROM rbac_assignments WHERE principal_id = u.id::text),
 (SELECT COUNT(*) FROM service_accounts WHERE principal_user_id = u.id)
 FROM users u WHERE u.id = $1`, token.PrincipalUserID).Scan(&kind, &issuer, &provider, &email, &memberships, &assignments, &agents); err != nil {
		t.Fatal(err)
	}
	if kind != "service" || issuer != mcpgrant.OrganizationPrincipalIssuer || provider != "service_account" || email != "" || memberships != 0 || assignments != 0 || agents != 0 {
		t.Fatalf("organization principal: %s %s %s %q %d %d %d", kind, issuer, provider, email, memberships, assignments, agents)
	}

	identity, err := service.ResolveService(ctx, secret)
	if err != nil || identity.Token.ID != token.ID || identity.Token.OrganizationID != 901 || identity.Token.PrincipalUserID != token.PrincipalUserID || identity.Token.Name != "example-app" {
		t.Fatalf("resolve: %+v %v", identity, err)
	}
	if _, err := service.Resolve(ctx, secret); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("service token accepted as a person's MCP access token: %v", err)
	}
	if _, ok, _ := store.IdentityFromBearer(ctx, secret); ok {
		t.Fatal("service token accepted as a normal credential")
	}
	if _, err := service.ResolveService(ctx, secret+"x"); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("altered token: %v", err)
	}

	// Every token of one organization acts as the same principal.
	other, _, err := service.CreateServiceToken(ctx, mcpTestTokenInput(user.ID))
	if err != nil || other.PrincipalUserID != token.PrincipalUserID {
		t.Fatalf("second token: %+v %v", other, err)
	}
	listed, err := service.ListServiceTokens(ctx, 901)
	if err != nil || len(listed) != 2 || listed[1].LastUsedAt == nil || listed[0].CreatedByName != "MCP owner" {
		t.Fatalf("list: %+v %v", listed, err)
	}
	if foreign, err := service.ListServiceTokens(ctx, 902); err != nil || len(foreign) != 0 {
		t.Fatalf("another organization's list: %+v %v", foreign, err)
	}

	if err := service.RevokeServiceToken(ctx, 902, token.ID, user.ID); !errors.Is(err, mcpgrant.ErrServiceTokenNotFound) {
		t.Fatalf("revoked through another organization: %v", err)
	}
	if err := service.RevokeServiceToken(ctx, 901, token.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolveService(ctx, secret); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("revoked token resolved: %v", err)
	}
	if err := service.RevokeServiceToken(ctx, 901, token.ID, user.ID); !errors.Is(err, mcpgrant.ErrServiceTokenNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
	var actions []string
	rows, err := store.db.QueryContext(ctx, `SELECT action FROM rbac_audit_log WHERE target_kind = 'org' AND target_id = 901 AND action LIKE 'mcp.service_token_%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var action string
		if err := rows.Scan(&action); err != nil {
			t.Fatal(err)
		}
		actions = append(actions, action)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(actions, ",") != "mcp.service_token_created,mcp.service_token_created,mcp.service_token_revoked" {
		t.Fatalf("audit: %v", actions)
	}
}

func TestMCPServiceTokenIssuance(t *testing.T) {
	_, service, user, _, _ := mcpTestService(t)
	ctx := context.Background()
	base := mcpTestTokenInput(user.ID)
	base.Name = "t"

	cases := []struct {
		name string
		edit func(*application.MCPServiceTokenInput)
		want error
	}{
		{"summaries are never issuable", func(in *application.MCPServiceTokenInput) {
			in.Scopes = []string{insightsaccess.InsightsRead, insightsaccess.SummariesRead}
		}, mcpgrant.ErrServiceTokenScope},
		{"no scopes", func(in *application.MCPServiceTokenInput) { in.Scopes = nil }, mcpgrant.ErrServiceTokenScope},
		{"unknown scope", func(in *application.MCPServiceTokenInput) { in.Scopes = []string{"tokamak.admin"} }, mcpgrant.ErrServiceTokenScope},
		{"usage needs the usage permission", func(in *application.MCPServiceTokenInput) {
			in.Permissions = []string{insightsaccess.InsightsPermission}
		}, mcpgrant.ErrServiceTokenIssuer},
		{"insights needs org.admin", func(in *application.MCPServiceTokenInput) {
			in.Scopes, in.Permissions = []string{insightsaccess.InsightsRead}, []string{insightsaccess.UsagePermission}
		}, mcpgrant.ErrServiceTokenIssuer},
		{"expiry over a year", func(in *application.MCPServiceTokenInput) { in.ExpiresInDays = 366 }, mcpgrant.ErrServiceTokenExpiry},
		{"negative expiry", func(in *application.MCPServiceTokenInput) { in.ExpiresInDays = -1 }, mcpgrant.ErrServiceTokenExpiry},
		{"blank name", func(in *application.MCPServiceTokenInput) { in.Name = "  " }, mcpgrant.ErrServiceTokenName},
		{"control character in the name", func(in *application.MCPServiceTokenInput) { in.Name = "a\nb" }, mcpgrant.ErrServiceTokenName},
		{"no organization", func(in *application.MCPServiceTokenInput) { in.OrganizationID = 0 }, mcpgrant.ErrInvalidRequest},
		{"an organization that does not exist", func(in *application.MCPServiceTokenInput) { in.OrganizationID = 999 }, mcpgrant.ErrForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			tc.edit(&in)
			if _, _, err := service.CreateServiceToken(ctx, in); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	t.Run("at most ten active tokens per organization", func(t *testing.T) {
		in := base
		in.ExpiresInDays = 365
		for i := 0; i < mcpgrant.MaxActiveServiceTokens; i++ {
			if _, _, err := service.CreateServiceToken(ctx, in); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := service.CreateServiceToken(ctx, in); !errors.Is(err, mcpgrant.ErrServiceTokenLimit) {
			t.Fatalf("eleventh token: %v", err)
		}
	})
}

func TestMCPServiceTokenLiveness(t *testing.T) {
	store, service, user, _, _ := mcpTestService(t)
	ctx := context.Background()
	issue := func() (mcpgrant.ServiceToken, string) {
		t.Helper()
		in := mcpTestTokenInput(user.ID)
		in.Scopes = []string{insightsaccess.UsageRead, insightsaccess.InsightsRead}
		token, secret, err := service.CreateServiceToken(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		return token, secret
	}

	// No agent's lifecycle can end an organization's token.
	agent, _, err := store.CreateServiceAccount(ctx, postgres.CreateServiceAccountParams{Account: serviceaccount.Account{PublicID: "sa_0000000000000000dddd", Name: "slack-jan", OrganizationID: 901, CreatedBy: user.ID}})
	if err != nil {
		t.Fatal(err)
	}
	token, secret := issue()
	if err := store.DeleteServiceAccount(ctx, 901, agent.PublicID, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolveService(ctx, secret); err != nil {
		t.Fatalf("deleting an agent ended an organization token: %v", err)
	}

	// An expired token does not resolve.
	if _, err := store.db.ExecContext(ctx, `UPDATE mcp_service_tokens SET created_at = now() - interval '2 days', expires_at = now() - interval '1 second' WHERE id = $1`, token.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolveService(ctx, secret); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("expired token resolved: %v", err)
	}

	// A disabled organization principal stops every token.
	_, secret = issue()
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET disabled_at = now() WHERE id = $1`, token.PrincipalUserID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolveService(ctx, secret); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("token resolved with its principal disabled: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET disabled_at = NULL WHERE id = $1`, token.PrincipalUserID); err != nil {
		t.Fatal(err)
	}

	// An archived organization's tokens do not resolve.
	if _, err := store.db.ExecContext(ctx, `UPDATE organizations SET archived_at = now() WHERE id = 901`); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolveService(ctx, secret); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("archived organization's token resolved: %v", err)
	}
	if _, _, err := service.CreateServiceToken(ctx, mcpTestTokenInput(user.ID)); !errors.Is(err, mcpgrant.ErrForbidden) {
		t.Fatalf("issued for an archived organization: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE organizations SET archived_at = NULL WHERE id = 901`); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolveService(ctx, secret); err != nil {
		t.Fatalf("token after unarchive: %v", err)
	}

	// Turning MCP off revokes every token; turning it on again does not bring
	// them back, and nothing is issued while it is off.
	if _, err := store.SetMCPOrganizationSettings(ctx, user.ID, 901, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetMCPOrganizationSettings(ctx, user.ID, 901, true); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolveService(ctx, secret); !errors.Is(err, mcpgrant.ErrInvalidGrant) {
		t.Fatalf("token survived MCP being turned off and on: %v", err)
	}
	if _, err := store.SetMCPOrganizationSettings(ctx, user.ID, 901, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.CreateServiceToken(ctx, mcpTestTokenInput(user.ID)); !errors.Is(err, mcpgrant.ErrDisabled) {
		t.Fatalf("issued while MCP is off: %v", err)
	}
}

// A service token acts only for a live member of its own organization: a
// human with that verified email and an active membership.
func TestMCPServiceTokenMember(t *testing.T) {
	store, service, owner, _, _ := mcpTestService(t)
	ctx := context.Background()
	issued, secret, err := service.CreateServiceToken(ctx, mcpTestTokenInput(owner.ID))
	if err != nil {
		t.Fatal(err)
	}
	token, err := service.ResolveService(ctx, secret)
	if err != nil {
		t.Fatal(err)
	}
	member := func(subject, email string, verified bool, org int64) identity.User {
		user, err := store.UpsertUser(ctx, identity.ExternalIdentity{EmailVerified: verified, Provider: "test", Issuer: "test", Subject: subject, Email: email, Name: subject})
		if err != nil {
			t.Fatal(err)
		}
		if org != 0 {
			if err := store.SyncMembershipMirror(ctx, org, user.ID, "member"); err != nil {
				t.Fatal(err)
			}
		}
		return user
	}
	ana := member("ana", "ana@example.test", true, 901)
	for _, email := range []string{"ana@example.test", " ANA@Example.test "} {
		found, err := service.ResolveServiceMember(ctx, token, email)
		if err != nil || found.UserID != ana.ID || found.Email != "ana@example.test" || found.Subject != ana.Subject {
			t.Fatalf("%q: %+v %v", email, found, err)
		}
	}

	if err := store.SyncOrganizationMirror(ctx, postgres.OrgMirror{ID: 902, PublicID: "org_mcp_other", Slug: "mcp-other", Name: "MCP other"}); err != nil {
		t.Fatal(err)
	}
	member("elsewhere", "elsewhere@example.test", true, 902)
	member("unverified", "unverified@example.test", false, 901)
	member("outsider", "outsider@example.test", true, 0)
	gone := member("gone", "gone@example.test", true, 901)
	if _, err := store.db.ExecContext(ctx, `UPDATE memberships SET status = 'removed' WHERE user_id = $1`, gone.ID); err != nil {
		t.Fatal(err)
	}
	disabled := member("disabled", "disabled@example.test", true, 901)
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET disabled_at = NOW() WHERE id = $1`, disabled.ID); err != nil {
		t.Fatal(err)
	}
	var principalEmail string
	if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(email, '') FROM users WHERE id = $1`, issued.PrincipalUserID).Scan(&principalEmail); err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{"elsewhere@example.test", "unverified@example.test", "outsider@example.test", "gone@example.test", "disabled@example.test", principalEmail, "", "ana@example.test, owner@example.test", "Ana <ana@example.test>"} {
		if found, err := service.ResolveServiceMember(ctx, token, email); !errors.Is(err, mcpgrant.ErrServiceMember) {
			t.Fatalf("%q acted for: %+v %v", email, found, err)
		}
	}
}

// Identity domains let an alias name a member — the exact address first, and
// the alias only when exactly one live member answers on the other domains.
func TestMCPServiceTokenMemberIdentityDomains(t *testing.T) {
	store, service, owner, _, _ := mcpTestService(t)
	ctx := context.Background()
	_, secret, err := service.CreateServiceToken(ctx, mcpTestTokenInput(owner.ID))
	if err != nil {
		t.Fatal(err)
	}
	token, err := service.ResolveService(ctx, secret)
	if err != nil {
		t.Fatal(err)
	}
	member := func(subject, email string) identity.User {
		user, err := store.UpsertUser(ctx, identity.ExternalIdentity{EmailVerified: true, Provider: "test", Issuer: "test", Subject: subject, Email: email, Name: subject})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SyncMembershipMirror(ctx, 901, user.ID, "member"); err != nil {
			t.Fatal(err)
		}
		return user
	}
	casey := member("casey", "casey@jan.test")
	resolve := func(email string) (mcpgrant.ServiceMember, error) {
		return service.ResolveServiceMember(ctx, token, email)
	}
	if _, err := resolve("casey@acme.test"); !errors.Is(err, mcpgrant.ErrServiceMember) {
		t.Fatalf("an alias resolved before any identity domain was set: %v", err)
	}
	if settings, err := store.SetMCPIdentityDomains(ctx, owner.ID, 901, []string{"jan.test", "acme.test"}); err != nil || len(settings.IdentityDomains) != 2 || settings.Enabled != true {
		t.Fatalf("set identity domains: %+v %v", settings, err)
	}
	for _, email := range []string{"casey@acme.test", "Casey@Acme.test", "casey@jan.test"} {
		found, err := resolve(email)
		if err != nil || found.UserID != casey.ID || found.Email != "casey@jan.test" {
			t.Fatalf("%q: %+v %v", email, found, err)
		}
	}
	// Not an identity domain, or no one by that name: still nobody.
	for _, email := range []string{"casey@other.test", "nobody@acme.test"} {
		if found, err := resolve(email); !errors.Is(err, mcpgrant.ErrServiceMember) {
			t.Fatalf("%q acted for %+v %v", email, found, err)
		}
	}
	// The exact address wins over an alias.
	exact := member("ana-acme", "ana@acme.test")
	member("ana-jan", "ana@jan.test")
	if found, err := resolve("ana@acme.test"); err != nil || found.UserID != exact.ID {
		t.Fatalf("exact address: %+v %v", found, err)
	}
	// Two people the alias could mean: refused rather than guessed.
	if _, err := store.SetMCPIdentityDomains(ctx, owner.ID, 901, []string{"jan.test", "acme.test", "acme.vn.test"}); err != nil {
		t.Fatal(err)
	}
	member("bao-jan", "bao@jan.test")
	member("bao-vn", "bao@acme.vn.test")
	if found, err := resolve("bao@acme.test"); !errors.Is(err, mcpgrant.ErrServiceMember) {
		t.Fatalf("an ambiguous alias resolved to %+v %v", found, err)
	}
	// Clearing the domains goes back to exact matching.
	if settings, err := store.SetMCPIdentityDomains(ctx, owner.ID, 901, []string{}); err != nil || len(settings.IdentityDomains) != 0 {
		t.Fatalf("clear: %+v %v", settings, err)
	}
	if _, err := resolve("casey@acme.test"); !errors.Is(err, mcpgrant.ErrServiceMember) {
		t.Fatalf("an alias resolved after the domains were cleared: %v", err)
	}
}
