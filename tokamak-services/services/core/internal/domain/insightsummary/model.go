// Package insightsummary turns the prompts an organization opted to capture
// into short generated text — what a session was about, what a person worked
// on this week, what the organization did — and forgets the prompts.
//
// It is a router-vocabulary domain next to clientsessions (Insights): it reads
// client_prompt_captures and the session projection, writes
// client_session_summaries and insights_digests, and calls one model through the
// Generator interface. Nothing here touches token_usage, pricing, quota or
// billing, and nothing here grants scope: every read arrives through the
// organization-admin analytics surface with an organization already resolved.
package insightsummary

import (
	"context"
	"errors"
	"time"

	"tokamak/core/internal/domain/tokenusage"
)

var (
	// ErrUnavailable: no generator is constructed for this deployment.
	ErrUnavailable = errors.New("prompt summaries are not configured")
	// ErrNoModel: the generator exists but this organization has no model to
	// summarise with — no internal model chosen in the console and no
	// deployment default. Captures are kept; nothing is generated.
	ErrNoModel = errors.New("no summary model is selected for this organization")
	// ErrNotFound: the session exists but has no summary yet (or is not in scope).
	ErrNotFound = errors.New("no summary for this session")
	// ErrNoPrompts: a request-derived session with no summary and no prompt
	// waiting to be summarised, so none will be written — no telemetry can
	// bring one and no request prompt was staged for it. Distinct from
	// ErrNotFound, which promises a summary once the session goes quiet; a
	// session with telemetry always reads as ErrNotFound.
	ErrNoPrompts = errors.New("no prompts were received for this session, so it cannot be summarised")
	// ErrScope: the digest request named a scope kind the service does not know.
	ErrScope = errors.New("digest scope must be org, member or team")
	// ErrWindow mirrors clientsessions: digests cover at most 92 days.
	ErrWindow = errors.New("digests are available for windows up to 92 days")
	// ErrClaimLost is ordinary when another worker recovered an expired lease.
	ErrClaimLost    = errors.New("session summary claim is no longer owned")
	ErrInvalidClaim = errors.New("invalid session summary claim")
)

const (
	// MaxWindow bounds a digest window like clientsessions.MaxWindow does.
	MaxWindow = 92 * 24 * time.Hour
	// MaxPromptChars is how much of ONE prompt the model sees. The ask is at
	// the top; a pasted stack trace or file body is not what a summary needs.
	MaxPromptChars = 1500
	// MaxSessionPromptChars bounds the whole session's prompt text per call.
	MaxSessionPromptChars = 60000
	// MaxDigestSessions bounds how many session summaries feed one digest.
	MaxDigestSessions = 400
	// DigestMinAge is how long a cached digest is served unconditionally: a
	// page opened twice within a minute is one model call at most, whatever
	// landed in between.
	DigestMinAge = time.Minute
	// DigestStaleAfter bounds how long a cached digest may ignore rewritten
	// session summaries. New sessions and newly summarised sessions refresh
	// the digest as soon as DigestMinAge allows; a long-running session whose
	// summary is merely re-folded refreshes it only past this age, so a busy
	// organization does not pay a model call per page view.
	DigestStaleAfter = 30 * time.Minute
	// QuietBefore is how long a session must have been silent before its
	// prompts are summarised, so one generation covers a whole burst of work.
	QuietBefore = 3 * time.Minute
	// DefaultCaptureRetention is the longest a captured prompt may wait for
	// summarisation before it is dropped unsummarised.
	DefaultCaptureRetention = 72 * time.Hour
	// DaySettle is how long after a local day ends it still counts as live:
	// sessions that went quiet just before midnight are summarised a few
	// minutes later, and their day should pick that up once.
	DaySettle = 2 * time.Hour
	// MaxDaySessions bounds how many session summaries feed one day digest.
	MaxDaySessions = 120
	// MaxDayGenerations bounds the day digests one read may generate. A
	// 90-day window read cold would otherwise be 90 model calls; the rest are
	// answered as pending and filled by later reads, newest first.
	MaxDayGenerations = 14
	// DayMinAge is how long the current day's text is served before a newly
	// summarised session may rewrite it: the summary job sweeps every couple
	// of minutes, and each sweep must not cost a model call per page view.
	DayMinAge = 10 * time.Minute
	// DayGenerationConcurrency is how many day digests generate at once.
	DayGenerationConcurrency = 3
	// MaxTZOffsetMinutes bounds the caller's UTC offset (UTC-14 … UTC+14).
	MaxTZOffsetMinutes = 14 * 60
	// Session ownership is short, renewable, and bounded even if a model stalls.
	SessionClaimLease            = time.Minute
	MaxSessionClaimLifetime      = 5 * time.Minute
	SessionGenerationConcurrency = 3
	MaxPendingBatch              = 25
	SummaryRetryMin              = time.Minute
	SummaryRetryMax              = 30 * time.Minute
	NoModelRetry                 = 5 * time.Minute
)

// ScopeKind names what a digest is about.
type ScopeKind string

const (
	ScopeOrg    ScopeKind = "org"
	ScopeMember ScopeKind = "member"
	ScopeTeam   ScopeKind = "team"
)

// Capture is one prompt awaiting summarisation.
type Capture struct {
	ID         int64
	OccurredAt time.Time
	Prompt     string
}

// ToolEvent is one tool result the client reported inside a session; the
// service groups them under the prompt that preceded them.
type ToolEvent struct {
	At   time.Time
	Tool string
}

// SessionFacts is what the service knows about a session besides the prompts:
// enough for the model to write an outcome line without inventing one.
type SessionFacts struct {
	SessionID      string
	OrganizationID uint
	UserID         uint
	Client         string
	Models         []string
	Repository     string
	StartedAt      time.Time
	LastSeenAt     time.Time
	Prompts        int64
	APIRequests    int64
	APIErrors      int64
	LinesAdded     int64
	LinesRemoved   int64
	Commits        int64
	PullRequests   int64
	ActiveSeconds  float64
}

// PendingSession is a session with captured prompts the summariser has not
// consumed yet.
type PendingSession struct {
	SessionID      string
	OrganizationID uint
	UserID         uint
	LastSeenAt     time.Time
	Captures       int64
}

// RequestSummary is one sentence about one prompt, plus the tools the client
// ran after it and what came out. It never quotes the prompt.
type RequestSummary struct {
	At      time.Time        `json:"at"`
	Summary string           `json:"summary"`
	Tools   map[string]int64 `json:"tools,omitempty"`
	Outcome string           `json:"outcome,omitempty"`
}

// SessionSummary is the generated text for one session.
type SessionSummary struct {
	SessionID      string           `json:"session_id"`
	OrganizationID uint             `json:"organization_id"`
	UserID         uint             `json:"user_id"`
	Summary        string           `json:"summary"`
	Themes         []string         `json:"themes"`
	Requests       []RequestSummary `json:"requests"`
	PromptsCovered int64            `json:"prompts_covered"`
	PromptsPending int64            `json:"prompts_pending"`
	Model          string           `json:"model"`
	GeneratedAt    time.Time        `json:"generated_at"`
	Warnings       []string         `json:"warnings"`
}

// Theme is one recurring topic with how many sessions carried it.
type Theme struct {
	Label    string `json:"label"`
	Sessions int64  `json:"sessions"`
}

// DayStatus says where a day line's text came from.
type DayStatus string

const (
	// DayFinal: the day has ended and its text is the cached final one.
	DayFinal DayStatus = "final"
	// DayLive: the day is still running (or settling); its text is refreshed.
	DayLive DayStatus = "live"
	// DayUnsummarised: the day had sessions but none with a summary; the line
	// carries counters only and no model is called.
	DayUnsummarised DayStatus = "unsummarised"
	// DayPending: the day has summaries but no text yet — this read reached
	// its generation bound first. A later read fills it.
	DayPending DayStatus = "pending"
	// DayFailed: generating the day's text failed and nothing was cached.
	DayFailed DayStatus = "failed"
)

// DayPerson is one of the most active people of a day.
type DayPerson struct {
	Name          string  `json:"name"`
	Team          string  `json:"team,omitempty"`
	Sessions      int64   `json:"sessions"`
	ActiveSeconds float64 `json:"active_seconds"`
}

// DayLine is one calendar day of a digest: live counters from the sessions,
// and the cached generated text for that day.
type DayLine struct {
	Date string `json:"date"`
	// Headline is the day's main thread in one sentence; Summary repeats it
	// for readers built before bullets existed.
	Headline string    `json:"headline"`
	Summary  string    `json:"summary"`
	Bullets  []string  `json:"bullets"`
	Themes   []string  `json:"themes"`
	Status   DayStatus `json:"status"`
	// Counters for every session that started that day, summarised or not.
	Sessions           int64       `json:"sessions"`
	SummarisedSessions int64       `json:"summarised_sessions"`
	People             int64       `json:"people"`
	Prompts            int64       `json:"prompts"`
	Commits            int64       `json:"commits"`
	PullRequests       int64       `json:"pull_requests"`
	LinesAdded         int64       `json:"lines_added"`
	LinesRemoved       int64       `json:"lines_removed"`
	ActiveSeconds      float64     `json:"active_seconds"`
	TopPeople          []DayPerson `json:"top_people"`
	Teams              []string    `json:"teams"`
	Model              string      `json:"model,omitempty"`
	GeneratedAt        *time.Time  `json:"generated_at,omitempty"`
}

// DayDigest is the cached generated text for one local day of one scope.
type DayDigest struct {
	OrganizationID     uint
	ScopeKind          ScopeKind
	ScopeID            uint
	TZOffsetMinutes    int
	Day                string
	Headline           string
	Bullets            []string
	Themes             []string
	Sessions           int64
	SummarisedSessions int64
	Model              string
	GeneratedAt        time.Time
}

// Highlight is one thread of work across the period.
type Highlight struct {
	Title  string   `json:"title"`
	Detail string   `json:"detail"`
	Who    []string `json:"who"`
	Days   []string `json:"days"`
}

// Digest is the generated narrative for one scope over one window.
type Digest struct {
	OrganizationID uint              `json:"organization_id"`
	ScopeKind      ScopeKind         `json:"scope_kind"`
	ScopeID        uint              `json:"scope_id"`
	Period         tokenusage.Period `json:"period"`
	// TZOffsetMinutes is the calendar the day lines and the window follow.
	TZOffsetMinutes int `json:"tz_offset_minutes"`
	// Headline is the period in one sentence and Highlights its main threads.
	// Summary repeats the headline for readers built before highlights.
	Headline   string      `json:"headline"`
	Highlights []Highlight `json:"highlights"`
	Summary    string      `json:"summary"`
	Themes     []Theme     `json:"themes"`
	ByDay      []DayLine   `json:"by_day"`
	Sessions   int64       `json:"sessions"`
	Prompts    int64       `json:"prompts"`
	// SummarisedSessions is how many of Sessions had a generated summary to
	// draw on; the gap is sessions whose prompts were never captured.
	SummarisedSessions int64     `json:"summarised_sessions"`
	Model              string    `json:"model"`
	GeneratedAt        time.Time `json:"generated_at"`
	// Fresh reports that this call generated the period text (regenerate, or
	// first read); false means a cached one was served.
	Fresh bool `json:"fresh"`
	// Stale reports that some text could not be refreshed and an earlier
	// cached version is shown; Error names the failure when there was nothing
	// cached to fall back on.
	Stale bool   `json:"stale"`
	Error string `json:"error,omitempty"`
	// SourceFingerprint identifies the day texts the period text was written
	// from; it is the period cache rule and is not part of the response.
	SourceFingerprint string   `json:"-"`
	Warnings          []string `json:"warnings"`
}

// DigestRequest names a scope and window.
type DigestRequest struct {
	OrganizationID uint
	ScopeKind      ScopeKind
	// ScopeID is the user id for member, the team id for team, 0 for org.
	ScopeID    uint
	Start, End time.Time
	Regenerate bool
	// TZOffsetMinutes places by-day lines on the caller's calendar.
	TZOffsetMinutes int
}

// SessionForDigest is one session's summary with the facts a digest needs
// beside it.
type SessionForDigest struct {
	SessionSummary
	UserName      string
	TeamName      string
	Repository    string
	StartedAt     time.Time
	LastSeenAt    time.Time
	Commits       int64
	Prompts       int64
	PullRequests  int64
	LinesAdded    int64
	LinesRemoved  int64
	ActiveSeconds float64
}

// PendingFilter narrows the summariser's sweep.
type PendingFilter struct {
	// RequireOrganizationModel leaves out sessions of organizations that have
	// not chosen an internal model. It is set when the deployment has no
	// default model either, so those sessions — which cannot be summarised
	// yet — do not fill every batch and starve the organizations that can.
	RequireOrganizationModel bool
}

// ClaimRequest acquires one session just before work starts; an empty SessionID
// selects the next eligible quiet session. Token must be unique per acquisition.
// Persistence owns the lease clock, retry eligibility and fair attempt ordering.
type ClaimRequest struct {
	SessionID   string
	QuietBefore time.Time
	Filter      PendingFilter
	Token       string
	Lease       time.Duration
}

// SessionClaim is a capability to complete, renew or release ONE acquisition.
// Fence never resets across attempts or successful generations of this session.
type SessionClaim struct {
	SessionID      string
	OrganizationID uint
	UserID         uint
	Token          string
	Fence          int64
	Attempt        int
	LeaseUntil     time.Time
}

// Store is the persistence side. Session-claim mutations validate organization,
// owner, monotone fence and an unexpired lease using the persistence clock. Claims
// and completion are short transactions; no transaction spans Generator.Complete.
type Store interface {
	ClaimSession(ctx context.Context, req ClaimRequest) (*SessionClaim, error)
	RenewSessionClaim(ctx context.Context, claim SessionClaim, lease time.Duration) (bool, error)
	ReleaseSessionClaim(ctx context.Context, claim SessionClaim, retryAfter time.Duration) (bool, error)
	SessionFacts(ctx context.Context, sessionID string) (*SessionFacts, error)
	Captures(ctx context.Context, sessionID string) ([]Capture, error)
	ToolEvents(ctx context.Context, facts *SessionFacts) ([]ToolEvent, error)
	// PutSessionSummary atomically fences the write, deletes only scoped consumed
	// IDs and releases this claim. New captures are not consumed by completion.
	PutSessionSummary(ctx context.Context, claim SessionClaim, s *SessionSummary, consumedCaptureIDs []int64) error
	GetSessionSummary(ctx context.Context, organizationID uint, sessionID string) (*SessionSummary, error)
	// SessionsForDigest lists the scope's sessions in the window with their
	// summaries where one exists (summary fields empty otherwise).
	SessionsForDigest(ctx context.Context, req DigestRequest) ([]SessionForDigest, error)
	GetDigest(ctx context.Context, req DigestRequest) (*Digest, error)
	PutDigest(ctx context.Context, d *Digest) error
	// GetDayDigests reads the cached day texts of the scope for the given
	// local dates (YYYY-MM-DD) at req.TZOffsetMinutes, keyed by date.
	GetDayDigests(ctx context.Context, req DigestRequest, days []string) (map[string]*DayDigest, error)
	PutDayDigest(ctx context.Context, d *DayDigest) error
	// SweepCaptures drops prompts older than before, summarised or not.
	SweepCaptures(ctx context.Context, before time.Time) (int64, error)
	// AdoptRequestPrompts moves staged request prompts whose session
	// row exists into the captures the summariser reads.
	AdoptRequestPrompts(ctx context.Context) (int, error)
	// PromptsWaiting reports whether a summary may still come: a prompt
	// captured or staged and not yet summarised, or a session with
	// telemetry, whose prompts can arrive later.
	PromptsWaiting(ctx context.Context, organizationID uint, sessionID string) (bool, error)
}

// Generator is the one model call, made on behalf of an organization: a
// system instruction and a user message in, the model's text and the id of
// the model that answered out. Implementations live in infrastructure and
// decide which model an organization's summaries use — the internal model a
// platform administrator chose for it, else the deployment default. Complete
// returns ErrNoModel when the organization has neither; the caller keeps the
// captures and tries again on a later sweep.
type Generator interface {
	Complete(ctx context.Context, organizationID uint, system, user string) (text, model string, err error)
	// Available reports whether Complete has a model to call for the
	// organization, without calling it. The handler gate reads this.
	Available(ctx context.Context, organizationID uint) bool
	// RequiresOrganizationModel reports that no deployment-wide default
	// exists, so only organizations with a chosen model are worth sweeping.
	RequiresOrganizationModel() bool
}

// Warnings every generated shape carries.
var Warnings = []string{
	"Summaries are generated text: they describe what was asked and what the client reported, and can be wrong. They never quote a prompt.",
	"Prompt text is kept only until a summary exists, and is dropped after the retention bound regardless.",
}
