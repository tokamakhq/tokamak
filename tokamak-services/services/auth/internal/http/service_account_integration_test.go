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

// TestAgentsOverHTTP walks the whole agent lifecycle through the
// real router and store: who may create, what an agent key may reach, and
// that the agent survives its creator leaving.
func TestAgentsOverHTTP(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set")
	}
	schema := "agents_http_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
	var orgID, otherOrgID int64
	if err := db.QueryRow(`INSERT INTO organizations(public_id,name) VALUES('org_0000000000000101','Acme') RETURNING id`).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`INSERT INTO organizations(public_id,name) VALUES('org_0000000000000102','Other') RETURNING id`).Scan(&otherOrgID); err != nil {
		t.Fatal(err)
	}
	const teamID = 77
	person := func(subject, role string, org int64) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRow(`INSERT INTO users(issuer,subject,email,name,active_organization_id) VALUES('tokamak-auth',$1,$1||'@example.invalid',$1,$2) RETURNING id`, subject, org).Scan(&id); err != nil {
			t.Fatal(err)
		}
		mustExec(`INSERT INTO memberships(organization_id,user_id,role_name,status) VALUES($1,$2,$3,'active')`, org, id, role)
		mustExec(`INSERT INTO rbac_assignments(public_id,principal_kind,principal_id,role_id,scope_kind,scope_id,organization_id)
SELECT 'rba_'||replace(gen_random_uuid()::text,'-',''),'user',$1::text,r.id,'org',$2,$2
FROM rbac_role_definitions r WHERE r.name=$3 AND r.scope_kind='org' AND r.organization_id IS NULL`, fmt.Sprint(id), org, role)
		return id
	}
	teamRole := func(user int64, role string, team, org int64) {
		t.Helper()
		mustExec(`INSERT INTO rbac_assignments(public_id,principal_kind,principal_id,role_id,scope_kind,scope_id,organization_id)
SELECT 'rba_'||replace(gen_random_uuid()::text,'-',''),'user',$1::text,r.id,'team',$2,$3
FROM rbac_role_definitions r WHERE r.name=$4 AND r.scope_kind='team' AND r.organization_id IS NULL`, fmt.Sprint(user), team, org, role)
	}
	owner := person("owner", "owner", orgID)
	// lead is an org MEMBER who is an admin of team 77, and also of team 99,
	// which belongs to the other organization. otherLead admins team 88.
	lead := person("lead", "member", orgID)
	otherLead := person("other-lead", "member", orgID)
	person("member", "member", orgID)
	outsider := person("outsider", "admin", otherOrgID)
	// A team exists in an org when it has a team-scope assignment there: that
	// is how auth knows a team (core owns the team itself).
	teamRole(owner, "owner", teamID, orgID)
	teamRole(lead, "admin", teamID, orgID)
	teamRole(otherLead, "owner", 88, orgID)
	teamRole(outsider, "owner", 99, otherOrgID)
	teamRole(lead, "admin", 99, otherOrgID)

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
	asOwner, asLead := cred{bearer: session("owner")}, cred{bearer: session("lead")}
	asOtherLead := cred{bearer: session("other-lead")}
	asMember, asOutsider := cred{bearer: session("member")}, cred{bearer: session("outsider")}
	ids := func(v any) string { return fmt.Sprint(v) }

	// A member sees the list but cannot create, not even in a team.
	if code, body := call(asMember, http.MethodGet, "/auth/service-accounts", ""); code != 200 || body["can_manage"] != false || body["can_manage_org_agents"] != false {
		t.Fatalf("member list = %d %v", code, body)
	}
	for _, req := range []string{`{"name":"nope"}`, `{"name":"nope","team_id":77}`} {
		if code, body := call(asMember, http.MethodPost, "/auth/service-accounts", req); code != 403 || body["code"] != "permission_denied" {
			t.Fatalf("member create %s = %d %v", req, code, body)
		}
	}

	// Authority follows the owner. The org owner reaches the organization and
	// every team; the lead of team 77 reaches team 77 only.
	if code, body := call(asOwner, http.MethodGet, "/auth/service-accounts", ""); code != 200 || body["can_manage_org_agents"] != true || ids(body["manageable_team_ids"]) != "[]" {
		t.Fatalf("owner list = %d %v", code, body)
	}
	if code, body := call(asLead, http.MethodGet, "/auth/service-accounts", ""); code != 200 || body["can_manage"] != true ||
		body["can_manage_org_agents"] != false || ids(body["manageable_team_ids"]) != "[77]" {
		t.Fatalf("team lead list = %d %v", code, body)
	}
	// The lead is refused an organization agent, another team of the org, and
	// a team they lead in a DIFFERENT organization (team ids are global).
	for _, req := range []string{`{"name":"lead-org-bot"}`, `{"name":"lead-other-team","team_id":88}`, `{"name":"lead-foreign-team","team_id":99}`} {
		if code, body := call(asLead, http.MethodPost, "/auth/service-accounts", req); code != 403 || body["code"] != "permission_denied" {
			t.Fatalf("team lead create %s = %d %v", req, code, body)
		}
	}

	// The team lead creates an agent in their own team, with its first key.
	create := `{"name":"Release-Bot","description":"Cuts release notes.","team_id":77,"first_key":{"name":"ci","expires_in_days":30}}`
	code, created := call(asLead, http.MethodPost, "/auth/service-accounts", create)
	if code != 201 || created["agent"].(map[string]any)["can_manage"] != true {
		t.Fatalf("team lead create = %d %v", code, created)
	}
	agent := created["agent"].(map[string]any)
	agentID := agent["id"].(string)
	secret := created["secret"].(string)
	if agent["name"] != "release-bot" || agent["team_id"].(float64) != teamID || !strings.HasPrefix(agentID, "sa_") || secret == "" {
		t.Fatalf("created agent = %v secret=%q", agent, secret)
	}
	if _, declared := agent["runtime"]; declared {
		t.Fatalf("an agent declares no runtime: %v", agent)
	}
	if exp, _ := time.Parse(time.RFC3339Nano, created["key"].(map[string]any)["expires_at"].(string)); exp.After(time.Now().Add(31 * 24 * time.Hour)) {
		t.Fatalf("first key expiry %v is past the requested 30 days", exp)
	}
	if code, body := call(asLead, http.MethodPost, "/auth/service-accounts", create); code != 409 || body["code"] != "name_taken" {
		t.Fatalf("duplicate name = %d %v", code, body)
	}

	// Only org owners and admins create organization agents.
	code, orgBot := call(asOwner, http.MethodPost, "/auth/service-accounts", `{"name":"org-bot","first_key":{"name":"ci","expires_in_days":30}}`)
	if code != 201 {
		t.Fatalf("owner org agent create = %d %v", code, orgBot)
	}
	orgBotID := orgBot["agent"].(map[string]any)["id"].(string)

	// Each agent tells the caller whether they may manage it.
	_, leadList := call(asLead, http.MethodGet, "/auth/service-accounts", "")
	for _, a := range leadList["agents"].([]any) {
		row := a.(map[string]any)
		if want := row["id"] == agentID; row["can_manage"] != want {
			t.Fatalf("team lead can_manage on %v = %v, want %v", row["name"], row["can_manage"], want)
		}
	}

	// The lead manages their team's agent...
	if code, _ := call(asLead, http.MethodGet, "/auth/service-accounts/"+agentID+"/keys", ""); code != 200 {
		t.Fatalf("team lead keys = %d", code)
	}
	if code, _ := call(asLead, http.MethodGet, "/auth/service-accounts/"+agentID+"/activity", ""); code != 200 {
		t.Fatalf("team lead activity = %d", code)
	}
	_, leadGot := call(asLead, http.MethodGet, "/auth/service-accounts/"+agentID, "")
	if leadGot["can_manage"] != true {
		t.Fatalf("team lead get own team agent = %v", leadGot)
	}
	leadRev := leadGot["agent"].(map[string]any)["revision"].(float64)
	if code, body := call(asLead, http.MethodPatch, "/auth/service-accounts/"+agentID, fmt.Sprintf(`{"expected_revision":%d,"description":"Cuts release notes for team 77."}`, int(leadRev))); code != 200 {
		t.Fatalf("team lead patch = %d %v", code, body)
	}
	for _, step := range []string{"disable", "enable"} {
		if code, _ := call(asLead, http.MethodPost, "/auth/service-accounts/"+agentID+"/"+step, ""); code != 200 {
			t.Fatalf("team lead %s = %d", step, code)
		}
	}

	// ...but nothing on the organization agent, and another team's lead
	// nothing on team 77's agent. Reading one agent stays open to members.
	_, orgGot := call(asLead, http.MethodGet, "/auth/service-accounts/"+orgBotID, "")
	if orgGot["can_manage"] != false {
		t.Fatalf("team lead get org agent = %v", orgGot)
	}
	refusals := func(who cred, id string) [][3]string {
		return [][3]string{
			{http.MethodPatch, "/auth/service-accounts/" + id, `{"expected_revision":1,"description":"x"}`},
			{http.MethodPost, "/auth/service-accounts/" + id + "/disable", ""},
			{http.MethodGet, "/auth/service-accounts/" + id + "/keys", ""},
			{http.MethodPost, "/auth/service-accounts/" + id + "/keys", `{"name":"sneaky","expires_in_days":1}`},
			{http.MethodDelete, "/auth/service-accounts/" + id + "/keys/00000000-0000-0000-0000-000000000000", ""},
			{http.MethodGet, "/auth/service-accounts/" + id + "/activity", ""},
			{http.MethodDelete, "/auth/service-accounts/" + id, ""},
		}
	}
	for _, tc := range []struct {
		name string
		who  cred
		id   string
	}{{"team lead on org agent", asLead, orgBotID}, {"other team's lead on team 77 agent", asOtherLead, agentID}, {"member on team 77 agent", asMember, agentID}} {
		for _, r := range refusals(tc.who, tc.id) {
			if code, body := call(tc.who, r[0], r[1], r[2]); code != 403 || body["code"] != "permission_denied" {
				t.Fatalf("%s: %s %s = %d %v", tc.name, r[0], r[1], code, body)
			}
		}
	}
	if code, body := call(asOwner, http.MethodGet, "/auth/service-accounts/"+orgBotID, ""); code != 200 || body["agent"].(map[string]any)["status"] != "active" {
		t.Fatalf("org agent after refused writes = %d %v", code, body)
	}
	if code, body := call(asOwner, http.MethodPost, "/auth/service-accounts", `{"name":"wrong-team","team_id":999}`); code != 400 || body["code"] != "team_not_in_organization" {
		t.Fatalf("foreign team = %d %v", code, body)
	}
	if code, body := call(asOwner, http.MethodPost, "/auth/service-accounts", `{"name":"x"}`); code != 400 || body["code"] != "invalid_name" {
		t.Fatalf("short name = %d %v", code, body)
	}

	// The agent key authenticates as the agent, in its team, with no
	// personal-key classification: the client is observed per request.
	asAgent := cred{apiKey: secret}
	code, ident := call(asAgent, http.MethodGet, "/api/auth/identity", "")
	if code != 200 || ident["service_account_id"] != agentID || ident["team_id"].(float64) != teamID || ident["agent_id"] != nil || ident["agent_type"] != nil {
		t.Fatalf("agent identity = %d %v", code, ident)
	}
	if code, body := call(asAgent, http.MethodPost, "/api/auth/authorize", `{}`); code != 200 || body["allowed"] != true {
		t.Fatalf("agent authorize = %d %v", code, body)
	}
	// ...and reaches nothing else in auth.
	for _, probe := range [][2]string{
		{http.MethodPost, "/auth/api-keys"},
		{http.MethodGet, "/auth/api-keys"},
		{http.MethodGet, "/auth/service-accounts"},
		{http.MethodGet, "/v1/me/organizations"},
		{http.MethodPost, "/auth/cli/api-keys"},
	} {
		if code, body := call(asAgent, probe[0], probe[1], `{"name":"escalate"}`); code != 403 || body["code"] != "service_account_forbidden" {
			t.Fatalf("agent key on %s %s = %d %v", probe[0], probe[1], code, body)
		}
	}
	if code, body := call(cred{bearer: secret}, http.MethodPost, "/auth/api-keys", `{"name":"escalate"}`); code != 403 {
		t.Fatalf("agent key as bearer on /auth/api-keys = %d %v", code, body)
	}

	// Another organization's admin cannot see it.
	if code, _ := call(asOutsider, http.MethodGet, "/auth/service-accounts/"+agentID, ""); code != 404 {
		t.Fatalf("outsider get = %d", code)
	}

	// The creator leaves the organization: the agent keeps working.
	mustExec(`DELETE FROM rbac_assignments WHERE principal_id=$1`, fmt.Sprint(lead))
	mustExec(`UPDATE memberships SET status='removed', deleted_at=now() WHERE user_id=$1`, lead)
	if code, _ := call(asAgent, http.MethodGet, "/api/auth/identity", ""); code != 200 {
		t.Fatalf("agent identity after creator left = %d", code)
	}
	if code, body := call(asOwner, http.MethodGet, "/auth/service-accounts/"+agentID, ""); code != 200 ||
		body["agent"].(map[string]any)["created_by"].(map[string]any)["left_organization"] != true {
		t.Fatalf("owner get after creator left = %d %v", code, body)
	}
	if code, _ := call(asLead, http.MethodGet, "/auth/service-accounts", ""); code != 403 {
		t.Fatalf("former team lead list = %d, want 403", code)
	}

	// Disable refuses the key at once; enable restores it.
	if code, body := call(asOwner, http.MethodPost, "/auth/service-accounts/"+agentID+"/disable", ""); code != 200 || body["agent"].(map[string]any)["status"] != "disabled" {
		t.Fatalf("disable = %d %v", code, body)
	}
	if code, _ := call(asAgent, http.MethodGet, "/api/auth/identity", ""); code != 401 {
		t.Fatalf("disabled agent identity = %d, want 401", code)
	}
	if code, body := call(asOwner, http.MethodPost, "/auth/service-accounts/"+agentID+"/keys", `{"name":"while-off"}`); code != 409 || body["code"] != "agent_unavailable" {
		t.Fatalf("mint on disabled agent = %d %v", code, body)
	}
	if code, _ := call(asOwner, http.MethodPost, "/auth/service-accounts/"+agentID+"/enable", ""); code != 200 {
		t.Fatalf("enable = %d", code)
	}
	if code, _ := call(asAgent, http.MethodGet, "/api/auth/identity", ""); code != 200 {
		t.Fatalf("re-enabled agent identity = %d", code)
	}

	// Edit under the revision CAS.
	_, got := call(asOwner, http.MethodGet, "/auth/service-accounts/"+agentID, "")
	rev := got["agent"].(map[string]any)["revision"].(float64)
	if code, body := call(asOwner, http.MethodPatch, "/auth/service-accounts/"+agentID, fmt.Sprintf(`{"expected_revision":%d,"description":"Drafts release notes."}`, int(rev)-1)); code != 409 || body["code"] != "revision_stale" {
		t.Fatalf("stale patch = %d %v", code, body)
	}
	if code, body := call(asOwner, http.MethodPatch, "/auth/service-accounts/"+agentID, fmt.Sprintf(`{"expected_revision":%d,"description":"Drafts release notes."}`, int(rev))); code != 200 || body["agent"].(map[string]any)["description"] != "Drafts release notes." {
		t.Fatalf("patch = %d %v", code, body)
	}

	// Keys: mint, list, revoke; members cannot list them.
	code, minted := call(asOwner, http.MethodPost, "/auth/service-accounts/"+agentID+"/keys", `{"name":"rotation","expires_in_days":90}`)
	if code != 201 || minted["secret"] == "" {
		t.Fatalf("mint = %d %v", code, minted)
	}
	if code, _ := call(asMember, http.MethodGet, "/auth/service-accounts/"+agentID+"/keys", ""); code != 403 {
		t.Fatalf("member keys = %d", code)
	}
	code, keys := call(asOwner, http.MethodGet, "/auth/service-accounts/"+agentID+"/keys", "")
	if code != 200 || len(keys["keys"].([]any)) != 2 {
		t.Fatalf("keys = %d %v", code, keys)
	}
	firstKeyID := created["key"].(map[string]any)["id"].(string)
	if code, _ := call(asOwner, http.MethodDelete, "/auth/service-accounts/"+agentID+"/keys/"+firstKeyID, ""); code != 204 {
		t.Fatalf("revoke = %d", code)
	}
	if code, _ := call(asAgent, http.MethodGet, "/api/auth/identity", ""); code != 401 {
		t.Fatalf("revoked key identity = %d, want 401", code)
	}
	if code, ev := call(asOwner, http.MethodGet, "/auth/service-accounts/"+agentID+"/activity", ""); code != 200 || len(ev["events"].([]any)) < 6 {
		t.Fatalf("activity = %d %v", code, ev)
	}

	// Delete revokes everything and frees the name.
	rotation := cred{apiKey: minted["secret"].(string)}
	if code, _ := call(asOwner, http.MethodDelete, "/auth/service-accounts/"+agentID, ""); code != 204 {
		t.Fatalf("delete = %d", code)
	}
	if code, _ := call(rotation, http.MethodGet, "/api/auth/identity", ""); code != 401 {
		t.Fatalf("deleted agent key identity = %d, want 401", code)
	}
	if code, _ := call(asOwner, http.MethodGet, "/auth/service-accounts/"+agentID, ""); code != 404 {
		t.Fatalf("deleted agent get = %d", code)
	}
	if code, _ := call(asOwner, http.MethodPost, "/auth/service-accounts", `{"name":"release-bot"}`); code != 201 {
		t.Fatalf("recreate after delete = %d", code)
	}

	// The backing principal is never a person: no membership, no role.
	var memberships, assignments int
	_ = db.QueryRow(`SELECT count(*) FROM memberships m JOIN users u ON u.id=m.user_id WHERE u.principal_kind='service'`).Scan(&memberships)
	_ = db.QueryRow(`SELECT count(*) FROM rbac_assignments a JOIN users u ON a.principal_id=u.id::text WHERE u.principal_kind='service'`).Scan(&assignments)
	if memberships != 0 || assignments != 0 {
		t.Fatalf("service principals hold memberships=%d assignments=%d", memberships, assignments)
	}
}
