package mebootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"tokamak/contract"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/orgprovisioning"
	"tokamak/core/internal/domain/user"
	"tokamak/core/internal/domain/userbootstrap"
)

func TestBootstrapIneligiblePrincipalsHaveNoSideEffects(t *testing.T) {
	for _, principal := range []contract.Principal{
		{ID: 7, Type: contract.PrincipalUser, Email: "raw@example.com"},
		{ID: 7, Type: contract.PrincipalUser, Email: "verified@example.com", EmailVerified: true},
		{ID: 7, Type: contract.PrincipalUser, OnboardingEligible: true},
	} {
		requester := &stubRequester{}
		users := &onboardingUserRepo{}
		handler := NewHandler(nil, user.NewService(users), orgprovisioning.NewBootstrapService(true, &stubLister{}, requester, zerolog.New(io.Discard)), nil)
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/me/bootstrap", nil)
		contract.SetAuthorizedRequest(ctx, contract.AuthorizedRequest{Principal: principal})
		contract.SetAppUser(ctx, &contract.AppUser{ID: 7})
		handler.Bootstrap(ctx)
		if users.created == nil || users.created.ID != 7 || !users.login {
			t.Fatal("ineligible human lost identity or login materialization")
		}
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"onboarding_eligible":false`) || strings.Contains(recorder.Body.String(), "personal_org") || requester.calls != 0 {
			t.Fatalf("principal %+v: %d %s calls=%d", principal, recorder.Code, recorder.Body.String(), requester.calls)
		}
	}
}

type onboardingUserRepo struct {
	user.Repository
	created *user.User
	login   bool
}

func (repo *onboardingUserRepo) FindByID(context.Context, uint) (*user.User, error) { return nil, nil }
func (repo *onboardingUserRepo) ProvisionByID(_ context.Context, person *user.User) (*user.User, error) {
	repo.created = person
	return person, nil
}
func (repo *onboardingUserRepo) UpdateLastLogin(context.Context, uint) error {
	repo.login = true
	return nil
}

func TestBootstrapRechecksEligibilityBeforeEnrollment(t *testing.T) {
	requester := &stubRequester{err: orgprovisioning.ErrOnboardingIneligible}
	handler := NewHandler(nil, nil, orgprovisioning.NewBootstrapService(true, &stubLister{}, requester, zerolog.New(io.Discard)), nil)
	body := bootstrapAs(t, handler, 7)
	if string(body["onboarding_eligible"]) != "false" || body["personal_org"] != nil || requester.calls != 1 {
		t.Fatalf("stale delegation bypassed eligibility: %+v", body)
	}
}

func TestBootstrapRejectsServiceAndKeyPrincipals(t *testing.T) {
	for _, kind := range []contract.PrincipalType{contract.PrincipalService, contract.PrincipalAPIKey} {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/me/bootstrap", nil)
		contract.SetAuthorizedRequest(ctx, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, Type: kind, EmailVerified: true, OnboardingEligible: true}})
		NewHandler(nil, nil, nil, nil).Bootstrap(ctx)
		if recorder.Code != http.StatusForbidden {
			t.Fatalf("nonhuman bootstrap: %d %s", recorder.Code, recorder.Body.String())
		}
	}
}

type enrollmentStore struct {
	organization.Store
	calls int
}

func (store *enrollmentStore) ListOrganizationsByEmailDomain(context.Context, string) ([]organization.Organization, error) {
	return []organization.Organization{{ID: 31, AllowedEmailDomains: []string{"example.com"}}}, nil
}

func (store *enrollmentStore) EnrollOrganizationMember(ctx context.Context, _ *organization.Member, _ string, publish func(context.Context) error) (bool, error) {
	store.calls++
	if store.calls > 1 {
		return false, nil
	}
	return true, publish(ctx)
}

func TestDomainEnrollmentDoesNotDependOnPersonalProvisioning(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		enabled   bool
		unwired   bool
		err       error
		wantCalls int
	}{
		{name: "disabled", wantCalls: 1},
		{name: "unwired", unwired: true, wantCalls: 1},
		{name: "unavailable", enabled: true, err: errors.New("auth unavailable"), wantCalls: 1},
		{name: "ineligible", enabled: true, err: orgprovisioning.ErrOnboardingIneligible},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			store := &enrollmentStore{}
			personal := orgprovisioning.NewBootstrapService(testCase.enabled, &stubLister{}, &stubRequester{err: testCase.err}, zerolog.New(io.Discard))
			if testCase.unwired {
				personal = nil
			}
			handler := NewHandler(userbootstrap.NewService(organization.NewService(store, nil)), nil, personal, nil)
			body := bootstrapAs(t, handler, 7)
			if store.calls != testCase.wantCalls {
				t.Fatalf("enrollment calls=%d want=%d", store.calls, testCase.wantCalls)
			}
			if testCase.wantCalls > 0 && string(body["personal_org"]) != `{"state":"unavailable"}` {
				t.Fatalf("personal status=%s", body["personal_org"])
			}
		})
	}
}

func TestNewEnrollmentWaitsForNextBootstrapMirrorCheckWithoutSecondIntentRequest(t *testing.T) {
	owner := uint(7)
	requester := &stubRequester{intents: map[uint]orgprovisioning.Intent{7: {
		ID: "intent-active", State: orgprovisioning.StateActive, OrganizationID: 9,
		Memberships: []orgprovisioning.OnboardingMembership{{ID: 9, IsPersonal: true, Role: "owner"}},
	}}}
	lister := &stubLister{orgs: map[uint][]organization.OrganizationMembershipView{7: {{
		Organization: organization.Organization{ID: 9, IsPersonal: true, OwnerID: &owner}, Role: organization.RoleAdmin,
	}}}}
	personal := orgprovisioning.NewBootstrapService(true, lister, requester, zerolog.New(io.Discard))
	handler := NewHandler(userbootstrap.NewService(organization.NewService(&enrollmentStore{}, nil)), nil, personal, nil)
	body := bootstrapAs(t, handler, 7)
	var status orgprovisioning.PersonalOrgStatus
	if err := json.Unmarshal(body["personal_org"], &status); err != nil {
		t.Fatal(err)
	}
	if status.State != orgprovisioning.PersonalOrgPending || requester.calls != 1 {
		t.Fatalf("status=%+v requester calls=%d", status, requester.calls)
	}
	lister.orgs[7] = append(lister.orgs[7], organization.OrganizationMembershipView{
		Organization: organization.Organization{ID: 31}, Role: organization.RoleMember,
	})
	intent := requester.intents[7]
	intent.Memberships = append(intent.Memberships, orgprovisioning.OnboardingMembership{ID: 31, Role: "member"})
	requester.intents[7] = intent
	body = bootstrapAs(t, handler, 7)
	if err := json.Unmarshal(body["personal_org"], &status); err != nil {
		t.Fatal(err)
	}
	if status.State != orgprovisioning.PersonalOrgActive || requester.calls != 2 {
		t.Fatalf("mirrored status=%+v requester calls=%d", status, requester.calls)
	}
}
