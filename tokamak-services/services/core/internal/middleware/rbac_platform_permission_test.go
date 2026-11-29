package middlewares

import (
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/rbac"
)

func TestRequirePermission_PlatformScope(t *testing.T) {
	for _, permission := range []string{rbac.PermAdminWorkspaceManage, "platform.organization.view"} {
		t.Run(permission, func(t *testing.T) {
			platform := newSnap()
			grant(platform, rbac.Scope{Kind: rbac.ScopePlatform}, permission)
			orgOnly := newSnap()
			grant(orgOnly, orgScope(1), permission, "org.admin")
			unrelated := newSnap()
			grant(unrelated, rbac.Scope{Kind: rbac.ScopePlatform}, "admin.models.manage")
			for _, tc := range []struct {
				name string
				snap *rbac.Snapshot
				want int
			}{
				{"platform grant", platform, 204},
				{"organization grant cannot cross scope", orgOnly, 403},
				{"different platform permission", unrelated, 403},
				{"empty snapshot", newSnap(), 403},
				{"missing snapshot", nil, 403},
			} {
				t.Run(tc.name, func(t *testing.T) {
					rec := runWithSnap(tc.snap, func(c *gin.Context) { c.Status(204) },
						NewRBACMiddlewares(nil).RequirePermission(permission))
					require.Equal(t, tc.want, rec.Code)
				})
			}
		})
	}
}
