package capture

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// ── search and browse (org-admin surface) ───────────────────────────────────

// Row is one captured request as the browse surface lists it: the index row
// plus the joined person and the metered cost from token_usage.
type Row struct {
	ExecutionID         string    `json:"execution_id"`
	CreatedAt           time.Time `json:"created_at"`
	UserID              string    `json:"user_id"`
	UserEmail           string    `json:"user_email"`
	UserName            string    `json:"user_name"`
	TeamID              *int64    `json:"team_id"`
	ModelRequested      string    `json:"model_requested"`
	ModelUpstream       string    `json:"model_upstream"`
	Provider            string    `json:"provider"`
	ClientName          string    `json:"client_name"`
	Tags                []string  `json:"tags"`
	Status              int       `json:"status"`
	UpstreamStatus      int       `json:"upstream_status"`
	ErrorClass          string    `json:"error_class"`
	FinishReason        string    `json:"finish_reason"`
	Stream              bool      `json:"stream"`
	Partial             bool      `json:"partial"`
	Truncated           bool      `json:"truncated"`
	ContentOmitted      bool      `json:"content_omitted"`
	PromptTokens        int       `json:"prompt_tokens"`
	CompletionTokens    int       `json:"completion_tokens"`
	CacheReadTokens     int       `json:"cache_read_tokens"`
	CacheCreationTokens int       `json:"cache_creation_tokens"`
	DurationMS          int       `json:"duration_ms"`
	TTFTMS              int       `json:"ttft_ms"`
	CostUSD             *string   `json:"cost_usd"`
	SessionKey          string    `json:"session_key"`
	ClientSessionID     string    `json:"client_session_id"`
	LaunchID            string    `json:"launch_id"`
	Preview             string    `json:"preview"`
	CaptureMode         string    `json:"capture_mode"`
	StorageProvider     string    `json:"storage_provider"`
	Bucket              string    `json:"bucket"`
	ObjectKey           string    `json:"object_key"`
	Redactions          int       `json:"redactions"`
	Dialect             string    `json:"dialect"`
}

// Filter narrows a list of records or sessions.
type Filter struct {
	Tags    []string
	UserID  string
	Model   string
	Client  string
	Session string
	// Status is "ok" (2xx), "error" (everything else) or "".
	Status string
	From   time.Time
	To     time.Time
	Query  string
	Cursor string
	Limit  int
}

// Summary totals a filtered list.
type Summary struct {
	Records          int64  `json:"records"`
	Sessions         int64  `json:"sessions"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	CostUSD          string `json:"cost_usd"`
	Failed           int64  `json:"failed"`
}

// SessionRow is one trajectory.
type SessionRow struct {
	SessionKey       string     `json:"session_key"`
	UserID           string     `json:"user_id"`
	UserEmail        string     `json:"user_email"`
	UserName         string     `json:"user_name"`
	ClientName       string     `json:"client_name"`
	Tags             []string   `json:"tags"`
	Labels           []string   `json:"labels"`
	Resolved         *bool      `json:"resolved"`
	Reward           *float64   `json:"reward"`
	LabelSource      *string    `json:"label_source"`
	Note             *string    `json:"note"`
	LabelTime        *time.Time `json:"label_time"`
	RecordCount      int        `json:"record_count"`
	FirstAt          time.Time  `json:"first_at"`
	LastAt           time.Time  `json:"last_at"`
	PromptTokens     int64      `json:"prompt_tokens"`
	CompletionTokens int64      `json:"completion_tokens"`
	CostUSD          *string    `json:"cost_usd"`
	Models           []string   `json:"models"`
	Title            string     `json:"title"`
	StorageProvider  string     `json:"-"`
	ManifestKey      string     `json:"-"`
}

// Telemetry is what the Insights side knows about a session (client_sessions).
type Telemetry struct {
	Prompts       int    `json:"prompts"`
	ToolDecisions int    `json:"tool_decisions"`
	ToolResults   int    `json:"tool_results"`
	APIErrors     int    `json:"api_errors"`
	PullRequests  int    `json:"pull_requests"`
	LinesAdded    int    `json:"lines_added"`
	LinesRemoved  int    `json:"lines_removed"`
	Commits       int    `json:"commits"`
	ActiveMinutes int    `json:"active_minutes"`
	Repository    string `json:"repository"`
}

// Labels are post-hoc outcome labels (docs §3.4).
type Labels struct {
	Labels      []string `json:"labels"`
	Resolved    *bool    `json:"resolved"`
	Reward      *float64 `json:"reward"`
	LabelSource *string  `json:"label_source"`
	Note        *string  `json:"note"`
}

// Validate checks a labels write.
func (l Labels) Validate() error {
	if l.Reward != nil && (*l.Reward < 0 || *l.Reward > 1) {
		return invalid("reward must be between 0 and 1")
	}
	if l.LabelSource != nil {
		switch *l.LabelSource {
		case "tests", "user", "llm_judge", "heuristic":
		default:
			return invalid("label_source must be tests, user, llm_judge or heuristic")
		}
	}
	return nil
}

// BrowseRepository is the read side and the session/export tables.
type BrowseRepository interface {
	List(ctx context.Context, orgID uint, f Filter) ([]Row, string, error)
	Summarize(ctx context.Context, orgID uint, f Filter) (Summary, error)
	Record(ctx context.Context, orgID uint, executionID string) (Row, error)
	SessionRecords(ctx context.Context, orgID uint, sessionKey string, limit int) ([]Row, error)
	// UserSessionRecords is SessionRecords limited to one user's records.
	UserSessionRecords(ctx context.Context, orgID uint, sessionKey, userID string, limit int) ([]Row, error)
	Sessions(ctx context.Context, orgID uint, f Filter) ([]SessionRow, string, error)
	Session(ctx context.Context, orgID uint, sessionKey string) (SessionRow, error)
	SessionTelemetry(ctx context.Context, orgID uint, sessionKey string) (*Telemetry, error)
	SetLabels(ctx context.Context, orgID uint, sessionKey string, l Labels, by *uint) error
	// FoldSessions upserts capture_sessions from records uploaded since the
	// watermark and returns the sessions whose manifest is due.
	FoldSessions(ctx context.Context, since time.Time) (int64, error)
	DueManifests(ctx context.Context, limit int) ([]SessionRow, []uint, error)
	Facets(ctx context.Context, orgID uint, from, to time.Time) (Facets, error)
	MarkManifest(ctx context.Context, orgID uint, sessionKey, key string) error

	CreateExport(ctx context.Context, e Export) error
	Exports(ctx context.Context, orgID uint, limit int) ([]Export, error)
	// SelfExports lists one member's own (scope self) exports, newest first.
	SelfExports(ctx context.Context, orgID uint, userID string, limit int) ([]Export, error)
	// CreateSelfExport queues a member's own export unless that member
	// already has one queued or running; it reports whether it queued.
	CreateSelfExport(ctx context.Context, e Export) (bool, error)
	// SelfCounts counts one member's own records in a window.
	SelfCounts(ctx context.Context, orgID uint, userID string, from, to time.Time) (SelfCounts, error)
	// ForeignSessionKeys returns the keys among keys in which the member
	// wrote no record.
	ForeignSessionKeys(ctx context.Context, orgID uint, userID string, keys []string) ([]string, error)
	// SharedSessionKeys returns the keys among keys holding a record by
	// anyone but the member, read live (not from the folded session).
	SharedSessionKeys(ctx context.Context, orgID uint, userID string, keys []string) ([]string, error)
	Export(ctx context.Context, orgID uint, id string) (Export, error)
	// ClaimExport leases one queued (or lease-expired) export, never two of
	// one organization at once. The returned export carries the lease it
	// holds in LeaseUntil: that value is the claimant's fencing token.
	ClaimExport(ctx context.Context, lease time.Duration) (*Export, error)
	// RenewExport extends a running export's lease, fenced on the lease the
	// caller holds. It returns the new lease, or nil when the lease is no
	// longer the caller's (another worker reclaimed it).
	RenewExport(ctx context.Context, id string, held time.Time, lease time.Duration) (*time.Time, error)
	// FinishExport records the outcome, fenced on e.LeaseUntil. It reports
	// false (and writes nothing) when the lease is no longer the caller's.
	FinishExport(ctx context.Context, e Export) (bool, error)
	ExportSessions(ctx context.Context, orgID uint, req ExportRequest, limit int) ([]SessionRow, error)
	// PreviewExport aggregates, in one query, the sessions ExportSessions
	// would select with max_turns applied (Sessions, Steps and Labelled;
	// ApproxBytes and UpperBound are the caller's). Filters that need the
	// bodies are not applied, so the counts are an upper bound then.
	PreviewExport(ctx context.Context, orgID uint, req ExportRequest) (ExportPreview, error)
}

func (s *Service) browse() (BrowseRepository, error) {
	br, ok := s.repo.(BrowseRepository)
	if !ok || br == nil {
		return nil, errors.New("capture browsing is not available on this deployment")
	}
	return br, nil
}

// List returns one page of records and the filter's totals.
func (s *Service) List(ctx context.Context, orgID uint, f Filter) ([]Row, string, Summary, error) {
	br, err := s.browse()
	if err != nil {
		return nil, "", Summary{}, err
	}
	f = f.withDefaults()
	rows, next, err := br.List(ctx, orgID, f)
	if err != nil {
		return nil, "", Summary{}, err
	}
	sum, err := br.Summarize(ctx, orgID, f)
	return rows, next, sum, err
}

func (f Filter) withDefaults() Filter {
	if f.To.IsZero() {
		f.To = time.Now().UTC().Add(time.Minute)
	}
	if f.From.IsZero() {
		f.From = f.To.Add(-24 * time.Hour)
	}
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	return f
}

// Detail is one record with its stored object rehydrated.
type Detail struct {
	Record   Row            `json:"record"`
	Envelope map[string]any `json:"envelope"`
	RawURL   string         `json:"raw_url"`
	// RawServed is set when the store cannot presign (local storage): the
	// HTTP layer then links RawURL to its own authenticated raw route.
	RawServed bool `json:"-"`
}

// Record reads one record's object from its bucket and rebuilds the request
// from its prompt blocks.
func (s *Service) Record(ctx context.Context, orgID uint, executionID string, presignTTL time.Duration) (Detail, error) {
	br, err := s.browse()
	if err != nil {
		return Detail{}, err
	}
	row, err := br.Record(ctx, orgID, executionID)
	if err != nil {
		return Detail{}, err
	}
	store, err := s.StoreFor(ctx, orgID, row.StorageProvider)
	if err != nil {
		return Detail{}, err
	}
	env, err := s.loadEnvelope(ctx, store, orgID, row.ObjectKey, newBlockCache())
	if err != nil {
		return Detail{}, err
	}
	url, err := store.Presign(ctx, row.ObjectKey, presignTTL)
	return Detail{Record: row, Envelope: env, RawURL: url, RawServed: errors.Is(err, ErrPresignUnsupported)}, nil
}

// blockCache memoises blocks across the records of one read (a session's
// records share almost all of theirs).
type blockCache struct {
	mu sync.Mutex
	m  map[string][]byte
}

func newBlockCache() *blockCache { return &blockCache{m: map[string][]byte{}} }

func (s *Service) loadEnvelope(ctx context.Context, store ObjectStore, orgID uint, key string, cache *blockCache) (map[string]any, error) {
	gz, err := store.Get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("read record object: %w", err)
	}
	raw, err := Gunzip(gz)
	if err != nil {
		return nil, err
	}
	var env map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return nil, err
	}
	req, _ := env["request"].(map[string]any)
	if req == nil {
		return env, nil
	}
	body, ok := req["body"].(map[string]any)
	if !ok || body["fields"] == nil {
		return env, nil
	}
	var split SplitRequest
	b, _ := json.Marshal(body)
	if err := json.Unmarshal(b, &split); err != nil {
		return env, nil
	}
	refs := append([]string{}, split.SystemRefs...)
	refs = append(refs, split.MessageRefs...)
	if split.ToolsRef != "" {
		refs = append(refs, split.ToolsRef)
	}
	blocks := map[string][]byte{}
	for _, ref := range refs {
		cache.mu.Lock()
		cached, hit := cache.m[ref]
		cache.mu.Unlock()
		if hit {
			blocks[ref] = cached
			continue
		}
		gzb, err := store.Get(ctx, BlockKey(store.Prefix(), orgID, ref))
		if err != nil {
			continue
		}
		if plain, err := Gunzip(gzb); err == nil {
			blocks[ref] = plain
			cache.mu.Lock()
			cache.m[ref] = plain
			cache.mu.Unlock()
		}
	}
	// Split stored fields with UseNumber lost on the Marshal round trip above;
	// keep the original decoded fields.
	if fields, ok := body["fields"].(map[string]any); ok {
		split.Fields = fields
	}
	req["body"] = Join(split, blocks)
	return env, nil
}

// Sessions lists trajectories.
func (s *Service) Sessions(ctx context.Context, orgID uint, f Filter) ([]SessionRow, string, error) {
	br, err := s.browse()
	if err != nil {
		return nil, "", err
	}
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	if f.To.IsZero() {
		f.To = time.Now().UTC().Add(time.Minute)
	}
	if f.From.IsZero() {
		f.From = f.To.AddDate(0, 0, -30)
	}
	return br.Sessions(ctx, orgID, f)
}

// SessionDetail is one trajectory with its records.
type SessionDetail struct {
	Session   SessionRow `json:"session"`
	Records   []Row      `json:"records"`
	Telemetry *Telemetry `json:"telemetry"`
}

// Session reads one trajectory.
func (s *Service) Session(ctx context.Context, orgID uint, key string) (SessionDetail, error) {
	br, err := s.browse()
	if err != nil {
		return SessionDetail{}, err
	}
	row, err := br.Session(ctx, orgID, key)
	if err != nil {
		return SessionDetail{}, err
	}
	recs, err := br.SessionRecords(ctx, orgID, key, 1000)
	if err != nil {
		return SessionDetail{}, err
	}
	tel, _ := br.SessionTelemetry(ctx, orgID, key)
	return SessionDetail{Session: row, Records: recs, Telemetry: tel}, nil
}

// SetLabels stores post-hoc labels on a session.
func (s *Service) SetLabels(ctx context.Context, orgID uint, key string, l Labels, by *uint) (SessionRow, error) {
	br, err := s.browse()
	if err != nil {
		return SessionRow{}, err
	}
	if err := l.Validate(); err != nil {
		return SessionRow{}, err
	}
	if _, err := br.Session(ctx, orgID, key); err != nil {
		return SessionRow{}, err
	}
	if l.Labels == nil {
		l.Labels = []string{}
	}
	for i, v := range l.Labels {
		l.Labels[i] = strings.ToLower(strings.TrimSpace(v))
	}
	if err := br.SetLabels(ctx, orgID, key, l, by); err != nil {
		return SessionRow{}, err
	}
	return br.Session(ctx, orgID, key)
}

// Facets are the values the filters can take in a window.
type Facets struct {
	Users   []FacetUser `json:"users"`
	Models  []string    `json:"models"`
	Clients []string    `json:"clients"`
	Tags    []string    `json:"tags"`
}

// FacetUser is one person with records in the window.
type FacetUser struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

// Facets lists filter values for a window (default: last 30 days).
func (s *Service) Facets(ctx context.Context, orgID uint, from, to time.Time) (Facets, error) {
	br, err := s.browse()
	if err != nil {
		return Facets{}, err
	}
	if to.IsZero() {
		to = time.Now().UTC().Add(time.Minute)
	}
	if from.IsZero() {
		from = to.AddDate(0, 0, -30)
	}
	return br.Facets(ctx, orgID, from, to)
}
