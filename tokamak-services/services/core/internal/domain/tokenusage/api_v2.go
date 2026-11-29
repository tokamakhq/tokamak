package tokenusage

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"
)

// This file is the usage API v2 surface (analytics A6): the caller-facing
// generation detail, filtered activity, per-key aggregates, and the
// recent-generations listing. Everything here is scoped to one user — the
// caller — by construction; org- and platform-scoped variants live behind
// their own gates elsewhere.

// Generation is the single-request detail, the OpenRouter /api/v1/generation
// shape adapted to Tokamak's ontology. It is a projection of one token_usage
// row minus internal bookkeeping (reservation group, raw user id).
type Generation struct {
	ID        int64   `json:"id"`
	RequestID *string `json:"request_id"`
	// ExecutionID is the A0 EX-1 canonical generation id — the same value the
	// inference response returned as `execution_id` — and the key that joins
	// this row to its settlement. Absent on rows recorded before that schema change.
	ExecutionID *string `json:"execution_id,omitempty"`
	// BillingStatus is the closed vocabulary GET /v1/generation and the
	// inference response's `usage.cost_details.billing_status` already use:
	// final · pending · not_billed · cancelled. Derived from the billing
	// attempt and settlement rows by the same rule (billinggeneration.DeriveStatus);
	// `not_billed` when there is no attempt at all, which is every row on a
	// DISABLED deployment and every pre-billing row.
	BillingStatus       string          `json:"billing_status"`
	Model               string          `json:"model"`
	Provider            string          `json:"provider"`
	RoutingTarget       string          `json:"routing_target,omitempty"`
	PromptTokens        int             `json:"prompt_tokens"`
	CompletionTokens    int             `json:"completion_tokens"`
	CacheReadTokens     int             `json:"cache_read_tokens"`
	CacheCreationTokens int             `json:"cache_creation_tokens"`
	TotalTokens         int             `json:"total_tokens"`
	EstimatedCostUSD    decimal.Decimal `json:"estimated_cost_usd"`
	Stream              bool            `json:"stream"`
	Source              string          `json:"source"`
	Status              *int16          `json:"status,omitempty"`
	UpstreamStatus      *int16          `json:"upstream_status,omitempty"`
	ErrorClass          *string         `json:"error_class,omitempty"`
	UsageReported       *bool           `json:"usage_reported,omitempty"`
	FinishReason        *string         `json:"finish_reason,omitempty"`
	DurationMS          *int            `json:"duration_ms,omitempty"`
	TimeToFirstTokenMS  *int            `json:"time_to_first_token_ms,omitempty"`
	APIKeyID            *string         `json:"api_key_id,omitempty"`
	OrganizationID      *int64          `json:"organization_id,omitempty"`
	// The key's agent classification as admitted for THIS request:
	// request investigation shows the assignment the row observed, which can
	// differ from the key's current one after a reassignment.
	AgentType     *string `json:"agent_type,omitempty"`
	AgentID       *string `json:"agent_id,omitempty"`
	AgentRevision *int    `json:"agent_revision,omitempty"`
	// Tags are the request's own X-Tokamak-Tag labels, never the
	// organization's data capture default tags. Labels only.
	Tags []string `json:"tags,omitempty"`
	// ModelRoute is present when the request named the `tokamak/auto` virtual
	// model: Model is then the catalog model the router chose, and this says
	// what was asked for and why that model served it.
	ModelRoute *ModelRouteSummary `json:"model_route,omitempty"`
	CreatedAt  time.Time          `json:"created_at"`
}

// ModelRouteSummary is the part of an auto-routing decision
// (routing_decision.model_route, written by domain/modelrouter) a request
// view shows. The full decision — probabilities, rejected candidates,
// classifier latency — stays on the row.
type ModelRouteSummary struct {
	Requested      string   `json:"requested"`
	Tier           string   `json:"tier"`
	ClassifiedTier string   `json:"classified_tier,omitempty"`
	Reason         string   `json:"reason"`
	Confidence     *float64 `json:"confidence,omitempty"`
	Cached         bool     `json:"cached,omitempty"`
	// BaselineModel and BaselineCostUSD are the always-strongest-tier
	// alternative and the same tokens priced at it (see WithRouteBaseline);
	// absent when either price is unknown.
	BaselineModel   string           `json:"baseline_model,omitempty"`
	BaselineCostUSD *decimal.Decimal `json:"baseline_cost_usd,omitempty"`
	// Task is the kind of work the classifier named, and PickedBy why a model
	// other than the tier's first served (strength, native_api).
	Task     string `json:"task,omitempty"`
	PickedBy string `json:"picked_by,omitempty"`
	// Correction: the request corrected the previous turn's answer, which
	// PreviousModel / PreviousTier gave. Sticky: it stayed on the previous
	// turn's model for its prompt cache.
	Correction    bool   `json:"correction,omitempty"`
	PreviousModel string `json:"previous_model,omitempty"`
	PreviousTier  string `json:"previous_tier,omitempty"`
	Sticky        bool   `json:"sticky,omitempty"`
}

// modelRouteOf reads the auto-routing summary from a routing_decision
// document; nil when the request was not auto-routed or the document does not
// parse (a row must still list if its evidence is damaged). Rows written by
// the batch path before it was fixed hold the document double-encoded — a
// jsonb string of escaped JSON — so a string is unwrapped once first.
func modelRouteOf(routingDecision *string) *ModelRouteSummary {
	if routingDecision == nil || !strings.Contains(*routingDecision, "model_route") {
		return nil
	}
	raw := []byte(*routingDecision)
	var wrapped string
	if err := json.Unmarshal(raw, &wrapped); err == nil {
		raw = []byte(wrapped)
	}
	var doc struct {
		ModelRoute *ModelRouteSummary `json:"model_route"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.ModelRoute == nil || doc.ModelRoute.Requested == "" {
		return nil
	}
	return doc.ModelRoute
}

// GenerationFromRow projects a token_usage row into the caller-facing shape.
func GenerationFromRow(row *TokenUsage) *Generation {
	if row == nil {
		return nil
	}
	return &Generation{
		ID:                  row.ID,
		RequestID:           row.RequestID,
		ExecutionID:         row.ExecutionID,
		BillingStatus:       BillingStatusNotBilled,
		Model:               row.Model,
		Provider:            row.Provider,
		RoutingTarget:       row.RoutingTarget,
		PromptTokens:        row.PromptTokens,
		CompletionTokens:    row.CompletionTokens,
		CacheReadTokens:     row.CacheReadTokens,
		CacheCreationTokens: row.CacheCreationTokens,
		TotalTokens:         row.TotalTokens,
		EstimatedCostUSD:    row.EstimatedCostUSD,
		Stream:              row.Stream,
		Source:              row.Source,
		Status:              row.Status,
		UpstreamStatus:      row.UpstreamStatus,
		ErrorClass:          row.ErrorClass,
		FinishReason:        row.FinishReason,
		UsageReported:       row.UsageReported,
		DurationMS:          row.DurationMS,
		TimeToFirstTokenMS:  row.TimeToFirstTokenMS,
		APIKeyID:            row.APIKeyID,
		OrganizationID:      row.OrganizationID,
		AgentType:           row.AgentType,
		AgentID:             row.AgentID,
		AgentRevision:       row.AgentRevision,
		Tags:                []string(row.Tags),
		ModelRoute:          modelRouteOf(row.RoutingDecision),
		CreatedAt:           row.CreatedAt,
	}
}

// ActivityGranularity selects the rollup an activity query reads. Hour
// buckets are aggregated from the 5-minute rollup at query time.
type ActivityGranularity string

const (
	Activity5Min ActivityGranularity = "5min"
	ActivityHour ActivityGranularity = "hour"
	ActivityDay  ActivityGranularity = "day"
)

// UnattributedKeySentinel is the all-zeros UUID the rollups store for rows
// recorded without key attribution (session traffic, pre-A5 history) —
// the schema. On the raw table the same traffic reads NULL.
const UnattributedKeySentinel = "00000000-0000-0000-0000-000000000000"

// KeyFilterUnattributed is the caller-facing filter value selecting traffic
// with no key attribution (NULL on raw rows, the sentinel on rollups).
const KeyFilterUnattributed = "none"

// ActivityFilter narrows an activity time-series. Model/Provider/APIKeyID
// are exact matches against the rollup dimensions ("" = all); APIKeyID also
// accepts KeyFilterUnattributed.
//
// UserID, OrganizationID and TeamID are the scope predicates (analytics A10):
// each is applied when set and every caller-facing handler sets at least one,
// so no query here is ever unscoped by accident — the platform surface, the
// one legitimately unscoped reader, is gated at platform-admin standing. A
// nil OrganizationID / TeamID means "any"; a pointer to 0 selects the
// unattributed rows (the rollup sentinel, NULL on the raw table).
type ActivityFilter struct {
	UserID         string
	OrganizationID *uint
	TeamID         *uint
	TeamIDs        []uint
	StartDate      time.Time
	EndDate        time.Time
	Granularity    ActivityGranularity
	Model          string
	Provider       string
	APIKeyID       string
	// AgentID follows AnalyticsScope.AgentID: "" any, "none" unassigned, or an
	// agent identity. Forces the fact-table source (no rollup column).
	AgentID string
	// Tag follows AnalyticsScope.Tag: "" any, "none" untagged, or one tag.
	// Forces the fact-table source too.
	Tag string
}

// ActivityPoint is one bucket of the activity time-series. Superset of the
// legacy ActivityBucket: it carries cost, which the rollups always had and
// the old shape dropped.
type ActivityPoint struct {
	BucketTime            time.Time       `json:"bucket_time"`
	TotalPromptTokens     int64           `json:"total_prompt_tokens"`
	TotalCompletionTokens int64           `json:"total_completion_tokens"`
	TotalTokens           int64           `json:"total_tokens"`
	RequestCount          int64           `json:"request_count"`
	EstimatedCostUSD      decimal.Decimal `json:"estimated_cost_usd"`
}

// RequestStatusFilter narrows the listing by outcome.
type RequestStatusFilter string

const (
	RequestsAll     RequestStatusFilter = ""
	RequestsSuccess RequestStatusFilter = "success" // error_class IS NULL
	RequestsError   RequestStatusFilter = "error"   // error_class IS NOT NULL
)

// RequestFilter narrows and paginates the recent-generations listing.
// Pagination is keyset on (created_at, id) descending: BeforeCreatedAt /
// BeforeID exclude everything at-or-after the cursor row. Zero values mean
// "from the newest".
type RequestFilter struct {
	// UserID / OrganizationID / TeamID are the scope predicates; see
	// ActivityFilter for their semantics.
	UserID         string
	OrganizationID *uint
	TeamID         *uint
	TeamIDs        []uint
	Model          string
	Provider       string
	Status         RequestStatusFilter
	// APIKeyID filters to one credential ("" = all); KeyFilterUnattributed
	// selects rows recorded without key attribution (api_key_id IS NULL).
	APIKeyID string
	// AgentID filters to one agent identity as recorded at request time ("" =
	// all; "none" = rows recorded without an assignment).
	AgentID string
	// Tag filters to the rows carrying one X-Tokamak-Tag label ("" = all;
	// "none" = untagged rows).
	Tag string
	// Route narrows to auto-routed requests; the zero value lists every row.
	Route           RouteFilter
	StartDate       time.Time
	EndDate         time.Time
	Limit           int
	BeforeCreatedAt time.Time
	BeforeID        int64
}

// RouteFilter narrows a listing by the `tokamak/auto` routing record
// (routing_decision.model_route). Tier or Reason imply Routed.
type RouteFilter struct {
	Routed bool
	Tier   string
	Reason string
}

// Narrows reports whether the filter narrows anything.
func (f RouteFilter) Narrows() bool { return f.Routed || f.Tier != "" || f.Reason != "" }

// GenerationPage is one page of the recent-generations listing. NextCursor
// is opaque to callers and empty on the last page.
type GenerationPage struct {
	Data       []Generation `json:"data"`
	NextCursor string       `json:"next_cursor,omitempty"`
}

// KeyUsageSummary aggregates one API key's traffic for the caller. A nil
// APIKeyID groups rows recorded without key attribution (session traffic,
// and gateway-fronted API-key traffic until analytics A5 lands the claim).
type KeyUsageSummary struct {
	APIKeyID              *string         `json:"api_key_id"`
	TotalPromptTokens     int64           `json:"total_prompt_tokens"`
	TotalCompletionTokens int64           `json:"total_completion_tokens"`
	TotalTokens           int64           `json:"total_tokens"`
	RequestCount          int64           `json:"request_count"`
	ErrorCount            int64           `json:"error_count"`
	EstimatedCostUSD      decimal.Decimal `json:"estimated_cost_usd"`
	LastUsedAt            time.Time       `json:"last_used_at"`
}

// GetMyGeneration returns one generation by request id, scoped to the owner.
// A row belonging to another user is indistinguishable from a missing one.
func (s *Service) GetMyGeneration(ctx context.Context, userID, requestID string) (*Generation, error) {
	row, err := s.repo.GetGenerationByRequestID(ctx, userID, requestID)
	if err != nil || row == nil {
		return nil, err
	}
	out := []Generation{*GenerationFromRow(row)}
	s.annotateBillingStatus(ctx, out)
	return &out[0], nil
}

// BillingStatusNotBilled is the answer for a generation with no billing
// attempt. Spelled here rather than imported from billinggeneration so this
// package does not depend on the money-path domain for one string; the
// vocabulary is pinned equal by a test.
const BillingStatusNotBilled = "not_billed"

// BillingStatusUnknown is what a generation carries when the billing-status
// lookup FAILED — as opposed to succeeding and finding no attempt, which is
// `not_billed`. The two used to collapse into `not_billed` on a transient
// outage, which told a customer their charged generation was free. The web app
// already renders a status outside the closed vocabulary as-is with an unknown
// settlement, so "unknown" is shown as the word rather than as a wrong answer.
const BillingStatusUnknown = "unknown"

// BillingStatusResolver answers, for a batch of execution ids, the billing
// status of each generation that HAS a billing attempt. Ids with no attempt
// are absent from the map and read as not_billed. Implemented by the
// billinggeneration repository; nil leaves every row not_billed, which is
// the truth on a deployment where billing is not wired.
type BillingStatusResolver interface {
	BillingStatuses(ctx context.Context, executionIDs []string) (map[string]string, error)
}

// BillingStatusWired is the marker ProvideUsageBillingStatusWiring returns so
// Wire keeps a provider whose whole job is the SetBillingStatusResolver side
// effect (see infra.ProvideRBACMirrorWiring for the pattern).
type BillingStatusWired struct{}

// SetBillingStatusResolver wires the settlement lookup onto the service.
func (s *Service) SetBillingStatusResolver(r BillingStatusResolver) {
	if s != nil {
		s.billingStatus = r
	}
}

// annotateBillingStatus fills BillingStatus on each generation from one batch
// lookup. A row with no execution id can have no attempt and stays not_billed.
//
// IT NEVER FAILS THE LISTING. The generations were already fetched; the billing
// status is a decoration joined from billing_attempts, and a transient failure
// of that join used to turn GET /v1/usage/me/requests (and the single-generation
// read) into an error for rows the caller had every right to see. On failure
// the rows go out marked `unknown` — NOT `not_billed`, which is a positive
// statement that no attempt exists and would tell a customer a charged
// generation was free — and the failure is logged where an operator will find
// it.
func (s *Service) annotateBillingStatus(ctx context.Context, generations []Generation) {
	if s == nil || s.billingStatus == nil || len(generations) == 0 {
		return
	}
	ids := make([]string, 0, len(generations))
	for i := range generations {
		if generations[i].ExecutionID != nil && *generations[i].ExecutionID != "" {
			ids = append(ids, *generations[i].ExecutionID)
		}
	}
	if len(ids) == 0 {
		return
	}
	statuses, err := s.billingStatus.BillingStatuses(ctx, ids)
	if err != nil {
		log.Warn().Err(err).Int("generations", len(ids)).
			Msg("[tokenusage] billing status lookup failed; the listing is served with billing_status=unknown")
		for i := range generations {
			if generations[i].ExecutionID != nil && *generations[i].ExecutionID != "" {
				generations[i].BillingStatus = BillingStatusUnknown
			}
		}
		return
	}
	for i := range generations {
		if generations[i].ExecutionID == nil {
			continue
		}
		if status, ok := statuses[*generations[i].ExecutionID]; ok && status != "" {
			generations[i].BillingStatus = status
		}
	}
}

// GetMyActivity returns the filtered activity time-series from the rollups.
func (s *Service) GetMyActivity(ctx context.Context, filter ActivityFilter) ([]ActivityPoint, error) {
	return s.repo.GetActivityPoints(ctx, filter)
}

// ListMyRequests returns one page of recent generations inside the filter's
// scope plus whether another page exists (the handler encodes the cursor
// opaquely). Despite the name it serves every analytics scope — the org and
// platform surfaces set OrganizationID instead of UserID.
func (s *Service) ListMyRequests(ctx context.Context, filter RequestFilter) ([]Generation, bool, error) {
	rows, err := s.repo.ListUserRequests(ctx, filter)
	if err != nil {
		return nil, false, err
	}
	hasMore := false
	if filter.Limit > 0 && len(rows) > filter.Limit {
		hasMore = true
		rows = rows[:filter.Limit]
	}
	out := make([]Generation, len(rows))
	for i := range rows {
		out[i] = *GenerationFromRow(rows[i])
	}
	s.annotateBillingStatus(ctx, out)
	return out, hasMore, nil
}

// GetMyKeyUsage returns per-key aggregates for the caller's traffic.
func (s *Service) GetMyKeyUsage(ctx context.Context, userID string, startDate, endDate time.Time) ([]KeyUsageSummary, error) {
	return s.repo.GetUserKeyUsage(ctx, userID, startDate, endDate)
}

// KeyUsageDetail is the single-key drilldown: totals, a daily series, and
// the key's most recent generations, all owner-scoped.
type KeyUsageDetail struct {
	APIKeyID       string          `json:"api_key_id"`
	Totals         KeyUsageSummary `json:"totals"`
	Daily          []ActivityPoint `json:"daily"`
	RecentRequests []Generation    `json:"recent_requests"`
}

// keyDetailRecentLimit bounds the embedded recent-generations listing; the
// full history stays on /v1/usage/me/requests with its cursor.
const keyDetailRecentLimit = 20

// GetMyKeyDetail returns one key's drilldown. The zero-traffic case is a
// valid detail (empty series), not an error: key existence is the API-keys
// surface's concern, usage only reports what was recorded.
func (s *Service) GetMyKeyDetail(ctx context.Context, userID, apiKeyID string, startDate, endDate time.Time) (*KeyUsageDetail, error) {
	totals, err := s.repo.GetUserKeyTotals(ctx, userID, apiKeyID, startDate, endDate)
	if err != nil {
		return nil, err
	}
	daily, err := s.repo.GetActivityPoints(ctx, ActivityFilter{
		UserID:      userID,
		StartDate:   startDate,
		EndDate:     endDate,
		Granularity: ActivityDay,
		APIKeyID:    apiKeyID,
	})
	if err != nil {
		return nil, err
	}
	rows, err := s.repo.ListUserRequests(ctx, RequestFilter{
		UserID:    userID,
		APIKeyID:  apiKeyID,
		StartDate: startDate,
		EndDate:   endDate,
		Limit:     keyDetailRecentLimit,
	})
	if err != nil {
		return nil, err
	}
	if len(rows) > keyDetailRecentLimit {
		rows = rows[:keyDetailRecentLimit]
	}
	recent := make([]Generation, len(rows))
	for i := range rows {
		recent[i] = *GenerationFromRow(rows[i])
	}
	// THE SAME DECORATION THE OTHER TWO GENERATION READS GET. GenerationFromRow
	// starts every row at not_billed, and this listing used to go out without
	// the billing_attempts join its siblings (GetMyGeneration, ListMyRequests)
	// apply — so GET /v1/usage/me/keys/:apiKeyId told a customer every charged
	// generation on the key was free, while /v1/usage/me/requests showed the same
	// rows as captured.
	s.annotateBillingStatus(ctx, recent)
	return &KeyUsageDetail{
		APIKeyID:       apiKeyID,
		Totals:         totals,
		Daily:          daily,
		RecentRequests: recent,
	}, nil
}
