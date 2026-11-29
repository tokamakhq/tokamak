package billing

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/lib/pq"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/billingbreaker"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
)

// ── The settle transaction's seams onto the pre-existing machinery ───────────
//
// AT-17 makes settlement one transaction over FOUR writers that already exist —
// the attempt row, the usage row, the usage-limit reservation and the outbox —
// and each of them is owned by a different package. These are the adapters, and
// every one of them exists to keep the settlement domain free of the analytics
// and limit layers' dependencies (R1) while joining the same transaction.

// SettlementUsageWriter adapts the token-usage service to the settler's port.
//
// It goes through tokenusage.Service rather than usagetracking.Service, and the
// choice is the difference between an atomic settlement and a nearly-atomic one.
// usagetracking.Record does three things the settle transaction must not do: it
// NORMALIZES the event, which recomputes the cost from an analytics estimate — and
// AT-30 makes `usage.cost` the customer charge and nothing else; it runs its own
// RETRY LOOP, which inside a transaction retries against a connection that may
// already be poisoned; and it FINALIZES the usage-limit reservation itself, as a
// second independent round trip, which the settler has to do in the same
// transaction as everything else.
//
// So the settler drives the two halves separately and this adapter is the first
// of them: the insert, with the cost the settlement decided, and nothing else.
type SettlementUsageWriter struct {
	svc *tokenusage.Service
}

var _ billingsettle.UsageWriter = (*SettlementUsageWriter)(nil)

// NewSettlementUsageWriter wraps the token-usage service.
func NewSettlementUsageWriter(svc *tokenusage.Service) *SettlementUsageWriter {
	return &SettlementUsageWriter{svc: svc}
}

// Record inserts the token_usage row in the caller's ambient transaction.
func (w *SettlementUsageWriter) Record(ctx context.Context, u billingsettle.UsageRow) error {
	if w == nil || w.svc == nil {
		// No usage service configured. It is NOT silently skipped: AT-17 makes the
		// usage row part of the settlement, so a settlement that could not write one
		// is a charge the customer cannot see, and committing the money half alone is
		// exactly the partial settlement AT-17 forbids.
		return fmt.Errorf(
			"billing: no token-usage service is configured, so the settlement cannot write the " +
				"usage row AT-17 requires it to commit atomically with the resolution")
	}
	execID := u.ExecutionID.String()
	usage := &tokenusage.TokenUsage{
		// token_usage stores the user as a STRING and the org as *int64, while the
		// admission side carries both as uint. The conversion is here, at the
		// boundary, rather than in the domain: the settlement has no opinion about
		// how the analytics table spells an identity, and giving it one would put an
		// analytics schema detail in a money type.
		UserID:             strconv.FormatUint(uint64(u.UserID), 10),
		OrganizationID:     orgIDOf(u.OrganizationID),
		ExecutionID:        &execID,
		Model:              u.Model,
		Provider:           u.Provider,
		RoutingTarget:      u.RoutingTarget,
		Source:             u.Source,
		Stream:             u.Stream,
		UserAgent:          u.UserAgent,
		ClientName:         u.ClientName,
		TeamID:             orgIDOf(u.TeamID),
		APIKeyID:           u.APIKeyID,
		AgentType:          u.AgentType,
		AgentID:            u.AgentID,
		AgentRevision:      u.AgentRevision,
		DurationMS:         u.DurationMS,
		TimeToFirstTokenMS: u.TimeToFirstTokenMS,
		Status:             usageStatus(u.Status),
		UpstreamStatus:     usageStatus(u.UpstreamStatus),
		ErrorClass:         usageLabel(u.ErrorClass, 64),
		FinishReason:       usageLabel(u.FinishReason, 32),
		UsageReported:      u.UsageReported,
		// The analytics correlation columns the pre-billing recorder wrote. They are
		// carried rather than dropped because AT-16 moving the write into the
		// settlement must not also change what the row CONTAINS: a support query that
		// looked a Responses generation up by its public id would stop finding it.
		ProjectID: u.ProjectID,
		RequestID: u.RequestID,
		// The caller-declared workload class, for the same reason.
		WorkloadClass: u.WorkloadClass,
		// The Insights join labels, for the same reason: the bypassed
		// writer has always set them, and Insights links telemetry to this row by
		// them.
		LaunchID:          u.LaunchID,
		Tags:              tagsColumn(u.Tags),
		ClientSessionID:   u.ClientSessionID,
		UpstreamRequestID: u.UpstreamRequestID,
		// Which secret served the request (Claude Pool attribution), for the same
		// reason: the row must not lose a column because the write moved.
		CredentialSource: u.CredentialSource,
		PoolCredentialID: u.PoolCredentialID,
		// The cost to serve, for the same reason.
		ProviderCostUSD: u.ProviderCostUSD,
		RunID:           u.RunID,
		CostBasis:       u.CostBasis, PricingVersion: u.PricingVersion, RoutingDecision: u.RoutingDecision,

		PromptTokens:          u.PromptTokens,
		CompletionTokens:      u.CompletionTokens,
		CacheReadTokens:       u.CacheReadTokens,
		CacheCreationTokens:   u.CacheWriteTokens,
		CacheCreation1hTokens: u.CacheWrite1hTokens,
		TotalTokens: u.PromptTokens + u.CompletionTokens +
			u.CacheReadTokens + u.CacheWriteTokens,

		// THE COST IS THE CUSTOMER CHARGE, ALREADY DECIDED (AT-30). It is assigned
		// here rather than left for the service to compute, because
		// tokenusage.Service.RecordUsage recalculates a zero cost from its own
		// catalog — and a settlement's charge is the min(rated, ceiling) of AT-28d,
		// not a per-token recomputation that knows nothing about the ceiling.
		//
		// A settlement whose charge is genuinely zero — a RELEASE — therefore has to
		// avoid that recomputation, which is why the settler always passes a
		// non-nil decimal and this adapter never leaves the field unset.
		EstimatedCostUSD: u.Cost,

		UsageLimitReservationGroupID: u.LimitGroupID,
	}
	if err := w.svc.RecordSettled(ctx, usage); err != nil {
		return fmt.Errorf("billing: write the settlement's usage row: %w", err)
	}
	return nil
}

func usageStatus(v *int) *int16 {
	if v == nil {
		return nil
	}
	n := int16(*v) //nolint:gosec // G115: HTTP status codes fit int16
	return &n
}

func usageLabel(v string, limit int) *string {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	if len(v) > limit {
		v = v[:limit]
	}
	return &v
}

// orgIDOf widens the admission side's *uint to the analytics table's *int64.
//
// A nil stays nil: token_usage.organization_id is nullable, and an unattributed
// row is a real state (a personal-scope request) rather than a zero org.
func orgIDOf(v *uint) *int64 {
	if v == nil {
		return nil
	}
	out := int64(*v) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	return &out
}

// Finalize discharges the usage-limit reservation with the settled figures.
//
// It is on LimitReserver rather than in a type of its own because it is the same
// service and the same transaction, and because the note on FinalizeEstimate
// already explains why a finalize is a SETTLEMENT concern rather than an
// admission one: the admission port's only two outcomes are reserve and release,
// and AT-17 requires the finalize to happen inside the settle transaction.
func (r *LimitReserver) Finalize(ctx context.Context, groupID string, tokens int, cost decimal.Decimal) error {
	if r == nil || r.svc == nil || groupID == "" {
		return nil
	}
	return r.svc.FinalizeReservationGroup(ctx, groupID, usagelimits.Amount{
		Requests:    1,
		TotalTokens: int64(tokens),
		CostUSD:     cost,
	})
}

var _ billingsettle.LimitFinalizer = (*LimitReserver)(nil)

// SettlementBreakerTripper adapts the AZ-29 breaker to the settler's port.
//
// It is a thin adapter over billingbreaker.Breaker and exists for one reason: the
// settlement domain must not import the breaker's Key type, because the KEY is
// the thing the two layers have to agree about and a shared struct would let a
// caller build a partial one. The port takes the three parts separately, so
// "a key needs all three" is checked in one place.
type SettlementBreakerTripper struct {
	breaker *billingbreaker.Breaker
}

var _ billingsettle.BreakerTripper = (*SettlementBreakerTripper)(nil)

// NewSettlementBreakerTripper wraps the breaker.
func NewSettlementBreakerTripper(b *billingbreaker.Breaker) *SettlementBreakerTripper {
	return &SettlementBreakerTripper{breaker: b}
}

// Trip records a genuine ceiling overage against the triple.
func (t *SettlementBreakerTripper) Trip(ctx context.Context, producer billingroute.Producer,
	provider, pricingVersion string, excess decimal.Decimal, reason string) error {
	if t == nil || t.breaker == nil {
		// Breaker.Trip already refuses when it has no store, with the reason — a
		// mispriced route would keep serving — so mirroring that here would duplicate
		// the message. Returning an error rather than nil is the point: AZ-29a makes
		// the trip an obligation, and a nil here would let the settle transaction
		// commit a capped capture with nothing tripped.
		return fmt.Errorf(
			"billing: no overage breaker is configured, so the AZ-29 trip this settlement owes " +
				"cannot be recorded; a mispriced route would keep serving")
	}
	_, err := t.breaker.Trip(ctx, billingbreaker.Key{
		Producer:       producer,
		Provider:       provider,
		PricingVersion: pricingVersion,
	}, excess, reason)
	return err
}

// NoProviderEvidence is the AT-26 authoritative-evidence seam, unimplemented and
// SAYING SO.
//
// AT-26 requires a finalizer to "query or cancel the provider BEFORE resolving,
// and prefer authoritative provider evidence over local inference. Local
// inference is a fallback, and its use MUST be recorded in `evidence_kind`."
//
// NO PROVIDER IN THIS BUILD CAN BE QUERIED. ChatCompletionClient,
// AnthropicMessagesClient and the image service all take a request and return a
// response; none exposes a "what did interaction X cost" surface, and core does
// not even receive a provider request id from most of them (see the note on
// creditgate.ProviderCall). So the honest implementation answers `queryable:
// false` for everything, and the finalizer falls back to the child record
// committed before the outbound call and then to AT-36's audited release.
//
// It exists as a TYPE rather than as a nil port for two reasons. A nil port is a
// nil check at the call site, and a nil check is where somebody later writes "if
// the port is nil, assume the cost was zero" — which is a charge of zero for a
// generation nobody evidenced. And this is the seam a queryable provider gets
// wired into, so the ordering AT-26 mandates is already written down and
// reviewed rather than being invented alongside the first provider that needs it.
type NoProviderEvidence struct{}

var _ billingsettle.ProviderEvidence = NoProviderEvidence{}

// Lookup reports that no provider is queryable.
//
// It returns no error, because not-queryable is not a failure: it is the common
// case, and reporting it as an error would make every finalizer pass log a
// failure for behaving correctly and bury the passes that failed for a real
// reason.
func (NoProviderEvidence) Lookup(context.Context, string, string) (
	billingsettle.Observed, bool, bool, error) {
	return billingsettle.Observed{}, false, false, nil
}

// tagsColumn keeps an untagged row's tags NULL, as the bypassed writer does.
func tagsColumn(tags []string) pq.StringArray {
	if len(tags) == 0 {
		return nil
	}
	return pq.StringArray(tags)
}
