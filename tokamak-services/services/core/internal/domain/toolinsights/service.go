// Package toolinsights combines authoritative inference aggregates with
// separately labelled, nonbilling client activity. It never enforces by client label.
package toolinsights

import (
	"context"
	"errors"
	"github.com/shopspring/decimal"
	"time"
	"tokamak/core/internal/domain/tokenusage"
)

var ErrWindow = errors.New("tool insights require an elapsed window of at most 92 days")

type Row struct {
	Client              string           `json:"client"`
	Requests            int64            `json:"requests"`
	ActiveOwners        int64            `json:"active_owners"`
	ActiveKeys          int64            `json:"active_keys"`
	Tokens              int64            `json:"tokens"`
	UsageCostUSD        decimal.Decimal  `json:"usage_cost_usd"`
	SettledUsageCostUSD decimal.Decimal  `json:"settled_usage_cost_usd"`
	KnownStatus         int64            `json:"known_status"`
	Failed              int64            `json:"failed"`
	Throttled           int64            `json:"throttled"`
	KnownUsage          int64            `json:"known_usage"`
	MeanLatencyMS       *float64         `json:"mean_latency_ms"`
	P95LatencyMS        *float64         `json:"p95_latency_ms"`
	RequestShare        *float64         `json:"request_share" gorm:"-"`
	OwnerAdoption       *float64         `json:"owner_adoption" gorm:"-"`
	TokenShare          *float64         `json:"token_share" gorm:"-"`
	CostShare           *float64         `json:"cost_share" gorm:"-"`
	ErrorRate           *float64         `json:"error_rate" gorm:"-"`
	RequestsPerMinute   float64          `json:"requests_per_minute" gorm:"-"`
	CostPerRequest      *decimal.Decimal `json:"cost_per_request" gorm:"-"`
}
type Activity struct {
	Client                 string `json:"client"`
	Logs                   int64  `json:"logs"`
	MetricSamples          int64  `json:"metric_samples"`
	Spans                  int64  `json:"spans"`
	ReportedToolExecutions int64  `json:"reported_tool_executions"`
	FailedToolExecutions   int64  `json:"failed_tool_executions"`
}
type Report struct {
	Period              tokenusage.Period `json:"period"`
	Totals              Row               `json:"totals"`
	Tools               []Row             `json:"tools"`
	Activity            []Activity        `json:"activity"`
	AttributionCoverage *float64          `json:"attribution_coverage"`
	TelemetryAvailable  bool              `json:"telemetry_available"`
	Warnings            []string          `json:"warnings"`
}
type Repository interface {
	Inference(context.Context, tokenusage.AnalyticsQuery) (Row, []Row, error)
	Activity(context.Context, tokenusage.AnalyticsQuery) ([]Activity, error)
}
type Service struct{ repo Repository }

type activityResult struct {
	rows []Activity
	err  error
}

func NewService(repo Repository) *Service { return &Service{repo: repo} }
func ratio(n, d int64) *float64 {
	if d <= 0 {
		return nil
	}
	v := float64(n) / float64(d)
	return &v
}
func Enrich(row *Row, totals Row, minutes float64) {
	row.RequestShare = ratio(row.Requests, totals.Requests)
	row.OwnerAdoption = ratio(row.ActiveOwners, totals.ActiveOwners)
	row.TokenShare = ratio(row.Tokens, totals.Tokens)
	row.ErrorRate = ratio(row.Failed, row.KnownStatus)
	if totals.UsageCostUSD.IsPositive() {
		v := row.UsageCostUSD.Div(totals.UsageCostUSD).InexactFloat64()
		row.CostShare = &v
	}
	if minutes > 0 {
		row.RequestsPerMinute = float64(row.Requests) / minutes
	}
	if row.Requests > 0 {
		v := row.UsageCostUSD.DivRound(decimal.NewFromInt(row.Requests), 12)
		row.CostPerRequest = &v
	}
}
func (s *Service) Report(ctx context.Context, q tokenusage.AnalyticsQuery) (*Report, error) {
	return s.ReportWithActivity(ctx, q, true)
}

func (s *Service) ReportWithActivity(ctx context.Context, q tokenusage.AnalyticsQuery, includeActivity bool) (*Report, error) {
	if q.EndDate.After(time.Now()) {
		q.EndDate = time.Now().UTC()
	}
	if !q.EndDate.After(q.StartDate) || q.EndDate.Sub(q.StartDate) > 92*24*time.Hour {
		return nil, ErrWindow
	}
	// Inference and client activity are independent statements over separate
	// tables (they never shared a snapshot), so the activity read overlaps the
	// inference read instead of waiting for it. The page then costs the slower
	// read rather than both. An inference failure still wins and cancels the
	// activity read; its buffered result is simply dropped.
	// Client telemetry carries neither the routed provider nor the request's
	// tags, so either filter leaves activity unanswerable rather than
	// silently unfiltered.
	telemetryAvailable := includeActivity && q.Scope.Provider == "" && q.Scope.Tag == ""
	var activity chan activityResult
	if telemetryAvailable {
		activityCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		activity = make(chan activityResult, 1)
		go func() {
			rows, err := s.repo.Activity(activityCtx, q)
			activity <- activityResult{rows: rows, err: err}
		}()
	}
	totals, rows, err := s.repo.Inference(ctx, q)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []Row{}
	}
	known := totals.Requests
	for i := range rows {
		Enrich(&rows[i], totals, q.EndDate.Sub(q.StartDate).Minutes())
		if rows[i].Client == "unknown" {
			known -= rows[i].Requests
		}
	}
	Enrich(&totals, totals, q.EndDate.Sub(q.StartDate).Minutes())
	report := &Report{Period: tokenusage.Period{StartDate: q.StartDate, EndDate: q.EndDate}, Totals: totals, Tools: rows, Activity: []Activity{}, AttributionCoverage: ratio(known, totals.Requests), TelemetryAvailable: telemetryAvailable, Warnings: []string{
		"Tool labels are caller-declared, not executable identity. Active owners can represent shared/service credentials.",
		"This view uses retained routed inference records only. Historical rollup views may include legacy imported OTLP usage.",
		"Usage costs are not wallet debits. Client activity is separate and may be missing, sampled or replayed.",
		"Tool labels do not change organization, team, user or key limits, pricing, credit admission or local tool permissions.",
		"Rates describe recorded inference; refusals before a usage record exists are not counted. Status and usage coverage can be incomplete.",
	}}
	if report.TelemetryAvailable {
		result := <-activity
		if result.err != nil {
			return nil, result.err
		}
		report.Activity = result.rows
		if report.Activity == nil {
			report.Activity = []Activity{}
		}
	} else if !includeActivity {
		report.Warnings = append(report.Warnings, "Client activity is withheld: separate insights consent, scope authority and organization enablement are required.")
	} else {
		report.Warnings = append(report.Warnings, "Client activity is unavailable with a provider filter because telemetry cannot verify the routed provider.")
	}
	return report, nil
}
