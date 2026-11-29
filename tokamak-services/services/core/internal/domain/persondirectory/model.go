// Package persondirectory is the read model behind the platform console's
// People directory and the per-person page it opens.
//
// It answers operator questions about ONE account — when did they last sign
// in, how often, what keys do they hold, what have they been running, what
// broke — by joining facts core already records (users, login_events,
// token_usage, audit_logs, organization_members, client_sessions) and leaving
// everything auth owns (keys, credential leases, suspension) to the auth
// client that sits beside it.
//
// It is READ-ONLY apart from RecordLogin, which appends the login history
// core previously had nowhere to keep.
//
// Scope note: this package is platform-scope by construction. Every query
// takes a user id and no organization, so it must only ever be reached from a
// handler that has already established platform-admin authority. It is NOT a
// back door around the Platform -> Organization wall for org-scoped analytics:
// those surfaces keep their own gates and their own, narrower, filters.
package persondirectory

import "time"

// DedupeWindow is how close two session starts have to be before the second
// one stops counting as a separate login.
//
// POST /v1/me/bootstrap fires on every app load — a reload, a second tab, a
// token refresh that re-bootstraps. Recording each one would make "logins in
// the last 30 days" a measure of how often someone pressed F5. Thirty minutes
// is long enough to fold a working session's reloads into one login and short
// enough that coming back after lunch counts again.
const DedupeWindow = 30 * time.Minute

// Login methods. Free text in the column (a new path must not need a
// migration), named here so the writers agree.
//
// Only MethodSession is written today, by POST /v1/me/bootstrap — the one
// point every interactive session passes through regardless of which identity
// provider minted the token. Impersonation is NOT recorded here: it already
// lands in audit_logs as `impersonate_user`, and the timeline reads it from
// there, so writing it twice would double-count it as a login. The other two
// values are the agreed spelling for a path that mints a session directly, so
// a future writer does not invent a third word for the same thing.
const (
	MethodSession       = "session"
	MethodImpersonation = "impersonation"
	MethodCLI           = "cli"
)

// LoginEvent is one recorded session start.
type LoginEvent struct {
	ID          int64
	UserID      uint
	OccurredAt  time.Time
	Method      string
	Provider    string
	ClientName  string
	IPHash      string
	UserAgent   string
	ActorUserID *uint
}

// RecordLoginInput is what a login path hands the service. The raw IP is
// hashed here and never stored.
type RecordLoginInput struct {
	UserID      uint
	Method      string
	Provider    string
	ClientName  string
	IP          string
	UserAgent   string
	ActorUserID *uint
}

// Membership is one organization a person belongs to, as core records it.
// Core's organization_members is the writer; auth's memberships table mirrors
// it for authorization. The directory reads core so the page agrees with the
// organization pages beside it.
type Membership struct {
	OrganizationID uint
	PublicID       string
	Name           string
	Slug           string
	Role           string
	IsPersonal     bool
	IsOwner        bool
	JoinedAt       *time.Time
}

// ActivityKind labels a timeline entry. The console filters on these.
const (
	KindLogin      = "login"
	KindRequest    = "request"
	KindAdmin      = "admin"
	KindSession    = "session"
	KindMembership = "membership"
)

// Severity grades a timeline entry for display. Only "error" is styled
// distinctly; the rest read as ordinary history.
const (
	SeverityInfo  = "info"
	SeverityError = "error"
)

// ActivityEvent is one entry on the person's timeline. The five sources are
// merged and sorted by At before they reach the console, so the shape has to
// be source-agnostic: Title is the sentence, Detail the sub-line, Ref the
// identifiers an operator would chase.
type ActivityEvent struct {
	At       time.Time         `json:"at"`
	Kind     string            `json:"kind"`
	Title    string            `json:"title"`
	Detail   string            `json:"detail,omitempty"`
	Severity string            `json:"severity,omitempty"`
	Count    int               `json:"count,omitempty"`
	Ref      map[string]string `json:"ref,omitempty"`
}

// UsageStat is the metered roll-up for one person over the selected window.
// Every figure here comes from token_usage, the billing authority — never
// from client-reported Insights telemetry, which measures a different thing and
// must not be blended with it.
type UsageStat struct {
	Requests     int64
	Tokens       int64
	PromptTokens int64
	OutputTokens int64
	CostUSD      float64
	ActiveDays   int
	LastRequest  *time.Time
}

// ErrorStat is the recent-failure view. Window is 24h by default: the
// directory's job is "is this person broken right now", and a 30-day error
// rate hides an outage that started an hour ago.
type ErrorStat struct {
	Total          int64
	Failed         int64
	DominantClass  string
	DominantStatus int
}

// Rate returns the failed share as a fraction, or 0 when nothing was tried.
func (e ErrorStat) Rate() float64 {
	if e.Total <= 0 {
		return 0
	}
	return float64(e.Failed) / float64(e.Total)
}

// DayPoint is one day of the person's metered usage, for the sparkline and
// the detail chart.
type DayPoint struct {
	Day      time.Time `json:"day"`
	Requests int64     `json:"requests"`
	Tokens   int64     `json:"tokens"`
	CostUSD  float64   `json:"cost_usd"`
}

// NamedCount is a breakdown row (by model, by client, by key).
type NamedCount struct {
	Name     string  `json:"name"`
	Requests int64   `json:"requests"`
	Tokens   int64   `json:"tokens"`
	CostUSD  float64 `json:"cost_usd"`
}

// Breakdown is the per-person usage split the detail page shows.
type Breakdown struct {
	ByModel  []NamedCount `json:"by_model"`
	ByClient []NamedCount `json:"by_client"`
	ByKey    []NamedCount `json:"by_key"`
	PeakHour *int         `json:"peak_hour,omitempty"`
}

// Activity is the derived "what were they last doing" fact the list shows.
// Kind is one of the Kind* constants; Client is the tool when one is known.
type Activity struct {
	At     *time.Time
	Kind   string
	Client string
}

// Person is one row of the directory list. Core fills everything except the
// key columns, which the auth client merges in afterwards — that split is why
// the key fields are plain values rather than a nested struct: a missing auth
// answer must render as "unknown", not as a nil dereference.
type Person struct {
	ID          uint
	Email       string
	Username    string
	Name        string
	Picture     string
	Provider    string
	CreatedAt   time.Time
	LastLoginAt *time.Time

	LastActivity Activity
	LoginCount   int64
	Usage        UsageStat
	Errors       ErrorStat
	Spark        []int64
	Memberships  []Membership
	// OrgTeams is the person's teams in the organization the list was
	// narrowed to (ListQuery.OrgID); empty otherwise.
	OrgTeams []TeamRef
	// OrgState is the person's membership state in the organization the list
	// was narrowed to (ListQuery.OrgID); nil without an org filter.
	OrgState *OrgMemberState

	// Filled from auth.
	Enabled            bool
	IsAdmin            bool
	KeysTotal          int64
	KeysLive           int64
	LastKeyUsedAt      *time.Time
	LiveSessions       int64
	PrimaryOrgName     string
	PrimaryOrgRole     string
	PrimaryOrgPersonal bool
	OrgCount           int64
}

// Stats is the directory's header strip.
type Stats struct {
	Total          int64 `json:"total"`
	Disabled       int64 `json:"disabled"`
	ActiveToday    int64 `json:"active_today"`
	Idle14d        int64 `json:"idle_14d"`
	NeverRequested int64 `json:"never_requested"`
	NeverLoggedIn  int64 `json:"never_logged_in"`
	WithErrors24h  int64 `json:"with_errors_24h"`
}

// Activity filters the list can apply. Each one is answerable from core's own
// tables alone — deliberately so: a filter that needed auth's key data would
// have to paginate across a service boundary, and would either be wrong or be
// unbounded.
const (
	FilterActiveToday    = "active_today"
	FilterIdle14d        = "idle_14d"
	FilterNeverLoggedIn  = "never_logged_in"
	FilterNeverRequested = "never_requested"
	FilterErrors24h      = "errors_24h"
)

// Sort orders the list accepts.
const (
	SortLastActive = "last_active"
	SortCreated    = "created"
	SortRequests   = "requests"
	SortName       = "name"
)

// ListQuery is one page request from the console.
type ListQuery struct {
	Limit    int
	Offset   int
	Search   string
	Activity string
	OrgID    uint
	// PersonalOnly narrows to people whose only membership is their
	// auto-provisioned personal organization — "individuals", as opposed to
	// anyone who belongs to a real company.
	PersonalOnly bool
	Sort         string
	Window       Window

	// Suspended narrows to suspended accounts (true) or to enabled ones
	// (false). Nil leaves the query unfiltered.
	//
	// Suspension is AUTH's fact, not core's, so the caller supplies the
	// complete suspended set in SuspendedIDs and the predicate is applied in
	// SQL — before LIMIT/OFFSET. Filtering an already-paginated page instead
	// would report a total that describes only that page and would skip
	// matching people who fell outside the SQL window, which is wrong in a
	// way that looks plausible. The set is small by nature: a suspension is a
	// deliberate operator action.
	Suspended    *bool
	SuspendedIDs []uint

	// TeamID narrows to members of one team of OrgID (resolved and checked
	// to belong to OrgID by the caller); IncludeDescendants widens it to the
	// team's sub-teams through teams.ancestor_ids.
	TeamID             uint
	IncludeDescendants bool
	// OrgRoles narrows to people holding one of these organization roles
	// (see OrgRole*), in OrgID when set, otherwise in any non-personal
	// organization.
	OrgRoles []string
	// PlatformRole is auth's answer to the Platform role filter, applied in
	// SQL like SuspendedIDs. Nil leaves the query unfiltered.
	PlatformRole *PlatformRoleFilter
	// IncludeDisabled, with OrgID, also lists members whose membership in
	// that organization is disabled (organization_members.disabled_at set).
	// By default they are left out. Without OrgID it has no effect.
	IncludeDisabled bool
}

// OrgMemberState is a person's membership state in the filtered organization.
type OrgMemberState struct {
	Disabled   bool
	DisabledAt *time.Time
}

// Window is the period every count on the page is measured over.
type Window struct {
	Start time.Time
	End   time.Time
}

// Days returns the window length in whole days, at least 1.
func (w Window) Days() int {
	d := int(w.End.Sub(w.Start).Hours() / 24)
	if d < 1 {
		return 1
	}
	return d
}

// ListResult is a page of people plus the unpaged total for the query.
type ListResult struct {
	People []Person
	Total  int64
}

// Detail is everything the person page needs from core.
type Detail struct {
	Person      Person
	Memberships []Membership
	Daily       []DayPoint
	Breakdown   Breakdown
	// LoginHistoryFrom is when login_events started recording. Before that
	// instant the history is empty because nothing was kept, which is a
	// different statement from "this person never signed in" — the console
	// says so rather than showing a bare zero.
	LoginHistoryFrom *time.Time
}

// AuditEntry is one row of the admin audit log, for the platform-wide audit
// reader and for the person timeline.
type AuditEntry struct {
	ID         string     `json:"id"`
	At         time.Time  `json:"at"`
	AdminID    string     `json:"admin_user_id,omitempty"`
	AdminEmail string     `json:"admin_email,omitempty"`
	Action     string     `json:"action"`
	Resource   string     `json:"resource_type,omitempty"`
	ResourceID string     `json:"resource_id,omitempty"`
	StatusCode int        `json:"status_code,omitempty"`
	Error      string     `json:"error_message,omitempty"`
	IPAddress  string     `json:"ip_address,omitempty"`
	UserAgent  string     `json:"user_agent,omitempty"`
	Payload    []byte     `json:"-"`
	Expires    *time.Time `json:"-"`
}

// AuditQuery filters the audit reader.
type AuditQuery struct {
	Actor      string
	Action     string
	Resource   string
	ResourceID string
	From       time.Time
	To         time.Time
	Limit      int
	Offset     int
}
