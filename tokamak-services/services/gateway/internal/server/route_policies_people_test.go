package server

import (
	"net/http"
	"testing"

	"tokamak/contract"
)

func TestPeopleDirectoryReadDoesNotGrantManagement(t *testing.T) {
	for _, tc := range []struct{ method, path, permission string }{
		{http.MethodGet, "/v1/admin/active-org/members", "org.members.view"},
		// Who is suspended is not a directory read: the listing core's roster
		// hides falls through to the org.admin prefix.
		{http.MethodGet, "/v1/admin/active-org/members/suspended", "org.admin"},
		{http.MethodGet, "/v1/admin/active-org/teams", "org.members.view"},
		{http.MethodGet, "/v1/admin/active-org/teams/42/members", "org.members.view"},
		{http.MethodPut, "/v1/admin/active-org/members/5", "org.admin"},
		// People settings: disable / re-enable are member writes.
		{http.MethodPost, "/v1/admin/active-org/members/5/disable", "org.admin"},
		{http.MethodPost, "/v1/admin/active-org/members/5/enable", "org.admin"},
		{http.MethodDelete, "/v1/admin/active-org/members/5", "org.admin"},
		{http.MethodPost, "/v1/admin/active-org/teams", "org.admin"},
		{http.MethodDelete, "/v1/admin/active-org/teams/42", "org.admin"},
		{http.MethodPut, "/v1/admin/active-org/teams/42/members/5", "org.admin"},
		{http.MethodPost, "/v1/admin/active-org/teams/42/transfer-ownership", "org.admin"},
		// Structure: reads are directory reads, writes are management.
		{http.MethodGet, "/v1/admin/active-org/teams/42/delete-impact", "org.members.view"},
		{http.MethodGet, "/v1/admin/active-org/team-kinds", "org.members.view"},
		{http.MethodPost, "/v1/admin/active-org/teams/42/move", "org.admin"},
		{http.MethodPost, "/v1/admin/active-org/teams/42/archive", "org.admin"},
		{http.MethodPost, "/v1/admin/active-org/teams/42/unarchive", "org.admin"},
		{http.MethodPost, "/v1/admin/active-org/team-kinds", "org.admin"},
		{http.MethodPatch, "/v1/admin/active-org/team-kinds/3", "org.admin"},
		{http.MethodDelete, "/v1/admin/active-org/team-kinds/3", "org.admin"},
		{http.MethodGet, "/v1/admin/active-org/invites", "org.admin"},
		{http.MethodPost, "/v1/admin/active-org/invites", "org.admin"},
		{http.MethodPatch, "/v1/admin/active-org/invites/inv_1/teams", "org.admin"},
		{http.MethodPost, "/v1/admin/active-org/invites/inv_1/deliver", "org.admin"},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			p, ok := matchRoutePolicy(tc.method, tc.path)
			if !ok || p.Service != contract.ServiceCore || p.Permission != tc.permission || p.ScopeKind != contract.ScopeOrg || p.ScopeSource != contract.ScopeStatic || p.Public {
				t.Fatalf("unexpected policy: %+v", p)
			}
		})
	}
}
