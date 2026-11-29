package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/identity"
	authdatabase "tokamak/auth/internal/infrastructure/database"
	"tokamak/auth/internal/repository/postgres"
	"tokamak/contract/insightsaccess"
)

// TestMCPServiceTokenHTTP drives the organization token surface and the
// gateway's identity call end to end over auth's router and a real schema.
func TestMCPServiceTokenHTTP(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set")
	}
	schema := "mcp_sa_http_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := authdatabase.RunMigrations(ctx, authdatabase.Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatal(err)
	}
	cfg := Config{DBDSN: dsn, DBSchema: schema, JWTSecret: "test-only-signing-secret-at-least-32-bytes", JWTIssuer: "tokamak-auth", EncryptionSecret: "0123456789abcdef0123456789abcdef", MCP: application.MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test"}}
	store, err := postgres.OpenStore(ctx, postgres.StoreConfig{DSN: dsn, Schema: schema, JWTSecret: cfg.JWTSecret, JWTIssuer: cfg.JWTIssuer, EncryptionSecret: cfg.EncryptionSecret})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	parsedDSN, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := parsedDSN.Query()
	query.Set("search_path", schema)
	parsedDSN.RawQuery = query.Encode()
	db, err := sql.Open("pgx", parsedDSN.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP SCHEMA "` + schema + `" CASCADE`); _ = db.Close() })
	if err := store.SyncOrganizationMirror(ctx, postgres.OrgMirror{ID: 901, PublicID: "org_mcp_sa_http", Name: "MCP SA HTTP", Slug: "mcp-sa-http"}); err != nil {
		t.Fatal(err)
	}
	router, err := NewRouter(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, bearer, email, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		if email != "" {
			request.Header.Set(insightsaccess.EmailHeader, email)
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}
	decode := func(recorder *httptest.ResponseRecorder, expected int) map[string]any {
		t.Helper()
		if recorder.Code != expected {
			t.Fatalf("status=%d want=%d body=%s", recorder.Code, expected, recorder.Body.String())
		}
		result := map[string]any{}
		if recorder.Body.Len() > 0 {
			if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	logins, userIDs := map[string]string{}, map[string]int64{}
	for _, role := range []string{"owner", "admin", "billing_admin", "member"} {
		user, err := store.UpsertUser(ctx, identity.ExternalIdentity{EmailVerified: true, Provider: "local", Issuer: cfg.JWTIssuer, Subject: "mcp-sa-" + role, Email: role + "@example.test", Name: role})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SyncMembershipMirror(ctx, 901, user.ID, role); err != nil {
			t.Fatal(err)
		}
		login, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"iss": cfg.JWTIssuer, "sub": user.Subject, "type": "access", "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(cfg.JWTSecret))
		if err != nil {
			t.Fatal(err)
		}
		logins[role], userIDs[role] = login, user.ID
	}
	// Neither may be acted for: one is in no organization, the other has
	// never verified the email it would be named by.
	if _, err := store.UpsertUser(ctx, identity.ExternalIdentity{EmailVerified: true, Provider: "local", Issuer: cfg.JWTIssuer, Subject: "mcp-sa-outsider", Email: "outsider@example.test", Name: "outsider"}); err != nil {
		t.Fatal(err)
	}
	unverified, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "local", Issuer: cfg.JWTIssuer, Subject: "mcp-sa-unverified", Email: "unverified@example.test", Name: "unverified"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SyncMembershipMirror(ctx, 901, unverified.ID, "member"); err != nil {
		t.Fatal(err)
	}
	owner := logins["owner"]
	tokens := "/auth/mcp/service-tokens"
	listPath := tokens + "?organization_id=901"
	request := `{"organization_id":901,"name":"example-app","scopes":["tokamak.usage.read","tokamak.insights.read"],"expires_in_days":30}`

	decode(call("POST", tokens, owner, "", request), 409) // MCP is still off for the organization
	decode(call("PUT", "/auth/mcp/organization-settings", owner, "", `{"organization_id":901,"enabled":true}`), 200)

	// Tokens belong to the organization: only its administrators manage them.
	for _, role := range []string{"billing_admin", "member"} {
		if refused := decode(call("POST", tokens, logins[role], "", request), 403); refused["code"] != "permission_denied" {
			t.Fatalf("%s issued: %v", role, refused)
		}
		decode(call("GET", listPath, logins[role], "", ""), 403)
	}
	decode(call("GET", tokens, logins["admin"], "", ""), 400)
	decode(call("GET", tokens+"?organization_id=902", logins["admin"], "", ""), 403)
	decode(call("POST", tokens, owner, "", `{"organization_id":901,"name":"x","scopes":["tokamak.usage.read"],"agent":"sa_x"}`), 400)
	listing := decode(call("GET", listPath, logins["admin"], "", ""), 200)
	if issuable := listing["issuable_scopes"].([]any); len(issuable) != 2 || len(listing["tokens"].([]any)) != 0 {
		t.Fatalf("admin listing: %v", listing)
	}
	decode(call("POST", tokens, owner, "", `{"organization_id":901,"name":"x","scopes":["tokamak.insights.read","tokamak.insights.summaries.read"]}`), 400)

	issued := decode(call("POST", tokens, owner, "", request), 201)
	secret := issued["secret"].(string)
	if !strings.HasPrefix(secret, insightsaccess.ServiceTokenPrefix) || issued["endpoint"] != cfg.MCP.PublicURL+insightsaccess.Endpoint {
		t.Fatalf("issued: %v", issued)
	}
	tokenID := issued["token"].(map[string]any)["id"].(string)
	principal := issued["token"].(map[string]any)["principal_user_id"].(float64)
	// The organization's MCP principal is no person and no agent: no email, no
	// membership, and nowhere in the agent list.
	var principalKind, principalEmail string
	var memberships int
	if err := db.QueryRow(`SELECT principal_kind, COALESCE(email, ''), (SELECT COUNT(*) FROM memberships WHERE user_id = $1) FROM users WHERE id = $1`, int64(principal)).Scan(&principalKind, &principalEmail, &memberships); err != nil || principalKind != "service" || principalEmail != "" || memberships != 0 {
		t.Fatalf("organization principal: %s %q %d %v", principalKind, principalEmail, memberships, err)
	}
	if agents := decode(call("GET", "/auth/service-accounts", owner, "", ""), 200); strings.Contains(string(mustJSON(t, agents)), "Organization MCP") {
		t.Fatalf("the organization principal is listed as an agent: %v", agents)
	}
	second := decode(call("POST", tokens, logins["admin"], "", `{"organization_id":901,"name":"reports","scopes":["tokamak.usage.read"]}`), 201)
	if second["token"].(map[string]any)["principal_user_id"].(float64) != principal {
		t.Fatalf("a second token got another principal: %v", second)
	}

	// A new organization accepts a member only by delegation: the legacy
	// email actor is off until an org.admin turns it on.
	if refused := decode(call("GET", "/api/auth/mcp/identity", secret, "owner@example.test", ""), 403); refused["code"] != "email_actor_disabled" {
		t.Fatalf("email actor with the legacy path off: %v", refused)
	}
	decode(call("PUT", "/auth/mcp/organization-settings", logins["member"], "", `{"organization_id":901,"legacy_email_actor":true}`), 403)
	if legacy := decode(call("PUT", "/auth/mcp/organization-settings", owner, "", `{"organization_id":901,"legacy_email_actor":true}`), 200); legacy["legacy_email_actor"] != true || legacy["enabled"] != true {
		t.Fatalf("legacy email actor on: %v", legacy)
	}

	// Acting for a member: their identity, their own permissions capped by
	// the token's — which here conveys both.
	for email, want := range map[string]struct {
		role        string
		permissions int
	}{
		"owner@example.test":         {"owner", 2},
		"MEMBER@Example.test":        {"member", 0},
		"billing_admin@example.test": {"billing_admin", 1},
	} {
		acting := decode(call("GET", "/api/auth/mcp/identity", secret, email, ""), 200)
		actingGrant := acting["mcp_grant"].(map[string]any)
		if acting["id"] != strconv.FormatInt(userIDs[want.role], 10) || acting["email"] != want.role+"@example.test" || acting["email_verified"] != true || acting["auth_method"] != insightsaccess.AuthMethodService ||
			actingGrant["on_behalf_of"] != want.role+"@example.test" || actingGrant["owner"] != insightsaccess.OwnerOrganization || actingGrant["service_account_id"] != nil || len(actingGrant["permissions"].([]any)) != want.permissions {
			t.Fatalf("%s: delegated identity %v", email, acting)
		}
	}
	// Identity domains: only org.admin sets them; an alias then names the
	// member, and the grant says which address was asked for.
	settings := "/auth/mcp/organization-settings"
	decode(call("PUT", settings, logins["member"], "", `{"organization_id":901,"identity_domains":["example.test","alias.test"]}`), 403)
	decode(call("PUT", settings, owner, "", `{"organization_id":901,"identity_domains":["example.test"]}`), 400)
	decode(call("PUT", settings, owner, "", `{"organization_id":901}`), 400)
	saved := decode(call("PUT", settings, owner, "", `{"organization_id":901,"identity_domains":["@Alias.test","example.test"]}`), 200)
	if domains := saved["identity_domains"].([]any); len(domains) != 2 || domains[0] != "alias.test" || saved["enabled"] != true {
		t.Fatalf("saved identity domains: %v", saved)
	}
	if read := decode(call("GET", settings+"?organization_id=901", logins["member"], "", ""), 200); len(read["identity_domains"].([]any)) != 2 {
		t.Fatalf("member reads identity domains: %v", read)
	}
	aliased := decode(call("GET", "/api/auth/mcp/identity", secret, "member@alias.test", ""), 200)
	aliasedGrant := aliased["mcp_grant"].(map[string]any)
	if aliased["id"] != strconv.FormatInt(userIDs["member"], 10) || aliased["email"] != "member@example.test" ||
		aliasedGrant["on_behalf_of"] != "member@example.test" || aliasedGrant["requested_as"] != "member@alias.test" {
		t.Fatalf("aliased identity: %v", aliased)
	}
	if own := decode(call("GET", "/api/auth/mcp/identity", secret, "member@example.test", ""), 200); own["mcp_grant"].(map[string]any)["requested_as"] != nil {
		t.Fatalf("the member's own address carries no alias: %v", own)
	}
	// Turning MCP off and on keeps the domains.
	decode(call("PUT", settings, owner, "", `{"organization_id":901,"enabled":true}`), 200)
	if read := decode(call("GET", settings+"?organization_id=901", owner, "", ""), 200); len(read["identity_domains"].([]any)) != 2 {
		t.Fatalf("the switch dropped the domains: %v", read)
	}
	decode(call("PUT", settings, owner, "", `{"organization_id":901,"identity_domains":[]}`), 200)
	decode(call("GET", "/api/auth/mcp/identity", secret, "member@alias.test", ""), 403)
	for _, email := range []string{"outsider@example.test", "unverified@example.test", "nobody@example.test", "not an email"} {
		if refused := decode(call("GET", "/api/auth/mcp/identity", secret, email, ""), 403); refused["code"] != "member_not_found" {
			t.Fatalf("%s: %v", email, refused)
		}
	}
	resolved := decode(call("GET", "/api/auth/mcp/identity", secret, "", ""), 200)
	grant := resolved["mcp_grant"].(map[string]any)
	if resolved["auth_method"] != insightsaccess.AuthMethodService || resolved["email"] != nil || resolved["id"] != strconv.FormatInt(int64(principal), 10) ||
		grant["owner"] != insightsaccess.OwnerOrganization || grant["token_name"] != "example-app" || grant["service_account_id"] != nil || len(grant["permissions"].([]any)) != 2 || resolved["organization_id"] != float64(901) {
		t.Fatalf("service identity: %v", resolved)
	}
	if ordinary := call("GET", "/api/auth/identity", secret, "", ""); ordinary.Code != 401 {
		t.Fatalf("service token on the ordinary identity endpoint: %d", ordinary.Code)
	}
	if account := call("GET", "/auth/service-accounts", secret, "", ""); account.Code != 401 {
		t.Fatalf("service token on an account route: %d", account.Code)
	}

	organization := decode(call("GET", listPath, logins["admin"], "", ""), 200)
	if listed := organization["tokens"].([]any); len(listed) != 2 || strings.Contains(string(mustJSON(t, organization)), secret) {
		t.Fatalf("organization listing: %v", organization)
	}
	revoke := tokens + "/" + tokenID + "?organization_id=901"
	decode(call("DELETE", revoke, logins["member"], "", ""), 403)
	decode(call("DELETE", tokens+"/"+tokenID+"?organization_id=902", logins["admin"], "", ""), 403)
	decode(call("DELETE", tokens+"/"+tokenID, logins["admin"], "", ""), 400)
	decode(call("DELETE", revoke, logins["admin"], "", ""), 204)
	decode(call("GET", "/api/auth/mcp/identity", secret, "", ""), 401)
	decode(call("DELETE", revoke, owner, "", ""), 404)
	// Deleting an agent no longer touches the organization's tokens.
	agent := decode(call("POST", "/auth/service-accounts", owner, "", `{"name":"slack-jan"}`), 201)["agent"].(map[string]any)["id"].(string)
	decode(call("DELETE", "/auth/service-accounts/"+agent, owner, "", ""), 204)
	decode(call("GET", "/api/auth/mcp/identity", second["secret"].(string), "", ""), 200)
	// The agent token routes are gone.
	if gone := call("GET", "/auth/service-accounts/"+agent+"/mcp-tokens", owner, "", ""); gone.Code != 404 {
		t.Fatalf("agent token route: %d %s", gone.Code, gone.Body.String())
	}
}
