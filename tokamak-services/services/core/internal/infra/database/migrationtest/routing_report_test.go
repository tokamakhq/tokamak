package migrationtest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/routinginsights"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
)

// TestRoutingReport_ReadsTheRoutingRecord runs the routing report's
// GROUPING SETS scan against real rows written through the batch path, the
// way the router's decisions reach token_usage.
func TestRoutingReport_ReadsTheRoutingRecord(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	usage := tokenusagerepo.NewTokenUsageGormRepository(gdb)

	now := time.Now().UTC().Truncate(time.Second)
	org, other := int64(42), int64(43)
	status := func(v int16) *int16 { return &v }
	ms := func(v int) *int { return &v }
	text := func(v string) *string { return &v }
	row := func(at time.Duration, orgID *int64, model string, cost string, route string, mut func(*tokenusage.TokenUsage)) *tokenusage.TokenUsage {
		u := &tokenusage.TokenUsage{
			UserID: "7", Model: model, Provider: "mock", OrganizationID: orgID,
			PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110, EstimatedCostUSD: decimal.RequireFromString(cost),
			Source: "proxy", Status: status(200), DurationMS: ms(100), CreatedAt: now.Add(-at),
		}
		if route != "" {
			doc := `{"policy_version":"request-quote-v1","model_route":` + route + `}`
			u.RoutingDecision = &doc
		}
		if mut != nil {
			mut(u)
		}
		return u
	}
	rows := []*tokenusage.TokenUsage{
		row(5*time.Hour, &org, "mock/small", "0.01", `{"requested":"tokamak/auto","model":"mock/small","tier":"fast","tier_rank":0,"reason":"classified",
			"confidence":0.95,"classifier":"jev/jev-latest","classifier_input_tokens":500,"classifier_latency_ms":300,
			"policy_scope":"platform","policy_version":3,"baseline_model":"mock/large","baseline_cost_usd":"0.10",
			"task":"chat","task_confidence":0.97,"task_applied":true}`, nil),
		row(4*time.Hour, &org, "mock/small", "0.02", `{"requested":"tokamak/auto","model":"mock/small","tier":"fast","tier_rank":0,"reason":"classified",
			"confidence":0.95,"cached":true,"classifier":"jev/jev-latest","policy_scope":"platform","policy_version":3,
			"baseline_model":"mock/large","baseline_cost_usd":"0.20","task":"chat","task_confidence":0.97,"task_applied":true}`,
			func(u *tokenusage.TokenUsage) { u.FinishReason = text("length") }),
		row(3*time.Hour, &org, "mock/medium", "0.10", `{"requested":"tokamak/auto","model":"mock/medium","tier":"balanced","tier_rank":1,
			"classified_tier":"fast","reason":"low_confidence_escalated","confidence":0.42,"classifier":"jev/jev-latest",
			"classifier_input_tokens":480,"classifier_latency_ms":350,"policy_scope":"platform","policy_version":3,
			"baseline_model":"mock/large","baseline_cost_usd":"0.30","task":"coding","task_confidence":0.31}`, func(u *tokenusage.TokenUsage) {
			u.Status, u.ErrorClass = status(502), text("upstream_error")
		}),
		row(2*time.Hour, &org, "mock/large", "0.40", `{"requested":"tokamak/auto","model":"mock/large","tier":"frontier","tier_rank":2,
			"reason":"classifier_failed","classifier":"jev/jev-latest","classifier_error":"timeout","policy_scope":"platform","policy_version":3,
			"rejected":[{"model":"mock/large-a","tier":"frontier","reason":"unavailable"}],
			"baseline_model":"mock/large","baseline_cost_usd":"0.40"}`, nil),
		// No baseline cost (the baseline had no catalog price): outside the
		// savings, inside everything else. A later policy revision.
		row(1*time.Hour, &org, "mock/large", "0.50", `{"requested":"tokamak/auto","model":"mock/large","tier":"frontier","tier_rank":2,
			"reason":"classified","confidence":1,"classifier":"jev/jev-latest","classifier_input_tokens":520,"classifier_latency_ms":280,
			"policy_scope":"platform","policy_version":4,"rejected":[{"model":"mock/small","tier":"fast","reason":"access_policy"},
			{"model":"mock/large-a","tier":"frontier","reason":"unavailable"}],"baseline_model":"mock/large",
			"task":"architecture","task_confidence":0.9,"task_applied":true,"picked_by":"strength"}`, nil),
		// Not auto-routed: counted in the traffic the routed share is of.
		row(1*time.Hour, &org, "acme/direct", "0.05", "", nil),
		// Another organization: outside the scope.
		row(1*time.Hour, &other, "mock/small", "9.00", `{"requested":"tokamak/auto","model":"mock/small","tier":"fast","tier_rank":0,
			"reason":"classified","confidence":0.9,"policy_scope":"platform","policy_version":3}`, nil),
	}
	inserted, err := usage.CreateBatchWithRollups(context.Background(), rows)
	require.NoError(t, err)
	require.Equal(t, int64(len(rows)), inserted)

	orgID := uint(42)
	q := tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: &orgID}, StartDate: now.Add(-24 * time.Hour), EndDate: now.Add(time.Hour)}
	svc := routinginsights.NewService(tokenusagerepo.NewRoutingInsightsRepository(gdb))
	rep, err := svc.Report(context.Background(), q, routinginsights.GranularityHour, routinginsights.Options{})
	require.NoError(t, err)

	tot := rep.Totals
	require.Equal(t, int64(6), tot.AllRequests)
	require.Equal(t, int64(5), tot.Requests)
	require.InDelta(t, 5.0/6, *tot.RoutedShare, 1e-9)
	require.Equal(t, "1.03", tot.SpendUSD.String())
	require.Equal(t, int64(4), tot.BaselineRequests)
	require.Equal(t, "0.53", tot.BaselineSpendUSD.String())
	require.Equal(t, "1", tot.BaselineCostUSD.String())
	require.Equal(t, "0.47", tot.SavingsUSD.String())
	require.InDelta(t, 0.47, *tot.SavingsPct, 1e-9)
	require.Equal(t, int64(1), tot.Errors)
	require.Equal(t, int64(1), tot.Truncated)
	require.Equal(t, int64(1), tot.Cached)
	require.Equal(t, int64(1), tot.Escalated)
	require.Equal(t, int64(1), tot.Fallbacks)
	require.Equal(t, int64(3), tot.Classifier.Calls, "cached and failed decisions made no priced call")
	require.Equal(t, int64(1500), tot.Classifier.InputTokens)
	require.InDelta(t, 300, *tot.Classifier.P50MS, 1e-9)
	require.InDelta(t, 0.2, *tot.Classifier.FallbackRate, 1e-9)
	require.Nil(t, tot.Classifier.CostUSD, "the classifier has no catalog price in this database")

	require.Len(t, rep.ByTier, 3)
	require.Equal(t, []string{"fast", "balanced", "frontier"}, []string{rep.ByTier[0].Tier, rep.ByTier[1].Tier, rep.ByTier[2].Tier}, "cheapest first, by rank")
	require.Equal(t, int64(2), rep.ByTier[0].Requests)
	require.Equal(t, "0.27", rep.ByTier[0].SavingsUSD.String(), "0.30 baseline − 0.03 spent")
	require.InDelta(t, 0.5, *rep.ByTier[0].TruncationRate, 1e-9)
	require.InDelta(t, 1, *rep.ByTier[1].ErrorRate, 1e-9)

	require.Equal(t, []string{"mock/large", "mock/small", "mock/medium"},
		[]string{rep.ByModel[0].Model, rep.ByModel[1].Model, rep.ByModel[2].Model}, "most requests first")
	reasons := map[string]int64{}
	for _, r := range rep.Reasons {
		reasons[r.Key] = r.Requests
	}
	require.Equal(t, map[string]int64{"classified": 3, "low_confidence_escalated": 1, "classifier_failed": 1}, reasons)

	require.Len(t, rep.Confidence, 10)
	require.Equal(t, int64(1), rep.Confidence[4].Requests, "0.42")
	require.Equal(t, int64(3), rep.Confidence[9].Requests, "0.95, 0.95 and 1.0 — the top bucket is closed")

	require.Equal(t, routinginsights.Rejection{Model: "mock/large-a", Tier: "frontier", Reason: "unavailable", Requests: 2}, rep.Rejections[0])
	require.Len(t, rep.Rejections, 2)

	require.Len(t, rep.Policies, 2)
	require.Equal(t, 3, rep.Policies[0].Version)
	require.Equal(t, int64(4), rep.Policies[0].Requests)
	require.Equal(t, 4, rep.Policies[1].Version)

	require.Len(t, rep.Classifiers, 1)
	require.Equal(t, "jev/jev-latest", rep.Classifiers[0].Classifier)

	var perBucket int64
	for _, p := range rep.Series {
		perBucket += p.Requests
		require.Equal(t, 0, p.Bucket.Minute(), "hour buckets")
	}
	require.Equal(t, int64(5), perBucket)

	// The kind of work, and why a model other than the tier's first served.
	require.Equal(t, int64(3), tot.TaskApplied)
	tasks := map[string]int64{}
	for _, r := range rep.ByTask {
		tasks[r.Task] = r.Requests
	}
	require.Equal(t, map[string]int64{"chat": 2, "coding": 1, "architecture": 1, "": 1}, tasks, "the failed classification has no kind")
	require.Equal(t, "chat", rep.ByTask[0].Task, "busiest kind first")
	require.Equal(t, routinginsights.TaskModelRow{Task: "chat", Model: "mock/small"}.Task, rep.TaskModels[0].Task)
	require.Equal(t, "mock/small", rep.TaskModels[0].Model)
	require.InDelta(t, 1, *rep.TaskModels[0].Share, 1e-9, "the share is of the kind's own requests")
	picked := map[string]int64{}
	for _, r := range rep.PickedBy {
		picked[r.Key] = r.Requests
	}
	require.Equal(t, map[string]int64{"": 4, "strength": 1}, picked)

	// The request listing narrows by the same record.
	list := tokenusage.NewService(usage)
	for filter, want := range map[tokenusage.RouteFilter]int{
		{Routed: true}:                5,
		{Tier: "fast"}:                2,
		{Reason: "classifier_failed"}: 1,
		{Tier: "fast", Reason: "low_confidence_escalated"}: 0,
		{}: 6,
	} {
		got, _, err := list.ListAnalyticsRequests(context.Background(), q, tokenusage.RequestsAll, filter, 50, time.Time{}, 0)
		require.NoError(t, err)
		require.Len(t, got, want, "%+v", filter)
	}
	fast, _, err := list.ListAnalyticsRequests(context.Background(), q, tokenusage.RequestsAll, tokenusage.RouteFilter{Tier: "fast"}, 50, time.Time{}, 0)
	require.NoError(t, err)
	require.NotNil(t, fast[0].ModelRoute)
	require.Equal(t, "mock/large", fast[0].ModelRoute.BaselineModel)
	require.Equal(t, "0.2", fast[0].ModelRoute.BaselineCostUSD.String())
}

// TestRoutingReport_SessionsAndCorrections reads the phase-3 fields of the
// routing record: follow-ups and their corrections attributed to the route
// before them, stickiness, and the corrected follow-ups one by one.
func TestRoutingReport_SessionsAndCorrections(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: h.DB}), &gorm.Config{})
	require.NoError(t, err)
	usage := tokenusagerepo.NewTokenUsageGormRepository(gdb)

	now := time.Now().UTC().Truncate(time.Second)
	org := int64(42)
	n := 0
	row := func(at time.Duration, model, route string) *tokenusage.TokenUsage {
		n++
		doc := `{"model_route":` + route + `}`
		rid := fmt.Sprintf("req_session_%d", n)
		status := int16(200)
		return &tokenusage.TokenUsage{
			UserID: "7", Model: model, Provider: "mock", OrganizationID: &org, RequestID: &rid,
			PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110, EstimatedCostUSD: decimal.RequireFromString("0.01"),
			Source: "proxy", Status: &status, CreatedAt: now.Add(-at), RoutingDecision: &doc,
		}
	}
	const base = `"requested":"tokamak/auto","classifier":"jev/jev-latest","policy_scope":"platform","policy_version":5`
	rows := []*tokenusage.TokenUsage{
		// A first turn: no correction question.
		row(6*time.Hour, "mock/small", `{`+base+`,"model":"mock/small","tier":"fast","tier_rank":0,"reason":"classified"}`),
		// "That didn't work" after mock/small: escalated to balanced …
		row(5*time.Hour, "mock/medium", `{`+base+`,"model":"mock/medium","tier":"balanced","tier_rank":1,"reason":"correction_escalated",
			"classified_tier":"fast","correction":true,"correction_probability":0.97,"previous_model":"mock/small","previous_tier":"fast",
			"previous_tier_rank":0,"task":"debugging"}`),
		// … and its tool loop, a cached classification: the same turn, not
		// another correction.
		row(5*time.Hour-time.Minute, "mock/medium", `{`+base+`,"model":"mock/medium","tier":"balanced","tier_rank":1,"reason":"correction_escalated",
			"cached":true,"correction":true,"correction_probability":0.97,"previous_model":"mock/small","previous_tier":"fast","previous_tier_rank":0}`),
		// An accepting follow-up after mock/medium.
		row(4*time.Hour, "mock/medium", `{`+base+`,"model":"mock/medium","tier":"balanced","tier_rank":1,"reason":"classified",
			"correction_probability":0.04,"previous_model":"mock/medium","previous_tier":"balanced","previous_tier_rank":1}`),
		// A cheap follow-up of a long conversation, kept on mock/large.
		row(3*time.Hour, "mock/large", `{`+base+`,"model":"mock/large","tier":"frontier","tier_rank":2,"reason":"classified",
			"classified_tier":"fast","sticky":true,"correction_probability":0.06,"previous_model":"mock/large","previous_tier":"frontier",
			"previous_tier_rank":2}`),
		// A correction whose previous turn this replica did not remember.
		row(2*time.Hour, "mock/small", `{`+base+`,"model":"mock/small","tier":"fast","tier_rank":0,"reason":"classified",
			"correction":true,"correction_probability":0.91}`),
	}
	_, err = usage.CreateBatchWithRollups(context.Background(), rows)
	require.NoError(t, err)

	orgID := uint(42)
	q := tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: &orgID}, StartDate: now.Add(-24 * time.Hour), EndDate: now.Add(time.Hour)}
	svc := routinginsights.NewService(tokenusagerepo.NewRoutingInsightsRepository(gdb))
	rep, err := svc.Report(context.Background(), q, routinginsights.GranularityDay, routinginsights.Options{RecentCorrections: true})
	require.NoError(t, err)

	s := rep.Totals.Sessions
	require.Equal(t, int64(4), s.FollowUps, "turns asked, the tool loop's cached repeat not counted")
	require.Equal(t, int64(2), s.Corrections)
	require.InDelta(t, 0.5, *s.CorrectionRate, 1e-9)
	require.Equal(t, int64(3), s.Remembered)
	require.Equal(t, int64(1), s.Escalated, "each escalated turn once, like the corrections")
	require.Equal(t, int64(1), s.Sticky)

	require.Len(t, rep.ByPreviousTier, 3)
	require.Equal(t, "fast", rep.ByPreviousTier[0].Tier)
	require.Equal(t, 0, *rep.ByPreviousTier[0].Rank)
	require.Equal(t, int64(1), rep.ByPreviousTier[0].Corrections)
	require.InDelta(t, 1, *rep.ByPreviousTier[0].CorrectionRate, 1e-9)
	require.Equal(t, "frontier", rep.ByPreviousTier[2].Tier)
	require.Equal(t, int64(0), rep.ByPreviousTier[2].Corrections)
	models := map[string]int64{}
	for _, r := range rep.ByPreviousModel {
		models[r.Model] = r.Corrections
	}
	require.Equal(t, map[string]int64{"mock/small": 1, "mock/medium": 0, "mock/large": 0}, models)

	require.Len(t, rep.RecentCorrections, 2)
	latest := rep.RecentCorrections[0]
	require.Equal(t, "mock/small", latest.Model)
	require.Empty(t, latest.PreviousModel)
	first := rep.RecentCorrections[1]
	require.Equal(t, "req_session_2", first.RequestID)
	require.Equal(t, "mock/small", first.PreviousModel)
	require.Equal(t, "fast", first.PreviousTier)
	require.Equal(t, "mock/medium", first.Model)
	require.Equal(t, "debugging", first.Task)
	require.True(t, first.Escalated)
	require.InDelta(t, 0.97, *first.Probability, 1e-9)

	rep, err = svc.Report(context.Background(), q, routinginsights.GranularityDay, routinginsights.Options{})
	require.NoError(t, err)
	require.Nil(t, rep.RecentCorrections, "aggregates only where the surface lists no requests")

	// The request detail carries the same record.
	list := tokenusage.NewService(usage)
	got, _, err := list.ListAnalyticsRequests(context.Background(), q, tokenusage.RequestsAll, tokenusage.RouteFilter{Reason: "correction_escalated"}, 50, time.Time{}, 0)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.True(t, got[0].ModelRoute.Correction)
	require.Equal(t, "mock/small", got[0].ModelRoute.PreviousModel)
}
