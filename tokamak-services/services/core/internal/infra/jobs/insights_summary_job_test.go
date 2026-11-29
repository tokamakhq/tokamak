package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

type summaryJobFixture struct {
	generation func(context.Context) (int, error)
	cleanup    func(context.Context, time.Duration) (int64, error)
}

func (f summaryJobFixture) SummarizePending(ctx context.Context) (int, error) {
	return f.generation(ctx)
}
func (f summaryJobFixture) SweepCaptures(ctx context.Context, retention time.Duration) (int64, error) {
	return f.cleanup(ctx, retention)
}

func TestInsightsSummaryCleanupBudgetSurvivesGenerationTimeoutAndOutage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
		timeout  bool
	}{
		{"expired generation budget", -time.Second, true},
		{"provider outage", time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cleaned := false
			retention := 72 * time.Hour
			fixture := summaryJobFixture{
				generation: func(ctx context.Context) (int, error) {
					if tc.timeout {
						if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
							t.Fatalf("generation context = %v", ctx.Err())
						}
						return 0, ctx.Err()
					}
					return 0, errors.New("synthetic provider outage")
				},
				cleanup: func(ctx context.Context, got time.Duration) (int64, error) {
					cleaned = true
					if got != retention || ctx.Err() != nil {
						t.Fatalf("cleanup inherited exhausted generation: retention=%v error=%v", got, ctx.Err())
					}
					deadline, ok := ctx.Deadline()
					remaining := time.Until(deadline)
					if !ok || remaining <= 0 || remaining > 15*time.Second {
						t.Fatalf("cleanup budget = %v %v", ok, remaining)
					}
					return 1, nil
				},
			}
			job := &InsightsSummaryJob{service: fixture, interval: tc.interval, retention: retention, log: zerolog.Nop()}
			job.sweep(context.Background())
			if !cleaned {
				t.Fatal("generation failure suppressed prompt retention")
			}
		})
	}
}

func TestInsightsSummaryCleanupHonorsParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cleaned := false
	fixture := summaryJobFixture{
		generation: func(context.Context) (int, error) { cancel(); return 0, context.Canceled },
		cleanup: func(ctx context.Context, _ time.Duration) (int64, error) {
			cleaned = true
			if !errors.Is(ctx.Err(), context.Canceled) {
				t.Fatalf("cleanup escaped shutdown: %v", ctx.Err())
			}
			return 0, ctx.Err()
		},
	}
	job := &InsightsSummaryJob{service: fixture, interval: time.Minute, retention: time.Hour, log: zerolog.Nop()}
	job.sweep(ctx)
	if !cleaned {
		t.Fatal("fixture did not observe cleanup cancellation")
	}
}
