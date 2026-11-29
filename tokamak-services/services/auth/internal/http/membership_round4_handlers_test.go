package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	authdatabase "tokamak/auth/internal/infrastructure/database"
	"tokamak/auth/internal/repository/postgres"
)

// The two fields core now sends reach the store. A
// state fact's team_ids fill a team grant's missing organization id; a team
// transfer's organization_id locks the recipient's membership there, so a
// recipient disabled in that organization is refused 409 member_disabled.
// Real Postgres (TOKAMAK_AUTH_TEST_DB_DSN).
func TestMembershipSyncAndTeamTransferCarryCoresOrganization(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set")
	}
	gin.SetMode(gin.TestMode)
	schema := "m686r4_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := authdatabase.RunMigrations(ctx, authdatabase.Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatal(err)
	}
	store, err := postgres.OpenStore(ctx, postgres.StoreConfig{DSN: dsn, Schema: schema, JWTSecret: "test-only-signing-secret-at-least-32-bytes",
		JWTIssuer: "tokamak-auth", EncryptionSecret: "0123456789abcdef0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	parsed, _ := url.Parse(dsn)
	q := parsed.Query()
	q.Set("search_path", schema)
	parsed.RawQuery = q.Encode()
	db, err := sql.Open("pgx", parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP SCHEMA "` + schema + `" CASCADE`); _ = db.Close() })

	const orgID, team int64 = 4686, 468
	if err := store.SyncOrganizationMirror(ctx, postgres.OrgMirror{ID: orgID, PublicID: "org_0000000000004686", Slug: "r4", Name: "R4"}); err != nil {
		t.Fatal(err)
	}
	user := func(subject string) int64 {
		var id int64
		if err := db.QueryRow(`INSERT INTO users(issuer,subject,email,name) VALUES('tokamak-auth',$1,$1||'@example.invalid',$1) RETURNING id`, subject).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	owner, member := user("r4-owner"), user("r4-member")
	for u, role := range map[int64]string{owner: "owner", member: "admin"} {
		if err := store.SyncMembershipMirror(ctx, orgID, u, role); err != nil {
			t.Fatal(err)
		}
	}
	grant := func(u int64, role string) {
		if _, err := db.Exec(`INSERT INTO rbac_assignments(public_id,principal_kind,principal_id,role_id,scope_kind,scope_id)
SELECT 'rba_'||replace(gen_random_uuid()::text,'-',''),'user',$1::text,r.id,'team',$2
FROM rbac_role_definitions r WHERE r.name=$3 AND r.scope_kind='team' AND r.organization_id IS NULL`, strconv.FormatInt(u, 10), team, role); err != nil {
			t.Fatal(err)
		}
	}
	grant(owner, "owner")
	grant(member, "admin")

	post := func(path string, body any, handle func(*gin.Context)) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
		c.Request.Header.Set("Content-Type", "application/json")
		handle(c)
		c.Writer.WriteHeaderNow() // a bare c.Status is not flushed to the recorder
		return rec
	}

	// A disable state fact with core's team ids: the team grants get the org.
	rec := post("/api/auth/internal/organizations/4686/members", map[string]any{"user_id": member, "disabled": true, "team_ids": []int64{team}},
		func(c *gin.Context) { handleSyncMembership(c, store, "4686") })
	if rec.Code != http.StatusNoContent {
		t.Fatalf("state fact: %d %s", rec.Code, rec.Body.String())
	}
	var missing int
	if err := db.QueryRow(`SELECT count(*) FROM rbac_assignments WHERE scope_kind='team' AND scope_id=$1 AND organization_id IS DISTINCT FROM $2`, team, orgID).Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if missing != 0 {
		t.Fatalf("%d team grants still lack the organization after the state fact", missing)
	}

	// A team transfer to that disabled member, naming the organization.
	rec = post("/api/auth/internal/rbac/transfer-ownership", map[string]any{"scope_kind": "team", "scope_id": team, "organization_id": orgID,
		"from_user_id": owner, "to_user_id": member, "granted_by": owner},
		func(c *gin.Context) { handleInternalTransferOwnership(c, store) })
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"member_disabled"`) {
		t.Fatalf("team transfer to a disabled member: %d %s, want 409 member_disabled", rec.Code, rec.Body.String())
	}
}
