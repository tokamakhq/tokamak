package mebootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/orgprovisioning"
)

type stubRequester struct {
	intents map[uint]orgprovisioning.Intent
	calls   int
	err     error
}

func (s *stubRequester) EnsureIntentForUser(_ context.Context, userID uint) (orgprovisioning.Intent, error) {
	s.calls++
	if s.err != nil {
		return orgprovisioning.Intent{}, s.err
	}
	if existing, ok := s.intents[userID]; ok {
		return existing, nil
	}
	intent := orgprovisioning.Intent{ID: "intent-1", OwnerUserID: userID, State: orgprovisioning.StateRequested}
	if s.intents == nil {
		s.intents = map[uint]orgprovisioning.Intent{}
	}
	s.intents[userID] = intent
	return intent, nil
}

type stubLister struct {
	orgs map[uint][]organization.OrganizationMembershipView
}

func (s *stubLister) ListOrganizationsForUser(_ context.Context, userID uint) ([]organization.OrganizationMembershipView, error) {
	return s.orgs[userID], nil
}

func bootstrapAs(t *testing.T, h *Handler, userID int64) map[string]json.RawMessage {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/me/bootstrap", nil)
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: userID, Type: contract.PrincipalUser, Email: "user@example.com", Subject: "sub", EmailVerified: true, OnboardingEligible: true},
	})
	h.Bootstrap(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return body
}

func TestBootstrapCreatesPersonalIntentIndependentOfSharedMembership(t *testing.T) {
	requester := &stubRequester{}
	lister := &stubLister{orgs: map[uint][]organization.OrganizationMembershipView{
		8: {{Organization: organization.Organization{ID: 31}}},
	}}
	h := NewHandler(nil, nil, orgprovisioning.NewBootstrapService(true, lister, requester, zerolog.New(io.Discard)), nil)

	body := bootstrapAs(t, h, 7)
	for _, key := range []string{"ok", "user_id", "result"} {
		if _, ok := body[key]; !ok {
			t.Errorf("existing field %q is missing from the bootstrap response", key)
		}
	}
	var personal orgprovisioning.PersonalOrgStatus
	if err := json.Unmarshal(body["personal_org"], &personal); err != nil {
		t.Fatalf("personal_org missing or malformed: %v (body %s)", err, body)
	}
	if personal.State != orgprovisioning.PersonalOrgPending || personal.IntentID != "intent-1" {
		t.Fatalf("personal_org = %+v, want pending intent-1", personal)
	}

	body = bootstrapAs(t, h, 7)
	if err := json.Unmarshal(body["personal_org"], &personal); err != nil || personal.IntentID != "intent-1" {
		t.Fatalf("second bootstrap personal_org = %+v (%v), want the same intent", personal, err)
	}
	if len(requester.intents) != 1 || requester.calls != 2 {
		t.Fatalf("intents = %d, calls = %d; want one intent converged on by two bootstraps", len(requester.intents), requester.calls)
	}

	body = bootstrapAs(t, h, 8)
	if _, present := body["personal_org"]; !present {
		t.Fatalf("a shared member must receive personal_org; got %s", body["personal_org"])
	}
	if requester.calls != 3 {
		t.Fatalf("a shared member must reach auth; calls = %d", requester.calls)
	}
}

// TestBootstrapNeverFailsLoginOnPersonalOrgError: bootstrap is the login path.
// An auth outage on the ensure call reports `unavailable` and still answers 200.
func TestBootstrapNeverFailsLoginOnPersonalOrgError(t *testing.T) {
	requester := &stubRequester{err: errors.New("auth down")}
	h := NewHandler(nil, nil, orgprovisioning.NewBootstrapService(true, &stubLister{}, requester, zerolog.New(io.Discard)), nil)
	body := bootstrapAs(t, h, 7)
	var personal orgprovisioning.PersonalOrgStatus
	if err := json.Unmarshal(body["personal_org"], &personal); err != nil {
		t.Fatalf("personal_org missing: %v", err)
	}
	if personal.State != orgprovisioning.PersonalOrgUnavailable {
		t.Fatalf("state = %q, want unavailable", personal.State)
	}
}

func TestBootstrapReportsUnavailableWhenDisabled(t *testing.T) {
	h := NewHandler(nil, nil, orgprovisioning.NewBootstrapService(false, &stubLister{}, &stubRequester{}, zerolog.New(io.Discard)), nil)
	if body := bootstrapAs(t, h, 7); string(body["personal_org"]) != `{"state":"unavailable"}` {
		t.Fatalf("disabled: personal_org = %s, want unavailable", body["personal_org"])
	}
	nilSvc := NewHandler(nil, nil, nil, nil)
	if body := bootstrapAs(t, nilSvc, 7); string(body["personal_org"]) != `{"state":"unavailable"}` {
		t.Fatalf("unwired: personal_org = %s, want unavailable", body["personal_org"])
	}
}
