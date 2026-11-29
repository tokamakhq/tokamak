package rbacadmin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/rbac"
	middlewares "tokamak/core/internal/middleware"
)

// The RBAC admin surface is mounted behind RequirePermission(org.admin), which
// only proves the caller administers SOME organization. Every write on the
// surface then names its own target scope (in the body, or in the row it
// mutates). These tests pin the authority checks that close the gap.
//
// Why it mattered: POST /v1/organizations is open to any authenticated user and
// makes the creator that org's owner (organization.CreateOrganizationForUser),
// so "org.admin at some org" is self-service. Without a target-scope check, any
// account could mint an org, clear the route gate with it, and then grant
// itself platform owner — or org owner inside somebody else's tenant.

// orgAdminAt builds the snapshot of a principal who administers exactly orgID
// and holds nothing at platform scope.
func orgAdminAt(orgID uint) *rbac.Snapshot {
	scope := rbac.Scope{Kind: rbac.ScopeOrg, ID: &orgID}
	return &rbac.Snapshot{
		UserID: 501,
		Permissions: map[string]map[string]bool{
			scope.Key(): {rbac.PermOrgAdmin: true},
		},
	}
}

func newAuthorityContext(t *testing.T, method, path, body string, snap *rbac.Snapshot) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	if body != "" {
		c.Request = httptest.NewRequest(method, path, strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
	} else {
		c.Request = httptest.NewRequest(method, path, http.NoBody)
	}
	c.Set("app_user", &contract.AppUser{ID: 501})
	if snap != nil {
		middlewares.SetSnapshotInContext(c, snap)
	}
	return c, w
}

func TestAssignRejectsPlatformScopeForOrgAdmin(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodPost, "/v1/admin/rbac/assignments", `{
		"principal_kind":"user",
		"principal_id":501,
		"role_id":21,
		"scope_kind":"platform"
	}`, orgAdminAt(9))

	h.Assign(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for a platform-scope grant by an org admin, got %d: %s", w.Code, w.Body.String())
	}
	if store.assigned != nil {
		t.Fatalf("expected no assignment to reach the store, got %#v", store.assigned)
	}
}

func TestAssignRejectsForeignOrgScope(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	// Caller administers org 9; the grant targets org 42.
	c, w := newAuthorityContext(t, http.MethodPost, "/v1/admin/rbac/assignments", `{
		"principal_kind":"user",
		"principal_id":501,
		"role_id":10,
		"scope_kind":"org",
		"scope_id":42
	}`, orgAdminAt(9))

	h.Assign(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for a cross-org grant, got %d: %s", w.Code, w.Body.String())
	}
	if store.assigned != nil {
		t.Fatalf("expected no assignment to reach the store, got %#v", store.assigned)
	}
}

func TestAssignAllowsOwnOrgScope(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodPost, "/v1/admin/rbac/assignments", `{
		"principal_kind":"user",
		"principal_id":777,
		"role_id":10,
		"scope_kind":"org",
		"scope_id":9
	}`, orgAdminAt(9))

	h.Assign(c)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 for a grant inside the caller's own org, got %d: %s", w.Code, w.Body.String())
	}
	if store.assigned == nil || store.assigned.ScopeID == nil || *store.assigned.ScopeID != 9 {
		t.Fatalf("expected the org-9 assignment to reach the store, got %#v", store.assigned)
	}
}

func TestAssignAllowsPlatformScopeForPlatformAdmin(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodPost, "/v1/admin/rbac/assignments", `{
		"principal_kind":"user",
		"principal_id":777,
		"role_id":21,
		"scope_kind":"platform"
	}`, nil)
	middlewares.InjectTestAdminSnapshot(c, 501)

	h.Assign(c)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 for a platform grant by a platform admin, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAssignRejectsWithNoSnapshot(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodPost, "/v1/admin/rbac/assignments", `{
		"principal_kind":"user",
		"principal_id":501,
		"role_id":10,
		"scope_kind":"org",
		"scope_id":9
	}`, nil)

	h.Assign(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 with no resolvable authority, got %d: %s", w.Code, w.Body.String())
	}
	if store.assigned != nil {
		t.Fatalf("expected no assignment to reach the store, got %#v", store.assigned)
	}
}

func TestAttachScopeRoleRejectsPlatformScopeForOrgAdmin(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodPost, "/v1/admin/rbac/scope-role-grants", `{
		"scope_kind":"platform",
		"role_id":21
	}`, orgAdminAt(9))

	h.AttachScopeRole(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for a platform scope-role grant by an org admin, got %d: %s", w.Code, w.Body.String())
	}
	if len(store.attachedGrants) != 0 {
		t.Fatalf("expected no grant to reach the store, got %#v", store.attachedGrants)
	}
}

func TestAttachScopeRoleRejectsForeignOrg(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodPost, "/v1/admin/rbac/scope-role-grants", `{
		"scope_kind":"org",
		"scope_id":42,
		"role_id":22
	}`, orgAdminAt(9))

	h.AttachScopeRole(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for a cross-org scope-role grant, got %d: %s", w.Code, w.Body.String())
	}
	if len(store.attachedGrants) != 0 {
		t.Fatalf("expected no grant to reach the store, got %#v", store.attachedGrants)
	}
}

// Detaching requires naming the scope — of everyone, since the port resolves
// grants by scope rather than by id.
func TestDetachScopeRoleWithoutScopeIsRefused(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodDelete, "/v1/admin/rbac/scope-role-grants/5", "", orgAdminAt(9))
	c.Params = gin.Params{{Key: "grantId", Value: "5"}}

	h.DetachScopeRole(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when detaching without naming the scope, got %d: %s", w.Code, w.Body.String())
	}
	if len(store.detachedIDs) != 0 {
		t.Fatalf("expected no detach to reach the store, got %#v", store.detachedIDs)
	}
}

func TestDetachScopeRoleRejectsForeignOrgScope(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)
	// Seed a grant at org 42 so the lookup resolves a real row.
	orgID := uint(42)
	store.attachedGrants = append(store.attachedGrants, rbac.ScopeRoleGrant{
		ID: 5, ScopeKind: rbac.ScopeOrg, ScopeID: &orgID, RoleID: 22,
	})

	c, w := newAuthorityContext(t, http.MethodDelete,
		"/v1/admin/rbac/scope-role-grants/5?scope_kind=org&scope_id=42", "", orgAdminAt(9))
	c.Params = gin.Params{{Key: "grantId", Value: "5"}}

	h.DetachScopeRole(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 detaching another org's grant, got %d: %s", w.Code, w.Body.String())
	}
	if len(store.detachedIDs) != 0 {
		t.Fatalf("expected no detach to reach the store, got %#v", store.detachedIDs)
	}
}

func TestDetachScopeRoleAllowsOwnOrgScope(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)
	orgID := uint(9)
	store.attachedGrants = append(store.attachedGrants, rbac.ScopeRoleGrant{
		ID: 5, ScopeKind: rbac.ScopeOrg, ScopeID: &orgID, RoleID: 22,
	})

	c, w := newAuthorityContext(t, http.MethodDelete,
		"/v1/admin/rbac/scope-role-grants/5?scope_kind=org&scope_id=9", "", orgAdminAt(9))
	c.Params = gin.Params{{Key: "grantId", Value: "5"}}

	h.DetachScopeRole(c)

	// c.Status() only records the code on gin's writer until something is
	// written, so read it there rather than from the recorder.
	if got := c.Writer.Status(); got != http.StatusNoContent {
		t.Fatalf("expected 204 detaching a grant in the caller's own org, got %d: %s", got, w.Body.String())
	}
	if !containsUint(store.detachedIDs, 5) {
		t.Fatalf("expected id 5 in detachedIDs, got %#v", store.detachedIDs)
	}
}

func TestDetachScopeRoleUnknownGrantInOwnScopeIsNotFound(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodDelete,
		"/v1/admin/rbac/scope-role-grants/77?scope_kind=org&scope_id=9", "", orgAdminAt(9))
	c.Params = gin.Params{{Key: "grantId", Value: "77"}}

	h.DetachScopeRole(c)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for a grant id absent from the caller's scope, got %d: %s", w.Code, w.Body.String())
	}
	if len(store.detachedIDs) != 0 {
		t.Fatalf("expected no detach to reach the store, got %#v", store.detachedIDs)
	}
}

func TestRevokeRejectsForeignOrgAssignment(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	// The stub always reports an org-42 assignment with id 10 for the
	// requested principal; the caller only administers org 9.
	c, w := newAuthorityContext(t, http.MethodDelete,
		"/v1/admin/rbac/assignments/10?principal_kind=user&principal_id=7", "", orgAdminAt(9))
	c.Params = gin.Params{{Key: "assignmentId", Value: "10"}}

	h.Revoke(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 revoking another org's assignment, got %d: %s", w.Code, w.Body.String())
	}
	if len(store.revokedIDs) != 0 {
		t.Fatalf("expected no revoke to reach the store, got %#v", store.revokedIDs)
	}
}

func TestRevokeAllowsOwnOrgAssignment(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodDelete,
		"/v1/admin/rbac/assignments/10?principal_kind=user&principal_id=7", "", orgAdminAt(42))
	c.Params = gin.Params{{Key: "assignmentId", Value: "10"}}

	h.Revoke(c)

	if got := c.Writer.Status(); got != http.StatusNoContent {
		t.Fatalf("expected 204 revoking an assignment in the caller's own org, got %d: %s", got, w.Body.String())
	}
	if !containsUint(store.revokedIDs, 10) {
		t.Fatalf("expected id 10 in revokedIDs, got %#v", store.revokedIDs)
	}
}

func TestRevokeUnknownAssignmentIsNotFound(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodDelete,
		"/v1/admin/rbac/assignments/4242?principal_kind=user&principal_id=7", "", orgAdminAt(42))
	c.Params = gin.Params{{Key: "assignmentId", Value: "4242"}}

	h.Revoke(c)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for an assignment the principal doesn't hold, got %d: %s", w.Code, w.Body.String())
	}
	if len(store.revokedIDs) != 0 {
		t.Fatalf("expected no revoke to reach the store, got %#v", store.revokedIDs)
	}
}

func TestCreateRoleRejectsPlatformScopeRoleForOrgAdmin(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodPost, "/v1/admin/rbac/roles", `{
		"name":"tenant_super",
		"display_name":"Tenant Super",
		"scope_kind":"platform"
	}`, orgAdminAt(9))

	h.CreateRole(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 authoring a platform-owned role as an org admin, got %d: %s", w.Code, w.Body.String())
	}
	if store.created != nil {
		t.Fatalf("expected no role to reach the store, got %#v", store.created)
	}
}

func TestCreateRoleRejectsForeignOrgRole(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodPost, "/v1/admin/rbac/roles", `{
		"name":"tenant_reviewer",
		"display_name":"Tenant Reviewer",
		"scope_kind":"org",
		"organization_id":42
	}`, orgAdminAt(9))

	h.CreateRole(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 authoring a role owned by another org, got %d: %s", w.Code, w.Body.String())
	}
	if store.created != nil {
		t.Fatalf("expected no role to reach the store, got %#v", store.created)
	}
}

func TestRoleWritesRejectPlatformOwnedRoleForOrgAdmin(t *testing.T) {
	// The capture store's GetRoleDetail answers not-found, which is exactly
	// the platform-catalog shape from an org admin's perspective: the write
	// must never reach the port. (A role the resolver can't place is treated
	// as platform property.)
	for name, call := range map[string]func(h *Handler, c *gin.Context){
		"update": func(h *Handler, c *gin.Context) { h.UpdateRole(c) },
		"delete": func(h *Handler, c *gin.Context) { h.DeleteRole(c) },
		"inherit": func(h *Handler, c *gin.Context) {
			h.AddRoleInheritance(c)
		},
		"uninherit": func(h *Handler, c *gin.Context) {
			c.Params = append(c.Params, gin.Param{Key: "parentRoleId", Value: "3"})
			h.DeleteRoleInheritance(c)
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := &captureRBACAdmin{}
			h := NewHandler(store)

			body := `{"display_name":"Renamed"}`
			if name == "inherit" {
				body = `{"inherits_from_role_id":3}`
			}
			c, w := newAuthorityContext(t, http.MethodPost,
				fmt.Sprintf("/v1/admin/rbac/roles/10/%s", name), body, orgAdminAt(9))
			c.Params = gin.Params{{Key: "roleId", Value: "10"}}

			call(h, c)

			// The capture store 404s the role lookup; either 403 or 404 is a
			// refusal, and nothing may reach the write methods.
			if w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
				t.Fatalf("expected 403/404, got %d: %s", w.Code, w.Body.String())
			}
			if store.addedRoleID != 0 || store.created != nil {
				t.Fatalf("expected no write to reach the store")
			}
		})
	}
}

// ── The wall applies to this surface too ─────────────────────────────
//
// /v1/admin/rbac is the one org-scoped prefix auth lets a platform admin
// reach, so that platform standing can manage PLATFORM roles. Reaching the
// surface and being allowed to write into an organization are different
// questions — if platform standing answered both, a platform admin could grant
// themselves org.admin anywhere and walk straight through the wall, with none
// of the attribution the impersonate-owner door records.

// platformAdminSnapshot holds admin-tier standing at platform scope and
// nothing at any org.
func platformAdminSnapshot() *rbac.Snapshot {
	return &rbac.Snapshot{
		UserID: 900,
		Permissions: map[string]map[string]bool{
			"platform:": {rbac.PermAdminWorkspaceManage: true, rbac.PermAdminUsersManage: true},
		},
	}
}

func TestAssignRejectsOrgScopeForPlatformAdmin(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodPost, "/v1/admin/rbac/assignments", `{
		"principal_kind":"user",
		"principal_id":900,
		"role_id":10,
		"scope_kind":"org",
		"scope_id":42
	}`, platformAdminSnapshot())

	h.Assign(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("a platform admin must not grant an org-scope role, got %d: %s", w.Code, w.Body.String())
	}
	if store.assigned != nil {
		t.Fatalf("expected no assignment to reach the store, got %#v", store.assigned)
	}
}

func TestAttachScopeRoleRejectsOrgScopeForPlatformAdmin(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodPost, "/v1/admin/rbac/scope-role-grants", `{
		"scope_kind":"org",
		"scope_id":42,
		"role_id":22
	}`, platformAdminSnapshot())

	h.AttachScopeRole(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("a platform admin must not attach a role at org scope, got %d: %s", w.Code, w.Body.String())
	}
	if len(store.attachedGrants) != 0 {
		t.Fatalf("expected no grant to reach the store, got %#v", store.attachedGrants)
	}
}

// Platform targets remain theirs — the exemption exists precisely so platform
// role management keeps working.
func TestAssignAllowsPlatformScopeForPlatformAdminSnapshot(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodPost, "/v1/admin/rbac/assignments", `{
		"principal_kind":"user",
		"principal_id":900,
		"role_id":21,
		"scope_kind":"platform"
	}`, platformAdminSnapshot())

	h.Assign(c)

	if w.Code != http.StatusCreated {
		t.Fatalf("a platform admin must still grant platform roles, got %d: %s", w.Code, w.Body.String())
	}
}

// Detach must name its scope — for everyone. Allowing the scope to be omitted
// let a platform admin remove an org's attached role by id alone.
func TestDetachScopeRoleRequiresScopeEvenForPlatformAdmin(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)
	orgID := uint(42)
	store.attachedGrants = append(store.attachedGrants, rbac.ScopeRoleGrant{
		ID: 5, ScopeKind: rbac.ScopeOrg, ScopeID: &orgID, RoleID: 22,
	})

	c, w := newAuthorityContext(t, http.MethodDelete,
		"/v1/admin/rbac/scope-role-grants/5", "", platformAdminSnapshot())
	c.Params = gin.Params{{Key: "grantId", Value: "5"}}

	h.DetachScopeRole(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without a named scope, got %d: %s", w.Code, w.Body.String())
	}
	if len(store.detachedIDs) != 0 {
		t.Fatalf("expected no detach to reach the store, got %#v", store.detachedIDs)
	}
}

// ── Reads leak as surely as writes ───────────────────────────────────

func TestListRolesRejectsForeignOrgFilter(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodGet,
		"/v1/admin/rbac/roles?organization_id=42", "", orgAdminAt(9))

	h.ListRoles(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("an org admin must not list another org's roles, got %d: %s", w.Code, w.Body.String())
	}
}

func TestListAssignmentsRejectsForeignOrgScope(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodGet,
		"/v1/admin/rbac/assignments?scope_kind=org&scope_id=42", "", orgAdminAt(9))

	h.ListAssignments(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("an org admin must not list another org's assignments, got %d: %s", w.Code, w.Body.String())
	}
}

func TestListScopeRoleGrantsRejectsForeignOrgScope(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodGet,
		"/v1/admin/rbac/scope-role-grants?scope_kind=org&scope_id=42", "", orgAdminAt(9))

	h.ListScopeRoleGrants(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("an org admin must not list another org's attached roles, got %d: %s", w.Code, w.Body.String())
	}
}

// A caller who names no org must not be handed everyone's custom roles — but
// the shared catalog (system roles, organization_id NULL) has to stay visible
// or an org admin cannot assign anything.
func TestListRolesFiltersForeignOrgRolesButKeepsTheSharedCatalog(t *testing.T) {
	otherOrg := uint(42)
	ownOrg := uint(9)
	store := &captureRBACAdmin{roles: []rbac.Role{
		{ID: 1, Name: "owner", ScopeKind: rbac.ScopeOrg, IsSystem: true},
		{ID: 2, Name: "their_role", ScopeKind: rbac.ScopeOrg, OrganizationID: &otherOrg},
		{ID: 3, Name: "our_role", ScopeKind: rbac.ScopeOrg, OrganizationID: &ownOrg},
	}}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodGet, "/v1/admin/rbac/roles", "", orgAdminAt(9))

	h.ListRoles(c)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "their_role") {
		t.Fatalf("another org's custom role leaked: %s", body)
	}
	if !strings.Contains(body, "our_role") || !strings.Contains(body, "owner") {
		t.Fatalf("the caller's own role and the shared catalog must both survive: %s", body)
	}
}

// Reads follow the same rule as writes: platform standing is a pass at
// PLATFORM scope only. An organization's role assignments name its principals
// — handing those to any platform admin would reopen for reads the leak the
// write path refuses, without the attribution impersonate-owner records.
func TestListAssignmentsRejectsOrgScopeForPlatformAdmin(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodGet,
		"/v1/admin/rbac/assignments?scope_kind=org&scope_id=42", "", platformAdminSnapshot())

	h.ListAssignments(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("a platform admin must not read an org's assignments, got %d: %s", w.Code, w.Body.String())
	}
}

func TestListScopeRoleGrantsRejectsOrgScopeForPlatformAdmin(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodGet,
		"/v1/admin/rbac/scope-role-grants?scope_kind=org&scope_id=42", "", platformAdminSnapshot())

	h.ListScopeRoleGrants(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("a platform admin must not read an org's attached roles, got %d: %s", w.Code, w.Body.String())
	}
}

// Platform-scope reads remain theirs — the exemption exists so platform role
// management keeps working.
func TestListAssignmentsAllowsPlatformScopeForPlatformAdmin(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodGet,
		"/v1/admin/rbac/assignments?scope_kind=platform", "", platformAdminSnapshot())

	h.ListAssignments(c)

	if w.Code != http.StatusOK {
		t.Fatalf("a platform admin must read platform-scope assignments, got %d: %s", w.Code, w.Body.String())
	}
}

// Membership alone is not visibility: reading an org's role assignments takes
// org.admin there, the same bar the write path applies.
func TestListAssignmentsRejectsOrgScopeForPlainMember(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)
	orgID := uint(9)
	memberOnly := &rbac.Snapshot{
		UserID: 501,
		Permissions: map[string]map[string]bool{
			(rbac.Scope{Kind: rbac.ScopeOrg, ID: &orgID}).Key(): {"org.members.view": true},
		},
	}

	c, w := newAuthorityContext(t, http.MethodGet,
		"/v1/admin/rbac/assignments?scope_kind=org&scope_id=9", "", memberOnly)

	h.ListAssignments(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("a plain member must not read their org's assignments, got %d: %s", w.Code, w.Body.String())
	}
}

// GetRole is a read of one role by id — the same leak the listings had, one id
// at a time. Another org's custom role must not be readable; the shared
// catalog (system roles, no organization_id) must stay readable, or an org
// admin cannot see the roles they are allowed to assign.
func TestGetRoleHidesAnotherOrgsRole(t *testing.T) {
	otherOrg := uint(42)
	store := &captureRBACAdmin{roleDetail: &rbac.RoleDetail{
		Role: rbac.Role{ID: 77, Name: "their_role", ScopeKind: rbac.ScopeOrg, OrganizationID: &otherOrg},
	}}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodGet, "/v1/admin/rbac/roles/77", "", orgAdminAt(9))
	c.Params = gin.Params{{Key: "roleId", Value: "77"}}

	h.GetRole(c)

	if w.Code != http.StatusNotFound {
		t.Fatalf("another org's role must not be readable, got %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "their_role") {
		t.Fatalf("the role leaked in the body: %s", w.Body.String())
	}
}

func TestGetRoleAllowsTheSharedCatalog(t *testing.T) {
	store := &captureRBACAdmin{roleDetail: &rbac.RoleDetail{
		Role: rbac.Role{ID: 1, Name: "owner", ScopeKind: rbac.ScopeOrg, IsSystem: true},
	}}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodGet, "/v1/admin/rbac/roles/1", "", orgAdminAt(9))
	c.Params = gin.Params{{Key: "roleId", Value: "1"}}

	h.GetRole(c)

	if w.Code != http.StatusOK {
		t.Fatalf("a system role must stay readable, got %d: %s", w.Code, w.Body.String())
	}
}

func TestGetRoleAllowsTheCallersOwnOrgRole(t *testing.T) {
	ownOrg := uint(9)
	store := &captureRBACAdmin{roleDetail: &rbac.RoleDetail{
		Role: rbac.Role{ID: 5, Name: "our_role", ScopeKind: rbac.ScopeOrg, OrganizationID: &ownOrg},
	}}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodGet, "/v1/admin/rbac/roles/5", "", orgAdminAt(9))
	c.Params = gin.Params{{Key: "roleId", Value: "5"}}

	h.GetRole(c)

	if w.Code != http.StatusOK {
		t.Fatalf("the caller's own org role must be readable, got %d: %s", w.Code, w.Body.String())
	}
}

// The audit stream is platform-wide and its rows carry no scope, so an org
// admin cannot be served their own slice of it — only everyone's.
func TestListAuditIsPlatformOnly(t *testing.T) {
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	c, w := newAuthorityContext(t, http.MethodGet, "/v1/admin/rbac/audit", "", orgAdminAt(9))

	h.ListAudit(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("an org admin must not read the platform audit stream, got %d: %s", w.Code, w.Body.String())
	}
}
