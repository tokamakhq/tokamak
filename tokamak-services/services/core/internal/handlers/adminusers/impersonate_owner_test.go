package adminusers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/user"
)

// Impersonating an org's owner is the ONLY way a platform operator reaches an
// org's internals once the wall is up, so its refusals matter as much as its
// success: an org with no owner must not silently resolve to some other
// member, and a disabled deployment must not mint a session at all.

// --- fakes ---------------------------------------------------------------

type userRepoFake struct {
	byID map[uint]*user.User
}

func (f *userRepoFake) FindByID(_ context.Context, id uint) (*user.User, error) {
	return f.byID[id], nil
}
func (f *userRepoFake) FindByIssuerAndSubject(context.Context, string, string) (*user.User, error) {
	return nil, nil
}
func (f *userRepoFake) FindByEmail(context.Context, string) (*user.User, error) { return nil, nil }
func (f *userRepoFake) List(context.Context, user.ListParams) (*user.ListResult, error) {
	return &user.ListResult{}, nil
}
func (f *userRepoFake) Upsert(_ context.Context, u *user.User) (*user.User, error) { return u, nil }
func (f *userRepoFake) ProvisionByID(_ context.Context, u *user.User) (*user.User, error) {
	return u, nil
}
func (f *userRepoFake) UpdateLastLogin(context.Context, uint) error              { return nil }

// tokenIssuerFake records what an impersonation session was minted for.
type tokenIssuerFake struct {
	issuedFor     *contract.AppUser
	impersonator  string
	storedForUser uint
}

func (f *tokenIssuerFake) IssueImpersonationAccessToken(u *contract.AppUser, _ []string, impersonatorID, _ string) (string, error) {
	f.issuedFor = u
	f.impersonator = impersonatorID
	return "access-token", nil
}
func (f *tokenIssuerFake) IssueRefreshToken(*contract.AppUser) (string, error) {
	return "refresh-token", nil
}
func (f *tokenIssuerFake) StoreRefreshToken(_ context.Context, userID uint, _ string, _ time.Time) error {
	f.storedForUser = userID
	return nil
}
func (f *tokenIssuerFake) AccessTTL() time.Duration  { return time.Hour }
func (f *tokenIssuerFake) RefreshTTL() time.Duration { return 24 * time.Hour }

// --- harness -------------------------------------------------------------

func newImpersonateHarness(t *testing.T, enabled bool, owner *uint) (*ImpersonateHandler, *tokenIssuerFake, uint) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	orgStore := newOrgStoreFake()
	orgID := uint(7)
	orgStore.orgs[orgID] = &organization.Organization{ID: orgID, Name: "Acme", OwnerID: owner}
	orgSvc := organization.NewService(orgStore, nil)

	email := "owner@example.com"
	userSvc := user.NewService(&userRepoFake{byID: map[uint]*user.User{
		42: {ID: 42, Email: &email},
	}})

	issuer := &tokenIssuerFake{}
	h := NewImpersonateHandler(
		&config.Config{AdminImpersonationEnabled: enabled},
		issuer, userSvc, orgSvc, nil, zerolog.Nop(),
	)
	return h, issuer, orgID
}

func callImpersonateOwner(h *ImpersonateHandler, orgID uint, principalID string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/admin/organizations/7/impersonate-owner", http.NoBody)
	c.Params = gin.Params{{Key: "id", Value: uintToDecimal(orgID)}}
	c.Set("principal", domain.Principal{ID: principalID, Email: "admin@example.com"})
	h.ImpersonateOrganizationOwner(c)
	return w
}

func uintToDecimal(v uint) string { return strconv.FormatUint(uint64(v), 10) }

// --- tests ---------------------------------------------------------------

func TestImpersonateOrganizationOwnerMintsForTheRecordedOwner(t *testing.T) {
	ownerID := uint(42)
	h, issuer, orgID := newImpersonateHarness(t, true, &ownerID)

	w := callImpersonateOwner(h, orgID, "1")

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if issuer.issuedFor == nil || issuer.issuedFor.ID != 42 {
		t.Fatalf("session minted for %#v, want the org's owner (42)", issuer.issuedFor)
	}
	if issuer.impersonator != "1" {
		t.Fatalf("impersonator recorded as %q, want the calling admin", issuer.impersonator)
	}
	if issuer.storedForUser != 42 {
		t.Fatalf("refresh token stored for user %d, want 42", issuer.storedForUser)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if body["access_token"] != "access-token" {
		t.Fatalf("response missing the minted access token: %s", w.Body.String())
	}
}

// An orphaned org must fail loudly. Falling back to "some admin" would hand
// the platform a way back into an org the wall says it cannot enter.
func TestImpersonateOrganizationOwnerRefusesOrphanedOrg(t *testing.T) {
	h, issuer, orgID := newImpersonateHarness(t, true, nil)

	w := callImpersonateOwner(h, orgID, "1")

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for an org with no owner, got %d: %s", w.Code, w.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["error"] != "no_owner" {
		t.Fatalf("expected the no_owner error code, got %s", w.Body.String())
	}
	if issuer.issuedFor != nil {
		t.Fatalf("no session may be minted for an orphaned org, got %#v", issuer.issuedFor)
	}
}

func TestImpersonateOrganizationOwnerRespectsTheDisableFlag(t *testing.T) {
	ownerID := uint(42)
	h, issuer, orgID := newImpersonateHarness(t, false, &ownerID)

	w := callImpersonateOwner(h, orgID, "1")

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when ADMIN_IMPERSONATION_ENABLED is false, got %d: %s", w.Code, w.Body.String())
	}
	if issuer.issuedFor != nil {
		t.Fatalf("no session may be minted while impersonation is disabled, got %#v", issuer.issuedFor)
	}
}

// The self-impersonation guard compares ids numerically. A formatted-string
// comparison would still work here, but it silently fails open for any
// principal id that isn't a bare integer.
func TestImpersonateOrganizationOwnerRefusesSelfImpersonation(t *testing.T) {
	ownerID := uint(42)
	h, issuer, orgID := newImpersonateHarness(t, true, &ownerID)

	w := callImpersonateOwner(h, orgID, "42")

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 impersonating yourself, got %d: %s", w.Code, w.Body.String())
	}
	if issuer.issuedFor != nil {
		t.Fatalf("no session may be minted, got %#v", issuer.issuedFor)
	}
}

// An org whose owner_id points at an account that no longer exists is
// unenterable and must say so, rather than minting a session for nobody. The
// FK is ON DELETE SET NULL so this is normally impossible — but a mirror lag or
// a restored backup can produce it, and the 404 is what tells the operator to
// assign a new owner.
func TestImpersonateOrganizationOwnerRefusesWhenOwnerAccountIsGone(t *testing.T) {
	missingOwner := uint(4242) // not in the user repo fake
	h, issuer, orgID := newImpersonateHarness(t, true, &missingOwner)

	w := callImpersonateOwner(h, orgID, "1")

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when the recorded owner has no account, got %d: %s", w.Code, w.Body.String())
	}
	if issuer.issuedFor != nil {
		t.Fatalf("no session may be minted for a missing owner, got %#v", issuer.issuedFor)
	}
}

func TestImpersonateOrganizationOwnerRefusesUnknownOrg(t *testing.T) {
	ownerID := uint(42)
	h, issuer, _ := newImpersonateHarness(t, true, &ownerID)

	w := callImpersonateOwner(h, 999, "1")

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for an unknown org, got %d: %s", w.Code, w.Body.String())
	}
	if issuer.issuedFor != nil {
		t.Fatalf("no session may be minted, got %#v", issuer.issuedFor)
	}
}

func (f *userRepoFake) RenameServicePrincipal(context.Context, uint, string) error { return nil }
