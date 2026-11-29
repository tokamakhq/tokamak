package usagetracking

import "testing"

// The agent classification admitted for a request reaches the row on the
// batch/journal path and stays nil when the key was unassigned — never
// derived, never defaulted to "".
func TestBuildTokenUsageMapsAgentAttribution(t *testing.T) {
	typ, id, rev := "codex", "codex", 2
	row := buildTokenUsage(UsageEvent{
		UserID: 7, Model: "m", Provider: "p", RecordTokenUsage: true,
		AgentType: &typ, AgentID: &id, AgentRevision: &rev,
	}.normalize())
	if row.AgentType == nil || *row.AgentType != typ || row.AgentID == nil || *row.AgentID != id || row.AgentRevision == nil || *row.AgentRevision != rev {
		t.Fatalf("agent attribution not mapped: type=%v id=%v rev=%v", row.AgentType, row.AgentID, row.AgentRevision)
	}
	blank := buildTokenUsage(UsageEvent{UserID: 7, Model: "m", Provider: "p", RecordTokenUsage: true}.normalize())
	if blank.AgentType != nil || blank.AgentID != nil || blank.AgentRevision != nil {
		t.Fatal("an unassigned key must leave the agent columns nil")
	}
}
