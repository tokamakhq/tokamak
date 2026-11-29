package tokenusagerepo

import (
	"testing"
	"time"

	"tokamak/core/internal/domain/tokenusage"
)

// TestBatchInsertCarriesAgentAttribution pins the three agent columns
// by position, the same way execution_id and the Claude
// Pool columns are pinned: listed-but-misaligned is the failure mode the
// lockstep test alone cannot see, and a column dropped from the batch path is
// NULL on every live row while the row-at-a-time path keeps working.
func TestBatchInsertCarriesAgentAttribution(t *testing.T) {
	pos := map[string]int{}
	for i, c := range batchInsertColumns {
		pos[c] = i
	}
	for _, col := range []string{"agent_type", "agent_id", "agent_revision"} {
		if _, ok := pos[col]; !ok {
			t.Fatalf("%s is not in batchInsertColumns; every classified row would lose its attribution on the batch path", col)
		}
	}
	typ, id, rev := "custom", "custom:0123456789abcdef", 4
	args := batchRowArgs(&tokenusage.TokenUsage{AgentType: &typ, AgentID: &id, AgentRevision: &rev, CreatedAt: time.Now()})
	if got, ok := args[pos["agent_type"]].(*string); !ok || got == nil || *got != typ {
		t.Fatalf("batchRowArgs[%d] (agent_type) = %#v, want %q", pos["agent_type"], args[pos["agent_type"]], typ)
	}
	if got, ok := args[pos["agent_id"]].(*string); !ok || got == nil || *got != id {
		t.Fatalf("batchRowArgs[%d] (agent_id) = %#v, want %q", pos["agent_id"], args[pos["agent_id"]], id)
	}
	if got, ok := args[pos["agent_revision"]].(*int); !ok || got == nil || *got != rev {
		t.Fatalf("batchRowArgs[%d] (agent_revision) = %#v, want %d", pos["agent_revision"], args[pos["agent_revision"]], rev)
	}
	// Unassigned rows write NULL, never "".
	blank := batchRowArgs(&tokenusage.TokenUsage{CreatedAt: time.Now()})
	if blank[pos["agent_id"]].(*string) != nil || blank[pos["agent_type"]].(*string) != nil || blank[pos["agent_revision"]].(*int) != nil {
		t.Fatal("an unassigned row must carry NULL agent columns")
	}
}
