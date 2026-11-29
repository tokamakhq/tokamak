package rbacadmin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/rbac"
	middlewares "tokamak/core/internal/middleware"
)

// orgAdminSnapshotAt builds a minimal snapshot the principal-first
// endpoints accept as evidence the caller administers orgID, so the
// scope-visibility filter doesn't drop assignments returned by the fake
// client.
func orgAdminSnapshotAt(orgID uint) *rbac.Snapshot {
	scope := rbac.Scope{Kind: rbac.ScopeOrg, ID: &orgID}
	return &rbac.Snapshot{
		Assignments: []rbac.Assignment{{
			ID:            1,
			PrincipalKind: rbac.PrincipalUser,
			PrincipalID:   1,
			RoleName:      rbac.RoleAdmin,
			ScopeKind:     rbac.ScopeOrg,
			ScopeID:       &orgID,
		}},
		Permissions: map[string]map[string]bool{
			scope.Key(): {"org.admin": true},
		},
	}
}

func TestCreateRoleDefaultsOrganizationIDFromCallerContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/admin/rbac/roles", strings.NewReader(`{
		"name":"qa_reviewer",
		"display_name":"QA Reviewer",
		"scope_kind":"org",
		"permission_ids":[1,2]
	}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("organization_id", uint(42))
	middlewares.SetSnapshotInContext(c, orgAdminSnapshotAt(42))

	h.CreateRole(c)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected status %d, got %d: %s", http.StatusCreated, w.Code, w.Body.String())
	}
	if store.created == nil || store.created.OrganizationID == nil {
		t.Fatalf("expected created role to have an organization_id")
	}
	if got := *store.created.OrganizationID; got != 42 {
		t.Fatalf("expected organization_id 42, got %d", got)
	}
	if got := len(store.permissionIDs); got != 2 {
		t.Fatalf("expected two permission ids, got %d", got)
	}
}

func TestCreateRolePropagatesAuditContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/admin/rbac/roles?reason=query-ignored", strings.NewReader(`{
		"name":"access_reviewer",
		"display_name":"Access Reviewer",
		"scope_kind":"org",
		"permission_ids":[1]
	}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("X-RBAC-Reason", "quarterly access review")
	c.Request.Header.Set("X-Request-ID", "req-rbac-audit")
	c.Set("app_user", &contract.AppUser{ID: 42})
	c.Set("organization_id", uint(42))
	middlewares.SetSnapshotInContext(c, orgAdminSnapshotAt(42))

	h.CreateRole(c)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected status %d, got %d: %s", http.StatusCreated, w.Code, w.Body.String())
	}
	if store.lastAudit.ActorKind != "user" {
		t.Fatalf("expected user actor kind, got %q", store.lastAudit.ActorKind)
	}
	if store.lastAudit.ActorID == nil || *store.lastAudit.ActorID != 42 {
		t.Fatalf("expected actor id 42, got %#v", store.lastAudit.ActorID)
	}
	if got := store.lastAudit.Reason; got != "quarterly access review" {
		t.Fatalf("expected audit reason from header, got %q", got)
	}
	if got := store.lastAudit.RequestID; got != "req-rbac-audit" {
		t.Fatalf("expected request id, got %q", got)
	}
}

func TestCreateRoleDefaultsOrganizationIDFromRBACSnapshot(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &captureRBACAdmin{}
	h := NewHandler(store)
	orgID := uint(77)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/admin/rbac/roles", strings.NewReader(`{
		"name":"release_manager",
		"display_name":"Release Manager",
		"scope_kind":"org"
	}`))
	c.Request.Header.Set("Content-Type", "application/json")
	// Auth-built snapshots carry effective permissions only; org standing
	// is read off the org-scope permission keys.
	c.Set("rbac_snapshot", &rbac.Snapshot{
		Permissions: map[string]map[string]bool{
			(rbac.Scope{Kind: rbac.ScopeOrg, ID: &orgID}).Key(): {"org.admin": true},
		},
	})

	h.CreateRole(c)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected status %d, got %d: %s", http.StatusCreated, w.Code, w.Body.String())
	}
	if store.created == nil || store.created.OrganizationID == nil {
		t.Fatalf("expected created role to have an organization_id")
	}
	if got := *store.created.OrganizationID; got != 77 {
		t.Fatalf("expected organization_id 77, got %d", got)
	}
}

func TestCreateRoleRejectsAmbiguousOrgWhenCallerHasMultipleOrgs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	orgA := uint(11)
	orgB := uint(22)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/admin/rbac/roles", strings.NewReader(`{
		"name":"release_manager",
		"display_name":"Release Manager",
		"scope_kind":"org"
	}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("rbac_snapshot", &rbac.Snapshot{
		Permissions: map[string]map[string]bool{
			(rbac.Scope{Kind: rbac.ScopeOrg, ID: &orgA}).Key(): {"org.admin": true},
			(rbac.Scope{Kind: rbac.ScopeOrg, ID: &orgB}).Key(): {"org.admin": true},
		},
	})

	h.CreateRole(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 ambiguous-org rejection, got %d: %s", w.Code, w.Body.String())
	}
	if store.created != nil {
		t.Fatalf("expected no role to be created when caller-org is ambiguous")
	}
}

func TestCreateRoleRejectsScopedRoleWithoutOrganizationContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/admin/rbac/roles", strings.NewReader(`{
		"name":"qa_reviewer",
		"display_name":"QA Reviewer",
		"scope_kind":"org"
	}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.CreateRole(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d: %s", http.StatusBadRequest, w.Code, w.Body.String())
	}
	if store.created != nil {
		t.Fatalf("expected no role to be created")
	}
}

func TestListPrincipalAssignmentsHidesCrossOrg(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandler(&captureRBACAdmin{})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/admin/rbac/principals/user/7/assignments", nil)
	c.Params = gin.Params{{Key: "principalKind", Value: "user"}, {Key: "principalId", Value: "7"}}
	// Caller is org-admin at org 99 — but the fake returns assignments
	// at org 42. The visibility filter must drop them.
	middlewares.SetSnapshotInContext(c, orgAdminSnapshotAt(99))

	h.ListPrincipalAssignments(c)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"data":[]`) {
		t.Fatalf("expected empty data set when caller can't see scope, got: %s", w.Body.String())
	}
}

func TestParseAuditTimeParam(t *testing.T) {
	cases := []struct {
		name      string
		value     string
		endOfDay  bool
		wantOK    bool
		wantUTC   bool
		wantNanos bool
	}{
		{"empty", "", false, true, false, false},
		{"rfc3339", "2026-05-08T10:00:00Z", false, true, true, false},
		{"date_start", "2026-05-08", false, true, true, false},
		{"date_endofday", "2026-05-08", true, true, true, true},
		{"invalid", "not-a-date", false, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseAuditTimeParam(tc.value, tc.endOfDay)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !tc.wantOK || tc.value == "" {
				return
			}
			if tc.wantUTC && got.Location() != time.UTC {
				t.Fatalf("expected UTC location, got %s", got.Location())
			}
			if tc.wantNanos && got.Nanosecond() == 0 {
				t.Fatalf("expected non-zero nanoseconds for end-of-day, got %s", got)
			}
		})
	}
}

func TestListPrincipalAssignments(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandler(&captureRBACAdmin{})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/admin/rbac/principals/user/7/assignments", nil)
	c.Params = gin.Params{{Key: "principalKind", Value: "user"}, {Key: "principalId", Value: "7"}}
	middlewares.SetSnapshotInContext(c, orgAdminSnapshotAt(42))

	h.ListPrincipalAssignments(c)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"PrincipalID":7`) {
		t.Fatalf("expected response to include principal id: %s", w.Body.String())
	}
}

func TestListPrincipalEffectivePermissions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandler(&captureRBACAdmin{})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/admin/rbac/principals/user/7/effective-permissions", nil)
	c.Params = gin.Params{{Key: "principalKind", Value: "user"}, {Key: "principalId", Value: "7"}}
	middlewares.SetSnapshotInContext(c, orgAdminSnapshotAt(42))

	h.ListPrincipalEffectivePermissions(c)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"PermissionName":"org.member.read"`) {
		t.Fatalf("expected response to include permission name: %s", w.Body.String())
	}
}

func TestListPermissionRolesReturnsDirectAndInheritedGrants(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandler(&captureRBACAdmin{})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/admin/rbac/permissions/20/roles", nil)
	c.Params = gin.Params{{Key: "permissionId", Value: "20"}}

	h.ListPermissionRoles(c)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"direct":[`) {
		t.Fatalf("expected response to include direct grants: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"inherited":[`) {
		t.Fatalf("expected response to include inherited grants: %s", w.Body.String())
	}
}

func TestListAuditParsesFilters(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/admin/rbac/audit?actor=user:42&action=assignment.grant&from=2026-05-01T00:00:00Z&to=2026-05-08T23:59:59Z&page=2", nil)
	// The audit stream is platform-scoped; see ListAudit.
	middlewares.InjectTestAdminSnapshot(c, 42)

	h.ListAudit(c)

	if w.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, w.Code, w.Body.String())
	}
	if store.lastAuditQuery.ActorKind != "user" {
		t.Fatalf("expected actor kind user, got %q", store.lastAuditQuery.ActorKind)
	}
	if store.lastAuditQuery.ActorID == nil || *store.lastAuditQuery.ActorID != 42 {
		t.Fatalf("expected actor id 42, got %#v", store.lastAuditQuery.ActorID)
	}
	if got := store.lastAuditQuery.Action; got != "assignment.grant" {
		t.Fatalf("expected action filter, got %q", got)
	}
	if store.lastAuditQuery.Page != 2 {
		t.Fatalf("expected page 2, got %d", store.lastAuditQuery.Page)
	}
	if !strings.Contains(w.Body.String(), `"Action":"assignment.grant"`) {
		t.Fatalf("expected response to include audit row: %s", w.Body.String())
	}
}

func TestAddRoleInheritance(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/admin/rbac/roles/10/inherits", strings.NewReader(`{
		"inherits_from_role_id":3
	}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = gin.Params{{Key: "roleId", Value: "10"}}
	middlewares.InjectTestAdminSnapshot(c, 99)

	h.AddRoleInheritance(c)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected status %d, got %d: %s", http.StatusCreated, w.Code, w.Body.String())
	}
	if store.addedRoleID != 10 || store.addedParentID != 3 {
		t.Fatalf("expected edge 10 -> 3, got %d -> %d", store.addedRoleID, store.addedParentID)
	}
}

func TestAssignAcceptsExpiryAndReason(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &captureRBACAdmin{}
	h := NewHandler(store)

	// Use a dynamic future expiry. RBAC validation requires expires_at to be
	// at least a minute in the future, so a hardcoded literal date becomes a
	// time-bomb that starts failing once it passes. Computing relative to now
	// keeps the test green indefinitely. RFC3339 at second precision so the
	// value round-trips byte-for-byte through the handler.
	expiresAt := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	body := fmt.Sprintf(`{
		"principal_kind":"user",
		"principal_id":7,
		"role_id":10,
		"scope_kind":"org",
		"scope_id":42,
		"expires_at":%q,
		"reason":"temporary project coverage"
	}`, expiresAt)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/admin/rbac/assignments", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("app_user", &contract.AppUser{ID: 99})
	middlewares.SetSnapshotInContext(c, orgAdminSnapshotAt(42))

	h.Assign(c)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected status %d, got %d: %s", http.StatusCreated, w.Code, w.Body.String())
	}
	if store.assigned == nil {
		t.Fatalf("expected assignment to be captured")
	}
	if store.assigned.ExpiresAt == nil || store.assigned.ExpiresAt.UTC().Format(time.RFC3339) != expiresAt {
		t.Fatalf("expected expires_at %q to be propagated, got %#v", expiresAt, store.assigned.ExpiresAt)
	}
	if store.assigned.Reason == nil || *store.assigned.Reason != "temporary project coverage" {
		t.Fatalf("expected reason to be propagated, got %#v", store.assigned.Reason)
	}
	if got := store.lastAudit.Reason; got != "temporary project coverage" {
		t.Fatalf("expected body reason to seed audit reason, got %q", got)
	}
	if store.assigned.GrantedByUserID == nil || *store.assigned.GrantedByUserID != 99 {
		t.Fatalf("expected granted_by 99, got %#v", store.assigned.GrantedByUserID)
	}
}

// captureRBACAdmin stubs the RBACAdmin port the handlers consume (the
// production implementation is the auth-forwarding HTTP client). It
// captures write inputs + the audit metadata travelling on ctx so tests
// keep asserting behavior at the same interface boundary the auth client
// implements.
type captureRBACAdmin struct {
	created        *rbac.Role
	assigned       *rbac.Assignment
	attachedGrants []rbac.ScopeRoleGrant
	detachedIDs    []uint
	revokedIDs     []uint
	permissionIDs  []uint
	addedRoleID    uint
	addedParentID  uint
	lastAudit      rbac.AuditContext
	lastAuditQuery rbac.AuditLogQuery
	roles          []rbac.Role      // returned by ListRoles; nil for most tests
	roleDetail     *rbac.RoleDetail // returned by GetRoleDetail when set
}

// roleScopeKind mirrors the role fixtures the legacy captureRBACStore
// stubbed via GetRoleByID. The auth service validates role existence +
// scope match server-side; the stub reproduces those responses so the
// scope-grant flows keep their status assertions.
func (s *captureRBACAdmin) roleScopeKind(roleID uint) (rbac.ScopeKind, bool) {
	switch roleID {
	case 3, 10, 22:
		return rbac.ScopeOrg, true
	case 21:
		return rbac.ScopePlatform, true
	case 23, 24:
		return rbac.ScopeTeam, true
	}
	return "", false
}

func (s *captureRBACAdmin) ListRoles(context.Context, rbac.ScopeKind, *uint) ([]rbac.Role, error) {
	return s.roles, nil
}

func (s *captureRBACAdmin) ListRoleDetails(context.Context, rbac.ScopeKind, *uint) ([]rbac.RoleDetail, error) {
	return nil, nil
}

// GetRoleDetail resolves the same fixtures roleScopeKind knows about, because
// the role-write authority check reads the role before deciding. Roles 3/10/22
// are org-scope catalog rows (no organization_id — the shared system catalog);
// 21 is platform. Anything else is genuinely unknown.
func (s *captureRBACAdmin) GetRoleDetail(ctx context.Context, id uint) (*rbac.RoleDetail, error) {
	if s.roleDetail != nil {
		return s.roleDetail, nil
	}
	kind, ok := s.roleScopeKind(id)
	if !ok {
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerInfrastructure,
			platformerrors.ErrorTypeNotFound,
			"rbac: role not found",
			rbac.ErrNotFound,
			"f8b6c5d4-1234-4a5b-9c8d-7e6f5a4b3c2d")
	}
	return &rbac.RoleDetail{Role: rbac.Role{ID: id, ScopeKind: kind, IsSystem: true}}, nil
}

func (s *captureRBACAdmin) CreateRole(ctx context.Context, role *rbac.Role, permissionIDs []uint) error {
	copied := *role
	copied.ID = 123
	s.created = &copied
	s.permissionIDs = append([]uint(nil), permissionIDs...)
	s.lastAudit = rbac.AuditFromContext(ctx)
	role.ID = copied.ID
	return nil
}

func (s *captureRBACAdmin) UpdateRole(ctx context.Context, _ uint, _ string, _ *string, _ []uint) error {
	s.lastAudit = rbac.AuditFromContext(ctx)
	return nil
}

func (s *captureRBACAdmin) DeleteRole(ctx context.Context, _ uint) error {
	s.lastAudit = rbac.AuditFromContext(ctx)
	return nil
}

func (s *captureRBACAdmin) AddRoleInheritance(_ context.Context, roleID, parentID uint) (*rbac.RoleHierarchyEdge, error) {
	s.addedRoleID = roleID
	s.addedParentID = parentID
	return &rbac.RoleHierarchyEdge{ID: 40, RoleID: roleID, InheritsFromRoleID: parentID}, nil
}

func (s *captureRBACAdmin) DeleteRoleInheritance(context.Context, uint, uint) error {
	return nil
}

func (s *captureRBACAdmin) ListPermissions(context.Context) ([]rbac.Permission, error) {
	return nil, nil
}

func (s *captureRBACAdmin) RolesForPermission(_ context.Context, permissionID uint) ([]rbac.PermissionRoleGrant, error) {
	return []rbac.PermissionRoleGrant{{
		RoleID:    permissionID + 1,
		RoleName:  rbac.RoleAdmin,
		ScopeKind: rbac.ScopeOrg,
	}}, nil
}

func (s *captureRBACAdmin) InheritedRolesForPermission(_ context.Context, permissionID uint) ([]rbac.PermissionInheritedRoleGrant, error) {
	return []rbac.PermissionInheritedRoleGrant{{
		RoleID:    permissionID + 2,
		RoleName:  "qa_lead",
		ScopeKind: rbac.ScopeOrg,
		Via:       []rbac.RoleHierarchyRef{{RoleID: permissionID + 1, RoleName: rbac.RoleAdmin, ScopeKind: rbac.ScopeOrg}},
	}}, nil
}

func (s *captureRBACAdmin) ListAssignmentsByPrincipal(_ context.Context, kind rbac.PrincipalKind, id uint) ([]rbac.Assignment, error) {
	return []rbac.Assignment{{
		ID:            10,
		PrincipalKind: kind,
		PrincipalID:   id,
		RoleName:      rbac.RoleAdmin,
		ScopeKind:     rbac.ScopeOrg,
		ScopeID:       uintPtr(42),
	}}, nil
}

func (s *captureRBACAdmin) EffectivePermissionsForPrincipal(context.Context, rbac.PrincipalKind, uint) ([]rbac.EffectivePermission, error) {
	return []rbac.EffectivePermission{{
		AssignmentID:   10,
		RoleName:       rbac.RoleAdmin,
		ScopeKind:      rbac.ScopeOrg,
		ScopeID:        uintPtr(42),
		PermissionID:   20,
		PermissionName: "org.member.read",
		Resource:       "member",
		Action:         "read",
	}}, nil
}

func (s *captureRBACAdmin) ListAssignmentsByScope(context.Context, rbac.Scope) ([]rbac.Assignment, error) {
	return nil, nil
}

func (s *captureRBACAdmin) Assign(ctx context.Context, principalKind rbac.PrincipalKind, principalID, roleID uint, scope rbac.Scope, grantedBy uint, expiresAt *time.Time, reason string) (*rbac.Assignment, error) {
	a := &rbac.Assignment{
		ID:            77,
		PrincipalKind: principalKind,
		PrincipalID:   principalID,
		RoleID:        roleID,
		ScopeKind:     scope.Kind,
		ScopeID:       scope.ID,
		GrantedAt:     time.Now(),
		ExpiresAt:     expiresAt,
	}
	if grantedBy != 0 {
		gb := grantedBy
		a.GrantedByUserID = &gb
	}
	if reason != "" {
		r := reason
		a.Reason = &r
	}
	copied := *a
	s.assigned = &copied
	s.lastAudit = rbac.AuditFromContext(ctx)
	return a, nil
}

func (s *captureRBACAdmin) Revoke(ctx context.Context, id uint, _ rbac.PrincipalKind, _ uint) error {
	s.lastAudit = rbac.AuditFromContext(ctx)
	s.revokedIDs = append(s.revokedIDs, id)
	return nil
}

func (s *captureRBACAdmin) TransferOwnership(context.Context, rbac.Scope, uint, uint, uint) error {
	return nil
}

func (s *captureRBACAdmin) ListAuditLog(_ context.Context, query rbac.AuditLogQuery) (*rbac.AuditLogPage, error) {
	s.lastAuditQuery = query
	return &rbac.AuditLogPage{
		Rows: []rbac.AuditLogEntry{{
			ID:         1,
			OccurredAt: time.Date(2026, 5, 8, 12, 0, 0, 0, time.UTC),
			ActorKind:  "user",
			ActorID:    uintPtr(42),
			Action:     "assignment.grant",
			TargetKind: "assignment",
			TargetID:   99,
		}},
		Page:     query.Page,
		PageSize: query.PageSize,
		Total:    1,
	}, nil
}

func uintPtr(v uint) *uint {
	return &v
}
