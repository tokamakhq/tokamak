// Package insightlink joins the gateway's metered requests (token_usage) to the
// coding-tool sessions Insights reads (client_sessions), by evidence, in tiers:
//
//	request  — the request id the client saw on its response and recorded in
//	           its telemetry equals the id the gateway stamped on the row;
//	session  — the session id the agent put in its request body or headers
//	           names a session row (a telemetry session, or one this package
//	           builds from the requests alone);
//	launch   — the launch id `tokamak launch` minted rides on both the
//	           requests and the exports;
//	window   — owner, key and time window, the old read-time match, kept as
//	           the last resort and flagged as an upper bound where sessions
//	           overlap;
//	none     — nothing to join to.
//
// The result is a ledger (session_usage_links) and a rollup on the session
// row (metered_*), both projections of token_usage: the fact table stays the
// only source of money and request volume, and nothing here writes to it.
// Sessions the reconciler builds from requests alone carry source 'api' so a
// reader can tell "no telemetry was received" from "the client reported
// nothing".
//
// Router-vocabulary domain, next to clientsessions and clienttelemetry: no
// price, quota, reservation or billing dependency (AGENTS.md R12).
package insightlink

import (
	"context"
	"time"

	"tokamak/core/internal/domain/clientsessions"
)

// Tier is how a request was joined to a session, strongest first.
type Tier string

const (
	TierRequest Tier = clientsessions.LinkRequest
	TierSession Tier = clientsessions.LinkSession
	TierLaunch  Tier = clientsessions.LinkLaunch
	TierWindow  Tier = clientsessions.LinkWindow
	TierNone    Tier = clientsessions.LinkNone
)

// Rank orders tiers for "best link of a session": lower is stronger.
func (t Tier) Rank() int {
	switch t {
	case TierRequest:
		return 1
	case TierSession:
		return 2
	case TierLaunch:
		return 3
	case TierWindow:
		return 4
	default:
		// values not listed above need no handling here
	}
	return 5
}

// Config is the reconciler's cadence and bounds.
type Config struct {
	// Interval is the tick; a link is re-evaluated at most once per tick.
	Interval time.Duration
	// Lookback bounds re-evaluation of weak links (none, window, or joined
	// to a request-derived session): telemetry that arrives later than this
	// after the request is not waited for.
	Lookback time.Duration
	// SessionGap is the silence that ends a request-derived session: two
	// requests of one owner on one key further apart than this belong to
	// different sessions.
	SessionGap time.Duration
	// Batch is rows per pass; MaxPasses bounds one tick's backfill.
	Batch     int
	MaxPasses int
	// FullRescan is how often the new-row phase re-reads the whole
	// retention window instead of only the ids above the scan floor
	// (ScanCursor). It bounds how late a row the floor cannot vouch for is
	// linked: one whose inserting transaction stayed open longer than
	// CommitSlack, or one whose link was deleted (a cascade from a deleted
	// session) after it was examined.
	FullRescan time.Duration
	// CommitSlack is how long an observed id ceiling waits before it becomes
	// the scan floor: token_usage ids are drawn before their transaction
	// commits, so a lower id can become visible after a higher one. Every
	// insert transaction that ends within the slack is read by an
	// incremental scan; a longer one waits for the next full rescan.
	CommitSlack time.Duration
}

// Defaults; DefaultRetention mirrors the telemetry retention (93 days): a
// request older than that has no session to meet.
const (
	DefaultInterval   = 2 * time.Minute
	DefaultLookback   = 48 * time.Hour
	DefaultSessionGap = 30 * time.Minute
	DefaultBatch      = 5000
	DefaultMaxPasses  = 20
	DefaultRetention  = 93 * 24 * time.Hour
	// DefaultFullRescan and DefaultCommitSlack bound the scan cursor.
	DefaultFullRescan  = 30 * time.Minute
	DefaultCommitSlack = 10 * time.Minute
	// RequestRefWindow bounds the request-tier join in time: an event that
	// records a request id is exported within minutes of the request.
	RequestRefWindow = 2 * time.Hour
)

func (c Config) withDefaults() Config {
	if c.Interval < 30*time.Second {
		c.Interval = DefaultInterval
	}
	if c.Lookback <= 0 {
		c.Lookback = DefaultLookback
	}
	if c.SessionGap <= 0 {
		c.SessionGap = DefaultSessionGap
	}
	if c.Batch <= 0 || c.Batch > 10000 {
		c.Batch = DefaultBatch
	}
	if c.MaxPasses <= 0 {
		c.MaxPasses = DefaultMaxPasses
	}
	if c.FullRescan <= 0 {
		c.FullRescan = DefaultFullRescan
	}
	if c.CommitSlack <= 0 {
		c.CommitSlack = DefaultCommitSlack
	}
	return c
}

// Request is one metered row as the reconciler sees it: identity and the
// client-attached labels, never the counts (the rollup reads those in SQL).
type Request struct {
	ID             int64
	CreatedAt      time.Time
	OrganizationID uint
	UserID         uint
	TeamID         *uint
	// APIKeyID is "" when the row carried none (a session credential).
	APIKeyID   string
	ClientName string
	// UserAgent lets a row written before the User-Agent fallback existed
	// (client_name NULL, user_agent "claude-cli/…") still name its client.
	UserAgent string
	Model     string
	// The three labels usagemeta stamps; "" when absent.
	LaunchID          string
	ClientSessionID   string
	UpstreamRequestID string
	RequestID         string
	// PriorSession and PriorTier are the decision the row carried before a
	// re-evaluation; both "" for a row seen for the first time.
	PriorSession string
	PriorTier    Tier
}

// Owner is the (organization, user, key) a request-derived session belongs to.
type Owner struct {
	OrganizationID uint
	UserID         uint
	APIKeyID       string
}

func (r Request) owner() Owner {
	return Owner{OrganizationID: r.OrganizationID, UserID: r.UserID, APIKeyID: r.APIKeyID}
}

// Link is the decision for one request. SessionRowID is "" with TierNone.
type Link struct {
	RequestID      int64
	CreatedAt      time.Time
	OrganizationID uint
	SessionRowID   string
	Tier           Tier
	// Unchanged marks a re-evaluated request whose stored decision is already
	// this one (same tier, same target): Apply only refreshes its decision
	// time, so the re-evaluation rotation advances without rewriting it.
	Unchanged bool
}

// APISession is a client_sessions row built or extended from requests alone
// (source 'api'). The window is min/max of its requests' created_at; the
// upsert widens, never narrows, and never touches a telemetry session.
type APISession struct {
	RowID          string
	OrganizationID uint
	UserID         uint
	TeamID         *uint
	APIKeyID       string
	SessionID      string
	ClientName     string
	LaunchID       string
	StartedAt      time.Time
	LastSeenAt     time.Time
	Models         []string
}

// Resolution is one pass's output: the links to record, the request-derived
// sessions to upsert first (an existing gap session only when this pass
// widened it or added to it), and every session whose rollup must be
// recomputed (new targets and prior targets alike).
type Resolution struct {
	Links    []Link
	Sessions []APISession
	Touched  []string
}

// Stats is what one tick did. Skipped is true when another process held the
// tick and this one did nothing.
type Stats struct {
	Linked      int
	Reevaluated int
	// Unchanged counts re-evaluated links whose decision stood.
	Unchanged int
	ByTier    map[Tier]int
	Swept     int64
	Skipped   bool
	// FullScan is true when the new-row phase read the whole retention
	// window; false when it read only ids above the scan floor.
	FullScan bool
}

// ScanCursor is the reconciler's durable progress over token_usage (core
// the schema, one row per schema). It is a cache of work already done: losing it
// only makes the next tick a full scan.
//
// Invariant, kept by Service.tick: every metered row with id <= Floor was
// examined by a complete scan, unless the transaction that inserted it was
// still open more than the commit slack after a higher id had become
// visible. The periodic full rescan covers that case and every other way a
// row can lose its link after it was examined.
type ScanCursor struct {
	// Stored is false when no cursor has been saved yet.
	Stored bool
	// Floor: incremental scans read only ids above it.
	Floor int64
	// PendingFloor is the highest visible id read at PendingAt (database
	// clock) before a complete scan. It becomes the Floor once a later
	// complete scan starts at least the commit slack after PendingAt.
	PendingFloor int64
	PendingAt    time.Time
	// OptIn is the opted-in organization set (fingerprint) that the last
	// complete full scan covered. FullScanAt is when that scan started.
	OptIn      string
	FullScanAt time.Time
}

// ScanFrontier is read before a tick's new-row scan, in one statement.
type ScanFrontier struct {
	// Now is the database clock; every cursor time is on it, so replica clock
	// skew never shortens the commit slack.
	Now time.Time
	// Top is the highest token_usage id visible (0 when none).
	Top int64
	// OptIn fingerprints the organizations with Insights on right now.
	OptIn string
}

// Repository is the persistence side. Every query is bounded by the arrays
// or the time range it is given; Apply is the only writer and writes in one
// transaction.
type Repository interface {
	// Exclusive runs fn as the only tick in the deployment: it takes a
	// non-blocking, deployment-wide hold and, when it gets it, calls fn with
	// a repository pinned to the session that holds it, releasing the hold
	// when fn returns. When another process holds it, fn is not called and
	// Exclusive reports false. The hold never waits and is never kept past fn.
	Exclusive(ctx context.Context, fn func(Repository) error) (bool, error)
	// Unlinked lists metered rows since `since` that have no link row yet,
	// oldest first, for organizations with Insights on. afterID > 0 limits
	// it to ids above afterID (an incremental scan); 0 reads every id.
	Unlinked(ctx context.Context, since time.Time, afterID int64, limit int) ([]Request, error)
	// ScanState reads the stored cursor and, in the same statement, the
	// frontier: the database clock, the highest visible token_usage id and
	// the current opt-in fingerprint.
	ScanState(ctx context.Context) (ScanCursor, ScanFrontier, error)
	// SaveScanCursor stores the cursor (Stored is ignored).
	SaveScanCursor(ctx context.Context, c ScanCursor) error
	// Stale lists rows whose link is weak (none, window, or to a
	// request-derived session) inside the lookback and decided before
	// `decidedBefore`, for organizations with Insights on (the same opt-in
	// as Unlinked), oldest decision first, with PriorSession and PriorTier
	// filled.
	Stale(ctx context.Context, since, decidedBefore time.Time, limit int) ([]Request, error)
	// RequestMatches answers the request tier: request id → session row id
	// for rows whose upstream or gateway request id a telemetry event of
	// the same owner recorded.
	RequestMatches(ctx context.Context, reqs []Request) (map[int64]string, error)
	// SessionSources answers which of the given session row ids exist, with
	// their source.
	SessionSources(ctx context.Context, rowIDs []string) (map[string]string, error)
	// LaunchMatches answers the launch tier against telemetry sessions.
	LaunchMatches(ctx context.Context, reqs []Request) (map[int64]string, error)
	// WindowMatches answers the window tier against telemetry sessions.
	WindowMatches(ctx context.Context, reqs []Request, slack time.Duration) (map[int64]string, error)
	// APISessions lists the gap-derived sessions (session id prefix
	// GapSessionPrefix) of the owners, last seen since `since`.
	APISessions(ctx context.Context, owners []Owner, since time.Time) ([]APISession, error)
	// Apply upserts the sessions, records the links (an Unchanged link only
	// has its decision time refreshed) and recomputes the rollup of every
	// touched session, writing a session only when a figure differs;
	// request-derived sessions left with no links are deleted.
	Apply(ctx context.Context, res Resolution) error
	// Sweep drops link rows whose request is older than `before`.
	Sweep(ctx context.Context, before time.Time) (int64, error)
}

// GapSessionPrefix names request-derived sessions built by silence gaps (the
// owner+key fallback). LaunchSessionPrefix ones are built per launch id and
// meet the telemetry side's fallback of the same name.
const (
	GapSessionPrefix    = "api:"
	LaunchSessionPrefix = "launch:"
)
