package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	authdatabase "tokamak/auth/internal/infrastructure/database"
)

func TestOrganizationApprovalAndCLIKeyProvenanceOverHTTP(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set")
	}
	schema := "cli_http_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := authdatabase.RunMigrations(ctx, authdatabase.Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatal(err)
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := sql.Open("pgx", dsn+sep+"search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(fmt.Sprintf(`DROP SCHEMA %q CASCADE`, schema)); _ = db.Close() })
	var user int64
	err = db.QueryRow(`INSERT INTO users(issuer,subject,email,name) VALUES('tokamak-auth','cli-http','cli@example.invalid','CLI test') RETURNING id`).Scan(&user)
	if err != nil {
		t.Fatal(err)
	}
	var one, two int64
	if err = db.QueryRow(`INSERT INTO organizations(public_id,name) VALUES('org_0000000000000001','One') RETURNING id`).Scan(&one); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(`INSERT INTO organizations(public_id,name) VALUES('org_0000000000000002','Two') RETURNING id`).Scan(&two); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO memberships(organization_id,user_id,role_name,status) VALUES($1,$3,'owner','active'),($2,$3,'owner','active')`, one, two, user); err != nil {
		t.Fatal(err)
	}
	cfg := Config{DBDSN: dsn, DBSchema: schema, JWTSecret: "test-only-signing-secret", JWTIssuer: "tokamak-auth", EncryptionSecret: "0123456789abcdef0123456789abcdef"}
	router, err := NewRouter(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"type": "access", "iss": "tokamak-auth", "sub": "cli-http", "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(cfg.JWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	call := func(path, bearer, body string) (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		router.ServeHTTP(rec, req)
		var result map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatalf("%s invalid JSON status=%d", path, rec.Code)
		}
		return rec.Code, result
	}
	code, session := call("/auth/cli/sessions", "", fmt.Sprintf(`{"code_challenge":%q,"installation_id":"11111111-1111-4111-8111-111111111111","client_name":"server-one"}`, testCLIChallenge()))
	if code != 201 {
		t.Fatalf("session status=%d", code)
	}
	approval := func(org int64) string {
		return fmt.Sprintf(`{"user_code":%q,"approve":true,"organization_id":%d}`, session["user_code"], org)
	}
	if code, _ = call("/auth/cli/sessions/approve", token, approval(0)); code != 400 {
		t.Fatalf("ambiguous payer status=%d", code)
	}
	if code, _ = call("/auth/cli/sessions/approve", token, approval(two)); code != 200 {
		t.Fatalf("selected payer status=%d", code)
	}
	code, claim := call("/auth/cli/sessions/token", "", fmt.Sprintf(`{"session_id":%q,"code_verifier":%q}`, session["session_id"], testCLIVerifier))
	if code != 200 {
		t.Fatalf("claim status=%d: %v", code, claim["error"])
	}
	key := claim["api_key"].(map[string]any)
	if key["organization_id"] != float64(two) || key["source"] != "cli" {
		t.Fatal("claim lost selected organization or source")
	}
	secret := key["key"].(string)
	create := fmt.Sprintf(`{"name":"second","organization_id":%d,"installation_id":"22222222-2222-4222-8222-222222222222"}`, two)
	if code, _ = call("/auth/cli/api-keys", secret, create); code != 401 {
		t.Fatalf("inference key minted a CLI key: status=%d", code)
	}
	if code, _ = call("/api/auth/cli/api-keys", token, create); code != 201 {
		t.Fatalf("account login could not create CLI key: status=%d", code)
	}
	invalid := fmt.Sprintf(`{"organization_id":%d,"installation_id":"33333333-3333-4333-8333-333333333333","client_name":%q}`, two, strings.Repeat("x", 129))
	if code, _ = call("/auth/cli/api-keys", token, invalid); code != 400 {
		t.Fatalf("invalid device metadata status=%d", code)
	}
	code, manual := call("/auth/api-keys", token, fmt.Sprintf(`{"name":"spoof","organization_id":%d,"source":"cli","is_system":true}`, one))
	if code != 201 || manual["source"] != "manual" || manual["is_system"] == true {
		t.Fatalf("public caller controlled key provenance, status=%d source=%v", code, manual["source"])
	}
}
