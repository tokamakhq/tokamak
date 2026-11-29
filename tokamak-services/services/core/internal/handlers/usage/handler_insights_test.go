package usage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/insightsummary"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/tokenusage"
)

// peopleReader is fakeSessionReader plus the redesign's reads.
type peopleReader struct {
	fakeSessionReader
	sortBy string
	tz     int
	calls  []string
}

func (f *peopleReader) Members(_ context.Context, q tokenusage.AnalyticsQuery, sortBy string, tz int) (*clientsessions.MembersPage, error) {
	f.q, f.sortBy, f.tz = q, sortBy, tz
	f.calls = append(f.calls, "members")
	return &clientsessions.MembersPage{Members: []clientsessions.MemberStats{}}, nil
}
func (f *peopleReader) Series(_ context.Context, q tokenusage.AnalyticsQuery, tz int) (*clientsessions.ActivitySeries, error) {
	f.q, f.tz = q, tz
	f.calls = append(f.calls, "series")
	return &clientsessions.ActivitySeries{}, nil
}
func (f *peopleReader) Insights(_ context.Context, q tokenusage.AnalyticsQuery) (*clientsessions.Insights, error) {
	f.q = q
	f.calls = append(f.calls, "insights")
	return &clientsessions.Insights{}, nil
}

type fakeSummaryReader struct {
	enabled bool
	// noModel makes EnabledFor false: a generator exists but this
	// organization has not chosen a model and there is no default.
	noModel bool
	req     insightsummary.DigestRequest
	org     uint
	id      string
	missing bool
	// noPrompts answers ErrNoPrompts: nothing to summarise will arrive.
	noPrompts bool
}

func (f *fakeSummaryReader) Enabled() bool { return f.enabled }
func (f *fakeSummaryReader) EnabledFor(_ context.Context, _ uint) bool {
	return f.enabled && !f.noModel
}
func (f *fakeSummaryReader) SessionSummary(_ context.Context, org uint, id string) (*insightsummary.SessionSummary, error) {
	f.org, f.id = org, id
	if f.noPrompts {
		return nil, insightsummary.ErrNoPrompts
	}
	if f.missing {
		return nil, insightsummary.ErrNotFound
	}
	return &insightsummary.SessionSummary{SessionID: id, Summary: "did things"}, nil
}
func (f *fakeSummaryReader) Digest(_ context.Context, req insightsummary.DigestRequest) (*insightsummary.Digest, error) {
	f.req = req
	return &insightsummary.Digest{ScopeKind: req.ScopeKind, ScopeID: req.ScopeID, Summary: "a week"}, nil
}

// featureDirectory answers both Insights switches per organization.
type featureDirectory struct {
	stubOrgDirectory
	features map[uint]map[string]bool
}

func (d featureDirectory) FeatureEnabled(_ context.Context, orgID uint, key string) (bool, error) {
	return d.features[orgID][key], nil
}

// orgSurface is the org-admin surface with the active organization pinned to
// id, the way the gateway would have resolved it.
func orgSurface(h *UsageHandler, id uint) analyticsSurface {
	s := h.OrgAdminAnalyticsSurface()
	s.resolve = func(*gin.Context) (tokenusage.AnalyticsScope, bool) {
		org := id
		return tokenusage.AnalyticsScope{OrganizationID: &org}, true
	}
	return s
}

func insightsHandler(reader SessionReader, summaries SummaryReader, features map[uint]map[string]bool) *UsageHandler {
	dir := featureDirectory{stubOrgDirectory: stubOrgDirectory{defaultID: 1}, features: features}
	return NewUsageHandler(tokenusage.NewService(stubTokenUsageRepo{}), nil, nil, dir, nil, nil, nil, reader, summaries, nil)
}

const window = "start_date=2026-09-11&end_date=2026-09-18"

func TestSessionsMembersParsesSortAndTZ(t *testing.T) {
	f := &peopleReader{}
	h := insightsHandler(f, nil, map[uint]map[string]bool{6: {organization.FeatureInsights: true}})
	c, w := valueRequest("/?" + window + "&sort=cost&tz_offset=420")
	h.SessionsMembers(orgSurface(h, 6))(c)
	if w.Code != http.StatusOK || f.sortBy != "cost" || f.tz != 420 || f.q.Scope.OrganizationID == nil || *f.q.Scope.OrganizationID != 6 {
		t.Fatalf("members: %d sort=%q tz=%d %s", w.Code, f.sortBy, f.tz, w.Body.String())
	}
	c, w = valueRequest("/?" + window + "&sort=height")
	h.SessionsMembers(orgSurface(h, 6))(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unknown sort accepted: %d", w.Code)
	}
	// The client filter narrows to one coding tool, lower-cased; anything
	// that is not a client name is refused at the boundary.
	c, w = valueRequest("/?" + window + "&client=Codex-CLI")
	h.SessionsMembers(orgSurface(h, 6))(c)
	if w.Code != http.StatusOK || f.q.Scope.Client != "codex-cli" {
		t.Fatalf("client filter: %d client=%q %s", w.Code, f.q.Scope.Client, w.Body.String())
	}
	c, w = valueRequest("/?" + window + "&client=claude*code")
	h.SessionsMembers(orgSurface(h, 6))(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("malformed client accepted: %d", w.Code)
	}
	// The organization's insights switch gates every read in the family.
	c, w = valueRequest("/?" + window)
	h.SessionsMembers(orgSurface(h, 7))(c)
	if w.Code != http.StatusForbidden {
		t.Fatalf("insights-off organization answered: %d %s", w.Code, w.Body.String())
	}
	// A reader without the People reads answers 503, not a panic.
	plain := insightsHandler(&fakeSessionReader{}, nil, map[uint]map[string]bool{6: {organization.FeatureInsights: true}})
	c, w = valueRequest("/?" + window)
	plain.SessionsMembers(orgSurface(plain, 6))(c)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("plain reader: %d", w.Code)
	}
}

func TestSessionsSeriesAndInsightsShareTheFamilyRules(t *testing.T) {
	f := &peopleReader{}
	h := insightsHandler(f, nil, map[uint]map[string]bool{6: {organization.FeatureInsights: true}})
	c, w := valueRequest("/?" + window + "&tz_offset=-300&user_id=23")
	h.SessionsSeries(orgSurface(h, 6))(c)
	if w.Code != http.StatusOK || f.tz != -300 || f.q.Scope.UserID != "23" {
		t.Fatalf("series: %d %+v", w.Code, f.q)
	}
	c, w = valueRequest("/?" + window + "&provider=openai")
	h.SessionsInsights(orgSurface(h, 6))(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("provider filter accepted on insights: %d", w.Code)
	}
	c, w = valueRequest("/?" + window + "&team_id=3")
	h.SessionsInsights(orgSurface(h, 6))(c)
	if w.Code != http.StatusOK || f.q.Scope.TeamID == nil || *f.q.Scope.TeamID != 3 {
		t.Fatalf("insights team filter: %d %+v", w.Code, f.q.Scope)
	}
}

func TestDigestNeedsBothSwitchesAndMapsScope(t *testing.T) {
	on := map[uint]map[string]bool{6: {organization.FeatureInsights: true, organization.FeatureInsightsPromptSummaries: true}, 7: {organization.FeatureInsights: true}}
	sum := &fakeSummaryReader{enabled: true}
	h := insightsHandler(&peopleReader{}, sum, on)

	c, w := valueRequest("/?" + window + "&tz_offset=420")
	h.ActivityDigest(orgSurface(h, 6))(c)
	if w.Code != http.StatusOK || sum.req.ScopeKind != insightsummary.ScopeOrg || sum.req.OrganizationID != 6 || sum.req.TZOffsetMinutes != 420 || sum.req.Regenerate {
		t.Fatalf("org digest: %d %+v", w.Code, sum.req)
	}
	c, w = valueRequest("/?" + window + "&user_id=23")
	h.ActivityDigest(orgSurface(h, 6))(c)
	if w.Code != http.StatusOK || sum.req.ScopeKind != insightsummary.ScopeMember || sum.req.ScopeID != 23 {
		t.Fatalf("member digest: %d %+v", w.Code, sum.req)
	}
	c, w = valueRequest("/?" + window + "&team_id=5")
	h.ActivityDigestRegenerate(orgSurface(h, 6))(c)
	if w.Code != http.StatusOK || sum.req.ScopeKind != insightsummary.ScopeTeam || sum.req.ScopeID != 5 || !sum.req.Regenerate {
		t.Fatalf("team regenerate: %d %+v", w.Code, sum.req)
	}
	// A model filter is not a digest scope.
	c, w = valueRequest("/?" + window + "&model=opus")
	h.ActivityDigest(orgSurface(h, 6))(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("model filter accepted: %d", w.Code)
	}
	// Nor is a client filter: a digest is about everyone in scope.
	c, w = valueRequest("/?" + window + "&client=codex-cli")
	h.ActivityDigest(orgSurface(h, 6))(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("client filter accepted: %d", w.Code)
	}
	// Both member and team is refused, never resolved by silently preferring one.
	sum.req = insightsummary.DigestRequest{}
	c, w = valueRequest("/?" + window + "&user_id=23&team_id=5")
	h.ActivityDigest(orgSurface(h, 6))(c)
	if w.Code != http.StatusBadRequest || sum.req.ScopeKind != "" {
		t.Fatalf("user_id+team_id accepted: %d %+v", w.Code, sum.req)
	}
	// Insights on, summaries off: 403 with a code the UI can show.
	c, w = valueRequest("/?" + window)
	h.ActivityDigest(orgSurface(h, 7))(c)
	var body map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusForbidden || body["code"] != "summaries_disabled" {
		t.Fatalf("summaries-off organization: %d %s", w.Code, w.Body.String())
	}
	// Both switches on but this organization has no internal model and the
	// deployment has no default: 503 that names the fix, after the feature
	// check so a switched-off organization still sees 403.
	noModel := insightsHandler(&peopleReader{}, &fakeSummaryReader{enabled: true, noModel: true}, on)
	c, w = valueRequest("/?" + window)
	noModel.ActivityDigest(orgSurface(noModel, 6))(c)
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusServiceUnavailable || body["code"] != "summaries_unavailable" || !strings.Contains(body["error"], "internal model") {
		t.Fatalf("organization without a model: %d %s", w.Code, w.Body.String())
	}
	c, w = valueRequest("/?" + window)
	noModel.ActivityDigest(orgSurface(noModel, 7))(c)
	if w.Code != http.StatusForbidden {
		t.Fatalf("summaries-off organization without a model should still be 403: %d", w.Code)
	}
	// No generator at all: 503 regardless of the switches.
	off := insightsHandler(&peopleReader{}, &fakeSummaryReader{enabled: false}, on)
	c, w = valueRequest("/?" + window)
	off.ActivityDigest(orgSurface(off, 6))(c)
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusServiceUnavailable || body["code"] != "summaries_unavailable" {
		t.Fatalf("no generator: %d %s", w.Code, w.Body.String())
	}
	none := insightsHandler(&peopleReader{}, nil, on)
	c, w = valueRequest("/?" + window)
	none.ActivityDigest(orgSurface(none, 6))(c)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil summary reader: %d", w.Code)
	}
}

func TestSessionSummaryDetailChecksScopeThenSummary(t *testing.T) {
	on := map[uint]map[string]bool{6: {organization.FeatureInsights: true, organization.FeatureInsightsPromptSummaries: true}}
	sum := &fakeSummaryReader{enabled: true}
	reader := &peopleReader{}
	h := insightsHandler(reader, sum, on)
	id := "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
	call := func(sessionID string) *httptest.ResponseRecorder {
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		c.Params = gin.Params{{Key: "sessionId", Value: sessionID}}
		h.SessionSummaryDetail(orgSurface(h, 6))(c)
		return rec
	}
	if w := call(id); w.Code != http.StatusOK || sum.org != 6 || sum.id != id || reader.id != id {
		t.Fatalf("summary: %d org=%d id=%q reader=%q", w.Code, sum.org, sum.id, reader.id)
	}
	// The session read runs first: an out-of-scope session is a 404 before
	// the summary store is consulted at all.
	sum.id = ""
	if w := call("missing"); w.Code != http.StatusNotFound || sum.id != "" {
		t.Fatalf("out-of-scope session reached the summary store: %d %q", w.Code, sum.id)
	}
	sum.missing = true
	w := call(id)
	var body map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusNotFound || body["code"] != "summary_pending" {
		t.Fatalf("pending summary: %d %s", w.Code, w.Body.String())
	}
	// A session no prompt will ever reach says so instead of "pending".
	sum.noPrompts = true
	w = call(id)
	body = map[string]string{}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusNotFound || body["code"] != "summary_no_prompts" {
		t.Fatalf("no-prompt summary: %d %s", w.Code, w.Body.String())
	}
}
