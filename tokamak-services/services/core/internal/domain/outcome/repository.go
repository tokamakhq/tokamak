package outcome

import (
	"context"
	"time"

	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/tokenusage"
)

// ListQuery pages one reporter's outcomes.
type ListQuery struct {
	Start  time.Time
	End    time.Time
	Kind   string
	Limit  int
	Offset int
}

// GroupRow is one row of an aggregate: by kind, or by workload class.
type GroupRow struct {
	Key               string          `json:"key"`
	Count             int64           `json:"count"`
	AttributedCostUSD decimal.Decimal `json:"attributed_cost_usd"`
	AttributedTokens  int64           `json:"attributed_tokens"`
	LinesChanged      float64         `json:"lines_changed"`
	// CostPerOutcome is attributed cost ÷ count; CostPerKLOC is attributed
	// cost ÷ (lines changed ÷ 1000). Nil when the divisor is zero.
	CostPerOutcome *decimal.Decimal `json:"cost_per_outcome"`
	CostPerKLOC    *decimal.Decimal `json:"cost_per_kloc"`
}

// Aggregate is what the outcomes table says about one scope and window.
type Aggregate struct {
	Count              int64
	AttributedCostUSD  decimal.Decimal
	AttributedTokens   int64
	AttributedRequests int64
	// Attributed counts the outcomes whose attribution is not "none".
	Attributed      int64
	ByKind          []GroupRow
	ByWorkloadClass []GroupRow
	Metrics         map[string]float64
}

// Repository is the persistence port.
type Repository interface {
	// Upsert inserts the outcome or, when (organization, kind, external_id)
	// already exists, replaces that row's report and attribution. On return o
	// carries the stored row and created says whether it was new.
	Upsert(ctx context.Context, o *Outcome) (created bool, err error)
	// ListByReporter is the reporter's own outcomes (their user, or the key
	// they hold), newest first.
	ListByReporter(ctx context.Context, actor Actor, q ListQuery) ([]Outcome, int64, error)
	// AttributeExecutions sums the fact table over the named executions inside
	// the organization, bounded to [since, until).
	AttributeExecutions(ctx context.Context, orgID int64, executionIDs []string, since, until time.Time) (Attributed, error)
	// AttributeWindow sums the reporter's own usage inside the organization
	// over [start, end): by key when the reporter is a key, else by user.
	AttributeWindow(ctx context.Context, actor Actor, start, end time.Time) (Attributed, error)
	// Aggregate reads the outcomes inside an analytics scope and window.
	Aggregate(ctx context.Context, scope tokenusage.AnalyticsScope, start, end time.Time) (Aggregate, error)
	// Recent lists the newest outcomes inside the scope and window.
	Recent(ctx context.Context, scope tokenusage.AnalyticsScope, start, end time.Time, limit int) ([]Outcome, error)
}
