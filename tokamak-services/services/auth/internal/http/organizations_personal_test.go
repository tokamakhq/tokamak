package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"tokamak/auth/internal/domain/identity"
)

// TestListOrganizations_CarriesIsPersonal: the switcher payload flags the D2
// personal org from the mirrored column (mirrored from core), and the
// field is ALWAYS present so the web app reads a boolean, never an absence.
func TestListOrganizations_CarriesIsPersonal(t *testing.T) {
	core := fakeCoreAuthServer(t, `{"id":"23","organization_id":7}`, `{}`)
	defer core.Close()
	fake := &fakeOrgStore{list: []identity.OrganizationMembership{
		{ID: 7, PublicID: "org_0000000000000007", Name: "Acme", Slug: "acme-1a2b3c4d", Role: "admin"},
		{ID: 9, PublicID: "org_0000000000000009", Name: "Personal", Slug: "personal-0f1e2d3c4b5a496887786655443322f1", Role: "owner", IsPersonal: true},
	}}
	router := orgRouter(t, core.URL, fake)

	rec := orgRequest(t, router, http.MethodGet, "/v1/me/organizations", "", "Bearer session-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Data) != 2 {
		t.Fatalf("got %d orgs, want 2", len(body.Data))
	}
	for i, want := range []string{"false", "true"} {
		raw, ok := body.Data[i]["is_personal"]
		if !ok {
			t.Fatalf("org %d: is_personal is absent; the field must always be present", i)
		}
		if string(raw) != want {
			t.Errorf("org %d: is_personal = %s, want %s", i, raw, want)
		}
	}
}

// TestSyncOrganizationIsPersonalFallsBackToSlugShape: a core older than
// the schema sends no is_personal at all, and only then is the slug
// shape consulted. An explicit value from a newer core is believed as-is —
// even when it disagrees with the slug — and the shape is the exact
// `personal-<32 hex>` PersonalOrgSlug mints, not the bare prefix a customer's
// org named "Personal" would also carry.
func TestSyncOrganizationIsPersonalFallsBackToSlugShape(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name string
		req  syncOrganizationRequest
		want bool
	}{
		{"explicit true", syncOrganizationRequest{Slug: "acme-1a2b3c4d", IsPersonal: &yes}, true},
		{"explicit false beats slug", syncOrganizationRequest{Slug: "personal-0f1e2d3c4b5a496887786655443322f1", IsPersonal: &no}, false},
		{"absent, intent-shaped slug", syncOrganizationRequest{Slug: "personal-0f1e2d3c4b5a496887786655443322f1"}, true},
		{"absent, customer org named Personal", syncOrganizationRequest{Slug: "personal-1a2b3c4d"}, false},
		{"absent, ordinary", syncOrganizationRequest{Slug: "acme-1a2b3c4d"}, false},
		{"absent, empty slug", syncOrganizationRequest{}, false},
	}
	for _, tc := range cases {
		if got := isPersonalOrg(tc.req); got != tc.want {
			t.Errorf("%s: isPersonalOrg = %v, want %v", tc.name, got, tc.want)
		}
	}
}
