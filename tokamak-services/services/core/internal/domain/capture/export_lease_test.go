package capture

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// renewRepo answers RenewExport only; the lease heartbeat calls nothing else.
type renewRepo struct {
	BrowseRepository
	mu    sync.Mutex
	held  []time.Time
	renew func(held time.Time) (*time.Time, error)
}

func (r *renewRepo) RenewExport(_ context.Context, _ string, held time.Time, _ time.Duration) (*time.Time, error) {
	r.mu.Lock()
	r.held = append(r.held, held)
	r.mu.Unlock()
	return r.renew(held)
}

func (r *renewRepo) calls() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Time(nil), r.held...)
}

func leaseExporter(lease time.Duration) *Exporter {
	return &Exporter{lease: lease, log: zerolog.Nop()}
}

// Each renewal is fenced on the value the previous one returned, and release
// hands back the latest lease for FinishExport to fence on.
func TestExportLeaseRenewsWithTheHeldValue(t *testing.T) {
	start := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	repo := &renewRepo{renew: func(held time.Time) (*time.Time, error) {
		next := held.Add(time.Minute)
		return &next, nil
	}}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	l := leaseExporter(30*time.Millisecond).holdLease(ctx, cancel, repo, "cex_1", start)
	require.Eventually(t, func() bool { return len(repo.calls()) >= 3 }, 2*time.Second, 5*time.Millisecond)
	held, lost := l.release()
	require.False(t, lost)
	require.NoError(t, ctx.Err(), "a healthy lease never cancels the run")
	calls := repo.calls()
	require.Equal(t, start, calls[0])
	for i := 1; i < len(calls); i++ {
		require.Equal(t, calls[i-1].Add(time.Minute), calls[i], "renewal %d presents the lease the last one returned", i)
	}
	require.Equal(t, calls[len(calls)-1].Add(time.Minute), held)
}

// A renewal that finds the lease reclaimed cancels the run.
func TestExportLeaseLostCancelsTheRun(t *testing.T) {
	repo := &renewRepo{renew: func(time.Time) (*time.Time, error) { return nil, nil }}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	l := leaseExporter(30*time.Millisecond).holdLease(ctx, cancel, repo, "cex_1", time.Now().Add(time.Hour))
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("a lost lease did not cancel the run")
	}
	require.ErrorIs(t, context.Cause(ctx), errExportLeaseLost)
	_, lost := l.release()
	require.True(t, lost)
}

// A renewal error is retried while the held lease is still in the future,
// and aborts the run once it has run out.
func TestExportLeaseRenewalErrors(t *testing.T) {
	boom := errors.New("db down")
	repo := &renewRepo{renew: func(time.Time) (*time.Time, error) { return nil, boom }}

	ctx, cancel := context.WithCancelCause(context.Background())
	l := leaseExporter(30*time.Millisecond).holdLease(ctx, cancel, repo, "cex_1", time.Now().Add(time.Hour))
	require.Eventually(t, func() bool { return len(repo.calls()) >= 2 }, 2*time.Second, 5*time.Millisecond)
	_, lost := l.release()
	require.False(t, lost, "a transient error inside the lease is retried")
	require.NoError(t, ctx.Err())
	cancel(nil)

	ctx, cancel = context.WithCancelCause(context.Background())
	defer cancel(nil)
	l = leaseExporter(30*time.Millisecond).holdLease(ctx, cancel, repo, "cex_1", time.Now().Add(-time.Second))
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("an expired, unrenewable lease did not cancel the run")
	}
	_, lost = l.release()
	require.True(t, lost)
}
