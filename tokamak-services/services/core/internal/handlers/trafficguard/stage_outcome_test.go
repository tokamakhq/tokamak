package trafficguard

import (
	"errors"
	"fmt"
	"testing"

	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/domain/trafficlimit"
)

// A limit or bound refusal is the customer's answer; a store failure is ours.
func TestCapacityOutcome(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want inferencemetrics.Outcome
	}{
		{nil, inferencemetrics.OutcomeOK},
		{&trafficlimit.Refusal{Code: "rate_limit", RetryAfter: 2}, inferencemetrics.OutcomeRejected},
		{fmt.Errorf("wrapped: %w", &trafficlimit.Refusal{Code: "concurrency_limit"}), inferencemetrics.OutcomeRejected},
		{trafficlimit.ErrUnbounded, inferencemetrics.OutcomeRejected},
		{trafficlimit.ErrUnavailable, inferencemetrics.OutcomeError},
		{errors.New("db down"), inferencemetrics.OutcomeError},
	} {
		if got := CapacityOutcome(tc.err); got != tc.want {
			t.Errorf("CapacityOutcome(%v) = %s, want %s", tc.err, got, tc.want)
		}
	}
}
