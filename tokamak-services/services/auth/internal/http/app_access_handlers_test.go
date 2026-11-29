package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"tokamak/auth/internal/application"
	authdatabase "tokamak/auth/internal/infrastructure/database"
	"tokamak/auth/internal/repository/postgres"
	"tokamak/contract/insightsaccess"
)

// TestApplicationAccessHTTP drives connected applications end to end over
// auth's router, a real schema and RS256 realm tokens: strict application
// audience, eligibility per organization, admin enablement, directory
// tokens, the change feed, suspension, and MCP acting by delegation.
func TestApplicationAccessHTTP(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{"kid": "k1", "kty": "RSA", "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
	}))
	t.Cleanup(jwks.Close)
	const issuer = "https://kc.example.test/realms/tokamak"

	schema := "apps_http_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := authdatabase.RunMigrations(ctx, authdatabase.Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatal(err)
	}
	cfg := Config{DBDSN: dsn, DBSchema: schema, JWTSecret: "test-only-signing-secret-at-least-32-bytes", JWTIssuer: "tokamak-auth",
		EncryptionSecret: "0123456789abcdef0123456789abcdef", MCP: application.MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test"},
		KeycloakEnabled: true, KeycloakJWKSURL: jwks.URL, KeycloakIssuer: issuer, KeycloakClientID: "tokamak-client", KeycloakClockSkew: time.Second,
		Applications: "example-app=example-app=Example app,work-reports=reports-client=Reports", AppEligibilityTTL: 5 * time.Minute}
	store, err := postgres.OpenStore(ctx, postgres.StoreConfig{DSN: dsn, Schema: schema, JWTSecret: cfg.JWTSecret, JWTIssuer: cfg.JWTIssuer, EncryptionSecret: cfg.EncryptionSecret})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	parsedDSN, _ := url.Parse(dsn)
	query := parsedDSN.Query()
	query.Set("search_path", schema)
	parsedDSN.RawQuery = query.Encode()
	db, err := sql.Open("pgx", parsedDSN.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP SCHEMA "` + schema + `" CASCADE`); _ = db.Close() })
	for id, name := range map[int64]string{911: "acme", 912: "beta"} {
		if err := store.SyncOrganizationMirror(ctx, postgres.OrgMirror{ID: id, PublicID: "org_" + name, Name: name, Slug: name}); err != nil {
			t.Fatal(err)
		}
	}
	router, err := NewRouter(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	sign := func(subject, email string, claims jwt.MapClaims) string {
		t.Helper()
		base := jwt.MapClaims{"iss": issuer, "sub": subject, "email": email, "email_verified": true, "name": subject,
			"iat": time.Now().Unix(), "exp": time.Now().Add(10 * time.Minute).Unix()}
		for k, v := range claims {
			base[k] = v
		}
		token := jwt.NewWithClaims(jwt.SigningMethodRS256, base)
		token.Header["kid"] = "k1"
		signed, err := token.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	session := func(subject, email string) string {
		return sign(subject, email, jwt.MapClaims{"azp": "tokamak-client", "aud": "account"})
	}
	appToken := func(subject, email string) string {
		return sign(subject, email, jwt.MapClaims{"azp": "example-app", "aud": []string{"example-app", "account"}})
	}
	call := func(method, path, bearer string, headers map[string]string, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		for k, v := range headers {
			request.Header.Set(k, v)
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
		out := map[string]any{}
		if recorder.Body.Len() > 0 {
			if err := json.Unmarshal(recorder.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}

	// Sign everyone in once, as the web app would, then place them.
	people := map[string]string{"alice": "alice@acme.test", "bob": "bob@acme.test", "mallory": "mallory@else.test"}
	for subject, email := range people {
		decode(call("GET", "/api/auth/identity", session(subject, email), nil, ""), 200)
	}
	userID := func(subject string) (int64, string) {
		var id int64
		var public string
		if err := db.QueryRow(`SELECT id, public_id FROM users WHERE subject = $1`, subject).Scan(&id, &public); err != nil {
			t.Fatal(err)
		}
		return id, public
	}
	alice, alicePublic := userID("alice")
	bob, _ := userID("bob")
	for _, m := range []struct {
		org  int64
		user int64
		role string
	}{{911, alice, "owner"}, {912, alice, "owner"}, {911, bob, "member"}, {912, bob, "member"}} {
		if err := store.SyncMembershipMirror(ctx, m.org, m.user, m.role); err != nil {
			t.Fatal(err)
		}
	}

	eligibility := "/auth/apps/eligibility"
	// A01: only a token issued to a registered application, with it as both
	// audience and authorized party, is accepted.
	for name, token := range map[string]string{
		"Tokamak's own session":             session("alice", people["alice"]),
		"audience without authorized party": sign("alice", people["alice"], jwt.MapClaims{"azp": "tokamak-client", "aud": []string{"example-app"}}),
		"authorized party without audience": sign("alice", people["alice"], jwt.MapClaims{"azp": "example-app", "aud": "account"}),
		"expired":                           sign("alice", people["alice"], jwt.MapClaims{"azp": "example-app", "aud": "example-app", "exp": time.Now().Add(-time.Hour).Unix()}),
		"another issuer":                    sign("alice", people["alice"], jwt.MapClaims{"azp": "example-app", "aud": "example-app", "iss": "https://evil.test/realms/tokamak"}),
		"garbage":                           "not-a-token",
	} {
		if refused := decode(call("POST", eligibility, token, nil, ""), 401); refused["code"] != "invalid_token" {
			t.Fatalf("%s: %v", name, refused)
		}
	}

	orgDecisions := func(answer map[string]any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, raw := range answer["organizations"].([]any) {
			entry := raw.(map[string]any)
			out[entry["organization"].(map[string]any)["id"].(string)] = entry["decision"].(map[string]any)
		}
		return out
	}
	aliceApp := appToken("alice", people["alice"])
	before := decode(call("POST", eligibility, aliceApp, nil, ""), 200)
	if before["account"].(map[string]any)["id"] != alicePublic || before["application"].(map[string]any)["id"] != "example-app" || before["schema_version"] != "1" {
		t.Fatalf("eligibility: %v", before)
	}
	for org, decision := range orgDecisions(before) {
		if decision["result"] != "deny" || decision["reason"] != "application_not_enabled" {
			t.Fatalf("%s before enablement: %v", org, decision)
		}
	}

	// Enabling is org.admin's: a member cannot.
	apps := "/auth/apps/organization"
	decode(call("PUT", apps, session("bob", people["bob"]), nil, `{"organization_id":911,"application_id":"example-app","enabled":true}`), 403)
	decode(call("PUT", apps, session("alice", people["alice"]), nil, `{"organization_id":911,"application_id":"nope","enabled":true}`), 404)
	enabled := decode(call("PUT", apps, session("alice", people["alice"]), nil, `{"organization_id":911,"application_id":"example-app","enabled":true}`), 200)
	if a := enabled["applications"].([]any)[0].(map[string]any); a["enabled"] != true || a["client_id"] != "example-app" {
		t.Fatalf("enabled: %v", enabled)
	}
	decode(call("PUT", apps, session("alice", people["alice"]), nil, `{"organization_id":912,"application_id":"example-app","enabled":true}`), 200)

	after := orgDecisions(decode(call("POST", eligibility, aliceApp, nil, ""), 200))
	if after["org_acme"]["result"] != "allow" || after["org_beta"]["result"] != "allow" {
		t.Fatalf("after enablement: %v", after)
	}
	validUntil, _ := time.Parse(time.RFC3339Nano, after["org_acme"]["valid_until"].(string))
	if validUntil.After(time.Now().Add(5*time.Minute+time.Second)) || after["org_acme"]["revision"] == "" {
		t.Fatalf("an allow is bounded: %v", after["org_acme"])
	}
	t.Run("deleted account retains membership but cannot enter application", func(t *testing.T) {
		const subject, email = "deleted-app-user", "deleted@acme.test"
		token := appToken(subject, email)
		decode(call("POST", eligibility, token, nil, ""), 200)
		id, publicID := userID(subject)
		defer func() { _, _ = db.Exec("DELETE FROM memberships WHERE user_id = $1", id) }()
		if err := store.SyncMembershipMirror(ctx, 911, id, "member"); err != nil {
			t.Fatal(err)
		}
		before := orgDecisions(decode(call("POST", eligibility, token, nil, ""), 200))
		if before["org_acme"]["result"] != "allow" {
			t.Fatalf("fixture must allow before deletion: %v", before)
		}
		if _, err := db.Exec("UPDATE users SET deleted_at = now() WHERE id = $1", id); err != nil {
			t.Fatal(err)
		}
		answer := decode(call("POST", eligibility, token, nil, ""), 200)
		if account := answer["account"].(map[string]any); account["id"] != publicID || account["status"] != "deleted" {
			t.Errorf("deleted account state: %v", account)
		}
		if answer["decision"].(map[string]any)["result"] != "deny" || len(answer["organizations"].([]any)) != 0 {
			t.Errorf("deleted account must deny without organization grants: %v", answer)
		}
		facts, err := store.EligibilityFacts(ctx, id, "example-app", "")
		if err != nil || len(facts) != 0 {
			t.Errorf("deleted account facts = %v, %v; want none", facts, err)
		}
	})

	// One organization only; an organization the caller is not in looks the
	// same as one that does not exist.
	one := decode(call("POST", eligibility, aliceApp, nil, `{"organization_id":"org_beta"}`), 200)
	if orgs := one["organizations"].([]any); len(orgs) != 1 {
		t.Fatalf("one organization: %v", one)
	}
	mallory := orgDecisions(decode(call("POST", eligibility, appToken("mallory", people["mallory"]), nil, `{"organization_id":"org_acme"}`), 200))
	ghost := orgDecisions(decode(call("POST", eligibility, appToken("mallory", people["mallory"]), nil, `{"organization_id":"org_ghost"}`), 200))
	if mallory["org_acme"]["reason"] != "not_a_member" || ghost["org_ghost"]["reason"] != "not_a_member" {
		t.Fatalf("non-member: %v %v", mallory, ghost)
	}

	// Directory tokens: org.admin issues one; it reads that organization.
	decode(call("POST", "/auth/apps/directory-tokens", session("bob", people["bob"]), nil, `{"organization_id":911,"application_id":"example-app","name":"sync"}`), 403)
	issued := decode(call("POST", "/auth/apps/directory-tokens", session("alice", people["alice"]), nil, `{"organization_id":911,"application_id":"example-app","name":"sync"}`), 201)
	directory := issued["secret"].(string)
	if !strings.HasPrefix(directory, "tkdir_") {
		t.Fatalf("directory token: %v", issued)
	}
	decode(call("GET", "/auth/directory/v1/members", "tkdir_wrong", nil, ""), 401)
	decode(call("GET", "/auth/directory/v1/members", aliceApp, nil, ""), 401)
	page := decode(call("GET", "/auth/directory/v1/members?limit=1", directory, nil, ""), 200)
	if page["complete"] != false || page["next_page_token"] == "" || len(page["members"].([]any)) != 1 || page["organization_id"] != "org_acme" || page["application_id"] != "example-app" {
		t.Fatalf("first page: %v", page)
	}
	last := decode(call("GET", "/auth/directory/v1/members?limit=1&page_token="+page["next_page_token"].(string), directory, nil, ""), 200)
	if last["complete"] != true || last["watermark"] != page["watermark"] || last["application_id"] != "example-app" {
		t.Fatalf("last page: %v", last)
	}
	feed := decode(call("GET", "/auth/directory/v1/events", directory, nil, ""), 200)
	cursor := feed["cursor"].(string)
	if len(feed["events"].([]any)) == 0 || feed["application_id"] != "example-app" {
		t.Fatalf("feed: %v", feed)
	}

	// A04: bob leaves acme; beta is untouched.
	if _, err := db.Exec(`DELETE FROM memberships WHERE organization_id = 911 AND user_id = $1`, bob); err != nil {
		t.Fatal(err)
	}
	bobApp := appToken("bob", people["bob"])
	bobDecisions := orgDecisions(decode(call("POST", eligibility, bobApp, nil, ""), 200))
	if _, inAcme := bobDecisions["org_acme"]; inAcme || bobDecisions["org_beta"]["result"] != "allow" {
		t.Fatalf("bob after leaving acme: %v", bobDecisions)
	}
	// The feed serves a change only once every older transaction in the
	// database has finished, so another test package's open transaction on
	// the same server delays it (never reorders it): wait for the removal.
	// An earlier change held back when the cursor was read (the token's
	// credential.issued) may arrive with it, never after it.
	removedOnce := func(events []any) bool {
		n := 0
		for _, e := range events {
			if e.(map[string]any)["kind"] == "membership.removed" {
				n++
			}
		}
		return n == 1 && events[len(events)-1].(map[string]any)["kind"] == "membership.removed"
	}
	var changes map[string]any
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		changes = decode(call("GET", "/auth/directory/v1/events?cursor="+cursor, directory, nil, ""), 200)
		if events := changes["events"].([]any); (len(events) > 0 && removedOnce(events)) || time.Now().After(deadline) {
			break
		}
	}
	if events := changes["events"].([]any); len(events) == 0 || !removedOnce(events) {
		t.Fatalf("feed after removal: %v", changes)
	}

	// A05: a suspended account is denied everywhere, and the feed says so.
	if _, err := store.SetUserDisabled(ctx, bob, true); err != nil {
		t.Fatal(err)
	}
	suspended := decode(call("POST", eligibility, bobApp, nil, ""), 200)
	if d := suspended["decision"].(map[string]any); d["result"] != "deny" || d["reason"] != "account_suspended" || len(suspended["organizations"].([]any)) != 0 {
		t.Fatalf("suspended: %v", suspended)
	}

	// A10/A16: MCP. A token issued to the application acts for a member only
	// under that member's live delegation; never by a named email.
	decode(call("PUT", "/auth/mcp/organization-settings", session("alice", people["alice"]), nil, `{"organization_id":911,"enabled":true}`), 200)
	appMCP := decode(call("POST", "/auth/mcp/service-tokens", session("alice", people["alice"]), nil,
		`{"organization_id":911,"name":"example-app","scopes":["tokamak.usage.read","tokamak.insights.read"],"application_id":"example-app"}`), 201)
	if appMCP["token"].(map[string]any)["application_id"] != "example-app" {
		t.Fatalf("token application: %v", appMCP)
	}
	decode(call("POST", "/auth/mcp/service-tokens", session("alice", people["alice"]), nil,
		`{"organization_id":911,"name":"x","scopes":["tokamak.usage.read"],"application_id":"nope"}`), 400)
	plainMCP := decode(call("POST", "/auth/mcp/service-tokens", session("alice", people["alice"]), nil,
		`{"organization_id":911,"name":"plain","scopes":["tokamak.usage.read"]}`), 201)
	appSecret, plainSecret := appMCP["secret"].(string), plainMCP["secret"].(string)
	identity := "/api/auth/mcp/identity"
	actFor := map[string]string{insightsaccess.ActForHeader: alicePublic}
	if refused := decode(call("GET", identity, appSecret, actFor, ""), 403); refused["code"] != "delegation_required" {
		t.Fatalf("no delegation: %v", refused)
	}
	if refused := decode(call("GET", identity, appSecret, nil, ""), 403); refused["code"] != "delegation_required" {
		t.Fatalf("application token without actor: %v", refused)
	}
	decode(call("GET", identity, plainSecret, nil, ""), 200)
	decode(call("PUT", "/auth/mcp/organization-settings", session("alice", people["alice"]), nil, `{"organization_id":911,"legacy_email_actor":true}`), 200)
	decode(call("GET", identity, plainSecret, map[string]string{insightsaccess.EmailHeader: people["alice"]}, ""), 200)
	if refused := decode(call("GET", identity, appSecret, map[string]string{insightsaccess.EmailHeader: people["alice"]}, ""), 403); refused["code"] != "delegation_required" {
		t.Fatalf("email actor: %v", refused)
	}
	decode(call("GET", identity, appSecret, map[string]string{insightsaccess.EmailHeader: people["alice"], insightsaccess.ActForHeader: alicePublic}, ""), 400)

	delegations := "/auth/apps/delegations"
	decode(call("POST", delegations, session("mallory", people["mallory"]), nil, `{"organization_id":"org_acme","application_id":"example-app","scopes":["tokamak.usage.read"]}`), 403)
	decode(call("POST", delegations, session("alice", people["alice"]), nil, `{"organization_id":"org_acme","application_id":"example-app","scopes":["tokamak.insights.summaries.read"]}`), 400)
	granted := decode(call("POST", delegations, session("alice", people["alice"]), nil, `{"organization_id":"org_acme","application_id":"example-app","scopes":["tokamak.usage.read"],"expires_in_days":30}`), 201)
	delegationID := granted["delegation"].(map[string]any)["id"].(string)
	listed := decode(call("GET", delegations, session("alice", people["alice"]), nil, ""), 200)
	if len(listed["delegations"].([]any)) != 1 || len(listed["available"].([]any)) != 2 {
		t.Fatalf("listed: %v", listed)
	}

	acting := decode(call("GET", identity, appSecret, actFor, ""), 200)
	grant := acting["mcp_grant"].(map[string]any)
	scopes, permissions := grant["scopes"].([]any), grant["permissions"].([]any)
	if acting["email"] != people["alice"] || grant["acting_for"] != alicePublic || grant["delegation_id"] != delegationID || grant["application_id"] != "example-app" ||
		grant["on_behalf_of"] != people["alice"] || len(scopes) != 1 || scopes[0] != "tokamak.usage.read" || len(permissions) != 1 || permissions[0] != insightsaccess.UsagePermission {
		t.Fatalf("acting by delegation (narrowed to the delegated scope): %v", acting)
	}
	if refused := decode(call("GET", identity, plainSecret, actFor, ""), 403); refused["code"] != "delegation_required" {
		t.Fatalf("token not issued to an application: %v", refused)
	}
	decode(call("DELETE", delegations+"/"+delegationID, session("mallory", people["mallory"]), nil, ""), 404)
	decode(call("DELETE", delegations+"/"+delegationID, session("alice", people["alice"]), nil, ""), 204)
	decode(call("GET", identity, appSecret, actFor, ""), 403)

	// Re-establish live consent: disable, not prior consent revocation, must
	// invalidate the application token and cannot resurrect it on re-enable.
	decode(call("POST", delegations, session("alice", people["alice"]), nil, `{"organization_id":"org_acme","application_id":"example-app","scopes":["tokamak.usage.read"]}`), 201)
	decode(call("GET", identity, appSecret, actFor, ""), 200)
	// Turning the application off revokes directory and app-bound MCP tokens.
	decode(call("PUT", apps, session("alice", people["alice"]), nil, `{"organization_id":911,"application_id":"example-app","enabled":false}`), 200)
	decode(call("GET", "/auth/directory/v1/events?cursor="+cursor, directory, nil, ""), 401)
	if d := orgDecisions(decode(call("POST", eligibility, aliceApp, nil, ""), 200)); d["org_acme"]["reason"] != "application_not_enabled" {
		t.Fatalf("after disable: %v", d)
	}
	decode(call("GET", identity, appSecret, actFor, ""), 401)
	decode(call("GET", identity, appSecret, nil, ""), 401)
	decode(call("GET", identity, plainSecret, nil, ""), 200)
	decode(call("POST", "/auth/mcp/service-tokens", session("alice", people["alice"]), nil,
		`{"organization_id":911,"name":"disabled-app","scopes":["tokamak.usage.read"],"application_id":"example-app"}`), 409)
	decode(call("PUT", apps, session("alice", people["alice"]), nil, `{"organization_id":911,"application_id":"example-app","enabled":true}`), 200)
	decode(call("POST", delegations, session("alice", people["alice"]), nil, `{"organization_id":"org_acme","application_id":"example-app","scopes":["tokamak.usage.read"]}`), 201)
	decode(call("GET", identity, appSecret, actFor, ""), 401)
	decode(call("GET", identity, plainSecret, nil, ""), 200)

	t.Run("every page proves authenticated application scope", func(t *testing.T) {
		decode(call("PUT", apps, session("alice", people["alice"]), nil, `{"organization_id":911,"application_id":"work-reports","enabled":true}`), 200)
		secrets := map[string]string{}
		for _, app := range []string{"example-app", "work-reports"} {
			issued := decode(call("POST", "/auth/apps/directory-tokens", session("alice", people["alice"]), nil,
				`{"organization_id":911,"application_id":"`+app+`","name":"scope-proof"}`), 201)
			secrets[app] = issued["secret"].(string)
		}
		assertScope := func(page map[string]any, app string) {
			t.Helper()
			if page["organization_id"] != "org_acme" || page["application_id"] != app {
				t.Fatalf("authenticated scope must be org_acme/%s: %v", app, page)
			}
		}
		for app, secret := range secrets {
			// A caller-supplied label must never replace the token's actual app.
			first := decode(call("GET", "/auth/directory/v1/members?limit=1&application_id=example-app", secret, nil, ""), 200)
			assertScope(first, app)
			emptyToken, err := json.Marshal(map[string]any{"a": int64(1 << 60), "w": first["watermark"]})
			if err != nil {
				t.Fatal(err)
			}
			empty := decode(call("GET", "/auth/directory/v1/members?page_token="+base64.RawURLEncoding.EncodeToString(emptyToken), secret, nil, ""), 200)
			assertScope(empty, app)
			if len(empty["members"].([]any)) != 0 || empty["complete"] != true {
				t.Fatalf("empty snapshot: %v", empty)
			}
			cursor := ""
			for pages := 0; ; pages++ {
				if pages > 100 {
					t.Fatal("feed did not finish")
				}
				page := decode(call("GET", "/auth/directory/v1/events?limit=1&application_id=example-app&cursor="+cursor, secret, nil, ""), 200)
				assertScope(page, app)
				cursor = page["cursor"].(string)
				if len(page["events"].([]any)) == 0 {
					break
				}
			}
		}
		// The realm client id intentionally differs from the registry app id.
		reportsToken := sign("alice", people["alice"], jwt.MapClaims{"azp": "reports-client", "aud": "reports-client"})
		reports := decode(call("POST", eligibility+"?application_id=example-app", reportsToken, nil, `{"organization_id":"org_acme"}`), 200)
		if app := reports["application"].(map[string]any); app["id"] != "work-reports" || app["client_id"] != "reports-client" {
			t.Fatalf("eligibility must reflect validated aud+azp, never requested label: %v", reports)
		}
		if orgDecisions(reports)["org_acme"]["result"] != "allow" {
			t.Fatalf("reports should be enabled: %v", reports)
		}
		decode(call("PUT", apps, session("alice", people["alice"]), nil, `{"organization_id":911,"application_id":"example-app","enabled":false}`), 200)
		for _, endpoint := range []string{"members", "events"} {
			decode(call("GET", "/auth/directory/v1/"+endpoint, secrets["example-app"], nil, ""), 401)
			assertScope(decode(call("GET", "/auth/directory/v1/"+endpoint, secrets["work-reports"], nil, ""), 200), "work-reports")
		}
		agents := decode(call("POST", eligibility, aliceApp, nil, `{"organization_id":"org_acme"}`), 200)
		if agents["application"].(map[string]any)["id"] != "example-app" || orgDecisions(agents)["org_acme"]["result"] != "deny" {
			t.Fatalf("example-app must deny after its own disable: %v", agents)
		}
		reports = decode(call("POST", eligibility, reportsToken, nil, `{"organization_id":"org_acme"}`), 200)
		if reports["application"].(map[string]any)["id"] != "work-reports" || orgDecisions(reports)["org_acme"]["result"] != "allow" {
			t.Fatalf("other enabled app must retain its actual scope: %v", reports)
		}
	})
}
