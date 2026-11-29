package usage

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/tokenusage"
)

type fakeSessionReader struct {
	q      tokenusage.AnalyticsQuery
	grain  clientsessions.Grain
	tz     int
	roster clientsessions.Roster
	opts   clientsessions.ListOptions
	scope  tokenusage.AnalyticsScope
	id     string
}

func (f *fakeSessionReader) Summary(_ context.Context, q tokenusage.AnalyticsQuery, roster clientsessions.Roster) (*clientsessions.Summary, error) {
	f.q, f.roster = q, roster
	return &clientsessions.Summary{Sessions: 3}, nil
}
func (f *fakeSessionReader) SummaryWithRoster(_ context.Context, q tokenusage.AnalyticsQuery, roster clientsessions.Roster, tz int) (*clientsessions.Summary, error) {
	f.q, f.roster, f.tz = q, roster, tz
	return &clientsessions.Summary{Sessions: 3}, nil
}
func (f *fakeSessionReader) List(_ context.Context, q tokenusage.AnalyticsQuery, opts clientsessions.ListOptions) (*clientsessions.Page, error) {
	f.q, f.opts = q, opts
	return &clientsessions.Page{Sessions: []clientsessions.Session{}}, nil
}
func (f *fakeSessionReader) Get(_ context.Context, scope tokenusage.AnalyticsScope, id string) (*clientsessions.Session, error) {
	f.scope, f.id = scope, id
	if id == "missing" {
		return nil, clientsessions.ErrNotFound
	}
	return &clientsessions.Session{ID: id}, nil
}
func (f *fakeSessionReader) Timeline(_ context.Context, scope tokenusage.AnalyticsScope, id string) (*clientsessions.Timeline, error) {
	f.scope, f.id = scope, id
	return &clientsessions.Timeline{}, nil
}
func (f *fakeSessionReader) Heatmap(_ context.Context, q tokenusage.AnalyticsQuery, grain clientsessions.Grain, tz int, roster clientsessions.Roster) (*clientsessions.Heatmap, error) {
	f.q, f.grain, f.tz, f.roster = q, grain, tz, roster
	return &clientsessions.Heatmap{}, nil
}

func sessionsHandler(reader SessionReader) *UsageHandler {
	return NewUsageHandler(tokenusage.NewService(stubTokenUsageRepo{}), nil, nil, stubOrgDirectory{defaultID: 1}, nil, nil, nil, reader, nil, nil)
}

func TestSessionsSummaryUsesSurfaceScopeAndRefusesUsageOnlyFilters(t *testing.T) {
	f := &fakeSessionReader{}
	h := sessionsHandler(f)
	c, w := valueRequest("/?start_date=2026-09-01&end_date=2026-09-30&organization_id=6&tz_offset=420")
	h.SessionsSummary(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusOK || f.q.Scope.OrganizationID == nil || *f.q.Scope.OrganizationID != 6 {
		t.Fatalf("scope lost: %d %+v %s", w.Code, f.q, w.Body.String())
	}
	if f.roster != nil {
		t.Fatal("platform surface must not carry a roster")
	}
	// provider is an honoured usage filter on this surface but telemetry has
	// no provider: the sessions family refuses it instead of ignoring it.
	c, w = valueRequest("/?start_date=2026-09-01&end_date=2026-09-30&provider=openai")
	h.SessionsSummary(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("provider filter accepted: %d", w.Code)
	}
	c, w = valueRequest("/")
	h.SessionsSummary(h.MeAnalyticsSurface())(c)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous personal scope accepted: %d", w.Code)
	}
}

func TestSessionsHeatmapGrainAndPlatformWall(t *testing.T) {
	f := &fakeSessionReader{}
	h := sessionsHandler(f)
	c, w := valueRequest("/?start_date=2026-09-01&end_date=2026-09-30&grain=day&tz_offset=-300")
	h.SessionsHeatmap(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusOK || f.grain != clientsessions.GrainDay || f.tz != -300 {
		t.Fatalf("grain/tz lost: %d %s %d", w.Code, f.grain, f.tz)
	}
	c, w = valueRequest("/?start_date=2026-09-01&end_date=2026-09-30")
	h.SessionsHeatmap(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusOK || f.grain != clientsessions.GrainHourWeekday {
		t.Fatalf("default grain: %d %s", w.Code, f.grain)
	}
	// member_hour names a tenant's members; the platform surface has no
	// member dimension, so it is refused rather than answered.
	c, w = valueRequest("/?start_date=2026-09-01&end_date=2026-09-30&grain=member_hour")
	h.SessionsHeatmap(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("platform member_hour accepted: %d %s", w.Code, w.Body.String())
	}
	c, w = valueRequest("/?start_date=2026-09-01&end_date=2026-09-30&grain=member_hour")
	h.SessionsHeatmap(h.OrgAdminAnalyticsSurface())(c)
	// The org-admin surface resolves the active org from the delegation; a
	// bare test context has none, so the surface refuses before the reader.
	if w.Code == http.StatusOK {
		t.Fatalf("org scope resolved without an active organization")
	}
}

func TestSessionsListParsesPagingAndLive(t *testing.T) {
	f := &fakeSessionReader{}
	h := sessionsHandler(f)
	c, w := valueRequest("/?start_date=2026-09-01&end_date=2026-09-30&live=true&limit=25&offset=50&sort=prompts")
	h.SessionsList(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusOK || !f.opts.Live || f.opts.Limit != 25 || f.opts.Offset != 50 || f.opts.Sort != "prompts" {
		t.Fatalf("options lost: %d %+v", w.Code, f.opts)
	}
	for _, bad := range []string{"live=maybe", "limit=0", "limit=x", "offset=-1"} {
		c, w = valueRequest("/?start_date=2026-09-01&end_date=2026-09-30&" + bad)
		h.SessionsList(h.PlatformAnalyticsSurface())(c)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s accepted: %d", bad, w.Code)
		}
	}
}

func TestSessionDetailIs404OutsideScopeAnd503WithoutReader(t *testing.T) {
	f := &fakeSessionReader{}
	h := sessionsHandler(f)
	c, w := valueRequest("/?organization_id=6")
	c.Params = append(c.Params, ginParam("sessionId", "missing"))
	h.SessionDetail(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing session: %d %s", w.Code, w.Body.String())
	}
	c, w = valueRequest("/")
	c.Params = append(c.Params, ginParam("sessionId", "abc"))
	h.SessionTimeline(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusOK || f.id != "abc" {
		t.Fatalf("timeline: %d %s", w.Code, f.id)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	none := sessionsHandler(nil)
	c, w = valueRequest("/?start_date=2026-09-01&end_date=2026-09-30")
	none.SessionsSummary(none.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil reader: %d", w.Code)
	}
}

func TestInsightsMountsOnAdminAndPlatformSurfacesOnly(t *testing.T) {
	h := sessionsHandler(&fakeSessionReader{})
	platform := h.PlatformAnalyticsSurface()
	if !platform.insights || platform.sessions {
		t.Fatal("platform surface answers Insights aggregates only")
	}
	admin := h.OrgAdminAnalyticsSurface()
	if !admin.insights || !admin.sessions {
		t.Fatal("org-admin surface carries the full Insights view")
	}
	// Member-facing surfaces never carry Insights: a member's session timing is
	// an administrator's view, not a colleague's figure.
	for _, s := range []analyticsSurface{h.MeAnalyticsSurface(), h.TeamAnalyticsSurface(), h.OrgMemberAnalyticsSurface()} {
		if s.insights || s.sessions {
			t.Fatalf("%s surface must not mount Insights", s.name)
		}
	}
}

// insightsDirectory answers FeatureEnabled per key so the Insights switch can be
// tested apart from member usage transparency.
type insightsDirectory struct {
	stubOrgDirectory
	insights map[uint]bool
}

func (d insightsDirectory) FeatureEnabled(_ context.Context, orgID uint, key string) (bool, error) {
	if key == "insights" {
		return d.insights[orgID], nil
	}
	return d.stubOrgDirectory.FeatureEnabled(context.Background(), orgID, key)
}

func TestInsightsRefusesAnOrganizationWithTheFeatureOff(t *testing.T) {
	f := &fakeSessionReader{}
	h := NewUsageHandler(tokenusage.NewService(stubTokenUsageRepo{}), nil, nil, insightsDirectory{stubOrgDirectory: stubOrgDirectory{defaultID: 1}, insights: map[uint]bool{6: true}}, nil, nil, nil, f, nil, nil)
	// Platform surface narrowed to an organization: the organization's switch decides.
	c, w := valueRequest("/?start_date=2026-09-01&end_date=2026-09-30&organization_id=6")
	h.SessionsSummary(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusOK {
		t.Fatalf("enabled org refused: %d %s", w.Code, w.Body.String())
	}
	c, w = valueRequest("/?start_date=2026-09-01&end_date=2026-09-30&organization_id=7")
	h.SessionsSummary(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusForbidden {
		t.Fatalf("disabled org served: %d %s", w.Code, w.Body.String())
	}
	var body map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["code"] != "insights_disabled" {
		t.Fatalf("refusal must be typed: %s", w.Body.String())
	}
	// No organization in scope: the handler has no single switch to consult
	// and lets the read through; the repository then restricts the cross-tenant
	// aggregate to organizations that opted in (clientsessionsrepo.insightsOptInSQL),
	// so an opted-out organization contributes nothing to the platform picture
	// either (covered by the DB-backed repository test).
	c, w = valueRequest("/?start_date=2026-09-01&end_date=2026-09-30")
	h.SessionsHeatmap(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusOK {
		t.Fatalf("cross-org aggregate refused: %d", w.Code)
	}
	// The `organization_id=none` sentinel (rows recorded without an
	// organization) is admitted like the aggregate: client_sessions has no
	// such rows (organization_id is NOT NULL), so it answers an empty picture.
	c, w = valueRequest("/?start_date=2026-09-01&end_date=2026-09-30&organization_id=none")
	h.SessionsSummary(h.PlatformAnalyticsSurface())(c)
	if w.Code != http.StatusOK || f.q.Scope.OrganizationID == nil || *f.q.Scope.OrganizationID != 0 {
		t.Fatalf("unattributed sentinel: %d %+v", w.Code, f.q.Scope)
	}
}

func ginParam(key, value string) gin.Param { return gin.Param{Key: key, Value: value} }
