package outcome

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/lib/pq"
	"github.com/shopspring/decimal"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/tokenusage"
)

// SpendReader is the slice of the usage service the value view needs: the
// window's metered spend, which outcomes are divided into.
type SpendReader interface {
	GetAnalyticsSummary(ctx context.Context, q tokenusage.AnalyticsQuery) (*tokenusage.AnalyticsSummary, error)
}

// Service records outcomes and answers the value view.
type Service struct {
	GitHub *GitHubService
	repo   Repository
	spend  SpendReader
	now    func() time.Time
}

// NewService wires the service for production.
func NewService(repo Repository, usage *tokenusage.Service) *Service {
	return &Service{repo: repo, spend: usage, now: time.Now}
}

// NewServiceWith is the test constructor: any spend reader, any clock.
func NewServiceWith(repo Repository, spend SpendReader, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{repo: repo, spend: spend, now: now}
}

// Recorded is the answer to a report: the stored row and whether it was new.
type Recorded struct {
	Outcome *Outcome `json:"data"`
	Created bool     `json:"created"`
}

// Record validates a report, attributes its spend from the fact table and
// stores it — idempotently when it names an external id.
func (s *Service) Record(ctx context.Context, actor Actor, r Report) (*Recorded, error) {
	if actor.OrganizationID <= 0 {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeForbidden,
			"an active organization is required to report an outcome", nil, "9169fbbd-f20a-4c4e-bd43-7f9e1a3c5d67")
	}
	fingerprint := r
	fingerprint.ExpectedRevision = 0
	fingerprint.RevisionReason = ""
	raw, _ := json.Marshal(fingerprint)
	if len(r.RunIDs) > 100 || (len(r.RunIDs) > 0 && (len(r.ExecutionIDs) > 0 || r.Window != nil)) {
		return nil, validation(ctx, "use at most 100 run IDs, exclusively", "3ef638a0-2d31-4e45-a895-cfc02097c544")
	}
	if len(r.RevisionReason) > 512 {
		return nil, validation(ctx, "revision reason exceeds 512 characters", "db6d9f1b-965a-421c-97d7-f8e534522aa4")
	}
	now := s.now().UTC()
	if err := r.normalize(ctx, now); err != nil {
		return nil, err
	}
	o := &Outcome{
		ReporterNS: actor.Namespace(), Revision: 1, ExpectedRevision: r.ExpectedRevision, RevisionReason: r.RevisionReason,
		PayloadHash: fmt.Sprintf("%x", sha256.Sum256(raw)), AttributionState: "pending", AcceptanceStatus: "reported", RubricVersion: "report-v1", RunIDs: r.RunIDs,
		OrganizationID: actor.OrganizationID,
		TeamID:         optionalID(actor.TeamID),
		UserID:         optionalID(actor.UserID),
		APIKeyID:       optional(actor.APIKeyID),
		Kind:           r.Kind,
		Source:         r.Source,
		ExternalID:     optional(r.ExternalID),
		Repo:           optional(r.Repo),
		Ref:            optional(r.Ref),
		Title:          optional(r.Title),
		URL:            optional(r.URL),
		WorkloadClass:  optional(r.WorkloadClass),
		Metrics:        Metrics(r.Metrics),
		ExecutionIDs:   pq.StringArray(r.ExecutionIDs),
		OccurredAt:     r.OccurredAt.UTC(),
		Attribution:    r.linkage(),
	}
	if o.Metrics == nil {
		o.Metrics = Metrics{}
	}
	if o.ExecutionIDs == nil {
		o.ExecutionIDs = pq.StringArray{}
	}

	if o.Attribution == AttributionNone {
		o.AttributionState = "unlinked"
	}
	if r.Window != nil {
		o.AttributionState = "exploratory"
	}
	var attributed Attributed
	var err error
	switch o.Attribution {
	case AttributionRuns:
		// outcomerepo.Upsert (evidence.go) preserves projected amounts until run reconciliation.
	case AttributionExecutions:
		// Bounded to the lookback before the outcome and a day after it, so the
		// partitioned fact table is pruned rather than scanned.
		attributed, err = s.repo.AttributeExecutions(ctx, actor.OrganizationID, r.ExecutionIDs,
			o.OccurredAt.Add(-ExecutionLookback), o.OccurredAt.Add(24*time.Hour))
	case AttributionWindow:
		start, end := r.Window.Start.UTC(), r.Window.End.UTC()
		o.WindowStart, o.WindowEnd = &start, &end
		attributed, err = s.repo.AttributeWindow(ctx, actor, start, end)
	default:
		// values not listed above need no handling here
	}
	if err != nil {
		return nil, err
	}
	o.AttributedCostUSD = attributed.CostUSD
	o.AttributedTokens = attributed.Tokens
	o.AttributedRequests = attributed.Requests

	created, err := s.repo.Upsert(ctx, o)
	if err != nil {
		return nil, err
	}
	return &Recorded{Outcome: o, Created: created}, nil
}

// ListPage is one page of a reporter's outcomes.
type ListPage struct {
	Data   []Outcome `json:"data"`
	Total  int64     `json:"total"`
	Limit  int       `json:"limit"`
	Offset int       `json:"offset"`
}

const (
	DefaultListLimit = 50
	MaxListLimit     = 200
	DefaultListDays  = 30
)

// ListMine pages the reporter's own outcomes, newest first. The window
// defaults to the last 30 days.
func (s *Service) ListMine(ctx context.Context, actor Actor, q ListQuery) (*ListPage, error) {
	if actor.OrganizationID <= 0 {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeForbidden,
			"an active organization is required", nil, "a27a0cce-031b-4d5f-ce54-80af2b4d6e78")
	}
	now := s.now().UTC()
	if q.End.IsZero() {
		q.End = now
	}
	if q.Start.IsZero() {
		q.Start = q.End.Add(-DefaultListDays * 24 * time.Hour)
	}
	if !q.End.After(q.Start) {
		return nil, validation(ctx, "end_date must be after start_date", "b38b1ddf-142c-4e60-df65-91b03c5e7f89")
	}
	if q.Limit <= 0 {
		q.Limit = DefaultListLimit
	}
	if q.Limit > MaxListLimit {
		q.Limit = MaxListLimit
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	rows, total, err := s.repo.ListByReporter(ctx, actor, q)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []Outcome{}
	}
	return &ListPage{Data: rows, Total: total, Limit: q.Limit, Offset: q.Offset}, nil
}

// ValueTotals is the window's spend read against its outcomes.
type ValueTotals struct {
	Count              int64           `json:"count"`
	Attributed         int64           `json:"attributed"`
	AttributedCostUSD  decimal.Decimal `json:"attributed_cost_usd"`
	AttributedTokens   int64           `json:"attributed_tokens"`
	AttributedRequests int64           `json:"attributed_requests"`
	// AttributedShare is attributed cost ÷ the window's metered spend: how much
	// of what was spent is explained by a reported outcome.
	AttributedShare *decimal.Decimal `json:"attributed_share"`
	// SpendPerOutcome is the window's metered spend ÷ outcomes — the whole
	// bill over what it bought, not only the attributed part.
	SpendPerOutcome *decimal.Decimal `json:"spend_per_outcome"`
	// LinesChanged is loc_added + loc_deleted over the window's outcomes;
	// SpendPerKLOC is the window's spend ÷ (lines ÷ 1000).
	LinesChanged float64          `json:"lines_changed"`
	SpendPerKLOC *decimal.Decimal `json:"spend_per_kloc"`
}

// ValueReport is GET {surface}/analytics/value.
type ValueReport struct {
	Period           tokenusage.Period          `json:"period"`
	PreviousPeriod   tokenusage.Period          `json:"previous_period"`
	Spend            tokenusage.AnalyticsTotals `json:"spend"`
	PreviousSpend    tokenusage.AnalyticsTotals `json:"previous_spend"`
	Outcomes         ValueTotals                `json:"outcomes"`
	PreviousOutcomes ValueTotals                `json:"previous_outcomes"`
	ByKind           []GroupRow                 `json:"by_kind"`
	ByWorkloadClass  []GroupRow                 `json:"by_workload_class"`
	Metrics          map[string]float64         `json:"metrics"`
	Recent           []Outcome                  `json:"recent"`
}

// RecentLimit bounds the recent-outcomes list on the value view.
const RecentLimit = 25

// Value reads the scope's spend and outcomes for the window and its
// predecessor, and derives the ratios.
func (s *Service) Value(ctx context.Context, q tokenusage.AnalyticsQuery) (*ValueReport, error) {
	if q.Scope.Model != "" || q.Scope.Provider != "" {
		return nil, validation(ctx,
			"the value view cannot be filtered by model or provider: an outcome is produced by a workflow, not by one model",
			"c49c2eea-253d-4f71-ea76-a2c14d6f8a9b")
	}
	if q.Scope.Tag != "" {
		return nil, validation(ctx,
			"the value view cannot be filtered by tag: outcomes are reported per workflow and carry no request tags",
			"456f4323-df70-4b40-a4bf-76563ae4517d")
	}
	summary, err := s.spend.GetAnalyticsSummary(ctx, q)
	if err != nil {
		return nil, err
	}
	agg, err := s.repo.Aggregate(ctx, q.Scope, q.StartDate, q.EndDate)
	if err != nil {
		return nil, err
	}
	prevAgg, err := s.repo.Aggregate(ctx, q.Scope, summary.PreviousPeriod.StartDate, summary.PreviousPeriod.EndDate)
	if err != nil {
		return nil, err
	}
	recent, err := s.repo.Recent(ctx, q.Scope, q.StartDate, q.EndDate, RecentLimit)
	if err != nil {
		return nil, err
	}
	if recent == nil {
		recent = []Outcome{}
	}
	metrics := agg.Metrics
	if metrics == nil {
		metrics = map[string]float64{}
	}
	return &ValueReport{
		Period:           summary.Period,
		PreviousPeriod:   summary.PreviousPeriod,
		Spend:            summary.Current,
		PreviousSpend:    summary.Previous,
		Outcomes:         totalsOf(agg, summary.Current),
		PreviousOutcomes: totalsOf(prevAgg, summary.Previous),
		ByKind:           finalizeGroups(agg.ByKind),
		ByWorkloadClass:  finalizeGroups(agg.ByWorkloadClass),
		Metrics:          metrics,
		Recent:           recent,
	}, nil
}

func totalsOf(a Aggregate, spend tokenusage.AnalyticsTotals) ValueTotals {
	lines := a.Metrics["loc_added"] + a.Metrics["loc_deleted"]
	return ValueTotals{
		Count:              a.Count,
		Attributed:         a.Attributed,
		AttributedCostUSD:  a.AttributedCostUSD,
		AttributedTokens:   a.AttributedTokens,
		AttributedRequests: a.AttributedRequests,
		AttributedShare:    ratio(a.AttributedCostUSD, spend.EstimatedCostUSD),
		SpendPerOutcome:    ratio(spend.EstimatedCostUSD, decimal.NewFromInt(a.Count)),
		LinesChanged:       lines,
		SpendPerKLOC:       ratio(spend.EstimatedCostUSD, decimal.NewFromFloat(lines/1000)),
	}
}

// finalizeGroups derives each group's ratios and orders groups by attributed
// cost, then count, then key — a stable order the console can render as is.
func finalizeGroups(rows []GroupRow) []GroupRow {
	out := make([]GroupRow, 0, len(rows))
	for _, r := range rows {
		r.CostPerOutcome = ratio(r.AttributedCostUSD, decimal.NewFromInt(r.Count))
		r.CostPerKLOC = ratio(r.AttributedCostUSD, decimal.NewFromFloat(r.LinesChanged/1000))
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if c := out[i].AttributedCostUSD.Cmp(out[j].AttributedCostUSD); c != 0 {
			return c > 0
		}
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Key < out[j].Key
	})
	return out
}
