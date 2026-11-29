package toolinsights

import (
	"context"
	"errors"
	"github.com/shopspring/decimal"
	"testing"
	"time"
	"tokamak/core/internal/domain/tokenusage"
)

type fixture struct {
	q             tokenusage.AnalyticsQuery
	activityCalls int
}

func (f *fixture) Inference(_ context.Context, q tokenusage.AnalyticsQuery) (Row, []Row, error) {
	f.q = q
	return Row{Requests: 4, ActiveOwners: 2, Tokens: 100, UsageCostUSD: decimal.RequireFromString("0.123456789012")}, []Row{{Client: "claude-code", Requests: 3, ActiveOwners: 2, Tokens: 75, UsageCostUSD: decimal.RequireFromString("0.1"), KnownStatus: 2, Failed: 1}, {Client: "unknown", Requests: 1, ActiveOwners: 1, Tokens: 25}}, nil
}
func (f *fixture) Activity(context.Context, tokenusage.AnalyticsQuery) ([]Activity, error) {
	f.activityCalls++
	return []Activity{{Client: "claude-code", ReportedToolExecutions: 8}}, nil
}
func TestReportDenominatorsAndNonbillingActivity(t *testing.T) {
	f := &fixture{}
	end := time.Now().Add(-time.Hour)
	q := tokenusage.AnalyticsQuery{StartDate: end.Add(-time.Hour), EndDate: end}
	report, err := NewService(f).Report(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if *report.AttributionCoverage != .75 || *report.Tools[0].RequestShare != .75 || *report.Tools[0].OwnerAdoption != 1 || *report.Tools[0].ErrorRate != .5 {
		t.Fatalf("incorrect denominators: %+v", report)
	}
	if report.Tools[1].ErrorRate != nil {
		t.Fatal("unknown status presented as zero failures")
	}
	if !report.Totals.UsageCostUSD.Equal(decimal.RequireFromString("0.123456789012")) || report.Totals.Requests != 4 {
		t.Fatal("client executions changed inference/money totals")
	}
	if report.Tools[0].RequestsPerMinute != .05 {
		t.Fatal("rate denominator is not elapsed minutes")
	}
	q.Scope.Provider = "provider-a"
	report, err = NewService(f).Report(context.Background(), q)
	if err != nil || report.TelemetryAvailable || f.activityCalls != 1 {
		t.Fatal("provider attribution invented")
	}
	// Client telemetry carries no request tags either.
	q.Scope.Provider, q.Scope.Tag = "", "exp-42"
	report, err = NewService(f).Report(context.Background(), q)
	if err != nil || report.TelemetryAvailable || f.activityCalls != 1 {
		t.Fatal("tag attribution invented for client activity")
	}
}
func TestWindowAndEmptyRatios(t *testing.T) {
	f := &fixture{}
	s := NewService(f)
	now := time.Now()
	for _, q := range []tokenusage.AnalyticsQuery{{StartDate: now.Add(time.Hour), EndDate: now.Add(2 * time.Hour)}, {StartDate: now.Add(-93 * 24 * time.Hour), EndDate: now}} {
		if _, err := s.Report(context.Background(), q); !errors.Is(err, ErrWindow) {
			t.Fatal("invalid window accepted")
		}
	}
	row := Row{}
	Enrich(&row, Row{}, 60)
	if row.RequestShare != nil || row.ErrorRate != nil || row.CostPerRequest != nil || row.CostShare != nil {
		t.Fatal("missing denominator became zero")
	}
}

func TestReportWithheldActivityDoesNotQueryTelemetry(t *testing.T) {
	fixture := &fixture{}
	end := time.Now().Add(-time.Minute)
	query := tokenusage.AnalyticsQuery{StartDate: end.Add(-time.Hour), EndDate: end}
	result, err := NewService(fixture).ReportWithActivity(context.Background(), query, false)
	if err != nil {
		t.Fatal(err)
	}
	if fixture.activityCalls != 0 || result.TelemetryAvailable || len(result.Activity) != 0 || result.Totals.Requests != 4 {
		t.Fatalf("activity consent bypass: %+v", result)
	}
}

type overlapFixture struct {
	fixture
	activityStarted chan struct{}
	inferenceErr    error
	activityErr     error
	activityCtxDone chan struct{}
}

func (f *overlapFixture) Inference(ctx context.Context, q tokenusage.AnalyticsQuery) (Row, []Row, error) {
	select {
	case <-f.activityStarted:
	case <-time.After(5 * time.Second):
		return Row{}, nil, errors.New("activity did not start while inference was running")
	}
	if f.inferenceErr != nil {
		return Row{}, nil, f.inferenceErr
	}
	return f.fixture.Inference(ctx, q)
}

func (f *overlapFixture) Activity(ctx context.Context, q tokenusage.AnalyticsQuery) ([]Activity, error) {
	close(f.activityStarted)
	if f.inferenceErr != nil {
		<-ctx.Done()
		close(f.activityCtxDone)
		return nil, ctx.Err()
	}
	if f.activityErr != nil {
		return nil, f.activityErr
	}
	return f.fixture.Activity(ctx, q)
}

func TestReportOverlapsActivityWithInference(t *testing.T) {
	end := time.Now().Add(-time.Minute)
	query := tokenusage.AnalyticsQuery{StartDate: end.Add(-time.Hour), EndDate: end}
	overlap := &overlapFixture{activityStarted: make(chan struct{})}
	report, err := NewService(overlap).Report(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	if !report.TelemetryAvailable || len(report.Activity) != 1 || report.Activity[0].ReportedToolExecutions != 8 || report.Totals.Requests != 4 {
		t.Fatalf("overlapped report changed: %+v", report)
	}

	inferenceFailure := errors.New("inference unavailable")
	failing := &overlapFixture{activityStarted: make(chan struct{}), activityCtxDone: make(chan struct{}), inferenceErr: inferenceFailure}
	if _, err := NewService(failing).Report(context.Background(), query); !errors.Is(err, inferenceFailure) {
		t.Fatalf("inference error not returned first: %v", err)
	}
	select {
	case <-failing.activityCtxDone:
	case <-time.After(5 * time.Second):
		t.Fatal("inference failure did not cancel the activity read")
	}

	activityFailure := errors.New("activity unavailable")
	activityFailing := &overlapFixture{activityStarted: make(chan struct{}), activityErr: activityFailure}
	if _, err := NewService(activityFailing).Report(context.Background(), query); !errors.Is(err, activityFailure) {
		t.Fatalf("activity error lost: %v", err)
	}
}
