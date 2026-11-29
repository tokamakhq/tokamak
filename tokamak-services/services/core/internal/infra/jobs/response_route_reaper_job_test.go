package jobs

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/responseroute"
)

type slowRoutes struct {
	calls    int32
	sawDone  chan struct{}
	returned chan struct{}
}

func (s *slowRoutes) Save(context.Context, responseroute.Route) error { return nil }
func (s *slowRoutes) Find(context.Context, string, uint) (*responseroute.Route, error) {
	return nil, nil
}
func (s *slowRoutes) Prune(ctx context.Context, _ time.Time) (int64, error) {
	atomic.AddInt32(&s.calls, 1)
	close(s.sawDone)
	<-ctx.Done() // a "slow" delete that only ends when the context does
	close(s.returned)
	return 0, ctx.Err()
}

// TestResponseRouteReaper_StopCancelsAndWaits: Stop must not return while a
// sweep is still running against the database.
func TestResponseRouteReaper_StopCancelsAndWaits(t *testing.T) {
	repo := &slowRoutes{sawDone: make(chan struct{}), returned: make(chan struct{})}
	job := NewResponseRouteReaperJob(repo, 30, zerolog.Nop())
	job.Start()
	<-repo.sawDone
	stopped := make(chan struct{})
	go func() { job.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after cancelling the in-flight sweep")
	}
	select {
	case <-repo.returned:
	default:
		t.Fatal("Stop returned before the sweep had finished")
	}
}

// TestResponseRouteReaper_RetentionIsBounded: a huge configured window cannot
// overflow into a negative retention that would prune every row.
func TestResponseRouteReaper_RetentionIsBounded(t *testing.T) {
	job := NewResponseRouteReaperJob(nil, 1<<40, zerolog.Nop())
	if job.retention <= 0 || job.retention > time.Duration(maxRetentionDays)*24*time.Hour {
		t.Fatalf("retention %v", job.retention)
	}
	if NewResponseRouteReaperJob(nil, 0, zerolog.Nop()).retention != 30*24*time.Hour {
		t.Fatal("default must be 30 days")
	}
}
