package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/authsync"
)

// captureLogger returns a logger writing JSON lines into buf so the test can
// assert on what an operator would actually see.
func captureLogger(buf *bytes.Buffer) zerolog.Logger {
	return zerolog.New(buf).Level(zerolog.DebugLevel)
}

func linesOf(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, ln := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(ln), &m); err != nil {
			t.Fatalf("log line is not JSON: %q (%v)", ln, err)
		}
		out = append(out, m)
	}
	return out
}

func stall(id uint) *authsync.StalledEvent {
	return &authsync.StalledEvent{
		ID:       id,
		Kind:     authsync.KindOrgUpsert,
		Attempts: 3,
		Err:      "auth sync unauthorized (401): check AUTH_SERVICE_TOKEN",
		Age:      90 * time.Second,
	}
}

// A newly stalled queue must be reported at once, with the numbers that
// separate a transient blip from an outage.
func TestReportStall_WarnsImmediatelyOnNewStall(t *testing.T) {
	var buf bytes.Buffer
	j := NewAuthSyncDispatcherJob(nil, time.Second, captureLogger(&buf))

	j.reportStall(stall(7))

	lines := linesOf(t, &buf)
	if len(lines) != 1 {
		t.Fatalf("got %d log lines, want 1: %s", len(lines), buf.String())
	}
	if lines[0]["level"] != "warn" {
		t.Errorf("level = %v, want warn", lines[0]["level"])
	}
	for _, k := range []string{"event_id", "kind", "attempts", "age", "last_error"} {
		if _, ok := lines[0][k]; !ok {
			t.Errorf("log line is missing %q: %v", k, lines[0])
		}
	}
}

// The loop ticks every few seconds; repeating the same warning every cycle
// would bury the signal. The same stall must stay quiet inside the window.
func TestReportStall_ThrottlesRepeatsOfTheSameStall(t *testing.T) {
	var buf bytes.Buffer
	j := NewAuthSyncDispatcherJob(nil, time.Second, captureLogger(&buf))

	for range 5 {
		j.reportStall(stall(7))
	}

	if n := len(linesOf(t, &buf)); n != 1 {
		t.Fatalf("got %d log lines for one persistent stall, want 1: %s", n, buf.String())
	}
}

// A stall that moves to a DIFFERENT event is new information — the previous
// head drained and the next one is now stuck — so it must not be throttled.
func TestReportStall_ReportsWhenTheStalledEventChanges(t *testing.T) {
	var buf bytes.Buffer
	j := NewAuthSyncDispatcherJob(nil, time.Second, captureLogger(&buf))

	j.reportStall(stall(7))
	j.reportStall(stall(8))

	if n := len(linesOf(t, &buf)); n != 2 {
		t.Fatalf("got %d log lines, want one per distinct stalled event: %s", n, buf.String())
	}
}

// Recovery must be stated, or an operator who saw the warning has no way to
// know from the log that it cleared.
func TestReportStall_LogsRecoveryOnceWhenTheQueueDrains(t *testing.T) {
	var buf bytes.Buffer
	j := NewAuthSyncDispatcherJob(nil, time.Second, captureLogger(&buf))

	j.reportStall(stall(7))
	buf.Reset()
	j.reportStall(nil)
	j.reportStall(nil)

	lines := linesOf(t, &buf)
	if len(lines) != 1 {
		t.Fatalf("got %d log lines, want exactly one recovery line: %s", len(lines), buf.String())
	}
	if lines[0]["level"] != "info" {
		t.Errorf("level = %v, want info", lines[0]["level"])
	}
	if !strings.Contains(lines[0]["message"].(string), "recovered") {
		t.Errorf("message = %v, want it to say the queue recovered", lines[0]["message"])
	}
}

// A queue that never stalled must stay silent — otherwise every healthy
// deployment logs a recovery it never needed.
func TestReportStall_SilentWhenNeverStalled(t *testing.T) {
	var buf bytes.Buffer
	j := NewAuthSyncDispatcherJob(nil, time.Second, captureLogger(&buf))

	j.reportStall(nil)

	if s := strings.TrimSpace(buf.String()); s != "" {
		t.Fatalf("expected no output, got %q", s)
	}
}

// --- end-to-end through dispatch(), the path the bots' finding lives on -----

// stuckOutbox holds one event that a failing sender can never deliver, and
// applies MarkRetry the way the real repository does (attempts + 1, and a
// next_attempt_at in the future) so cycle 2 breaks at a backed-off head.
type stuckOutbox struct {
	event           authsync.Event
	lockUnavailable bool
}

func (o *stuckOutbox) Enqueue(context.Context, authsync.EventKind, any) error { return nil }

func (o *stuckOutbox) ListPending(context.Context, int) ([]authsync.Event, error) {
	return []authsync.Event{o.event}, nil
}

func (o *stuckOutbox) MarkDispatched(context.Context, uint, string) error { return nil }

func (o *stuckOutbox) MarkRetry(_ context.Context, _ uint, lastErr string, next time.Time) error {
	o.event.Attempts++
	o.event.LastError = lastErr
	o.event.NextAttemptAt = next
	return nil
}

func (o *stuckOutbox) WithDispatchLock(ctx context.Context, fn func(context.Context) error) (bool, error) {
	if o.lockUnavailable {
		return false, nil
	}
	return true, fn(ctx)
}

type failingSender struct{ err error }

func (s failingSender) Send(context.Context, authsync.Event) error { return s.err }

func newStuckJob(buf *bytes.Buffer) (*AuthSyncDispatcherJob, *stuckOutbox) {
	outbox := &stuckOutbox{event: authsync.Event{
		ID:            1,
		Kind:          authsync.KindOrgUpsert,
		NextAttemptAt: time.Now().Add(-time.Second), // due now
		CreatedAt:     time.Now().Add(-2 * time.Minute),
	}}
	sender := failingSender{err: errors.New("auth sync unauthorized (401): check AUTH_SERVICE_TOKEN")}
	d := authsync.NewDispatcher(outbox, sender)
	return NewAuthSyncDispatcherJob(d, time.Second, captureLogger(buf)), outbox
}

func countMessages(t *testing.T, buf *bytes.Buffer, substr string) int {
	t.Helper()
	n := 0
	for _, l := range linesOf(t, buf) {
		if msg, ok := l["message"].(string); ok && strings.Contains(msg, substr) {
			n++
		}
	}
	return n
}

// The headline regression: a permanently stuck queue driven across several
// ticks spanning its backoff window must warn once and NEVER claim recovery.
// Before the fix, ticks that broke at the backed-off head returned a nil
// Stalled and flapped WARN -> false "recovered" -> WARN for the whole outage.
func TestDispatch_StuckQueueNeverLogsRecovery(t *testing.T) {
	var buf bytes.Buffer
	j, _ := newStuckJob(&buf)

	// Cycle 1 attempts the send and fails; cycles 2-4 break at the backed-off
	// head without attempting anything.
	for range 4 {
		j.dispatch()
	}

	if n := countMessages(t, &buf, "recovered"); n != 0 {
		t.Errorf("logged %d false recovery lines during a sustained stall: %s", n, buf.String())
	}
	if n := countMessages(t, &buf, "stalled"); n != 1 {
		t.Errorf("logged %d stall warnings across the backoff window, want exactly 1: %s", n, buf.String())
	}
}

// A replica that loses the dispatch-lock race attempted nothing, so it must
// not interpret its zero result as the queue having drained.
func TestDispatch_LostLockRaceDoesNotLogRecovery(t *testing.T) {
	var buf bytes.Buffer
	j, outbox := newStuckJob(&buf)

	j.dispatch() // observes and warns about the stall
	if n := countMessages(t, &buf, "stalled"); n != 1 {
		t.Fatalf("setup: want one stall warning, got %d: %s", n, buf.String())
	}
	buf.Reset()

	outbox.lockUnavailable = true
	j.dispatch()
	j.dispatch()

	if n := countMessages(t, &buf, "recovered"); n != 0 {
		t.Errorf("a lost lock race logged %d recovery lines: %s", n, buf.String())
	}
}

// Recovery must still be reported when the queue genuinely drains, or the
// warning has no closing bracket.
func TestDispatch_RealRecoveryIsStillLogged(t *testing.T) {
	var buf bytes.Buffer
	j, outbox := newStuckJob(&buf)

	j.dispatch()
	buf.Reset()

	// The event delivers: an empty pending list is what a drained queue looks
	// like to the dispatcher.
	outbox.event = authsync.Event{}
	drained := &emptyOutbox{}
	j.dispatcher = authsync.NewDispatcher(drained, failingSender{err: nil})
	j.dispatch()

	if n := countMessages(t, &buf, "recovered"); n != 1 {
		t.Errorf("logged %d recovery lines after a real drain, want 1: %s", n, buf.String())
	}
}

type emptyOutbox struct{}

func (emptyOutbox) Enqueue(context.Context, authsync.EventKind, any) error { return nil }
func (emptyOutbox) ListPending(context.Context, int) ([]authsync.Event, error) {
	return nil, nil
}
func (emptyOutbox) MarkDispatched(context.Context, uint, string) error { return nil }
func (emptyOutbox) MarkRetry(context.Context, uint, string, time.Time) error {
	return nil
}
func (emptyOutbox) WithDispatchLock(ctx context.Context, fn func(context.Context) error) (bool, error) {
	return true, fn(ctx)
}
