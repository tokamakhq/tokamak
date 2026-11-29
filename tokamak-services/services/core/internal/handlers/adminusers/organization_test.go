package adminusers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/organization"
)

// orgStoreFake is a minimal in-memory organization.Store for exercising the
// AdminOrganizationHandler active-org endpoints. Only the methods the active-org
// handlers touch carry real behavior; the rest are interface stubs.
type orgStoreFake struct {
	orgs         map[uint]*organization.Organization
	members      map[string]*organization.Member // key: "orgID:userID"
	users        []organization.UserEmail
	usersByEmail map[string]uint
	// memberTeams is what ListMemberTeams returns (include=teams).
	memberTeams map[uint][]organization.MemberTeam
}

func mkey(orgID, userID uint) string {
	return fmt.Sprintf("%d:%d", orgID, userID)
}

func newOrgStoreFake() *orgStoreFake {
	return &orgStoreFake{
		orgs: map[uint]*organization.Organization{
			1: {ID: 1, Name: "Default", IsDefault: true},
			7: {ID: 7, Name: "Org7", AllowedEmailDomains: []string{"org7.com"}, OwnerID: uintPtr(1)},
		},
		members:      map[string]*organization.Member{},
		usersByEmail: map[string]uint{},
	}
}

func TestMemberDirectoryDoesNotFallBackWithoutAnActingOrganization(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewAdminOrganizationHandler(organization.NewService(newOrgStoreFake(), nil), nil, nil, nil, nil)
	c, response := orgCtx(0, http.MethodGet, "", nil)
	h.ListActiveOrgMembers(c)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("unscoped directory returned %d: %s", response.Code, response.Body.String())
	}
}

func (f *orgStoreFake) GetDefaultOrganization(context.Context) (*organization.Organization, error) {
	for _, o := range f.orgs {
		if o.IsDefault {
			return o, nil
		}
	}
	return nil, context.Canceled
}
func (f *orgStoreFake) GetOrganizationByID(_ context.Context, id uint) (*organization.Organization, error) {
	return f.orgs[id], nil
}
func (f *orgStoreFake) GetOrganizationByPublicID(_ context.Context, publicID string) (*organization.Organization, error) {
	for _, o := range f.orgs {
		if o != nil && o.PublicID == publicID {
			return o, nil
		}
	}
	return nil, nil
}
func (f *orgStoreFake) GetOrganizationBySlug(_ context.Context, slug string) (*organization.Organization, error) {
	for _, o := range f.orgs {
		if o != nil && o.Slug == slug {
			return o, nil
		}
	}
	return nil, nil
}
func (f *orgStoreFake) ListOrganizationMembers(_ context.Context, orgID uint) ([]organization.Member, error) {
	var out []organization.Member
	for _, m := range f.members {
		if m.OrganizationID == orgID {
			out = append(out, *m)
		}
	}
	return out, nil
}
func (f *orgStoreFake) UpsertOrganizationMember(_ context.Context, m *organization.Member) error {
	cp := *m
	cp.ID = 1
	f.members[mkey(m.OrganizationID, m.UserID)] = &cp
	return nil
}

func (f *orgStoreFake) EnrollOrganizationMember(ctx context.Context, member *organization.Member, email string, publish func(context.Context) error) (bool, error) {
	return false, nil
}
func (f *orgStoreFake) RemoveOrganizationMember(_ context.Context, orgID, userID uint) error {
	delete(f.members, mkey(orgID, userID))
	return nil
}
func (f *orgStoreFake) GetMembership(_ context.Context, orgID, userID uint) (*organization.Member, error) {
	return f.members[mkey(orgID, userID)], nil
}
func (f *orgStoreFake) ListOrganizationsForUser(_ context.Context, userID uint) ([]organization.OrganizationMembershipView, error) {
	var out []organization.OrganizationMembershipView
	for _, m := range f.members {
		if m.UserID != userID {
			continue
		}
		if o := f.orgs[m.OrganizationID]; o != nil && o.ArchivedAt == nil {
			out = append(out, organization.OrganizationMembershipView{Organization: *o, Role: m.Role})
		}
	}
	return out, nil
}
func (f *orgStoreFake) ListAutoJoinDomains(_ context.Context, orgID uint) ([]string, error) {
	if o := f.orgs[orgID]; o != nil {
		return o.AllowedEmailDomains, nil
	}
	return nil, nil
}
func (f *orgStoreFake) SetAutoJoinDomains(_ context.Context, orgID uint, domains []string) ([]string, error) {
	if o := f.orgs[orgID]; o != nil {
		o.AllowedEmailDomains = domains
	}
	return nil, nil
}
func (f *orgStoreFake) SetOrganizationInternalModel(_ context.Context, orgID uint, model string) error {
	if o := f.orgs[orgID]; o != nil {
		o.InternalModel = model
	}
	return nil
}
func (f *orgStoreFake) MergeOrganizationFeatures(ctx context.Context, orgID uint, partial map[string]bool) error {
	if o := f.orgs[orgID]; o != nil {
		merged, err := organization.MergeFeatures(ctx, o.EnabledFeatures, partial)
		if err != nil {
			return err
		}
		o.EnabledFeatures = merged
	}
	return nil
}
func (f *orgStoreFake) ListUsersByEmailDomains(context.Context, []string) ([]organization.UserEmail, error) {
	return f.users, nil
}

// --- interface stubs (unused by the active-org handlers) ---
func (f *orgStoreFake) ListOrganizationsByEmailDomain(context.Context, string) ([]organization.Organization, error) {
	return nil, nil
}

func (f *orgStoreFake) ListOrganizations(context.Context, bool) ([]organization.Organization, error) {
	return nil, nil
}
func (f *orgStoreFake) CreateOrganization(context.Context, *organization.Organization) error {
	return nil
}
func (f *orgStoreFake) UpdateOrganizationName(context.Context, uint, string) error { return nil }
func (f *orgStoreFake) SetOrganizationArchived(context.Context, uint, bool) error  { return nil }
func (f *orgStoreFake) SetOrganizationOwner(_ context.Context, orgID, ownerUserID uint) error {
	if o := f.orgs[orgID]; o != nil {
		id := ownerUserID
		o.OwnerID = &id
	}
	return nil
}

// GetUserIDByEmail resolves any address in usersByEmail. Org creation now
// requires an owner_email, so the fake has to be able to find one.
func (f *orgStoreFake) GetUserIDByEmail(_ context.Context, email string) (uint, bool, error) {
	id, ok := f.usersByEmail[email]
	return id, ok, nil
}

// newHandler builds an AdminOrganizationHandler over the fake store. userService
// is nil — the active-org member list tolerates that (skips name/email enrichment).
func newHandler() (*AdminOrganizationHandler, *orgStoreFake) {
	store := newOrgStoreFake()
	svc := organization.NewService(store, nil)
	return NewAdminOrganizationHandler(svc, nil, nil, nil, nil), store
}

// orgCtx builds a gin context whose AuthorizedRequest pins the active org, with
// optional path params and JSON body.
func orgCtx(orgID int64, method, body string, params gin.Params) (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, "/", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, "/", nil)
	}
	c.Request = r
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		// The default caller is user 1, the owner of org 7 (see
		// newOrgStoreFake); callerCtx picks another.
		Principal: contract.Principal{OrgID: orgID, ID: 1},
	})
	// SetAuthorizedRequest replaced c.Request with a context-augmented copy.
	c.Params = params
	return c, rec
}

func TestListActiveOrgMembers(t *testing.T) {
	h, store := newHandler()
	store.members[mkey(7, 42)] = &organization.Member{OrganizationID: 7, UserID: 42, Role: organization.RoleMember}
	store.members[mkey(1, 99)] = &organization.Member{OrganizationID: 1, UserID: 99, Role: organization.RoleAdmin}

	c, rec := orgCtx(7, http.MethodGet, "", nil)
	h.ListActiveOrgMembers(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []organizationMemberDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].UserID != 42 {
		t.Fatalf("members = %+v, want exactly org7 user 42", resp.Data)
	}
}

func TestUpsertAndRemoveActiveOrgMember(t *testing.T) {
	h, store := newHandler()

	c, rec := orgCtx(7, http.MethodPut, `{"role":"member"}`, gin.Params{{Key: "user_id", Value: "42"}})
	h.UpsertActiveOrgMember(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if store.members[mkey(7, 42)] == nil {
		t.Fatal("member not persisted to org 7")
	}

	c, _ = orgCtx(7, http.MethodDelete, "", gin.Params{{Key: "user_id", Value: "42"}})
	h.RemoveActiveOrgMember(c)
	// gin defers WriteHeader when there's no body, so assert on the writer's
	// recorded status rather than the recorder code.
	if c.Writer.Status() != http.StatusNoContent {
		t.Fatalf("remove status = %d, want 204", c.Writer.Status())
	}
	if store.members[mkey(7, 42)] != nil {
		t.Fatal("member not removed from org 7")
	}
}

func TestUpsertActiveOrgMemberInvalidID(t *testing.T) {
	h, _ := newHandler()
	c, rec := orgCtx(7, http.MethodPut, `{"role":"member"}`, gin.Params{{Key: "user_id", Value: "0"}})
	h.UpsertActiveOrgMember(c)
	if rec.Code == http.StatusOK {
		t.Fatalf("expected non-200 for invalid user_id, got %d", rec.Code)
	}
}

func TestActiveOrgSettingsRoundTrip(t *testing.T) {
	h, store := newHandler()

	// GET returns the active org's domains.
	c, rec := orgCtx(7, http.MethodGet, "", nil)
	h.GetActiveOrgSettings(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("get settings status = %d; body=%s", rec.Code, rec.Body.String())
	}

	// PUT with no recognised field must not clobber the domains.
	c, rec = orgCtx(7, http.MethodPut, `{}`, nil)
	h.UpdateActiveOrgSettings(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("update settings status = %d; body=%s", rec.Code, rec.Body.String())
	}
	if len(store.orgs[7].AllowedEmailDomains) != 1 {
		t.Fatalf("domains clobbered: %v", store.orgs[7].AllowedEmailDomains)
	}
}

func TestOrganizationFeaturesRoundTrip(t *testing.T) {
	h, store := newHandler()

	// GET resolves every known key to its default for an untouched org.
	c, rec := orgCtx(0, http.MethodGet, "", gin.Params{{Key: "id", Value: "7"}})
	h.GetOrganizationFeatures(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("get features status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Data struct {
			Features map[string]bool `json:"features"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !got.Data.Features[organization.FeatureAnalytics] || !got.Data.Features[organization.FeatureMemberUsageTransparency] ||
		got.Data.Features[organization.FeatureGuardrails] {
		t.Fatalf("features = %v, want the surface keys on and the opt-ins off by default", got.Data.Features)
	}

	// PATCH a partial map: only the named key flips.
	c, rec = orgCtx(0, http.MethodPatch, `{"features":{"analytics":false}}`, gin.Params{{Key: "id", Value: "7"}})
	h.UpdateOrganizationFeatures(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch features status = %d; body=%s", rec.Code, rec.Body.String())
	}
	if store.orgs[7].FeatureEnabled(organization.FeatureAnalytics) {
		t.Fatal("analytics not disabled for org 7")
	}
	if !store.orgs[7].FeatureEnabled(organization.FeatureMemberUsageTransparency) {
		t.Fatal("member usage transparency must stay enabled after a partial patch")
	}

	// Unknown keys are rejected.
	c, rec = orgCtx(0, http.MethodPatch, `{"features":{"bogus":true}}`, gin.Params{{Key: "id", Value: "7"}})
	h.UpdateOrganizationFeatures(c)
	if rec.Code == http.StatusOK {
		t.Fatalf("expected validation failure for unknown key, got %d", rec.Code)
	}

	// Empty body is rejected.
	c, rec = orgCtx(0, http.MethodPatch, `{}`, gin.Params{{Key: "id", Value: "7"}})
	h.UpdateOrganizationFeatures(c)
	if rec.Code == http.StatusOK {
		t.Fatalf("expected validation failure for empty features map, got %d", rec.Code)
	}
}

func TestCreateOrganizationWithTemplate(t *testing.T) {
	h, store := newHandler()
	store.usersByEmail["founder@example.com"] = 99
	c, rec := orgCtx(0, http.MethodPost,
		`{"name":"API Org","template":"api_only","owner_email":"founder@example.com"}`, nil)
	h.CreateOrganization(c)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Data organizationDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for key, enabled := range got.Data.EnabledFeatures {
		if enabled {
			t.Fatalf("api_only org: feature %s should be disabled", key)
		}
	}

	c, rec = orgCtx(0, http.MethodPost, `{"name":"Bad","template":"nope"}`, nil)
	h.CreateOrganization(c)
	if rec.Code == http.StatusCreated {
		t.Fatal("expected validation failure for unknown template")
	}
}

func TestCreateOrganizationSelfServe(t *testing.T) {
	h, store := newHandler()

	// No authenticated user on the context -> unauthorized, nothing created.
	c, rec := orgCtx(0, http.MethodPost, `{"name":"Ghost Org"}`, nil)
	h.CreateOrganizationSelfServe(c)
	if rec.Code == http.StatusCreated {
		t.Fatalf("expected failure with no authenticated user, got %d", rec.Code)
	}

	c, rec = orgCtx(0, http.MethodPost, `{"name":"My New Org"}`, nil)
	c.Set(contract.AppUserContextKey, &contract.AppUser{ID: 42})
	h.CreateOrganizationSelfServe(c)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Data organizationDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if store.members[mkey(got.Data.ID, 42)] == nil {
		t.Fatal("creator was not added as a member of the new org")
	}
}

func TestListOrganizationsSelfServe(t *testing.T) {
	h, store := newHandler()

	// No authenticated user on the context -> unauthorized.
	c, rec := orgCtx(0, http.MethodGet, "", nil)
	h.ListOrganizationsSelfServe(c)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 with no authenticated user; body=%s", rec.Code, rec.Body.String())
	}

	// Member of org 7 only (org 1 belongs to someone else) -> sees only org 7.
	store.members[mkey(7, 42)] = &organization.Member{OrganizationID: 7, UserID: 42, Role: organization.RoleMember}
	store.members[mkey(1, 99)] = &organization.Member{OrganizationID: 1, UserID: 99, Role: organization.RoleAdmin}

	c, rec = orgCtx(0, http.MethodGet, "", nil)
	c.Set(contract.AppUserContextKey, &contract.AppUser{ID: 42})
	h.ListOrganizationsSelfServe(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Data []organizationMembershipDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got.Data) != 1 || got.Data[0].ID != 7 {
		t.Fatalf("orgs = %+v, want only org 7", got.Data)
	}
	if got.Data[0].Role != string(organization.RoleMember) {
		t.Fatalf("role = %q, want member", got.Data[0].Role)
	}
}

func TestBackfillActiveOrgMembers(t *testing.T) {
	h, store := newHandler()
	store.users = []organization.UserEmail{{UserID: 11, Email: "a@org7.com"}}

	c, rec := orgCtx(7, http.MethodPost, "", nil)
	h.BackfillActiveOrgMembers(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("backfill status = %d; body=%s", rec.Code, rec.Body.String())
	}
	if store.members[mkey(7, 11)] == nil {
		t.Fatal("backfill did not enroll the matched user into org 7")
	}
}

// An organization with no owner is one nobody can administer once platform
// standing stops satisfying org-scoped checks, and impersonate-owner has no
// target to become. The platform create endpoint therefore refuses to mint one.
func TestCreateOrganizationRequiresAnOwnerEmail(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, _ := newHandler()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/admin/organizations",
		strings.NewReader(`{"name":"Ownerless"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	h.CreateOrganization(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without owner_email, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "owner_email") {
		t.Fatalf("the refusal should name the missing field, got %s", w.Body.String())
	}
}
