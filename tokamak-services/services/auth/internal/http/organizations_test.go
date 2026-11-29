package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/domain/identity"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

type fakeOrgStore struct {
	list      []identity.OrganizationMembership
	listErr   error
	setErr    error
	gotUserID int64
	gotOrgID  int64
}

func (f *fakeOrgStore) ListUserOrganizations(_ context.Context, userID int64) ([]identity.OrganizationMembership, error) {
	f.gotUserID = userID
	return f.list, f.listErr
}

func (f *fakeOrgStore) SetActiveOrganization(_ context.Context, userID, orgID int64) error {
	f.gotUserID = userID
	f.gotOrgID = orgID
	return f.setErr
}

// orgRouter builds a gin engine wired to the org handlers. orgs may be nil to
// exercise the "store unavailable" path. The authorizer resolves the caller's
// identity via the core fallback (store is nil), so callers pass a fake core.
func orgRouter(t *testing.T, coreURL string, orgs orgStore) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	authz := newAuthorizer(coreURL, true, nil)
	authz.orgs = orgs
	router := gin.New()
	router.GET("/v1/me/organizations", authz.handleListOrganizations)
	router.PUT("/v1/me/active-organization", authz.handleSetActiveOrganization)
	return router
}

func orgRequest(t *testing.T, router *gin.Engine, method, path, body, auth string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *strings.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestListOrganizations_ReturnsCallerOrgs(t *testing.T) {
	core := fakeCoreAuthServer(t, `{"id":"23","organization_id":7}`, `{}`)
	defer core.Close()
	fake := &fakeOrgStore{list: []identity.OrganizationMembership{
		{ID: 1, PublicID: "org_tok", Name: "Tokamak", Slug: "tokamak", Role: "owner", Active: true},
		{ID: 9, PublicID: "org_han", Name: "Hansung University", Slug: "hansung", Role: "admin", Active: false},
	}}

	rec := orgRequest(t, orgRouter(t, core.URL, fake), http.MethodGet, "/v1/me/organizations", "", "Bearer user-token")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if fake.gotUserID != 23 {
		t.Fatalf("resolved user id = %d, want 23", fake.gotUserID)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"Tokamak"`) || !strings.Contains(body, `"Hansung University"`) {
		t.Fatalf("expected both org names in body, got %s", body)
	}
	if !strings.Contains(body, `"active":true`) {
		t.Fatalf("expected an active org flag, got %s", body)
	}
}

func TestListOrganizations_RequiresCredential(t *testing.T) {
	fake := &fakeOrgStore{}
	rec := orgRequest(t, orgRouter(t, "http://core.invalid", fake), http.MethodGet, "/v1/me/organizations", "", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
}

func TestListOrganizations_StoreUnavailable(t *testing.T) {
	// orgs == nil → 503 regardless of credential.
	rec := orgRequest(t, orgRouter(t, "http://core.invalid", nil), http.MethodGet, "/v1/me/organizations", "", "Bearer x")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
	}
}

func TestSetActiveOrganization_Success(t *testing.T) {
	core := fakeCoreAuthServer(t, `{"id":"23","organization_id":7}`, `{}`)
	defer core.Close()
	fake := &fakeOrgStore{}

	rec := orgRequest(t, orgRouter(t, core.URL, fake), http.MethodPut,
		"/v1/me/active-organization", `{"organization_id":9}`, "Bearer user-token")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if fake.gotUserID != 23 || fake.gotOrgID != 9 {
		t.Fatalf("set called with (user=%d, org=%d), want (23, 9)", fake.gotUserID, fake.gotOrgID)
	}
	if !strings.Contains(rec.Body.String(), `"active_organization_id":9`) {
		t.Fatalf("expected active_organization_id in body, got %s", rec.Body.String())
	}
}

func TestSetActiveOrganization_NotMemberIsForbidden(t *testing.T) {
	core := fakeCoreAuthServer(t, `{"id":"23"}`, `{}`)
	defer core.Close()
	fake := &fakeOrgStore{setErr: authpostgres.ErrNotOrgMember}

	rec := orgRequest(t, orgRouter(t, core.URL, fake), http.MethodPut,
		"/v1/me/active-organization", `{"organization_id":42}`, "Bearer user-token")

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
}

func TestSetActiveOrganization_RejectsMissingOrgID(t *testing.T) {
	fake := &fakeOrgStore{}
	router := orgRouter(t, "http://core.invalid", fake)

	for _, body := range []string{`{}`, `{"organization_id":0}`, `not-json`} {
		rec := orgRequest(t, router, http.MethodPut, "/v1/me/active-organization", body, "Bearer user-token")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %q: status = %d, want 400", body, rec.Code)
		}
	}
	if fake.gotOrgID != 0 {
		t.Fatalf("store should not be called on invalid body")
	}
}

// A credential the store rejects (expired signature, malformed JWT, unknown
// subject) must answer 401 like every other authenticated surface — not the
// StatusBadGateway default. Verified live before the fix: an expired token got
// 502 from GET /v1/me/organizations and 401 from GET /v1/me/identity, so the
// SPA treated its own stale session as a backend outage instead of refreshing.
func TestListOrganizations_RejectedCredentialIsUnauthorized(t *testing.T) {
	// core-compat off and store nil → a.identity() returns ErrInvalidCredential,
	// which is exactly what an expired/garbage bearer produces in production.
	gin.SetMode(gin.TestMode)
	authz := newAuthorizer("", false, nil)
	authz.orgs = &fakeOrgStore{}
	router := gin.New()
	router.GET("/v1/me/organizations", authz.handleListOrganizations)

	rec := orgRequest(t, router, http.MethodGet, "/v1/me/organizations", "", "Bearer expired.or.garbage")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (a rejected credential is not a bad gateway); body=%s",
			rec.Code, rec.Body.String())
	}
}

// Same contract on the sibling handler — it shares callerUserID.
func TestSetActiveOrganization_RejectedCredentialIsUnauthorized(t *testing.T) {
	gin.SetMode(gin.TestMode)
	authz := newAuthorizer("", false, nil)
	authz.orgs = &fakeOrgStore{}
	router := gin.New()
	router.PUT("/v1/me/active-organization", authz.handleSetActiveOrganization)

	rec := orgRequest(t, router, http.MethodPut, "/v1/me/active-organization",
		`{"organization_id":9}`, "Bearer expired.or.garbage")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
}

// A caller who has never switched organizations has users.active_organization_id
// NULL, so the store reports active=false on every row. GET /v1/me/identity
// resolves one anyway (withDefaultActiveOrg), so the switcher showed no
// organization selected while every request acted inside one. Both now apply
// the same rule.
func TestListOrganizations_MarksAnActiveOrgWhenNoneIsPersisted(t *testing.T) {
	core := fakeCoreAuthServer(t, `{"id":"23"}`, `{}`)
	defer core.Close()
	fake := &fakeOrgStore{list: []identity.OrganizationMembership{
		{ID: 9, PublicID: "org_han", Name: "Hansung", Role: "member", Active: false},
		{ID: 1, PublicID: "org_tok", Name: "Tokamak", Role: "owner", Active: false},
	}}

	rec := orgRequest(t, orgRouter(t, core.URL, fake), http.MethodGet, "/v1/me/organizations", "", "Bearer user-token")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Count(body, `"active":true`) != 1 {
		t.Fatalf("exactly one org must be reported active, got %s", body)
	}
	// The store orders by name, and withDefaultActiveOrg takes the first — so
	// the first row the store returned is the one that must be flagged.
	if !strings.Contains(body, `"id":9,"public_id":"org_han","name":"Hansung","role":"member","active":true`) {
		t.Fatalf("the first org the store returned must be the active one, got %s", body)
	}
}

// An org the user HAS switched to stays the active one.
func TestListOrganizations_RespectsAPersistedActiveOrg(t *testing.T) {
	core := fakeCoreAuthServer(t, `{"id":"23"}`, `{}`)
	defer core.Close()
	fake := &fakeOrgStore{list: []identity.OrganizationMembership{
		{ID: 9, PublicID: "org_han", Name: "Hansung", Role: "member", Active: false},
		{ID: 1, PublicID: "org_tok", Name: "Tokamak", Role: "owner", Active: true},
	}}

	rec := orgRequest(t, orgRouter(t, core.URL, fake), http.MethodGet, "/v1/me/organizations", "", "Bearer user-token")

	body := rec.Body.String()
	if strings.Count(body, `"active":true`) != 1 {
		t.Fatalf("exactly one org must be active, got %s", body)
	}
	if !strings.Contains(body, `"id":1,"public_id":"org_tok","name":"Tokamak","role":"owner","active":true`) {
		t.Fatalf("the persisted active org must win, got %s", body)
	}
}
