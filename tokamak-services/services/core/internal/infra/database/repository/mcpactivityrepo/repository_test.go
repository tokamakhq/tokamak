package mcpactivityrepo

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"tokamak/core/internal/domain/mcpactivity"
	"tokamak/core/internal/infra/database"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMCPHistoryPostgresScopePaginationAndRetention(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	schema := "mcp_history_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := database.Connect(database.Config{DatabaseURL: dsn + sep + "search_path=" + schema, MaxIdle: 2, MaxOpen: 4})
	require.NoError(t, err)
	require.NoError(t, database.AutoMigrate(db, schema))
	t.Cleanup(func() {
		db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema))
		raw, _ := db.DB()
		_ = raw.Close()
	})
	require.NoError(t, db.Exec(`INSERT INTO organizations(id,public_id,name,slug) VALUES (901,'org_mcp_history_a','A','mcp-history-a'),(902,'org_mcp_history_b','B','mcp-history-b')`).Error)
	repo := NewRepository(db)
	ctx, now := context.Background(), time.Now().UTC()
	for _, item := range []struct {
		org, actor int64
		age        time.Duration
		outcome    string
	}{
		{901, 7, time.Hour, "success"}, {901, 7, time.Minute, "denied"}, {901, 8, time.Minute, "error"}, {902, 7, time.Minute, "success"}, {901, 7, 31 * 24 * time.Hour, "success"},
	} {
		require.NoError(t, repo.Append(ctx, mcpactivity.Record{OrganizationID: item.org, ActorID: item.actor, CreatedAt: now.Add(-item.age), HTTPMethod: "POST", HTTPStatus: 200, MCPMethod: "tools/call", Tool: "tokamak_usage_summary", Outcome: item.outcome, DurationMS: 20}))
	}
	query := mcpactivity.Query{OrganizationID: 901, ActorID: 7, Since: now.Add(-24 * time.Hour), Limit: 1}
	first, err := repo.Read(ctx, query)
	require.NoError(t, err)
	require.EqualValues(t, 2, first.Summary.Requests)
	require.Len(t, first.Records, 1)
	require.NotEmpty(t, first.NextCursor)
	query.BeforeID = first.Records[0].ID
	second, err := repo.Read(ctx, query)
	require.NoError(t, err)
	require.Len(t, second.Records, 1)
	require.NotEqual(t, first.Records[0].ID, second.Records[0].ID)
	require.Empty(t, second.NextCursor)
	query.ActorID, query.BeforeID, query.Limit = 0, 0, 25
	all, err := repo.Read(ctx, query)
	require.NoError(t, err)
	require.EqualValues(t, 3, all.Summary.Requests)
	require.Len(t, all.Records, 3)
	require.EqualValues(t, 1, all.Summary.Failed)
	query.Outcome = "denied"
	denied, err := repo.Read(ctx, query)
	require.NoError(t, err)
	require.Len(t, denied.Records, 1)
	require.EqualValues(t, 1, denied.Summary.Requests)
	require.NoError(t, repo.Cleanup(ctx, now.Add(-30*24*time.Hour)))
	var count int64
	require.NoError(t, db.Table("mcp_access_history").Count(&count).Error)
	require.EqualValues(t, 4, count)
	require.NoError(t, database.AutoMigrate(db, schema))
}
