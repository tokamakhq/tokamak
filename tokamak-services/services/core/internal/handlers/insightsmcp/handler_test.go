package insightsmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"tokamak/contract"
	grantaccess "tokamak/contract/insightsaccess"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/insightsaccess"
	"tokamak/core/internal/domain/insightsummary"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/toolinsights"
)

type readerFixture struct {
	query           tokenusage.AnalyticsQuery
	scope           tokenusage.AnalyticsScope
	reads           int
	lookups         int
	digestReads     int
	features        map[string]bool
	featureError    error
	includeActivity bool
	sessionError    error
	summaryError    error
	more            bool
	before          time.Time
	summaryUser     uint
	memberLimit     int
	memberOffset    int
}

func (fixture *readerFixture) GetAnalyticsSummary(_ context.Context, query tokenusage.AnalyticsQuery) (*tokenusage.AnalyticsSummary, error) {
	fixture.reads++
	fixture.query = query
	return &tokenusage.AnalyticsSummary{Current: tokenusage.AnalyticsTotals{RequestCount: 7, EstimatedCostUSD: decimal.RequireFromString("0.000000123456789012")}, PreviousPeriod: tokenusage.Period{StartDate: query.StartDate.Add(-query.EndDate.Sub(query.StartDate)), EndDate: query.StartDate}}, nil
}
func (fixture *readerFixture) GetAnalyticsSeries(_ context.Context, query tokenusage.AnalyticsQuery, granularity tokenusage.ActivityGranularity, _ tokenusage.BreakdownDimension, _ int) (*tokenusage.AnalyticsSeries, error) {
	fixture.reads++
	fixture.query = query
	return &tokenusage.AnalyticsSeries{Granularity: granularity, Points: []tokenusage.ActivityPoint{{BucketTime: query.StartDate, RequestCount: 7}}}, nil
}
func (fixture *readerFixture) GetAnalyticsBreakdown(_ context.Context, query tokenusage.AnalyticsQuery, dimension tokenusage.BreakdownDimension, _ tokenusage.BreakdownSort, limit, offset int) (*tokenusage.BreakdownPage, error) {
	fixture.reads++
	fixture.query = query
	return &tokenusage.BreakdownPage{Dimension: dimension, Limit: limit, Offset: offset, Rows: []tokenusage.BreakdownRow{{Key: "model-a", LastActiveAt: query.EndDate.Add(-time.Minute)}}}, nil
}
func (fixture *readerFixture) ListAnalyticsRequests(_ context.Context, query tokenusage.AnalyticsQuery, _ tokenusage.RequestStatusFilter, _ tokenusage.RouteFilter, _ int, before time.Time, _ int64) ([]tokenusage.Generation, bool, error) {
	fixture.reads++
	fixture.query = query
	fixture.before = before
	key := "secret-key-id"
	return []tokenusage.Generation{{ID: 17, CreatedAt: query.EndDate.Add(-time.Minute), EstimatedCostUSD: decimal.RequireFromString("0.000000123456789012"), APIKeyID: &key, ModelRoute: &tokenusage.ModelRouteSummary{Reason: "private routing internals"}}}, fixture.more, nil
}
func (fixture *readerFixture) Summary(_ context.Context, query tokenusage.AnalyticsQuery, _ clientsessions.Roster) (*clientsessions.Summary, error) {
	fixture.reads++
	fixture.query = query
	return &clientsessions.Summary{Sessions: 3, MembersWithoutSession: []clientsessions.Member{{Email: "must-not-leak@example.test"}}}, nil
}
func (fixture *readerFixture) Heatmap(_ context.Context, query tokenusage.AnalyticsQuery, grain clientsessions.Grain, _ int, _ clientsessions.Roster) (*clientsessions.Heatmap, error) {
	fixture.reads++
	fixture.query = query
	return &clientsessions.Heatmap{Grain: grain}, nil
}
func (fixture *readerFixture) List(_ context.Context, query tokenusage.AnalyticsQuery, _ clientsessions.ListOptions) (*clientsessions.Page, error) {
	fixture.reads++
	fixture.query = query
	return &clientsessions.Page{Sessions: []clientsessions.Session{{UserID: 7, StartedAt: query.StartDate, LastSeenAt: query.EndDate.Add(-time.Minute), Repository: "private/repository", LaunchID: "private-launch", Entrypoint: "private-command", APIKeyID: "private-key"}}}, nil
}
func (fixture *readerFixture) MemberPage(_ context.Context, query tokenusage.AnalyticsQuery, sort string, _ int, limit, offset int) (*clientsessions.MemberActivityPage, error) {
	fixture.reads++
	fixture.query = query
	fixture.memberLimit = limit
	fixture.memberOffset = offset
	return &clientsessions.MemberActivityPage{Members: []clientsessions.ActivityMember{{Member: clientsessions.Member{UserID: 9, Email: "member@example.test"}, LastSeenAt: query.EndDate.Add(-time.Minute), Sessions: 2}}, Sort: sort}, nil
}
func (fixture *readerFixture) Get(_ context.Context, scope tokenusage.AnalyticsScope, id string) (*clientsessions.Session, error) {
	fixture.reads++
	fixture.scope = scope
	if fixture.sessionError != nil {
		return nil, fixture.sessionError
	}
	userID := uint64(9)
	if scope.UserID != "" {
		userID, _ = strconv.ParseUint(scope.UserID, 10, 64)
	}
	return &clientsessions.Session{ID: id, UserID: uint(userID), StartedAt: time.Now().Add(-time.Hour), LastSeenAt: time.Now(), Repository: "private/repository"}, nil
}
func (fixture *readerFixture) Timeline(_ context.Context, scope tokenusage.AnalyticsScope, id string) (*clientsessions.Timeline, error) {
	fixture.reads++
	fixture.scope = scope
	return &clientsessions.Timeline{Session: clientsessions.Session{ID: id}}, nil
}
func (fixture *readerFixture) EnabledFor(context.Context, uint) bool { return true }
func (fixture *readerFixture) SessionSummary(_ context.Context, org uint, id string) (*insightsummary.SessionSummary, error) {
	fixture.reads++
	if fixture.summaryError != nil {
		return nil, fixture.summaryError
	}
	userID := fixture.summaryUser
	if userID == 0 {
		userID = 9
	}
	return &insightsummary.SessionSummary{SessionID: id, OrganizationID: org, UserID: userID, Summary: "Cached text", Requests: []insightsummary.RequestSummary{{Summary: "private per-prompt record"}}}, nil
}
func (fixture *readerFixture) CachedDigest(_ context.Context, query insightsummary.DigestRequest) (*insightsummary.Digest, error) {
	fixture.reads++
	fixture.digestReads++
	return &insightsummary.Digest{Period: tokenusage.Period{StartDate: query.Start, EndDate: query.End}, Stale: true}, nil
}
func (fixture *readerFixture) ReportWithActivity(_ context.Context, query tokenusage.AnalyticsQuery, include bool) (*toolinsights.Report, error) {
	fixture.reads++
	fixture.query = query
	fixture.includeActivity = include
	return &toolinsights.Report{Totals: toolinsights.Row{Requests: 7}, TelemetryAvailable: include}, nil
}
func (fixture *readerFixture) FeatureEnabled(_ context.Context, _ uint, name string) (bool, error) {
	return fixture.features[name], fixture.featureError
}
func (fixture *readerFixture) MemberByEmail(_ context.Context, org uint, email string) (uint, error) {
	fixture.lookups++
	if org != 42 || email != "member@example.test" {
		return 0, insightsaccess.ErrNotFound
	}
	return 9, nil
}

func testActor(permissions ...string) insightsaccess.Actor {
	return insightsaccess.Actor{UserID: 7, Email: "owner@example.test", Grant: &grantaccess.Grant{ID: "grant-a", OrganizationID: 42, Scopes: []string{grantaccess.UsageRead, grantaccess.InsightsRead, grantaccess.SummariesRead}, Permissions: permissions}}
}

func testHandler() (*Handler, *readerFixture) {
	fixture := &readerFixture{features: map[string]bool{"insights": true, "insights_prompt_summaries": true}}
	return NewHandler(fixture, fixture, fixture, fixture, fixture, fixture), fixture
}

func findSpec(testContext *testing.T, name string) toolSpec {
	testContext.Helper()
	for _, spec := range toolSpecs {
		if spec.name == name {
			return spec
		}
	}
	testContext.Fatalf("tool %s missing", name)
	return toolSpec{}
}

func testInput() Input {
	end := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	return Input{UserEmail: "owner@example.test", Start: end.Add(-24 * time.Hour).Format(time.RFC3339), End: end.Format(time.RFC3339)}
}

func TestAllMCPToolsPinOrganizationAndProjectData(testContext *testing.T) {
	for _, spec := range toolSpecs {
		testContext.Run(spec.name, func(testContext *testing.T) {
			handler, fixture := testHandler()
			input := testInput()
			input.By = "model"
			input.SessionID = strings.Repeat("a", 64)
			if spec.orgOnly {
				input.Scope = "organization"
			}
			result, err := handler.call(context.Background(), testActor(grantaccess.UsagePermission, grantaccess.InsightsPermission), spec, input)
			require.NoError(testContext, err)
			require.EqualValues(testContext, 42, result.Scope["organization_id"])
			require.Equal(testContext, "1", result.SchemaVersion)
			require.Nil(testContext, result.Provenance["data_through"])
			if fixture.query.Scope.OrganizationID != nil {
				require.EqualValues(testContext, 42, *fixture.query.Scope.OrganizationID)
				if !spec.orgOnly {
					require.Equal(testContext, "7", fixture.query.Scope.UserID)
				}
			}
			encoded, err := json.Marshal(result)
			require.NoError(testContext, err)
			for _, forbidden := range []string{"private", "must-not-leak", "secret-key-id", "0001-01-01"} {
				require.NotContains(testContext, string(encoded), forbidden)
			}
			if spec.name == "tokamak_usage_summary" || spec.name == "tokamak_usage_requests" {
				require.Contains(testContext, string(encoded), `"0.000000123456789012"`)
			}
			if spec.name == "tokamak_insights_digest" {
				require.Equal(testContext, 1, fixture.digestReads)
				require.Nil(testContext, result.Data["generated_at"])
			}
		})
	}
}

func TestMCPRoleScopeChecksHappenBeforeDataAccess(testContext *testing.T) {
	for _, role := range []struct {
		name        string
		permissions []string
	}{
		{"owner", []string{grantaccess.UsagePermission, grantaccess.InsightsPermission}},
		{"admin", []string{grantaccess.UsagePermission, grantaccess.InsightsPermission}},
		{"billing", []string{grantaccess.UsagePermission}},
		{"member", nil}, {"team-only", []string{"team.admin"}}, {"platform-only", []string{"admin.workspace.manage"}},
	} {
		for _, spec := range toolSpecs {
			if spec.category == "" {
				continue
			}
			for _, scope := range []string{"self", "organization", "member"} {
				testContext.Run(role.name+"/"+spec.name+"/"+scope, func(testContext *testing.T) {
					handler, fixture := testHandler()
					actor := testActor(role.permissions...)
					input := testInput()
					input.Scope = scope
					input.By = "model"
					input.SessionID = strings.Repeat("a", 64)
					if scope == "member" {
						input.MemberEmail = "member@example.test"
					}
					allowed := scope == "self" || actor.Grant.CanReadOrganization(spec.category != grantaccess.UsageRead)
					if spec.orgOnly {
						allowed = scope == "organization" && actor.Grant.CanReadOrganization(true)
					}
					_, err := handler.call(context.Background(), actor, spec, input)
					if allowed {
						require.NoError(testContext, err)
					} else {
						require.ErrorIs(testContext, err, insightsaccess.ErrForbidden)
						require.Zero(testContext, fixture.reads)
					}
				})
			}
		}
	}
}

func TestMCPEmailConsentAndFeatureFailures(testContext *testing.T) {
	for _, test := range []struct {
		name   string
		modify func(*Input, *insightsaccess.Actor, *readerFixture)
	}{
		{"email spoof", func(input *Input, _ *insightsaccess.Actor, _ *readerFixture) { input.UserEmail = "victim@example.test" }},
		{"missing email on an account without one", func(input *Input, actor *insightsaccess.Actor, _ *readerFixture) {
			input.UserEmail, actor.Email = "", ""
		}},
		{"foreign org", func(input *Input, _ *insightsaccess.Actor, _ *readerFixture) { input.OrganizationID = 43 }},
		{"no consent", func(_ *Input, actor *insightsaccess.Actor, _ *readerFixture) {
			actor.Grant.Scopes = []string{grantaccess.UsageRead}
		}},
		{"disabled insights", func(_ *Input, _ *insightsaccess.Actor, fixture *readerFixture) { fixture.features["insights"] = false }},
		{"feature outage", func(_ *Input, _ *insightsaccess.Actor, fixture *readerFixture) {
			fixture.featureError = errors.New("database unavailable")
		}},
	} {
		testContext.Run(test.name, func(testContext *testing.T) {
			handler, fixture := testHandler()
			input := testInput()
			actor := testActor()
			test.modify(&input, &actor, fixture)
			_, err := handler.call(context.Background(), actor, findSpec(testContext, "tokamak_insights_sessions"), input)
			require.Error(testContext, err)
			require.Zero(testContext, fixture.reads)
			require.Zero(testContext, fixture.lookups)
		})
	}
}

func TestMCPUsageConsentDoesNotExposeInsightActivity(testContext *testing.T) {
	for _, test := range []struct {
		name, scope          string
		permissions, consent []string
		enabled, include     bool
	}{
		{"billing org", "organization", []string{grantaccess.UsagePermission}, []string{grantaccess.UsageRead, grantaccess.InsightsRead}, true, false},
		{"owner org", "organization", []string{grantaccess.UsagePermission, grantaccess.InsightsPermission}, []string{grantaccess.UsageRead, grantaccess.InsightsRead}, true, true},
		{"usage-only owner", "organization", []string{grantaccess.UsagePermission, grantaccess.InsightsPermission}, []string{grantaccess.UsageRead}, true, false},
		{"member self", "self", nil, []string{grantaccess.UsageRead, grantaccess.InsightsRead}, true, true},
		{"feature disabled", "self", nil, []string{grantaccess.UsageRead, grantaccess.InsightsRead}, false, false},
	} {
		testContext.Run(test.name, func(testContext *testing.T) {
			handler, fixture := testHandler()
			actor := testActor(test.permissions...)
			actor.Grant.Scopes = test.consent
			fixture.features["insights"] = test.enabled
			input := testInput()
			input.Scope = test.scope
			_, err := handler.call(context.Background(), actor, findSpec(testContext, "tokamak_usage_tools"), input)
			require.NoError(testContext, err)
			require.Equal(testContext, test.include, fixture.includeActivity)
		})
	}
}

func TestMCPScopedSessionViewsAndSummaryConsent(testContext *testing.T) {
	for _, view := range []string{"detail", "timeline", "summary"} {
		testContext.Run(view, func(testContext *testing.T) {
			handler, fixture := testHandler()
			actor := testActor(grantaccess.InsightsPermission)
			input := testInput()
			input.Scope = "member"
			input.MemberEmail = "member@example.test"
			input.SessionID = strings.Repeat("a", 64)
			input.View = view
			result, err := handler.call(context.Background(), actor, findSpec(testContext, "tokamak_insights_session"), input)
			require.NoError(testContext, err)
			require.Equal(testContext, "9", fixture.scope.UserID)
			require.EqualValues(testContext, 42, *fixture.scope.OrganizationID)
			encoded, err := json.Marshal(result)
			require.NoError(testContext, err)
			require.NotContains(testContext, string(encoded), "private")
			fixture.sessionError = clientsessions.ErrNotFound
			_, err = handler.call(context.Background(), actor, findSpec(testContext, "tokamak_insights_session"), input)
			require.ErrorIs(testContext, err, clientsessions.ErrNotFound)
			fixture.sessionError = nil
			if view == "summary" {
				fixture.summaryUser = 10
				_, err = handler.call(context.Background(), actor, findSpec(testContext, "tokamak_insights_session"), input)
				require.ErrorIs(testContext, err, clientsessions.ErrNotFound)
				actor.Grant.Scopes = []string{grantaccess.InsightsRead}
				fixture.reads = 0
				_, err = handler.call(context.Background(), actor, findSpec(testContext, "tokamak_insights_session"), input)
				require.ErrorIs(testContext, err, insightsaccess.ErrForbidden)
				require.Zero(testContext, fixture.reads)
			}
		})
	}
}

func TestMCPRequestCursorPinsDefaultsAndScope(testContext *testing.T) {
	handler, fixture := testHandler()
	fixture.more = true
	actor := testActor(grantaccess.UsagePermission)
	input := Input{UserEmail: actor.Email, Limit: 1}
	spec := findSpec(testContext, "tokamak_usage_requests")
	first, err := handler.call(context.Background(), actor, spec, input)
	require.NoError(testContext, err)
	firstQuery := fixture.query
	input.Cursor = first.Data["next_cursor"].(string)
	_, err = handler.call(context.Background(), actor, spec, input)
	require.NoError(testContext, err)
	require.Equal(testContext, firstQuery, fixture.query)
	require.False(testContext, fixture.before.IsZero())
	for _, change := range []func(*Input, *insightsaccess.Actor){
		func(input *Input, _ *insightsaccess.Actor) { input.Scope = "organization" },
		func(input *Input, _ *insightsaccess.Actor) { input.Model = "other-model" },
		func(input *Input, _ *insightsaccess.Actor) {
			input.Start = time.Now().Add(-time.Hour).Format(time.RFC3339)
		},
		func(_ *Input, actor *insightsaccess.Actor) { actor.Grant.ID = "another-connection" },
	} {
		otherInput := input
		otherActor := testActor(grantaccess.UsagePermission)
		change(&otherInput, &otherActor)
		fixture.reads = 0
		_, err = handler.call(context.Background(), otherActor, spec, otherInput)
		require.Error(testContext, err)
		require.Zero(testContext, fixture.reads)
	}
}

func TestMCPRejectsInvalidFiltersAndWindows(testContext *testing.T) {
	for _, test := range []struct {
		tool   string
		change func(*Input)
	}{
		{"tokamak_usage_summary", func(input *Input) { input.Start = "invalid" }},
		{"tokamak_usage_summary", func(input *Input) { input.Start = time.Now().Add(-33 * 24 * time.Hour).Format(time.RFC3339) }},
		{"tokamak_usage_summary", func(input *Input) { input.End = input.Start }},
		{"tokamak_usage_summary", func(input *Input) { input.APIKeyID = "not-a-uuid" }},
		{"tokamak_usage_series", func(input *Input) { input.Granularity = "second" }},
		{"tokamak_usage_breakdown", func(input *Input) { input.By = "organization" }},
		{"tokamak_usage_breakdown", func(input *Input) { input.By = "model"; input.Limit = 101 }},
		{"tokamak_insights_sessions", func(input *Input) { input.Client = "bad client" }},
		{"tokamak_insights_sessions", func(input *Input) { input.Sort = "unsupported" }},
		{"tokamak_insights_activity", func(input *Input) { input.View = "heatmap"; input.Grain = "member_hour" }},
		{"tokamak_insights_activity", func(input *Input) { input.TZOffset = 841 }},
	} {
		handler, fixture := testHandler()
		input := testInput()
		test.change(&input)
		_, err := handler.call(context.Background(), testActor(), findSpec(testContext, test.tool), input)
		require.Error(testContext, err, "%+v", input)
		require.Zero(testContext, fixture.reads)
	}
}

type headerTransport struct{ email, actFor string }

func (transport headerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	if transport.email != "" {
		request.Header.Set(grantaccess.EmailHeader, transport.email)
	}
	if transport.actFor != "" {
		request.Header.Set(grantaccess.ActForHeader, transport.actFor)
	}
	return http.DefaultTransport.RoundTrip(request)
}

func testHTTPServer(testContext *testing.T, actor insightsaccess.Actor) (*httptest.Server, *Route) {
	testContext.Helper()
	handler, _ := testHandler()
	route := &Route{handler: handler, config: &config.Config{MCPAllowedOrigins: []string{"https://app.example.test"}}, buckets: map[string]rateWindow{}}
	engine := gin.New()
	engine.Use(HTTPObservability())
	engine.Any("/v1/mcp", func(ctx *gin.Context) {
		contract.SetAuthorizedRequest(ctx, contract.AuthorizedRequest{Principal: contract.Principal{ID: int64(actor.UserID), Type: contract.PrincipalUser, Email: actor.Email, OrgID: 42, MCPGrant: actor.Grant}})
		route.serve(ctx)
	})
	server := httptest.NewServer(engine)
	testContext.Cleanup(server.Close)
	return server, route
}

func TestMCPStreamableHTTPOfficialClient(testContext *testing.T) {
	actor := testActor(grantaccess.UsagePermission, grantaccess.InsightsPermission)
	server, _ := testHTTPServer(testContext, actor)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "tokamak-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/v1/mcp", HTTPClient: &http.Client{Transport: headerTransport{email: actor.Email}}}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	require.NoError(testContext, err)
	defer session.Close()
	listed, err := session.ListTools(ctx, nil)
	require.NoError(testContext, err)
	require.Len(testContext, listed.Tools, 11)
	for _, tool := range listed.Tools {
		require.True(testContext, tool.Annotations.ReadOnlyHint)
		require.NotNil(testContext, tool.OutputSchema)
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "tokamak_usage_summary", Arguments: map[string]any{"user_email": actor.Email}})
	require.NoError(testContext, err)
	require.False(testContext, result.IsError)
	require.NotNil(testContext, result.StructuredContent)
	require.NotEmpty(testContext, result.Content)
	for _, arguments := range []map[string]any{
		{"user_email": "victim@example.test"}, {"user_email": actor.Email, "organization_id": 43}, {"user_email": actor.Email, "user_id": 999}, {"user_email": actor.Email, "regenerate": true},
	} {
		result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "tokamak_usage_summary", Arguments: arguments})
		require.NoError(testContext, err, "%v", arguments)
		require.True(testContext, result.IsError, "%v", arguments)
	}
}

// A standard MCP client (Claude Code, Cursor) holding a person's OAuth grant
// sends no X-Tokamak-User-Email and no user_email argument: the grant names
// the caller. A mismatched email in either place is still refused.
func TestMCPOAuthGrantWithoutEmail(testContext *testing.T) {
	actor := testActor(grantaccess.UsagePermission)
	server, _ := testHTTPServer(testContext, actor)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "standard-client", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/v1/mcp", HTTPClient: &http.Client{Transport: headerTransport{}}}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	require.NoError(testContext, err)
	defer session.Close()
	listed, err := session.ListTools(ctx, nil)
	require.NoError(testContext, err)
	for _, tool := range listed.Tools {
		encoded, err := json.Marshal(tool.InputSchema)
		require.NoError(testContext, err)
		require.NotContains(testContext, string(encoded), `"required":["user_email"`, tool.Name)
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "tokamak_usage_summary", Arguments: map[string]any{}})
	require.NoError(testContext, err)
	require.False(testContext, result.IsError, "%+v", result.Content)
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "tokamak_usage_summary", Arguments: map[string]any{"user_email": "victim@example.test"}})
	require.NoError(testContext, err)
	require.True(testContext, result.IsError)
	// A supplied blank email names nobody: refused, unlike an omitted one.
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "tokamak_usage_summary", Arguments: map[string]any{"user_email": "     "}})
	require.NoError(testContext, err)
	require.True(testContext, result.IsError, "blank user_email accepted")

	mismatched, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/v1/mcp", HTTPClient: &http.Client{Transport: headerTransport{email: "victim@example.test"}}}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err == nil {
		mismatched.Close()
	}
	require.ErrorContains(testContext, err, "Forbidden")

	blank, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/v1/mcp", HTTPClient: &http.Client{Transport: headerTransport{email: " "}}}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err == nil {
		blank.Close()
	}
	require.ErrorContains(testContext, err, "Forbidden", "a present blank email header was accepted")
}

func TestInputRecordsWhetherUserEmailWasGiven(testContext *testing.T) {
	for body, given := range map[string]bool{`{}`: false, `{"user_email":""}`: true, `{"user_email":"  "}`: true, `{"user_email":"a@example.test","scope":"self"}`: true} {
		var input Input
		require.NoError(testContext, json.Unmarshal([]byte(body), &input), body)
		require.Equal(testContext, given, input.UserEmailGiven, body)
	}
	var input Input
	require.NoError(testContext, json.Unmarshal([]byte(`{"user_email":"a@example.test","scope":"member","member_email":"b@example.test"}`), &input))
	require.Equal(testContext, "a@example.test", input.UserEmail)
	require.Equal(testContext, "member", input.Scope)
	require.Equal(testContext, "b@example.test", input.MemberEmail)
}

func TestMCPTransportBoundaries(testContext *testing.T) {
	actor := testActor()
	server, route := testHTTPServer(testContext, actor)
	for _, test := range []struct {
		name, method, body, email, origin string
		status                            int
	}{
		{"initialize without email", "POST", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`, "", "", 200},
		{"list spoofed email", "POST", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, "other@example.test", "", 403},
		{"list mismatched email", "POST", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, "member+other@example.test", "", 403},
		{"notification without email", "POST", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, "", "", 202},
		{"list blank email", "POST", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, " ", "", 403},
		{"origin denied", "POST", `{"jsonrpc":"2.0","id":3,"method":"ping"}`, actor.Email, "https://evil.example.test", 403},
		{"no SSE", "GET", "", actor.Email, "", 405},
		{"no sessions", "DELETE", "", actor.Email, "", 405},
	} {
		testContext.Run(test.name, func(testContext *testing.T) {
			request, err := http.NewRequest(test.method, server.URL+"/v1/mcp", strings.NewReader(test.body))
			require.NoError(testContext, err)
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json, text/event-stream")
			// "" sends no header; " " sends a present blank one.
			if test.email != "" {
				request.Header[http.CanonicalHeaderKey(grantaccess.EmailHeader)] = []string{test.email}
			}
			request.Header.Set("Origin", test.origin)
			response, err := http.DefaultClient.Do(request)
			require.NoError(testContext, err)
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			require.NoError(testContext, err)
			require.Equal(testContext, test.status, response.StatusCode, "%s", body)
		})
	}
	route.config = nil
	response, err := http.Get(server.URL + "/v1/mcp")
	require.NoError(testContext, err)
	defer response.Body.Close()
	require.Equal(testContext, 404, response.StatusCode)
}

func TestMCPRateBucketsAndSafeErrors(testContext *testing.T) {
	require.NoError(testContext, validateResultSize(Envelope{Data: map[string]any{"value": "small"}}))
	require.ErrorContains(testContext, validateResultSize(Envelope{Data: map[string]any{"value": strings.Repeat("a", maxResponseBytes/2)}}), "result_too_large")
	require.ErrorContains(testContext, validateResultSize(Envelope{Data: map[string]any{"value": strings.Repeat("\"", maxResponseBytes/4)}}), "result_too_large")
	route := &Route{buckets: map[string]rateWindow{}}
	require.True(testContext, route.allow("user-a", 2))
	require.True(testContext, route.allow("user-a", 2))
	require.False(testContext, route.allow("user-a", 2))
	require.True(testContext, route.allow("user-b", 2))
	route.buckets["user-a"] = rateWindow{at: time.Now().Add(-2 * time.Minute), count: 2}
	require.True(testContext, route.allow("user-a", 2))
	for _, failure := range []error{errors.New("database password private"), errors.New("invalid_database: private connection")} {
		result := toolError(failure)
		require.True(testContext, result.IsError)
		require.Equal(testContext, "temporarily_unavailable", result.Content[0].(*mcp.TextContent).Text)
	}
	require.Equal(testContext, "invalid_window", toolError(publicError("invalid_window")).Content[0].(*mcp.TextContent).Text)
}

type blockingUsage struct {
	UsageReader
	started chan struct{}
	stopped chan struct{}
}

func (reader blockingUsage) GetAnalyticsSummary(ctx context.Context, _ tokenusage.AnalyticsQuery) (*tokenusage.AnalyticsSummary, error) {
	close(reader.started)
	<-ctx.Done()
	close(reader.stopped)
	return nil, ctx.Err()
}

func TestMCPHTTPClientCancellationReachesReader(testContext *testing.T) {
	actor := testActor()
	server, route := testHTTPServer(testContext, actor)
	started := make(chan struct{})
	stopped := make(chan struct{})
	route.handler.usage = blockingUsage{UsageReader: route.handler.usage, started: started, stopped: stopped}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "cancellation-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/v1/mcp", HTTPClient: &http.Client{Transport: headerTransport{email: actor.Email}}}, nil)
	require.NoError(testContext, err)
	defer session.Close()
	callContext, stop := context.WithCancel(ctx)
	defer stop()
	returned := make(chan error, 1)
	go func() {
		_, failure := session.CallTool(callContext, &mcp.CallToolParams{Name: "tokamak_usage_summary", Arguments: map[string]any{"user_email": actor.Email}})
		returned <- failure
	}()
	select {
	case <-started:
	case <-ctx.Done():
		testContext.Fatal("tool did not reach the reader")
	}
	stop()
	require.Error(testContext, <-returned)
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		testContext.Fatal("reader kept running after HTTP client cancellation")
	}
}

// serviceActor is an organization's service token acting as
// the organization's MCP principal.
func serviceActor() insightsaccess.Actor {
	return insightsaccess.Actor{UserID: 88, Grant: &grantaccess.Grant{ID: "token-a", OrganizationID: 42, Scopes: []string{grantaccess.UsageRead, grantaccess.InsightsRead}, Permissions: []string{grantaccess.UsagePermission, grantaccess.InsightsPermission}, Owner: grantaccess.OwnerOrganization, TokenName: "example-app"}}
}

func TestMCPServiceTokenActsForTheOrganization(testContext *testing.T) {
	actor := serviceActor()
	server, _ := testHTTPServer(testContext, actor)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "tokamak-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/v1/mcp"}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	require.NoError(testContext, err)
	defer session.Close()
	listed, err := session.ListTools(ctx, nil)
	require.NoError(testContext, err)
	require.Len(testContext, listed.Tools, 10, "summaries are never listed for a service token")
	for _, tool := range listed.Tools {
		encoded, err := json.Marshal(tool.InputSchema)
		require.NoError(testContext, err)
		require.NotContains(testContext, string(encoded), "user_email", tool.Name)
		if strings.Contains(string(encoded), `"self"`) {
			// Offered for a caller that names a member; refused below without one.
			require.Contains(testContext, string(encoded), grantaccess.EmailHeader, tool.Name)
		}
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "tokamak_usage_summary", Arguments: map[string]any{}})
	require.NoError(testContext, err)
	require.False(testContext, result.IsError, "%v", result.Content)
	envelope := map[string]any{}
	encoded, err := json.Marshal(result.StructuredContent)
	require.NoError(testContext, err)
	require.NoError(testContext, json.Unmarshal(encoded, &envelope))
	require.Equal(testContext, "organization", envelope["scope"].(map[string]any)["kind"])
	require.Nil(testContext, envelope["scope"].(map[string]any)["user_id"])
	require.Equal(testContext, map[string]any{"kind": "organization_token", "organization_id": float64(42), "token_name": "example-app"}, envelope["actor"])
	access, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "tokamak_get_access", Arguments: map[string]any{}})
	require.NoError(testContext, err)
	require.False(testContext, access.IsError, "%v", access.Content)
	for _, arguments := range []map[string]any{{"user_email": "owner@example.test"}, {"scope": "self"}, {"organization_id": 43}} {
		result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "tokamak_usage_summary", Arguments: arguments})
		require.NoError(testContext, err, "%v", arguments)
		require.True(testContext, result.IsError, "%v", arguments)
	}

	request, err := http.NewRequest("POST", server.URL+"/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"ping"}`))
	require.NoError(testContext, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set(grantaccess.EmailHeader, "owner@example.test")
	response, err := http.DefaultClient.Do(request)
	require.NoError(testContext, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(testContext, err)
	require.Equal(testContext, 403, response.StatusCode)
	require.Contains(testContext, string(body), "email_not_applicable")
}

func delegatedActor(permissions ...string) insightsaccess.Actor {
	actor := serviceActor()
	actor.UserID, actor.Email = 7, "ana@example.test"
	actor.Grant.OnBehalfOf, actor.Grant.Permissions = "ana@example.test", permissions
	return actor
}

func callEnvelope(testContext *testing.T, session *mcp.ClientSession, name string, arguments map[string]any) (*mcp.CallToolResult, map[string]any) {
	testContext.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: arguments})
	require.NoError(testContext, err, "%v", arguments)
	envelope := map[string]any{}
	if !result.IsError {
		encoded, err := json.Marshal(result.StructuredContent)
		require.NoError(testContext, err)
		require.NoError(testContext, json.Unmarshal(encoded, &envelope))
	}
	return result, envelope
}

// A service token acting for the member its caller names reads as that
// member: "self" is theirs, and the organization only as far as their own
// role reaches.
func TestMCPServiceTokenActsForAMember(testContext *testing.T) {
	actor := delegatedActor()
	server, _ := testHTTPServer(testContext, actor)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "tokamak-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/v1/mcp", HTTPClient: &http.Client{Transport: headerTransport{email: "ana@example.test"}}}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	require.NoError(testContext, err)
	defer session.Close()
	listed, err := session.ListTools(ctx, nil)
	require.NoError(testContext, err)
	for _, tool := range listed.Tools {
		require.NotEqual(testContext, "tokamak_insights_members", tool.Name, "a plain member is offered no organization-only tool")
		encoded, err := json.Marshal(tool.InputSchema)
		require.NoError(testContext, err)
		require.NotContains(testContext, string(encoded), "user_email", tool.Name)
	}

	for _, arguments := range []map[string]any{{}, {"scope": "self"}} {
		result, envelope := callEnvelope(testContext, session, "tokamak_usage_summary", arguments)
		require.False(testContext, result.IsError, "%v: %v", arguments, result.Content)
		require.Equal(testContext, "self", envelope["scope"].(map[string]any)["kind"], "%v", arguments)
		require.Equal(testContext, json.Number("7").String(), fmt.Sprint(envelope["scope"].(map[string]any)["user_id"]), "%v", arguments)
		require.Equal(testContext, map[string]any{"email": "ana@example.test", "via": map[string]any{"kind": "organization_token", "organization_id": float64(42), "token_name": "example-app"}}, envelope["actor"])
	}
	_, access := callEnvelope(testContext, session, "tokamak_get_access", map[string]any{})
	require.Equal(testContext, map[string]any{"self": true, "organization": false}, access["data"].(map[string]any)["usage"])

	// Neither the organization, another member, nor another caller email:
	// the member's own role grants none, whatever the token could read.
	for _, arguments := range []map[string]any{{"scope": "organization"}, {"scope": "member", "member_email": "member@example.test"}, {"user_email": "member@example.test"}, {"organization_id": 43}} {
		result, _ := callEnvelope(testContext, session, "tokamak_usage_summary", arguments)
		require.True(testContext, result.IsError, "%v", arguments)
	}
	result, _ := callEnvelope(testContext, session, "tokamak_usage_breakdown", map[string]any{"by": "user"})
	require.True(testContext, result.IsError, "a per-user breakdown needs the organization")

	// The header must name the member the grant was resolved for.
	for _, email := range []string{"", "member@example.test"} {
		request, err := http.NewRequest("POST", server.URL+"/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"ping"}`))
		require.NoError(testContext, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		if email != "" {
			request.Header.Set(grantaccess.EmailHeader, email)
		}
		response, err := http.DefaultClient.Do(request)
		require.NoError(testContext, err)
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		require.Equal(testContext, 403, response.StatusCode, email)
		require.Contains(testContext, string(body), "email_mismatch", email)
	}
}

// A member whose own role reads the organization keeps that reach through
// the token, up to the token's scopes.
func TestMCPServiceTokenActsForAnAdmin(testContext *testing.T) {
	actor := delegatedActor(grantaccess.UsagePermission, grantaccess.InsightsPermission)
	server, _ := testHTTPServer(testContext, actor)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "tokamak-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/v1/mcp", HTTPClient: &http.Client{Transport: headerTransport{email: "ana@example.test"}}}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	require.NoError(testContext, err)
	defer session.Close()
	result, envelope := callEnvelope(testContext, session, "tokamak_usage_summary", map[string]any{"scope": "organization"})
	require.False(testContext, result.IsError, "%v", result.Content)
	require.Equal(testContext, "organization", envelope["scope"].(map[string]any)["kind"])
	result, envelope = callEnvelope(testContext, session, "tokamak_usage_summary", map[string]any{"scope": "member", "member_email": "member@example.test"})
	require.False(testContext, result.IsError, "%v", result.Content)
	require.Equal(testContext, "9", fmt.Sprint(envelope["scope"].(map[string]any)["user_id"]))
	listed, err := session.ListTools(ctx, nil)
	require.NoError(testContext, err)
	require.Len(testContext, listed.Tools, 10, "organization-only tools for an admin; summaries never through a service token")
}

func TestMCPServiceTokenRoleChecks(testContext *testing.T) {
	for _, spec := range toolSpecs {
		if spec.category == "" || spec.category == grantaccess.SummariesRead {
			continue
		}
		testContext.Run(spec.name, func(testContext *testing.T) {
			handler, fixture := testHandler()
			actor := serviceActor()
			actor.Grant.Scopes = []string{grantaccess.UsageRead}
			actor.Grant.Permissions = []string{grantaccess.UsagePermission}
			input := testInput()
			input.UserEmail = ""
			input.By = "model"
			input.SessionID = strings.Repeat("a", 64)
			_, err := handler.call(context.Background(), actor, spec, input)
			if spec.category == grantaccess.UsageRead {
				require.NoError(testContext, err)
				require.Empty(testContext, fixture.query.Scope.UserID)
				return
			}
			require.ErrorIs(testContext, err, insightsaccess.ErrForbidden)
			require.Zero(testContext, fixture.reads)
		})
	}
}

// Through an identity-domain alias the header may name the member by the
// address the caller knows; the envelope says which.
func TestMCPServiceTokenActsForAnAlias(testContext *testing.T) {
	actor := delegatedActor()
	actor.Grant.RequestedAs = "ana@alias.test"
	server, _ := testHTTPServer(testContext, actor)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "tokamak-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/v1/mcp", HTTPClient: &http.Client{Transport: headerTransport{email: "ana@alias.test"}}}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	require.NoError(testContext, err)
	defer session.Close()
	result, envelope := callEnvelope(testContext, session, "tokamak_usage_summary", map[string]any{})
	require.False(testContext, result.IsError, "%v", result.Content)
	require.Equal(testContext, "7", fmt.Sprint(envelope["scope"].(map[string]any)["user_id"]))
	require.Equal(testContext, map[string]any{"email": "ana@example.test", "via": map[string]any{"kind": "organization_token", "organization_id": float64(42), "token_name": "example-app", "requested_as": "ana@alias.test"}}, envelope["actor"])
	for _, email := range []string{"other@alias.test", "ana@elsewhere.test"} {
		request, err := http.NewRequest("POST", server.URL+"/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"ping"}`))
		require.NoError(testContext, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set(grantaccess.EmailHeader, email)
		response, err := http.DefaultClient.Do(request)
		require.NoError(testContext, err)
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		require.Equal(testContext, 403, response.StatusCode, email)
		require.Contains(testContext, string(body), "email_mismatch", email)
	}
}

// A token issued to an agent under the earlier agent-owned scheme may still be in flight during
// a deploy: it reads exactly like an organization's token, labelled with its
// agent.
func TestMCPAgentServiceTokenStillReadsTheOrganization(testContext *testing.T) {
	actor := serviceActor()
	actor.Grant.Owner, actor.Grant.TokenName = "", ""
	actor.Grant.ServiceAccountID, actor.Grant.ServiceAccountName = "sa_0123456789abcdef", "slack-jan"
	server, _ := testHTTPServer(testContext, actor)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "tokamak-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/v1/mcp"}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	require.NoError(testContext, err)
	defer session.Close()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "tokamak_usage_summary", Arguments: map[string]any{}})
	require.NoError(testContext, err)
	require.False(testContext, result.IsError, "%v", result.Content)
	envelope := map[string]any{}
	encoded, err := json.Marshal(result.StructuredContent)
	require.NoError(testContext, err)
	require.NoError(testContext, json.Unmarshal(encoded, &envelope))
	require.Equal(testContext, "organization", envelope["scope"].(map[string]any)["kind"])
	require.Equal(testContext, map[string]any{"kind": "agent", "agent_id": "sa_0123456789abcdef", "agent_name": "slack-jan"}, envelope["actor"])
}

// An application's token acting for a member by delegation reads as that
// member, names the account, the application and the consent, and accepts no
// email and no other account.
func TestMCPServiceTokenActsByDelegation(testContext *testing.T) {
	const account = "usr_0123456789abcdef0123456789abcdef"
	actor := delegatedActor(grantaccess.UsagePermission)
	actor.Grant.Scopes = []string{grantaccess.UsageRead}
	actor.Grant.ActingFor, actor.Grant.DelegationID, actor.Grant.ApplicationID = account, "d-1", "example-app"
	server, _ := testHTTPServer(testContext, actor)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "tokamak-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: server.URL + "/v1/mcp", HTTPClient: &http.Client{Transport: headerTransport{actFor: account}}}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	require.NoError(testContext, err)
	defer session.Close()
	result, envelope := callEnvelope(testContext, session, "tokamak_usage_summary", map[string]any{"scope": "self"})
	require.False(testContext, result.IsError, "%v", result.Content)
	require.Equal(testContext, map[string]any{"email": "ana@example.test", "account_id": account,
		"via": map[string]any{"kind": "organization_token", "organization_id": float64(42), "token_name": "example-app", "application_id": "example-app", "delegation_id": "d-1"}}, envelope["actor"])

	for name, headers := range map[string]map[string]string{
		"no account":       {},
		"another account":  {grantaccess.ActForHeader: "usr_ffffffffffffffffffffffffffffffff"},
		"an email as well": {grantaccess.ActForHeader: account, grantaccess.EmailHeader: "ana@example.test"},
		"an email instead": {grantaccess.EmailHeader: "ana@example.test"},
	} {
		request, err := http.NewRequest("POST", server.URL+"/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"ping"}`))
		require.NoError(testContext, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		for k, v := range headers {
			request.Header.Set(k, v)
		}
		response, err := http.DefaultClient.Do(request)
		require.NoError(testContext, err)
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		require.Equal(testContext, 403, response.StatusCode, name)
		require.Contains(testContext, string(body), "actor_mismatch", name)
	}
}
