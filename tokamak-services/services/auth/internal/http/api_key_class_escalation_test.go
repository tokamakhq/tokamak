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

// TestInferenceKeyCannotMintManagementKey pins the boundary a deep scan of
// staging found open: the gateway refuses an inference key on management
// routes ("use a management-class key or a session"), but POST /auth/api-keys
// is an account route the gateway does not class-gate. Without a check here an
// inference key could mint a MANAGEMENT key and walk straight through that
// wall. A human session may mint either class; a management key may mint one
// (rotation); only an inference key is refused a management mint.
func TestInferenceKeyCannotMintManagementKey(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set")
	}
	schema := "keyclass_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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

	var orgID int64
	if err := db.QueryRow(`INSERT INTO organizations(public_id,name) VALUES('org_0000000000000201','Acme') RETURNING id`).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	var ownerID int64
	if err := db.QueryRow(`INSERT INTO users(issuer,subject,email,name,active_organization_id) VALUES('tokamak-auth','owner','owner@example.invalid','owner',$1) RETURNING id`, orgID).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO memberships(organization_id,user_id,role_name,status) VALUES($1,$2,'owner','active')`, orgID, ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO rbac_assignments(public_id,principal_kind,principal_id,role_id,scope_kind,scope_id,organization_id)
SELECT 'rba_'||replace(gen_random_uuid()::text,'-',''),'user',$1::text,r.id,'org',$2,$2
FROM rbac_role_definitions r WHERE r.name='owner' AND r.scope_kind='org' AND r.organization_id IS NULL`, fmt.Sprint(ownerID), orgID); err != nil {
		t.Fatal(err)
	}

	cfg := Config{DBDSN: dsn, DBSchema: schema, JWTSecret: "test-only-signing-secret", JWTIssuer: "tokamak-auth", EncryptionSecret: "0123456789abcdef0123456789abcdef"}
	router, err := NewRouter(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	session := func(subject string) string {
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"type": "access", "iss": "tokamak-auth", "sub": subject, "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(cfg.JWTSecret))
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	type cred struct{ bearer, apiKey string }
	call := func(c cred, method, path, body string) (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if c.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+c.bearer)
		}
		if c.apiKey != "" {
			req.Header.Set("X-API-Key", c.apiKey)
		}
		router.ServeHTTP(rec, req)
		out := map[string]any{}
		if rec.Body.Len() > 0 {
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
		}
		return rec.Code, out
	}
	ownerSession := cred{bearer: session("owner")}

	mint := func(by cred, name, kind string) (int, map[string]any) {
		body := fmt.Sprintf(`{"name":%q,"kind":%q}`, name, kind)
		return call(by, http.MethodPost, "/auth/api-keys", body)
	}
	secretOf := func(body map[string]any) string {
		s, _ := body["key"].(string)
		return s
	}

	// The owner's human session mints an inference key (the default class) and
	// a management key — both allowed.
	code, body := mint(ownerSession, "owner-inference", "inference")
	if code != http.StatusCreated || body["kind"] != "inference" {
		t.Fatalf("session mint inference = %d %v", code, body)
	}
	inferenceKey := cred{apiKey: secretOf(body)}
	if inferenceKey.apiKey == "" {
		t.Fatalf("no inference secret returned: %v", body)
	}
	code, body = mint(ownerSession, "owner-management", "management")
	if code != http.StatusCreated || body["kind"] != "management" {
		t.Fatalf("session mint management = %d %v", code, body)
	}
	managementKey := cred{apiKey: secretOf(body)}
	if managementKey.apiKey == "" {
		t.Fatalf("no management secret returned: %v", body)
	}

	// The escalation: the inference key tries to mint a management key. Refused.
	code, body = mint(inferenceKey, "escalation", "management")
	if code != http.StatusForbidden || body["code"] != "inference_key_cannot_mint_management" {
		t.Fatalf("inference key minting management = %d %v, want 403 inference_key_cannot_mint_management", code, body)
	}

	// The guard is narrow, not a blanket ban on API-key mints:
	//   - an inference key may still mint an inference key (no privilege gain)
	//   - a management key may mint a management key (rotation)
	if code, body := mint(inferenceKey, "inference-sibling", "inference"); code != http.StatusCreated || body["kind"] != "inference" {
		t.Fatalf("inference key minting inference = %d %v, want 201", code, body)
	}
	if code, body := mint(managementKey, "management-rotation", "management"); code != http.StatusCreated || body["kind"] != "management" {
		t.Fatalf("management key minting management (rotation) = %d %v, want 201", code, body)
	}
}
