package usagejournal

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagetracking"
)

type replayRepo struct {
	tokenusage.Repository
	mu   sync.Mutex
	fail bool
	seen map[string]bool
}

func (r *replayRepo) CreateBatchWithRollups(_ context.Context, rows []*tokenusage.TokenUsage) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		return 0, errors.New("database unavailable")
	}
	var n int64
	for _, row := range rows {
		key := *row.ExecutionID
		if !r.seen[key] {
			r.seen[key] = true
			n++
		}
	}
	return n, nil
}
func TestServiceRestartReplaysDurableIntakeBeyondBufferCapacity(t *testing.T) {
	dir := t.TempDir()
	journal, err := New(dir)
	require.NoError(t, err)
	repo := &replayRepo{fail: true, seen: map[string]bool{}}
	first := usagetracking.NewService(tokenusage.NewService(repo), nil, nil, zerolog.Nop())
	first.ConfigureJournal(journal)
	first.ConfigureWriter(usagetracking.WriterConfig{BufferSize: 1})
	// Simulate a process exiting after acceptance, before any worker starts.
	for i := 0; i < 20; i++ {
		require.True(t, first.Submit(usagetracking.UsageEvent{UserID: 42, Model: "test", ExecutionID: usagetracking.NewExecutionID(), RecordTokenUsage: true}))
	}
	depth, err := journal.Depth()
	require.NoError(t, err)
	require.Equal(t, 20, depth)
	journal, err = New(dir)
	require.NoError(t, err)
	repo.mu.Lock()
	repo.fail = false
	repo.mu.Unlock()
	restarted := usagetracking.NewService(tokenusage.NewService(repo), nil, nil, zerolog.Nop())
	restarted.ConfigureJournal(journal)
	restarted.ConfigureWriter(usagetracking.WriterConfig{BatchSize: 3, FlushInterval: time.Millisecond})
	restarted.Start()
	defer restarted.Stop()
	require.Eventually(t, func() bool { n, err := journal.Depth(); return err == nil && n == 0 }, 5*time.Second, 10*time.Millisecond)
	repo.mu.Lock()
	defer repo.mu.Unlock()
	require.Len(t, repo.seen, 20)
}
