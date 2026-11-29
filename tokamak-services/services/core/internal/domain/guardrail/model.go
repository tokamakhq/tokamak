package guardrail

import (
	"context"
	"errors"
	"time"
)

// FeatureKey is the per-organization feature that unlocks guardrails.
const FeatureKey = "guardrails"

// Platform enforcement modes (the incident lever).
const (
	EnforcementEnforce  = "enforce"
	EnforcementFlagOnly = "flag_only"
	EnforcementOff      = "off"
)

// Fail modes and truncation behaviour.
const (
	FailOpen          = "open"
	FailClosed        = "closed"
	OnTruncateAllow   = "allow"
	OnTruncateBlock   = "block"
	DefaultMaxScan    = 4 << 20
	DefaultRetention  = 30
	maxEventsPageSize = 200
)

var (
	ErrNotFound = errors.New("guardrail not found")
	ErrConflict = errors.New("guardrail changed since it was read")
)

// Settings are an organization's guardrail settings.
type Settings struct {
	FailMode          string    `json:"fail_mode"`
	LogMatchedContent bool      `json:"log_matched_content"`
	RetentionDays     int       `json:"retention_days"`
	MaxScanBytes      int       `json:"max_scan_bytes"`
	OnTruncate        string    `json:"on_truncate"`
	CloakKeyVersion   int       `json:"cloak_key_version"`
	CloakKeyRotatedAt time.Time `json:"cloak_key_rotated_at"`
	UpdatedBy         string    `json:"updated_by"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// DefaultSettings applies when an organization never saved any.
func DefaultSettings() Settings {
	return Settings{FailMode: FailOpen, RetentionDays: DefaultRetention, MaxScanBytes: DefaultMaxScan,
		OnTruncate: OnTruncateAllow, CloakKeyVersion: 1}
}

// Normalize validates settings.
func (s *Settings) Normalize() error {
	if s.FailMode == "" {
		s.FailMode = FailOpen
	}
	if s.FailMode != FailOpen && s.FailMode != FailClosed {
		return invalid("fail_mode must be open or closed")
	}
	if s.RetentionDays == 0 {
		s.RetentionDays = DefaultRetention
	}
	if s.RetentionDays < 1 || s.RetentionDays > 365 {
		return invalid("retention_days must be between 1 and 365")
	}
	if s.MaxScanBytes == 0 {
		s.MaxScanBytes = DefaultMaxScan
	}
	if s.MaxScanBytes < 64<<10 || s.MaxScanBytes > 32<<20 {
		return invalid("max_scan_bytes must be between 64 KiB and 32 MiB")
	}
	if s.OnTruncate == "" {
		s.OnTruncate = OnTruncateAllow
	}
	if s.OnTruncate != OnTruncateAllow && s.OnTruncate != OnTruncateBlock {
		return invalid("on_truncate must be allow or block")
	}
	if s.CloakKeyVersion < 1 {
		s.CloakKeyVersion = 1
	}
	return nil
}

// PlatformSettings is the platform-wide switch.
type PlatformSettings struct {
	Enforcement string    `json:"enforcement"`
	UpdatedBy   string    `json:"updated_by"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Binding attaches a policy to one API key.
type Binding struct {
	APIKeyID   string    `json:"api_key_id"`
	KeyName    string    `json:"key_name"`
	PolicyID   string    `json:"policy_id"`
	PolicyName string    `json:"policy_name"`
	BoundBy    string    `json:"bound_by"`
	BoundAt    time.Time `json:"bound_at"`
}

// Event is one recorded match. Never billing evidence.
type Event struct {
	ID             int64      `json:"-"`
	PublicID       string     `json:"id"`
	OrganizationID uint       `json:"-"`
	ExecutionID    string     `json:"execution_id,omitempty"`
	APIKeyID       string     `json:"api_key_id,omitempty"`
	UserID         string     `json:"user_id,omitempty"`
	TeamID         int64      `json:"team_id,omitempty"`
	Client         string     `json:"client,omitempty"`
	PolicyID       int64      `json:"-"`
	PolicyName     string     `json:"policy"`
	PolicyVersion  int        `json:"policy_version"`
	RulesetVersion string     `json:"ruleset_version"`
	RuleID         string     `json:"rule_id"`
	RuleType       string     `json:"rule_type"`
	Entity         string     `json:"entity"`
	Stage          string     `json:"stage"`
	Action         string     `json:"action"`
	MatchCount     int        `json:"match_count"`
	JSONPath       string     `json:"path,omitempty"`
	Route          string     `json:"route"`
	Model          string     `json:"model,omitempty"`
	Score          float64    `json:"score"`
	Sample         string     `json:"sample,omitempty"`
	FalsePositive  bool       `json:"false_positive"`
	FPBy           string     `json:"false_positive_by,omitempty"`
	FPAt           *time.Time `json:"false_positive_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

// EventFilter narrows an events listing.
type EventFilter struct {
	Days     int
	PolicyID string
	Action   string
	Stage    string
	APIKeyID string
	RuleID   string
	Before   int64 // cursor: events with id < Before
	Limit    int
}

// DayCount is one day's counts by action.
type DayCount struct {
	Day   string `json:"day"`
	Block int64  `json:"block"`
	Mask  int64  `json:"mask"`
	Cloak int64  `json:"cloak"`
	Flag  int64  `json:"flag"`
}

// RuleCount is how often one rule/entity fired.
type RuleCount struct {
	Policy string `json:"policy"`
	RuleID string `json:"rule_id"`
	Entity string `json:"entity"`
	Count  int64  `json:"count"`
}

// Stats summarizes an organization's events.
type Stats struct {
	Days           int              `json:"days"`
	Total          int64            `json:"total"`
	ByAction       map[string]int64 `json:"by_action"`
	ByStage        map[string]int64 `json:"by_stage"`
	Daily          []DayCount       `json:"daily"`
	TopRules       []RuleCount      `json:"top_rules"`
	BlockedReqs    int64            `json:"blocked_requests"`
	FalsePositives int64            `json:"false_positives"`
	PerPolicy      map[string]int64 `json:"per_policy"`
}

// OrgSummary is the platform console's content-free view of one org.
type OrgSummary struct {
	OrganizationID uint                        `json:"organization_id"`
	Name           string                      `json:"name,omitempty"`
	FeatureEnabled bool                        `json:"feature_enabled"`
	Policies       int                         `json:"policies"`
	Disabled       int                         `json:"disabled_policies"`
	DefaultPolicy  string                      `json:"default_policy"`
	DefaultVersion int                         `json:"default_version"`
	BoundKeys      int                         `json:"bound_keys"`
	FailMode       string                      `json:"fail_mode"`
	ByAction       map[string]int64            `json:"by_action"`
	ByStage        map[string]map[string]int64 `json:"by_stage"`
	ResolveErrors  int64                       `json:"resolve_errors"`
	LastChangeAt   *time.Time                  `json:"last_change_at,omitempty"`
	LastChangeBy   string                      `json:"last_change_by,omitempty"`
}

// Repository is the persistence port.
type Repository interface {
	ListPolicies(ctx context.Context, orgID uint) ([]Policy, error)
	GetPolicy(ctx context.Context, orgID uint, publicID string) (*Policy, error)
	CreatePolicy(ctx context.Context, p *Policy) error
	// UpdatePolicy writes p when the stored version equals expectVersion and
	// appends the version row; ErrConflict otherwise.
	UpdatePolicy(ctx context.Context, p *Policy, expectVersion int, note string) error
	DeletePolicy(ctx context.Context, orgID uint, publicID string) error
	SetDefault(ctx context.Context, orgID uint, publicID string, by string) error
	History(ctx context.Context, orgID uint, publicID string) ([]PolicyVersion, error)

	ListBindings(ctx context.Context, orgID uint) ([]Binding, error)
	Bind(ctx context.Context, orgID uint, apiKeyID, keyName, policyPublicID, by string) error
	Unbind(ctx context.Context, orgID uint, apiKeyID string) error

	GetSettings(ctx context.Context, orgID uint) (*Settings, error)
	SaveSettings(ctx context.Context, orgID uint, s Settings) error
	GetPlatform(ctx context.Context) (*PlatformSettings, error)
	SavePlatform(ctx context.Context, s PlatformSettings) error

	InsertEvents(ctx context.Context, evs []Event) error
	ListEvents(ctx context.Context, orgID uint, f EventFilter) ([]Event, error)
	Stats(ctx context.Context, orgID uint, days int) (*Stats, error)
	MarkFalsePositive(ctx context.Context, orgID uint, publicID, by string, mark bool) error
	PurgeEvents(ctx context.Context, now time.Time) (int64, error)
	OrgSummaries(ctx context.Context, days int) ([]OrgSummary, error)
}

// FeatureSource answers whether an organization has the feature on.
type FeatureSource interface {
	FeatureEnabled(ctx context.Context, orgID uint, key string) (bool, error)
}
