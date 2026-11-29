package orgprovisioning

import (
	"context"
	"errors"
	"testing"

	"tokamak/core/internal/domain/organization"
)

// fakeRequester models auth's ensure endpoint: one intent per user,
// converging every call for the same user onto it (PP-4).
type fakeRequester struct {
	byUser map[uint]Intent
	calls  int
	err    error
	next   int
}

func (f *fakeRequester) EnsureIntentForUser(_ context.Context, userID uint) (Intent, error) {
	f.calls++
	if f.err != nil {
		return Intent{}, f.err
	}
	if existing, ok := f.byUser[userID]; ok {
		return existing, nil
	}
	f.next++
	intent := Intent{ID: "intent-" + string(rune('a'+f.next)), OwnerUserID: userID, State: StateRequested}
	if f.byUser == nil {
		f.byUser = map[uint]Intent{}
	}
	f.byUser[userID] = intent
	return intent, nil
}

type fakeLister struct {
	orgs map[uint][]organization.OrganizationMembershipView
	err  error
}

func (f *fakeLister) ListOrganizationsForUser(_ context.Context, userID uint) ([]organization.OrganizationMembershipView, error) {
	return f.orgs[userID], f.err
}

func TestBootstrapEnsuresOneIntentIndependentOfSharedMembership(t *testing.T) {
	requester := &fakeRequester{}
	lister := &fakeLister{orgs: map[uint][]organization.OrganizationMembershipView{
		8: {{Organization: organization.Organization{ID: 31}}},
	}}
	svc := NewBootstrapService(true, lister, requester, testLogger())

	first, err := svc.EnsurePersonalOrg(context.Background(), 7)
	if err != nil {
		t.Fatalf("first bootstrap: %v", err)
	}
	if first == nil || first.State != PersonalOrgPending || first.IntentID == "" {
		t.Fatalf("first status = %+v, want pending with an intent id", first)
	}
	second, err := svc.EnsurePersonalOrg(context.Background(), 7)
	if err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}
	if second.IntentID != first.IntentID {
		t.Fatalf("second bootstrap got intent %s, want %s", second.IntentID, first.IntentID)
	}
	if len(requester.byUser) != 1 {
		t.Fatalf("%d intents exist after two bootstraps, want 1", len(requester.byUser))
	}

	before := requester.calls
	status, err := svc.EnsurePersonalOrg(context.Background(), 8)
	if err != nil || status == nil || status.State != PersonalOrgPending {
		t.Fatalf("user with org: status = %+v, err = %v; want explicit provisioning status", status, err)
	}
	if requester.calls != before+1 {
		t.Fatalf("a shared member must reach auth; calls went %d -> %d", before, requester.calls)
	}
}

func TestBootstrapReportsUnavailableWhenDisabled(t *testing.T) {
	requester := &fakeRequester{}
	svc := NewBootstrapService(false, &fakeLister{}, requester, testLogger())
	status, err := svc.EnsurePersonalOrg(context.Background(), 7)
	if err != nil || status == nil || status.State != PersonalOrgUnavailable {
		t.Fatalf("disabled: status = %+v, err = %v; want explicit provisioning status", status, err)
	}
	if requester.calls != 0 {
		t.Fatal("disabled bootstrap must not call auth")
	}
}

func TestBootstrapProjectsHandshakeStates(t *testing.T) {
	cases := []struct {
		intent Intent
		want   PersonalOrgStatus
	}{
		{Intent{ID: "i", State: StateRequested}, PersonalOrgStatus{State: PersonalOrgPending, IntentID: "i"}},
		{Intent{ID: "i", State: StateProvisionedCore, OrganizationID: 55, BillingSubjectID: "org_000000000000b001"},
			PersonalOrgStatus{State: PersonalOrgPending, IntentID: "i", OrganizationID: 55, BillingSubjectID: "org_000000000000b001"}},
		{Intent{ID: "i", State: StateActive, OrganizationID: 55, BillingSubjectID: "org_000000000000b001"},
			PersonalOrgStatus{State: PersonalOrgActive, IntentID: "i", OrganizationID: 55, BillingSubjectID: "org_000000000000b001"}},
		{Intent{ID: "i", State: StateFailed, Reason: ReasonTimeout}, PersonalOrgStatus{State: PersonalOrgFailed, IntentID: "i", Reason: "timeout"}},
		{Intent{ID: "i", State: StateBlocked, Reason: ReasonSubjectNotAdmissible}, PersonalOrgStatus{State: PersonalOrgFailed, IntentID: "i", Reason: "subject_not_admissible"}},
	}
	for _, tc := range cases {
		if got := statusOf(tc.intent); *got != tc.want {
			t.Errorf("statusOf(%s) = %+v, want %+v", tc.intent.State, *got, tc.want)
		}
	}
}

func TestBootstrapReportsOldAuthRefusalAsUnavailable(t *testing.T) {
	requester := &fakeRequester{err: ErrUserHasOrganizations}
	svc := NewBootstrapService(true, &fakeLister{}, requester, testLogger())
	status, err := svc.EnsurePersonalOrg(context.Background(), 7)
	if err != nil || status == nil || status.State != PersonalOrgUnavailable {
		t.Fatalf("auth says user has orgs: status = %+v, err = %v; want explicit provisioning status", status, err)
	}

	requester.err = errors.New("auth down")
	if _, err := svc.EnsurePersonalOrg(context.Background(), 7); err == nil {
		t.Fatal("a transport failure must surface so the handler can report unavailable")
	}
}
