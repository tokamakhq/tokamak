package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// The platform-role reads answer about other people's standing, so
// they sit behind the same service token as the rest of the directory.
func TestPlatformRoleRoutesRequireServiceToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, path := range []string{
		"/api/auth/internal/users/directory/platform-roles",
		"/api/auth/internal/users/directory/platform-roles?roles=admin,owner",
		"/auth/internal/users/directory/platform-roles",
		"/api/auth/internal/users/directory/platform-role-names",
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, path, nil)
		if !handleUserDirectoryRoutes(c, nil, nil) {
			t.Fatalf("%s was not claimed by the directory dispatcher", path)
		}
		if rec.Code == http.StatusOK {
			t.Fatalf("%s answered 200 without a service token", path)
		}
	}
}

func TestValidRoleName(t *testing.T) {
	for _, ok := range []string{"owner", "admin", "billing_admin", "member", "role-2"} {
		if !validRoleName(ok) {
			t.Fatalf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "Admin", "a,b", "a b", "x'; drop", "{owner}"} {
		if validRoleName(bad) {
			t.Fatalf("%q should be rejected", bad)
		}
	}
}
