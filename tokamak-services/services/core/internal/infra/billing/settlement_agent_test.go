package billing

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/tokenusage"
)

// The SETTLED write path carries the agent classification exactly
// as the bypassed path does. Without this the gated (billed) rows — the ones
// that matter most — would read Unassigned while free traffic was attributed.
func TestSettlementWriterPreservesAgentAttribution(t *testing.T) {
	repo := &dimensionUsageRepo{}
	writer := NewSettlementUsageWriter(tokenusage.NewService(repo))
	typ, id, rev := "custom", "custom:0123456789abcdef", 5
	require.NoError(t, writer.Record(context.Background(), billingsettle.UsageRow{
		ExecutionID: uuid.New(), AgentType: &typ, AgentID: &id, AgentRevision: &rev, PromptTokens: 1,
	}))
	require.Equal(t, &typ, repo.row.AgentType)
	require.Equal(t, &id, repo.row.AgentID)
	require.Equal(t, &rev, repo.row.AgentRevision)

	require.NoError(t, writer.Record(context.Background(), billingsettle.UsageRow{ExecutionID: uuid.New()}))
	require.Nil(t, repo.row.AgentType)
	require.Nil(t, repo.row.AgentID)
	require.Nil(t, repo.row.AgentRevision)
}
