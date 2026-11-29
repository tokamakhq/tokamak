package clientsessions

import (
	"testing"
	"time"

	"tokamak/core/internal/domain/clienttelemetry"
)

func TestCodexTokensFoldIntoTheirConversation(t *testing.T) {
	org := uint(3)
	scope := clienttelemetry.Scope{UserID: 9, OrganizationID: &org}
	now := time.Now().UTC()
	five := 5.0
	events := []clienttelemetry.Event{
		{Signal: "logs", Client: "codex-cli", SessionID: "conv-7", OccurredAt: now, Kind: clienttelemetry.KindStreamEvent,
			Tokens: map[string]int64{clienttelemetry.TypeInput: 200, clienttelemetry.TypeCacheRead: 1000, clienttelemetry.TypeCacheCreation: 50, clienttelemetry.TypeOutput: 300}},
		// The session-less histogram lands in the launch session and must add nothing.
		{Signal: "metrics", Client: "codex-cli", SessionID: "launch:abc", OccurredAt: now, Kind: clienttelemetry.KindTokenTotals,
			Attrs: map[string]string{"type": clienttelemetry.TypeInput}, Numeric: &five, Delta: true},
	}
	deltas := Fold(scope, events)
	if len(deltas) != 2 {
		t.Fatalf("deltas: %+v", deltas)
	}
	for _, d := range deltas {
		switch d.SessionID {
		case "conv-7":
			if d.ReportedInputTokens != 200 || d.ReportedCacheReadTokens != 1000 || d.ReportedCacheCreationTokens != 50 || d.ReportedOutputTokens != 300 {
				t.Fatalf("conversation tokens: %+v", d)
			}
		case "launch:abc":
			if d.ReportedInputTokens != 0 {
				t.Fatalf("token_totals folded: %+v", d)
			}
		}
	}
}
