package server

import (
	"net/http"
	"testing"

	"tokamak/contract"
)

// The platform console's People filters add two reads. Both are
// platform-scope and ride existing prefix rows on purpose:
//
//   - GET /v1/admin/organizations/:id/teams uses the /v1/admin/organizations
//     row (admin.workspace.manage), the same gate as the rest of the :id
//     family — team NAMES of one organization, never its roster or usage;
//   - GET /v1/admin/directory/platform-roles uses the /v1/admin/directory row
//     (admin.users.manage), the gate the People list itself carries.
//
// Neither may fall to an org-scoped row: the console reaches them with no
// active organization, and platform standing must not stand in for org.admin.
func TestPlatformPeopleFilterReadsArePlatformScoped(t *testing.T) {
	for _, tc := range []struct{ method, path, permission string }{
		{http.MethodGet, "/v1/admin/organizations/7/teams", "admin.workspace.manage"},
		{http.MethodGet, "/v1/admin/organizations/org_abc/teams", "admin.workspace.manage"},
		{http.MethodGet, "/v1/admin/directory/platform-roles", "admin.users.manage"},
		{http.MethodGet, "/v1/admin/users", "admin.users.manage"},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			p, ok := matchRoutePolicy(tc.method, tc.path)
			if !ok || p.Service != contract.ServiceCore || p.Permission != tc.permission ||
				p.ScopeKind != contract.ScopePlatform || p.ScopeSource != contract.ScopeStatic || p.Public || p.PurposeBased {
				t.Fatalf("unexpected policy: %+v", p)
			}
		})
	}
}
