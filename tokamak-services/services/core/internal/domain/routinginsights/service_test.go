package routinginsights

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/tokenusage"
)

type fakeRepo struct {
	snap Snapshot
	g    Granularity
	err  error
}

func (f *fakeRepo) RoutingSnapshot(_ context.Context, _ tokenusage.AnalyticsQuery, g Granularity, _ Options) (Snapshot, error) {
	f.g = g
	return f.snap, f.err
}

func window(days int) tokenusage.AnalyticsQuery {
	end := time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC)
	return tokenusage.AnalyticsQuery{StartDate: end.AddDate(0, 0, -days), EndDate: end}
}

func usd(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func TestReport_RefusesAWindowTheFactTableCannotServe(t *testing.T) {
	_, err := NewService(&fakeRepo{}).Report(context.Background(), window(120), GranularityDay, Options{})
	require.ErrorIs(t, err, ErrWindow)
}

func TestReport_DefaultsTheGranularityToTheWindow(t *testing.T) {
	require.Equal(t, GranularityHour, DefaultGranularity(window(3).StartDate, window(3).EndDate))
	require.Equal(t, GranularityDay, DefaultGranularity(window(4).StartDate, window(4).EndDate))
	repo := &fakeRepo{}
	_, err := NewService(repo).Report(context.Background(), window(30), "", Options{})
	require.NoError(t, err)
	require.Equal(t, GranularityDay, repo.g)
}

func TestReport_DerivesSavingsSharesAndRates(t *testing.T) {
	repo := &fakeRepo{snap: Snapshot{
		AllRequests: 10,
		Totals: Metrics{Requests: 4, SpendUSD: usd("0.40"), BaselineRequests: 3, BaselineSpendUSD: usd("0.30"),
			BaselineCostUSD: usd("1.20"), Errors: 1, Truncated: 2, Cached: 1, Escalated: 1, Fallbacks: 2},
		Classifier: ClassifierMetrics{Calls: 3, InputTokens: 1500},
		ByTier: []TierRow{
			{Tier: "frontier", Rank: 2, Metrics: Metrics{Requests: 1}},
			{Tier: "fast", Rank: 0, Metrics: Metrics{Requests: 3, SpendUSD: usd("0.30"), BaselineSpendUSD: usd("0.30"), BaselineCostUSD: usd("1.20")}},
		},
		Reasons:     []Count{{Key: "classified", Requests: 1}, {Key: "classifier_failed", Requests: 3}},
		Confidence:  []ConfidenceBucket{{Lower: 0.9, Requests: 3}, {Lower: 0.4, Requests: 1}},
		Classifiers: []ClassifierRow{{Classifier: "jev/jev-latest", Calls: 3, InputTokens: 1500}},
	}}
	svc := NewService(repo)
	svc.price = func(model string) (tokenusage.ModelPrice, bool) {
		if model != "jev/jev-latest" {
			return tokenusage.ModelPrice{}, false
		}
		return tokenusage.ModelPrice{PromptPrice: usd("0.000000042")}, true
	}
	rep, err := svc.Report(context.Background(), window(7), GranularityDay, Options{})
	require.NoError(t, err)

	tot := rep.Totals
	require.InDelta(t, 0.4, *tot.RoutedShare, 1e-9)
	require.Equal(t, "0.9", tot.SavingsUSD.String(), "baseline 1.20 − the 0.30 those same requests cost")
	require.InDelta(t, 0.75, *tot.SavingsPct, 1e-9)
	require.Equal(t, "0.1", tot.CostPerRequest.String())
	require.InDelta(t, 0.25, *tot.ErrorRate, 1e-9)
	require.InDelta(t, 0.5, *tot.TruncationRate, 1e-9)
	require.InDelta(t, 0.5, *tot.Classifier.FallbackRate, 1e-9)
	require.InDelta(t, 0.25, *tot.Classifier.CachedShare, 1e-9)
	require.InDelta(t, 0.25, *tot.Classifier.EscalatedShare, 1e-9)
	require.Equal(t, "0.000063", tot.Classifier.CostUSD.String(), "1500 tokens at 42 µUSD per 1K")

	require.Equal(t, "fast", rep.ByTier[0].Tier, "cheapest first")
	require.InDelta(t, 0.75, *rep.ByTier[0].Share, 1e-9)
	require.Equal(t, "classifier_failed", rep.Reasons[0].Key, "most frequent first")
	require.InDelta(t, 0.75, *rep.Reasons[0].Share, 1e-9)
	require.Len(t, rep.Confidence, 10)
	require.Equal(t, int64(1), rep.Confidence[4].Requests)
	require.Equal(t, int64(3), rep.Confidence[9].Requests)
	require.NotNil(t, rep.Series, "empty lists are [], not null")
	require.NotNil(t, rep.Rejections)
}

func TestReport_AnUnpricedClassifierMakesItsCostUnknown(t *testing.T) {
	repo := &fakeRepo{snap: Snapshot{Classifiers: []ClassifierRow{{Classifier: "jev/unpriced", Calls: 1, InputTokens: 500}}}}
	svc := NewService(repo)
	svc.price = func(string) (tokenusage.ModelPrice, bool) { return tokenusage.ModelPrice{}, false }
	rep, err := svc.Report(context.Background(), window(7), GranularityDay, Options{})
	require.NoError(t, err)
	require.Nil(t, rep.Totals.Classifier.CostUSD, "unknown, not understated")
	require.Nil(t, rep.Totals.RoutedShare, "no traffic: no share")
	require.Nil(t, rep.Totals.SavingsPct)
}

func TestReport_FoldsModelsPastTheCapIntoARemainder(t *testing.T) {
	var models []ModelRow
	for i := 0; i < maxModels+3; i++ {
		models = append(models, ModelRow{Model: fmt.Sprintf("m/%02d", i), Metrics: Metrics{Requests: int64(100 - i), SpendUSD: usd("1")}})
	}
	repo := &fakeRepo{snap: Snapshot{Totals: Metrics{Requests: 5000}, ByModel: models}}
	rep, err := NewService(repo).Report(context.Background(), window(7), GranularityDay, Options{})
	require.NoError(t, err)
	require.Len(t, rep.ByModel, maxModels)
	require.Equal(t, "m/00", rep.ByModel[0].Model)
	require.NotNil(t, rep.ModelRemainder)
	require.Equal(t, int64(100-25+100-26+100-27), rep.ModelRemainder.Requests)
	require.Equal(t, "3", rep.ModelRemainder.SpendUSD.String())
}

func TestReport_AttributesCorrectionsToThePreviousRoute(t *testing.T) {
	fast, frontier := 0, 2
	events := make([]CorrectionEvent, MaxRecentCorrections+3)
	repo := &fakeRepo{snap: Snapshot{
		Totals:   Metrics{Requests: 50},
		Sessions: SessionMetrics{FollowUps: 20, Corrections: 5, Remembered: 16, Escalated: 3, Sticky: 10},
		ByPreviousTier: []CorrectionRow{
			{Tier: "frontier", Rank: &frontier, FollowUps: 6, Corrections: 1},
			{Tier: "retired", FollowUps: 2},
			{Tier: "fast", Rank: &fast, FollowUps: 8, Corrections: 4},
		},
		ByPreviousModel: []CorrectionRow{
			{Model: "acme/large", FollowUps: 6, Corrections: 1},
			{Model: "acme/small", FollowUps: 8, Corrections: 4},
		},
		RecentCorrections: events,
	}}
	rep, err := NewService(repo).Report(context.Background(), window(7), GranularityDay, Options{RecentCorrections: true})
	require.NoError(t, err)
	s := rep.Totals.Sessions
	require.InDelta(t, 0.25, *s.CorrectionRate, 1e-9)
	require.InDelta(t, 0.2, *s.StickyShare, 1e-9, "sticky requests are a share of every routed request")

	require.Equal(t, []string{"fast", "frontier", "retired"}, []string{rep.ByPreviousTier[0].Tier, rep.ByPreviousTier[1].Tier, rep.ByPreviousTier[2].Tier},
		"cheapest tier first; a tier no longer ranked last")
	require.InDelta(t, 0.5, *rep.ByPreviousTier[0].CorrectionRate, 1e-9)
	require.InDelta(t, 0.0, *rep.ByPreviousTier[2].CorrectionRate, 1e-9)
	require.Equal(t, "acme/small", rep.ByPreviousModel[0].Model, "busiest previous model first")
	require.Len(t, rep.RecentCorrections, MaxRecentCorrections)

	// Nothing to divide by: no rate rather than zero.
	repo.snap = Snapshot{}
	rep, err = NewService(repo).Report(context.Background(), window(7), GranularityDay, Options{})
	require.NoError(t, err)
	require.Nil(t, rep.Totals.Sessions.CorrectionRate)
	require.NotNil(t, rep.ByPreviousTier)
	require.Nil(t, rep.RecentCorrections, "not asked for: absent, not empty")
}
