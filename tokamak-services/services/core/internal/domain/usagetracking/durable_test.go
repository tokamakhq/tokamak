package usagetracking

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
)

type reviewJournal struct {
	mu               sync.Mutex
	entries          []JournalEntry
	acked            map[string]bool
	entered, release chan struct{}
}

func (j *reviewJournal) Put(e UsageEvent) error {
	if e.Model == "slow" {
		close(j.entered)
		<-j.release
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.entries = append(j.entries, JournalEntry{ID: e.Model, Event: e})
	return nil
}
func (j *reviewJournal) Pending(int) ([]JournalEntry, error) { return nil, nil }
func (j *reviewJournal) Ack(id string) error                 { j.acked[id] = true; return nil }

func TestJournalIntakeConcurrentAndStopWaits(t *testing.T) {
	j := &reviewJournal{entered: make(chan struct{}), release: make(chan struct{})}
	s := NewService(nil, nil, nil, zerolog.Nop())
	s.ConfigureJournal(j)
	s.Start()
	slow := make(chan bool, 1)
	go func() { slow <- s.Submit(UsageEvent{Model: "slow"}) }()
	<-j.entered
	fast := make(chan bool, 1)
	go func() { fast <- s.Submit(UsageEvent{Model: "fast"}) }()
	select {
	case ok := <-fast:
		require.True(t, ok)
	case <-time.After(time.Second):
		close(j.release)
		s.Stop()
		t.Fatal("one slow disk write serialized unrelated intake")
	}
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	require.Eventually(t, func() bool { w := s.writer.Load(); w.mu.Lock(); defer w.mu.Unlock(); return w.closed }, time.Second, time.Millisecond)
	require.False(t, s.Submit(UsageEvent{Model: "late"}))
	select {
	case <-stopped:
		t.Fatal("Stop returned before admitted durable write completed")
	default:
	}
	close(j.release)
	require.True(t, <-slow)
	<-stopped
	require.Len(t, j.entries, 2)
}

type batchReceiptRepo struct {
	tokenusage.Repository
	sizes  []int
	seen   map[string]bool
	poison string
}

func (r *batchReceiptRepo) CreateBatchWithRollups(_ context.Context, rows []*tokenusage.TokenUsage) (int64, error) {
	r.sizes = append(r.sizes, len(rows))
	for _, row := range rows {
		if row.Model == r.poison {
			return 0, errors.New("usage_identity_conflict")
		}
	}
	var inserted int64
	for _, row := range rows {
		id := *row.ExecutionID
		row.Inserted = !r.seen[id]
		if row.Inserted {
			r.seen[id] = true
			inserted++
		}
	}
	return inserted, nil
}

type retryFinalizer struct {
	failed bool
	calls  map[string]int
}

func (f *retryFinalizer) FinalizeReservationGroup(_ context.Context, id string, _ usagelimits.Amount) error {
	f.calls[id]++
	if f.failed {
		return errNoRetry
	}
	return nil
}

func TestDurableBatchIsolatesPoisonAndRetriesFinalization(t *testing.T) {
	repo := &batchReceiptRepo{seen: map[string]bool{}, poison: "bad"}
	finalizer := &retryFinalizer{failed: true, calls: map[string]int{}}
	s := NewService(tokenusage.NewService(repo), finalizer, nil, zerolog.Nop())
	j := &reviewJournal{acked: map[string]bool{}}
	s.ConfigureJournal(j)
	w := newBatchWriter(s, WriterConfig{})
	entries := make([]JournalEntry, 0, 3)
	for _, name := range []string{"last", "bad", "first"} {
		group := name
		entries = append(entries, JournalEntry{ID: name, Event: UsageEvent{Model: name, ExecutionID: NewExecutionID(), RecordTokenUsage: true, UsageLimitReservationGroupID: &group, CreatedAt: time.Now(), OrganizationResolved: true}})
	}
	w.replayBatch(context.Background(), entries)
	require.Equal(t, 3, repo.sizes[0], "normal path attempts a complete page")
	require.Len(t, repo.seen, 2, "poison did not starve valid siblings")
	require.Empty(t, j.acked, "failed finalization retains durable evidence")
	finalizer.failed = false
	w.replayBatch(context.Background(), []JournalEntry{entries[2], entries[0]})
	require.Equal(t, 2, repo.sizes[len(repo.sizes)-1], "reordered replays use one batch")
	require.Len(t, repo.seen, 2, "replay did not duplicate facts")
	require.True(t, j.acked["first"])
	require.True(t, j.acked["last"])
	require.False(t, j.acked["bad"])
	require.Zero(t, finalizer.calls["bad"], "conflicting evidence cannot settle")
}

func TestSkippedJournalEventDoesNotSynthesizeExecution(t *testing.T) {
	var logs bytes.Buffer
	f := &retryFinalizer{calls: map[string]int{}}
	s := NewService(nil, f, nil, zerolog.New(&logs))
	j := &reviewJournal{acked: map[string]bool{}}
	s.ConfigureJournal(j)
	group := "skip"
	require.True(t, s.Submit(UsageEvent{Model: "skip", UsageLimitReservationGroupID: &group}))
	require.Nil(t, j.entries[0].Event.ExecutionID)
	require.NotContains(t, logs.String(), "usage_execution_id_synthesized")
	newBatchWriter(s, WriterConfig{}).replayBatch(context.Background(), j.entries)
	require.Equal(t, 1, f.calls[group])
	require.True(t, j.acked[group])
}

func TestReplayRetainsLegacyTelemetryWithoutDuplicatingPoolMetering(t *testing.T) {
	repo := &batchReceiptRepo{seen: map[string]bool{}}
	finalizer := &retryFinalizer{calls: map[string]int{}}
	var logs bytes.Buffer
	svc := NewService(tokenusage.NewService(repo), finalizer, nil, zerolog.New(&logs))
	journal := &reviewJournal{acked: map[string]bool{}}
	svc.ConfigureJournal(journal)
	entries := make([]JournalEntry, 0, 3)
	for _, source := range []string{"otlp", "proxy", " OTLP "} {
		group := source
		entries = append(entries, JournalEntry{ID: source, Event: UsageEvent{
			Source: source, CredentialSource: "pool", Model: "claude-sonnet", ExecutionID: NewExecutionID(),
			RecordTokenUsage: source != " OTLP ", InputTokens: 10, TotalTokens: 12,
			UsageLimitReservationGroupID: &group, OrganizationResolved: true, CreatedAt: time.Now(),
		}})
	}
	writer := newBatchWriter(svc, WriterConfig{})
	writer.replayBatch(context.Background(), entries)
	require.Equal(t, []int{1}, repo.sizes)
	require.Len(t, repo.seen, 1)
	require.Equal(t, map[string]int{"proxy": 1}, finalizer.calls)
	require.Equal(t, map[string]bool{"proxy": true}, journal.acked)
	require.Contains(t, logs.String(), "usage_journal_nonbilling_telemetry_retained")
	// Another pass containing only rejected evidence cannot reach any usage sink.
	writer.replayBatch(context.Background(), []JournalEntry{entries[0], entries[2]})
	require.Equal(t, []int{1}, repo.sizes)
	require.Equal(t, map[string]int{"proxy": 1}, finalizer.calls)
	require.Equal(t, map[string]bool{"proxy": true}, journal.acked)
}
