package creditgate

import (
	"context"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"tokamak/core/internal/domain/tokenusage"

	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/infra/billing"
)

func TestUsageRowFromPreservesRequestDimensions(t *testing.T) {
	reported := false
	team := uint(3)
	key := "00000000-0000-4000-8000-000000000001"
	duration, ttft, status, upstream := 500, 100, 499, 200
	event := usagetracking.UsageEvent{
		TeamID: &team, APIKeyID: &key, DurationMS: &duration, TimeToFirstTokenMS: &ttft,
		Status: &status, UpstreamStatus: &upstream, ErrorClass: "client_cancelled", FinishReason: "length", UsageReported: &reported, Stream: true,
	}
	row := (&Gate{}).usageRowFrom(context.Background(), SettleOutcome{Usage: event})
	require.Equal(t, event.TeamID, row.TeamID)
	require.Equal(t, event.APIKeyID, row.APIKeyID)
	require.Equal(t, event.DurationMS, row.DurationMS)
	require.Equal(t, event.TimeToFirstTokenMS, row.TimeToFirstTokenMS)
	require.Equal(t, event.Status, row.Status)
	require.Equal(t, event.UpstreamStatus, row.UpstreamStatus)
	require.Equal(t, event.ErrorClass, row.ErrorClass)
	require.Equal(t, event.FinishReason, row.FinishReason)
	require.True(t, row.Stream)
	require.Equal(t, &reported, row.UsageReported)
}

// TestUsageRowFromCarriesProviderCost pins the gated write path: the cost to
// serve the producer priced must reach the settler's row, or every billed
// request lands with provider_cost_usd NULL and the cost-to-serve view reports
// a 100% margin on exactly the traffic that matters.
func TestUsageRowFromCarriesProviderCost(t *testing.T) {
	pc := decimal.RequireFromString("0.0123")
	org := uint(6)
	g := &Gate{}
	row := g.usageRowFrom(context.Background(), SettleOutcome{Usage: usagetracking.UsageEvent{
		UserID:          1,
		OrganizationID:  &org,
		Model:           "m",
		Provider:        "p",
		ProviderCostUSD: &pc,
	}})
	if row.ProviderCostUSD == nil || !row.ProviderCostUSD.Equal(pc) {
		t.Fatalf("provider cost dropped on the gated path: %v", row.ProviderCostUSD)
	}
	unpriced := g.usageRowFrom(context.Background(), SettleOutcome{Usage: usagetracking.UsageEvent{UserID: 1, OrganizationID: &org}})
	if unpriced.ProviderCostUSD != nil {
		t.Fatalf("an unpriced event must stay NULL, not become zero: %v", unpriced.ProviderCostUSD)
	}
}

// TestUsageRowFromCarriesWorkloadClass pins the gated write path: the class the
// caller declared must reach the settler's row, or every billed request lands
// with workload_class NULL and the breakdown shows nothing but "No workload
// class" on exactly the traffic that matters.
func TestUsageRowFromCarriesWorkloadClass(t *testing.T) {
	wc := "t3"
	org := uint(6)
	g := &Gate{}
	row := g.usageRowFrom(context.Background(), SettleOutcome{Usage: usagetracking.UsageEvent{
		UserID:         1,
		OrganizationID: &org,
		WorkloadClass:  &wc,
	}})
	if row.WorkloadClass == nil || *row.WorkloadClass != "t3" {
		t.Fatalf("workload class dropped on the gated path: %v", row.WorkloadClass)
	}
}

type unknownUsageRepo struct {
	tokenusage.Repository
	rows []*tokenusage.TokenUsage
}

func (r *unknownUsageRepo) CreateBatchWithRollups(_ context.Context, rows []*tokenusage.TokenUsage) (int64, error) {
	r.rows = append(r.rows, rows...)
	return int64(len(rows)), nil
}
func TestBypassedUnknownUsageRetainsRequestWithoutSettlingLimits(t *testing.T) {
	repo := &unknownUsageRepo{}
	tracking := usagetracking.NewService(tokenusage.NewService(repo), nil, nil, zerolog.Nop())
	gate := &Gate{deps: Deps{Usage: tracking}}
	reported, status := false, 200
	report, err := gate.recordBypassed(context.Background(), Ticket{}, SettleOutcome{
		UsageKnown: false, Usage: usagetracking.UsageEvent{UserID: 42, Model: "test", Provider: "test", Source: "passthrough",
			RecordTokenUsage: true, Status: &status, FinishReason: "stop", UsageReported: &reported},
	})
	require.NoError(t, err)
	require.False(t, report.Settled)
	require.False(t, report.LimitSettled)
	require.Len(t, repo.rows, 1)
	require.Equal(t, &reported, repo.rows[0].UsageReported)
	require.Equal(t, "stop", *repo.rows[0].FinishReason)
	require.True(t, repo.rows[0].EstimatedCostUSD.IsZero())
	require.Nil(t, repo.rows[0].UsageLimitReservationGroupID)
}

// TestUsageRowFromCarriesTheInsightsJoinLabels pins the first hop of the gated
// write: the three client-attached labels must reach the settler's row.
// Without them every settled row (every request on a band with billing on,
// SHADOW included) can be linked to client telemetry by time window at best.
func TestUsageRowFromCarriesTheInsightsJoinLabels(t *testing.T) {
	launch, session, upstream := "0123456789abcdef0123456789abcdef", "5b3c7d52-7e0a-4f0e-9a51-3f7c1b2a9d10", "req_011CUpstream"
	g := &Gate{}
	row := g.usageRowFrom(context.Background(), SettleOutcome{Usage: usagetracking.UsageEvent{
		UserID: 1, LaunchID: &launch, ClientSessionID: &session, UpstreamRequestID: &upstream,
	}})
	require.Equal(t, &launch, row.LaunchID)
	require.Equal(t, &session, row.ClientSessionID)
	require.Equal(t, &upstream, row.UpstreamRequestID)

	bare := g.usageRowFrom(context.Background(), SettleOutcome{Usage: usagetracking.UsageEvent{UserID: 1}})
	require.Nil(t, bare.LaunchID, "an absent label stays NULL")
	require.Nil(t, bare.ClientSessionID)
	require.Nil(t, bare.UpstreamRequestID)
}

// settledUsageRepo captures the row the settlement writer inserts.
type settledUsageRepo struct {
	tokenusage.Repository
	row *tokenusage.TokenUsage
}

func (r *settledUsageRepo) CreateForSettlement(_ context.Context, row *tokenusage.TokenUsage) error {
	r.row = row
	return nil
}

// settledRowExemptions are the token_usage columns a settled row and a bypassed
// row of the same request may legitimately disagree on. Every other column must
// be identical: a column added to one writer and not the other fails
// TestSettledAndBypassedRowsCarryTheSameColumns until it is carried, or named
// here with its reason.
var settledRowExemptions = map[string]string{
	// Bypass-only by design: an organization's own key is ChargeExempt, and a
	// ChargeExempt ticket always takes the bypass, so no settled row has one.
	"OrgCredentialID": "bypass-only: an org-key request never settles",
	"ListCostUSD":     "bypass-only: an org-key request never settles",

	// The settler's own: set from the attempt and the evidence (commit.go),
	// never from the producer's event.
	"ExecutionID":                  "settler: the attempt's execution id (EX-3)",
	"EstimatedCostUSD":             "settler: the customer charge (AT-30)",
	"CostBasis":                    "settler: committed_charge / not_billed_shadow",
	"PricingVersion":               "settler: the attempt's pricing version",
	"RoutingDecision":              "settler: the route baseline is priced from the charge",
	"UsageLimitReservationGroupID": "settler: the attempt's reservation",
	"SettledAt":                    "the seal, stamped by tokenusagerepo.CreateForSettlement",

	// Storage's own.
	"ID":        "storage: the serial",
	"Inserted":  "storage: a write receipt, not a column",
	"CreatedAt": "storage: the settled insert takes the database clock",
}

// fullyLabelledEvent sets every UsageEvent field that reaches a token_usage
// column, each to a value both writers keep verbatim (lower-case model ids,
// short labels, a consistent token total), so the parity test compares real
// values rather than two NULLs.
func fullyLabelledEvent() usagetracking.UsageEvent {
	str := func(v string) *string { return &v }
	num := func(v int) *int { return &v }
	id := func(v uint) *uint { return &v }
	wide := func(v int64) *int64 { return &v }
	usd := func(v string) *decimal.Decimal { d := decimal.RequireFromString(v); return &d }
	reported := true
	return usagetracking.UsageEvent{
		RunID:           str("00000000-0000-4000-8000-0000000000aa"),
		RoutingDecision: str(`{"router":"tokamak/auto"}`),
		UserID:          42,
		ProjectID:       str("proj-1"),
		OrganizationID:  id(6),
		TeamID:          id(3),
		RequestID:       str("resp_0123"),
		Model:           "claude-sonnet-4-6",
		Provider:        "anthropic",
		Source:          "passthrough",
		RoutingTarget:   "claude-sonnet-4-6-20260101",

		InputTokens: 20, OutputTokens: 5, CacheReadTokens: 7, CacheCreationTokens: 3, CacheCreation1hTokens: 2, TotalTokens: 35,
		CostUSD:         decimal.RequireFromString("0.001"),
		HasExplicitCost: true,
		ProviderCostUSD: usd("0.0007"),

		Stream:            true,
		UserAgent:         str("claude-cli/2.1.0 (external, cli)"),
		ClientName:        str("claude-code"),
		WorkloadClass:     str("t3"),
		LaunchID:          str("0123456789abcdef0123456789abcdef"),
		Tags:              []string{"exp-42", "task:pick"},
		ClientSessionID:   str("5b3c7d52-7e0a-4f0e-9a51-3f7c1b2a9d10"),
		UpstreamRequestID: str("req_011CUpstream"),

		APIKeyID:           str("00000000-0000-4000-8000-000000000001"),
		AgentType:          str("claude_code"),
		AgentID:            str("claude_code"),
		AgentRevision:      num(2),
		DurationMS:         num(500),
		TimeToFirstTokenMS: num(100),
		Status:             num(200),
		UpstreamStatus:     num(529),
		ErrorClass:         "upstream_error",
		UsageReported:      &reported,
		FinishReason:       "end_turn",
		CredentialSource:   "pool",
		PoolCredentialID:   wide(9),
		OrgCredentialID:    wide(11),
		ListCostUSD:        usd("0.002"),
		RecordTokenUsage:   true,
	}
}

// TestSettledAndBypassedRowsCarryTheSameColumns drives one request's event down
// both write paths (the bypass, for billing DISABLED and BYOK, through
// usagetracking; the settlement through usageRowFrom and the infra adapter) and
// requires the two token_usage rows to agree on every column outside the
// exemption list.
//
// It is the parity check that was missing when the settled row silently lacked
// launch_id, client_session_id and upstream_request_id, so that on every billing
// band Insights could not link a request to its client session or launch.
func TestSettledAndBypassedRowsCarryTheSameColumns(t *testing.T) {
	ctx := context.Background()
	event := fullyLabelledEvent()

	bypassRepo := &unknownUsageRepo{}
	tracking := usagetracking.NewService(tokenusage.NewService(bypassRepo), nil, nil, zerolog.Nop())
	gate := &Gate{deps: Deps{Usage: tracking}}
	_, err := gate.recordBypassed(ctx, Ticket{}, SettleOutcome{UsageKnown: true, Usage: event})
	require.NoError(t, err)
	require.Len(t, bypassRepo.rows, 1)
	bypassed := bypassRepo.rows[0]

	settledRepo := &settledUsageRepo{}
	row := gate.usageRowFrom(ctx, SettleOutcome{Usage: event})
	row.ExecutionID = uuid.New() // the settler's, as commit.go sets it
	require.NoError(t, billing.NewSettlementUsageWriter(tokenusage.NewService(settledRepo)).Record(ctx, row))
	settled := settledRepo.row
	require.NotNil(t, settled)

	typ := reflect.TypeOf(*bypassed)
	b, s := reflect.ValueOf(*bypassed), reflect.ValueOf(*settled)
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		if _, exempt := settledRowExemptions[name]; exempt {
			continue
		}
		require.Falsef(t, b.Field(i).IsZero(),
			"fixture gap: the bypassed row's %s is zero, so the comparison proves nothing; set it in fullyLabelledEvent", name)
		require.Truef(t, reflect.DeepEqual(b.Field(i).Interface(), s.Field(i).Interface()),
			"token_usage.%s differs between the bypassed row (%v) and the settled row (%v): carry it through "+
				"usageRowFrom, billingsettle.UsageRow and the settlement adapter, or exempt it with a reason",
			name, shown(b.Field(i)), shown(s.Field(i)))
	}
	for name := range settledRowExemptions {
		_, ok := typ.FieldByName(name)
		require.Truef(t, ok, "exemption %q names no token_usage column; remove it", name)
	}
}

// shown renders a column value for a failure message, through its pointer.
func shown(v reflect.Value) any {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return "NULL"
		}
		return v.Elem().Interface()
	}
	return v.Interface()
}
