package usagejournal

import (
	"fmt"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/usagetracking"
)

// TestPGJournalMeasure reports intake latency and drain throughput of the
// database journal against the file journal on the same machine. It asserts
// only completeness; the numbers are for the rollout review. Opt-in on top of
// the fixture gate: TOKAMAK_TEST_JOURNAL_MEASURE=1.
func TestPGJournalMeasure(t *testing.T) {
	if os.Getenv("TOKAMAK_TEST_JOURNAL_MEASURE") != "1" {
		t.Skip("set TOKAMAK_TEST_JOURNAL_MEASURE=1 to measure the usage journal")
	}
	rig := newPGJournalRig(t)
	dbj := rig.journal(t, "measure", DBConfig{}, nil)
	file, err := New(t.TempDir())
	pgJournalOK(t, err, "file journal")

	const sequential, workers, perWorker = 2000, 16, 250
	for _, store := range []struct {
		name string
		j    usagetracking.JournalIntake
	}{{"db", dbj}, {"file", file}} {
		latencies := make([]time.Duration, 0, sequential)
		for range sequential {
			e := pgEvent("", "0.000123456789", 120)
			start := time.Now()
			pgJournalOK(t, store.j.Put(e), "put")
			latencies = append(latencies, time.Since(start))
		}
		sort.Slice(latencies, func(i, k int) bool { return latencies[i] < latencies[k] })
		var total time.Duration
		for _, d := range latencies {
			total += d
		}
		pct := func(p float64) time.Duration { return latencies[int(p*float64(len(latencies)-1))] }
		t.Logf("MEASURE put store=%s n=%d mean=%s p50=%s p95=%s p99=%s max=%s", store.name, sequential,
			total/time.Duration(len(latencies)), pct(.50), pct(.95), pct(.99), latencies[len(latencies)-1])

		var wg sync.WaitGroup
		start := time.Now()
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range perWorker {
					if err := store.j.Put(pgEvent("", "0.000123456789", 120)); err != nil {
						t.Errorf("concurrent put: %T", err)
						return
					}
				}
			}()
		}
		wg.Wait()
		elapsed := time.Since(start)
		t.Logf("MEASURE put-concurrent store=%s workers=%d n=%d elapsed=%s rate=%.0f/s", store.name, workers, workers*perWorker,
			elapsed, float64(workers*perWorker)/elapsed.Seconds())
	}

	backlog := sequential + workers*perWorker
	drain := func(name string, j usagetracking.JournalIntake, remaining func() int) {
		start := time.Now()
		ticks := 0
		for remaining() > 0 && time.Since(start) < 10*time.Minute {
			replayOnce(j, rig.repo, nil, 200)
			ticks++
		}
		elapsed := time.Since(start)
		require.Zero(t, remaining(), "%s journal drained", name)
		t.Logf("MEASURE drain store=%s rows=%d ticks=%d elapsed=%s rate=%.0f rows/s", name, backlog, ticks, elapsed, float64(backlog)/elapsed.Seconds())
	}
	drain("db", dbj, func() int { return int(rig.count(t, `SELECT count(*) FROM usage_journal_entries`)) })
	drain("file", file, func() int { n, _ := file.Depth(); return n })
	require.Equal(t, int64(2*backlog), rig.count(t, `SELECT count(*) FROM token_usage`))

	// Entries carrying a reservation settle one transaction each after the
	// batch persist (both journals finalize per entry).
	const reserved = 500
	for _, store := range []struct {
		name      string
		j         usagetracking.JournalIntake
		remaining func() int
	}{
		{"db", dbj, func() int { return int(rig.count(t, `SELECT count(*) FROM usage_journal_entries`)) }},
		{"file", file, func() int { n, _ := file.Depth(); return n }},
	} {
		events := make([]usagetracking.UsageEvent, reserved)
		for i := range events {
			events[i] = pgEvent(rig.reserve(t), "0.000001", 30)
		}
		svc := usagetracking.NewService(nil, nil, nil, zerolog.Nop())
		svc.ConfigureJournal(store.j)
		for _, e := range events {
			require.True(t, svc.Submit(e))
		}
		start := time.Now()
		for store.remaining() > 0 && time.Since(start) < 10*time.Minute {
			replayOnce(store.j, rig.repo, rig.limits, 200)
		}
		elapsed := time.Since(start)
		require.Zero(t, store.remaining())
		t.Logf("MEASURE drain-reserved store=%s rows=%d elapsed=%s rate=%.0f rows/s", store.name, reserved, elapsed, float64(reserved)/elapsed.Seconds())
	}
	require.Equal(t, int64(2*reserved), rig.count(t, `SELECT count(*) FROM usage_limit_reservations WHERE status = 'finalized'`))
	fmt.Fprintln(os.Stderr, "MEASURE done")
}
