package insightsmcp

import (
	"fmt"
	"testing"

	"tokamak/core/internal/domain/insightsummary"
)

// The summary tool answers the same codes as the analytics route: pending
// while a summary may come, no_prompts when none will, never an outage.
func TestToolErrorCodeMapsSummaryStates(t *testing.T) {
	for err, want := range map[error]string{
		insightsummary.ErrNotFound:                             "summary_pending",
		insightsummary.ErrNoPrompts:                            "summary_no_prompts",
		fmt.Errorf("wrapped: %w", insightsummary.ErrNoPrompts): "summary_no_prompts",
		fmt.Errorf("database down"):                            "temporarily_unavailable",
	} {
		if got := toolErrorCode(err); got != want {
			t.Fatalf("toolErrorCode(%v) = %q, want %q", err, got, want)
		}
	}
}
