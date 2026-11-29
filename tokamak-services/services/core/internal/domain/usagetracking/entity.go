package usagetracking

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/tokenusage"
)

// UsageEvent is the normalized analytics payload used across proxy, webhook, and OTLP flows.
type UsageEvent struct {
	RunID *string

	CostBasis       string
	PricingVersion  *string
	RoutingDecision *string

	UserID               uint
	ProjectID            *string
	OrganizationID       *uint
	OrganizationResolved bool
	// TeamID mirrors contract.Principal.TeamID — the credential's container,
	// not a request-derived team id.
	TeamID       *uint
	ResponseID   *uint
	ResponseUUID *string

	// ExecutionID is the A0 EX-1 canonical generation id: server-minted, one per
	// inference execution, never caller-suppliable (EX-2). Mint it with
	// NewExecutionID — never from anything the caller sent.
	//
	// It is the join key to the money half (EX-3) for rows that HAVE an attempt.
	// Not every stored value does: Service.ensureExecutionID mints a synthetic one
	// for a billable event whose funnel failed to supply any, precisely so the row
	// keeps a uniqueness guard, and those correspond to no attempt. A non-NULL
	// execution_id is therefore not proof an attempt exists — the join must be
	// driven from billing_attempts, never assumed from this column.
	//
	// Typed as *uuid.UUID rather than *string on purpose: the column is `uuid`,
	// and a string field would let a malformed value through to be either
	// silently dropped on the way in or refused by PostgreSQL after the provider
	// has already been paid. The type makes malformed unrepresentable, so the
	// only remaining state is "absent", which is a decision rather than a typo.
	//
	// nil on the OTLP funnel, which generates nothing and keys on RequestID
	// instead (EX-4), and on rows written before billing PR C0.
	ExecutionID                  *uuid.UUID
	RequestID                    *string
	UsageLimitReservationGroupID *string

	Model    string
	Provider string
	Source   string

	// RoutingTarget is the upstream/provider model id actually executed for this
	// request. It differs from Model (the requested/public model id) whenever
	// routing resolved a different provider model or a fallback was triggered.
	RoutingTarget string

	InputTokens         int
	OutputTokens        int
	CacheReadTokens     int
	CacheCreationTokens int
	// CacheCreation1hTokens is the part of CacheCreationTokens written with a
	// one-hour TTL. A SUBSET, never added to the total: TotalTokens and every
	// limit keep summing the four classes above.
	CacheCreation1hTokens int
	TotalTokens           int
	// Tags are the caller-declared X-Tokamak-Tag labels, normalised
	// by usagemeta. Labels only; nil when the request carried none.
	Tags []string

	CostUSD         decimal.Decimal
	HasExplicitCost bool
	// ProviderCostUSD is the cost to serve — what the provider charged for the
	// tokens the upstream reported, priced from the provider model's catalog
	// lines by the handler that selected the provider. Nil when the model had
	// no price line, and written as NULL so an unpriced request never reads as
	// a free one. CostUSD remains the price charged.
	ProviderCostUSD *decimal.Decimal

	Stream     bool
	UserAgent  *string
	ClientName *string
	// WorkloadClass is the caller-declared class of work, from
	// X-Tokamak-Workload-Class via usagemeta; nil when absent.
	WorkloadClass *string
	// LaunchID, ClientSessionID and UpstreamRequestID are the client-attached
	// identities Insights joins telemetry by (usagemeta; the schema). Nil
	// when the request carried none.
	LaunchID          *string
	ClientSessionID   *string
	UpstreamRequestID *string
	CreatedAt         time.Time

	// Request-grade dimensions. Nil/empty means "not
	// captured", never "zero": normalize() maps empty strings to NULL so
	// history and incapable paths stay distinguishable from real values.
	APIKeyID *string
	// AgentType / AgentID / AgentRevision are the key's manual agent
	// classification as ADMITTED for this request (from
	// the tokamak.principal.agent_* claims). Nil when unassigned or when the
	// caller did not authenticate with a key. Never derived from headers or
	// from the key's current row at read time: the row records what was true
	// when the request was served.
	AgentType          *string
	AgentID            *string
	AgentRevision      *int
	DurationMS         *int
	TimeToFirstTokenMS *int
	// Status is what the client received; UpstreamStatus what the provider
	// returned when the two differ (a fallback response is Status 200 with
	// the masked upstream failure in UpstreamStatus + ErrorClass).
	Status         *int
	UpstreamStatus *int
	ErrorClass     string
	UsageReported  *bool
	FinishReason   string

	// CredentialSource and PoolCredentialID say WHICH secret served the request
	// (domain/credentialsource): the provider's own key, or a Claude Pool
	// credential and which one. Empty/nil means not captured (history, OTLP).
	CredentialSource string
	PoolCredentialID *int64
	// OrgCredentialID and ListCostUSD are set when an organization's own key
	// served the request (domain/orgcredential): CostUSD is then the org's
	// internal price, ListCostUSD the Tokamak list value, and nothing is
	// charged.
	OrgCredentialID *int64
	ListCostUSD     *decimal.Decimal

	RecordTokenUsage bool
}

// Coarse machine-readable error classes for UsageEvent.ErrorClass. Kept
// low-cardinality on purpose — these become chart facets and alert labels;
// error *messages* belong in logs.
const (
	ErrorClassUpstreamError       = "upstream_error"
	ErrorClassUpstreamRateLimited = "upstream_rate_limited"
	ErrorClassTimeout             = "timeout"
	ErrorClassClientCancelled     = "client_cancelled"
	ErrorClassRequestRejected     = "request_rejected"
)

func (e UsageEvent) normalize() UsageEvent {
	// Model ids are recorded lowercase on every path. Chat and messages
	// already lowercased before submitting, but passthrough and responses did
	// not, so their rows could never match the usage API's lowercased model
	// filter.
	e.Model = strings.ToLower(strings.TrimSpace(e.Model))
	e.Provider = strings.TrimSpace(e.Provider)
	e.RoutingTarget = strings.ToLower(strings.TrimSpace(e.RoutingTarget))
	// Clamp to the column widths (varchar(64) / varchar(32)) so an unexpected
	// upstream value degrades to truncation instead of a failed insert.
	e.ErrorClass = truncate(strings.TrimSpace(e.ErrorClass), 64)
	e.FinishReason = truncate(strings.TrimSpace(e.FinishReason), 32)
	if e.Source == "" {
		e.Source = "proxy"
	}
	if e.TotalTokens == 0 {
		e.TotalTokens = e.InputTokens + e.OutputTokens + e.CacheReadTokens + e.CacheCreationTokens
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now()
	}
	// Zero-token events (failure records) cost nothing by construction;
	// skipping the estimate avoids fallback_pricing_used noise for errored
	// calls to unpriced models.
	if e.HasExplicitCost {
		if e.CostBasis == "" {
			e.CostBasis = "unknown"
		}
	} else {
		// The estimate prices from the provider_models catalog, the rows admission
		// and settlement read. (The per-source system_settings rates that once took
		// precedence were never set by any caller; the schema drops them.)
		rate, basis := tokenusage.ResolvePriceWithBasis([]string{e.Model, e.RoutingTarget})
		if e.TotalTokens > 0 {
			e.CostUSD = tokenusage.CalculateWithPriceTTL(rate, e.InputTokens, e.OutputTokens, e.CacheCreationTokens, e.CacheCreation1hTokens, e.CacheReadTokens)
		}
		if e.CostBasis == "" {
			e.CostBasis = basis
		}
		if e.PricingVersion == nil {
			if raw, err := json.Marshal(rate); err == nil {
				v := fmt.Sprintf("estimate-v1:%x", sha256.Sum256(raw))
				e.PricingVersion = &v
			}
		}
	}
	return withRouteBaseline(e)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// ClassifyStatus maps an HTTP outcome to the coarse analytics error class.
// Empty for success statuses. Shared by every write path so the same status
// always lands in the same chart facet.
func ClassifyStatus(status int) string {
	switch {
	case status < 400:
		return ""
	case status == 429:
		return ErrorClassUpstreamRateLimited
	case status == 408 || status == 504:
		return ErrorClassTimeout
	case status == 499:
		return ErrorClassClientCancelled
	case status >= 500:
		return ErrorClassUpstreamError
	default:
		return ErrorClassRequestRejected
	}
}

// EstimateCost prices usage from the provider_models catalog, cache tokens
// included, at the fallback rate when the catalog does not price the model.
func EstimateCost(event UsageEvent) decimal.Decimal {
	// Try both id shapes: Model carries the public id, RoutingTarget the
	// executed upstream id. Catalog rows are keyed inconsistently across the
	// two (chat historically recorded upstream ids, messages public ids), so
	// pricing must survive either.
	return tokenusage.CalculateCostForModelsTTL(
		[]string{event.Model, event.RoutingTarget},
		event.InputTokens,
		event.OutputTokens,
		event.CacheCreationTokens,
		event.CacheCreation1hTokens,
		event.CacheReadTokens,
	)
}
