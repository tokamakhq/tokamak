package usage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/team"
	"tokamak/core/internal/domain/usagelimits"
)

func runWriteError(t *testing.T, err error) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	writeUsageLimitWriteError(c, err)
	return rec
}

func TestWriteUsageLimitWriteErrorValidationIs400WithMessage(t *testing.T) {
	rec := runWriteError(t, usagelimits.NewValidationError("limit_usd must be less than 1000000"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "limit_usd must be less than 1000000") {
		t.Fatalf("expected validation message in body, got %s", rec.Body.String())
	}
}

func TestWriteUsageLimitWriteErrorClampIs422(t *testing.T) {
	rec := runWriteError(t, &usagelimits.ClampError{})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d", rec.Code)
	}
}

func TestWriteUsageLimitWriteErrorNotFoundIs404(t *testing.T) {
	rec := runWriteError(t, usagelimits.ErrPolicyNotFound)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestWriteUsageLimitWriteErrorUnknownIsOpaque500(t *testing.T) {
	// Persistence errors (e.g. "ERROR: numeric field overflow (SQLSTATE
	// 22003)") must not leak internals to the client.
	rec := runWriteError(t, errors.New("ERROR: numeric field overflow (SQLSTATE 22003)"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "SQLSTATE") {
		t.Fatalf("raw DB error leaked to response: %s", rec.Body.String())
	}
}

// ── GET /v1/usage/limits/current: the org comes from the principal ─────────
//
// C2 (plan §3). The route used to let the CALLER nominate the organization:
// `?organization_id=<victim>` (or the X-Tokamak-Organization-ID header on a
// direct cluster-internal call) reached ResolveSubject unchecked, and the answer
// is another tenant's spend caps and their consumption against them. Nothing
// re-checked it, because the route had no gateway policy row either — the query
// parameter was the only gate there was.

// limitRepoStub is a usagelimits.Repository that records which subject it was
// asked about and controls the membership answer.
//
// It records the QUERY rather than only answering it, because "the caller's own
// org reached the query" is the security property and a status code alone cannot
// demonstrate it.
type limitRepoStub struct {
	// memberOf is the set of orgs the caller genuinely belongs to.
	memberOf map[uint]bool
	// memberErr makes the membership check unanswerable.
	memberErr error
	// soleOrg is what ResolveSingleOrganizationForUser answers, i.e. the
	// pre-existing fallback for a caller who nominated nothing.
	soleOrg *uint

	gotStatusSubject usagelimits.Subject
	statusCalls      int
	memberChecks     int
}

func (s *limitRepoStub) UserInOrg(_ context.Context, _, orgID uint) (bool, error) {
	s.memberChecks++
	if s.memberErr != nil {
		return false, s.memberErr
	}
	return s.memberOf[orgID], nil
}

func (s *limitRepoStub) ResolveSingleOrganizationForUser(context.Context, uint) (*uint, error) {
	return s.soleOrg, nil
}

func (s *limitRepoStub) CurrentStatus(_ context.Context,
	req usagelimits.CheckRequest) (*usagelimits.CheckResult, error) {
	s.statusCalls++
	s.gotStatusSubject = req.Subject
	return &usagelimits.CheckResult{Allowed: true}, nil
}

func (s *limitRepoStub) BudgetWorkspace(context.Context, uint, time.Time) (*usagelimits.BudgetWorkspace, error) {
	return nil, nil
}

func (s *limitRepoStub) SetBudgetTimeZone(context.Context, uint, string) error { return nil }
func (s *limitRepoStub) SpendRows(context.Context, usagelimits.Policy, time.Time, time.Time, *string) ([]usagelimits.SpendRow, error) {
	return nil, nil
}

func (s *limitRepoStub) TeamInOrg(context.Context, uint, uint) (bool, error) { return false, nil }

func (s *limitRepoStub) ListPolicies(context.Context) ([]usagelimits.Policy, error) { return nil, nil }
func (s *limitRepoStub) GetPolicy(context.Context, int64) (*usagelimits.Policy, error) {
	return nil, nil
}
func (s *limitRepoStub) CreatePolicy(context.Context, *usagelimits.Policy) (*usagelimits.Policy, error) {
	return nil, nil
}
func (s *limitRepoStub) UpdatePolicy(context.Context, int64,
	usagelimits.PolicyPatch) (*usagelimits.Policy, error) {
	return nil, nil
}
func (s *limitRepoStub) DeletePolicy(context.Context, int64) error { return nil }
func (s *limitRepoStub) GetWindow(context.Context, int64) (*usagelimits.Window, error) {
	return nil, nil
}
func (s *limitRepoStub) ResetWindow(context.Context, int64, time.Time, *usagelimits.WindowAdjustment) (*usagelimits.Window, error) {
	return nil, nil
}
func (s *limitRepoStub) ExtendWindow(context.Context, int64, time.Time, usagelimits.WindowAdjustment) (*usagelimits.Window, error) {
	return nil, nil
}
func (s *limitRepoStub) ListWindowAdjustments(context.Context, int64, int) ([]usagelimits.WindowAdjustment, error) {
	return nil, nil
}
func (s *limitRepoStub) PoliciesForHierarchy(context.Context, usagelimits.ScopeKind, *uint,
	bool, ...uint) ([]usagelimits.Policy, error) {
	return nil, nil
}
func (s *limitRepoStub) DescendantPolicies(context.Context,
	usagelimits.Policy) ([]usagelimits.Policy, error) {
	return nil, nil
}
func (s *limitRepoStub) ListPoliciesForOrg(context.Context, uint) ([]usagelimits.Policy, error) {
	return nil, nil
}
func (s *limitRepoStub) CheckAndReserve(context.Context,
	usagelimits.CheckRequest) (*usagelimits.CheckResult, error) {
	return &usagelimits.CheckResult{Allowed: true}, nil
}
func (s *limitRepoStub) FinalizeReservationGroup(context.Context, string, usagelimits.Amount) error {
	return nil
}
func (s *limitRepoStub) CancelReservationGroup(context.Context, string) error { return nil }

const (
	testCallerUserID = uint(7)
	testCallerOrgID  = uint(42)
	testOtherOrgID   = uint(99)
)

// currentStatusRequest drives the handler with a verified principal (both the
// AppUser it authenticates on and the AuthorizedRequest the active org is read
// from), plus whatever nomination the caller supplied.
func currentStatusRequest(t *testing.T, repo *limitRepoStub,
	activeOrg uint, query, header string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	target := "/v1/usage/limits/current"
	if query != "" {
		target += "?organization_id=" + query
	}
	c.Request = httptest.NewRequest(http.MethodGet, target, nil)
	if header != "" {
		c.Request.Header.Set("X-Tokamak-Organization-ID", header)
	}
	contract.SetAppUser(c, &contract.AppUser{ID: testCallerUserID})
	if activeOrg > 0 {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
			Principal: contract.Principal{ID: int64(testCallerUserID), OrgID: int64(activeOrg)},
		})
	}
	h := NewUsageHandler(nil, usagelimits.NewService(repo), nil, nil, nil, nil, nil, nil, nil, nil)
	h.GetCurrentUsageLimitStatus(c)
	return rec
}

func TestCurrentUsageLimitStatusResolvesTheOrgFromThePrincipal(t *testing.T) {
	for name, tc := range map[string]struct {
		activeOrg   uint
		query       string
		header      string
		soleOrg     *uint
		memberOf    map[uint]bool
		wantStatus  int
		wantSubject *uint
		wantChecked bool
	}{
		// The defect, on the query channel: another tenant's id, from a caller who
		// is not in it.
		"a foreign org nominated by query is refused": {
			activeOrg: testCallerOrgID, query: "99",
			wantStatus: http.StatusForbidden, wantChecked: true,
		},
		// THE HEADER CHANNEL IS GONE, not merely validated. The gateway strips
		// X-Tokamak-Organization-ID, so it only ever reached core on a direct
		// cluster-internal call — a header nobody authenticates is a forgery channel,
		// not a nomination. It is IGNORED: the answer is about the active org, and
		// no membership check runs for a value that was never read. Before the read
		// was deleted this case answered 403 (the header nominated, and was refused
		// as a non-member), which is what a regression would look like.
		// The caller is a live member of the active org: since round six the
		// active org is not proof of membership, so the unnominated path checks it.
		"a header is not a nomination and is ignored": {
			activeOrg: testCallerOrgID, header: "99",
			memberOf:   map[uint]bool{testCallerOrgID: true},
			wantStatus: http.StatusOK, wantSubject: ptrUint(testCallerOrgID), wantChecked: true,
		},
		// And a header cannot smuggle a nomination past the query channel's
		// membership check: a member org by query with a foreign org by header
		// answers about the queried one.
		"a header does not override the query nomination": {
			activeOrg: testCallerOrgID, query: "99", header: "7",
			memberOf:   map[uint]bool{testOtherOrgID: true},
			wantStatus: http.StatusOK, wantSubject: ptrUint(testOtherOrgID), wantChecked: true,
		},
		// A caller with NO active org could nominate freely, because there was
		// nothing to compare against.
		"a foreign org nominated with no active org is refused": {
			query: "99", wantStatus: http.StatusForbidden, wantChecked: true,
		},
		"the caller's own org still works": {
			activeOrg: testCallerOrgID, query: "42",
			memberOf:   map[uint]bool{testCallerOrgID: true},
			wantStatus: http.StatusOK, wantSubject: ptrUint(testCallerOrgID), wantChecked: true,
		},
		// Nominating nothing must keep answering about the caller's own org rather
		// than about no org at all — a member read that silently widened would be
		// its own defect.
		"no nomination answers about the active org": {
			activeOrg:  testCallerOrgID,
			memberOf:   map[uint]bool{testCallerOrgID: true},
			wantStatus: http.StatusOK, wantSubject: ptrUint(testCallerOrgID), wantChecked: true,
		},
		// THE ACTIVE ORG IS NOT PROOF OF MEMBERSHIP. The JWT's organization_id
		// survives the caller's removal from the org (it is the RBAC scope, PB-8;
		// auth drops the billing subject and keeps this), so a former member who
		// omitted the parameter used to read their old org's caps and consumption
		// with no check at all. The stale id is dropped, not refused: the caller
		// asked for nothing in particular, and the sole-org fallback reads their
		// live memberships.
		"no nomination with a stale active org falls back to the sole org": {
			activeOrg:  testCallerOrgID,
			soleOrg:    ptrUint(testOtherOrgID),
			wantStatus: http.StatusOK, wantSubject: ptrUint(testOtherOrgID), wantChecked: true,
		},
		// And with nowhere to fall back to, the answer is about NO org rather than
		// about the one the caller was removed from.
		"no nomination with a stale active org and no sole org exposes nothing": {
			activeOrg:  testCallerOrgID,
			wantStatus: http.StatusOK, wantSubject: nil, wantChecked: true,
		},
		// Nominating the stale active org explicitly used to short-circuit the
		// membership check because the two ids matched. Same id, same removed
		// member, and this time the caller CHOSE it — so it is refused like any
		// other nomination outside their access.
		"the stale active org nominated explicitly is refused": {
			activeOrg: testCallerOrgID, query: "42",
			wantStatus: http.StatusForbidden, wantChecked: true,
		},
		// A NOMINATION THE CALLER IS A MEMBER OF IS ALLOWED. A multi-org caller
		// asking about an org that is not the one they last switched to is the
		// reason the parameter exists, and refusing it outright would change what
		// they see instead of telling them.
		"another org the caller belongs to is allowed": {
			activeOrg: testCallerOrgID, query: "99",
			memberOf:   map[uint]bool{testOtherOrgID: true},
			wantStatus: http.StatusOK, wantSubject: ptrUint(testOtherOrgID), wantChecked: true,
		},
		// The pre-existing sole-org fallback is untouched: it reads the caller's
		// own memberships, so it was never the hole.
		"no active org and no nomination falls back to the sole org": {
			soleOrg:    ptrUint(testCallerOrgID),
			wantStatus: http.StatusOK, wantSubject: ptrUint(testCallerOrgID),
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo := &limitRepoStub{memberOf: tc.memberOf, soleOrg: tc.soleOrg}
			rec := currentStatusRequest(t, repo, tc.activeOrg, tc.query, tc.header)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantChecked && repo.memberChecks == 0 {
				t.Error("the nominated organization was never checked against the caller's " +
					"memberships; the query parameter was the only gate")
			}
			if tc.wantStatus != http.StatusOK {
				if repo.statusCalls != 0 {
					t.Errorf("a refused nomination still reached the usage query with subject %+v",
						repo.gotStatusSubject)
				}
				return
			}
			got := repo.gotStatusSubject
			if got.UserID != testCallerUserID {
				t.Errorf("subject user = %d, want %d", got.UserID, testCallerUserID)
			}
			switch {
			case tc.wantSubject == nil && got.OrganizationID != nil:
				t.Errorf("subject org = %d, want none", *got.OrganizationID)
			case tc.wantSubject != nil && got.OrganizationID == nil:
				t.Errorf("subject org = none, want %d", *tc.wantSubject)
			case tc.wantSubject != nil && *got.OrganizationID != *tc.wantSubject:
				t.Errorf("subject org = %d, want %d", *got.OrganizationID, *tc.wantSubject)
			}
		})
	}
}

// TestCurrentUsageLimitStatusFailsClosedOnAnUnanswerableMembershipCheck — the
// check exists precisely because the caller chose the id (or, for the active
// org, because the id may no longer be true), so a check that could not be
// answered must not be a pass on either branch.
func TestCurrentUsageLimitStatusFailsClosedOnAnUnanswerableMembershipCheck(t *testing.T) {
	for name, query := range map[string]string{
		"a nominated org":       "99",
		"the active org itself": "",
	} {
		t.Run(name, func(t *testing.T) {
			repo := &limitRepoStub{memberErr: errors.New("statement timeout")}
			rec := currentStatusRequest(t, repo, testCallerOrgID, query, "")
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500 (%s)", rec.Code, rec.Body.String())
			}
			if repo.statusCalls != 0 {
				t.Error("an unverified organization reached the usage query")
			}
		})
	}
}

func ptrUint(v uint) *uint { return &v }

// Nominated teams must never reach a quota decision, even now that the
// trusted credential can carry an actual team subject.
func TestTheTeamNominationCannotReachALimitDecision(t *testing.T) {
	repo := &limitRepoStub{memberOf: map[uint]bool{testCallerOrgID: true}}
	rec := currentStatusRequest(t, repo, testCallerOrgID, "42&team_id=999", "")
	if rec.Code != http.StatusOK || repo.statusCalls != 1 {
		t.Fatalf("status %d, calls %d", rec.Code, repo.statusCalls)
	}
	if repo.gotStatusSubject.TeamID != nil {
		t.Fatal("untrusted team nomination reached a limit decision")
	}
}

func TestBudgetPatchNullClearsOnlySpecifiedFields(t *testing.T) {
	var req usageLimitPolicyPatchRequest
	if err := json.Unmarshal([]byte(`{"limit_usd":null,"provider":null,"window_kind":"calendar_month"}`), &req); err != nil {
		t.Fatal(err)
	}
	patch := req.toUpdate()
	if patch.LimitUSD == nil || *patch.LimitUSD != nil || patch.Provider == nil || *patch.Provider != nil {
		t.Fatal("explicit null was not a clear")
	}
	if patch.LimitRequests != nil || patch.Model != nil {
		t.Fatal("omitted fields were changed")
	}
	if patch.WindowKind == nil || *patch.WindowKind != usagelimits.WindowCalendarMonth {
		t.Fatal("calendar choice lost")
	}
}

func TestBudgetExpectedOrganizationRefusesStaleWorkspace(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/admin/active-org/usage-limits/workspace?expected_organization_id=99", nil)
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 7, OrgID: 42}})
	if _, ok := requireActiveOrg(c); ok {
		t.Fatal("stale workspace accepted")
	}
	if c.Writer.Status() != http.StatusConflict {
		t.Fatalf("status %d", c.Writer.Status())
	}
}

func TestBudgetGlobalMemberPolicyIsNotTenantManaged(t *testing.T) {
	repo := &limitRepoStub{memberOf: map[uint]bool{42: true}}
	h := NewUsageHandler(nil, usagelimits.NewService(repo), nil, nil, nil, nil, nil, nil, nil, nil)
	user, org, foreign := uint(7), uint(42), uint(99)
	for _, anchor := range []*uint{nil, &foreign} {
		ok, err := h.policyInOrg(context.Background(), usagelimits.Policy{ScopeKind: usagelimits.ScopeUser, ScopeID: &user, OrganizationID: anchor}, org)
		if err != nil || ok {
			t.Fatalf("foreign/global policy accepted: %v %v", ok, err)
		}
	}
	ok, err := h.policyInOrg(context.Background(), usagelimits.Policy{ScopeKind: usagelimits.ScopeUser, ScopeID: &user, OrganizationID: &org}, org)
	if err != nil || !ok {
		t.Fatalf("owned member budget denied: %v %v", ok, err)
	}
}

func TestCurrentBudgetTeamPreviewRequiresScopedMembership(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  int
		team  uint
	}{
		{"budget_team_id=3", 200, 3}, {"budget_team_id=4", 404, 0}, {"budget_team_id=5", 403, 0}, {"budget_team_id=bad", 400, 0}, {"team_id=3", 200, 0},
	} {
		t.Run(tc.query, func(t *testing.T) {
			repo := &limitRepoStub{memberOf: map[uint]bool{5: true}}
			teams := team.NewService(&fakeTeamStore{teams: map[uint]*team.Team{3: {ID: 3, OrganizationID: 5}, 4: {ID: 4, OrganizationID: 8}, 5: {ID: 5, OrganizationID: 5}}, members: map[uint]map[uint]team.Role{3: {9: team.RoleMember}, 4: {9: team.RoleMember}}}, nil)
			h := NewUsageHandler(nil, usagelimits.NewService(repo), nil, nil, teams, nil, nil, nil, nil, nil)
			c, rec := analyticsContext("/x?"+tc.query, 9, 5, nil)
			h.GetCurrentUsageLimitStatus(c)
			if rec.Code != tc.want {
				t.Fatalf("status %d want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want != 200 && repo.statusCalls != 0 {
				t.Fatal("denied team reached budget repository")
			}
			if tc.team > 0 && (repo.gotStatusSubject.TeamID == nil || *repo.gotStatusSubject.TeamID != tc.team) {
				t.Fatal("preview team omitted")
			}
			if tc.team == 0 && repo.gotStatusSubject.TeamID != nil {
				t.Fatal("legacy untrusted team nomination became attribution")
			}
		})
	}
}
