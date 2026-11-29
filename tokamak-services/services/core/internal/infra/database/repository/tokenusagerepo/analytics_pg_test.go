package tokenusagerepo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database"
)

func analyticsTestDB(test testing.TB) *gorm.DB {
	test.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		test.Skip("TOKAMAK_CORE_TEST_DB_DSN not set; requires a disposable PostgreSQL database")
	}
	parsed, err := url.Parse(dsn)
	require.NoError(test, err)
	schema := "analytics_test_" + uuid.New().String()[:8]
	parameters := parsed.Query()
	parameters.Set("search_path", schema)
	parsed.RawQuery = parameters.Encode()
	db, err := database.Connect(database.Config{DatabaseURL: parsed.String(), MaxIdle: 2, MaxOpen: 4, LogLevel: gormlogger.Silent})
	require.NoError(test, err)
	require.NoError(test, database.AutoMigrate(db, schema))
	test.Cleanup(func() {
		require.NoError(test, db.Exec(`DROP SCHEMA "`+schema+`" CASCADE`).Error)
		connection, err := db.DB()
		require.NoError(test, err)
		require.NoError(test, connection.Close())
	})
	return db
}

func TestAnalyticsExactEdgesAndCostPostgres(test *testing.T) {
	db := analyticsTestDB(test)
	repository := &TokenUsageGormRepository{db: db}
	ctx := context.Background()
	start := time.Date(2026, 10, 1, 13, 25, 40, 0, time.UTC)
	organization, otherOrganization, team := int64(910001), int64(910002), int64(91000101)
	key, agent := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "codex"
	revision := 1
	require.NoError(test, db.Exec(`INSERT INTO organizations(id, public_id, name, slug) VALUES (910001,'org_test','Test','test'),(910002,'org_other','Other','other')`).Error)
	require.NoError(test, db.Exec(`INSERT INTO users(id,issuer,subject,email,auth_provider) VALUES (920001,'test','person','person@example.invalid','jwt'), (920002,'test','agent','agent@example.invalid','service_account')`).Error)
	price := decimal.RequireFromString("0.000000000123")
	var usages []*tokenusage.TokenUsage
	for index := range 90 {
		identity := fmt.Sprintf("exact-%d", index)
		row := &tokenusage.TokenUsage{UserID: "920001", OrganizationID: &organization, TeamID: &team, APIKeyID: &key,
			Model: fmt.Sprintf("model-%02d", index%60), Provider: "synthetic", Source: "proxy", RequestID: &identity,
			CostBasis: "committed_charge", EstimatedCostUSD: price, ProviderCostUSD: &price,
			PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3, CreatedAt: start.Add(time.Duration(index-1) * time.Minute)}
		if index%3 == 0 {
			row.OrganizationID, row.TeamID, row.APIKeyID, row.ProviderCostUSD = nil, nil, nil, nil
			row.CostBasis = "unknown"
		}
		if index%7 == 0 {
			row.OrganizationID = &otherOrganization
		}
		if index%5 == 0 {
			row.UserID, row.AgentID = "920002", &agent
			row.AgentType, row.AgentRevision = &agent, &revision
			row.CostBasis = "catalog_estimate"
		}
		switch index % 4 {
		case 0:
			row.Tags = pq.StringArray{"exp-42", "task:a"}
		case 1:
			row.Tags = pq.StringArray{"exp-42"}
		}
		usages = append(usages, row)
	}
	inserted, err := repository.CreateBatchWithRollups(ctx, usages)
	require.NoError(test, err)
	require.EqualValues(test, len(usages), inserted)
	inserted, err = repository.CreateBatchWithRollups(ctx, usages)
	require.NoError(test, err)
	require.Zero(test, inserted)
	orgScope, zeroScope, teamScope := uint(organization), uint(0), uint(team)
	scopes := []tokenusage.AnalyticsScope{
		{}, {OrganizationID: &orgScope}, {OrganizationID: &zeroScope}, {TeamID: &teamScope}, {TeamIDs: []uint{teamScope}},
		{APIKeyID: key}, {APIKeyID: tokenusage.KeyFilterUnattributed}, {UserID: "920001"}, {AgentID: agent},
		{Model: "model-03"}, {Provider: "synthetic"}, {Provider: "absent"},
		{Tag: "exp-42"}, {Tag: "task:a"}, {Tag: tokenusage.UnattributedBreakdownKey}, {Tag: "absent"},
		{OrganizationID: &orgScope, Tag: "exp-42", AgentID: agent},
	}
	windows := [][2]time.Time{
		{start, start.Add(70 * time.Minute)},
		{start, start.Add(2 * time.Minute)},
		{start.Add(20 * time.Second), start.Add(70*time.Minute + 20*time.Second)},
		{start, start.Add(70*time.Minute + 20*time.Second)},
		{start.Add(20 * time.Second), start.Add(70 * time.Minute)},
		{start.Add(24 * time.Hour), start.Add(25 * time.Hour)},
	}
	for _, window := range windows {
		for _, scope := range scopes {
			query := tokenusage.AnalyticsQuery{Scope: scope, StartDate: window[0], EndDate: window[1]}
			actual, err := repository.GetAnalyticsTotals(ctx, query)
			require.NoError(test, err)
			var expected tokenusage.AnalyticsTotals
			raw := db.Table("token_usage").Where("created_at >= ? AND created_at < ?", query.StartDate, query.EndDate)
			raw = applyRawScope(raw, scope)
			require.NoError(test, raw.Select(`COUNT(*) AS request_count, COALESCE(SUM(prompt_tokens),0) AS total_prompt_tokens,
 COALESCE(SUM(completion_tokens),0) AS total_completion_tokens, COALESCE(SUM(total_tokens),0) AS total_tokens,
 COALESCE(SUM(estimated_cost_usd),0) AS estimated_cost_usd,
 COUNT(DISTINCT user_id) FILTER (WHERE user_id = '920001') AS active_users,
 COUNT(DISTINCT user_id) FILTER (WHERE user_id = '920002') AS active_agents,
 COUNT(DISTINCT api_key_id) AS active_keys, COUNT(DISTINCT model) AS active_models`).Scan(&expected).Error)
			assertAnalyticsJSON(test, expected, actual)
			for _, grain := range []tokenusage.ActivityGranularity{tokenusage.Activity5Min, tokenusage.ActivityHour, tokenusage.ActivityDay} {
				points, err := repository.GetActivityPoints(ctx, tokenusage.ActivityFilter{UserID: scope.UserID, OrganizationID: scope.OrganizationID,
					TeamID: scope.TeamID, TeamIDs: scope.TeamIDs, APIKeyID: scope.APIKeyID, AgentID: scope.AgentID, Tag: scope.Tag, Model: scope.Model, Provider: scope.Provider,
					StartDate: query.StartDate, EndDate: query.EndDate, Granularity: grain})
				require.NoError(test, err)
				var reference []tokenusage.ActivityPoint
				bucket := rawBucketExpr(grain)
				rawSeries := applyRawScope(db.Table("token_usage").Where("created_at >= ? AND created_at < ?", query.StartDate, query.EndDate), scope)
				require.NoError(test, rawSeries.Select(bucket+` AS bucket_time, COUNT(*) AS request_count,
 SUM(prompt_tokens) AS total_prompt_tokens, SUM(completion_tokens) AS total_completion_tokens,
 SUM(total_tokens) AS total_tokens, SUM(estimated_cost_usd) AS estimated_cost_usd`).Group(bucket).Order("bucket_time").Scan(&reference).Error)
				assertAnalyticsJSON(test, reference, points)
			}
			cost, err := repository.GetAnalyticsCostToServe(ctx, query)
			require.NoError(test, err)
			referenceCost, err := repository.baselineCostToServe(ctx, query)
			require.NoError(test, err)
			assertAnalyticsJSON(test, referenceCost, cost)
		}
	}
	query := tokenusage.AnalyticsQuery{StartDate: start.Add(-time.Hour), EndDate: start.Add(2 * time.Hour)}
	cost, err := repository.GetAnalyticsCostToServe(ctx, query)
	require.NoError(test, err)
	require.EqualValues(test, 60, cost.ModelCount)
	require.Len(test, cost.ByModel, 50)
}

func assertAnalyticsJSON(test testing.TB, expected, actual interface{}) {
	test.Helper()
	expectedJSON, err := json.Marshal(expected)
	require.NoError(test, err)
	actualJSON, err := json.Marshal(actual)
	require.NoError(test, err)
	require.JSONEq(test, string(expectedJSON), string(actualJSON))
}

// TestAnalyticsTagFilterPostgres pins the tag filter against hand-counted
// fixtures rather than applyRawScope, which the exhaustive test above uses as
// its reference and which carries the same predicate.
func TestAnalyticsTagFilterPostgres(test *testing.T) {
	db := analyticsTestDB(test)
	repository := &TokenUsageGormRepository{db: db}
	ctx := context.Background()
	require.NoError(test, db.Exec(`INSERT INTO organizations(id, public_id, name, slug) VALUES (930001,'org_tags','Tags','tags'),(930002,'org_tags_other','Other','tags-other')`).Error)
	organization, other := int64(930001), int64(930002)
	// A day-aligned window reads the rollups when unfiltered, so a tag filter
	// must switch it to the fact table; the 13:25:40 rows straddle a
	// five-minute edge as well.
	day := time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)
	at := day.Add(13*time.Hour + 25*time.Minute + 40*time.Second)
	price := decimal.RequireFromString("0.01")
	fixtures := []struct {
		org  int64
		tags pq.StringArray
		err  bool
	}{
		{organization, pq.StringArray{"exp-42", "task:a"}, false},
		{organization, pq.StringArray{"exp-42"}, true},
		{organization, nil, false},
		{organization, pq.StringArray{"exp-41"}, false},
		// Another organization's exp-42 must never leak into this scope.
		{other, pq.StringArray{"exp-42"}, false},
	}
	var usages []*tokenusage.TokenUsage
	for index, fixture := range fixtures {
		identity := fmt.Sprintf("tag-%d", index)
		org := fixture.org
		row := &tokenusage.TokenUsage{UserID: "940001", OrganizationID: &org, Model: "model-a", Provider: "synthetic", Source: "proxy",
			RequestID: &identity, CostBasis: "catalog_estimate", EstimatedCostUSD: price, PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15,
			Tags: fixture.tags, CreatedAt: at.Add(time.Duration(index) * time.Minute)}
		if fixture.err {
			class := "upstream_error"
			row.ErrorClass = &class
		}
		usages = append(usages, row)
	}
	inserted, err := repository.CreateBatchWithRollups(ctx, usages)
	require.NoError(test, err)
	require.EqualValues(test, len(usages), inserted)

	orgScope := uint(organization)
	windows := [][2]time.Time{{day, day.Add(24 * time.Hour)}, {at.Add(30 * time.Second), at.Add(time.Hour)}}
	expected := []struct {
		tag      string
		requests int64
		inLate   int64 // inside the second window, which starts after the first row
	}{
		{"exp-42", 2, 1}, {"task:a", 1, 0}, {"exp-41", 1, 1}, {tokenusage.UnattributedBreakdownKey, 1, 1}, {"absent", 0, 0},
	}
	for wi, window := range windows {
		for _, want := range expected {
			count := want.requests
			if wi == 1 {
				count = want.inLate
			}
			query := tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: &orgScope, Tag: want.tag}, StartDate: window[0], EndDate: window[1]}
			totals, err := repository.GetAnalyticsTotals(ctx, query)
			require.NoError(test, err)
			require.Equal(test, count, totals.RequestCount, "totals tag=%s window=%d", want.tag, wi)
			require.True(test, price.Mul(decimal.NewFromInt(count)).Equal(totals.EstimatedCostUSD), "cost tag=%s window=%d: %s", want.tag, wi, totals.EstimatedCostUSD)

			points, err := repository.GetActivityPoints(ctx, tokenusage.ActivityFilter{OrganizationID: &orgScope, Tag: want.tag,
				StartDate: window[0], EndDate: window[1], Granularity: tokenusage.ActivityHour})
			require.NoError(test, err)
			var seriesTotal int64
			for _, point := range points {
				seriesTotal += point.RequestCount
			}
			require.Equal(test, count, seriesTotal, "series tag=%s window=%d", want.tag, wi)

			listed, err := repository.ListUserRequests(ctx, tokenusage.RequestFilter{OrganizationID: &orgScope, Tag: want.tag,
				StartDate: window[0], EndDate: window[1], Limit: 50})
			require.NoError(test, err)
			require.Len(test, listed, int(count), "requests tag=%s window=%d", want.tag, wi)
			for _, row := range listed {
				switch want.tag {
				case tokenusage.UnattributedBreakdownKey:
					require.Empty(test, row.Tags)
				default:
					require.Contains(test, []string(row.Tags), want.tag)
				}
			}

			reliability, err := repository.GetAnalyticsReliability(ctx, query)
			require.NoError(test, err)
			require.Equal(test, count, reliability.RequestCount, "reliability tag=%s window=%d", want.tag, wi)
		}
	}

	// by=tag under a tag filter lists the tags the matching requests carry:
	// the filtered tag at 100% and its co-occurring tags.
	query := tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: &orgScope, Tag: "exp-42"}, StartDate: day, EndDate: day.Add(24 * time.Hour)}
	rows, total, err := repository.GetAnalyticsBreakdown(ctx, query, tokenusage.BreakdownTag, tokenusage.BreakdownSortRequests, 10, 0)
	require.NoError(test, err)
	require.EqualValues(test, 2, total)
	got := map[string]int64{}
	for _, row := range rows {
		got[row.Key] = row.RequestCount
	}
	require.Equal(test, map[string]int64{"exp-42": 2, "task:a": 1}, got)

	// A tag filter combines with a rollup dimension breakdown (model) by
	// reading the fact-table projection.
	rows, _, err = repository.GetAnalyticsBreakdown(ctx, query, tokenusage.BreakdownModel, tokenusage.BreakdownSortRequests, 10, 0)
	require.NoError(test, err)
	require.Len(test, rows, 1)
	require.EqualValues(test, 2, rows[0].RequestCount)

	series, err := repository.GetAnalyticsGroupedSeries(ctx, query, tokenusage.ActivityHour, tokenusage.BreakdownModel, 5)
	require.NoError(test, err)
	var grouped int64
	for _, point := range series {
		grouped += point.RequestCount
	}
	require.EqualValues(test, 2, grouped)
}
