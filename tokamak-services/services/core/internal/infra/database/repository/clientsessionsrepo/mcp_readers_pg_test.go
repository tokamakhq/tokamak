package clientsessionsrepo

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/insightsaccess"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database/repository/insightsaccessrepo"
)

func TestMCPBoundedMembersAndLookupPostgres(testContext *testing.T) {
	db := sessionsTestDB(testContext)
	require.NoError(testContext, db.Exec(`INSERT INTO organizations(id,public_id,name,slug) VALUES (901,'org_mcp_one','One','mcp-one'),(902,'org_mcp_two','Two','mcp-two')`).Error)
	require.NoError(testContext, db.Exec(`INSERT INTO users(id,issuer,subject,email,name,auth_provider) VALUES
 (911,'synthetic','mcp-one','one@example.test','One','local'),
 (912,'synthetic','mcp-two','two@example.test','Two','local'),
 (913,'synthetic','mcp-foreign','foreign@example.test','Foreign','local'),
 (914,'synthetic','mcp-agent','agent@example.test','Agent','service_account')`).Error)
	require.NoError(testContext, db.Exec(`INSERT INTO organization_members(public_id,organization_id,user_id,role) VALUES('mem_mcp_one',901,911,'owner'),('mem_mcp_two',901,912,'member'),('mem_mcp_foreign',902,913,'owner'),('mem_mcp_agent',901,914,'member')`).Error)
	end := time.Now().UTC().Truncate(time.Second)
	require.NoError(testContext, db.Exec(`INSERT INTO client_sessions(id,organization_id,user_id,client_name,session_id,started_at,last_seen_at,prompts,active_seconds,metered_cost_usd,reported_cost_usd)
 SELECT repeat(md5(user_id::text),2),organization_id,user_id,'codex-cli','same-client-session',?::timestamptz,?::timestamptz,prompts,active_seconds,0.012345678901,0.1
 FROM (VALUES (901,911,4,200),(901,912,2,100),(902,913,100,5000),(901,914,100,5000)) AS fixture(organization_id,user_id,prompts,active_seconds)`, end.Add(-time.Hour), end.Add(-time.Minute)).Error)
	org := uint(901)
	query := tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: &org}, StartDate: end.Add(-24 * time.Hour), EndDate: end}
	service := clientsessions.NewService(NewRepository(db))
	first, err := service.MemberPage(context.Background(), query, "active", 0, 1, 0)
	require.NoError(testContext, err)
	require.Len(testContext, first.Members, 1)
	require.EqualValues(testContext, 911, first.Members[0].UserID)
	require.NotNil(testContext, first.NextOffset)
	require.Equal(testContext, "0.01234568", first.Members[0].MeteredCostUSD.String())
	second, err := service.MemberPage(context.Background(), query, "active", 0, 1, *first.NextOffset)
	require.NoError(testContext, err)
	require.Len(testContext, second.Members, 1)
	require.EqualValues(testContext, 912, second.Members[0].UserID)
	require.Nil(testContext, second.NextOffset)
	query.Scope.UserID = "912"
	self, err := service.MemberPage(context.Background(), query, "cost", 0, 25, 0)
	require.NoError(testContext, err)
	require.Len(testContext, self.Members, 1)
	require.EqualValues(testContext, 912, self.Members[0].UserID)
	encoded, err := json.Marshal(self)
	require.NoError(testContext, err)
	for _, excluded := range []string{"working_on", "themes", "foreign@example.test", "agent@example.test", "one@example.test"} {
		require.NotContains(testContext, string(encoded), excluded)
	}
	query.Scope.OrganizationID = nil
	_, err = service.MemberPage(context.Background(), query, "active", 0, 25, 0)
	require.ErrorIs(testContext, err, clientsessions.ErrFilter)
	lookup := insightsaccessrepo.NewRepository(db)
	member, err := lookup.MemberByEmail(context.Background(), 901, "two@example.test")
	require.NoError(testContext, err)
	require.EqualValues(testContext, 912, member)
	for _, email := range []string{"foreign@example.test", "agent@example.test", "missing@example.test"} {
		_, err = lookup.MemberByEmail(context.Background(), 901, email)
		require.ErrorIs(testContext, err, insightsaccess.ErrNotFound)
	}
	require.NoError(testContext, db.Exec(`UPDATE organizations SET archived_at=NOW() WHERE id=901`).Error)
	_, err = lookup.MemberByEmail(context.Background(), 901, "two@example.test")
	require.ErrorIs(testContext, err, insightsaccess.ErrNotFound)
}
