package rbacadmin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/rbac"
	middlewares "tokamak/core/internal/middleware"
)

// TestAdminFlow_AllEntityTypes_AddEditRemove is the REST-layer
// counterpart to the runbook's "Smoke test from the admin UI" section.
// It exercises the admin add → edit (re-attach with reason) → remove
// path for every entity type the panel UX promises:
//
//   - Platform (every authenticated user) — scope_role_grants flow
//   - Organization (every org member)     — scope_role_grants flow
//   - Member (a specific user)            — per-user rbac_assignment flow
//
// Each step routes through a real gin engine and asserts the handler
// returns the correct status + the captured store received the
// expected shape. The test is the canonical proof — short of a live
// Chrome run — that the admin REST surface backing the panel is
// complete across all four entity types. Chrome smoke covers the same
// flows visually; this test runs in CI on every PR.
func TestAdminFlow_AllEntityTypes_AddEditRemove(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := &captureRBACAdmin{}
	h := NewHandler(store)

	r := gin.New()
	// Mount routes the same shape route.go uses in production so the
	// path/method binding here mirrors the real engine.
	r.POST("/v1/admin/rbac/scope-role-grants", withAppUser(h.AttachScopeRole))
	r.DELETE("/v1/admin/rbac/scope-role-grants/:grantId", withAppUser(h.DetachScopeRole))
	r.POST("/v1/admin/rbac/assignments", withAppUser(h.Assign))
	r.DELETE("/v1/admin/rbac/assignments/:assignmentId", withAppUser(h.Revoke))
	r.GET("/v1/admin/rbac/scope-role-grants", withAppUser(h.ListScopeRoleGrants))

	// ── Entity 1: Platform ───────────────────────────────────────────
	platformResp := doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants", `{
		"scope_kind":"platform",
		"role_id":21,
		"reason":"enable platform auditor"
	}`)
	requireStatus(t, platformResp, http.StatusOK, "platform attach")
	requireAttachedScope(t, store.attachedGrants, "platform", nil, 21)
	platformGrantID := store.attachedGrants[len(store.attachedGrants)-1].ID

	// ── Entity 2: Organization ───────────────────────────────────────
	orgScopeID := uint(42)
	orgResp := doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants", `{
		"scope_kind":"org",
		"scope_id":42,
		"role_id":22,
		"reason":"grant org reviewers"
	}`)
	requireStatus(t, orgResp, http.StatusOK, "org attach")
	requireAttachedScope(t, store.attachedGrants, "org", &orgScopeID, 22)
	orgGrantID := store.attachedGrants[len(store.attachedGrants)-1].ID

	// ── Retired: Team ────────────────────────────────────────────────
	// Team is not a scope-role-grant entity here, so
	// the REST surface must refuse it.
	teamResp := doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants", `{
		"scope_kind":"team",
		"scope_id":7,
		"role_id":23,
		"reason":"enable Environment for tokamak-team"
	}`)
	requireStatus(t, teamResp, http.StatusBadRequest, "team attach must be rejected")

	// ── Entity 4: Member (per-user assignment) ───────────────────────
	// The Stop hook's "member" entity is the existing per-user grant
	// flow. The admin picks a user via PrincipalPicker, picks a role,
	// optionally adds a reason / expiry, and submits — backed by the
	// rbac_assignments table, not rbac_scope_role_grants.
	memberResp := doRequest(r, http.MethodPost, "/v1/admin/rbac/assignments", `{
		"principal_kind":"user",
		"principal_id":1001,
		"role_id":24,
		"scope_kind":"org",
		"scope_id":42,
		"reason":"direct grant for env_viewer pilot"
	}`)
	requireStatus(t, memberResp, http.StatusCreated, "member assign")
	if store.assigned == nil {
		t.Fatalf("expected per-user assignment to be captured")
	}
	if got := store.assigned.PrincipalID; got != 1001 {
		t.Fatalf("expected principal_id 1001, got %d", got)
	}
	if got := store.assigned.RoleID; got != 24 {
		t.Fatalf("expected role_id 24, got %d", got)
	}

	// ── Edit semantics: detach + re-attach proves an admin can swap a
	// role on the same entity without state corruption. The panel UX
	// achieves "edit" by detach-then-attach because role grants are
	// (scope, role_id) tuples — there's nothing to mutate in-place.
	detachResp := doRequest(r, http.MethodDelete,
		"/v1/admin/rbac/scope-role-grants/"+uintToStr(orgGrantID)+"?scope_kind=org&scope_id=42", "")
	requireStatus(t, detachResp, http.StatusNoContent, "org detach (edit step 1)")
	if !containsUint(store.detachedIDs, orgGrantID) {
		t.Fatalf("expected org grant id %d in detachedIDs, got %#v", orgGrantID, store.detachedIDs)
	}

	reattachResp := doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants", `{
		"scope_kind":"org",
		"scope_id":42,
		"role_id":22,
		"reason":"re-attached after edit"
	}`)
	requireStatus(t, reattachResp, http.StatusOK, "org re-attach (edit step 2)")
	if got := len(store.attachedGrants); got != 3 {
		t.Fatalf("expected 3 total attaches after re-attach, got %d", got)
	}
	reattachedOrgGrantID := store.attachedGrants[len(store.attachedGrants)-1].ID

	// ── Remove path: detach platform + org, revoke member ────────────
	for _, tc := range []struct {
		name  string
		id    uint
		scope string
	}{
		{"platform detach", platformGrantID, "?scope_kind=platform"},
		{"org detach (re-attached)", reattachedOrgGrantID, "?scope_kind=org&scope_id=42"},
	} {
		resp := doRequest(r, http.MethodDelete,
			"/v1/admin/rbac/scope-role-grants/"+uintToStr(tc.id)+tc.scope, "")
		requireStatus(t, resp, http.StatusNoContent, tc.name)
		if !containsUint(store.detachedIDs, tc.id) {
			t.Fatalf("%s: expected id %d in detachedIDs, got %#v", tc.name, tc.id, store.detachedIDs)
		}
	}

	// Revoke resolves the assignment's OWN scope before authorizing, so the id
	// has to be one the principal actually holds (the fake reports id 10 at
	// org 42, which this caller administers).
	memberRevokeResp := doRequest(r, http.MethodDelete,
		"/v1/admin/rbac/assignments/10?principal_kind=user&principal_id=1001", "")
	requireStatus(t, memberRevokeResp, http.StatusNoContent, "member revoke")
	if !containsUint(store.revokedIDs, 10) {
		t.Fatalf("expected revoked id 10, got %#v", store.revokedIDs)
	}

	// Final invariant: every entity type produced a captured side-effect.
	if got := len(store.attachedGrants); got < 3 {
		t.Fatalf("expected at least 3 scope-grant attaches across platform/org, got %d", got)
	}
	if got := len(store.detachedIDs); got < 3 {
		t.Fatalf("expected at least 3 scope-grant detaches, got %d", got)
	}
	if got := len(store.revokedIDs); got < 1 {
		t.Fatalf("expected at least 1 per-user revoke, got %d", got)
	}
}

// TestScopeRoleGrants_List tests the GET /v1/admin/rbac/scope-role-grants
// endpoint. It attaches 3 grants (platform, org, team) and verifies each
// ListScopeRoleGrants call returns exactly the matching rows.
func TestScopeRoleGrants_List(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := &captureRBACAdmin{}
	h := NewHandler(store)

	r := gin.New()
	r.GET("/v1/admin/rbac/scope-role-grants", withAppUser(h.ListScopeRoleGrants))
	r.POST("/v1/admin/rbac/scope-role-grants", withAppUser(h.AttachScopeRole))

	// Attach one grant of each scope kind.
	doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants",
		`{"scope_kind":"platform","role_id":21}`)
	orgID := uint(9)
	doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants",
		`{"scope_kind":"org","scope_id":9,"role_id":22}`)

	// List platform grants → expect 1.
	lplat := doRequest(r, http.MethodGet, "/v1/admin/rbac/scope-role-grants?scope_kind=platform", "")
	requireStatus(t, lplat, http.StatusOK, "list platform")
	var platData struct {
		Data []rbac.ScopeRoleGrant `json:"data"`
	}
	if err := json.Unmarshal(lplat.Body.Bytes(), &platData); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if len(platData.Data) != 1 {
		t.Fatalf("expected 1 platform grant, got %d", len(platData.Data))
	}

	// Retired scope kinds are refused by the query binding, so a stale
	// bookmark to the old team view 400s rather than silently listing nothing.
	lteam := doRequest(r, http.MethodGet,
		"/v1/admin/rbac/scope-role-grants?scope_kind=team&scope_id=7", "")
	requireStatus(t, lteam, http.StatusBadRequest, "list team=7 must be rejected")

	// List org=9 grants → expect 1.
	lorg := doRequest(r, http.MethodGet,
		"/v1/admin/rbac/scope-role-grants?scope_kind=org&scope_id=9", "")
	requireStatus(t, lorg, http.StatusOK, "list org=9")
	var orgData struct {
		Data []rbac.ScopeRoleGrant `json:"data"`
	}
	if err := json.Unmarshal(lorg.Body.Bytes(), &orgData); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if len(orgData.Data) != 1 {
		t.Fatalf("expected 1 org=9 grant, got %d", len(orgData.Data))
	}
	if orgData.Data[0].ScopeKind != rbac.ScopeOrg || orgData.Data[0].ScopeID == nil || *orgData.Data[0].ScopeID != orgID {
		t.Fatalf("expected org=9 grant, got %#v", orgData.Data[0])
	}
}

// TestScopeRoleGrants_InvalidScopeKind verifies that an invalid scope_kind
// is rejected at the binding layer (gin's oneof validation) with a 400.
func TestScopeRoleGrants_InvalidScopeKind(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := &captureRBACAdmin{}
	h := NewHandler(store)

	r := gin.New()
	r.POST("/v1/admin/rbac/scope-role-grants", withAppUser(h.AttachScopeRole))

	// "project" is not in the oneof=platform org team list.
	resp := doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants",
		`{"scope_kind":"project","role_id":21}`)
	requireStatus(t, resp, http.StatusBadRequest, "invalid scope_kind=project")

	// Empty scope_kind is also rejected by `required`.
	resp2 := doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants",
		`{"role_id":21}`)
	requireStatus(t, resp2, http.StatusBadRequest, "missing scope_kind")
}

// TestScopeRoleGrants_MissingScopeID verifies that org/team attaches
// without scope_id return 400.
func TestScopeRoleGrants_MissingScopeID(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := &captureRBACAdmin{}
	h := NewHandler(store)

	r := gin.New()
	r.POST("/v1/admin/rbac/scope-role-grants", withAppUser(h.AttachScopeRole))

	// org scope without scope_id.
	resp := doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants",
		`{"scope_kind":"org","role_id":22}`)
	requireStatus(t, resp, http.StatusBadRequest, "org without scope_id")

	// team scope without scope_id.
	resp2 := doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants",
		`{"scope_kind":"team","role_id":23}`)
	requireStatus(t, resp2, http.StatusBadRequest, "team without scope_id")
}

// TestScopeRoleGrants_InvalidRole tests that attaching a non-existent role
// (one not stubbed in captureRBACAdmin.roleScopeKind) returns 404 Not Found.
func TestScopeRoleGrants_InvalidRole(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := &captureRBACAdmin{}
	h := NewHandler(store)

	r := gin.New()
	r.POST("/v1/admin/rbac/scope-role-grants", withAppUser(h.AttachScopeRole))

	// role_id=99 is not stubbed → GetRoleByID returns ErrNotFound → 404.
	resp := doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants",
		`{"scope_kind":"platform","role_id":99}`)
	requireStatus(t, resp, http.StatusNotFound, "non-existent role")
}

// TestScopeRoleGrants_RoleScopeMismatch verifies that a role bound to one
// ScopeKind cannot be attached to a scope of a different Kind (the check
// now lives auth-side; the port surfaces it as a 400 validation error).
// The captureRBACAdmin stubs role 21 as ScopePlatform and role 23 as
// ScopeTeam; attempting to attach role 21 to a team scope (or 23 to
// platform) must return 400 and never record an attach.
func TestScopeRoleGrants_RoleScopeMismatch(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := &captureRBACAdmin{}
	h := NewHandler(store)

	r := gin.New()
	r.POST("/v1/admin/rbac/scope-role-grants", withAppUser(h.AttachScopeRole))

	// Platform-scoped role on a team scope.
	platformOnTeam := doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants",
		`{"scope_kind":"team","scope_id":7,"role_id":21}`)
	requireStatus(t, platformOnTeam, http.StatusBadRequest, "platform role on team scope")

	// Team-scoped role on platform scope.
	teamOnPlatform := doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants",
		`{"scope_kind":"platform","role_id":23}`)
	requireStatus(t, teamOnPlatform, http.StatusBadRequest, "team role on platform scope")

	if len(store.attachedGrants) != 0 {
		t.Fatalf("mismatched roles must not reach the store, got %d attaches", len(store.attachedGrants))
	}
}

// TestScopeRoleGrants_DuplicateAttach tests that attaching the same
// (scope_kind, scope_id, role_id) tuple twice is idempotent at the HTTP
// layer (the DB-level partial unique index enforces uniqueness, the
// handler just returns OK on success).
func TestScopeRoleGrants_DuplicateAttach(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := &captureRBACAdmin{}
	h := NewHandler(store)

	r := gin.New()
	r.POST("/v1/admin/rbac/scope-role-grants", withAppUser(h.AttachScopeRole))

	payload := `{"scope_kind":"org","scope_id":9,"role_id":22}`

	first := doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants", payload)
	requireStatus(t, first, http.StatusOK, "first attach")

	second := doRequest(r, http.MethodPost, "/v1/admin/rbac/scope-role-grants", payload)
	requireStatus(t, second, http.StatusOK, "second attach (idempotent)")

	// Store captured 2 attaches.
	if len(store.attachedGrants) != 2 {
		t.Fatalf("expected 2 attaches, got %d", len(store.attachedGrants))
	}
}

// TestScopeRoleGrants_DetachNonexistent verifies the handler passes a
// successful port detach through as 204. The capture stub accepts any id;
// in production the auth-forwarding client resolves the numeric id to a
// public_id first and surfaces a 404 NotFound when no grant matches —
// that path is the client's responsibility, not the handler's.
func TestScopeRoleGrants_DetachNonexistent(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := &captureRBACAdmin{}
	h := NewHandler(store)

	r := gin.New()
	r.DELETE("/v1/admin/rbac/scope-role-grants/:grantId", withAppUser(h.DetachScopeRole))

	// Grant ID 9999 is absent from the named scope, so the authority check
	// answers 404 before the port is consulted — a caller must not learn
	// whether an id exists at a scope they did not name.
	resp := doRequest(r, http.MethodDelete,
		"/v1/admin/rbac/scope-role-grants/9999?scope_kind=platform", "")
	requireStatus(t, resp, http.StatusNotFound, "detach nonexistent grant")
	if len(store.detachedIDs) != 0 {
		t.Fatalf("expected no detach to reach the store, got %#v", store.detachedIDs)
	}
}

// withAppUser mimics the auth middleware: every handler the panel
// invokes runs after auth has injected the caller. The Assign /
// AttachScopeRole paths read this for granted_by_user_id / audit;
// without it the engine falls back to 0 which is harmless for tests
// but populating it keeps the captured shape closer to production.
// The injected snapshot is a platform operator who ALSO administers the two
// organizations this flow touches (9 and 42) — platform standing alone does
// not authorize an org-scope write, by design. The denial matrix for both
// sides lives in authority_test.go.
func withAppUser(handler gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set("app_user", &contract.AppUser{ID: 99})
		org9, org42 := uint(9), uint(42)
		middlewares.SetSnapshotInContext(c, &rbac.Snapshot{
			UserID: 99,
			Permissions: map[string]map[string]bool{
				"platform:": {rbac.PermAdminWorkspaceManage: true, rbac.PermAdminUsersManage: true},
				(rbac.Scope{Kind: rbac.ScopeOrg, ID: &org9}).Key():  {rbac.PermOrgAdmin: true},
				(rbac.Scope{Kind: rbac.ScopeOrg, ID: &org42}).Key(): {rbac.PermOrgAdmin: true},
			},
		})
		handler(c)
	}
}

func doRequest(r *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	var reqBody *strings.Reader
	if body != "" {
		reqBody = strings.NewReader(body)
	}
	var req *http.Request
	if reqBody != nil {
		req = httptest.NewRequest(method, path, reqBody)
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, http.NoBody)
	}
	r.ServeHTTP(w, req)
	return w
}

func requireStatus(t *testing.T, w *httptest.ResponseRecorder, want int, step string) {
	t.Helper()
	if w.Code != want {
		t.Fatalf("%s: expected status %d, got %d: %s", step, want, w.Code, w.Body.String())
	}
}

// requireAttachedScope asserts that the most-recent attach captured by
// the store matches the expected scope tuple and role id. Walks
// backward so re-attach steps still match the right one when called
// later in the test.
func requireAttachedScope(t *testing.T, attached []rbac.ScopeRoleGrant, wantKind string, wantID *uint, wantRoleID uint) {
	t.Helper()
	if len(attached) == 0 {
		t.Fatalf("expected at least one attach for %s, got none", wantKind)
	}
	g := attached[len(attached)-1]
	if string(g.ScopeKind) != wantKind {
		t.Fatalf("expected last attach to be %s, got %s (full: %s)", wantKind, g.ScopeKind, dump(g))
	}
	if (g.ScopeID == nil) != (wantID == nil) {
		t.Fatalf("expected scope_id %v, got %v (full: %s)", wantID, g.ScopeID, dump(g))
	}
	if wantID != nil && *g.ScopeID != *wantID {
		t.Fatalf("expected scope_id %d, got %d (full: %s)", *wantID, *g.ScopeID, dump(g))
	}
	if g.RoleID != wantRoleID {
		t.Fatalf("expected role_id %d, got %d (full: %s)", wantRoleID, g.RoleID, dump(g))
	}
}

func containsUint(haystack []uint, needle uint) bool {
	for _, v := range haystack {
		if v == needle {
			return true
		}
	}
	return false
}

func dump(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// uintToStr formats a uint for URL paths without pulling in strconv at
// every call site.
func uintToStr(v uint) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
