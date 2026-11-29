package outcome

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"tokamak/contract/utils/platformerrors"
)

// Limits a report must respect. They bound the attribution query (a set of
// executions or a window, never both unbounded) and keep the row a fact, not
// a document.
const (
	MaxExecutionIDs  = 500
	MaxWindowDays    = 31
	MaxMetrics       = 32
	MaxExternalIDLen = 256
	MaxTitleLen      = 512
	MaxURLLen        = 1024
	MaxRepoLen       = 256
	// ExecutionLookback bounds how far before occurred_at an execution may lie
	// and still be attributed. The fact table is partitioned by time; this is
	// what lets the attribution query prune partitions instead of scanning the
	// year for 500 ids.
	ExecutionLookback = 31 * 24 * time.Hour
)

var (
	kindShape          = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	sourceShape        = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,31}$`)
	metricKeyShape     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	workloadClassShape = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]{0,63}$`)
)

// Well-known kinds. A reporter may use any name matching the shape; these are
// the ones the console labels and the docs describe.
const (
	KindPRMerged        = "pr_merged"
	KindCommit          = "commit"
	KindTaskCompleted   = "task_completed"
	KindTicketClosed    = "ticket_closed"
	KindReviewCompleted = "review_completed"
	KindDeploy          = "deploy"
	KindCustom          = "custom"
)

// Actor is the reporter, as the signed principal describes it.
type Actor struct {
	OrganizationID int64
	TeamID         int64
	UserID         int64
	APIKeyID       string
}

// Window is a half-open [Start, End) interval of the reporter's usage.
type Window struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// Report is the body of POST /v1/outcomes.
type Report struct {
	ExpectedRevision int64    `json:"expected_revision,omitempty"`
	RevisionReason   string   `json:"revision_reason,omitempty"`
	RunIDs           []string `json:"run_ids,omitempty"`

	Kind          string             `json:"kind"`
	Source        string             `json:"source,omitempty"`
	ExternalID    string             `json:"external_id,omitempty"`
	Repo          string             `json:"repo,omitempty"`
	Ref           string             `json:"ref,omitempty"`
	Title         string             `json:"title,omitempty"`
	URL           string             `json:"url,omitempty"`
	WorkloadClass string             `json:"workload_class,omitempty"`
	Metrics       map[string]float64 `json:"metrics,omitempty"`
	// ExecutionIDs links the outcome to the generations that produced it —
	// the execution_id every inference response carries. Preferred.
	ExecutionIDs []string `json:"execution_ids,omitempty"`
	// Window links it to the reporter's usage in an interval instead, for
	// tooling that did not keep execution ids (an agent session, a CI job).
	Window *Window `json:"window,omitempty"`
	// OccurredAt defaults to now.
	OccurredAt *time.Time `json:"occurred_at,omitempty"`
}

func validation(ctx context.Context, msg, id string) error {
	return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, msg, nil, id)
}

// normalize trims, lower-cases what is case-insensitive, defaults source and
// occurred_at, and validates every field against the same shapes the schema's
// CHECK constraints enforce, so a bad report is a 400 with a reason rather than
// a database error.
func (r *Report) normalize(ctx context.Context, now time.Time) error {
	r.Kind = strings.ToLower(strings.TrimSpace(r.Kind))
	if !kindShape.MatchString(r.Kind) {
		return validation(ctx, "kind is required: lower snake case, up to 32 characters (pr_merged, task_completed, ticket_closed, …)", "4d2f7a90-1b3e-4c65-9d8a-0e7f1b2c3d4e")
	}
	r.Source = strings.ToLower(strings.TrimSpace(r.Source))
	if r.Source == "" {
		r.Source = "api"
	}
	if !sourceShape.MatchString(r.Source) {
		return validation(ctx, "source must be lower case, up to 32 characters (github_action, cli, api, …)", "9a1c3e5f-7b2d-4f60-8e91-2c4a6b8d0f13")
	}
	r.ExternalID = strings.TrimSpace(r.ExternalID)
	if len(r.ExternalID) > MaxExternalIDLen {
		return validation(ctx, fmt.Sprintf("external_id must be at most %d characters", MaxExternalIDLen), "b3e5d7f9-1a2c-4e68-9f0b-3d5c7e9a1b2f")
	}
	r.Repo, r.Ref, r.Title, r.URL = strings.TrimSpace(r.Repo), strings.TrimSpace(r.Ref), strings.TrimSpace(r.Title), strings.TrimSpace(r.URL)
	if len(r.Repo) > MaxRepoLen || len(r.Ref) > MaxRepoLen {
		return validation(ctx, fmt.Sprintf("repo and ref must be at most %d characters", MaxRepoLen), "c4f6e8a0-2b3d-4f71-a01c-4e6d8f0b2c3a")
	}
	if len(r.Title) > MaxTitleLen {
		return validation(ctx, fmt.Sprintf("title must be at most %d characters", MaxTitleLen), "d5a7f9b1-3c4e-4082-b12d-5f7e9a1c3d4b")
	}
	if len(r.URL) > MaxURLLen || (r.URL != "" && !strings.HasPrefix(r.URL, "https://") && !strings.HasPrefix(r.URL, "http://")) {
		return validation(ctx, "url must be an http(s) URL of at most 1024 characters", "e6b8a0c2-4d5f-4193-c23e-6a8f0b2d4e5c")
	}
	r.WorkloadClass = strings.ToLower(strings.TrimSpace(r.WorkloadClass))
	if r.WorkloadClass != "" && !workloadClassShape.MatchString(r.WorkloadClass) {
		return validation(ctx, "workload_class must match ^[a-z0-9][a-z0-9._:/-]{0,63}$", "f7c9b1d3-5e60-42a4-d34f-7b9a1c3e5f6d")
	}
	if len(r.Metrics) > MaxMetrics {
		return validation(ctx, fmt.Sprintf("metrics may carry at most %d keys", MaxMetrics), "08d0c2e4-6f71-43b5-e45a-8c0b2d4f6a7e")
	}
	for k, v := range r.Metrics {
		if !metricKeyShape.MatchString(k) {
			return validation(ctx, fmt.Sprintf("metric %q: keys are lower snake case, up to 64 characters", k), "19e1d3f5-7a82-44c6-f56b-9d1c3e5a7b8f")
		}
		if !finite(v) {
			return validation(ctx, fmt.Sprintf("metric %q must be a finite number", k), "2af2e4a6-8b93-45d7-a67c-0e2d4f6b8c90")
		}
	}
	if r.OccurredAt == nil {
		t := now
		r.OccurredAt = &t
	}
	if r.OccurredAt.After(now.Add(time.Hour)) {
		return validation(ctx, "occurred_at may not be in the future", "3b03f5b7-9ca4-46e8-b78d-1f3e5a7c9d01")
	}
	if len(r.ExecutionIDs) > MaxExecutionIDs {
		return validation(ctx, fmt.Sprintf("execution_ids may name at most %d executions; report the rest as a second outcome or use a window", MaxExecutionIDs), "4c14a6c8-adb5-47f9-c89e-2a4f6b8d0e12")
	}
	runSeen := make(map[string]bool, len(r.RunIDs))
	runIDs := make([]string, 0, len(r.RunIDs))
	for _, raw := range r.RunIDs {
		id, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil {
			return validation(ctx, "invalid run ID", "13587044-2329-4e32-bd19-1863e3b5f4eb")
		}
		if normalized := id.String(); !runSeen[normalized] {
			runSeen[normalized] = true
			runIDs = append(runIDs, normalized)
		}
	}
	r.RunIDs = runIDs
	seen := make(map[string]bool, len(r.ExecutionIDs))
	ids := make([]string, 0, len(r.ExecutionIDs))
	for _, raw := range r.ExecutionIDs {
		id, err := uuid.Parse(strings.TrimSpace(raw))
		if err != nil {
			return validation(ctx, fmt.Sprintf("execution_ids: %q is not a UUID (use the execution_id from the inference response)", raw), "5d25b7d9-bec6-480a-d90f-3b5a7c9e1f23")
		}
		s := id.String()
		if !seen[s] {
			seen[s] = true
			ids = append(ids, s)
		}
	}
	r.ExecutionIDs = ids
	if r.Window != nil {
		if r.Window.End.IsZero() || r.Window.Start.IsZero() || !r.Window.End.After(r.Window.Start) {
			return validation(ctx, "window.start and window.end are required and end must be after start", "6e36c8ea-cfd7-491b-ea10-4c6b8d0f2a34")
		}
		if r.Window.End.Sub(r.Window.Start) > MaxWindowDays*24*time.Hour {
			return validation(ctx, fmt.Sprintf("window may span at most %d days", MaxWindowDays), "7f47d9fb-d0e8-4a2c-fb21-5d7c9e1a3b45")
		}
		if len(r.ExecutionIDs) > 0 {
			return validation(ctx, "give execution_ids or a window, not both: attribution has one method per outcome", "8058eaac-e1f9-4b3d-ac32-6e8d0f2b4c56")
		}
	}
	return nil
}

// linkage says which attribution the normalized report asks for.
func (r *Report) linkage() Attribution {
	if len(r.RunIDs) > 0 {
		return AttributionRuns
	}
	switch {
	case len(r.ExecutionIDs) > 0:
		return AttributionExecutions
	case r.Window != nil:
		return AttributionWindow
	default:
		return AttributionNone
	}
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func optionalID(v int64) *int64 {
	if v <= 0 {
		return nil
	}
	return &v
}
