package tokenusage

import (
	"context"
	"time"

	"github.com/shopspring/decimal"
)

// This file is the usage analytics API (analytics A10): ONE query family that
// every scope level — the caller, one API key, a team, an organization, the
// platform — reads through. The level is a predicate (AnalyticsScope), not a
// separate handler family, so a team and an organization answer the same
// questions in the same shapes and the frontend renders them with one kit.
//
// Aggregates read the rollups (token_usage_5min / token_usage_daily); only the
// request-grade questions the rollups cannot answer — outcomes, latency,
// cache tokens, the raw listing — touch token_usage, and each of those is
// bounded by the same indexed scope columns the fact table already carries.

// AnalyticsScope is the boundary a query is confined to plus the optional
// dimension filters inside it. Every field is a conjunct; the zero value is
// the whole platform.
//
// A nil pointer means "any"; a pointer to zero means "unattributed" (the
// rollups store 0 / the all-zeros UUID for rows recorded without that
// dimension, the raw table stores NULL). APIKeyID follows the v2 filter
// vocabulary: "" any, KeyFilterUnattributed, or a UUID.
type AnalyticsScope struct {
	UserID         string
	OrganizationID *uint
	TeamID         *uint
	// TeamIDs widens TeamID to a SET: the team and every team beneath it
	// (`include_descendants=true`). When non-empty it replaces
	// TeamID in every predicate; TeamID is kept alongside so callers that
	// need "which team was asked for" (rosters, digests) still know.
	TeamIDs  []uint
	APIKeyID string
	Model    string
	Provider string
	// AgentID narrows to one agent identity as recorded at request time:
	// "" any, UnattributedBreakdownKey for rows recorded without an
	// assignment, or a validated agentattr identity. The rollups do not carry
	// it, so a query with an agent filter is answered from the fact table and
	// is bounded to MaxReliabilitySpan by the handler.
	AgentID string
	// Tag narrows to the requests carrying one caller X-Tokamak-Tag label:
	// "" any, UnattributedBreakdownKey for untagged requests, or a
	// tag in usagemeta.NormalizeTag form. Labels only: it narrows inside the
	// scope above and never widens it. Like AgentID it has no rollup column,
	// so a tag-filtered query reads the fact table, bounded to
	// MaxReliabilitySpan by the handler.
	Tag string
	// Client narrows client-session reads (Insights) to one coding tool as the
	// telemetry names it ("claude-code", "codex-cli", …). The billing rollups
	// carry no client, so the token-usage readers ignore it.
	Client string
}

// ReadsFactTable reports whether the scope carries a predicate only the raw
// fact table can answer, so the rollup readers must fall back to it.
func (s AnalyticsScope) ReadsFactTable() bool {
	return s.AgentID != "" || s.Tag != ""
}

// AnalyticsQuery is a scope over a half-open time window [StartDate, EndDate).
type AnalyticsQuery struct {
	Scope     AnalyticsScope
	StartDate time.Time
	EndDate   time.Time
}

// AnalyticsTotals is the rollup-grade aggregate over one window.
type AnalyticsTotals struct {
	RequestCount          int64           `json:"request_count"`
	TotalPromptTokens     int64           `json:"total_prompt_tokens"`
	TotalCompletionTokens int64           `json:"total_completion_tokens"`
	TotalTokens           int64           `json:"total_tokens"`
	EstimatedCostUSD      decimal.Decimal `json:"estimated_cost_usd"`
	// ActiveUsers / ActiveKeys / ActiveModels are distinct counts of the
	// rollup dimensions inside the scope. ActiveKeys excludes the
	// unattributed sentinel: session traffic is not a key. ActiveUsers counts
	// people; an organization's agents are ActiveAgents.
	ActiveUsers  int64 `json:"active_users"`
	ActiveAgents int64 `json:"active_agents"`
	ActiveKeys   int64 `json:"active_keys"`
	ActiveModels int64 `json:"active_models"`
}

// AnalyticsSummary pairs the window's totals with the window of equal length
// immediately before it, so a dashboard can show direction without a second
// round trip.
type AnalyticsSummary struct {
	Period         Period          `json:"period"`
	PreviousPeriod Period          `json:"previous_period"`
	Current        AnalyticsTotals `json:"current"`
	Previous       AnalyticsTotals `json:"previous"`
}

// AnalyticsReliability is the request-grade aggregate the rollups cannot
// carry: outcomes, latency percentiles and cache traffic, read from the raw
// fact table. Latency fields are nil when no row in the window measured them.
type AnalyticsReliability struct {
	RequestCount        int64             `json:"request_count"`
	ErrorCount          int64             `json:"error_count"`
	ErrorRate           float64           `json:"error_rate"`
	StreamCount         int64             `json:"stream_count"`
	CacheReadTokens     int64             `json:"cache_read_tokens"`
	CacheCreationTokens int64             `json:"cache_creation_tokens"`
	AvgDurationMS       *float64          `json:"avg_duration_ms"`
	P50DurationMS       *float64          `json:"p50_duration_ms"`
	P95DurationMS       *float64          `json:"p95_duration_ms"`
	P99DurationMS       *float64          `json:"p99_duration_ms"`
	AvgTTFTMS           *float64          `json:"avg_ttft_ms"`
	P95TTFTMS           *float64          `json:"p95_ttft_ms"`
	Errors              []ErrorClassCount `json:"errors"`
}

// ErrorClassCount is one error class and how often it occurred.
type ErrorClassCount struct {
	ErrorClass string `json:"error_class"`
	Count      int64  `json:"count"`
}

// ReliabilityPoint is one bucket of the outcome/latency time-series.
type ReliabilityPoint struct {
	BucketTime    time.Time `json:"bucket_time"`
	RequestCount  int64     `json:"request_count"`
	ErrorCount    int64     `json:"error_count"`
	AvgDurationMS *float64  `json:"avg_duration_ms"`
	P95DurationMS *float64  `json:"p95_duration_ms"`
	// The column tag pins the name gorm would otherwise derive as avg_ttftms.
	AvgTTFTMS *float64 `json:"avg_ttft_ms" gorm:"column:avg_ttft_ms"`
}

// BreakdownDimension names a rollup dimension a scope can be grouped by.
type BreakdownDimension string

const (
	BreakdownModel        BreakdownDimension = "model"
	BreakdownProvider     BreakdownDimension = "provider"
	BreakdownAPIKey       BreakdownDimension = "api_key"
	BreakdownUser         BreakdownDimension = "user"
	BreakdownTeam         BreakdownDimension = "team"
	BreakdownOrganization BreakdownDimension = "organization"
	// BreakdownWorkloadClass groups by the caller-declared workload class. It is
	// read from the fact table, not the rollups.
	BreakdownWorkloadClass BreakdownDimension = "workload_class"
	// BreakdownAgent groups by the API key's manual agent classification as
	// recorded at request time. Fact-table only, like workload class;
	// the row Key is the stable agent identity, and rows recorded without an
	// assignment fold into UnattributedBreakdownKey.
	BreakdownAgent BreakdownDimension = "agent"
	// BreakdownTag groups by caller X-Tokamak-Tag labels. Fact-table
	// only. A request carrying two tags counts under both, so tag rows do not
	// sum to the scope total; untagged rows fold into UnattributedBreakdownKey.
	BreakdownTag BreakdownDimension = "tag"
)

// ParseBreakdownDimension accepts the wire vocabulary; ok is false otherwise.
func ParseBreakdownDimension(raw string) (BreakdownDimension, bool) {
	switch BreakdownDimension(raw) {
	case BreakdownModel, BreakdownProvider, BreakdownAPIKey, BreakdownUser, BreakdownTeam, BreakdownOrganization, BreakdownWorkloadClass, BreakdownAgent, BreakdownTag:
		return BreakdownDimension(raw), true
	}
	return "", false
}

// ReadsFactTable reports whether a dimension lives only on token_usage (no
// rollup column), so its breakdown and grouped series scan the fact table and
// are bounded to MaxReliabilitySpan.
func (d BreakdownDimension) ReadsFactTable() bool {
	return d == BreakdownWorkloadClass || d == BreakdownAgent || d == BreakdownTag
}

// BreakdownSort orders a breakdown; the wire vocabulary is the field name.
type BreakdownSort string

const (
	BreakdownSortTokens   BreakdownSort = "tokens"
	BreakdownSortCost     BreakdownSort = "cost"
	BreakdownSortRequests BreakdownSort = "requests"
)

// ParseBreakdownSort accepts the wire vocabulary, defaulting to tokens.
func ParseBreakdownSort(raw string) (BreakdownSort, bool) {
	switch BreakdownSort(raw) {
	case "":
		return BreakdownSortTokens, true
	case BreakdownSortTokens, BreakdownSortCost, BreakdownSortRequests:
		return BreakdownSort(raw), true
	}
	return "", false
}

// UnattributedBreakdownKey is the Key a breakdown row carries when the
// dimension was not recorded (session traffic for keys, no team, no org).
// It doubles as the filter value that selects those rows again, which is
// what lets a dashboard drill into "everything without a team".
const UnattributedBreakdownKey = KeyFilterUnattributed

// BreakdownRow is one group of a breakdown. Label is resolved where core owns
// the entity — a user's email, a team's or organization's name — and empty
// otherwise (API keys are auth's; the client labels them from its own key
// listing).
type BreakdownRow struct {
	Key                   string          `json:"key"`
	Label                 string          `json:"label"`
	RequestCount          int64           `json:"request_count"`
	TotalPromptTokens     int64           `json:"total_prompt_tokens"`
	TotalCompletionTokens int64           `json:"total_completion_tokens"`
	TotalTokens           int64           `json:"total_tokens"`
	EstimatedCostUSD      decimal.Decimal `json:"estimated_cost_usd"`
	LastActiveAt          time.Time       `json:"last_active_at"`

	// PrincipalKind is "agent" on a member row whose principal is one of the
	// organization's agents (service accounts), whose Label is
	// then the agent's name. Omitted for people and for other dimensions.
	PrincipalKind string `json:"principal_kind,omitempty"`
}

// PrincipalKindAgent marks a row, member or session whose principal is an
// organization's agent rather than a person.
const PrincipalKindAgent = "agent"

// BreakdownPage is one page of a breakdown; Total counts distinct keys so the
// client can paginate high-cardinality dimensions (members) without loading
// them all.
type BreakdownPage struct {
	OrganizationID *uint              `json:"organization_id,omitempty"`
	Dimension      BreakdownDimension `json:"dimension"`
	Rows           []BreakdownRow     `json:"rows"`
	Total          int64              `json:"total"`
	Limit          int                `json:"limit"`
	Offset         int                `json:"offset"`
}

// GroupedSeriesPoint is one bucket of one group of a grouped time-series
// (tokens by model over time). Key follows BreakdownRow.Key.
type GroupedSeriesPoint struct {
	ActivityPoint
	Key string `json:"key"`
}

// AnalyticsSeries is a time-series response carrying the granularity that
// was actually used, since the handler may derive it from the window.
type AnalyticsSeries struct {
	Granularity ActivityGranularity  `json:"granularity"`
	GroupBy     BreakdownDimension   `json:"group_by,omitempty"`
	Points      []ActivityPoint      `json:"points"`
	Groups      []GroupedSeriesPoint `json:"groups,omitempty"`
}

// ReliabilitySeries is the outcome/latency time-series with its granularity.
type ReliabilitySeries struct {
	Granularity ActivityGranularity `json:"granularity"`
	Points      []ReliabilityPoint  `json:"points"`
}

// DefaultAnalyticsGranularity picks the bucket a window renders legibly at:
// 5-minute buckets up to two days, hours up to two weeks, days beyond.
func DefaultAnalyticsGranularity(start, end time.Time) ActivityGranularity {
	span := end.Sub(start)
	switch {
	case span <= 48*time.Hour:
		return Activity5Min
	case span <= 14*24*time.Hour:
		return ActivityHour
	default:
		return ActivityDay
	}
}

// MaxAnalyticsSpan bounds a window per granularity so one request cannot
// demand tens of thousands of buckets: 5-minute buckets over a month are
// ~8.6k points, hours over a year ~8.8k.
func MaxAnalyticsSpan(g ActivityGranularity) time.Duration {
	switch g {
	case Activity5Min:
		return 31 * 24 * time.Hour
	case ActivityHour:
		return 366 * 24 * time.Hour
	default:
		return 366 * 24 * time.Hour
	}
}

// MinAnalyticsSpan is the shortest window the family answers. The finest
// rollup is five minutes, so a sub-minute window has no honest answer, and
// PreviousWindow's one-second adjacency needs a window it cannot swallow.
const MinAnalyticsSpan = time.Minute

// MaxReliabilitySpan bounds the window the reliability endpoints answer.
// Unlike the aggregate figures, which read the pre-summarised rollups,
// reliability reads the raw token_usage table with ordered-set percentile
// aggregates (a sort over every matched row), so a year-long window is a
// year-long scan on every request — cheap for the caller, not for the
// database, and reachable from the low-privilege self and org-member
// surfaces. Ninety-two days covers the longest preset (90 days) with slack;
// a longer window still gets its rollup-backed totals and series, just not
// the raw-scan reliability figures.
const MaxReliabilitySpan = 92 * 24 * time.Hour

// ReliabilityAvailable reports whether a window is short enough for the
// reliability endpoints. The frontend checks the same bound so it skips the
// request rather than showing an error.
func ReliabilityAvailable(start, end time.Time) bool {
	return end.Sub(start) <= MaxReliabilitySpan
}

// MaxUnalignedAnalyticsSpan bounds a window whose bounds do not sit on UTC
// day edges. Such a window is answered from the 5-minute rollup (a daily
// bucket cannot express "from noon"), and a year of 5-minute rows across a
// busy organization is not a dashboard query. Date-only bounds get the full
// MaxAnalyticsSpan.
const MaxUnalignedAnalyticsSpan = 31 * 24 * time.Hour

// DayAligned reports whether both exclusive window edges are UTC midnights.
func DayAligned(start, end time.Time) bool {
	return start.Equal(start.UTC().Truncate(24*time.Hour)) && end.Equal(end.UTC().Truncate(24*time.Hour))
}

// PreviousWindow is the adjacent half-open window of equal duration.
func PreviousWindow(start, end time.Time) (time.Time, time.Time) {
	return start.Add(-end.Sub(start)), start
}

// GetAnalyticsSummary reads the scope's totals for the window and for the
// window before it.
func (s *Service) GetAnalyticsSummary(ctx context.Context, q AnalyticsQuery) (*AnalyticsSummary, error) {
	current, err := s.repo.GetAnalyticsTotals(ctx, q)
	if err != nil {
		return nil, err
	}
	prevStart, prevEnd := PreviousWindow(q.StartDate, q.EndDate)
	previous, err := s.repo.GetAnalyticsTotals(ctx, AnalyticsQuery{Scope: q.Scope, StartDate: prevStart, EndDate: prevEnd})
	if err != nil {
		return nil, err
	}
	return &AnalyticsSummary{
		Period:         Period{StartDate: q.StartDate, EndDate: q.EndDate},
		PreviousPeriod: Period{StartDate: prevStart, EndDate: prevEnd},
		Current:        current,
		Previous:       previous,
	}, nil
}

// GetAnalyticsSeries reads the scope's activity time-series, grouped by a
// dimension when groupBy is set (top N groups by tokens; the rest are left to
// the client to fold into "other" from the ungrouped totals).
func (s *Service) GetAnalyticsSeries(ctx context.Context, q AnalyticsQuery, g ActivityGranularity, groupBy BreakdownDimension, top int) (*AnalyticsSeries, error) {
	points, err := s.repo.GetActivityPoints(ctx, ActivityFilter{
		UserID:         q.Scope.UserID,
		OrganizationID: q.Scope.OrganizationID,
		TeamID:         q.Scope.TeamID,
		TeamIDs:        q.Scope.TeamIDs,
		APIKeyID:       q.Scope.APIKeyID,
		AgentID:        q.Scope.AgentID,
		Tag:            q.Scope.Tag,
		Model:          q.Scope.Model,
		Provider:       q.Scope.Provider,
		StartDate:      q.StartDate,
		EndDate:        q.EndDate,
		Granularity:    g,
	})
	if err != nil {
		return nil, err
	}
	if points == nil {
		points = []ActivityPoint{}
	}
	out := &AnalyticsSeries{Granularity: g, Points: points}
	if groupBy != "" {
		groups, err := s.repo.GetAnalyticsGroupedSeries(ctx, q, g, groupBy, top)
		if err != nil {
			return nil, err
		}
		if groups == nil {
			groups = []GroupedSeriesPoint{}
		}
		out.GroupBy = groupBy
		out.Groups = groups
	}
	return out, nil
}

// GetAnalyticsBreakdown reads one page of the scope grouped by a dimension.
func (s *Service) GetAnalyticsBreakdown(ctx context.Context, q AnalyticsQuery, by BreakdownDimension, sort BreakdownSort, limit, offset int) (*BreakdownPage, error) {
	rows, total, err := s.repo.GetAnalyticsBreakdown(ctx, q, by, sort, limit, offset)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []BreakdownRow{}
	}
	return &BreakdownPage{OrganizationID: q.Scope.OrganizationID, Dimension: by, Rows: rows, Total: total, Limit: limit, Offset: offset}, nil
}

// GetAnalyticsReliability reads the scope's outcome and latency aggregate.
func (s *Service) GetAnalyticsReliability(ctx context.Context, q AnalyticsQuery) (*AnalyticsReliability, error) {
	rel, err := s.repo.GetAnalyticsReliability(ctx, q)
	if err != nil {
		return nil, err
	}
	if rel.RequestCount > 0 {
		rel.ErrorRate = float64(rel.ErrorCount) / float64(rel.RequestCount)
	}
	if rel.Errors == nil {
		rel.Errors = []ErrorClassCount{}
	}
	return &rel, nil
}

// GetAnalyticsReliabilitySeries reads the scope's outcome/latency series.
func (s *Service) GetAnalyticsReliabilitySeries(ctx context.Context, q AnalyticsQuery, g ActivityGranularity) (*ReliabilitySeries, error) {
	points, err := s.repo.GetAnalyticsReliabilitySeries(ctx, q, g)
	if err != nil {
		return nil, err
	}
	if points == nil {
		points = []ReliabilityPoint{}
	}
	return &ReliabilitySeries{Granularity: g, Points: points}, nil
}

// ListAnalyticsRequests returns one page of the scope's raw generations plus
// whether another page exists (the handler encodes the cursor opaquely).
func (s *Service) ListAnalyticsRequests(ctx context.Context, q AnalyticsQuery, status RequestStatusFilter, route RouteFilter, limit int, beforeCreatedAt time.Time, beforeID int64) ([]Generation, bool, error) {
	return s.ListMyRequests(ctx, RequestFilter{
		UserID:          q.Scope.UserID,
		OrganizationID:  q.Scope.OrganizationID,
		TeamID:          q.Scope.TeamID,
		TeamIDs:         q.Scope.TeamIDs,
		Model:           q.Scope.Model,
		Provider:        q.Scope.Provider,
		Status:          status,
		APIKeyID:        q.Scope.APIKeyID,
		AgentID:         q.Scope.AgentID,
		Tag:             q.Scope.Tag,
		Route:           route,
		StartDate:       q.StartDate,
		EndDate:         q.EndDate,
		Limit:           limit,
		BeforeCreatedAt: beforeCreatedAt,
		BeforeID:        beforeID,
	})
}
