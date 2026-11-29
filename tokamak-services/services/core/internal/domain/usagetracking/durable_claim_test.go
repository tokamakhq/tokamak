package usagetracking

// Failure-path tests for the shared (claim) journal replay in durable_claim.go,
// against an in-memory ClaimJournal that models the database store's contract:
// Persist and Settle are all-or-nothing, only entries the lease still holds are
// processed, Fail counts an attempt and dead-letters on final or at the cap,
// Release never counts one. The PostgreSQL store itself is exercised in
// infra/usagejournal/db_pg_test.go.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"tokamak/core/internal/domain/tokenusage"
)

type claimRow struct {
	event     UsageEvent
	attempts  int
	persisted bool
	lease     string
	dead      bool
	lastErr   string
	due       time.Time
}

type claimFake struct {
	mu        sync.Mutex
	seq       int
	leases    int
	rows      map[int]*claimRow
	cap       int
	released  int
	persists  int
	beforeTx  func(lease string) // runs before Persist locks (e.g. a takeover)
	persistFn func(held []ClaimedEntry)
}

func newClaimFake() *claimFake { return &claimFake{rows: map[int]*claimRow{}, cap: 3} }

func (f *claimFake) Put(e UsageEvent) error {
	if isClientTelemetry(e) {
		return ErrClientTelemetryNotUsage
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	f.rows[f.seq] = &claimRow{event: e, due: time.Now()}
	return nil
}

func (f *claimFake) Claim(_ context.Context, limit int) (string, []ClaimedEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leases++
	lease := fmt.Sprintf("lease-%d", f.leases)
	ids := make([]int, 0, len(f.rows))
	for id := range f.rows {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	var out []ClaimedEntry
	for _, id := range ids {
		r := f.rows[id]
		if len(out) == limit || r.dead || r.lease != "" || r.due.After(time.Now()) {
			continue
		}
		r.lease = lease
		out = append(out, ClaimedEntry{ID: strconv.Itoa(id), Event: r.event, Attempts: r.attempts, Persisted: r.persisted})
	}
	return lease, out, nil
}

func (f *claimFake) held(lease string, ids []string) []int {
	var out []int
	for _, s := range ids {
		id, _ := strconv.Atoi(s)
		if r, ok := f.rows[id]; ok && r.lease == lease {
			out = append(out, id)
		}
	}
	return out
}

func (f *claimFake) Persist(ctx context.Context, lease string, entries []ClaimedEntry,
	write func(context.Context, []ClaimedEntry) ([]ClaimedEntry, error)) error {
	if f.beforeTx != nil {
		f.beforeTx(lease)
	}
	f.mu.Lock()
	f.persists++
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	heldIDs := map[string]bool{}
	for _, id := range f.held(lease, ids) {
		heldIDs[strconv.Itoa(id)] = true
	}
	f.mu.Unlock()
	var held []ClaimedEntry
	for _, e := range entries {
		if heldIDs[e.ID] {
			held = append(held, e)
		}
	}
	if len(held) == 0 {
		return nil
	}
	if f.persistFn != nil {
		f.persistFn(held)
	}
	settle, err := write(ctx, held)
	if err != nil {
		return err // rolled back: nothing changes
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	keep := map[string]UsageEvent{}
	for _, e := range settle {
		keep[e.ID] = e.Event
	}
	for _, e := range held {
		id, _ := strconv.Atoi(e.ID)
		if ev, ok := keep[e.ID]; ok {
			f.rows[id].persisted = true
			f.rows[id].event = ev
		} else {
			delete(f.rows, id)
		}
	}
	return nil
}

func (f *claimFake) Settle(ctx context.Context, lease, id string, settle func(context.Context) error) (bool, error) {
	f.mu.Lock()
	h := f.held(lease, []string{id})
	f.mu.Unlock()
	if len(h) == 0 {
		return false, nil
	}
	if err := settle(ctx); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.rows, h[0])
	return true, nil
}

func (f *claimFake) Fail(_ context.Context, lease string, ids []string, cause error, final bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range f.held(lease, ids) {
		r := f.rows[id]
		r.attempts++
		r.lease = ""
		r.lastErr = cause.Error()
		r.due = time.Now().Add(time.Hour)
		r.dead = final || r.attempts >= f.cap
	}
	return nil
}

func (f *claimFake) Release(_ context.Context, lease string, ids []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range f.held(lease, ids) {
		f.rows[id].lease = ""
		f.released++
	}
	return nil
}

func (f *claimFake) Drain(context.Context, int) (int, error) { return 0, nil }

func (f *claimFake) Backlog(context.Context) (JournalBacklog, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b JournalBacklog
	for _, r := range f.rows {
		if r.dead {
			b.DeadLettered++
		} else {
			b.Pending++
		}
	}
	return b, nil
}

// makeDue lets a backed-off entry be claimed again.
func (f *claimFake) makeDue() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.rows {
		r.due = time.Time{}
	}
}

func (f *claimFake) row(t *testing.T, id int) claimRow {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rows[id]
	require.True(t, ok, "entry %d is gone", id)
	return *r
}

func (f *claimFake) size() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.rows)
}

type claimRig struct {
	journal   *claimFake
	repo      *p5Repo
	finalizer *p5Finalizer
	trace     *p5Trace
	writer    *batchWriter
}

func newClaimRig(t *testing.T) *claimRig {
	t.Helper()
	p5FastRetries(t)
	trace := &p5Trace{}
	rig := &claimRig{journal: newClaimFake(), repo: newP5Repo(trace), finalizer: newP5Finalizer(trace), trace: trace}
	svc := NewService(tokenusage.NewService(rig.repo), rig.finalizer, nil, zerolog.Nop())
	svc.ConfigureJournal(rig.journal)
	rig.writer = newBatchWriter(svc, WriterConfig{BatchSize: 50})
	return rig
}

func (r *claimRig) put(t *testing.T, events ...UsageEvent) {
	t.Helper()
	for _, e := range events {
		require.NoError(t, r.journal.Put(e))
	}
}

func TestClaimReplayPersistsSettlesAndAcknowledgesInOneStep(t *testing.T) {
	rig := newClaimRig(t)
	rig.put(t, p5Event("m", "g0", "0.000123456789"), p5Event("m", "", "0.5"))
	rig.writer.replay()
	require.Equal(t, []string{"persist:2", "finalize:g0"}, rig.trace.snapshot())
	require.Zero(t, rig.journal.size(), "persisted and settled entries are deleted")
	require.True(t, decimal.RequireFromString("0.000123456789").Equal(rig.finalizer.amounts["g0"].CostUSD),
		"the settled amount is the exact decimal cost")
	require.Equal(t, int64(15), rig.finalizer.amounts["g0"].TotalTokens)
	require.Equal(t, 2, rig.repo.rowCount())
}

func TestClaimReplayPoisonIsBisectedCountedAndRetriedAlone(t *testing.T) {
	rig := newClaimRig(t)
	for i := range 8 {
		model := "ok"
		if i == 5 {
			model = "poison"
		}
		rig.put(t, p5Event(model, "", "0.01"))
	}
	rig.repo.hook = func(_ int, rows []*tokenusage.TokenUsage) (bool, error) {
		for _, row := range rows {
			if row.Model == "poison" {
				return false, errors.New("synthetic poison")
			}
		}
		return true, nil
	}
	rig.writer.replay()
	require.Equal(t, 7, rig.repo.rowCount(), "the poison does not block its page")
	require.Equal(t, 1, rig.journal.size())
	poison := rig.journal.row(t, 6)
	require.Equal(t, 1, poison.attempts, "only the isolated entry counts an attempt")
	require.False(t, poison.dead)
	require.Contains(t, poison.lastErr, "synthetic poison")

	// Due again: tried alone, once, with no retry ladder, until the cap.
	for attempt := 2; attempt <= 3; attempt++ {
		rig.journal.makeDue()
		before := rig.repo.calls
		rig.writer.replay()
		require.Equal(t, before+1, rig.repo.calls, "a retried entry gets one attempt per tick")
		require.Equal(t, attempt, rig.journal.row(t, 6).attempts)
	}
	require.True(t, rig.journal.row(t, 6).dead, "dead-lettered at the cap and retained")
	rig.journal.makeDue()
	before := rig.repo.calls
	rig.writer.replay()
	require.Equal(t, before, rig.repo.calls, "a dead-lettered entry is never claimed")
}

func TestClaimReplayDeadlineIsNotAnAttempt(t *testing.T) {
	rig := newClaimRig(t)
	rig.put(t, p5Event("m", "g1", "0.01"), p5Event("m", "", "0.01"))
	rig.repo.block = true
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	rig.writer.replayClaimedPage(ctx, rig.journal)
	require.Less(t, time.Since(start), 5*time.Second, "the shared deadline bounds the page")
	for _, id := range []int{1, 2} {
		r := rig.journal.row(t, id)
		require.Zero(t, r.attempts, "a deadline is not evidence against an entry")
		require.Empty(t, r.lease, "unfinished entries are released for any replica")
	}
	require.Equal(t, 2, rig.journal.released)
}

func TestClaimReplaySettleFailureKeepsPersistedEntryWithoutRewriting(t *testing.T) {
	rig := newClaimRig(t)
	rig.put(t, p5Event("m", "g2", "0.000000000123"))
	rig.finalizer.fail = func(_ string, call int) error {
		if call <= 3 { // the whole ladder of the first tick
			return errors.New("limits store unavailable")
		}
		return nil
	}
	rig.writer.replay()
	require.Equal(t, 1, rig.repo.rowCount())
	r := rig.journal.row(t, 1)
	require.True(t, r.persisted, "the row committed with the persisted mark")
	require.Equal(t, 1, r.attempts)
	require.True(t, decimal.RequireFromString("0.000000000123").Equal(r.event.CostUSD))

	rig.journal.makeDue()
	calls := rig.repo.calls
	rig.writer.replay()
	require.Equal(t, calls, rig.repo.calls, "a persisted entry is only settled, never written again")
	require.Equal(t, 1, rig.finalizer.effects["g2"])
	require.Zero(t, rig.journal.size())
}

func TestClaimReplayLostLeaseIsNotProcessed(t *testing.T) {
	rig := newClaimRig(t)
	rig.put(t, p5Event("m", "g3", "0.01"))
	// Another replica takes the entry over between this claim and its commit.
	rig.journal.beforeTx = func(string) {
		rig.journal.mu.Lock()
		rig.journal.rows[1].lease = "other-replica"
		rig.journal.mu.Unlock()
	}
	rig.writer.replay()
	require.Zero(t, rig.repo.calls, "no write for an entry this lease no longer holds")
	require.Zero(t, rig.finalizer.calls["g3"], "and no finalization")
	r := rig.journal.row(t, 1)
	require.Equal(t, "other-replica", r.lease, "release never touches another lease")
	require.Zero(t, r.attempts)
}

func TestClaimReplayIdentityConflictDeadLettersImmediately(t *testing.T) {
	rig := newClaimRig(t)
	rig.put(t, p5Event("m", "", "0.01"))
	rig.repo.hook = func(int, []*tokenusage.TokenUsage) (bool, error) {
		return false, errors.New(`ERROR: usage_identity_conflict (SQLSTATE 23505)`)
	}
	rig.writer.replay()
	require.Equal(t, 1, rig.repo.calls, "a conflict skips the retry ladder")
	r := rig.journal.row(t, 1)
	require.True(t, r.dead)
	require.Equal(t, 1, r.attempts)
}

func TestClaimReplayClientTelemetryIsRetainedNeverMetered(t *testing.T) {
	rig := newClaimRig(t)
	otlp := p5Event("m", "g4", "1")
	otlp.Source = SourceOTLP
	require.ErrorIs(t, rig.journal.Put(otlp), ErrClientTelemetryNotUsage)
	// An entry that bypassed intake (operator insert or a legacy drain).
	rig.journal.mu.Lock()
	rig.journal.rows[99] = &claimRow{event: otlp}
	rig.journal.mu.Unlock()
	rig.writer.replay()
	require.Zero(t, rig.repo.calls)
	require.Zero(t, rig.finalizer.calls["g4"])
	require.True(t, rig.journal.row(t, 99).dead)
}

func TestClaimReplayFreshBeforeRetriedAndBatchedTogether(t *testing.T) {
	rig := newClaimRig(t)
	for range 4 {
		rig.put(t, p5Event("m", "", "0.01"))
	}
	rig.journal.mu.Lock()
	rig.journal.rows[1].attempts = 1 // failed before
	rig.journal.mu.Unlock()
	rig.writer.replay()
	require.Equal(t, []int{3, 1}, rig.repo.sizes, "fresh entries share one batch; a retried entry goes alone")
	require.Zero(t, rig.journal.size())
}

func TestClaimReplaySharedDeadlineBoundsManyPoisons(t *testing.T) {
	rig := newClaimRig(t)
	for range 40 {
		rig.put(t, p5Event("poison", "", "0.01"))
	}
	rig.repo.hook = func(int, []*tokenusage.TokenUsage) (bool, error) {
		time.Sleep(5 * time.Millisecond)
		return false, errors.New("synthetic poison")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	rig.writer.replayClaimedPage(ctx, rig.journal)
	require.Less(t, time.Since(start), time.Second)
	rig.journal.mu.Lock()
	defer rig.journal.mu.Unlock()
	for id, r := range rig.journal.rows {
		require.Empty(t, r.lease, "entry %d left leased after the deadline", id)
	}
}

type intakeOnly struct{}

func (intakeOnly) Put(UsageEvent) error { return nil }

func TestConfigureJournalRefusesAnIntakeWithoutReplay(t *testing.T) {
	svc := NewService(nil, nil, nil, zerolog.Nop())
	require.PanicsWithError(t, errJournalIntakeUnsupported.Error(), func() { svc.ConfigureJournal(intakeOnly{}) })
	require.NotPanics(t, func() { svc.ConfigureJournal(newClaimFake()) })
	require.True(t, strings.Contains(errJournalIntakeUnsupported.Error(), "ClaimJournal"))
}
