package tokenusagerepo

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/routinginsights"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/toolinsights"
)

// The routing statement binds the window and the scope once per read of
// token_usage: the scan and the primary-key re-read.
func TestRoutingSnapshotSQLPlaceholders(t *testing.T) {
	for _, scope := range []string{"", " AND r.organization_id = ?", " AND r.organization_id = ? AND r.team_id IN ?"} {
		for _, recent := range []bool{false, true} {
			got := routingSnapshotSQL("day", scope, recent)
			if count, want := strings.Count(got, "?"), 2*(2+strings.Count(scope, "?")); count != want {
				t.Errorf("routing SQL binds %d placeholders for scope %q (recent=%v), want %d", count, scope, recent, want)
			}
		}
	}
	// The two branches together produce each grouping the snapshot files
	// exactly once, over known columns.
	known := map[string]bool{}
	for _, column := range routingGroupColumns {
		known[column] = true
	}
	produced := map[int]int{}
	for _, set := range append(append([][]string{}, routingFullSets...), routingLightSets...) {
		for _, column := range set {
			if !known[column] {
				t.Fatalf("grouping set %v names unknown column %q", set, column)
			}
		}
		produced[groupingMask(set...)]++
	}
	handled := []int{maskTotal, maskTier, maskModel, maskReason, maskConfidence, maskPolicy, maskSeries, maskClassifier,
		maskTask, maskTaskModel, maskPickedBy, maskPrevTier, maskPrevModel}
	if len(produced) != len(handled) {
		t.Fatalf("%d groupings produced, %d handled", len(produced), len(handled))
	}
	for _, mask := range handled {
		if produced[mask] != 1 {
			t.Errorf("grouping mask %b produced %d times", mask, produced[mask])
		}
	}
	if len(routingDimensionTypes) != len(routingGroupColumns) {
		t.Fatalf("%d dimension types for %d grouping columns", len(routingDimensionTypes), len(routingGroupColumns))
	}
}

// TestRoutingSnapshotMatchesLegacyPostgres compares the single-scan routing
// statement with the per-grouping statements it replaced, snapshot for
// snapshot, over records of every shape the report guards against: typed and
// mistyped fields, absent and JSON-null model_route, a model_route that is not
// an object, double-encoded (jsonb string) decisions, rejected lists that are
// not arrays, NULL organizations and other organizations, and sources outside
// the routed share. Confidences are dyadic so the mean is exact in any order.
func TestRoutingSnapshotMatchesLegacyPostgres(test *testing.T) {
	db := analyticsTestDB(test)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	end := seedRoutingOracleFixture(test, db)
	repository := &TokenUsageGormRepository{db: db}

	organization, other, unattributed := uint(910001), uint(910002), uint(0)
	scopes := []tokenusage.AnalyticsScope{
		{OrganizationID: &organization}, {OrganizationID: &other}, {OrganizationID: &unattributed},
		{UserID: "920001"}, {},
	}
	windows := [][2]time.Time{
		{end.Add(-41 * 24 * time.Hour), end},
		{end.Add(-7*24*time.Hour - 3*time.Hour - 17*time.Minute), end.Add(-2 * time.Hour)},
		{end.Add(-90 * 24 * time.Hour), end.Add(-60 * 24 * time.Hour)}, // empty
	}
	compared := 0
	for _, scope := range scopes {
		for _, window := range windows {
			for _, granularity := range []routinginsights.Granularity{routinginsights.GranularityDay, routinginsights.GranularityHour} {
				for _, recent := range []bool{false, true} {
					query := tokenusage.AnalyticsQuery{Scope: scope, StartDate: window[0], EndDate: window[1]}
					opts := routinginsights.Options{RecentCorrections: recent}
					want, err := repository.legacyRoutingSnapshot(ctx, query, granularity, opts)
					require.NoError(test, err)
					got, err := repository.RoutingSnapshot(ctx, query, granularity, opts)
					require.NoError(test, err)
					require.Equal(test, want, got, "scope %+v window %v granularity %s recent %v", scope, window, granularity, recent)
					compared++
				}
			}
		}
	}
	require.Equal(test, len(scopes)*len(windows)*4, compared)

	// The fixture reaches every list, so the comparison above is not of empty
	// reports.
	full, err := repository.RoutingSnapshot(ctx, tokenusage.AnalyticsQuery{Scope: scopes[0], StartDate: windows[0][0], EndDate: windows[0][1]},
		routinginsights.GranularityDay, routinginsights.Options{RecentCorrections: true})
	require.NoError(test, err)
	require.Positive(test, full.Totals.Requests)
	require.Positive(test, full.AllRequests)
	for name, length := range map[string]int{
		"tiers": len(full.ByTier), "models": len(full.ByModel), "reasons": len(full.Reasons), "confidence": len(full.Confidence),
		"policies": len(full.Policies), "series": len(full.Series), "classifiers": len(full.Classifiers), "tasks": len(full.ByTask),
		"task models": len(full.TaskModels), "picked by": len(full.PickedBy), "previous tiers": len(full.ByPreviousTier),
		"previous models": len(full.ByPreviousModel), "rejections": len(full.Rejections), "corrections": len(full.RecentCorrections),
	} {
		require.Greater(test, length, 1, name)
	}
	require.Len(test, full.RecentCorrections, routinginsights.MaxRecentCorrections)

	// The double-encoded and non-object records exist, and stay outside the
	// routed requests exactly as before.
	var shapes struct{ Strings, Nulls, Scalars int64 }
	require.NoError(test, db.Raw(`SELECT COUNT(*) FILTER (WHERE jsonb_typeof(routing_decision) = 'string') AS strings,
 COUNT(*) FILTER (WHERE jsonb_typeof(routing_decision->'model_route') = 'null') AS nulls,
 COUNT(*) FILTER (WHERE jsonb_typeof(routing_decision->'model_route') = 'string') AS scalars FROM token_usage`).Scan(&shapes).Error)
	require.Positive(test, shapes.Strings)
	require.Positive(test, shapes.Nulls)
	require.Positive(test, shapes.Scalars)
}

// seedRoutingOracleFixture writes ~1,100 requests over 41 days through the
// batch writer, then turns some decisions into jsonb strings the way the
// batch writer stored them before its payload fix. Rows stay unsettled.
func seedRoutingOracleFixture(test *testing.T, db *gorm.DB) time.Time {
	test.Helper()
	require.NoError(test, db.Exec(`INSERT INTO organizations(id,public_id,name,slug) VALUES (910001,'org_routing','Routing','routing'),(910002,'org_routing_other','Other','routing-other')`).Error)
	end := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	pick := func(i int, values ...any) any { return values[i%len(values)] }
	var usages []*tokenusage.TokenUsage
	var encoded []string
	for i := range 1100 {
		requestID := fmt.Sprintf("routing-oracle-%d", i)
		organization := new(int64)
		switch {
		case i%13 == 0:
			organization = nil
		case i%5 == 0:
			*organization = 910002
		default:
			*organization = 910001
		}
		row := &tokenusage.TokenUsage{
			UserID: fmt.Sprintf("%d", 920001+i%3), OrganizationID: organization, Provider: "synthetic",
			Model:     pick(i, "mock/small", "mock/medium", "mock/large", "Mock/Large").(string),
			Source:    pick(i/7, "proxy", "proxy", "passthrough", "image", "otlp").(string),
			RequestID: &requestID, CostBasis: "catalog_estimate",
			EstimatedCostUSD: decimal.New(int64(1000+i*37), -9), TotalTokens: 10 + i%97, PromptTokens: 5, CompletionTokens: 5,
			CreatedAt: end.Add(-time.Duration(i)*53*time.Minute - time.Duration(i%17)*time.Second),
		}
		if i%6 != 0 {
			duration := 20 + (i*7919)%4000
			row.DurationMS = &duration
		}
		if i%4 != 0 {
			ttft := 5 + (i*131)%900
			row.TimeToFirstTokenMS = &ttft
		}
		if status := pick(i, int16(200), int16(200), int16(429), int16(502), int16(0)).(int16); status != 0 {
			row.Status = &status
		}
		if i%9 == 0 {
			class := pick(i/9, "upstream_error", "").(string)
			row.ErrorClass = &class
		}
		if i%8 == 0 {
			finish := pick(i/8, "length", "max_tokens", "stop", "max_output_tokens").(string)
			row.FinishReason = &finish
		}
		route := map[string]any{}
		set := func(key string, value any) {
			if value != nil {
				route[key] = value
			}
		}
		set("tier", pick(i, "fast", "balanced", "frontier", "", nil, "fast"))
		set("tier_rank", pick(i/2, 0, 1, 2, "1", nil))
		set("reason", pick(i/3, "classified", "low_confidence_escalated", "classifier_failed", "correction_escalated", "classified", nil))
		set("classifier", pick(i/4, "jev/jev-latest", "jev/other", nil))
		set("task", pick(i/5, "chat", "coding", "", nil, "architecture"))
		set("task_applied", pick(i, true, false, "true", nil))
		set("picked_by", pick(i/6, "strength", "order", nil))
		set("policy_scope", pick(i/7, "platform", "organization", nil))
		set("policy_version", pick(i/8, 3, 4, "3", nil))
		set("confidence", pick(i/2, 0, 0.125, 0.25, 0.5, 0.75, 0.875, 1, "0.5", nil, 0.375))
		set("baseline_cost_usd", pick(i/3, "0.10", 0.25, "abc", "-0.5", "1e3", nil, "2"))
		set("cached", pick(i/4, true, false, false, "true", nil))
		set("classifier_input_tokens", pick(i/5, 500, 0, nil, 480, "12"))
		set("classifier_latency_ms", pick(i/6, 300, 350.5, nil, 280))
		set("correction", pick(i/2, true, false, false, nil, "true"))
		set("correction_probability", pick(i/3, 0.9, 0.1, nil, 0.55))
		set("sticky", pick(i/5, true, false, nil))
		set("previous_model", pick(i/4, "mock/small", "mock/large", "", nil))
		set("previous_tier", pick(i/3, "fast", "frontier", "", nil))
		set("previous_tier_rank", pick(i/7, 0, 2, nil, "2"))
		set("rejected", pick(i/2, []any{map[string]any{"model": "mock/large-a", "tier": "frontier", "reason": "unavailable"}},
			[]any{map[string]any{"model": "mock/small", "tier": "fast", "reason": "access_policy"}, map[string]any{"model": "mock/large-a"}, "x"},
			map[string]any{"model": "not-an-array"}, nil, []any{}))
		var doc string
		switch {
		case i%37 == 0:
			doc = ""
		case i%29 == 0:
			doc = `{"policy_version":"request-quote-v1","model_route":null}`
		case i%31 == 0:
			doc = `{"model_route":"auto"}`
		case i%11 == 0:
			doc = `{"policy_version":"request-quote-v1"}`
		default:
			body, err := json.Marshal(map[string]any{"policy_version": "request-quote-v1", "model_route": route})
			require.NoError(test, err)
			doc = string(body)
			if i%23 == 0 {
				encoded = append(encoded, requestID)
			}
		}
		if doc != "" {
			row.RoutingDecision = &doc
		}
		usages = append(usages, row)
	}
	_, err := (&TokenUsageGormRepository{db: db}).CreateBatchWithRollups(context.Background(), usages)
	require.NoError(test, err)
	require.NoError(test, db.Exec(`UPDATE token_usage SET routing_decision = to_jsonb(routing_decision::text) WHERE request_id IN ?`, encoded).Error)
	require.NoError(test, db.Exec("ANALYZE token_usage").Error)
	return end
}

// TestToolInferenceMatchesLegacyPostgres compares the per-owner fold with the
// statement it replaced over the Tools fixture (every client alias, shared and
// distinct owners and keys, NULL keys, statuses and durations, an excluded
// source, a second organization) for each scope and window, an empty one
// included.
func TestToolInferenceMatchesLegacyPostgres(test *testing.T) {
	db := analyticsTestDB(test)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	end := seedToolInsightsFixture(test, db)
	repository := &TokenUsageGormRepository{db: db}
	organization, other := uint(910001), uint(910002)
	compared := 0
	for _, scope := range []tokenusage.AnalyticsScope{{OrganizationID: &organization}, {OrganizationID: &other}, {UserID: "920003"}, {}} {
		for _, window := range [][2]time.Time{
			{end.Add(-92 * 24 * time.Hour), end},
			{end.Add(-36*time.Hour - 17*time.Second), end.Add(-5 * time.Hour)},
			{end.Add(-30 * 24 * time.Hour), end},
			{end.Add(-200 * 24 * time.Hour), end.Add(-150 * 24 * time.Hour)},
		} {
			query := tokenusage.AnalyticsQuery{Scope: scope, StartDate: window[0], EndDate: window[1]}
			wantTotals, wantRows := legacyToolInference(test, db, query)
			gotTotals, gotRows, err := repository.Inference(ctx, query)
			require.NoError(test, err)
			require.Equal(test, wantTotals, gotTotals, "totals for scope %+v window %v", scope, window)
			require.Equal(test, wantRows, gotRows, "tools for scope %+v window %v", scope, window)
			compared++
		}
	}
	require.Equal(test, 16, compared)
}

func legacyToolInference(test testing.TB, db *gorm.DB, query tokenusage.AnalyticsQuery) (toolinsights.Row, []toolinsights.Row) {
	test.Helper()
	where, args := rawScopeSQL(query.Scope, "r")
	args = append([]interface{}{query.StartDate, query.EndDate}, args...)
	var aggregates []struct {
		toolinsights.Row `gorm:"embedded"`
		IsTotal          int
	}
	require.NoError(test, db.Raw(legacyToolInferenceSQL(where), args...).Scan(&aggregates).Error)
	var totals toolinsights.Row
	var rows []toolinsights.Row
	for _, aggregate := range aggregates {
		if aggregate.IsTotal == 1 {
			totals = aggregate.Row
		} else {
			rows = append(rows, aggregate.Row)
		}
	}
	return totals, rows
}
