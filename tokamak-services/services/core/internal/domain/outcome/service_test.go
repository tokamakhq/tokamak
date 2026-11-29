package outcome

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/tokenusage"
)

type fakeRepo struct {
	upserted   *Outcome
	execCalls  int
	execIDs    []string
	execSince  time.Time
	execUntil  time.Time
	windowCall *[2]time.Time
	attributed Attributed
	aggregate  map[string]Aggregate // keyed by start date
	recent     []Outcome
}

func (f *fakeRepo) Upsert(_ context.Context, o *Outcome) (bool, error) {
	f.upserted = o
	o.ID = 7
	return true, nil
}
func (f *fakeRepo) ListByReporter(context.Context, Actor, ListQuery) ([]Outcome, int64, error) {
	return nil, 0, nil
}
func (f *fakeRepo) AttributeExecutions(_ context.Context, _ int64, ids []string, since, until time.Time) (Attributed, error) {
	f.execCalls++
	f.execIDs, f.execSince, f.execUntil = ids, since, until
	return f.attributed, nil
}
func (f *fakeRepo) AttributeWindow(_ context.Context, _ Actor, start, end time.Time) (Attributed, error) {
	f.windowCall = &[2]time.Time{start, end}
	return f.attributed, nil
}
func (f *fakeRepo) Aggregate(_ context.Context, _ tokenusage.AnalyticsScope, start, _ time.Time) (Aggregate, error) {
	return f.aggregate[start.Format("2006-01-02")], nil
}
func (f *fakeRepo) Recent(context.Context, tokenusage.AnalyticsScope, time.Time, time.Time, int) ([]Outcome, error) {
	return f.recent, nil
}

type fakeSpend struct{ current, previous decimal.Decimal }

func (f fakeSpend) GetAnalyticsSummary(_ context.Context, q tokenusage.AnalyticsQuery) (*tokenusage.AnalyticsSummary, error) {
	ps, pe := tokenusage.PreviousWindow(q.StartDate, q.EndDate)
	return &tokenusage.AnalyticsSummary{
		Period:         tokenusage.Period{StartDate: q.StartDate, EndDate: q.EndDate},
		PreviousPeriod: tokenusage.Period{StartDate: ps, EndDate: pe},
		Current:        tokenusage.AnalyticsTotals{EstimatedCostUSD: f.current, RequestCount: 10},
		Previous:       tokenusage.AnalyticsTotals{EstimatedCostUSD: f.previous, RequestCount: 5},
	}, nil
}

var fixedNow = time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)

func newTestService(repo *fakeRepo) *Service {
	return NewServiceWith(repo, fakeSpend{}, func() time.Time { return fixedNow })
}

func wantValidation(t *testing.T, err error, fragment string) {
	t.Helper()
	var pe *platformerrors.PlatformError
	if !errors.As(err, &pe) || pe.GetErrorType() != platformerrors.ErrorTypeValidation {
		t.Fatalf("want a validation error containing %q, got %v", fragment, err)
	}
	if !strings.Contains(err.Error(), fragment) {
		t.Fatalf("validation message %q does not mention %q", err.Error(), fragment)
	}
}

// TestRecord_ExecutionsAreAttributedInsideTheLookback: the preferred linkage.
// Ids are normalised and deduplicated; the fact-table query is bounded to the
// lookback before occurred_at and a day after; the reporter's identity comes
// from the actor, never the body.
func TestRecord_ExecutionsAreAttributedInsideTheLookback(t *testing.T) {
	repo := &fakeRepo{attributed: Attributed{CostUSD: decimal.RequireFromString("1.25"), Tokens: 4000, Requests: 3}}
	svc := newTestService(repo)
	occurred := fixedNow.Add(-2 * time.Hour)
	rec, err := svc.Record(context.Background(), Actor{OrganizationID: 6, TeamID: 13, UserID: 42, APIKeyID: "f95c13b4-835c-4990-b913-3e3ed0bc5f09"}, Report{
		Kind:         " PR_Merged ",
		Source:       "github_action",
		ExternalID:   "github:acme/router#165",
		Repo:         "acme/router",
		Ref:          "refs/pull/123/merge",
		Title:        "FOCUS export",
		URL:          "https://github.com/acme/router/pull/165",
		Metrics:      map[string]float64{"loc_added": 1200, "loc_deleted": 80},
		ExecutionIDs: []string{"6C2F9B84-5D31-4E70-BF16-83A4C9E07D52", "6c2f9b84-5d31-4e70-bf16-83a4c9e07d52", "0b7d3a15-4e28-49c6-9f03-2d61b8a5e7c4"},
		OccurredAt:   &occurred,
	})
	if err != nil {
		t.Fatal(err)
	}
	o := rec.Outcome
	if !rec.Created || o.ID != 7 {
		t.Errorf("created=%v id=%d", rec.Created, o.ID)
	}
	if o.Kind != "pr_merged" || o.Attribution != AttributionExecutions {
		t.Errorf("kind=%q attribution=%q", o.Kind, o.Attribution)
	}
	if len(repo.execIDs) != 2 || repo.execIDs[0] != "6c2f9b84-5d31-4e70-bf16-83a4c9e07d52" {
		t.Errorf("execution ids not normalised and deduplicated: %v", repo.execIDs)
	}
	if !repo.execSince.Equal(occurred.Add(-ExecutionLookback)) || !repo.execUntil.Equal(occurred.Add(24*time.Hour)) {
		t.Errorf("lookback bounds = [%s, %s)", repo.execSince, repo.execUntil)
	}
	if !o.AttributedCostUSD.Equal(decimal.RequireFromString("1.25")) || o.AttributedTokens != 4000 || o.AttributedRequests != 3 {
		t.Errorf("attribution not copied: %s %d %d", o.AttributedCostUSD, o.AttributedTokens, o.AttributedRequests)
	}
	if o.OrganizationID != 6 || *o.TeamID != 13 || *o.UserID != 42 || *o.APIKeyID != "f95c13b4-835c-4990-b913-3e3ed0bc5f09" {
		t.Errorf("reporter identity must come from the actor: %+v", o)
	}
	if o.Metrics.LinesChanged() != 1280 {
		t.Errorf("lines changed = %v", o.Metrics.LinesChanged())
	}
}

func TestRecord_RunIDsAreCanonicalAndDeduplicated(t *testing.T) {
	repo := &fakeRepo{}
	id := "6c2f9b84-5d31-4e70-bf16-83a4c9e07d52"
	recorded, err := newTestService(repo).Record(context.Background(), Actor{OrganizationID: 6, UserID: 42}, Report{Kind: "task_completed", RunIDs: []string{" " + strings.ToUpper(id) + " ", id}})
	if err != nil {
		t.Fatal(err)
	}
	if len(recorded.Outcome.RunIDs) != 1 || recorded.Outcome.RunIDs[0] != id {
		t.Fatalf("canonical run IDs = %v", recorded.Outcome.RunIDs)
	}
}

func TestRecord_WindowLinkageAndDefaults(t *testing.T) {
	repo := &fakeRepo{}
	svc := newTestService(repo)
	start := fixedNow.Add(-3 * time.Hour)
	rec, err := svc.Record(context.Background(), Actor{OrganizationID: 6, UserID: 42}, Report{
		Kind:   "task_completed",
		Window: &Window{Start: start, End: fixedNow},
	})
	if err != nil {
		t.Fatal(err)
	}
	o := rec.Outcome
	if o.Source != "api" {
		t.Errorf("source must default to api, got %q", o.Source)
	}
	if !o.OccurredAt.Equal(fixedNow) {
		t.Errorf("occurred_at must default to now, got %s", o.OccurredAt)
	}
	if o.Attribution != AttributionWindow || repo.windowCall == nil || !repo.windowCall[0].Equal(start) {
		t.Errorf("window attribution not requested: %q %v", o.Attribution, repo.windowCall)
	}
	if o.APIKeyID != nil || o.TeamID != nil {
		t.Errorf("session reporters carry no key and no team: %+v", o)
	}
	if o.Metrics == nil || len(o.ExecutionIDs) != 0 {
		t.Errorf("metrics must be an empty object and execution_ids an empty array, got %v %v", o.Metrics, o.ExecutionIDs)
	}
}

func TestRecord_NoLinkageCountsButIsUnattributed(t *testing.T) {
	repo := &fakeRepo{attributed: Attributed{CostUSD: decimal.NewFromInt(99)}}
	rec, err := newTestService(repo).Record(context.Background(), Actor{OrganizationID: 6, UserID: 1}, Report{Kind: "deploy"})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Outcome.Attribution != AttributionNone || !rec.Outcome.AttributedCostUSD.IsZero() || repo.execCalls != 0 {
		t.Errorf("no linkage must mean no attribution query and zero cost: %+v", rec.Outcome)
	}
}

func TestRecord_Refusals(t *testing.T) {
	svc := newTestService(&fakeRepo{})
	ctx := context.Background()
	actor := Actor{OrganizationID: 6, UserID: 1}

	_, err := svc.Record(ctx, Actor{UserID: 1}, Report{Kind: "deploy"})
	var pe *platformerrors.PlatformError
	if !errors.As(err, &pe) || pe.GetErrorType() != platformerrors.ErrorTypeForbidden {
		t.Errorf("no organization must be forbidden, got %v", err)
	}

	cases := []struct {
		name     string
		report   Report
		fragment string
	}{
		{"kind shape", Report{Kind: "PR Merged!"}, "kind is required"},
		{"metric key", Report{Kind: "deploy", Metrics: map[string]float64{"LOC": 1}}, "metric"},
		{"bad execution id", Report{Kind: "deploy", ExecutionIDs: []string{"not-a-uuid"}}, "not a UUID"},
		{"both linkages", Report{Kind: "deploy", ExecutionIDs: []string{"6c2f9b84-5d31-4e70-bf16-83a4c9e07d52"}, Window: &Window{Start: fixedNow.Add(-time.Hour), End: fixedNow}}, "not both"},
		{"window too wide", Report{Kind: "deploy", Window: &Window{Start: fixedNow.Add(-40 * 24 * time.Hour), End: fixedNow}}, "at most 31 days"},
		{"window inverted", Report{Kind: "deploy", Window: &Window{Start: fixedNow, End: fixedNow.Add(-time.Hour)}}, "end must be after start"},
		{"url scheme", Report{Kind: "deploy", URL: "javascript:alert(1)"}, "http(s)"},
		{"workload class", Report{Kind: "deploy", WorkloadClass: "Big T"}, "workload_class"},
		{"future", Report{Kind: "deploy", OccurredAt: ptrTime(fixedNow.Add(48 * time.Hour))}, "future"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Record(ctx, actor, tc.report)
			wantValidation(t, err, tc.fragment)
		})
	}

	tooMany := make([]string, MaxExecutionIDs+1)
	for i := range tooMany {
		tooMany[i] = "6c2f9b84-5d31-4e70-bf16-83a4c9e07d52"
	}
	// 501 copies of one id dedupe to one — the cap is on what was sent.
	_, err = svc.Record(ctx, actor, Report{Kind: "deploy", ExecutionIDs: tooMany})
	wantValidation(t, err, "at most 500")
}

func ptrTime(t time.Time) *time.Time { return &t }

// TestValue_RatiosAndOrdering pins the arithmetic the console shows: spend per
// outcome is the window's WHOLE spend over its outcomes, attributed share is
// attributed cost over that spend, cost per KLOC divides by thousands of
// lines, and nothing divides by zero — it reports null instead.
func TestValue_RatiosAndOrdering(t *testing.T) {
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 9, 30, 23, 59, 59, 0, time.UTC)
	repo := &fakeRepo{aggregate: map[string]Aggregate{
		"2026-09-01": {
			Count: 4, Attributed: 3,
			AttributedCostUSD: decimal.RequireFromString("30"), AttributedTokens: 90000, AttributedRequests: 40,
			ByKind: []GroupRow{
				{Key: "deploy", Count: 1, AttributedCostUSD: decimal.Zero},
				{Key: "pr_merged", Count: 3, AttributedCostUSD: decimal.RequireFromString("30"), LinesChanged: 2500},
			},
			ByWorkloadClass: []GroupRow{{Key: "t3", Count: 2, AttributedCostUSD: decimal.RequireFromString("20")}},
			Metrics:         map[string]float64{"loc_added": 2000, "loc_deleted": 500, "tests_added": 12},
		},
	}}
	svc := NewServiceWith(repo, fakeSpend{current: decimal.RequireFromString("100"), previous: decimal.RequireFromString("80")}, nil)
	orgID := uint(6)
	rep, err := svc.Value(context.Background(), tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: &orgID}, StartDate: start, EndDate: end})
	if err != nil {
		t.Fatal(err)
	}
	o := rep.Outcomes
	if o.Count != 4 || o.Attributed != 3 {
		t.Errorf("counts: %+v", o)
	}
	if o.SpendPerOutcome == nil || !o.SpendPerOutcome.Equal(decimal.NewFromInt(25)) {
		t.Errorf("spend per outcome = %v, want 25 (100 / 4)", o.SpendPerOutcome)
	}
	if o.AttributedShare == nil || !o.AttributedShare.Equal(decimal.RequireFromString("0.3")) {
		t.Errorf("attributed share = %v, want 0.3", o.AttributedShare)
	}
	if o.LinesChanged != 2500 || o.SpendPerKLOC == nil || !o.SpendPerKLOC.Equal(decimal.NewFromInt(40)) {
		t.Errorf("lines=%v spend/KLOC=%v, want 2500 and 40", o.LinesChanged, o.SpendPerKLOC)
	}
	if len(rep.ByKind) != 2 || rep.ByKind[0].Key != "pr_merged" {
		t.Fatalf("by_kind must be ordered by attributed cost: %+v", rep.ByKind)
	}
	pr := rep.ByKind[0]
	if pr.CostPerOutcome == nil || !pr.CostPerOutcome.Equal(decimal.NewFromInt(10)) || pr.CostPerKLOC == nil || !pr.CostPerKLOC.Equal(decimal.NewFromInt(12)) {
		t.Errorf("pr_merged ratios: per outcome %v (want 10), per KLOC %v (want 12)", pr.CostPerOutcome, pr.CostPerKLOC)
	}
	if rep.ByKind[1].CostPerOutcome == nil || !rep.ByKind[1].CostPerOutcome.IsZero() || rep.ByKind[1].CostPerKLOC != nil {
		t.Errorf("deploy: zero cost over one outcome is 0; over zero lines is null: %+v", rep.ByKind[1])
	}
	// The previous window had no outcomes: every ratio is null, never zero.
	p := rep.PreviousOutcomes
	if p.Count != 0 || p.SpendPerOutcome != nil || p.SpendPerKLOC != nil || p.AttributedShare == nil || !p.AttributedShare.IsZero() {
		t.Errorf("previous window with no outcomes: %+v", p)
	}
	if rep.Recent == nil || rep.Metrics["tests_added"] != 12 || len(rep.ByWorkloadClass) != 1 {
		t.Errorf("recent must be an array, metrics and workload classes carried: %+v", rep)
	}
}

func TestValue_RefusesModelAndProviderFilters(t *testing.T) {
	svc := NewServiceWith(&fakeRepo{}, fakeSpend{}, nil)
	_, err := svc.Value(context.Background(), tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{Model: "gpt-x"}})
	wantValidation(t, err, "model or provider")
}

func TestValue_RefusesTagFilter(t *testing.T) {
	svc := NewServiceWith(&fakeRepo{}, fakeSpend{}, nil)
	_, err := svc.Value(context.Background(), tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{Tag: "exp-42"}})
	wantValidation(t, err, "by tag")
}

func TestMetrics_ScanAcceptsBytesAndText(t *testing.T) {
	var m Metrics
	if err := m.Scan([]byte(`{"loc_added": 3}`)); err != nil || m["loc_added"] != 3 {
		t.Errorf("bytes: %v %v", err, m)
	}
	if err := m.Scan(`{"loc_deleted": 4}`); err != nil || m["loc_deleted"] != 4 || len(m) != 1 {
		t.Errorf("text replaces: %v %v", err, m)
	}
	if err := m.Scan(nil); err != nil || len(m) != 0 {
		t.Errorf("nil is empty: %v %v", err, m)
	}
	v, err := Metrics(nil).Value()
	if err != nil || v != "{}" {
		t.Errorf("nil map must store {} not NULL: %v %v", v, err)
	}
}

func TestMissingRunAndVerificationCapabilitiesReturnErrors(t *testing.T) {
	s := NewServiceWith(&fakeRepo{}, fakeSpend{}, nil)
	ctx := context.Background()
	a := Actor{OrganizationID: 1, UserID: 1}
	id := "448a1b96-e742-4ffc-91fd-d9811333743f"
	if _, err := s.BeginRun(ctx, a, RunInput{ExternalID: "x", Workload: "code", Acceptance: "tests"}); err == nil {
		t.Fatal("begin accepted unsupported repository")
	}
	if _, err := s.ReadRun(ctx, a, id); err == nil {
		t.Fatal("read accepted unsupported repository")
	}
	if _, err := s.EndRun(ctx, a, id, "completed"); err == nil {
		t.Fatal("end accepted unsupported repository")
	}
	if _, err := s.RunForAdmission(ctx, a, id); err == nil {
		t.Fatal("admission accepted unsupported repository")
	}
	if err := s.Reconcile(ctx); err == nil {
		t.Fatal("reconcile accepted unsupported repository")
	}
	if _, err := s.Verify(ctx, a, 1, Verification{ExpectedRevision: 1, Status: "accepted", RubricVersion: "v1", Reason: "tests"}); err == nil {
		t.Fatal("verification accepted unsupported repository")
	}
}
