package middlewares

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/rbac"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func orgScope(id uint) rbac.Scope { return rbac.Scope{Kind: rbac.ScopeOrg, ID: &id} }

func newSnap(asgns ...rbac.Assignment) *rbac.Snapshot {
	snap := &rbac.Snapshot{
		Assignments: asgns,
		Permissions: map[string]map[string]bool{},
	}
	for _, asgn := range asgns {
		scope := rbac.Scope{Kind: asgn.ScopeKind, ID: asgn.ScopeID}
		grantRoleTestPermissions(snap, scope, asgn.RoleName)
	}
	return snap
}

func grant(snap *rbac.Snapshot, scope rbac.Scope, permissions ...string) {
	if snap.Permissions == nil {
		snap.Permissions = map[string]map[string]bool{}
	}
	key := scope.Key()
	bucket, ok := snap.Permissions[key]
	if !ok {
		bucket = map[string]bool{}
		snap.Permissions[key] = bucket
	}
	for _, permission := range permissions {
		bucket[permission] = true
	}
}

func grantRoleTestPermissions(snap *rbac.Snapshot, scope rbac.Scope, role rbac.RoleName) {
	if scope.Kind != rbac.ScopeOrg {
		return
	}
	switch role {
	case rbac.RoleOwner:
		grant(snap, scope, "org.transfer_ownership", "org.admin", "org.members.invite", "org.members.view")
	case rbac.RoleAdmin:
		grant(snap, scope, "org.admin", "org.members.invite", "org.members.view")
	case rbac.RoleMember:
		grant(snap, scope, "org.members.view")
	}
}

// runWithSnap mounts mw behind a stage that seeds the request's RBAC
// snapshot, mirroring what LoadAccessIntoContext does in production.
func runWithSnap(snap *rbac.Snapshot, h gin.HandlerFunc, mw gin.HandlerFunc) *httptest.ResponseRecorder {
	r := gin.New()
	r.GET("/x", func(c *gin.Context) {
		if snap != nil {
			c.Set(rbacSnapshotKey, snap)
		}
		c.Next()
	}, mw, h)
	rec := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/x", nil)
	r.ServeHTTP(rec, req)
	return rec
}

// Team scope/permission/role gating tests (RequireTeamRole and friends)
// were retired with the team tier: the scope hierarchy is now
// platform -> org -> user.

func TestRequireOrgRole_SingleOrgFallback(t *testing.T) {
	mws := NewRBACMiddlewares(nil)
	snap := newSnap(rbac.Assignment{
		ScopeKind: rbac.ScopeOrg, ScopeID: rbac.PtrUint(99), RoleName: rbac.RoleAdmin,
	})
	rec := runWithSnap(snap, func(c *gin.Context) { c.Status(204) },
		mws.RequireOrgRole(rbac.RoleAdmin, nil))
	require.Equal(t, 204, rec.Code)
}

func TestRequireOrgRole_AcceptsCustomRoleWithAdminPermission(t *testing.T) {
	mws := NewRBACMiddlewares(nil)
	snap := newSnap(rbac.Assignment{
		ScopeKind: rbac.ScopeOrg, ScopeID: rbac.PtrUint(42), RoleName: "qa_lead",
	})
	grant(snap, orgScope(42), "org.admin")
	rec := runWithSnap(snap, func(c *gin.Context) { c.Status(204) },
		mws.RequireOrgRole(rbac.RoleAdmin, func(_ *gin.Context) uint { return 42 }))
	require.Equal(t, 204, rec.Code)
}

func TestRequireOrgRole_ExplicitOrgIDMatches(t *testing.T) {
	mws := NewRBACMiddlewares(nil)
	snap := newSnap(rbac.Assignment{
		ScopeKind: rbac.ScopeOrg, ScopeID: rbac.PtrUint(42), RoleName: rbac.RoleAdmin,
	})
	rec := runWithSnap(snap, func(c *gin.Context) { c.Status(204) },
		mws.RequireOrgRole(rbac.RoleAdmin, func(_ *gin.Context) uint { return 42 }))
	require.Equal(t, 204, rec.Code)
}

func TestRequireOrgRole_AcceptsHigherRole(t *testing.T) {
	mws := NewRBACMiddlewares(nil)
	snap := newSnap(rbac.Assignment{
		ScopeKind: rbac.ScopeOrg, ScopeID: rbac.PtrUint(42), RoleName: rbac.RoleOwner,
	})
	rec := runWithSnap(snap, func(c *gin.Context) { c.Status(204) },
		mws.RequireOrgRole(rbac.RoleAdmin, func(_ *gin.Context) uint { return 42 }))
	require.Equal(t, 204, rec.Code)
}

func TestRequireOrgRole_DeniesLowerRole(t *testing.T) {
	mws := NewRBACMiddlewares(nil)
	snap := newSnap(rbac.Assignment{
		ScopeKind: rbac.ScopeOrg, ScopeID: rbac.PtrUint(42), RoleName: rbac.RoleMember,
	})
	rec := runWithSnap(snap, func(c *gin.Context) { c.Status(204) },
		mws.RequireOrgRole(rbac.RoleAdmin, func(_ *gin.Context) uint { return 42 }))
	require.Equal(t, 403, rec.Code)
}

func TestRequireOrgRole_ExplicitOrgIDDeniesWrongOrg(t *testing.T) {
	mws := NewRBACMiddlewares(nil)
	snap := newSnap(rbac.Assignment{
		ScopeKind: rbac.ScopeOrg, ScopeID: rbac.PtrUint(42), RoleName: rbac.RoleAdmin,
	})
	rec := runWithSnap(snap, func(c *gin.Context) { c.Status(204) },
		mws.RequireOrgRole(rbac.RoleAdmin, func(_ *gin.Context) uint { return 99 }))
	require.Equal(t, 403, rec.Code)
}

func TestRequireOrgRole_NoSnapshotDenies(t *testing.T) {
	mws := NewRBACMiddlewares(nil)
	rec := runWithSnap(nil, func(c *gin.Context) { c.Status(204) },
		mws.RequireOrgRole(rbac.RoleMember, nil))
	require.Equal(t, 403, rec.Code)
}

// RequirePermission routes org.* through the org gate and rejects every
// other prefix outright — the team.* family it used to understand went
// away with the team tier.
func TestRequirePermission_OrgPrefixUsesOrgGate(t *testing.T) {
	mws := NewRBACMiddlewares(nil)
	snap := newSnap(rbac.Assignment{
		ScopeKind: rbac.ScopeOrg, ScopeID: rbac.PtrUint(42), RoleName: rbac.RoleAdmin,
	})
	rec := runWithSnap(snap, func(c *gin.Context) { c.Status(204) },
		mws.RequirePermission("org.admin"))
	require.Equal(t, 204, rec.Code)
}

func TestRequirePermission_UnsupportedScopeDenies(t *testing.T) {
	mws := NewRBACMiddlewares(nil)
	snap := newSnap(rbac.Assignment{
		ScopeKind: rbac.ScopeOrg, ScopeID: rbac.PtrUint(42), RoleName: rbac.RoleAdmin,
	})
	grant(snap, orgScope(42), "team.admin")
	rec := runWithSnap(snap, func(c *gin.Context) { c.Status(204) },
		mws.RequirePermission("team.admin"))
	require.Equal(t, 403, rec.Code)
}

// The supported scope kinds (platform/org) are covered by the role-specific
// tests above and the integration suite.

func TestPtrUint_ZeroReturnsNil(t *testing.T) {
	require.Nil(t, rbac.PtrUint(0))
	require.NotNil(t, rbac.PtrUint(1))
	require.Equal(t, uint(1), *rbac.PtrUint(1))
}

// Sanity-check that test helpers stay aligned with the engine's
// expectations — the snapshot Resolve we exercise above must agree.
func TestSnapshotResolveSanity(t *testing.T) {
	snap := newSnap(rbac.Assignment{
		ScopeKind: rbac.ScopeOrg, ScopeID: rbac.PtrUint(7), RoleName: rbac.RoleAdmin,
	})
	require.Equal(t, rbac.RoleAdmin, snap.Resolve(orgScope(7)))
	require.Equal(t, rbac.RoleName(""), snap.Resolve(orgScope(8)))
}
