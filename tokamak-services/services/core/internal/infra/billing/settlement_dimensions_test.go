package billing

import (
	"context"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/tokenusage"
)

type dimensionUsageRepo struct {
	tokenusage.Repository
	row *tokenusage.TokenUsage
}

func (r *dimensionUsageRepo) CreateForSettlement(_ context.Context, row *tokenusage.TokenUsage) error {
	r.row = row
	return nil
}

func TestSettlementWriterPreservesRequestDimensions(t *testing.T) {
	repo := &dimensionUsageRepo{}
	writer := NewSettlementUsageWriter(tokenusage.NewService(repo))
	reported := false
	team := uint(3)
	key := uuid.NewString()
	duration, ttft, status, upstream := 500, 100, 499, 200
	require.NoError(t, writer.Record(context.Background(), billingsettle.UsageRow{
		ExecutionID: uuid.New(), TeamID: &team, APIKeyID: &key,
		DurationMS: &duration, TimeToFirstTokenMS: &ttft, Status: &status, UpstreamStatus: &upstream,
		ErrorClass: "client_cancelled", FinishReason: "length", UsageReported: &reported, Stream: true,
		PromptTokens: 20, CompletionTokens: 5,
	}))
	require.EqualValues(t, team, *repo.row.TeamID)
	require.Equal(t, &key, repo.row.APIKeyID)
	require.Equal(t, &duration, repo.row.DurationMS)
	require.Equal(t, &ttft, repo.row.TimeToFirstTokenMS)
	require.EqualValues(t, status, *repo.row.Status)
	require.EqualValues(t, upstream, *repo.row.UpstreamStatus)
	require.Equal(t, "client_cancelled", *repo.row.ErrorClass)
	require.Equal(t, "length", *repo.row.FinishReason)
	require.True(t, repo.row.Stream)
	require.Equal(t, &reported, repo.row.UsageReported)
	require.True(t, repo.row.EstimatedCostUSD.IsZero(), "preserving metadata must not reprice a zero settlement")
	require.NoError(t, writer.Record(context.Background(), billingsettle.UsageRow{ExecutionID: uuid.New()}))
	require.Nil(t, repo.row.Status)
	require.Nil(t, repo.row.UpstreamStatus)
	require.Nil(t, repo.row.ErrorClass)
	require.Nil(t, repo.row.FinishReason)
	require.Nil(t, repo.row.TeamID)
	require.Nil(t, repo.row.APIKeyID)
}

// TestSettlementWriterCarriesTheInsightsJoinLabels pins the second hop of the
// gated write: the client-attached labels on the settler's row must
// reach the token_usage insert. A test on the creditgate hop alone passes when
// this adapter forgets them, and then every settled row links by window at best.
func TestSettlementWriterCarriesTheInsightsJoinLabels(t *testing.T) {
	repo := &dimensionUsageRepo{}
	writer := NewSettlementUsageWriter(tokenusage.NewService(repo))
	launch, session, upstream := "0123456789abcdef0123456789abcdef", "5b3c7d52-7e0a-4f0e-9a51-3f7c1b2a9d10", "req_011CUpstream"
	require.NoError(t, writer.Record(context.Background(), billingsettle.UsageRow{
		ExecutionID: uuid.New(), LaunchID: &launch, ClientSessionID: &session, UpstreamRequestID: &upstream,
		PromptTokens: 1,
	}))
	require.Equal(t, &launch, repo.row.LaunchID)
	require.Equal(t, &session, repo.row.ClientSessionID)
	require.Equal(t, &upstream, repo.row.UpstreamRequestID)

	require.NoError(t, writer.Record(context.Background(), billingsettle.UsageRow{ExecutionID: uuid.New()}))
	require.Nil(t, repo.row.LaunchID, "an absent label stays NULL")
	require.Nil(t, repo.row.ClientSessionID)
	require.Nil(t, repo.row.UpstreamRequestID)
}

// settledColumnsNeverWritten are the token_usage columns the settlement adapter
// leaves to someone else. Every other column must be filled from a fully
// populated UsageRow; the creditgate parity test
// (TestSettledAndBypassedRowsCarryTheSameColumns) then checks the values against
// the bypassed row.
var settledColumnsNeverWritten = map[string]string{
	"OrgCredentialID": "bypass-only: an org-key request is ChargeExempt and never settles",
	"ListCostUSD":     "bypass-only: an org-key request is ChargeExempt and never settles",
	"SettledAt":       "the seal, stamped by tokenusagerepo.CreateForSettlement",
	"ID":              "storage: the serial",
	"Inserted":        "storage: a write receipt, not a column",
	"CreatedAt":       "storage: the settled insert takes the database clock",
}

// TestSettlementWriterFillsEveryColumn writes a UsageRow with every field set
// and requires every token_usage column outside settledColumnsNeverWritten to be
// set on the insert, so a new UsageRow field that the adapter forgets to map, or
// a new column the settled path never fills, fails here.
func TestSettlementWriterFillsEveryColumn(t *testing.T) {
	str := func(v string) *string { return &v }
	num := func(v int) *int { return &v }
	id := func(v uint) *uint { return &v }
	wide := func(v int64) *int64 { return &v }
	cost := decimal.RequireFromString("0.0007")
	reported := true
	row := billingsettle.UsageRow{
		RunID: str(uuid.NewString()), CostBasis: "committed_charge", PricingVersion: str("v1"),
		RoutingDecision: str(`{"router":"tokamak/auto"}`),
		UserID:          42, OrganizationID: id(6), ConversationID: str("conv-1"),
		Model: "claude-sonnet-4-6", Provider: "anthropic", RoutingTarget: "claude-sonnet-4-6-20260101",
		Source: "passthrough", Stream: true, UserAgent: str("claude-cli/2.1.0"), ClientName: str("claude-code"),
		TeamID: id(3), APIKeyID: str(uuid.NewString()),
		AgentType: str("claude_code"), AgentID: str("claude_code"), AgentRevision: num(2),
		DurationMS: num(500), TimeToFirstTokenMS: num(100), Status: num(200), UpstreamStatus: num(529),
		ErrorClass: "upstream_error", UsageReported: &reported, FinishReason: "end_turn",
		ProviderCostUSD: &cost, ProjectID: str("proj-1"), RequestID: str("resp_0123"), WorkloadClass: str("t3"),
		LaunchID: str("0123456789abcdef0123456789abcdef"), Tags: []string{"exp-42"}, ClientSessionID: str("5b3c7d52-7e0a-4f0e-9a51-3f7c1b2a9d10"),
		UpstreamRequestID: str("req_011CUpstream"),
		PromptTokens:      20, CompletionTokens: 5, CacheReadTokens: 7, CacheWriteTokens: 3, CacheWrite1hTokens: 2,
		ExecutionID: uuid.New(), Cost: decimal.RequireFromString("0.001"), LimitGroupID: str(uuid.NewString()),
		CredentialSource: str("pool"), PoolCredentialID: wide(9),
	}
	in := reflect.ValueOf(row)
	for i := 0; i < in.NumField(); i++ {
		require.Falsef(t, in.Field(i).IsZero(), "fixture gap: set UsageRow.%s", in.Type().Field(i).Name)
	}

	repo := &dimensionUsageRepo{}
	require.NoError(t, NewSettlementUsageWriter(tokenusage.NewService(repo)).Record(context.Background(), row))
	out := reflect.ValueOf(*repo.row)
	for i := 0; i < out.NumField(); i++ {
		name := out.Type().Field(i).Name
		if _, skip := settledColumnsNeverWritten[name]; skip {
			continue
		}
		require.Falsef(t, out.Field(i).IsZero(),
			"the settled insert leaves token_usage.%s unset: map it in SettlementUsageWriter.Record", name)
	}
}
