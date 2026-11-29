package usagereport

import (
	"time"

	"github.com/shopspring/decimal"
)

// Snapshot is the frozen content of one report. Money is decimal (a JSON
// string), counts are integers, and a previous-month figure the database did
// not record for that month is nil — rendered "Not recorded", never as a zero
// or a -100% change.
type Snapshot struct {
	SchemaVersion int          `json:"schema_version"`
	Organization  OrgRef       `json:"organization"`
	Period        Period       `json:"period"`
	Previous      Period       `json:"previous_period"`
	GeneratedAt   time.Time    `json:"generated_at"`
	Partial       bool         `json:"partial"`
	GeneratedBy   string       `json:"generated_by,omitempty"`
	Summary       Summary      `json:"summary"`
	Brief         []string     `json:"brief"`
	Daily         Daily        `json:"daily"`
	Teams         Teams        `json:"teams"`
	Models        Models       `json:"models"`
	Members       Members      `json:"members"`
	Reliability   Reliability  `json:"reliability"`
	Routing       *Routing     `json:"routing,omitempty"`
	Sessions      *Sessions    `json:"sessions,omitempty"`
	Coverage      CoverageNote `json:"coverage"`
}

// OrgRef names the organization the report is about.
type OrgRef struct {
	ID       uint   `json:"id"`
	PublicID string `json:"public_id"`
	Name     string `json:"name"`
}

// Period is one month as the report shows it.
type Period struct {
	Month string    `json:"month"`
	Label string    `json:"label"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Days  int       `json:"days"`
}

func periodOf(m Month) Period {
	return Period{Month: m.String(), Label: m.Label(), Start: m.Start(), End: m.End(), Days: m.Days()}
}

// Summary is section 01.
type Summary struct {
	CostUSD           decimal.Decimal `json:"cost_usd"`
	PrevCostUSD       decimal.Decimal `json:"prev_cost_usd"`
	CostPerDayUSD     decimal.Decimal `json:"cost_per_day_usd"`
	PrevCostPerDay    decimal.Decimal `json:"prev_cost_per_day_usd"`
	Requests          int64           `json:"requests"`
	PrevRequests      int64           `json:"prev_requests"`
	TotalTokens       int64           `json:"total_tokens"`
	PrevTotalTokens   int64           `json:"prev_total_tokens"`
	InputTokens       int64           `json:"input_tokens"`
	OutputTokens      int64           `json:"output_tokens"`
	CacheReadTokens   int64           `json:"cache_read_tokens"`
	CacheWriteTokens  int64           `json:"cache_write_tokens"`
	ActiveMembers     int64           `json:"active_members"`
	PrevActiveMembers int64           `json:"prev_active_members"`
	RosterMembers     int64           `json:"roster_members"`
	ActiveAgents      int64           `json:"active_agents"`
	ActiveKeys        int64           `json:"active_keys"`
	PrevActiveKeys    *int64          `json:"prev_active_keys"`
	Models            int             `json:"models"`
	ModelIDs          int64           `json:"model_ids"`
	PrevModelIDs      int64           `json:"prev_model_ids"`
	ErrorCount        int64           `json:"error_count"`
	ErrorRate         *float64        `json:"error_rate"`
	PrevErrorRate     *float64        `json:"prev_error_rate"`
	BusiestDay        *DailyPoint     `json:"busiest_day,omitempty"`
	NoTeamCostUSD     decimal.Decimal `json:"no_team_cost_usd"`
	TopModel          *ModelRow       `json:"top_model,omitempty"`
	MostRequested     *ModelRow       `json:"most_requested_model,omitempty"`
	CostChange        *float64        `json:"cost_change"`
	CostPerDayChange  *float64        `json:"cost_per_day_change"`
	RequestsChange    *float64        `json:"requests_change"`
	TokensChange      *float64        `json:"tokens_change"`
}

// DailyPoint is one UTC day.
type DailyPoint struct {
	Date     string          `json:"date"`
	Requests int64           `json:"requests"`
	CostUSD  decimal.Decimal `json:"cost_usd"`
}

// Daily is section 02.
type Daily struct {
	Points            []DailyPoint    `json:"points"`
	PrevDailyAvgUSD   decimal.Decimal `json:"prev_daily_avg_usd"`
	PrevMonthHasUsage bool            `json:"prev_month_has_usage"`
}

// TeamRow is one team (or "No team") in section 03.
type TeamRow struct {
	TeamID       uint             `json:"team_id"`
	Name         string           `json:"name"`
	Roster       int64            `json:"roster"`
	MembersUsing int64            `json:"members_using"`
	Requests     int64            `json:"requests"`
	Tokens       int64            `json:"tokens"`
	CostUSD      decimal.Decimal  `json:"cost_usd"`
	Share        float64          `json:"share"`
	PrevCostUSD  *decimal.Decimal `json:"prev_cost_usd"`
}

// Teams is section 03.
type Teams struct {
	Rows []TeamRow `json:"rows"`
	// Idle are the organization's teams with no usage in the month.
	Idle         []TeamRow `json:"idle"`
	NoTeam       *TeamRow  `json:"no_team,omitempty"`
	PrevRecorded bool      `json:"prev_recorded"`
}

// ModelRow is one public model (providers merged) in section 04.
type ModelRow struct {
	Model            string          `json:"model"`
	IDs              []string        `json:"ids"`
	Providers        []string        `json:"providers"`
	Requests         int64           `json:"requests"`
	InputTokens      int64           `json:"input_tokens"`
	OutputTokens     int64           `json:"output_tokens"`
	CacheReadTokens  int64           `json:"cache_read_tokens"`
	CacheWriteTokens int64           `json:"cache_write_tokens"`
	CostUSD          decimal.Decimal `json:"cost_usd"`
	Share            float64         `json:"share"`
}

// Models is section 04. Top is the first TopN by cost; Other folds the rest.
type Models struct {
	Top   []ModelRow `json:"top"`
	Other *ModelRow  `json:"other,omitempty"`
	All   []ModelRow `json:"all"`
}

// MemberRow is one member in section 05.
type MemberRow struct {
	UserID          string           `json:"user_id"`
	Name            string           `json:"name"`
	Email           string           `json:"email"`
	Team            string           `json:"team"`
	Requests        int64            `json:"requests"`
	TotalTokens     int64            `json:"total_tokens"`
	CacheReadTokens int64            `json:"cache_read_tokens"`
	CachedShare     *float64         `json:"cached_share"`
	CostUSD         decimal.Decimal  `json:"cost_usd"`
	PrevCostUSD     *decimal.Decimal `json:"prev_cost_usd"`
	PrevTokens      *int64           `json:"prev_tokens"`
	// Agent marks an organization's agent rather than a person.
	Agent bool `json:"agent,omitempty"`
}

// Members is section 05.
type Members struct {
	ByCost       []MemberRow     `json:"by_cost"`
	ByTokens     []MemberRow     `json:"by_tokens"`
	OthersCount  int             `json:"others_count"`
	OthersCost   decimal.Decimal `json:"others_cost_usd"`
	OthersTokens int64           `json:"others_tokens"`
	// Departed are members active last month with no usage this month.
	Departed int         `json:"departed"`
	All      []MemberRow `json:"all"`
}

// ErrorClass is one error class and its count.
type ErrorClass struct {
	Class string `json:"class"`
	Count int64  `json:"count"`
}

// Reliability is the left half of section 06.
type Reliability struct {
	Recorded      bool         `json:"recorded"`
	PrevRecorded  bool         `json:"prev_recorded"`
	ErrorRate     *float64     `json:"error_rate"`
	ErrorCount    int64        `json:"error_count"`
	P50MS         *float64     `json:"p50_ms"`
	P95MS         *float64     `json:"p95_ms"`
	TTFTP95MS     *float64     `json:"ttft_p95_ms"`
	StreamShare   *float64     `json:"stream_share"`
	PrevErrorRate *float64     `json:"prev_error_rate"`
	PrevP50MS     *float64     `json:"prev_p50_ms"`
	PrevP95MS     *float64     `json:"prev_p95_ms"`
	Errors        []ErrorClass `json:"errors"`
}

// TierShare is one routing tier's share of routed requests.
type TierShare struct {
	Tier     string  `json:"tier"`
	Requests int64   `json:"requests"`
	Share    float64 `json:"share"`
}

// Routing is the tokamak/auto half of section 06; nil when nothing was routed.
type Routing struct {
	Requests    int64           `json:"requests"`
	RoutedShare float64         `json:"routed_share"`
	Tiers       []TierShare     `json:"tiers"`
	CostUSD     decimal.Decimal `json:"cost_usd"`
	SavingsUSD  decimal.Decimal `json:"savings_usd"`
	Fallbacks   int64           `json:"fallbacks"`
}

// ClientRow is one coding tool in section 07.
type ClientRow struct {
	Client      string          `json:"client"`
	Label       string          `json:"label"`
	Sessions    int64           `json:"sessions"`
	Members     int64           `json:"members"`
	MeteredCost decimal.Decimal `json:"metered_cost_usd"`
	Share       float64         `json:"share"`
}

// Sessions is section 07; nil when the organization's Insights is off.
type Sessions struct {
	Sessions       int64           `json:"sessions"`
	PrevSessions   int64           `json:"prev_sessions"`
	Members        int64           `json:"members"`
	Commits        int64           `json:"commits"`
	PullRequests   int64           `json:"pull_requests"`
	LinesAdded     int64           `json:"lines_added"`
	ActiveHours    float64         `json:"active_hours"`
	RebuiltFromAPI int64           `json:"rebuilt_from_api"`
	MeteredCostUSD decimal.Decimal `json:"metered_cost_usd"`
	MeteredShare   float64         `json:"metered_share"`
	Clients        []ClientRow     `json:"clients"`
}

// CoverageNote records which previous-month dimensions were not recorded.
type CoverageNote struct {
	PrevKeys    bool `json:"prev_keys"`
	PrevTeams   bool `json:"prev_teams"`
	PrevLatency bool `json:"prev_latency"`
}
