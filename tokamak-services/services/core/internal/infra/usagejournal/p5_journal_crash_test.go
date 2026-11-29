package usagejournal

// Failure-path tests for the file journal against the real
// usagetracking replay loop: a crash between persistence and Ack, corrupt and
// half-written files, Ack idempotency, intake failure and Pending's page order.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
)

// p5Finalizer settles each reservation group at most once, as the
// status='reserved' filter in usagelimitsrepo.FinalizeReservationGroup does.
type p5Finalizer struct {
	mu      sync.Mutex
	calls   map[string]int
	settled map[string]usagelimits.Amount
}

func (f *p5Finalizer) FinalizeReservationGroup(_ context.Context, group string, actual usagelimits.Amount) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[group]++
	if _, ok := f.settled[group]; !ok {
		f.settled[group] = actual
	}
	return nil
}

// p5CrashingJournal persists nothing on Ack: the process "dies" after the usage
// row was written and the reservation settled, before the file is removed.
type p5CrashingJournal struct {
	*Journal
	mu    sync.Mutex
	acked []string
}

func (j *p5CrashingJournal) Ack(id string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.acked = append(j.acked, id)
	return errors.New("process killed before unlink")
}

func p5Event(group string) usagetracking.UsageEvent {
	g := group
	return usagetracking.UsageEvent{
		UserID: 42, Model: "test", ExecutionID: usagetracking.NewExecutionID(), RecordTokenUsage: true,
		InputTokens: 3, TotalTokens: 3, CostUSD: decimal.RequireFromString("0.000001"), HasExplicitCost: true,
		UsageLimitReservationGroupID: &g, CreatedAt: time.Now().UTC(),
	}
}

func TestP5JournalCrashBetweenPersistAndAckRecoversOnce(t *testing.T) {
	dir := t.TempDir()
	journal, err := New(dir)
	require.NoError(t, err)
	repo := &replayRepo{seen: map[string]bool{}}
	finalizer := &p5Finalizer{calls: map[string]int{}, settled: map[string]usagelimits.Amount{}}

	crashing := &p5CrashingJournal{Journal: journal}
	first := usagetracking.NewService(tokenusage.NewService(repo), finalizer, nil, zerolog.Nop())
	first.ConfigureJournal(crashing)
	first.ConfigureWriter(usagetracking.WriterConfig{BatchSize: 10, FlushInterval: time.Hour})
	for _, g := range []string{"a", "b", "c"} {
		require.True(t, first.Submit(p5Event(g)))
	}
	first.Start() // durableLoop replays once immediately
	require.Eventually(t, func() bool { crashing.mu.Lock(); defer crashing.mu.Unlock(); return len(crashing.acked) == 3 },
		5*time.Second, 5*time.Millisecond)
	first.Stop()
	depth, err := journal.Depth()
	require.NoError(t, err)
	require.Equal(t, 3, depth, "un-acked evidence survives the crash")
	require.Len(t, repo.seen, 3)
	require.Equal(t, map[string]int{"a": 1, "b": 1, "c": 1}, finalizer.calls)

	reopened, err := New(dir)
	require.NoError(t, err)
	restarted := usagetracking.NewService(tokenusage.NewService(repo), finalizer, nil, zerolog.Nop())
	restarted.ConfigureJournal(reopened)
	restarted.ConfigureWriter(usagetracking.WriterConfig{BatchSize: 10, FlushInterval: time.Millisecond})
	restarted.Start()
	defer restarted.Stop()
	require.Eventually(t, func() bool { n, err := reopened.Depth(); return err == nil && n == 0 }, 5*time.Second, 5*time.Millisecond)
	repo.mu.Lock()
	require.Len(t, repo.seen, 3, "re-delivery does not duplicate usage rows")
	repo.mu.Unlock()
	finalizer.mu.Lock()
	defer finalizer.mu.Unlock()
	// Observed: the finalizer is invoked again on re-delivery; the effect stays
	// single only because finalization is idempotent.
	require.Equal(t, map[string]int{"a": 2, "b": 2, "c": 2}, finalizer.calls)
	require.Len(t, finalizer.settled, 3)
	for _, amount := range finalizer.settled {
		require.True(t, decimal.RequireFromString("0.000001").Equal(amount.CostUSD), "exact decimal survives the journal round trip: got %s", amount.CostUSD)
	}
}

func TestP5JournalCorruptEntryDoesNotStarveReplay(t *testing.T) {
	dir := t.TempDir()
	journal, err := New(dir)
	require.NoError(t, err)
	for i := 0; i < 4; i++ {
		require.NoError(t, journal.Put(p5Event("g")))
	}
	names := p5Names(t, dir)
	// Corrupt the second entry in name order.
	require.NoError(t, os.WriteFile(filepath.Join(dir, names[1]), []byte("{not json"), 0600))

	entries, err := journal.Pending(10)
	require.ErrorContains(t, err, "requires repair")
	require.Len(t, entries, 1, "entries read before the corrupt file are still returned")
	entries, err = journal.Pending(10)
	require.ErrorContains(t, err, "requires repair", "a full rotation meets the corrupt file again")
	require.Len(t, entries, 3, "the cursor moved past the corrupt file instead of stopping on it")

	repo := &replayRepo{seen: map[string]bool{}}
	svc := usagetracking.NewService(tokenusage.NewService(repo), nil, nil, zerolog.Nop())
	svc.ConfigureJournal(journal)
	svc.ConfigureWriter(usagetracking.WriterConfig{BatchSize: 2, FlushInterval: time.Millisecond})
	svc.Start()
	defer svc.Stop()
	require.Eventually(t, func() bool { n, err := journal.Depth(); return err == nil && n == 1 }, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, []string{names[1]}, p5Names(t, dir), "only the corrupt evidence is retained, never deleted")
	repo.mu.Lock()
	defer repo.mu.Unlock()
	require.Len(t, repo.seen, 3)
}

func TestP5JournalHalfWrittenPutIsInvisibleAndKept(t *testing.T) {
	dir := t.TempDir()
	journal, err := New(dir)
	require.NoError(t, err)
	// A crash inside Put leaves only the temp file; Put never returned success,
	// so the caller never transferred ownership of the event.
	tmp := filepath.Join(dir, ".pending-123456")
	require.NoError(t, os.WriteFile(tmp, []byte(`{"Model":"half"`), 0600))
	require.NoError(t, journal.Put(p5Event("g")))
	depth, err := journal.Depth()
	require.NoError(t, err)
	require.Equal(t, 1, depth)
	entries, err := journal.Pending(10)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.NoError(t, journal.Ack(entries[0].ID))
	_, err = os.Stat(tmp)
	// Observed: orphaned temp files are neither replayed nor cleaned up.
	require.NoError(t, err)
}

func TestP5JournalAckIsIdempotentAndConfined(t *testing.T) {
	dir := t.TempDir()
	journal, err := New(dir)
	require.NoError(t, err)
	require.NoError(t, journal.Put(p5Event("g")))
	entries, err := journal.Pending(1)
	require.NoError(t, err)
	require.NoError(t, journal.Ack(entries[0].ID))
	require.NoError(t, journal.Ack(entries[0].ID), "a repeated Ack after a lost reply is harmless")

	outside := filepath.Join(t.TempDir(), "victim.json")
	require.NoError(t, os.WriteFile(outside, []byte("{}"), 0600))
	for _, id := range []string{"../" + filepath.Base(outside), outside, "x.tmp", ""} {
		require.Error(t, journal.Ack(id), id)
	}
	_, err = os.Stat(outside)
	require.NoError(t, err, "Ack never deletes outside the journal")
}

func TestP5JournalIntakeFailureKeepsOwnershipWithCaller(t *testing.T) {
	dir := t.TempDir()
	journal, err := New(dir)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(dir)) // the volume vanished after boot
	finalizer := &p5Finalizer{calls: map[string]int{}, settled: map[string]usagelimits.Amount{}}
	svc := usagetracking.NewService(nil, finalizer, nil, zerolog.Nop())
	svc.ConfigureJournal(journal)
	require.False(t, svc.Submit(p5Event("g")), "no durable intake, so the caller keeps compensation")
	require.Empty(t, finalizer.calls)
}

// Pending's page order is the precondition for the replay-stall defect pinned
// in usagetracking TestP5JournalSlowPoisonsCanStallReplay: when the backlog fits
// in one page, every tick sees the same order, so the same poison leads it.
func TestP5JournalPendingPageOrder(t *testing.T) {
	dir := t.TempDir()
	journal, err := New(dir)
	require.NoError(t, err)
	for i := 0; i < 5; i++ {
		require.NoError(t, journal.Put(p5Event("g")))
	}
	ids := func(limit int) []string {
		entries, err := journal.Pending(limit)
		require.NoError(t, err)
		out := make([]string, 0, len(entries))
		for _, e := range entries {
			out = append(out, e.ID)
		}
		return out
	}
	full := ids(10)
	require.Len(t, full, 5)
	require.Equal(t, full, ids(10), "backlog <= limit: identical page every tick")
	require.Equal(t, full, ids(5))

	reopened, err := New(dir)
	require.NoError(t, err)
	journal = reopened
	a, b, c := ids(2), ids(2), ids(2)
	require.Equal(t, full[0:2], a, "backlog > limit: pages rotate")
	require.Equal(t, full[2:4], b)
	require.Equal(t, []string{full[4], full[0]}, c, "and wrap around")
}

func p5Names(t *testing.T, dir string) []string {
	t.Helper()
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, f := range files {
		if filepath.Ext(f.Name()) == ".json" {
			names = append(names, f.Name())
		}
	}
	sort.Strings(names)
	return names
}

var _ usagetracking.JournalStats = (*Journal)(nil)

func TestP5JournalStatsReportsDepthAndOldestEntry(t *testing.T) {
	dir := t.TempDir()
	journal, err := New(dir)
	require.NoError(t, err)
	depth, oldest, err := journal.Stats()
	require.NoError(t, err)
	require.Zero(t, depth)
	require.True(t, oldest.IsZero(), "an empty journal has no oldest entry")

	for i := 0; i < 3; i++ {
		require.NoError(t, journal.Put(p5Event("g")))
	}
	names := p5Names(t, dir)
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(filepath.Join(dir, names[1]), old, old))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".pending-x"), []byte("{}"), 0o600))

	depth, oldest, err = journal.Stats()
	require.NoError(t, err)
	require.Equal(t, 3, depth, "temporary files are not pending entries")
	require.True(t, old.Equal(oldest), "oldest is the earliest durable entry, not the first name")
}
