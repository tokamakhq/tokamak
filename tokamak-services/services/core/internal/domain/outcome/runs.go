package outcome

import (
	"context"
	"fmt"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"strings"
	"time"
)

// Namespace is derived exclusively from the authenticated principal.
func (a Actor) Namespace() string {
	if a.APIKeyID != "" {
		return "key:" + a.APIKeyID
	}
	return fmt.Sprintf("user:%d", a.UserID)
}

type Run struct {
	ID             string     `json:"id" gorm:"type:uuid"`
	OrganizationID int64      `json:"organization_id"`
	ReporterNS     string     `json:"reporter_ns"`
	UserID         int64      `json:"user_id"`
	APIKeyID       *string    `json:"api_key_id,omitempty" gorm:"type:uuid"`
	ExternalID     string     `json:"external_id"`
	Workload       string     `json:"workload"`
	Acceptance     string     `json:"acceptance"`
	State          string     `json:"state"`
	StartedAt      time.Time  `json:"started_at"`
	EndedAt        *time.Time `json:"ended_at,omitempty"`
}

func (Run) TableName() string { return "workload_runs" }

type RunReport struct {
	SchemaVersion     string                     `json:"schema_version"`
	Details           []RunExecution             `json:"execution_details"`
	DetailsTruncated  bool                       `json:"details_truncated"`
	Children          []ProviderChild            `json:"provider_children"`
	ChildrenTruncated bool                       `json:"children_truncated"`
	OutcomeStatus     *string                    `json:"outcome_status"`
	Run               Run                        `json:"run"`
	Executions        int64                      `json:"executions"`
	Tokens            int64                      `json:"tokens"`
	Costs             map[string]decimal.Decimal `json:"costs_by_basis"`
	SupplierEstimate  decimal.Decimal            `json:"supplier_estimate_usd"`
	PricedExecutions  int64                      `json:"priced_executions"`
}
type RunInput struct {
	ExternalID string `json:"external_id"`
	Workload   string `json:"workload"`
	Acceptance string `json:"acceptance"`
}
type RunRepository interface {
	LookupRun(context.Context, Actor, string) (Run, error)
	BeginRun(context.Context, Actor, RunInput) (Run, error)
	ReadRun(context.Context, Actor, string) (RunReport, error)
	EndRun(context.Context, Actor, string, string) (RunReport, error)
	ReconcileOutcomes(context.Context, int) error
}

func (s *Service) BeginRun(ctx context.Context, a Actor, in RunInput) (Run, error) {
	in.ExternalID = strings.TrimSpace(in.ExternalID)
	in.Workload = strings.TrimSpace(in.Workload)
	in.Acceptance = strings.TrimSpace(in.Acceptance)
	if a.OrganizationID <= 0 || (a.APIKeyID == "" && a.UserID <= 0) || len(in.ExternalID) == 0 || len(in.ExternalID) > 256 || !workloadClassShape.MatchString(in.Workload) || len(in.Acceptance) == 0 || len(in.Acceptance) > 512 {
		return Run{}, validation(ctx, "external_id, workload and acceptance definition are required", "e040e86b-788b-4aa1-950c-68e1a31a4aca")
	}
	repo, ok := s.repo.(RunRepository)
	if !ok {
		return Run{}, fmt.Errorf("workload run repository is unavailable")
	}
	return repo.BeginRun(ctx, a, in)
}
func (s *Service) ReadRun(ctx context.Context, a Actor, id string) (RunReport, error) {
	if _, err := uuid.Parse(id); err != nil {
		return RunReport{}, validation(ctx, "invalid run id", "c4342445-805b-4504-9a14-c0eb8cc53a6d")
	}
	repo, ok := s.repo.(RunRepository)
	if !ok {
		return RunReport{}, fmt.Errorf("workload run repository is unavailable")
	}
	return repo.ReadRun(ctx, a, id)
}
func (s *Service) EndRun(ctx context.Context, a Actor, id, state string) (RunReport, error) {
	if state != "completed" && state != "failed" {
		return RunReport{}, validation(ctx, "state must be completed or failed", "73d08323-ac40-40a4-af9a-209fd36c1eeb")
	}
	if _, err := uuid.Parse(id); err != nil {
		return RunReport{}, validation(ctx, "invalid run id", "b56a4182-433a-4b51-9121-c6d013c324e2")
	}
	repo, ok := s.repo.(RunRepository)
	if !ok {
		return RunReport{}, fmt.Errorf("workload run repository is unavailable")
	}
	return repo.EndRun(ctx, a, id, state)
}

// Reconcile is restart-safe: the repository claims durable queue rows inside
// the same transaction as their refreshed projection.
func (s *Service) Reconcile(ctx context.Context) error {
	repo, ok := s.repo.(RunRepository)
	if !ok {
		return fmt.Errorf("workload run repository is unavailable")
	}
	return repo.ReconcileOutcomes(ctx, 100)
}

// Quantities are normalized metering evidence. Original provider payloads are not retained.
// Reasoning tokens are a subset of output and are not added to totals.
type RunExecution struct {
	ExecutionID         string          `json:"execution_id"`
	Model               string          `json:"model"`
	Provider            string          `json:"provider"`
	PromptTokens        int64           `json:"input_tokens"`
	CompletionTokens    int64           `json:"output_tokens"`
	CacheReadTokens     int64           `json:"cache_read_tokens"`
	CacheCreationTokens int64           `json:"cache_creation_tokens"`
	UsageReported       *bool           `json:"usage_reported"`
	CostBasis           string          `json:"cost_basis"`
	EstimatedCostUSD    decimal.Decimal `json:"cost_usd"`
	PricingVersion      *string         `json:"pricing_version"`
	DurationMS          *int64          `json:"duration_ms"`
	CreatedAt           time.Time       `json:"created_at"`
}
type ProviderChild struct {
	ExecutionID    string           `json:"execution_id"`
	ChildSeq       int              `json:"child_seq"`
	ProviderKey    string           `json:"provider"`
	ProviderModel  string           `json:"model"`
	EvidenceKind   string           `json:"evidence_kind"`
	Outcome        string           `json:"outcome"`
	Billable       bool             `json:"billable"`
	RatedActual    *decimal.Decimal `json:"rated_actual"`
	PricingVersion string           `json:"pricing_version"`
}

// Admission reads only run ownership/state. It never aggregates usage on the inference path.
func (s *Service) RunForAdmission(ctx context.Context, a Actor, id string) (Run, error) {
	if _, err := uuid.Parse(id); err != nil {
		return Run{}, validation(ctx, "invalid run id", "ab2e2e2b-4917-46ba-b28d-34fc6722789a")
	}
	repo, ok := s.repo.(RunRepository)
	if !ok {
		return Run{}, fmt.Errorf("workload run repository is unavailable")
	}
	return repo.LookupRun(ctx, a, id)
}
