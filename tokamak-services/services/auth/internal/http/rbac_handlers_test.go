package httpapi

import (
	"net/http"
	"testing"

	"tokamak/auth/internal/domain/rbac"
)

func TestRBACRoleIDFromPath(t *testing.T) {
	for _, tc := range []struct {
		path string
		want int64
		ok   bool
	}{
		{"/api/auth/rbac/roles/42", 42, true},
		{"/auth/rbac/roles/7", 7, true},
		{"/api/auth/rbac/roles/42/", 42, true},
		{"/api/auth/rbac/roles/42/inherits", 0, false},
		{"/api/auth/rbac/roles", 0, false},
		{"/api/auth/rbac/roles/-1", 0, false},
		{"/api/auth/rbac/roles/abc", 0, false},
	} {
		got, ok := rbacRoleIDFromPath(tc.path)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("rbacRoleIDFromPath(%q) = (%d, %v), want (%d, %v)", tc.path, got, ok, tc.want, tc.ok)
		}
	}
}

func TestRBACAssignmentPublicIDFromPath(t *testing.T) {
	for _, tc := range []struct {
		path string
		want string
		ok   bool
	}{
		{"/api/auth/rbac/assignments/rba_abc", "rba_abc", true},
		{"/auth/rbac/assignments/rba_xyz", "rba_xyz", true},
		{"/api/auth/rbac/assignments/rba_abc/", "rba_abc", true},
		{"/api/auth/rbac/assignments", "", false},
		{"/api/auth/rbac/assignments/", "", false},
		{"/api/auth/rbac/assignments/a/b", "", false},
	} {
		got, ok := rbacAssignmentPublicIDFromPath(tc.path)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("rbacAssignmentPublicIDFromPath(%q) = (%q, %v), want (%q, %v)", tc.path, got, ok, tc.want, tc.ok)
		}
	}
}

// Both owner floors must answer 409 on the PUBLIC route, not just the internal
// one. ErrScopeOwnerFloor fell through to the default and came back 500, which
// tells the caller "auth broke, retry" about a request that was understood and
// deliberately refused.
func TestRBACErrorResponseMapsBothOwnerFloorsTo409(t *testing.T) {
	for _, err := range []error{rbac.ErrLastPlatformAdminFloor, rbac.ErrScopeOwnerFloor} {
		status, body := rbacErrorResponse(err, "fallback")
		if status != http.StatusConflict {
			t.Errorf("%v: status = %d, want 409", err, status)
		}
		if body["code"] != "owner_floor" {
			t.Errorf("%v: code = %v, want owner_floor", err, body["code"])
		}
	}
}
