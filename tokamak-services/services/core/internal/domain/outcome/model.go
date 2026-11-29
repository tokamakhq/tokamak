// Package outcome records what AI spend PRODUCED — the Tokamak half of the
// Tokenomics Foundation's "link spend to business outcomes".
//
// Metering answers what a request cost. An outcome is a business event a
// customer's own tooling reports — a merged pull request, a closed ticket, a
// completed agent task — with the executions or the usage window that produced
// it. Attribution (how much of the metered spend that outcome consumed) is
// computed once, when the outcome is reported, and stored on the row; the
// analytics value view then divides spend by outcomes without touching the
// partitioned fact table.
//
// Outcomes are NOT a dimension of token_usage. The rollups' conflict keys are
// frozen, and a usage row cannot know at write time which future outcome it
// will belong to. This is a separate fact with its own table.
package outcome

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/lib/pq"
	"github.com/shopspring/decimal"
)

// Attribution says how the attributed_* figures on an outcome were computed.
type Attribution string

const (
	// AttributionNone: the report carried no linkage; the outcome counts, its
	// spend is unknown.
	AttributionNone Attribution = "none"
	// AttributionRuns: asynchronously projected from the linked workload runs.
	AttributionRuns Attribution = "runs"
	// AttributionExecutions: the sum over the execution ids the report named.
	AttributionExecutions Attribution = "executions"
	// AttributionWindow: the sum over the reporter's own usage inside the
	// window the report named.
	AttributionWindow Attribution = "window"
)

// Metrics is a flat object of numbers: loc_added, loc_deleted, files_changed,
// tests_added, review_comments, quality_score, story_points, … Numeric so they
// sum; flat so a report cannot smuggle a document in. Stored as jsonb.
type Metrics map[string]float64

// Value implements driver.Valuer: an empty map is `{}`, never NULL.
func (m Metrics) Value() (driver.Value, error) {
	if len(m) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// Scan implements sql.Scanner for the jsonb column; pgx hands jsonb back as
// either bytes or text depending on the code path, so both are accepted.
func (m *Metrics) Scan(src any) error {
	if src == nil {
		*m = Metrics{}
		return nil
	}
	var raw []byte
	switch v := src.(type) {
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		return fmt.Errorf("outcome.Metrics: cannot scan %T", src)
	}
	out := map[string]float64{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return fmt.Errorf("outcome.Metrics: %w", err)
		}
	}
	*m = out
	return nil
}

// LinesChanged is the metric the "cost per thousand lines" figure divides by:
// loc_added + loc_deleted, when the reporter provided either.
func (m Metrics) LinesChanged() float64 {
	return m["loc_added"] + m["loc_deleted"]
}

// Keys returns the metric names in a stable order, for tests and listings.
func (m Metrics) Keys() []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Outcome is one reported business outcome and the spend attributed to it.
//
// Reporter identity — organization, team, user, API key — is the CREDENTIAL's,
// taken from the signed principal at report time, never from the body.
type Outcome struct {
	ReporterNS       string   `json:"reporter_ns"`
	Revision         int64    `json:"revision"`
	ExpectedRevision int64    `json:"-" gorm:"-"`
	RevisionReason   string   `json:"-" gorm:"-"`
	PayloadHash      string   `json:"-"`
	AttributionState string   `json:"attribution_state"`
	AcceptanceStatus string   `json:"acceptance_status"`
	RubricVersion    string   `json:"rubric_version"`
	RunIDs           []string `json:"run_ids,omitempty" gorm:"-"`

	ID             int64   `gorm:"primaryKey;autoIncrement" json:"id"`
	OrganizationID int64   `gorm:"column:organization_id" json:"organization_id"`
	TeamID         *int64  `gorm:"column:team_id" json:"team_id,omitempty"`
	UserID         *int64  `gorm:"column:user_id" json:"user_id,omitempty"`
	APIKeyID       *string `gorm:"column:api_key_id;type:uuid" json:"api_key_id,omitempty"`

	// Kind is the outcome's class: pr_merged, commit, task_completed,
	// ticket_closed, review_completed, deploy, custom … lower snake case, and
	// the reporter's to define beyond the documented set.
	Kind string `gorm:"column:kind" json:"kind"`
	// Source names the reporter: github_action, gitlab_ci, cli, api, …
	Source string `gorm:"column:source" json:"source"`
	// ExternalID is the idempotency key inside (organization, kind): a report
	// that names the same one updates the row instead of adding another.
	ExternalID    *string `gorm:"column:external_id" json:"external_id,omitempty"`
	Repo          *string `gorm:"column:repo" json:"repo,omitempty"`
	Ref           *string `gorm:"column:ref" json:"ref,omitempty"`
	Title         *string `gorm:"column:title" json:"title,omitempty"`
	URL           *string `gorm:"column:url" json:"url,omitempty"`
	WorkloadClass *string `gorm:"column:workload_class" json:"workload_class,omitempty"`
	Metrics       Metrics `gorm:"column:metrics;type:jsonb" json:"metrics"`

	// Linkage: the executions that produced the outcome, or the window of the
	// reporter's usage that did. Attribution records which one was used.
	ExecutionIDs pq.StringArray `gorm:"column:execution_ids;type:uuid[]" json:"execution_ids,omitempty"`
	WindowStart  *time.Time     `gorm:"column:window_start" json:"window_start,omitempty"`
	WindowEnd    *time.Time     `gorm:"column:window_end" json:"window_end,omitempty"`

	Attribution        Attribution     `gorm:"column:attribution" json:"attribution"`
	AttributedCostUSD  decimal.Decimal `gorm:"column:attributed_cost_usd;type:numeric(24,12)" json:"attributed_cost_usd"`
	AttributedTokens   int64           `gorm:"column:attributed_tokens" json:"attributed_tokens"`
	AttributedRequests int64           `gorm:"column:attributed_requests" json:"attributed_requests"`

	OccurredAt time.Time `gorm:"column:occurred_at" json:"occurred_at"`
	CreatedAt  time.Time `gorm:"column:created_at;autoCreateTime" json:"created_at"`
	UpdatedAt  time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updated_at"`
}

// TableName is the schema table.
func (Outcome) TableName() string { return "usage_outcomes" }

// Attributed is what the fact table says a set of executions, or a window of
// one reporter's usage, cost.
type Attributed struct {
	CostUSD  decimal.Decimal
	Tokens   int64
	Requests int64
}

// ratio is n/d as a 6-place decimal, or nil when d is zero — the value view
// never prints a division by nothing as a zero, because "spend per outcome"
// with no outcomes is not zero dollars, it is undefined.
func ratio(n decimal.Decimal, d decimal.Decimal) *decimal.Decimal {
	if d.IsZero() {
		return nil
	}
	r := n.Div(d).Round(6)
	return &r
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }
