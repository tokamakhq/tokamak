package adminusers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain"
	"tokamak/core/internal/domain/persondirectory"
)

// ── fakes ────────────────────────────────────────────────────────────

type fakeAuthDir struct {
	summaries    map[uint]persondirectory.AuthSummary
	summariesErr error
	keys         []persondirectory.AuthAPIKey
	keysErr      error
	sessions     persondirectory.AuthSessions
	sessionsErr  error
	orgs         []persondirectory.AuthOrg
	disabled     map[uint]bool
	disabledErr  error
	revoked      int64
	revokeErr    error
	revokeCalls  []uint
}

func (f *fakeAuthDir) UserAPIKeys(context.Context, uint) ([]persondirectory.AuthAPIKey, error) {
	return f.keys, f.keysErr
}
func (f *fakeAuthDir) UserSessions(context.Context, uint) (persondirectory.AuthSessions, error) {
	return f.sessions, f.sessionsErr
}
func (f *fakeAuthDir) UserOrganizations(context.Context, uint) ([]persondirectory.AuthOrg, error) {
	return f.orgs, nil
}
func (f *fakeAuthDir) DirectorySummaries(_ context.Context, _ []uint) (map[uint]persondirectory.AuthSummary, error) {
	return f.summaries, f.summariesErr
}
func (f *fakeAuthDir) AllDisabledUserIDs(context.Context) (map[uint]bool, error) {
	return f.disabled, f.disabledErr
}
func (f *fakeAuthDir) RevokeUserSessions(_ context.Context, id uint) (int64, error) {
	f.revokeCalls = append(f.revokeCalls, id)
	return f.revoked, f.revokeErr
}

// stubRepo is the minimum persondirectory.Repository the handler needs.
type stubRepo struct {
	people []persondirectory.Person
	total  int64
	person *persondirectory.Person
	usage  map[uint]persondirectory.UsageStat
	events []persondirectory.ActivityEvent
	logins []persondirectory.LoginEvent
	stats  persondirectory.Stats

	// lastQuery captures what the handler actually asked the storage layer
	// for, which is the only way to tell a filter pushed into the query from
	// one applied to the page afterwards.
	lastQuery persondirectory.ListQuery
	// listCalls counts List calls, so a test can prove a request was
	// refused BEFORE the storage layer ran an unfiltered query.
	listCalls int

	// People filters: organization and team references the stub resolves.
	orgRefs   map[string]uint
	teamRefs  map[uint]map[string]uint
	orgTeams  []persondirectory.OrgTeam
	userTeams map[uint][]persondirectory.TeamRef
}

func (s *stubRepo) RecordLogin(context.Context, persondirectory.LoginEvent, time.Duration) (bool, error) {
	return true, nil
}
func (s *stubRepo) EarliestLogin(context.Context) (*time.Time, error) { return nil, nil }
func (s *stubRepo) ListLoginEvents(context.Context, uint, time.Time, time.Time, int) ([]persondirectory.LoginEvent, error) {
	return s.logins, nil
}
func (s *stubRepo) LoginCounts(context.Context, []uint, time.Time, time.Time) (map[uint]int64, error) {
	return nil, nil
}
func (s *stubRepo) List(_ context.Context, q persondirectory.ListQuery) (persondirectory.ListResult, error) {
	s.lastQuery = q
	s.listCalls++
	return persondirectory.ListResult{People: s.people, Total: s.total}, nil
}
func (s *stubRepo) Find(context.Context, uint) (*persondirectory.Person, error) {
	return s.person, nil
}
func (s *stubRepo) Stats(context.Context, time.Time) (persondirectory.Stats, error) {
	return s.stats, nil
}
func (s *stubRepo) Memberships(context.Context, []uint) (map[uint][]persondirectory.Membership, error) {
	return nil, nil
}
func (s *stubRepo) UsageStats(context.Context, []uint, persondirectory.Window) (map[uint]persondirectory.UsageStat, error) {
	return s.usage, nil
}
func (s *stubRepo) ErrorStats(context.Context, []uint, time.Time) (map[uint]persondirectory.ErrorStat, error) {
	return nil, nil
}
func (s *stubRepo) Sparklines(context.Context, []uint, int) (map[uint][]int64, error) {
	return nil, nil
}
func (s *stubRepo) Daily(context.Context, uint, persondirectory.Window) ([]persondirectory.DayPoint, error) {
	return nil, nil
}
func (s *stubRepo) Breakdown(context.Context, uint, persondirectory.Window) (persondirectory.Breakdown, error) {
	return persondirectory.Breakdown{}, nil
}
func (s *stubRepo) RequestEvents(context.Context, uint, persondirectory.Window, int) ([]persondirectory.ActivityEvent, error) {
	return s.events, nil
}
func (s *stubRepo) SessionEvents(context.Context, uint, persondirectory.Window, int) ([]persondirectory.ActivityEvent, error) {
	return nil, nil
}
func (s *stubRepo) AuditEvents(context.Context, uint, persondirectory.Window, int) ([]persondirectory.ActivityEvent, error) {
	return nil, nil
}
func (s *stubRepo) MembershipEvents(context.Context, uint, persondirectory.Window, int) ([]persondirectory.ActivityEvent, error) {
	return nil, nil
}
func (s *stubRepo) ListAudit(context.Context, persondirectory.AuditQuery) ([]persondirectory.AuditEntry, int64, error) {
	return []persondirectory.AuditEntry{{Action: "deactivate_user"}}, 1, nil
}

func newTestHandler(repo *stubRepo, authDir AuthDirectory) *PersonHandler {
	return NewPersonHandler(persondirectory.NewService(repo), authDir, nil, nil)
}

func doRequest(h gin.HandlerFunc, method, target string, params gin.Params) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(method, target, nil)
	c.Params = params
	h(c)
	return rec
}

// setTestPrincipal mirrors what the auth middleware puts on the context, so
// the self-targeting guards can be exercised without the middleware.
func setTestPrincipal(c *gin.Context, id string) {
	c.Set("principal", domain.Principal{ID: id, Email: "operator@example.com"})
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v (%s)", err, rec.Body.String())
	}
	return body
}

// ── window parsing ───────────────────────────────────────────────────

func TestParseWindowDefaultsToThirtyDays(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/x", nil)

	w := parseWindow(c)
	span := w.End.Sub(w.Start)
	if span < 29*24*time.Hour || span > 31*24*time.Hour {
		t.Fatalf("expected ~30 days, got %v", span)
	}
}

func TestParseWindowAcceptsTheShorthandAndCapsIt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		query   string
		minDays float64
		maxDays float64
	}{
		{"window=7d", 6.5, 7.5},
		{"window=90d", 89.5, 90.5},
		// A 92-day ceiling, matching the analytics breakdowns.
		{"window=365d", 91.5, 92.5},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/x?"+tc.query, nil)
		days := parseWindow(c).End.Sub(parseWindow(c).Start).Hours() / 24
		if days < tc.minDays || days > tc.maxDays {
			t.Fatalf("%s: expected %v-%v days, got %v", tc.query, tc.minDays, tc.maxDays, days)
		}
	}
}

func TestParseWindowAcceptsBareDates(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/x?start_date=2026-01-01&end_date=2026-01-31", nil)

	w := parseWindow(c)
	if w.Start.Format("2006-01-02") != "2026-01-01" || w.End.Format("2006-01-02") != "2026-01-31" {
		t.Fatalf("bare dates were not honoured: %v to %v", w.Start, w.End)
	}
}

func TestParseWindowRejectsAnInvertedRange(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/x?start_date=2026-03-01&end_date=2026-01-01", nil)

	w := parseWindow(c)
	if !w.Start.Before(w.End) {
		t.Fatalf("an inverted range must fall back to a sane window, got %v to %v", w.Start, w.End)
	}
}

// ── the list ─────────────────────────────────────────────────────────

func TestListUsersKeepsTheOldContractAndAddsTheDirectoryColumns(t *testing.T) {
	now := time.Now().UTC()
	repo := &stubRepo{
		people: []persondirectory.Person{{
			ID: 7, Email: "a@b.c", Name: "A", CreatedAt: now, LastLoginAt: &now,
			LastActivity: persondirectory.Activity{At: &now, Kind: persondirectory.KindRequest, Client: "Claude Code"},
			Memberships: []persondirectory.Membership{
				{OrganizationID: 2, Name: "Personal", IsPersonal: true},
				{OrganizationID: 3, Name: "Jan", Role: "member"},
			},
		}},
		total: 1,
	}
	authDir := &fakeAuthDir{summaries: map[uint]persondirectory.AuthSummary{
		7: {UserID: "7", KeysTotal: 3, KeysLive: 2, Disabled: false, PlatformAdmin: true, LiveSessions: 1},
	}}

	rec := doRequest(newTestHandler(repo, authDir).ListUsers, http.MethodGet, "/users", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	rows := body["data"].([]any)
	row := rows[0].(map[string]any)

	// The contract the old handler published, unchanged.
	for _, field := range []string{"id", "email", "object", "is_admin", "enabled", "created_at", "last_login_at"} {
		if _, ok := row[field]; !ok {
			t.Fatalf("the old field %q disappeared from the list response", field)
		}
	}
	if row["id"] != "7" {
		t.Fatalf("ids must stay strings on the wire, got %#v", row["id"])
	}
	// ... plus the new columns.
	if row["is_admin"] != true {
		t.Fatal("the batched platform-admin flag did not reach the row")
	}
	keys := row["keys"].(map[string]any)
	if keys["total"].(float64) != 3 || keys["known"] != true {
		t.Fatalf("key counts did not reach the row: %#v", keys)
	}
	// A real company beats the auto-provisioned personal org in the pill.
	if row["primary_org"] != "Jan" {
		t.Fatalf("expected the company org in the pill, got %#v", row["primary_org"])
	}
	if row["primary_org_is_personal"] != false {
		t.Fatal("the row was labelled individual despite a company membership")
	}
}

func TestListUsersMarksKeysUnknownWhenAuthIsUnreachable(t *testing.T) {
	repo := &stubRepo{people: []persondirectory.Person{{ID: 1}}, total: 1}
	authDir := &fakeAuthDir{summariesErr: errors.New("auth is down")}

	rec := doRequest(newTestHandler(repo, authDir).ListUsers, http.MethodGet, "/users", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("a failing auth must not empty the page, got %d", rec.Code)
	}
	row := decode(t, rec)["data"].([]any)[0].(map[string]any)
	keys := row["keys"].(map[string]any)
	if keys["known"] != false {
		t.Fatal("an unreachable auth must read as unknown, not as zero keys")
	}
	if keys["total"].(float64) != 0 {
		t.Fatal("no key count should be invented")
	}
}

func TestListUsersPushesTheEnabledFilterIntoTheQuery(t *testing.T) {
	repo := &stubRepo{people: []persondirectory.Person{{ID: 1}}, total: 1}
	authDir := &fakeAuthDir{disabled: map[uint]bool{7: true, 3: true}}
	h := newTestHandler(repo, authDir)

	rec := doRequest(h.ListUsers, http.MethodGet, "/users?enabled=false", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// The filter must reach the storage layer, so LIMIT/OFFSET applies to the
	// filtered set. Applying it to the page afterwards would make the total
	// describe one page and would skip matching people outside the window.
	q := repo.lastQuery
	if q.Suspended == nil || !*q.Suspended {
		t.Fatalf("enabled=false did not ask the query for suspended accounts: %+v", q.Suspended)
	}
	if len(q.SuspendedIDs) != 2 || q.SuspendedIDs[0] != 3 || q.SuspendedIDs[1] != 7 {
		t.Fatalf("the suspended set did not reach the query in a stable order: %v", q.SuspendedIDs)
	}
}

func TestListUsersAsksForEnabledAccountsAsAnExclusion(t *testing.T) {
	repo := &stubRepo{people: []persondirectory.Person{{ID: 1}}, total: 1}
	h := newTestHandler(repo, &fakeAuthDir{disabled: map[uint]bool{9: true}})

	doRequest(h.ListUsers, http.MethodGet, "/users?enabled=true", nil)

	q := repo.lastQuery
	if q.Suspended == nil || *q.Suspended {
		t.Fatalf("enabled=true should ask for NOT suspended, got %+v", q.Suspended)
	}
	if len(q.SuspendedIDs) != 1 || q.SuspendedIDs[0] != 9 {
		t.Fatalf("the exclusion set did not reach the query: %v", q.SuspendedIDs)
	}
}

func TestListUsersLeavesTheQueryUnfilteredWithoutTheParameter(t *testing.T) {
	repo := &stubRepo{people: []persondirectory.Person{{ID: 1}}, total: 1}
	h := newTestHandler(repo, &fakeAuthDir{disabled: map[uint]bool{9: true}})

	doRequest(h.ListUsers, http.MethodGet, "/users", nil)

	if repo.lastQuery.Suspended != nil {
		t.Fatal("an absent enabled parameter must not filter the query")
	}
}

func TestListUsersReportsTheQueryTotalNotThePageLength(t *testing.T) {
	// One row returned out of a much larger filtered set: the total must
	// describe the whole set, which is what paging depends on.
	repo := &stubRepo{people: []persondirectory.Person{{ID: 1}}, total: 137}
	h := newTestHandler(repo, &fakeAuthDir{disabled: map[uint]bool{1: true}})

	rec := doRequest(h.ListUsers, http.MethodGet, "/users?enabled=false&limit=1", nil)
	if got := decode(t, rec)["total"].(float64); got != 137 {
		t.Fatalf("expected the unpaged total 137, got %v", got)
	}
}

func TestListUsersRefusesToPretendTheFilterAppliedWhenAuthIsDown(t *testing.T) {
	repo := &stubRepo{people: []persondirectory.Person{{ID: 1}}, total: 1}
	h := newTestHandler(repo, &fakeAuthDir{disabledErr: errors.New("auth is down")})

	rec := doRequest(h.ListUsers, http.MethodGet, "/users?enabled=false", nil)

	// Every other read on this page degrades. This one cannot: returning an
	// unfiltered page under a filtered heading is a wrong answer, not a
	// missing one.
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when the suspended set is unavailable, got %d", rec.Code)
	}
	if repo.lastQuery.Suspended != nil {
		t.Fatal("the query ran despite the filter being unsatisfiable")
	}
}

func TestListUsersReportsTheWindowItMeasured(t *testing.T) {
	repo := &stubRepo{people: []persondirectory.Person{{ID: 1}}, total: 1}
	rec := doRequest(newTestHandler(repo, &fakeAuthDir{}).ListUsers, http.MethodGet, "/users?window=7d", nil)

	win := decode(t, rec)["window"].(map[string]any)
	start, err := time.Parse(time.RFC3339, win["start"].(string))
	if err != nil {
		t.Fatalf("the window was not reported as RFC3339: %v", err)
	}
	end, _ := time.Parse(time.RFC3339, win["end"].(string))
	if days := end.Sub(start).Hours() / 24; days < 6.5 || days > 7.5 {
		t.Fatalf("the reported window does not match the request: %v days", days)
	}
}

// ── the person page ──────────────────────────────────────────────────

func TestGetUserAnswersTheDetailInsteadOfNotImplemented(t *testing.T) {
	now := time.Now().UTC()
	repo := &stubRepo{person: &persondirectory.Person{ID: 5, Email: "x@y.z", CreatedAt: now}}
	authDir := &fakeAuthDir{
		summaries: map[uint]persondirectory.AuthSummary{5: {UserID: "5", KeysTotal: 1}},
		orgs:      []persondirectory.AuthOrg{{ID: 3, Name: "Jan", Role: "member"}},
	}

	rec := doRequest(newTestHandler(repo, authDir).GetUser, http.MethodGet, "/users/5",
		gin.Params{{Key: "id", Value: "5"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	if _, ok := body["user"]; !ok {
		t.Fatal("the detail payload has no user")
	}
	// Auth's mirror travels beside core's own so a sync gap stays visible.
	if _, ok := body["auth_organizations"]; !ok {
		t.Fatal("auth's membership mirror is missing from the detail")
	}
}

func TestGetUserIsNotFoundForAnUnknownAccount(t *testing.T) {
	rec := doRequest(newTestHandler(&stubRepo{person: nil}, &fakeAuthDir{}).GetUser,
		http.MethodGet, "/users/99", gin.Params{{Key: "id", Value: "99"}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestPersonRoutesRejectAMalformedID(t *testing.T) {
	h := newTestHandler(&stubRepo{}, &fakeAuthDir{})
	for name, fn := range map[string]gin.HandlerFunc{
		"detail":   h.GetUser,
		"keys":     h.ListUserAPIKeys,
		"sessions": h.ListUserSessions,
		"usage":    h.GetUserUsage,
		"activity": h.GetUserActivity,
		"revoke":   h.RevokeUserSessions,
	} {
		rec := doRequest(fn, http.MethodGet, "/users/abc", gin.Params{{Key: "id", Value: "abc"}})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400 for a non-numeric id, got %d", name, rec.Code)
		}
	}
}

func TestListUserAPIKeysNeverReturnsNullForAnEmptyList(t *testing.T) {
	rec := doRequest(newTestHandler(&stubRepo{}, &fakeAuthDir{keys: nil}).ListUserAPIKeys,
		http.MethodGet, "/users/1/api-keys", gin.Params{{Key: "id", Value: "1"}})

	body := decode(t, rec)
	if body["data"] == nil {
		t.Fatal("an empty key list must serialize as [], not null")
	}
	if len(body["data"].([]any)) != 0 {
		t.Fatal("expected an empty list")
	}
}

func TestListUserAPIKeysSurfacesAnAuthFailureAsABadGateway(t *testing.T) {
	rec := doRequest(newTestHandler(&stubRepo{}, &fakeAuthDir{keysErr: errors.New("nope")}).ListUserAPIKeys,
		http.MethodGet, "/users/1/api-keys", gin.Params{{Key: "id", Value: "1"}})
	// The keys tab has no core-owned half to fall back on, so an auth failure
	// is reported rather than rendered as "no keys".
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", rec.Code)
	}
}

func TestListUserSessionsCarriesTheDurableLoginHistory(t *testing.T) {
	now := time.Now().UTC()
	repo := &stubRepo{logins: []persondirectory.LoginEvent{
		{OccurredAt: now, Method: persondirectory.MethodSession, Provider: "google", IPHash: "abcd"},
	}}
	authDir := &fakeAuthDir{sessions: persondirectory.AuthSessions{
		Sessions: []persondirectory.AuthSession{{ID: "1", Live: true}},
		Live:     1,
	}}

	rec := doRequest(newTestHandler(repo, authDir).ListUserSessions, http.MethodGet,
		"/users/1/sessions", gin.Params{{Key: "id", Value: "1"}})
	body := decode(t, rec)

	if body["live"].(float64) != 1 {
		t.Fatalf("the live lease count did not survive: %v", body["live"])
	}
	history := body["login_history"].([]any)
	if len(history) != 1 {
		t.Fatalf("core's login history is missing from the sessions tab: %#v", body)
	}
	if history[0].(map[string]any)["ip_hash"] != "abcd" {
		t.Fatal("the login history lost its origin hash")
	}
	// CLI device rows are swept, so the flag tells the console to say so
	// rather than render an empty list as "never used the CLI".
	if body["cli_ephemeral"] != true {
		t.Fatal("the CLI ephemerality flag is missing")
	}
}

func TestRevokeUserSessionsRefusesToSignTheOperatorOut(t *testing.T) {
	authDir := &fakeAuthDir{revoked: 3}
	h := newTestHandler(&stubRepo{}, authDir)

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/users/11/sessions/revoke", nil)
	c.Params = gin.Params{{Key: "id", Value: "11"}}
	setTestPrincipal(c, "11")

	h.RevokeUserSessions(c)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for self-revocation, got %d", rec.Code)
	}
	if len(authDir.revokeCalls) != 0 {
		t.Fatal("a self-revocation reached auth despite the guard")
	}
}

func TestRevokeUserSessionsReportsWhatAuthActuallyDid(t *testing.T) {
	authDir := &fakeAuthDir{revoked: 2}
	rec := doRequest(newTestHandler(&stubRepo{}, authDir).RevokeUserSessions,
		http.MethodPost, "/users/4/sessions/revoke", gin.Params{{Key: "id", Value: "4"}})

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if decode(t, rec)["revoked"].(float64) != 2 {
		t.Fatal("the revoked count was not reported faithfully")
	}
	if len(authDir.revokeCalls) != 1 || authDir.revokeCalls[0] != 4 {
		t.Fatalf("auth was asked about the wrong account: %v", authDir.revokeCalls)
	}
}

func TestRevokeUserSessionsDoesNotClaimSuccessWhenAuthFailed(t *testing.T) {
	rec := doRequest(newTestHandler(&stubRepo{}, &fakeAuthDir{revokeErr: errors.New("down")}).RevokeUserSessions,
		http.MethodPost, "/users/4/sessions/revoke", gin.Params{{Key: "id", Value: "4"}})
	// Reporting success on a security action that did not happen would be a
	// lie; this one propagates rather than degrading.
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", rec.Code)
	}
}

func TestGetUserUsageLabelsItsFiguresAsMetered(t *testing.T) {
	repo := &stubRepo{
		person: &persondirectory.Person{ID: 1},
		usage:  map[uint]persondirectory.UsageStat{1: {Requests: 12, Tokens: 500}},
	}
	rec := doRequest(newTestHandler(repo, &fakeAuthDir{}).GetUserUsage, http.MethodGet,
		"/users/1/usage", gin.Params{{Key: "id", Value: "1"}})

	body := decode(t, rec)
	if body["basis"] != "metered" {
		t.Fatalf("usage must be labelled metered so it is never read as client-reported: %v", body["basis"])
	}
	usage := body["usage"].(map[string]any)
	if usage["requests"].(float64) != 12 {
		t.Fatalf("the usage figures did not survive: %#v", usage)
	}
}

func TestGetUserActivityReturnsAnEmptyListRatherThanNull(t *testing.T) {
	rec := doRequest(newTestHandler(&stubRepo{}, &fakeAuthDir{}).GetUserActivity, http.MethodGet,
		"/users/1/activity", gin.Params{{Key: "id", Value: "1"}})

	body := decode(t, rec)
	if body["data"] == nil {
		t.Fatal("an empty timeline must serialize as [], not null")
	}
}

func TestDirectoryStatsOmitsTheSuspendedCountWhenAuthIsUnreachable(t *testing.T) {
	repo := &stubRepo{stats: persondirectory.Stats{Total: 333, ActiveToday: 47}}
	rec := doRequest(newTestHandler(repo, &fakeAuthDir{disabledErr: errors.New("down")}).DirectoryStats,
		http.MethodGet, "/directory/stats", nil)

	body := decode(t, rec)
	if body["total"].(float64) != 333 || body["active_today"].(float64) != 47 {
		t.Fatalf("core's own counts are missing: %#v", body)
	}
	// Absent, not zero: "we could not ask" is not "nobody is suspended".
	if _, present := body["disabled"]; present {
		t.Fatal("a suspended count was reported despite auth being unreachable")
	}
}

func TestDirectoryStatsDerivesEnabledFromTheSuspendedSet(t *testing.T) {
	repo := &stubRepo{stats: persondirectory.Stats{Total: 10}}
	authDir := &fakeAuthDir{disabled: map[uint]bool{1: true, 2: true}}
	rec := doRequest(newTestHandler(repo, authDir).DirectoryStats, http.MethodGet, "/directory/stats", nil)

	body := decode(t, rec)
	if body["disabled"].(float64) != 2 || body["enabled"].(float64) != 8 {
		t.Fatalf("enabled/disabled do not reconcile with the total: %#v", body)
	}
}

func TestListAuditReadsTheTableThatHadNoReader(t *testing.T) {
	rec := doRequest(newTestHandler(&stubRepo{}, &fakeAuthDir{}).ListAudit,
		http.MethodGet, "/audit?action=deactivate_user", nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := decode(t, rec)
	if body["total"].(float64) != 1 {
		t.Fatalf("expected one entry, got %v", body["total"])
	}
	entry := body["data"].([]any)[0].(map[string]any)
	if entry["action"] != "deactivate_user" {
		t.Fatalf("the action did not survive: %#v", entry)
	}
}

func TestIsTruthyAcceptsTheUsualSpellings(t *testing.T) {
	for _, yes := range []string{"1", "true", "TRUE", "yes", "on", " true "} {
		if !isTruthy(yes) {
			t.Fatalf("%q should read as true", yes)
		}
	}
	for _, no := range []string{"", "0", "false", "off", "maybe"} {
		if isTruthy(no) {
			t.Fatalf("%q should read as false", no)
		}
	}
}
