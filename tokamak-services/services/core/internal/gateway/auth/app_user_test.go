package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	coredomain "tokamak/core/internal/domain"
	"tokamak/core/internal/domain/user"
)

// fakeProvisionRepo is a user.Repository that only exercises the FindByID /
// ProvisionByID pair the self-heal path touches; every other method panics so
// an accidental dependency surfaces loudly.
type fakeProvisionRepo struct {
	provisioned    *user.User
	provisionCalls int
	renames        []string
}

func (f *fakeProvisionRepo) FindByID(_ context.Context, id uint) (*user.User, error) {
	if f.provisioned != nil && f.provisioned.ID == id {
		return f.provisioned, nil
	}
	return nil, nil
}

func (f *fakeProvisionRepo) ProvisionByID(_ context.Context, u *user.User) (*user.User, error) {
	f.provisionCalls++
	f.provisioned = u
	return u, nil
}

func (f *fakeProvisionRepo) FindByIssuerAndSubject(context.Context, string, string) (*user.User, error) {
	panic("unused")
}
func (f *fakeProvisionRepo) FindByEmail(context.Context, string) (*user.User, error) { panic("unused") }
func (f *fakeProvisionRepo) List(context.Context, user.ListParams) (*user.ListResult, error) {
	panic("unused")
}
func (f *fakeProvisionRepo) Upsert(context.Context, *user.User) (*user.User, error) { panic("unused") }
func (f *fakeProvisionRepo) SetPoolExcluded(context.Context, uint, bool) error { panic("unused") }
func (f *fakeProvisionRepo) UpdateLastLogin(context.Context, uint) error       { panic("unused") }
func (f *fakeProvisionRepo) CreateAgent(context.Context, *user.User) (*user.User, error) {
	panic("unused")
}
func (f *fakeProvisionRepo) SetAgentEnabled(context.Context, uint, bool) error { panic("unused") }

func newTestContext(t *testing.T, p coredomain.Principal) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/me/permissions", nil)
	c.Set("principal", p)
	return c, rec
}

// A gateway delegation (auth_method=gateway_delegation) for an account that
// has no Core row yet must be self-healed: provisioned under the delegation's
// subject (the auth user id) and allowed through.
func TestEnsureAppUser_SelfHealsDelegatedUser(t *testing.T) {
	repo := &fakeProvisionRepo{}
	h := NewAuthHandler(user.NewService(repo), zerolog.Nop())

	c, rec := newTestContext(t, coredomain.Principal{
		ID:          "190793",
		Subject:     "190793",
		Issuer:      "tokamak-gateway",
		Email:       "invitee@example.com",
		AuthMethod:  coredomain.AuthMethodJWT,
		Credentials: map[string]string{"auth_method": "gateway_delegation"},
	})

	h.ensureAppUser()(c)

	if c.IsAborted() {
		t.Fatalf("expected request to proceed, aborted with status %d", rec.Code)
	}
	if repo.provisionCalls != 1 || repo.provisioned == nil || repo.provisioned.ID != 190793 {
		t.Fatalf("expected exactly one self-heal provision of user 190793, calls=%d provisioned=%+v", repo.provisionCalls, repo.provisioned)
	}
	if repo.provisioned.Email == nil || *repo.provisioned.Email != "invitee@example.com" {
		t.Fatalf("expected provisioned email carried from delegation, got %+v", repo.provisioned.Email)
	}
	if usr, ok := GetUserFromContext(c); !ok || usr.ID != 190793 {
		t.Fatalf("expected provisioned app user in context, ok=%v usr=%+v", ok, usr)
	}
}

func TestEnsureAppUser_SelfHealsDelegatedUserWithExternalSubject(t *testing.T) {
	repo := &fakeProvisionRepo{}
	h := NewAuthHandler(user.NewService(repo), zerolog.Nop())

	c, rec := newTestContext(t, coredomain.Principal{
		ID:          "191533",
		Subject:     "dac87ae1-8cc0-4339-ab29-7d61b80e9058",
		Issuer:      "tokamak",
		Email:       "invitee@example.com",
		AuthMethod:  coredomain.AuthMethodJWT,
		Credentials: map[string]string{"auth_method": "gateway_delegation"},
	})

	h.ensureAppUser()(c)

	if c.IsAborted() {
		t.Fatalf("expected request to proceed, aborted with status %d", rec.Code)
	}
	if repo.provisionCalls != 1 || repo.provisioned == nil || repo.provisioned.ID != 191533 {
		t.Fatalf("expected exactly one self-heal provision of user 191533, calls=%d provisioned=%+v", repo.provisionCalls, repo.provisioned)
	}
	if repo.provisioned.Subject != "191533" {
		t.Fatalf("expected numeric provisioned subject, got %q", repo.provisioned.Subject)
	}
}

// A non-delegation token (Core's own minted JWT, no gateway_delegation marker)
// for a missing user must NOT be self-healed — it 401s as before, so a real
// lookup bug can't be masked by silently minting accounts.
func TestEnsureAppUser_DoesNotSelfHealWithoutDelegationMarker(t *testing.T) {
	repo := &fakeProvisionRepo{}
	h := NewAuthHandler(user.NewService(repo), zerolog.Nop())

	c, rec := newTestContext(t, coredomain.Principal{
		ID:         "190793",
		Subject:    "190793",
		Issuer:     "tokamak",
		Email:      "someone@example.com",
		AuthMethod: coredomain.AuthMethodJWT,
	})

	h.ensureAppUser()(c)

	if !c.IsAborted() || rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 abort for non-delegation token with missing user, aborted=%v code=%d", c.IsAborted(), rec.Code)
	}
	if repo.provisionCalls != 0 {
		t.Fatalf("must not provision for non-delegation token, calls=%d", repo.provisionCalls)
	}
}

// With the legacy auth-compat surface gone, only tokamak /
// tokamak-gateway issuers may reach core. An external-IdP token must be
// rejected with 401 instead of minting a local user via EnsureUser.
func TestEnsureAppUser_RejectsExternalIssuer(t *testing.T) {
	repo := &fakeProvisionRepo{}
	h := NewAuthHandler(user.NewService(repo), zerolog.Nop())

	c, rec := newTestContext(t, coredomain.Principal{
		ID:         "ext-user",
		Subject:    "dac87ae1-8cc0-4339-ab29-7d61b80e9058",
		Issuer:     "https://keycloak.example.com/realms/tokamak",
		Email:      "someone@example.com",
		AuthMethod: coredomain.AuthMethodJWT,
	})

	h.ensureAppUser()(c)

	if !c.IsAborted() || rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 abort for external issuer, aborted=%v code=%d", c.IsAborted(), rec.Code)
	}
	if repo.provisionCalls != 0 {
		t.Fatalf("must not provision for external issuer, calls=%d", repo.provisionCalls)
	}
}

// A delegation with no email (e.g. a service principal) must not be
// provisioned — email is the meaningful field for a human account.
func TestEnsureAppUser_DoesNotSelfHealWithoutEmail(t *testing.T) {
	repo := &fakeProvisionRepo{}
	h := NewAuthHandler(user.NewService(repo), zerolog.Nop())

	c, _ := newTestContext(t, coredomain.Principal{
		ID:          "190793",
		Subject:     "190793",
		Issuer:      "tokamak-gateway",
		AuthMethod:  coredomain.AuthMethodJWT,
		Credentials: map[string]string{"auth_method": "gateway_delegation"},
	})

	h.ensureAppUser()(c)

	if !c.IsAborted() {
		t.Fatal("expected 401 abort for delegation without email")
	}
	if repo.provisionCalls != 0 {
		t.Fatalf("must not provision without an email, calls=%d", repo.provisionCalls)
	}
}

func (f *fakeProvisionRepo) RenameServicePrincipal(_ context.Context, id uint, name string) error {
	f.renames = append(f.renames, name)
	if f.provisioned != nil && f.provisioned.ID == id {
		f.provisioned.Name = &name
	}
	return nil
}
