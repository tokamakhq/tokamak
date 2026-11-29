package httpapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/identity"
	authdatabase "tokamak/auth/internal/infrastructure/database"
	"tokamak/auth/internal/repository/postgres"
	"tokamak/contract/insightsaccess"
)

type mcpHTTPFixture struct {
	router http.Handler
	store  *postgres.Store
	db     *sql.DB
	cfg    Config
}

func newMCPHTTPFixture(testContext *testing.T) *mcpHTTPFixture {
	testContext.Helper()
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		testContext.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set")
	}
	schema := "mcp_reg_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx, cancel := context.WithCancel(context.Background())
	testContext.Cleanup(cancel)
	if err := authdatabase.RunMigrations(ctx, authdatabase.Config{DSN: dsn, Schema: schema}); err != nil {
		testContext.Fatal(err)
	}
	parsedDSN, err := url.Parse(dsn)
	if err != nil {
		testContext.Fatal(err)
	}
	query := parsedDSN.Query()
	query.Set("search_path", schema)
	parsedDSN.RawQuery = query.Encode()
	db, err := sql.Open("pgx", parsedDSN.String())
	if err != nil {
		testContext.Fatal(err)
	}
	testContext.Cleanup(func() { _, _ = db.Exec(`DROP SCHEMA "` + schema + `" CASCADE`); _ = db.Close() })
	cfg := Config{DBDSN: dsn, DBSchema: schema, JWTSecret: "test-only-signing-secret-at-least-32-bytes", JWTIssuer: "tokamak-auth", EncryptionSecret: "0123456789abcdef0123456789abcdef", MCP: application.MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test"}}
	store, err := postgres.OpenStore(ctx, postgres.StoreConfig{DSN: dsn, Schema: schema, JWTSecret: cfg.JWTSecret, JWTIssuer: cfg.JWTIssuer, EncryptionSecret: cfg.EncryptionSecret})
	if err != nil {
		testContext.Fatal(err)
	}
	testContext.Cleanup(func() { _ = store.Close() })
	router, err := NewRouter(ctx, cfg)
	if err != nil {
		testContext.Fatal(err)
	}
	return &mcpHTTPFixture{router: router, store: store, db: db, cfg: cfg}
}

func (f *mcpHTTPFixture) call(method, path, bearer, email, contentType, body, address string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	if email != "" {
		request.Header.Set(insightsaccess.EmailHeader, email)
	}
	if address != "" {
		request.RemoteAddr = address
	}
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, request)
	return recorder
}

func (f *mcpHTTPFixture) login(testContext *testing.T, subject, email string, orgID int64, role string) (identity.User, string) {
	testContext.Helper()
	user, err := f.store.UpsertUser(context.Background(), identity.ExternalIdentity{EmailVerified: true, Provider: "local", Issuer: f.cfg.JWTIssuer, Subject: subject, Email: email, Name: subject})
	if err != nil {
		testContext.Fatal(err)
	}
	if err := f.store.SyncMembershipMirror(context.Background(), orgID, user.ID, role); err != nil {
		testContext.Fatal(err)
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"iss": f.cfg.JWTIssuer, "sub": user.Subject, "type": "access", "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(f.cfg.JWTSecret))
	if err != nil {
		testContext.Fatal(err)
	}
	return user, token
}

func decodeMCP(testContext *testing.T, recorder *httptest.ResponseRecorder, expected int) map[string]any {
	testContext.Helper()
	if recorder.Code != expected {
		testContext.Fatalf("status=%d want=%d body=%s", recorder.Code, expected, recorder.Body.String())
	}
	var result map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		testContext.Fatalf("decode %q: %v", recorder.Body.String(), err)
	}
	return result
}

// AC1: a standard MCP client registers itself, starts an authorization with
// no organization_id, the member approves it for their personal organization
// (no MCP settings row: on by default), the client exchanges the code, and
// the resource resolves the grant without any email header.
func TestMCPStandardClientConnectsToPersonalOrganization(testContext *testing.T) {
	fixture := newMCPHTTPFixture(testContext)
	ctx := context.Background()
	if err := fixture.store.SyncOrganizationMirror(ctx, postgres.OrgMirror{ID: 951, PublicID: "org_personal_951", Slug: "personal-951", Name: "Ana's workspace", IsPersonal: true}); err != nil {
		testContext.Fatal(err)
	}
	user, login := fixture.login(testContext, "mcp-reg-ana", "ana@example.test", 951, "owner")

	metadata := decodeMCP(testContext, fixture.call("GET", "/.well-known/oauth-authorization-server", "", "", "", "", ""), 200)
	if metadata["registration_endpoint"] != "https://api.example.test/auth/mcp/register" {
		testContext.Fatalf("registration endpoint not advertised: %+v", metadata)
	}
	registration := decodeMCP(testContext, fixture.call("POST", "/auth/mcp/register", "", "", "application/json",
		`{"client_name":"Claude Code (tokamak)","redirect_uris":["http://localhost:53682/callback"],"grant_types":["authorization_code","refresh_token"],"response_types":["code"],"token_endpoint_auth_method":"none","scope":"tokamak.usage.read","software_id":"ignored"}`, "198.51.100.10:1"), 201)
	clientID, _ := registration["client_id"].(string)
	if !application.ValidRegisteredClientID(clientID) || registration["token_endpoint_auth_method"] != "none" || registration["client_id_issued_at"] == nil || registration["client_secret"] != nil {
		testContext.Fatalf("registration: %+v", registration)
	}

	verifier := strings.Repeat("w", 64)
	challenge := sha256.Sum256([]byte(verifier))
	resource := "https://api.example.test/v1/mcp"
	// The client's listener came up on another port than it registered.
	redirectURI := "http://localhost:61234/callback"
	authorize := url.Values{"client_id": {clientID}, "redirect_uri": {redirectURI}, "response_type": {"code"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"}, "resource": {resource}, "scope": {insightsaccess.UsageRead}, "state": {strings.Repeat("t", 32)}}
	redirect := fixture.call("GET", "/auth/mcp/authorize?"+authorize.Encode(), "", "", "", "", "")
	if redirect.Code != http.StatusFound || !strings.HasPrefix(redirect.Header().Get("Location"), "https://app.example.test/mcp/authorize?") {
		testContext.Fatalf("authorize redirect: %d %q %s", redirect.Code, redirect.Header().Get("Location"), redirect.Body.String())
	}
	forwarded, err := url.Parse(redirect.Header().Get("Location"))
	if err != nil || forwarded.Query().Get("client_id") != clientID || forwarded.Query().Get("state") != authorize.Get("state") {
		testContext.Fatalf("consent page lost the query: %v %v", forwarded, err)
	}

	client := decodeMCP(testContext, fixture.call("GET", "/auth/mcp/clients/"+clientID, login, "", "", "", ""), 200)
	if client["name"] != "Claude Code (tokamak)" || client["verified"] != false {
		testContext.Fatalf("client info: %+v", client)
	}
	decodeMCP(testContext, fixture.call("GET", "/auth/mcp/clients/"+clientID, "", "", "", "", ""), 401)
	decodeMCP(testContext, fixture.call("GET", "/auth/mcp/clients/tokamak-cli", login, "", "", "", ""), 200)
	decodeMCP(testContext, fixture.call("GET", "/auth/mcp/clients/"+application.RegisteredClientPrefix+"AAAAAAAAAAAAAAAAAAAAAA", login, "", "", "", ""), 404)

	settings := decodeMCP(testContext, fixture.call("GET", "/auth/mcp/config?organization_id=951", login, "", "", "", ""), 200)
	if settings["enabled"] != true || settings["registration_endpoint"] != "https://api.example.test/auth/mcp/register" {
		testContext.Fatalf("personal organization config: %+v", settings)
	}

	approval := map[string]any{"client_id": clientID, "redirect_uri": redirectURI, "response_type": "code", "code_challenge": authorize.Get("code_challenge"), "code_challenge_method": "S256", "resource": resource, "scope": insightsaccess.UsageRead, "state": authorize.Get("state"), "approve": true}
	body, _ := json.Marshal(approval)
	// Approval needs the organization the member chose.
	decodeMCP(testContext, fixture.call("POST", "/auth/mcp/authorize", login, "", "application/json", string(body), ""), 400)
	approval["organization_id"] = 951
	body, _ = json.Marshal(approval)
	approved := decodeMCP(testContext, fixture.call("POST", "/auth/mcp/authorize", login, "", "application/json", string(body), ""), 200)
	callback, err := url.Parse(approved["redirect_uri"].(string))
	if err != nil || callback.Host != "localhost:61234" || callback.Query().Get("code") == "" || callback.Query().Get("iss") != "https://api.example.test" {
		testContext.Fatalf("callback: %v %v", callback, err)
	}

	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID}, "resource": {resource}, "redirect_uri": {redirectURI}, "code": {callback.Query().Get("code")}, "code_verifier": {verifier}}
	token := decodeMCP(testContext, fixture.call("POST", "/auth/mcp/token", "", "", "application/x-www-form-urlencoded", form.Encode(), "198.51.100.10:2"), 200)
	access := token["access_token"].(string)
	resolved := decodeMCP(testContext, fixture.call("GET", "/api/auth/mcp/identity", access, "", "", "", ""), 200)
	if resolved["email"] != "ana@example.test" || resolved["organization_id"] != float64(951) || resolved["auth_method"] != "mcp" {
		testContext.Fatalf("identity: %+v", resolved)
	}
	mismatch := decodeMCP(testContext, fixture.call("GET", "/api/auth/mcp/identity", access, "someone@example.test", "", "", ""), 403)
	if mismatch["code"] != "email_mismatch" {
		testContext.Fatalf("mismatch: %+v", mismatch)
	}
	// A supplied blank email is an assertion, and a wrong one: only an
	// absent header means "the grant's account".
	for _, blank := range []string{"", "   "} {
		request := httptest.NewRequest(http.MethodGet, "/api/auth/mcp/identity", nil)
		request.Header.Set("Authorization", "Bearer "+access)
		request.Header[http.CanonicalHeaderKey(insightsaccess.EmailHeader)] = []string{blank}
		recorder := httptest.NewRecorder()
		fixture.router.ServeHTTP(recorder, request)
		if blankMismatch := decodeMCP(testContext, recorder, 403); blankMismatch["code"] != "email_mismatch" {
			testContext.Fatalf("blank email %q: %+v", blank, blankMismatch)
		}
	}
	decodeMCP(testContext, fixture.call("GET", "/api/auth/mcp/identity", access, "Ana@Example.test", "", "", ""), 200)

	var lastUsed sql.NullTime
	if err := fixture.db.QueryRow(`SELECT last_used_at FROM mcp_clients WHERE id = $1`, clientID).Scan(&lastUsed); err != nil || !lastUsed.Valid {
		testContext.Fatalf("client use not recorded: %v %v", lastUsed, err)
	}
	connections := decodeMCP(testContext, fixture.call("GET", "/auth/mcp/connections?organization_id=951", login, "", "", "", ""), 200)
	if list := connections["connections"].([]any); len(list) != 1 || list[0].(map[string]any)["client_id"] != clientID {
		testContext.Fatalf("connections: %+v", connections)
	}
	_ = user
}

// AC2 over HTTP: refused metadata, bodies and rates.
func TestMCPRegisterHTTPRefusals(testContext *testing.T) {
	previous, previousGlobal := mcpRegisterLimiter, mcpRegisterGlobalLimiter
	mcpRegisterLimiter, mcpRegisterGlobalLimiter = newRateLimiter(1000, time.Minute), newRateLimiter(1000, time.Minute)
	testContext.Cleanup(func() { mcpRegisterLimiter, mcpRegisterGlobalLimiter = previous, previousGlobal })
	fixture := newMCPHTTPFixture(testContext)
	for name, test := range map[string]struct {
		contentType, body string
		status            int
		code              string
	}{
		"confidential client": {"application/json", `{"redirect_uris":["http://127.0.0.1/cb"],"token_endpoint_auth_method":"client_secret_basic"}`, 400, "invalid_client_metadata"},
		"custom scheme":       {"application/json", `{"redirect_uris":["vscode://client/cb"]}`, 400, "invalid_redirect_uri"},
		"non-loopback http":   {"application/json", `{"redirect_uris":["http://client.example.test/cb"]}`, 400, "invalid_redirect_uri"},
		"eleven redirects":    {"application/json", `{"redirect_uris":["http://127.0.0.1/1","http://127.0.0.1/2","http://127.0.0.1/3","http://127.0.0.1/4","http://127.0.0.1/5","http://127.0.0.1/6","http://127.0.0.1/7","http://127.0.0.1/8","http://127.0.0.1/9","http://127.0.0.1/10","http://127.0.0.1/11"]}`, 400, "invalid_redirect_uri"},
		"oversized body":      {"application/json", `{"redirect_uris":["http://127.0.0.1/cb"],"client_uri":"` + strings.Repeat("a", 9000) + `"}`, 413, "invalid_client_metadata"},
		"not json":            {"application/x-www-form-urlencoded", `redirect_uris=http://127.0.0.1/cb`, 400, "invalid_client_metadata"},
		"two documents":       {"application/json", `{"redirect_uris":["http://127.0.0.1/cb"]} {}`, 400, "invalid_client_metadata"},
		"wrong field type":    {"application/json", `{"redirect_uris":"http://127.0.0.1/cb"}`, 400, "invalid_client_metadata"},
		"null auth method":    {"application/json", `{"redirect_uris":["http://127.0.0.1/cb"],"token_endpoint_auth_method":null}`, 400, "invalid_client_metadata"},
		"padded past the cap": {"application/json", `{"redirect_uris":["http://127.0.0.1/cb"]}` + strings.Repeat(" ", 9000), 413, "invalid_client_metadata"},
		"reserved query name": {"application/json", `{"redirect_uris":["https://client.example.test/cb?state=x"]}`, 400, "invalid_redirect_uri"},
	} {
		testContext.Run(name, func(testContext *testing.T) {
			result := decodeMCP(testContext, fixture.call("POST", "/auth/mcp/register", "", "", test.contentType, test.body, "198.51.100.20:1"), test.status)
			if result["error"] != test.code {
				testContext.Fatalf("error=%v want %s", result["error"], test.code)
			}
		})
	}
	var stored int
	if err := fixture.db.QueryRow(`SELECT count(*) FROM mcp_clients`).Scan(&stored); err != nil || stored != 0 {
		testContext.Fatalf("refused registrations stored: %d %v", stored, err)
	}
}

func TestMCPRegisterRateLimit(testContext *testing.T) {
	previous, previousGlobal := mcpRegisterLimiter, mcpRegisterGlobalLimiter
	mcpRegisterLimiter, mcpRegisterGlobalLimiter = newRateLimiter(2, time.Minute), newRateLimiter(3, time.Minute)
	testContext.Cleanup(func() { mcpRegisterLimiter, mcpRegisterGlobalLimiter = previous, previousGlobal })
	router := gin.New()
	if err := router.SetTrustedProxies(nil); err != nil {
		testContext.Fatal(err)
	}
	router.POST("/auth/mcp/register", func(c *gin.Context) { handleMCPRegister(c, nil) })
	for _, step := range []struct {
		address string
		status  int
	}{
		{"192.0.2.1:1", http.StatusServiceUnavailable}, // admitted; the unconfigured service answers
		{"192.0.2.1:2", http.StatusServiceUnavailable},
		{"192.0.2.1:3", http.StatusTooManyRequests}, // per address
		{"192.0.2.2:1", http.StatusServiceUnavailable},
		{"192.0.2.3:1", http.StatusTooManyRequests}, // global
	} {
		request := httptest.NewRequest(http.MethodPost, "/auth/mcp/register", strings.NewReader(`{"redirect_uris":["http://127.0.0.1/cb"]}`))
		request.Header.Set("Content-Type", "application/json")
		request.RemoteAddr = step.address
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		if recorder.Code != step.status {
			testContext.Fatalf("%s: status=%d want %d body=%s", step.address, recorder.Code, step.status, recorder.Body.String())
		}
		if recorder.Code == http.StatusTooManyRequests && recorder.Header().Get("Retry-After") != "60" {
			testContext.Fatal("missing Retry-After")
		}
	}
}

// A standard client may omit scope: the consent page receives the default
// (usage and insights, never summaries), and a present invalid scope is
// still refused. A registered https callback with a query keeps it through
// approval and denial.
func TestMCPAuthorizeScopeDefaultAndRegisteredQuery(testContext *testing.T) {
	fixture := newMCPHTTPFixture(testContext)
	ctx := context.Background()
	if err := fixture.store.SyncOrganizationMirror(ctx, postgres.OrgMirror{ID: 952, PublicID: "org_personal_952", Slug: "personal-952", Name: "Bo's workspace", IsPersonal: true}); err != nil {
		testContext.Fatal(err)
	}
	_, login := fixture.login(testContext, "mcp-reg-bo", "bo@example.test", 952, "owner")
	registeredURI := "https://client.example.test/callback?integration=tokamak"
	registration := decodeMCP(testContext, fixture.call("POST", "/auth/mcp/register", "", "", "application/json", `{"client_name":"Web client","redirect_uris":["`+registeredURI+`"]}`, "198.51.100.30:1"), 201)
	clientID := registration["client_id"].(string)
	if uris := registration["redirect_uris"].([]any); len(uris) != 1 || uris[0] != registeredURI {
		testContext.Fatalf("registered URIs: %+v", registration)
	}
	challenge := sha256.Sum256([]byte(strings.Repeat("v", 64)))
	authorize := url.Values{"client_id": {clientID}, "redirect_uri": {registeredURI}, "response_type": {"code"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"}, "resource": {"https://api.example.test/v1/mcp"}, "state": {strings.Repeat("q", 32)}}
	redirect := fixture.call("GET", "/auth/mcp/authorize?"+authorize.Encode(), "", "", "", "", "")
	forwarded, err := url.Parse(redirect.Header().Get("Location"))
	if redirect.Code != http.StatusFound || err != nil || forwarded.Query().Get("scope") != insightsaccess.UsageRead+" "+insightsaccess.InsightsRead || forwarded.Query().Get("redirect_uri") != registeredURI {
		testContext.Fatalf("scope-less authorize: %d %q %s", redirect.Code, redirect.Header().Get("Location"), redirect.Body.String())
	}
	invalid := url.Values{}
	for key, values := range authorize {
		invalid[key] = values
	}
	invalid.Set("scope", "tokamak.admin")
	decodeMCP(testContext, fixture.call("GET", "/auth/mcp/authorize?"+invalid.Encode(), "", "", "", "", ""), 400)
	// A supplied scope that does not decode is not an absent one: url.Values
	// would drop the pair and hand out the default scope.
	for _, malformed := range []string{"&scope=%zz", "&scope=&scope=%zz", "&scope=%E0%A4%A"} {
		refused := fixture.call("GET", "/auth/mcp/authorize?"+authorize.Encode()+malformed, "", "", "", "", "")
		if refused.Code != http.StatusBadRequest || refused.Header().Get("Location") != "" {
			testContext.Fatalf("malformed scope %q: %d %q", malformed, refused.Code, refused.Header().Get("Location"))
		}
	}

	approval := map[string]any{"client_id": clientID, "redirect_uri": registeredURI, "response_type": "code", "code_challenge": authorize.Get("code_challenge"), "code_challenge_method": "S256", "resource": authorize.Get("resource"), "state": authorize.Get("state"), "organization_id": 952, "approve": true}
	body, _ := json.Marshal(approval)
	approved := decodeMCP(testContext, fixture.call("POST", "/auth/mcp/authorize", login, "", "application/json", string(body), ""), 200)
	callback := approved["redirect_uri"].(string)
	parsed, err := url.Parse(callback)
	if err != nil || !strings.HasPrefix(callback, registeredURI+"&") || parsed.Query().Get("integration") != "tokamak" || parsed.Query().Get("code") == "" || parsed.Query().Get("state") != authorize.Get("state") {
		testContext.Fatalf("approval callback %q %v", callback, err)
	}
	var scopes string
	if err := fixture.db.QueryRow(`SELECT scopes::text FROM mcp_read_grants WHERE client_id = $1`, clientID).Scan(&scopes); err != nil || scopes != `["tokamak.usage.read", "tokamak.insights.read"]` {
		testContext.Fatalf("default grant scopes %s %v", scopes, err)
	}
	approval["approve"] = false
	delete(approval, "organization_id")
	body, _ = json.Marshal(approval)
	denied := decodeMCP(testContext, fixture.call("POST", "/auth/mcp/authorize", login, "", "application/json", string(body), ""), 200)
	if callback := denied["redirect_uri"].(string); !strings.HasPrefix(callback, registeredURI+"&") || !strings.Contains(callback, "error=access_denied") {
		testContext.Fatalf("denial callback %q", callback)
	}
}
