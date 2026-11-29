package usagereport

import (
	"context"
	"time"

	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/routinginsights"
	"tokamak/core/internal/domain/tokenusage"
)

// Totals are one month's figures for one organization, read from the raw
// fact table. The *Rows counters say how many rows carried a dimension, which
// is how a report tells "zero" from "not recorded that month".
type Totals struct {
	Requests         int64
	InputTokens      int64
	OutputTokens     int64
	TotalTokens      int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	CostUSD          decimal.Decimal
	ActiveMembers    int64
	ActiveAgents     int64
	ActiveKeys       int64
	ModelIDs         int64
	KeyRows          int64
	TeamRows         int64
	LatencyRows      int64
}

// DayRow is one UTC day.
type DayRow struct {
	Day      time.Time
	Requests int64
	CostUSD  decimal.Decimal
}

// TeamUsage is one team's month; TeamID 0 is "no team".
type TeamUsage struct {
	TeamID       uint
	Name         string
	Requests     int64
	Tokens       int64
	CostUSD      decimal.Decimal
	MembersUsing int64
}

// TeamRoster is one live team of the organization and its member count.
type TeamRoster struct {
	TeamID  uint
	Name    string
	Members int64
}

// ModelUsage is one recorded model id's month.
type ModelUsage struct {
	Model            string
	Providers        []string
	Requests         int64
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	CostUSD          decimal.Decimal
}

// MemberUsage is one member's month. Team is the member's most-used team.
type MemberUsage struct {
	UserID          string
	Name            string
	Email           string
	Team            string
	Requests        int64
	TotalTokens     int64
	CacheReadTokens int64
	CostUSD         decimal.Decimal
	// Agent marks an organization's agent: Name is then the
	// agent's name and there is no email.
	Agent bool
}

// ClientUsage is one coding tool's sessions.
type ClientUsage struct {
	Client      string
	Sessions    int64
	Members     int64
	MeteredCost decimal.Decimal
}

// SessionTotals are the month's client sessions.
type SessionTotals struct {
	Sessions       int64
	Members        int64
	Commits        int64
	PullRequests   int64
	LinesAdded     int64
	ActiveSeconds  float64
	RebuiltFromAPI int64
	MeteredCostUSD decimal.Decimal
	Clients        []ClientUsage
}

// OrgInfo is what a report says about its organization.
type OrgInfo struct {
	ID        uint
	PublicID  string
	Name      string
	CreatedAt time.Time
	Members   int64
}

// DataReader reads one organization's month. Every window is a half-open
// [start, end) of at most one calendar month.
type DataReader interface {
	Organization(ctx context.Context, orgID uint) (OrgInfo, error)
	Totals(ctx context.Context, orgID uint, start, end time.Time) (Totals, error)
	Daily(ctx context.Context, orgID uint, start, end time.Time) ([]DayRow, error)
	Teams(ctx context.Context, orgID uint, start, end time.Time) ([]TeamUsage, error)
	TeamRoster(ctx context.Context, orgID uint) ([]TeamRoster, error)
	Models(ctx context.Context, orgID uint, start, end time.Time) ([]ModelUsage, error)
	Members(ctx context.Context, orgID uint, start, end time.Time) ([]MemberUsage, error)
	Sessions(ctx context.Context, orgID uint, start, end time.Time) (SessionTotals, error)
}

// Store persists reports and settings.
type Store interface {
	// Create inserts a queued report; ErrExists when a complete report for the
	// month is already queued or running.
	Create(ctx context.Context, r Report) error
	// LatestComplete is the newest finished full-month report, or nil.
	LatestComplete(ctx context.Context, orgID uint, m Month) (*Report, error)
	List(ctx context.Context, orgID uint, limit int) ([]Report, error)
	// Get is one report of the organization (snapshot included); ErrNotFound
	// for another organization's id.
	Get(ctx context.Context, orgID uint, id string) (*Report, error)
	// Claim leases the oldest queued (or lease-expired running) report and
	// counts the attempt. A report that already used maxAttempts claims is
	// not built again: the same statement marks it failed (lease cleared,
	// finished_at = now, an "abandoned" error) and returns it in StateFailed,
	// so the caller records nothing and moves on. Nil when none is due.
	Claim(ctx context.Context, now, leaseUntil time.Time, maxAttempts int) (*Report, error)
	// Finish stores the snapshot; it is fenced on the lease the worker holds
	// and reports false when another worker took the report over.
	Finish(ctx context.Context, id string, held time.Time, snapshot []byte, partial bool, at time.Time) (bool, error)
	Fail(ctx context.Context, id string, held time.Time, msg string, at time.Time) error

	Settings(ctx context.Context, orgID uint) (Settings, error)
	SaveSettings(ctx context.Context, s Settings) error

	// ScheduleCandidates are organizations with the feature on and monthly
	// generation on (the default) holding no scheduled report for the month.
	ScheduleCandidates(ctx context.Context, m Month, limit int) ([]uint, error)
	// PendingNotifications are finished scheduled reports of organizations
	// that email their admins, not yet notified, finished after since. It is
	// a read: a worker owns an announcement only through ClaimNotification.
	PendingNotifications(ctx context.Context, since time.Time, maxAttempts, limit int) ([]Report, error)
	// ClaimNotification leases one pending announcement for one attempt: it
	// re-checks every PendingNotifications condition, refuses while another
	// worker's lease is live (until now), counts the attempt and writes
	// leaseUntil as the fencing token. Nil when the announcement is not (or no
	// longer) the caller's to send.
	ClaimNotification(ctx context.Context, id string, since, now, leaseUntil time.Time, maxAttempts int) (*NotificationClaim, error)
	// MarkNotified records the claimed attempt's outcome — notified_at (nil
	// while undelivered), the error, and the delivery keys sent on this
	// attempt, merged into the stored set — and releases the lease. It is
	// fenced on held and reports false when another worker took it over.
	MarkNotified(ctx context.Context, id string, held time.Time, at *time.Time, errMsg string, delivered []string) (bool, error)
	// Recipients are the e-mail addresses of the organization's owners and admins.
	Recipients(ctx context.Context, orgID uint) ([]string, error)
}

// ReliabilityReader is tokenusage.Service's reliability read.
type ReliabilityReader interface {
	GetAnalyticsReliability(ctx context.Context, q tokenusage.AnalyticsQuery) (*tokenusage.AnalyticsReliability, error)
}

// RoutingReader is routinginsights.Service's report.
type RoutingReader interface {
	Report(ctx context.Context, q tokenusage.AnalyticsQuery, g routinginsights.Granularity, opts routinginsights.Options) (*routinginsights.Report, error)
}

// FeatureSource answers per-organization feature switches.
type FeatureSource interface {
	FeatureEnabled(ctx context.Context, orgID uint, key string) (bool, error)
}

// Notifier sends one plain-text email. Nil means email is not configured.
type Notifier interface {
	Notify(ctx context.Context, to, subject, body string) error
}
