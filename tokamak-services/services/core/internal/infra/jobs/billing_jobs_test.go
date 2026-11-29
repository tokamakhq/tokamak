package jobs

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// countStub is a ProtocolMismatchCounter whose value a test moves.
type countStub struct{ n int64 }

func (c *countStub) ProtocolMismatches() int64 { return c.n }

// TestReaperJob_ReportsProtocolMismatchesAsADelta pins the two properties that
// make this line worth having.
//
// A rising count means billing is answering outside ADR-0001, and every one of
// those answers was failed closed with its obligation still owed — a hold not
// released, or an alarm not raised. A peer whose codes have drifted does not heal
// itself, so an operator has to keep being told. But re-announcing a monotonic
// total every interval for the life of the process turns that into noise nobody
// reads, so the line reports the change since the previous sweep and goes quiet
// when the peer recovers.
func TestReaperJob_ReportsProtocolMismatchesAsADelta(t *testing.T) {
	var logged bytes.Buffer
	stub := &countStub{}
	job := NewBillingAdmissionReaperJob(nil, stub, 0, true, nil, zerolog.New(&logged))

	// Nothing wrong yet: silence.
	job.reportProtocolMismatches()
	require.Empty(t, logged.String(), "a healthy peer must produce no line at all")

	stub.n = 3
	job.reportProtocolMismatches()
	require.Contains(t, logged.String(), `"since_last_sweep":3`)
	require.Contains(t, logged.String(), `"total":3`)
	require.Contains(t, logged.String(), `"level":"error"`,
		"holds not being released is an error-level fact, not a counter")

	// Unchanged: the peer is no longer answering wrongly, so the line stops.
	logged.Reset()
	job.reportProtocolMismatches()
	require.Empty(t, logged.String(),
		"a single transient mismatch must not re-announce itself every interval forever")

	// Rising again: reported as the DELTA, with the total for context.
	stub.n = 5
	job.reportProtocolMismatches()
	require.Contains(t, logged.String(), `"since_last_sweep":2`)
	require.Contains(t, logged.String(), `"total":5`)
	require.Equal(t, 1, strings.Count(logged.String(), "\n"), "exactly one line")
}

// TestReaperJob_ToleratesNoCounter: the reaper runs in deployments where billing
// is DISABLED and there is no client to read, so a nil counter has to be a
// working configuration rather than a panic on the first tick.
func TestReaperJob_ToleratesNoCounter(t *testing.T) {
	var logged bytes.Buffer
	job := NewBillingAdmissionReaperJob(nil, nil, 0, true, nil, zerolog.New(&logged))
	job.reportProtocolMismatches()
	require.Empty(t, logged.String())

	// And a sweep with no reaper is a no-op rather than a nil dereference.
	job.sweep()
	require.Empty(t, logged.String())
}

// pendingStub is a PendingWorkCounter with a fixed answer.
type pendingStub struct {
	n   int64
	err error
}

func (p pendingStub) Pending(context.Context) (int64, error) { return p.n, p.err }

// TestPendingWorkDecision_RecoveryCannotBeDisabledWhileItIsOwed is the
// money-safety guard on the default-off flag.
//
// Disabling PRODUCTION is a legitimate operator choice. Disabling RECOVERY is
// not, and one flag governs both — so a deployment that once ran with billing on
// and restarts with the flag off would abandon every nonterminal attempt, and for
// the CREDIT_AUTHORIZED ones that means a hold nothing left running will release.
func TestPendingWorkDecision_RecoveryCannotBeDisabledWhileItIsOwed(t *testing.T) {
	log := zerolog.Nop()

	t.Run("an empty queue permits idling", func(t *testing.T) {
		require.False(t, pendingWorkDecision(pendingStub{n: 0}, log, "x"))
	})

	t.Run("outstanding work forces the loop on", func(t *testing.T) {
		require.True(t, pendingWorkDecision(pendingStub{n: 1}, log, "x"))
	})

	t.Run("a failed probe forces the loop on", func(t *testing.T) {
		require.True(t, pendingWorkDecision(pendingStub{err: errors.New("db down")}, log, "x"),
			"an unreadable queue is not evidence of an empty one")
	})

	t.Run("a negative count is a broken probe, not an empty queue", func(t *testing.T) {
		require.True(t, pendingWorkDecision(pendingStub{n: -1}, log, "x"))
	})

	t.Run("no probe available permits idling", func(t *testing.T) {
		require.False(t, pendingWorkDecision(nil, log, "x"))
	})
}

// TestAwaitWork_ReturnsImmediatelyWhenWorkExists covers the fast path: the
// watcher must not wait out a tick before starting a loop that is already owed.
func TestAwaitWork_ReturnsImmediatelyWhenWorkExists(t *testing.T) {
	stop := make(chan struct{})
	require.True(t, awaitWork(stop, pendingStub{n: 2}, zerolog.Nop(), "x"))
}

// TestAwaitWork_ShutdownBeatsPendingWork covers the cheap half: a watcher that
// already knows the process is stopping must not start a pass.
//
// It is NOT the shutdown guarantee — see
// TestStop_CancelsThePassContext for that. Any check-then-act leaves a window in
// which Stop() lands after the check and before run() begins its first sweep.
func TestAwaitWork_ShutdownBeatsPendingWork(t *testing.T) {
	stop := make(chan struct{})
	close(stop)
	require.False(t, awaitWork(stop, pendingStub{n: 5}, zerolog.Nop(), "x"),
		"a closed stop channel must win even when the probe finds work")
}

// TestStop_CancelsThePassContext is the shutdown guarantee.
//
// run() performs its first sweep or drain BEFORE it ever selects on the stop
// channel, and each pass uses its own 60s timeout. So a pass that wins the race
// to start after Stop() would hold shutdown open for a minute if its context were
// rooted at context.Background(). Rooting it at a context Stop() cancels closes
// the race instead of narrowing it: the pass sees an already-cancelled context
// whichever order the goroutines ran in.
func TestStop_CancelsThePassContext(t *testing.T) {
	t.Run("reaper", func(t *testing.T) {
		j := NewBillingAdmissionReaperJob(nil, nil, 0, true, nil, zerolog.Nop())
		require.NoError(t, j.jobContext().Err(), "a fresh job's context must be live")

		j.Stop()
		require.ErrorIs(t, j.jobContext().Err(), context.Canceled,
			"Stop must cancel the context every pass derives from")

		// A pass started after Stop gets an already-dead context.
		ctx, cancel := context.WithTimeout(j.jobContext(), time.Minute)
		defer cancel()
		require.ErrorIs(t, ctx.Err(), context.Canceled,
			"a pass beginning after Stop must abort at once, not run out its timeout")
	})

	t.Run("dispatcher", func(t *testing.T) {
		j := NewBillingLifecycleDispatcherJob(nil, 0, true, nil, zerolog.Nop())
		require.NoError(t, j.jobContext().Err())

		j.Stop()
		require.ErrorIs(t, j.jobContext().Err(), context.Canceled)
	})

	t.Run("a hand-built zero job does not panic", func(t *testing.T) {
		// Guards the nil-ctx fallback: existing tests construct jobs by hand.
		var reaper BillingAdmissionReaperJob
		require.NoError(t, reaper.jobContext().Err())
		var dispatcher BillingLifecycleDispatcherJob
		require.NoError(t, dispatcher.jobContext().Err())
	})
}

// TestAwaitWork_StopsOnShutdown pins that an idle watcher does not outlive the
// process — the goroutine must exit when Stop closes the channel, or a shutdown
// would hang on it.
func TestAwaitWork_StopsOnShutdown(t *testing.T) {
	stop := make(chan struct{})
	done := make(chan bool, 1)
	go func() { done <- awaitWork(stop, pendingStub{n: 0}, zerolog.Nop(), "x") }()

	close(stop)
	select {
	case got := <-done:
		require.False(t, got, "a watcher interrupted by shutdown must not start the loop")
	case <-time.After(5 * time.Second):
		t.Fatal("awaitWork did not return after stop was closed")
	}
}

// TestAwaitWork_NoProbeDoesNotSpin: with no way to detect work there is nothing
// to watch for, so the watcher must return rather than tick forever.
func TestAwaitWork_NoProbeDoesNotSpin(t *testing.T) {
	stop := make(chan struct{})
	done := make(chan bool, 1)
	go func() { done <- awaitWork(stop, nil, zerolog.Nop(), "x") }()

	select {
	case got := <-done:
		require.False(t, got)
	case <-time.After(5 * time.Second):
		t.Fatal("awaitWork with no probe should return at once")
	}
}

// TestStart_DisabledJobsDoNotLoopImmediately pins that the decision is wired
// into Start for both jobs, not merely available as a helper.
func TestStart_DisabledJobsDoNotLoopImmediately(t *testing.T) {
	var logged syncBuffer

	reaper := NewBillingAdmissionReaperJob(nil, nil, 0, false, pendingStub{n: 0}, zerolog.New(&logged))
	reaper.Start()
	dispatcher := NewBillingLifecycleDispatcherJob(nil, 0, false, pendingStub{n: 0}, zerolog.New(&logged))
	dispatcher.Start()

	// Give the watcher goroutines a moment to log their idle line.
	require.Eventually(t, func() bool {
		return strings.Count(logged.String(), "is idle") == 2
	}, 5*time.Second, 10*time.Millisecond, "both jobs should report idling, got: %s", logged.String())

	require.NotContains(t, logged.String(), "reaper started")
	require.NotContains(t, logged.String(), "dispatcher started")

	// Stop must stay safe on a job whose loop never started, and must release the
	// watcher goroutines.
	reaper.Stop()
	dispatcher.Stop()
}

// syncBuffer is a bytes.Buffer safe for the watcher goroutine to write while the
// test reads.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
