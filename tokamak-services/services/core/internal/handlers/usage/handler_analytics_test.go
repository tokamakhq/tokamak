package usage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/team"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
)

// recordingAnalyticsRepo captures the scope every analytics query resolved
// to, so the surface tests can assert the containment rules rather than
// only the status code.
type recordingAnalyticsRepo struct {
	stubTokenUsageRepo
	lastQuery *tokenusage.AnalyticsQuery
	lastList  *tokenusage.RequestFilter
}

func (r *recordingAnalyticsRepo) GetAnalyticsTotals(_ context.Context, q tokenusage.AnalyticsQuery) (tokenusage.AnalyticsTotals, error) {
	cp := q
	r.lastQuery = &cp
	return tokenusage.AnalyticsTotals{RequestCount: 3}, nil
}

func (r *recordingAnalyticsRepo) GetAnalyticsBreakdown(_ context.Context, q tokenusage.AnalyticsQuery, _ tokenusage.BreakdownDimension, _ tokenusage.BreakdownSort, _, _ int) ([]tokenusage.BreakdownRow, int64, error) {
	cp := q
	r.lastQuery = &cp
	return nil, 0, nil
}

func (r *recordingAnalyticsRepo) GetAnalyticsReliability(_ context.Context, q tokenusage.AnalyticsQuery) (tokenusage.AnalyticsReliability, error) {
	cp := q
	r.lastQuery = &cp
	return tokenusage.AnalyticsReliability{RequestCount: 4, ErrorCount: 1}, nil
}

func (r *recordingAnalyticsRepo) ListUserRequests(_ context.Context, f tokenusage.RequestFilter) ([]*tokenusage.TokenUsage, error) {
	cp := f
	r.lastList = &cp
	return nil, nil
}

// fakeTeamStore is the smallest team.Store the team surface needs: one
// team, one roster.
type fakeTeamStore struct {
	teams   map[uint]*team.Team
	members map[uint]map[uint]team.Role
}

func (f *fakeTeamStore) ListTeams(context.Context, uint, bool) ([]team.Team, error) { return nil, nil }
func (f *fakeTeamStore) GetTeamByID(_ context.Context, id uint) (*team.Team, error) {
	t, ok := f.teams[id]
	if !ok {
		return nil, nil
	}
	cp := *t
	return &cp, nil
}
func (f *fakeTeamStore) GetTeamByPublicID(context.Context, string) (*team.Team, error) {
	return nil, nil
}
func (f *fakeTeamStore) CreateTeam(context.Context, *team.Team) error      { return nil }
func (f *fakeTeamStore) UpdateTeam(context.Context, *team.Team) error      { return nil }
func (f *fakeTeamStore) SetTeamArchived(context.Context, uint, bool) error { return nil }
func (f *fakeTeamStore) DeleteTeam(context.Context, uint) error            { return nil }
func (f *fakeTeamStore) SetTeamOwner(context.Context, uint, uint) error    { return nil }
func (f *fakeTeamStore) ListTeamMembers(context.Context, uint) ([]team.MemberView, error) {
	return nil, nil
}
func (f *fakeTeamStore) GetTeamMembership(_ context.Context, teamID, userID uint) (*team.Member, error) {
	role, ok := f.members[teamID][userID]
	if !ok {
		return nil, nil
	}
	return &team.Member{TeamID: teamID, UserID: userID, Role: role}, nil
}
func (f *fakeTeamStore) ListTeamsForUser(_ context.Context, orgID, userID uint) ([]team.UserTeam, error) {
	var out []team.UserTeam
	for id, t := range f.teams {
		if t.OrganizationID != orgID {
			continue
		}
		if role, ok := f.members[id][userID]; ok {
			out = append(out, team.UserTeam{Team: *t, Role: role})
		}
	}
	return out, nil
}
func (f *fakeTeamStore) UpsertTeamMember(context.Context, *team.Member) error { return nil }
func (f *fakeTeamStore) RemoveTeamMember(context.Context, uint, uint) error   { return nil }
func (f *fakeTeamStore) CountTeamMembersWithRole(context.Context, uint, team.Role) (int64, error) {
	return 0, nil
}
func (f *fakeTeamStore) CountMembersByTeam(context.Context, []uint) (map[uint]int, error) {
	return map[uint]int{}, nil
}

func newAnalyticsTestHandler(repo tokenusage.Repository, dir OrgDirectory, teams *team.Service) *UsageHandler {
	return NewUsageHandler(tokenusage.NewService(repo), nil, nil, dir, teams, nil, nil, nil, nil, nil)
}

// analyticsContext builds a request with query params, optionally stamping
// an app user (the caller) and an active org.
func analyticsContext(target string, userID uint, orgID uint, params gin.Params) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, target, nil)
	c.Params = params
	if userID > 0 {
		contract.SetAppUser(c, &contract.AppUser{ID: userID})
	}
	if orgID > 0 || userID > 0 {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
			Principal: contract.Principal{ID: int64(userID), OrgID: int64(orgID)},
		})
	}
	return c, rec
}

func TestMeSurfaceScopesToCaller(t *testing.T) {
	repo := &recordingAnalyticsRepo{}
	h := newAnalyticsTestHandler(repo, nil, nil)

	c, rec := analyticsContext("/v1/usage/me/analytics/summary?model=Vendor/Alpha&api_key_id=none", 9, 0, nil)
	h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if repo.lastQuery == nil || repo.lastQuery.Scope.UserID != "9" {
		t.Fatalf("scope must be the caller, got %+v", repo.lastQuery)
	}
	if repo.lastQuery.Scope.Model != "vendor/alpha" {
		t.Fatalf("model filter must be lower-cased, got %q", repo.lastQuery.Scope.Model)
	}
	if repo.lastQuery.Scope.APIKeyID != tokenusage.KeyFilterUnattributed {
		t.Fatalf("api_key_id=none must pass through, got %q", repo.lastQuery.Scope.APIKeyID)
	}
	if repo.lastQuery.Scope.OrganizationID != nil {
		t.Fatalf("me surface must not carry an org predicate")
	}

	var body tokenusage.AnalyticsSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.PreviousPeriod.EndDate.Equal(body.Period.StartDate) {
		t.Fatalf("previous window must end the second before the window starts: %+v", body)
	}
}

func TestMeSurfaceRejectsUnauthenticatedAndForeignFilters(t *testing.T) {
	h := newAnalyticsTestHandler(&recordingAnalyticsRepo{}, nil, nil)

	c, rec := analyticsContext("/v1/usage/me/analytics/summary", 0, 0, nil)
	h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without an app user, got %d", rec.Code)
	}

	// A filter the surface does not honour is refused, never silently ignored:
	// an ignored user_id would report the caller's own numbers as somebody
	// else's.
	for _, q := range []string{"user_id=4", "team_id=2", "organization_id=-1"} {
		c, rec := analyticsContext("/v1/usage/me/analytics/summary?"+q, 9, 0, nil)
		h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d (%s)", q, rec.Code, rec.Body.String())
		}
	}
}

func TestAnalyticsValidation(t *testing.T) {
	h := newAnalyticsTestHandler(&recordingAnalyticsRepo{}, nil, nil)
	me := h.MeAnalyticsSurface()

	cases := []struct {
		name   string
		target string
		fn     gin.HandlerFunc
	}{
		{"bad granularity", "/x?granularity=week", h.AnalyticsSeries(me)},
		{"5min over a month", "/x?granularity=5min&start_date=2026-01-01&end_date=2026-03-01", h.AnalyticsSeries(me)},
		{"group_by outside the surface", "/x?group_by=user", h.AnalyticsSeries(me)},
		{"group_by unknown", "/x?group_by=galaxy", h.AnalyticsSeries(me)},
		{"top out of range", "/x?group_by=model&top=50", h.AnalyticsSeries(me)},
		{"breakdown without by", "/x", h.AnalyticsBreakdown(me)},
		{"breakdown by outside the surface", "/x?by=team", h.AnalyticsBreakdown(me)},
		{"breakdown bad sort", "/x?by=model&sort=alphabetical", h.AnalyticsBreakdown(me)},
		{"breakdown limit too large", "/x?by=model&limit=999", h.AnalyticsBreakdown(me)},
		{"bad api key filter", "/x?api_key_id=sk_live_x", h.AnalyticsSummary(me)},
		{"inverted range", "/x?start_date=2026-03-01&end_date=2026-01-01", h.AnalyticsSummary(me)},
		{"requests bad status", "/x?status=timeout", h.AnalyticsRequests(me)},
		{"requests bad cursor", "/x?cursor=!!!", h.AnalyticsRequests(me)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := analyticsContext(tc.target, 9, 0, nil)
			tc.fn(c)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d (%s)", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestReliabilityWindowIsCappedButAggregatesAreNot(t *testing.T) {
	repo := &recordingAnalyticsRepo{}
	h := newAnalyticsTestHandler(repo, nil, nil)
	me := h.MeAnalyticsSurface()

	// A day-aligned window well past the reliability cap (~244 days): it clears
	// the general validation (date-only bounds may span the year) but the
	// reliability endpoints, which scan the raw table, must refuse it.
	long := "?start_date=2026-01-01&end_date=2026-09-02"
	for _, fn := range []gin.HandlerFunc{h.AnalyticsReliability(me), h.AnalyticsReliabilitySeries(me)} {
		c, rec := analyticsContext("/x"+long, 9, 0, nil)
		fn(c)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("reliability over a %s window: expected 400, got %d (%s)", "long", rec.Code, rec.Body.String())
		}
	}
	// The rollup-backed aggregates answer the same long window fine.
	for _, fn := range []gin.HandlerFunc{h.AnalyticsSummary(me), h.AnalyticsSeries(me), h.AnalyticsBreakdown(me)} {
		target := "/x" + long
		if fn == nil {
			continue
		}
		c, rec := analyticsContext(target+"&by=model", 9, 0, nil)
		fn(c)
		if rec.Code != http.StatusOK {
			t.Fatalf("aggregate over the long window: expected 200, got %d (%s)", rec.Code, rec.Body.String())
		}
	}
	// A window within the cap is served.
	c, rec := analyticsContext("/x?start_date=2026-08-01&end_date=2026-09-02", 9, 0, nil)
	h.AnalyticsReliability(me)(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("reliability within the cap: expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestAnalyticsGranularityDefaultsFromWindow(t *testing.T) {
	h := newAnalyticsTestHandler(&recordingAnalyticsRepo{}, nil, nil)
	me := h.MeAnalyticsSurface()
	for _, tc := range []struct {
		start, end string
		want       tokenusage.ActivityGranularity
	}{
		{"2026-08-01T00:00:00Z", "2026-08-02T00:00:00Z", tokenusage.Activity5Min},
		{"2026-08-01", "2026-08-07", tokenusage.ActivityHour},
		{"2026-06-01", "2026-08-30", tokenusage.ActivityDay},
	} {
		c, rec := analyticsContext("/x?start_date="+tc.start+"&end_date="+tc.end, 9, 0, nil)
		h.AnalyticsSeries(me)(c)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
		}
		var body tokenusage.AnalyticsSeries
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body.Granularity != tc.want {
			t.Fatalf("%s..%s: granularity %q, want %q", tc.start, tc.end, body.Granularity, tc.want)
		}
		if body.Points == nil {
			t.Fatalf("points must serialise as an empty array, not null")
		}
	}
}

func TestOrgAdminSurfaceConjoinsDrilldownsWithTheActiveOrg(t *testing.T) {
	repo := &recordingAnalyticsRepo{}
	h := newAnalyticsTestHandler(repo, nil, nil)
	org := h.OrgAdminAnalyticsSurface()

	c, rec := analyticsContext("/x?by=user&team_id=12&user_id=7", 9, 5, nil)
	h.AnalyticsBreakdown(org)(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	s := repo.lastQuery.Scope
	var body struct {
		OrganizationID uint `json:"organization_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.OrganizationID != 5 {
		t.Fatalf("response must assert the resolved organization: %s (%v)", rec.Body.String(), err)
	}
	if s.OrganizationID == nil || *s.OrganizationID != 5 {
		t.Fatalf("org predicate must be the active org, got %+v", s)
	}
	if s.TeamID == nil || *s.TeamID != 12 || s.UserID != "7" {
		t.Fatalf("team and member filters must ride along as conjuncts, got %+v", s)
	}

	// "none" selects the unattributed rows, encoded as a pointer to zero.
	c, rec = analyticsContext("/x?by=team&team_id=none", 9, 5, nil)
	h.AnalyticsBreakdown(org)(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if repo.lastQuery.Scope.TeamID == nil || *repo.lastQuery.Scope.TeamID != 0 {
		t.Fatalf("team_id=none must select the unattributed team, got %+v", repo.lastQuery.Scope.TeamID)
	}

	// No active org: the org surfaces refuse rather than widen.
	c, rec = analyticsContext("/x", 9, 0, nil)
	h.AnalyticsSummary(org)(c)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without an active org, got %d", rec.Code)
	}

	// The org admin listing is org-scoped, never user-scoped by default.
	c, rec = analyticsContext("/x?status=error&limit=10", 9, 5, nil)
	h.AnalyticsRequests(org)(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if repo.lastList == nil || repo.lastList.OrganizationID == nil || *repo.lastList.OrganizationID != 5 || repo.lastList.UserID != "" {
		t.Fatalf("listing must carry the org predicate only, got %+v", repo.lastList)
	}
	if repo.lastList.Status != tokenusage.RequestsError {
		t.Fatalf("status filter lost: %+v", repo.lastList)
	}
}

func TestOrgMemberSurfaceHasNoRequestListing(t *testing.T) {
	// Org 1 has opted in to member usage transparency; org 7 has not.
	h := newAnalyticsTestHandler(&recordingAnalyticsRepo{}, stubOrgDirectory{defaultID: 1, features: map[uint]bool{1: true}}, nil)
	member := h.OrgMemberAnalyticsSurface()
	if member.requests {
		t.Fatal("member surface must not expose the raw listing")
	}
	c, rec := analyticsContext("/x", 9, 1, nil)
	h.AnalyticsRequests(member)(c)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for the listing on the member surface, got %d", rec.Code)
	}
	c, rec = analyticsContext("/x", 9, 1, nil)
	h.AnalyticsReliability(member)(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for a member of the opted-in org, got %d (%s)", rec.Code, rec.Body.String())
	}
	c, rec = analyticsContext("/x", 9, 7, nil)
	h.AnalyticsSummary(member)(c)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for an org without the opt-in, got %d", rec.Code)
	}
}

func TestTeamSurfaceIsRosterGated(t *testing.T) {
	store := &fakeTeamStore{
		teams: map[uint]*team.Team{
			3: {ID: 3, OrganizationID: 5, Name: "Platform"},
			4: {ID: 4, OrganizationID: 8, Name: "Other org's team"},
		},
		members: map[uint]map[uint]team.Role{3: {9: team.RoleMember}},
	}
	teams := team.NewService(store, nil)
	repo := &recordingAnalyticsRepo{}
	h := newAnalyticsTestHandler(repo, nil, teams)
	surface := h.TeamAnalyticsSurface()

	params := func(id string) gin.Params { return gin.Params{{Key: "teamId", Value: id}} }

	c, rec := analyticsContext("/x", 9, 5, params("3"))
	h.AnalyticsSummary(surface)(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("member of the team: expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	s := repo.lastQuery.Scope
	if s.OrganizationID == nil || *s.OrganizationID != 5 || s.TeamID == nil || *s.TeamID != 3 {
		t.Fatalf("team scope must carry org AND team, got %+v", s)
	}

	c, rec = analyticsContext("/x", 11, 5, params("3"))
	h.AnalyticsSummary(surface)(c)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-member: expected 403, got %d", rec.Code)
	}

	c, rec = analyticsContext("/x", 9, 5, params("4"))
	h.AnalyticsSummary(surface)(c)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("team of another org: expected 404, got %d (%s)", rec.Code, rec.Body.String())
	}

	c, rec = analyticsContext("/x", 9, 5, params("abc"))
	h.AnalyticsSummary(surface)(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad teamId: expected 400, got %d", rec.Code)
	}

	c, rec = analyticsContext("/x", 9, 0, params("3"))
	h.AnalyticsSummary(surface)(c)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("no active org: expected 403, got %d", rec.Code)
	}

	// Without a team service the surface is simply absent.
	none := newAnalyticsTestHandler(repo, nil, nil)
	c, rec = analyticsContext("/x", 9, 5, params("3"))
	none.AnalyticsSummary(none.TeamAnalyticsSurface())(c)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("nil team service: expected 404, got %d", rec.Code)
	}
}

func TestPlatformSurfaceAcceptsOrganizationFilter(t *testing.T) {
	repo := &recordingAnalyticsRepo{}
	h := newAnalyticsTestHandler(repo, nil, nil)
	platform := h.PlatformAnalyticsSurface()

	c, rec := analyticsContext("/x", 9, 0, nil)
	h.AnalyticsSummary(platform)(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if repo.lastQuery.Scope.OrganizationID != nil || repo.lastQuery.Scope.UserID != "" {
		t.Fatalf("platform scope must be unscoped by default, got %+v", repo.lastQuery.Scope)
	}

	c, rec = analyticsContext("/x?by=organization&organization_id=42", 9, 0, nil)
	h.AnalyticsBreakdown(platform)(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if repo.lastQuery.Scope.OrganizationID == nil || *repo.lastQuery.Scope.OrganizationID != 42 {
		t.Fatalf("organization_id filter lost: %+v", repo.lastQuery.Scope)
	}

	// The wall: platform standing reads cross-organization AGGREGATES. A
	// tenant's members and raw requests are its internals, reached only by
	// impersonating its owner — so the member filter, the member dimension and
	// the listing are refused here rather than honoured.
	for _, q := range []string{"team_id=3", "user_id=7", "api_key_id=none"} {
		c, rec = analyticsContext("/x?"+q, 9, 0, nil)
		h.AnalyticsSummary(platform)(c)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s is not a platform filter: expected 400, got %d", q, rec.Code)
		}
	}
	c, rec = analyticsContext("/x?by=user&organization_id=42", 9, 0, nil)
	h.AnalyticsBreakdown(platform)(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("platform must not break a tenant down by member: expected 400, got %d", rec.Code)
	}
	c, rec = analyticsContext("/x?organization_id=42", 9, 0, nil)
	h.AnalyticsRequests(platform)(c)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("platform must not list a tenant's raw requests: expected 404, got %d", rec.Code)
	}
	if platform.requests {
		t.Fatal("platform surface must not register the raw listing")
	}
}

func TestAnalyticsRefusesMalformedInputsInsteadOfDefaulting(t *testing.T) {
	repo := &recordingAnalyticsRepo{}
	h := newAnalyticsTestHandler(repo, nil, nil)
	me := h.MeAnalyticsSurface()
	for _, tc := range []struct {
		name   string
		target string
		fn     gin.HandlerFunc
	}{
		{"start_date garbage", "/x?start_date=garbage", h.AnalyticsSummary(me)},
		{"end_date garbage", "/x?end_date=2026-13-45", h.AnalyticsSummary(me)},
		{"negative offset", "/x?by=model&offset=-1", h.AnalyticsBreakdown(me)},
		{"non-numeric offset", "/x?by=model&offset=abc", h.AnalyticsBreakdown(me)},
		{"zero-length window", "/x?start_date=2026-08-20T12:00:00Z&end_date=2026-08-20T12:00:00Z", h.AnalyticsSummary(me)},
		{"sub-minute window", "/x?start_date=2026-08-20T12:00:00Z&end_date=2026-08-20T12:00:30Z", h.AnalyticsSummary(me)},
		{"unaligned window over a month", "/x?start_date=2026-06-01T12:00:00Z&end_date=2026-08-01T12:00:00Z", h.AnalyticsSummary(me)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := analyticsContext(tc.target, 9, 0, nil)
			tc.fn(c)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d (%s)", rec.Code, rec.Body.String())
			}
		})
	}

	// A date-only end is the whole day; an RFC 3339 end is taken as given.
	// (Breakdown issues exactly one query, so the recorded scope is the
	// current window rather than the summary's trailing previous-window call.)
	c, rec := analyticsContext("/x?by=model&start_date=2026-08-20&end_date=2026-08-26", 9, 0, nil)
	h.AnalyticsBreakdown(me)(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if got := repo.lastQuery.EndDate.UTC().Format("2006-01-02T15:04:05"); got != "2026-08-27T00:00:00" {
		t.Fatalf("date-only end must be the end of that day, got %s", got)
	}
	if got := repo.lastQuery.StartDate.UTC().Format("2006-01-02T15:04:05"); got != "2026-08-20T00:00:00" {
		t.Fatalf("date-only start must be the start of that day, got %s", got)
	}

	// Day-aligned windows keep the general ceiling; an unaligned one inside a
	// month is fine.
	for _, target := range []string{
		"/x?by=model&start_date=2025-09-10&end_date=2026-09-02",
		"/x?by=model&start_date=2026-08-01T12:00:00Z&end_date=2026-08-20T12:00:00Z",
	} {
		c, rec := analyticsContext(target, 9, 0, nil)
		h.AnalyticsBreakdown(me)(c)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d (%s)", target, rec.Code, rec.Body.String())
		}
	}
}

func TestGetMyTeams(t *testing.T) {
	// Org 5 holds Platform, org 8 holds Research; the caller belongs to both.
	// Org 12 is one they do not belong to.
	newHandler := func() *UsageHandler {
		store := &fakeTeamStore{
			teams: map[uint]*team.Team{
				3: {ID: 3, PublicID: "team_x", OrganizationID: 5, Name: "Platform", Slug: "platform"},
				4: {ID: 4, PublicID: "team_y", OrganizationID: 8, Name: "Research", Slug: "research"},
			},
			members: map[uint]map[uint]team.Role{3: {9: team.RoleAdmin}, 4: {9: team.RoleMember}},
		}
		return NewUsageHandler(tokenusage.NewService(&recordingAnalyticsRepo{}),
			usagelimits.NewService(&limitRepoStub{memberOf: map[uint]bool{5: true, 8: true}}),
			nil, nil, team.NewService(store, nil), nil, nil, nil, nil, nil)
	}
	decode := func(t *testing.T, rec *httptest.ResponseRecorder) []myTeamDTO {
		t.Helper()
		var body struct {
			Data []myTeamDTO `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return body.Data
	}

	c, rec := analyticsContext("/x", 9, 5, nil)
	newHandler().GetMyTeams(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if data := decode(t, rec); len(data) != 1 || data[0].ID != 3 || data[0].Role != "admin" {
		t.Fatalf("unexpected teams: %+v", data)
	}

	// The nomination is the point of the parameter: the key-creation forms let
	// a caller pick a payer organization that is NOT the one they last
	// switched to, and the team has to come from that one.
	c, rec = analyticsContext("/x?organization_id=8", 9, 5, nil)
	newHandler().GetMyTeams(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for a nominated org, got %d (%s)", rec.Code, rec.Body.String())
	}
	if data := decode(t, rec); len(data) != 1 || data[0].ID != 4 || data[0].OrganizationID != 8 {
		t.Fatalf("nominated org returned the wrong teams: %+v", data)
	}

	// A nomination the caller does not belong to is refused, not answered
	// empty: an empty list reads as "that org has no teams", which is a claim
	// about someone else's organization.
	c, rec = analyticsContext("/x?organization_id=12", 9, 5, nil)
	newHandler().GetMyTeams(c)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for a foreign org, got %d (%s)", rec.Code, rec.Body.String())
	}

	// No active org → empty list, not an error.
	c, rec = analyticsContext("/x", 9, 0, nil)
	newHandler().GetMyTeams(c)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"data":[]}` {
		t.Fatalf("expected empty data without an active org, got %d %s", rec.Code, rec.Body.String())
	}

	// An active org the caller has been removed from is DROPPED rather than
	// refused: the token's organization_id survives removal (PB-8), so it is
	// not proof of membership, but a request that nominated nothing should not
	// fail either.
	c, rec = analyticsContext("/x", 9, 12, nil)
	newHandler().GetMyTeams(c)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"data":[]}` {
		t.Fatalf("stale active org should yield an empty list, got %d %s", rec.Code, rec.Body.String())
	}

	c, rec = analyticsContext("/x", 0, 0, nil)
	newHandler().GetMyTeams(c)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without a caller, got %d", rec.Code)
	}
}

// The surfaces are the security model; pin their shape so a widening is a
// deliberate diff rather than a drive-by.
func TestSurfaceCapabilities(t *testing.T) {
	h := newAnalyticsTestHandler(&recordingAnalyticsRepo{}, nil, nil)
	cases := []struct {
		s        analyticsSurface
		filters  []string
		dims     string
		requests bool
	}{
		// The agent dimension/filter is an ORGANIZATION-internal view:
		// every caller-facing surface carries it, the platform surface does not.
		// The tag filter follows the tag dimension: every surface that
		// breaks down by tag can narrow to one, the platform surface included.
		{h.MeAnalyticsSurface(), []string{filterModel, filterProvider, filterAPIKey, filterOrganization, filterAgent, filterTag}, "model, provider, api_key, workload_class, agent, tag", true},
		// The client filter (Insights) narrows client-session reads to one coding
		// tool; every surface that lists sessions carries it, the platform and
		// "me" surfaces do not.
		{h.OrgAdminAnalyticsSurface(), []string{filterModel, filterProvider, filterAPIKey, filterUser, filterTeam, filterAgent, filterTag, filterClient}, "model, provider, api_key, user, team, workload_class, agent, tag", true},
		{h.OrgMemberAnalyticsSurface(), []string{filterModel, filterProvider, filterAPIKey, filterUser, filterTeam, filterAgent, filterTag, filterClient}, "model, provider, api_key, user, team, workload_class, agent, tag", false},
		{h.TeamAnalyticsSurface(), []string{filterModel, filterProvider, filterAPIKey, filterUser, filterAgent, filterTag, filterClient}, "model, provider, api_key, user, workload_class, agent, tag", false},
		{h.PlatformAnalyticsSurface(), []string{filterModel, filterProvider, filterOrganization, filterTag}, "model, provider, organization, workload_class, tag", false},
	}
	for _, tc := range cases {
		if len(tc.s.filters) != len(tc.filters) {
			t.Fatalf("%s: filters %v", tc.s.name, tc.s.filters)
		}
		for _, f := range tc.filters {
			if !tc.s.filters[f] {
				t.Fatalf("%s: missing filter %s", tc.s.name, f)
			}
		}
		if got := allowedDimensions(tc.s); got != tc.dims {
			t.Fatalf("%s: dimensions %q, want %q", tc.s.name, got, tc.dims)
		}
		if tc.s.requests != tc.requests {
			t.Fatalf("%s: requests = %v", tc.s.name, tc.s.requests)
		}
	}
}

// Personal organization selection is a conjunction with the caller, even for
// historical organizations where the caller no longer holds membership.
func TestMeOrganizationFilterCannotWidenCaller(t *testing.T) {
	repo := &recordingAnalyticsRepo{}
	h := newAnalyticsTestHandler(repo, nil, nil)
	c, rec := analyticsContext("/x?organization_id=8", 9, 5, nil)
	h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusOK || repo.lastQuery.Scope.UserID != "9" || repo.lastQuery.Scope.OrganizationID == nil || *repo.lastQuery.Scope.OrganizationID != 8 {
		t.Fatalf("personal org conjunction lost: status %d query %+v", rec.Code, repo.lastQuery)
	}
	c, rec = analyticsContext("/x?organization_id=8&user_id=10", 9, 5, nil)
	h.AnalyticsSummary(h.MeAnalyticsSurface())(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatal("organization filter admitted another user")
	}
}

// Hierarchy — the analytics tests do not exercise structure;
// the stubs keep fakeTeamStore a team.Store.
func (f *fakeTeamStore) SetTeamParent(context.Context, uint, *uint, map[uint][]uint) error {
	return nil
}
func (f *fakeTeamStore) SetTeamKind(context.Context, uint, uint) error             { return nil }
func (f *fakeTeamStore) CountDistinctMembers(context.Context, []uint) (int, error) { return 0, nil }
func (f *fakeTeamStore) ListTeamMembersMany(context.Context, []uint) ([]team.MemberView, error) {
	return nil, nil
}
func (f *fakeTeamStore) ListKinds(context.Context, uint, bool) ([]team.Kind, error) { return nil, nil }
func (f *fakeTeamStore) GetKindByID(context.Context, uint) (*team.Kind, error)      { return nil, nil }
func (f *fakeTeamStore) GetKindByKey(_ context.Context, _ uint, key string) (*team.Kind, error) {
	return &team.Kind{ID: 1, Key: key, Label: key}, nil
}
func (f *fakeTeamStore) CreateKind(context.Context, *team.Kind) error            { return nil }
func (f *fakeTeamStore) UpdateKind(context.Context, *team.Kind) error            { return nil }
func (f *fakeTeamStore) SetKindArchived(context.Context, uint, bool) error       { return nil }
func (f *fakeTeamStore) CountTeamsWithKind(context.Context, uint) (int64, error) { return 0, nil }
