package outcome

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type Experiment struct {
	ID             string     `json:"id"`
	OrganizationID int64      `json:"organization_id"`
	OwnerID        int64      `json:"owner_id"`
	ExternalID     string     `json:"external_id"`
	Baseline       string     `json:"baseline"`
	Candidate      string     `json:"candidate"`
	Basis          string     `json:"basis"`
	SLOMS          int64      `json:"slo_ms" gorm:"column:slo_ms"`
	CreatedAt      time.Time  `json:"created_at"`
	PromotedAt     *time.Time `json:"promoted_at"`
}

func (Experiment) TableName() string { return "workload_experiments" }

type ComparisonRow struct {
	ID                   string          `json:"id"`
	OutcomeID            *int64          `json:"outcome_id"`
	Acceptance           string          `json:"acceptance"`
	State                string          `json:"state"`
	Cost                 decimal.Decimal `json:"cost_usd"`
	Executions           int64           `json:"executions"`
	Priced               int64           `json:"priced_executions"`
	DurationMS           *float64        `json:"duration_ms"`
	Models               string          `json:"models"`
	RubricVersion        string          `json:"rubric_version"`
	AcceptanceDefinition string          `json:"acceptance_definition"`
}
type Cohort struct {
	Runs             int              `json:"runs"`
	Samples          int              `json:"samples"`
	Accepted         int              `json:"accepted"`
	Failed           int              `json:"failed"`
	Pending          int              `json:"pending"`
	Cost             decimal.Decimal  `json:"cost_usd"`
	CostPerAccepted  *decimal.Decimal `json:"cost_per_accepted"`
	Coverage         float64          `json:"coverage"`
	P50              *float64         `json:"p50_ms"`
	P95              *float64         `json:"p95_ms"`
	RunDetails       []ComparisonRow  `json:"run_details"`
	DetailsTruncated bool             `json:"details_truncated"`
}
type Comparison struct {
	Experiment        Experiment `json:"experiment"`
	Baseline          Cohort     `json:"baseline"`
	Candidate         Cohort     `json:"candidate"`
	QualityLowerBound float64    `json:"quality_lower_bound"`
	Promotable        bool       `json:"promotable"`
	Reasons           []string   `json:"reasons"`
}
type ExperimentRepository interface {
	CreateExperiment(context.Context, Actor, Experiment) (Experiment, error)
	ReadExperiment(context.Context, Actor, string) (Experiment, error)
	ExperimentRows(context.Context, Actor, Experiment, string) ([]ComparisonRow, error)
	PromoteExperiment(context.Context, Actor, Comparison) error
	ApprovedModels(context.Context, Actor, string) ([]string, error)
}

func (s *Service) CreateExperiment(ctx context.Context, a Actor, e Experiment) (Experiment, error) {
	if a.APIKeyID != "" || a.UserID <= 0 {
		return Experiment{}, validation(ctx, "experiments require a user session", "4497b730-8c66-4c1c-b5ac-31a2e66bf6c5")
	}
	if !workloadClassShape.MatchString(e.Baseline) || !workloadClassShape.MatchString(e.Candidate) || e.Baseline == e.Candidate || len(e.ExternalID) == 0 || len(e.ExternalID) > 128 || e.SLOMS <= 0 || e.SLOMS > 86400000 {
		return Experiment{}, validation(ctx, "declare two workload versions, external ID and latency SLO before collecting runs", "5a5b0e1f-d7f5-43c4-8306-1644e6606b20")
	}
	switch e.Basis {
	case "committed_charge", "per_source_estimate", "fallback_estimate", "catalog_estimate", "not_billed_shadow", "not_billed_bypass":
	default:
		return Experiment{}, validation(ctx, "choose a known cost basis", "1a452cd6-3330-48f8-bc60-80c682f2e8e6")
	}
	return s.repo.(ExperimentRepository).CreateExperiment(ctx, a, e)
}
func (s *Service) Compare(ctx context.Context, a Actor, id string) (Comparison, error) {
	if a.APIKeyID != "" || a.UserID <= 0 {
		return Comparison{}, validation(ctx, "experiments require a user session", "cd46584a-d106-40a7-9a29-d44972b536b2")
	}
	if _, err := uuid.Parse(id); err != nil {
		return Comparison{}, validation(ctx, "invalid experiment ID", "f6ddf9f5-f27e-47b5-b899-3e80f46d4d47")
	}
	repo := s.repo.(ExperimentRepository)
	e, err := repo.ReadExperiment(ctx, a, id)
	if err != nil {
		return Comparison{}, err
	}
	b, err := repo.ExperimentRows(ctx, a, e, e.Baseline)
	if err != nil {
		return Comparison{}, err
	}
	c, err := repo.ExperimentRows(ctx, a, e, e.Candidate)
	if err != nil {
		return Comparison{}, err
	}
	out := CompareCohorts(e, b, c)
	if s.now().After(e.CreatedAt.Add(90 * 24 * time.Hour)) {
		out.Reasons = append(out.Reasons, "Experiment exceeds its 90-day collection window")
		out.Promotable = false
	}
	return out, nil
}
func (s *Service) Promote(ctx context.Context, a Actor, id string) (Comparison, error) {
	c, err := s.Compare(ctx, a, id)
	if err != nil {
		return c, err
	}
	if !c.Promotable {
		return c, validation(ctx, "comparison gates did not pass", "2ac8e7ee-6475-486c-af9e-a3cf47c640a9")
	}
	err = s.repo.(ExperimentRepository).PromoteExperiment(ctx, a, c)
	return c, err
}
func summarize(rows []ComparisonRow) Cohort {
	out := Cohort{Runs: len(rows), RunDetails: rows}
	states := map[string]string{}
	latencies := []float64{}
	var executions, priced int64
	for _, r := range rows {
		out.Cost = out.Cost.Add(r.Cost)
		executions += r.Executions
		priced += r.Priced
		if r.DurationMS != nil {
			latencies = append(latencies, *r.DurationMS)
		}
		key := r.ID
		if r.OutcomeID != nil {
			key = fmt.Sprint(*r.OutcomeID)
		}
		state := r.Acceptance
		if r.State == "running" {
			state = "pending"
		}
		if states[key] != "pending" {
			states[key] = state
		}
	}
	for _, state := range states {
		out.Samples++
		switch state {
		case "accepted":
			out.Accepted++
		case "rejected", "reverted":
			out.Failed++
		default:
			out.Pending++
		}
	}
	if out.Accepted > 0 {
		v := out.Cost.Div(decimal.NewFromInt(int64(out.Accepted)))
		out.CostPerAccepted = &v
	}
	if executions > 0 {
		out.Coverage = float64(priced) / float64(executions)
	}
	sort.Float64s(latencies)
	if len(latencies) == len(rows) && len(rows) > 0 {
		p50 := latencies[int(math.Ceil(.5*float64(len(latencies))))-1]
		p95 := latencies[int(math.Ceil(.95*float64(len(latencies))))-1]
		out.P50 = &p50
		out.P95 = &p95
	}
	if len(out.RunDetails) > 100 {
		out.RunDetails = out.RunDetails[:100]
		out.DetailsTruncated = true
	}
	return out
}
func wilson(k, n int) (float64, float64) {
	if n == 0 {
		return 0, 1
	}
	z := 1.959963984540054
	p := float64(k) / float64(n)
	d := 1 + z*z/float64(n)
	center := (p + z*z/(2*float64(n))) / d
	half := z * math.Sqrt(p*(1-p)/float64(n)+z*z/(4*float64(n*n))) / d
	return center - half, center + half
}
func CompareCohorts(e Experiment, b, c []ComparisonRow) Comparison {
	out := Comparison{Experiment: e, Baseline: summarize(b), Candidate: summarize(c), Reasons: []string{}}
	lower, _ := wilson(out.Candidate.Accepted, out.Candidate.Samples)
	_, upper := wilson(out.Baseline.Accepted, out.Baseline.Samples)
	out.QualityLowerBound = lower - upper
	if out.Baseline.Samples < 30 || out.Candidate.Samples < 30 {
		out.Reasons = append(out.Reasons, "At least 30 independent outcomes per cohort are required")
	}
	if out.Baseline.Pending > 0 || out.Candidate.Pending > 0 {
		out.Reasons = append(out.Reasons, "Pending or unlinked work remains")
	}
	if out.Baseline.Coverage < 1 || out.Candidate.Coverage < 1 {
		out.Reasons = append(out.Reasons, "Complete pricing in the declared basis is required")
	}
	if out.QualityLowerBound < -.02 {
		out.Reasons = append(out.Reasons, "95% conservative quality lower bound is below the -2 percentage point tolerance")
	}
	if out.Candidate.P95 == nil || *out.Candidate.P95 > float64(e.SLOMS) {
		out.Reasons = append(out.Reasons, "Candidate p95 does not meet the predeclared latency SLO")
	}
	if out.Baseline.CostPerAccepted == nil || out.Candidate.CostPerAccepted == nil || !out.Baseline.CostPerAccepted.IsPositive() || out.Candidate.CostPerAccepted.GreaterThan(out.Baseline.CostPerAccepted.Mul(decimal.RequireFromString("0.9"))) {
		out.Reasons = append(out.Reasons, "At least 10% cost-per-accepted improvement is required")
	}
	signatures := map[string]bool{}
	outcomes := map[int64]bool{}
	cross := false
	for _, r := range b {
		if r.OutcomeID != nil {
			outcomes[*r.OutcomeID] = true
		}
	}
	for _, r := range append(append([]ComparisonRow{}, b...), c...) {
		signatures[r.AcceptanceDefinition+"|"+r.RubricVersion+"|"+r.Models] = true
		if r.Executions == 0 {
			out.Reasons = append(out.Reasons, "A run has no execution evidence")
			break
		}
	}
	for _, r := range c {
		if r.OutcomeID != nil && outcomes[*r.OutcomeID] {
			cross = true
		}
	}
	if cross {
		out.Reasons = append(out.Reasons, "An outcome appears in both cohorts")
	}
	if len(signatures) != 1 {
		out.Reasons = append(out.Reasons, "Cohorts must have identical acceptance definitions and model sets")
	}
	for sig := range signatures {
		if strings.HasSuffix(sig, "|") {
			out.Reasons = append(out.Reasons, "Model evidence is missing")
		}
	}
	out.Promotable = len(out.Reasons) == 0
	return out
}

func (s *Service) ApprovedModels(ctx context.Context, a Actor, workload string) ([]string, error) {
	return s.repo.(ExperimentRepository).ApprovedModels(ctx, a, workload)
}
