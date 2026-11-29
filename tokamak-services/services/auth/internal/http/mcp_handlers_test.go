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
	"strconv"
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

func TestMCPTokenRateLimitsIsolateClients(testContext *testing.T) {
	previousClient, previousGlobal := mcpOAuthLimiter, mcpOAuthGlobalLimiter
	mcpOAuthLimiter, mcpOAuthGlobalLimiter = newRateLimiter(2, time.Minute), newRateLimiter(4, time.Minute)
	testContext.Cleanup(func() {
		mcpOAuthLimiter, mcpOAuthGlobalLimiter = previousClient, previousGlobal
	})
	router := gin.New()
	if err := router.SetTrustedProxies(nil); err != nil {
		testContext.Fatal(err)
	}
	router.POST("/auth/mcp/token", func(c *gin.Context) { handleMCPToken(c, nil) })
	for _, requestCase := range []struct {
		address string
		status  int
	}{
		{"192.0.2.1:1001", http.StatusBadRequest},
		{"192.0.2.1:1002", http.StatusBadRequest},
		{"192.0.2.1:1003", http.StatusTooManyRequests},
		{"192.0.2.2:1001", http.StatusBadRequest},
		{"192.0.2.3:1001", http.StatusBadRequest},
		{"192.0.2.4:1001", http.StatusTooManyRequests},
	} {
		request := httptest.NewRequest(http.MethodPost, "/auth/mcp/token", nil)
		request.RemoteAddr = requestCase.address
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		if recorder.Code != requestCase.status {
			testContext.Fatalf("client=%s status=%d want=%d", requestCase.address, recorder.Code, requestCase.status)
		}
		if recorder.Code == http.StatusTooManyRequests && recorder.Header().Get("Retry-After") != "60" {
			testContext.Fatal("missing retry delay")
		}
	}
}

func TestMCPHTTPGrantLifecycle(testContext *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		testContext.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set")
	}
	schema := "mcp_http_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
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
	defer store.Close()
	if err := store.SyncOrganizationMirror(ctx, postgres.OrgMirror{ID: 901, PublicID: "org_mcp_http", Name: "MCP HTTP", Slug: "mcp-http"}); err != nil {
		testContext.Fatal(err)
	}
	router, err := NewRouter(ctx, cfg)
	if err != nil {
		testContext.Fatal(err)
	}
	call := func(method, path, bearer, email, contentType, body string) *httptest.ResponseRecorder {
		testContext.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Content-Type", contentType)
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		// An empty email means no header: a present blank one is an
		// assertion (see TestMCPStandardClientConnectsToPersonalOrganization).
		if email != "" {
			request.Header.Set(insightsaccess.EmailHeader, email)
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}
	decode := func(testContext *testing.T, recorder *httptest.ResponseRecorder, expected int) map[string]any {
		testContext.Helper()
		if recorder.Code != expected {
			testContext.Fatalf("status=%d want=%d body=%s", recorder.Code, expected, recorder.Body.String())
		}
		var result map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
			testContext.Fatal(err)
		}
		return result
	}
	metadata := decode(testContext, call("GET", "/.well-known/oauth-authorization-server", "", "", "", ""), 200)
	if metadata["issuer"] != cfg.MCP.PublicURL {
		testContext.Fatalf("issuer=%v", metadata["issuer"])
	}
	resource := cfg.MCP.PublicURL + "/v1/mcp"
	metadata = decode(testContext, call("GET", "/.well-known/oauth-protected-resource/v1/mcp", "", "", "", ""), 200)
	if metadata["resource"] != resource {
		testContext.Fatal("resource mismatch")
	}
	for _, role := range []string{"owner", "admin", "billing_admin", "member"} {
		testContext.Run(role, func(testContext *testing.T) {
			email := role + "@example.test"
			user, err := store.UpsertUser(ctx, identity.ExternalIdentity{EmailVerified: true, Provider: "local", Issuer: cfg.JWTIssuer, Subject: "mcp-http-" + role, Email: email, Name: role})
			if err != nil {
				testContext.Fatal(err)
			}
			if err := store.SyncMembershipMirror(ctx, 901, user.ID, role); err != nil {
				testContext.Fatal(err)
			}
			login, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"iss": cfg.JWTIssuer, "sub": user.Subject, "type": "access", "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(cfg.JWTSecret))
			if err != nil {
				testContext.Fatal(err)
			}
			verifier := strings.Repeat("v", 64)
			configuration := decode(testContext, call("GET", "/auth/mcp/config?organization_id=901", login, "", "", ""), 200)
			if role == "owner" && configuration["enabled"] != false {
				testContext.Fatal("MCP must default off for an organization")
			}
			settingsStatus := 403
			if role == "owner" || role == "admin" {
				settingsStatus = 200
			}
			decode(testContext, call("PUT", "/auth/mcp/organization-settings", login, "", "application/json", `{"organization_id":901,"enabled":true}`), settingsStatus)
			decode(testContext, call("PUT", "/auth/mcp/organization-settings", login, "", "application/json", `{"organization_id":902,"enabled":true}`), 403)
			challenge := sha256.Sum256([]byte(verifier))
			authorization := map[string]any{"client_id": "tokamak-cli", "redirect_uri": "http://127.0.0.1:31323/callback", "response_type": "code", "code_challenge": base64.RawURLEncoding.EncodeToString(challenge[:]), "code_challenge_method": "S256", "resource": resource, "scope": insightsaccess.UsageRead + " " + insightsaccess.InsightsRead, "state": strings.Repeat("s", 32), "organization_id": 901, "approve": true}
			body, _ := json.Marshal(authorization)
			decode(testContext, call("POST", "/auth/mcp/authorize", "", "", "application/json", string(body)), 401)
			decode(testContext, call("POST", "/auth/mcp/authorize", login, "", "application/json", string(body)+` {}`), 400)
			approval := decode(testContext, call("POST", "/auth/mcp/authorize", login, "", "application/json", string(body)), 200)
			redirect, err := url.Parse(approval["redirect_uri"].(string))
			if err != nil {
				testContext.Fatal(err)
			}
			if redirect.Query().Get("iss") != cfg.MCP.PublicURL || redirect.Query().Get("state") != authorization["state"] {
				testContext.Fatal("OAuth response binding missing")
			}
			form := url.Values{"grant_type": {"authorization_code"}, "client_id": {"tokamak-cli"}, "resource": {resource}, "redirect_uri": {authorization["redirect_uri"].(string)}, "code": {redirect.Query().Get("code")}, "code_verifier": {verifier}}
			decode(testContext, call("POST", "/auth/mcp/token", "", "", "application/x-www-form-urlencoded", form.Encode()+"&client_id=other"), 400)
			token := decode(testContext, call("POST", "/auth/mcp/token", "", "", "application/x-www-form-urlencoded", form.Encode()), 200)
			access := token["access_token"].(string)
			decode(testContext, call("PUT", "/auth/mcp/organization-settings", access, email, "application/json", `{"organization_id":901,"enabled":false}`), 401)
			mismatch := decode(testContext, call("GET", "/api/auth/mcp/identity", access, "victim@example.test", "", ""), 403)
			if mismatch["code"] != "email_mismatch" {
				testContext.Fatalf("mismatched email: %+v", mismatch)
			}
			// A standard MCP client sends no email: the grant names the account.
			decode(testContext, call("GET", "/api/auth/mcp/identity", access, "", "", ""), 200)
			resolved := decode(testContext, call("GET", "/api/auth/mcp/identity", access, email, "", ""), 200)
			if resolved["email_verified"] != true {
				testContext.Fatal("verified email was not projected into delegation identity")
			}
			grant := resolved["mcp_grant"].(map[string]any)
			permissions := grant["permissions"].([]any)
			if role == "member" && len(permissions) != 0 || role == "billing_admin" && (len(permissions) != 1 || permissions[0] != insightsaccess.UsagePermission) || (role == "owner" || role == "admin") && len(permissions) != 2 {
				testContext.Fatalf("wrong permissions: %+v", permissions)
			}
			if resolved["id"] != strconv.FormatInt(user.ID, 10) || resolved["organization_id"] != float64(901) {
				testContext.Fatal("wrong identity binding")
			}
			decode(testContext, call("GET", "/api/auth/mcp/identity", login, email, "", ""), 401)
			ordinary := call("GET", "/api/auth/identity", access, email, "", "")
			if ordinary.Code != 401 {
				testContext.Fatalf("MCP credential on ordinary identity: %d", ordinary.Code)
			}
			connections := decode(testContext, call("GET", "/auth/mcp/connections?organization_id=901", login, "", "", ""), 200)
			if len(connections["connections"].([]any)) != 1 || strings.Contains(string(mustJSON(testContext, connections)), access) {
				testContext.Fatal("unsafe connections listing")
			}
			revoked := call("DELETE", "/auth/mcp/connections/"+token["grant_id"].(string), login, "", "", "")
			if revoked.Code != 204 {
				testContext.Fatalf("revoke status %d", revoked.Code)
			}
			decode(testContext, call("GET", "/api/auth/mcp/identity", access, email, "", ""), 401)
			decode(testContext, call("DELETE", "/auth/mcp/connections/"+uuid.NewString(), login, "", "", ""), 404)
		})
	}
}

func mustJSON(testContext *testing.T, value any) []byte {
	testContext.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		testContext.Fatal(err)
	}
	return encoded
}

func TestMCPEnabledRequiresDatabase(testContext *testing.T) {
	_, err := NewRouter(context.Background(), Config{MCP: application.MCPConfig{PublicURL: "https://api.example.test", AppURL: "https://app.example.test"}})
	if err == nil {
		testContext.Fatal("MCP enabled without a database")
	}
}
