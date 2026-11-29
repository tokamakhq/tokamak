package insightsmcp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"tokamak/contract"
	grantaccess "tokamak/contract/insightsaccess"
	"tokamak/core/internal/domain/mcpactivity"
)

type historyFake struct {
	queries []mcpactivity.Query
	records []mcpactivity.Record
}

type recordedHistory struct {
	historyFake
	saved chan mcpactivity.Record
}

func (f *recordedHistory) Append(_ context.Context, record mcpactivity.Record) error {
	f.saved <- record
	return nil
}

func TestMCPRequestPersistsNormalizedMetadata(t *testing.T) {
	actor := testActor(grantaccess.UsagePermission)
	server, route := testHTTPServer(t, actor)
	repo := &recordedHistory{saved: make(chan mcpactivity.Record, 1)}
	route.activity = mcpactivity.NewService(repo)
	request, err := http.NewRequest("POST", server.URL+"/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tokamak_usage_summary","arguments":{"user_email":"`+actor.Email+`"}}}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", "2025-11-25")
	request.Header.Set(grantaccess.EmailHeader, actor.Email)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	select {
	case record := <-repo.saved:
		require.EqualValues(t, 42, record.OrganizationID)
		require.EqualValues(t, actor.UserID, record.ActorID)
		require.Equal(t, "tools/call", record.MCPMethod)
		require.Equal(t, "tokamak_usage_summary", record.Tool)
		require.Equal(t, "success", record.Outcome)
		require.Equal(t, 200, record.HTTPStatus)
	case <-time.After(3 * time.Second):
		t.Fatal("MCP call did not produce history")
	}
}

func (f *historyFake) Append(_ context.Context, record mcpactivity.Record) error {
	f.records = append(f.records, record)
	return nil
}
func (f *historyFake) Cleanup(context.Context, time.Time) error { return nil }
func (f *historyFake) Read(_ context.Context, query mcpactivity.Query) (mcpactivity.Page, error) {
	f.queries = append(f.queries, query)
	return mcpactivity.Page{Records: []mcpactivity.Record{}}, nil
}

func TestActivityAccessPinsOrganizationAndActor(t *testing.T) {
	for _, test := range []struct {
		name         string
		organization bool
		principal    contract.Principal
		permission   string
		scope        contract.ScopeRef
		query        string
		status       int
		actor        int64
	}{
		{"self", false, contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser}, "", contract.ScopeRef{}, "", 200, 7},
		{"org admin", true, contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser}, "org.admin", contract.ScopeRef{Kind: contract.ScopeOrg, ID: 42}, "", 200, 0},
		{"member organization", true, contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser}, "", contract.ScopeRef{}, "", 403, 0},
		{"platform", true, contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser}, "admin.workspace.manage", contract.ScopeRef{Kind: contract.ScopePlatform}, "", 403, 0},
		{"other organization", true, contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser}, "org.admin", contract.ScopeRef{Kind: contract.ScopeOrg, ID: 43}, "", 403, 0},
		{"scope substitution", false, contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser}, "", contract.ScopeRef{}, "?organization_id=43", 409, 0},
		{"actor substitution", false, contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser}, "", contract.ScopeRef{}, "?actor_id=9", 400, 0},
		{"duplicate query", false, contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser}, "", contract.ScopeRef{}, "?hours=24&hours=720", 400, 0},
		{"bad cursor", false, contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser}, "", contract.ScopeRef{}, "?cursor=-1", 400, 0},
		{"MCP token", false, contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalUser, MCPGrant: &grantaccess.Grant{ID: "grant"}}, "", contract.ScopeRef{}, "", 403, 0},
		{"API key", false, contract.Principal{ID: 7, OrgID: 42, Type: contract.PrincipalAPIKey}, "", contract.ScopeRef{}, "", 403, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := &historyFake{}
			route := &Route{activity: mcpactivity.NewService(repo)}
			engine := gin.New()
			engine.GET("/activity", func(c *gin.Context) {
				contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: test.principal, Permission: test.permission, Scope: test.scope})
				route.readActivity(test.organization)(c)
			})
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, httptest.NewRequest("GET", "/activity"+test.query, nil))
			require.Equal(t, test.status, response.Code, response.Body.String())
			if test.status == 200 {
				require.Len(t, repo.queries, 1)
				require.EqualValues(t, 42, repo.queries[0].OrganizationID)
				require.Equal(t, test.actor, repo.queries[0].ActorID)
			} else {
				require.Empty(t, repo.queries)
			}
		})
	}
}
