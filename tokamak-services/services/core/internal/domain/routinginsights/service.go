// Package routinginsights is the routing quality report for the
// `tokamak/auto` virtual model: where auto-routed requests went, why, what
// they cost beside the always-strongest alternative, and how each tier and
// model fared. It reads the routing record each request carries
// (token_usage.routing_decision.model_route, written by domain/modelrouter)
// and the row's own outcome columns; it stores nothing of its own.
package routinginsights

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/tokenusage"
)

// ErrWindow: the report reads the fact table, so its window is bounded like
// reliability's.
var ErrWindow = errors.New("the routing report reads each request and is available for windows up to 92 days")

// Granularity of the report's series.
type Granularity string

const (
	GranularityHour Granularity = "hour"
	GranularityDay  Granularity = "day"
)

// DefaultGranularity is hourly for windows up to three days, daily beyond.
func DefaultGranularity(start, end time.Time) Granularity {
	if end.Sub(start) <= 72*time.Hour {
		return GranularityHour
	}
	return GranularityDay
}

// maxModels bounds the by-model table; the rest is folded into Remainder.
const maxModels = 25

// maxTaskModels bounds the kind-of-work × model rows (12 kinds × 25 models
// would be 300); the busiest pairs are kept.
const maxTaskModels = 120

// Metrics are the figures every group of routed requests carries. The
// repository fills the sums and percentiles; Service.Report derives the
// ratios, so the arithmetic lives in one place.
type Metrics struct {
	Requests int64           `json:"requests"`
	Tokens   int64           `json:"tokens"`
	SpendUSD decimal.Decimal `json:"spend_usd"`

	// BaselineRequests are the requests whose baseline cost is known (both
	// prices real, see usagetracking.withRouteBaseline); BaselineSpendUSD is
	// what those same requests cost, BaselineCostUSD what they would have
	// cost on the strongest tier. Savings compare the two over the same rows.
	BaselineRequests int64           `json:"baseline_requests"`
	BaselineSpendUSD decimal.Decimal `json:"baseline_spend_usd"`
	BaselineCostUSD  decimal.Decimal `json:"baseline_cost_usd"`

	Errors    int64 `json:"errors"`
	Truncated int64 `json:"truncated"`
	Cached    int64 `json:"cached"`
	Escalated int64 `json:"escalated"`
	Fallbacks int64 `json:"fallbacks"`
	// TaskApplied are the requests whose classified kind of work was confident
	// enough to order the tier (Decision.TaskApplied).
	TaskApplied int64 `json:"task_applied"`

	P50LatencyMS  *float64 `json:"p50_latency_ms"`
	P95LatencyMS  *float64 `json:"p95_latency_ms"`
	P50TTFTMS     *float64 `json:"p50_ttft_ms"`
	AvgConfidence *float64 `json:"avg_confidence"`

	// Derived.
	Share          *float64         `json:"share" gorm:"-"`
	CostPerRequest *decimal.Decimal `json:"cost_per_request" gorm:"-"`
	SavingsUSD     decimal.Decimal  `json:"savings_usd" gorm:"-"`
	SavingsPct     *float64         `json:"savings_pct" gorm:"-"`
	ErrorRate      *float64         `json:"error_rate" gorm:"-"`
	TruncationRate *float64         `json:"truncation_rate" gorm:"-"`
}

// Totals is the whole window.
type Totals struct {
	Metrics
	// AllRequests is every request in the scope and window, auto-routed or
	// not, so RoutedShare says how much of the traffic the router decides.
	AllRequests int64    `json:"all_requests"`
	RoutedShare *float64 `json:"routed_share" gorm:"-"`

	Classifier ClassifierMetrics `json:"classifier"`
	Sessions   SessionMetrics    `json:"sessions"`
}

// SessionMetrics describe follow-up turns: how often one corrected the answer
// before it, and how often a long conversation was kept on its model. A turn
// counts once — its first request, the one that asked the classifier — however
// many tool-loop requests follow it.
type SessionMetrics struct {
	// FollowUps are the turns the correction question was asked on (every
	// turn with an earlier one, under a policy that asks it — see
	// modelrouter.Policy.AsksCorrection); Corrections those it flagged.
	FollowUps      int64    `json:"follow_ups"`
	Corrections    int64    `json:"corrections"`
	CorrectionRate *float64 `json:"correction_rate" gorm:"-"`
	// Remembered are the follow-ups whose previous turn's route the router
	// remembered — the ones a correction can be attributed to. Replicas keep
	// their own memory, so a session spread over several remembers less.
	Remembered int64 `json:"remembered"`
	// Escalated are the corrections started above the tier of the answer
	// they corrected (modelrouter.ReasonCorrectionEscalated), each turn once
	// like Corrections, so it never exceeds them.
	Escalated int64 `json:"escalated"`
	// Sticky are the requests kept on the previous turn's model for its prompt
	// cache, rather than moved to the same or a cheaper tier.
	Sticky      int64    `json:"sticky"`
	StickyShare *float64 `json:"sticky_share" gorm:"-"`
}

// CorrectionRow is how the follow-ups after one previous route fared: Tier
// and Rank, or Model, name the route that answered the turn before. A high
// correction rate after a cheap tier is the sign it is asked for more than it
// can do.
type CorrectionRow struct {
	Tier           string   `json:"tier,omitempty"`
	Rank           *int     `json:"rank,omitempty"`
	Model          string   `json:"model,omitempty"`
	FollowUps      int64    `json:"follow_ups"`
	Corrections    int64    `json:"corrections"`
	CorrectionRate *float64 `json:"correction_rate" gorm:"-"`
}

// CorrectionEvent is one follow-up that corrected the previous answer: which
// route gave that answer, and which served the correction.
type CorrectionEvent struct {
	At            time.Time `json:"at"`
	RequestID     string    `json:"request_id,omitempty"`
	PreviousModel string    `json:"previous_model,omitempty"`
	PreviousTier  string    `json:"previous_tier,omitempty"`
	Model         string    `json:"model"`
	Tier          string    `json:"tier"`
	Task          string    `json:"task,omitempty"`
	Probability   *float64  `json:"probability,omitempty"`
	// Escalated: the correction started above the previous answer's tier.
	Escalated bool `json:"escalated"`
}

// MaxRecentCorrections bounds the list of corrected follow-ups.
const MaxRecentCorrections = 20

// Options shape a report for the surface it is read on.
type Options struct {
	// RecentCorrections lists the latest corrected follow-ups one by one. Only
	// surfaces that expose individual requests set it; the platform level
	// stays aggregates.
	RecentCorrections bool
}

// ClassifierMetrics describe the classification calls themselves. A cached
// decision made no call, so only first decisions count here.
type ClassifierMetrics struct {
	Calls       int64    `json:"calls"`
	InputTokens int64    `json:"input_tokens"`
	P50MS       *float64 `json:"p50_ms"`
	P95MS       *float64 `json:"p95_ms"`
	// CostUSD prices InputTokens at each classifier's catalog rate; nil when a
	// classifier used in the window has no catalog price.
	CostUSD *decimal.Decimal `json:"cost_usd" gorm:"-"`
	// FallbackRate is the share of decisions that took the fallback tier
	// because the classifier failed.
	FallbackRate *float64 `json:"fallback_rate" gorm:"-"`
	CachedShare  *float64 `json:"cached_share" gorm:"-"`
	// EscalatedShare is the share escalated one tier for low confidence.
	EscalatedShare *float64 `json:"escalated_share" gorm:"-"`
}

// TierRow is one tier. Rank orders tiers cheapest first; a policy edit can
// rename or reorder them, so the row keeps the lowest rank it was seen at.
type TierRow struct {
	Tier string `json:"tier"`
	Rank int    `json:"rank"`
	Metrics
}

// ModelRow is one served model.
type ModelRow struct {
	Model string `json:"model"`
	Metrics
}

// TaskRow is one kind of work; "" gathers the requests with none (a policy
// without tasks, or a failed classification).
type TaskRow struct {
	Task string `json:"task"`
	Metrics
}

// TaskModelRow is one kind of work served by one model — the evidence a
// tier's strengths should rest on.
type TaskModelRow struct {
	Task  string `json:"task"`
	Model string `json:"model"`
	Metrics
}

// Count is a labelled count.
type Count struct {
	Key      string   `json:"key"`
	Requests int64    `json:"requests"`
	Share    *float64 `json:"share" gorm:"-"`
}

// ConfidenceBucket is one tenth of the classifier-confidence range:
// Lower = 0.0, 0.1, … 0.9, covering [Lower, Lower+0.1), the last one closed.
type ConfidenceBucket struct {
	Lower    float64 `json:"lower"`
	Requests int64   `json:"requests"`
}

// Rejection counts how often a candidate was passed over, and why.
type Rejection struct {
	Model    string `json:"model"`
	Tier     string `json:"tier"`
	Reason   string `json:"reason"`
	Requests int64  `json:"requests"`
}

// ClassifierRow is one classifier model's calls, for pricing them.
type ClassifierRow struct {
	Classifier  string `json:"classifier"`
	Calls       int64  `json:"calls"`
	InputTokens int64  `json:"input_tokens"`
}

// PolicyVersion is one policy revision seen in the window: a change marker
// for the series.
type PolicyVersion struct {
	Scope     string    `json:"scope"`
	Version   int       `json:"version"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	Requests  int64     `json:"requests"`
}

// SeriesPoint is one bucket of one tier.
type SeriesPoint struct {
	Bucket          time.Time       `json:"bucket"`
	Tier            string          `json:"tier"`
	Requests        int64           `json:"requests"`
	SpendUSD        decimal.Decimal `json:"spend_usd"`
	BaselineCostUSD decimal.Decimal `json:"baseline_cost_usd"`
	BaselineSpend   decimal.Decimal `json:"baseline_spend_usd"`
}

// Report is GET {analytics surface}/routing.
type Report struct {
	Period      tokenusage.Period `json:"period"`
	Granularity Granularity       `json:"granularity"`
	Totals      Totals            `json:"totals"`
	Series      []SeriesPoint     `json:"series"`
	ByTier      []TierRow         `json:"by_tier"`
	ByModel     []ModelRow        `json:"by_model"`
	// ModelRemainder folds the models past the first 25 by requests.
	ModelRemainder *ModelRow          `json:"model_remainder,omitempty"`
	Reasons        []Count            `json:"reasons"`
	Confidence     []ConfidenceBucket `json:"confidence"`
	Rejections     []Rejection        `json:"rejections"`
	Classifiers    []ClassifierRow    `json:"classifiers"`
	Policies       []PolicyVersion    `json:"policies"`
	// ByTask and TaskModels break the requests down by the kind of work the
	// classifier named; TaskModels is capped at maxTaskModels rows. PickedBy
	// counts why a model other than its tier's first servable one served
	// (modelrouter PickedBy*; "" = the tier's own order).
	ByTask     []TaskRow      `json:"by_task"`
	TaskModels []TaskModelRow `json:"task_models"`
	PickedBy   []Count        `json:"picked_by"`
	// ByPreviousTier and ByPreviousModel attribute follow-ups and their
	// corrections to the route that answered the turn before, cheapest tier
	// and busiest model first. RecentCorrections is set only where Options
	// asked for it (null elsewhere), newest first.
	ByPreviousTier    []CorrectionRow   `json:"by_previous_tier"`
	ByPreviousModel   []CorrectionRow   `json:"by_previous_model"`
	RecentCorrections []CorrectionEvent `json:"recent_corrections"`
}

// Snapshot is what the repository reads, before the service derives ratios.
type Snapshot struct {
	AllRequests int64
	Totals      Metrics
	Classifier  ClassifierMetrics
	Series      []SeriesPoint
	ByTier      []TierRow
	ByModel     []ModelRow
	Reasons     []Count
	Confidence  []ConfidenceBucket
	Rejections  []Rejection
	Classifiers []ClassifierRow
	Policies    []PolicyVersion
	ByTask      []TaskRow
	TaskModels  []TaskModelRow
	PickedBy    []Count
	Sessions    SessionMetrics
	// ByPreviousTier, ByPreviousModel: follow-ups with a remembered previous
	// route; RecentCorrections only when Options asked for it.
	ByPreviousTier    []CorrectionRow
	ByPreviousModel   []CorrectionRow
	RecentCorrections []CorrectionEvent
}

// Repository reads the routed requests of a scope and window.
type Repository interface {
	RoutingSnapshot(ctx context.Context, q tokenusage.AnalyticsQuery, g Granularity, opts Options) (Snapshot, error)
}

// PriceLookup prices the classifier calls; the default is the catalog.
type PriceLookup func(model string) (tokenusage.ModelPrice, bool)

// Service assembles the report.
type Service struct {
	repo  Repository
	price PriceLookup
}

// NewService wires the report over the catalog's prices.
func NewService(repo Repository) *Service {
	return &Service{repo: repo, price: catalogPrice}
}

func catalogPrice(model string) (tokenusage.ModelPrice, bool) {
	rate, basis := tokenusage.ResolvePriceWithBasis([]string{model})
	return rate, basis == "catalog_estimate"
}

// Report reads and derives the routing report.
func (s *Service) Report(ctx context.Context, q tokenusage.AnalyticsQuery, g Granularity, opts Options) (*Report, error) {
	if !tokenusage.ReliabilityAvailable(q.StartDate, q.EndDate) {
		return nil, ErrWindow
	}
	if g != GranularityHour && g != GranularityDay {
		g = DefaultGranularity(q.StartDate, q.EndDate)
	}
	snap, err := s.repo.RoutingSnapshot(ctx, q, g, opts)
	if err != nil {
		return nil, err
	}
	return s.assemble(q, g, snap), nil
}

func (s *Service) assemble(q tokenusage.AnalyticsQuery, g Granularity, snap Snapshot) *Report {
	out := &Report{
		Period:      tokenusage.Period{StartDate: q.StartDate, EndDate: q.EndDate},
		Granularity: g,
		Totals:      Totals{Metrics: snap.Totals, AllRequests: snap.AllRequests, Classifier: snap.Classifier, Sessions: snap.Sessions},
		Series:      nonNil(snap.Series),
		ByTier:      nonNil(snap.ByTier),
		Reasons:     nonNil(snap.Reasons),
		Confidence:  fullConfidence(snap.Confidence),
		Rejections:  nonNil(snap.Rejections),
		Classifiers: nonNil(snap.Classifiers),
		Policies:    nonNil(snap.Policies),
		ByTask:      nonNil(snap.ByTask),
		TaskModels:  nonNil(snap.TaskModels),
		PickedBy:    nonNil(snap.PickedBy),

		ByPreviousTier:    nonNil(snap.ByPreviousTier),
		ByPreviousModel:   nonNil(snap.ByPreviousModel),
		RecentCorrections: snap.RecentCorrections,
	}
	routed := out.Totals.Requests
	derive(&out.Totals.Metrics, routed)
	out.Totals.RoutedShare = ratio(routed, out.Totals.AllRequests)

	c := &out.Totals.Classifier
	c.FallbackRate = ratio(out.Totals.Fallbacks, routed)
	c.CachedShare = ratio(out.Totals.Cached, routed)
	c.EscalatedShare = ratio(out.Totals.Escalated, routed)
	c.CostUSD = s.classifierCost(out.Classifiers)

	ss := &out.Totals.Sessions
	ss.CorrectionRate = ratio(ss.Corrections, ss.FollowUps)
	ss.StickyShare = ratio(ss.Sticky, routed)
	sort.SliceStable(out.ByPreviousTier, func(i, j int) bool {
		a, b := out.ByPreviousTier[i], out.ByPreviousTier[j]
		if (a.Rank == nil) != (b.Rank == nil) {
			return a.Rank != nil
		}
		if a.Rank != nil && *a.Rank != *b.Rank {
			return *a.Rank < *b.Rank
		}
		return a.Tier < b.Tier
	})
	sort.SliceStable(out.ByPreviousModel, func(i, j int) bool {
		a, b := out.ByPreviousModel[i], out.ByPreviousModel[j]
		if a.FollowUps != b.FollowUps {
			return a.FollowUps > b.FollowUps
		}
		return a.Model < b.Model
	})
	if len(out.ByPreviousModel) > maxModels {
		out.ByPreviousModel = out.ByPreviousModel[:maxModels]
	}
	for _, rows := range [][]CorrectionRow{out.ByPreviousTier, out.ByPreviousModel} {
		for i := range rows {
			rows[i].CorrectionRate = ratio(rows[i].Corrections, rows[i].FollowUps)
		}
	}
	if len(out.RecentCorrections) > MaxRecentCorrections {
		out.RecentCorrections = out.RecentCorrections[:MaxRecentCorrections]
	}

	sort.SliceStable(out.ByTier, func(i, j int) bool {
		if out.ByTier[i].Rank != out.ByTier[j].Rank {
			return out.ByTier[i].Rank < out.ByTier[j].Rank
		}
		return out.ByTier[i].Tier < out.ByTier[j].Tier
	})
	for i := range out.ByTier {
		derive(&out.ByTier[i].Metrics, routed)
	}

	models := nonNil(snap.ByModel)
	sort.SliceStable(models, func(i, j int) bool {
		if models[i].Requests != models[j].Requests {
			return models[i].Requests > models[j].Requests
		}
		return models[i].Model < models[j].Model
	})
	if len(models) > maxModels {
		rest := ModelRow{Model: "Other models"}
		for _, m := range models[maxModels:] {
			addMetrics(&rest.Metrics, m.Metrics)
		}
		derive(&rest.Metrics, routed)
		out.ModelRemainder = &rest
		models = models[:maxModels]
	}
	for i := range models {
		derive(&models[i].Metrics, routed)
	}
	out.ByModel = models

	sort.SliceStable(out.ByTask, func(i, j int) bool {
		if out.ByTask[i].Requests != out.ByTask[j].Requests {
			return out.ByTask[i].Requests > out.ByTask[j].Requests
		}
		return out.ByTask[i].Task < out.ByTask[j].Task
	})
	for i := range out.ByTask {
		derive(&out.ByTask[i].Metrics, routed)
	}
	// Busiest pairs first for the cap, then grouped by kind for reading;
	// Share is of the kind's own requests, the question a strength asks.
	sort.SliceStable(out.TaskModels, func(i, j int) bool { return out.TaskModels[i].Requests > out.TaskModels[j].Requests })
	if len(out.TaskModels) > maxTaskModels {
		out.TaskModels = out.TaskModels[:maxTaskModels]
	}
	perTask := make(map[string]int64, len(out.ByTask))
	for _, t := range out.ByTask {
		perTask[t.Task] = t.Requests
	}
	for i := range out.TaskModels {
		derive(&out.TaskModels[i].Metrics, perTask[out.TaskModels[i].Task])
	}
	sort.SliceStable(out.TaskModels, func(i, j int) bool {
		a, b := out.TaskModels[i], out.TaskModels[j]
		if a.Task != b.Task {
			return perTask[a.Task] > perTask[b.Task] || (perTask[a.Task] == perTask[b.Task] && a.Task < b.Task)
		}
		return a.Requests > b.Requests || (a.Requests == b.Requests && a.Model < b.Model)
	})
	sort.SliceStable(out.PickedBy, func(i, j int) bool { return out.PickedBy[i].Requests > out.PickedBy[j].Requests })
	for i := range out.PickedBy {
		out.PickedBy[i].Share = ratio(out.PickedBy[i].Requests, routed)
	}

	sort.SliceStable(out.Reasons, func(i, j int) bool { return out.Reasons[i].Requests > out.Reasons[j].Requests })
	for i := range out.Reasons {
		out.Reasons[i].Share = ratio(out.Reasons[i].Requests, routed)
	}
	sort.SliceStable(out.Rejections, func(i, j int) bool { return out.Rejections[i].Requests > out.Rejections[j].Requests })
	sort.SliceStable(out.Policies, func(i, j int) bool { return out.Policies[i].FirstSeen.Before(out.Policies[j].FirstSeen) })
	sort.SliceStable(out.Series, func(i, j int) bool {
		if !out.Series[i].Bucket.Equal(out.Series[j].Bucket) {
			return out.Series[i].Bucket.Before(out.Series[j].Bucket)
		}
		return out.Series[i].Tier < out.Series[j].Tier
	})
	return out
}

// classifierCost prices the calls at each classifier's catalog rate. One
// unpriced classifier makes the total unknown rather than understated.
func (s *Service) classifierCost(rows []ClassifierRow) *decimal.Decimal {
	total := decimal.Zero
	for _, r := range rows {
		if r.InputTokens == 0 {
			continue
		}
		rate, ok := s.price(strings.ToLower(strings.TrimSpace(r.Classifier)))
		if !ok {
			return nil
		}
		total = total.Add(tokenusage.CalculateWithPrice(rate, int(r.InputTokens), 0, 0, 0))
	}
	return &total
}

func derive(m *Metrics, routed int64) {
	m.Share = ratio(m.Requests, routed)
	if m.Requests > 0 {
		per := m.SpendUSD.Div(decimal.NewFromInt(m.Requests))
		m.CostPerRequest = &per
	}
	m.SavingsUSD = m.BaselineCostUSD.Sub(m.BaselineSpendUSD)
	if m.BaselineCostUSD.IsPositive() {
		pct, _ := m.SavingsUSD.Div(m.BaselineCostUSD).Float64()
		m.SavingsPct = &pct
	}
	m.ErrorRate = ratio(m.Errors, m.Requests)
	m.TruncationRate = ratio(m.Truncated, m.Requests)
}

// addMetrics folds b's sums into a; percentiles and the confidence mean do
// not fold, so a remainder row leaves them unset.
func addMetrics(a *Metrics, b Metrics) {
	a.Requests += b.Requests
	a.Tokens += b.Tokens
	a.SpendUSD = a.SpendUSD.Add(b.SpendUSD)
	a.BaselineRequests += b.BaselineRequests
	a.BaselineSpendUSD = a.BaselineSpendUSD.Add(b.BaselineSpendUSD)
	a.BaselineCostUSD = a.BaselineCostUSD.Add(b.BaselineCostUSD)
	a.Errors += b.Errors
	a.Truncated += b.Truncated
	a.Cached += b.Cached
	a.Escalated += b.Escalated
	a.Fallbacks += b.Fallbacks
	a.TaskApplied += b.TaskApplied
}

// fullConfidence returns all ten buckets, zero-filled, so a histogram has a
// stable axis.
func fullConfidence(in []ConfidenceBucket) []ConfidenceBucket {
	out := make([]ConfidenceBucket, 10)
	for i := range out {
		out[i].Lower = float64(i) / 10
	}
	for _, b := range in {
		i := int(b.Lower*10 + 0.5)
		if i >= 0 && i < len(out) {
			out[i].Requests += b.Requests
		}
	}
	return out
}

func ratio(n, d int64) *float64 {
	if d <= 0 {
		return nil
	}
	v := float64(n) / float64(d)
	return &v
}

func nonNil[T any](in []T) []T {
	if in == nil {
		return []T{}
	}
	return in
}
