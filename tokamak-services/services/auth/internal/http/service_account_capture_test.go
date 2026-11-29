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

// TestAgentCaptureModeOverHTTP covers an agent's data-capture ceiling (auth
// the schema) through the real router and store: it is set at creation or by
// whoever manages the agent, refused to anyone else, validated, audited, and
// read live by the agent key's identity, which is what the gateway mints.
func TestAgentCaptureModeOverHTTP(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set")
	}
	schema := "agents_capture_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var orgID int64
	if err := db.QueryRow(`INSERT INTO organizations(public_id,name) VALUES('org_0000000000000201','Acme') RETURNING id`).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	const teamID = 77
	person := func(subject, role string) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRow(`INSERT INTO users(issuer,subject,email,name,active_organization_id) VALUES('tokamak-auth',$1,$1||'@example.invalid',$1,$2) RETURNING id`, subject, orgID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		mustExec(`INSERT INTO memberships(organization_id,user_id,role_name,status) VALUES($1,$2,$3,'active')`, orgID, id, role)
		mustExec(`INSERT INTO rbac_assignments(public_id,principal_kind,principal_id,role_id,scope_kind,scope_id,organization_id)
SELECT 'rba_'||replace(gen_random_uuid()::text,'-',''),'user',$1::text,r.id,'org',$2,$2
FROM rbac_role_definitions r WHERE r.name=$3 AND r.scope_kind='org' AND r.organization_id IS NULL`, fmt.Sprint(id), orgID, role)
		return id
	}
	owner := person("owner", "owner")
	lead := person("lead", "member")
	person("member", "member")
	for user, role := range map[int64]string{owner: "owner", lead: "admin"} {
		mustExec(`INSERT INTO rbac_assignments(public_id,principal_kind,principal_id,role_id,scope_kind,scope_id,organization_id)
SELECT 'rba_'||replace(gen_random_uuid()::text,'-',''),'user',$1::text,r.id,'team',$2,$3
FROM rbac_role_definitions r WHERE r.name=$4 AND r.scope_kind='team' AND r.organization_id IS NULL`, fmt.Sprint(user), teamID, orgID, role)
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
	asOwner, asLead, asMember := cred{bearer: session("owner")}, cred{bearer: session("lead")}, cred{bearer: session("member")}
	agentOf := func(body map[string]any) map[string]any { return body["agent"].(map[string]any) }
	identityCap := func(secret string) any {
		t.Helper()
		code, ident := call(cred{apiKey: secret}, http.MethodGet, "/api/auth/identity", "")
		if code != 200 {
			t.Fatalf("agent identity = %d %v", code, ident)
		}
		return ident["capture_cap"]
	}

	// The default is inherit, and the agent key's identity says so.
	code, inherit := call(asOwner, http.MethodPost, "/auth/service-accounts", `{"name":"pr-reviewer","first_key":{"name":"ci","expires_in_days":30}}`)
	if code != 201 || agentOf(inherit)["capture_mode"] != "inherit" {
		t.Fatalf("default create = %d %v", code, inherit)
	}
	if got := identityCap(inherit["secret"].(string)); got != "inherit" {
		t.Fatalf("default identity capture_cap = %v", got)
	}

	// An agent can be created with capture off, so not one request is
	// recorded before somebody remembers to change it.
	code, created := call(asLead, http.MethodPost, "/auth/service-accounts",
		`{"name":"payroll-sync","team_id":77,"capture_mode":"off","first_key":{"name":"ci","expires_in_days":30}}`)
	if code != 201 || agentOf(created)["capture_mode"] != "off" {
		t.Fatalf("create with capture off = %d %v", code, created)
	}
	agentID, secret := agentOf(created)["id"].(string), created["secret"].(string)
	if got := identityCap(secret); got != "off" {
		t.Fatalf("identity capture_cap = %v, want off", got)
	}
	if code, body := call(asOwner, http.MethodPost, "/auth/service-accounts", `{"name":"bad-cap","capture_mode":"full"}`); code != 400 || body["code"] != "invalid_capture_mode" {
		t.Fatalf("unknown capture mode on create = %d %v", code, body)
	}

	revision := func() int {
		_, got := call(asOwner, http.MethodGet, "/auth/service-accounts/"+agentID, "")
		return int(agentOf(got)["revision"].(float64))
	}
	patch := func(who cred, body string) (int, map[string]any) {
		return call(who, http.MethodPatch, "/auth/service-accounts/"+agentID, fmt.Sprintf(`{"expected_revision":%d,%s}`, revision(), body))
	}

	// A member cannot change it; an unknown value is refused; the team's
	// admin, who manages the agent, can. The key's identity follows at once.
	if code, body := patch(asMember, `"capture_mode":"inherit"`); code != 403 || body["code"] != "permission_denied" {
		t.Fatalf("member patch capture = %d %v", code, body)
	}
	if code, body := patch(asLead, `"capture_mode":"everything"`); code != 400 || body["code"] != "invalid_capture_mode" {
		t.Fatalf("unknown capture mode = %d %v", code, body)
	}
	if code, body := patch(asLead, `"capture_mode":"metadata_only"`); code != 200 || agentOf(body)["capture_mode"] != "metadata_only" {
		t.Fatalf("lead patch capture = %d %v", code, body)
	}
	if got := identityCap(secret); got != "metadata_only" {
		t.Fatalf("identity after patch = %v, want metadata_only", got)
	}
	// The revision CAS covers it like any edit.
	stale := fmt.Sprintf(`{"expected_revision":%d,"capture_mode":"off"}`, revision()-1)
	if code, body := call(asLead, http.MethodPatch, "/auth/service-accounts/"+agentID, stale); code != 409 || body["code"] != "revision_stale" {
		t.Fatalf("stale capture patch = %d %v", code, body)
	}
	// Editing the purpose leaves the ceiling alone.
	if code, body := patch(asLead, `"description":"Reconciles payroll exports."`); code != 200 || agentOf(body)["capture_mode"] != "metadata_only" {
		t.Fatalf("description patch = %d %v", code, body)
	}
	if code, body := patch(asOwner, `"capture_mode":"inherit"`); code != 200 || agentOf(body)["capture_mode"] != "inherit" {
		t.Fatalf("owner raise to inherit = %d %v", code, body)
	}
	if got := identityCap(secret); got != "inherit" {
		t.Fatalf("identity after raise = %v, want inherit", got)
	}

	// Every change is its own audit event naming both values; an edit that
	// does not touch the ceiling records none.
	_, activity := call(asOwner, http.MethodGet, "/auth/service-accounts/"+agentID+"/activity", "")
	var changes []string
	for _, e := range activity["events"].([]any) {
		ev := e.(map[string]any)
		if ev["action"] != "service_account.capture_mode_changed" {
			continue
		}
		d := ev["detail"].(map[string]any)
		changes = append(changes, fmt.Sprintf("%v>%v", d["from"], d["to"]))
	}
	if strings.Join(changes, ",") != "metadata_only>inherit,off>metadata_only" {
		t.Fatalf("capture audit events (newest first) = %v", changes)
	}
}
