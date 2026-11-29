package usagejournal

// PostgreSQL tests for the shared usage journal driven by
// the real usagetracking replay, the real token_usage writer and the real
// usage-limit finalizer. Opt-in, serial and database-local: the DSN must name
// the disposable tokamak_perf531_tests database, the actual database is
// verified before AutoMigrate or any mutation, every test runs in a random
// schema dropped on cleanup, every id is synthetic and no role is created. Run
// them only with TOKAMAK_TEST_ALLOW_PIPELINE_FIXTURES=1.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
	"tokamak/core/internal/infra/database/repository/usagelimitsrepo"
	"tokamak/core/internal/infra/database/transaction"
)

const (
	pgJournalDatabase      = "tokamak_perf531_tests"
	pgJournalUser     uint = 920451
	pgJournalOrg      uint = 910451
)

type pgJournalRig struct {
	db     *gorm.DB
	dsn    string
	limits *usagelimits.Service
	repo   tokenusage.Repository
}

func pgJournalOK(t testing.TB, err error, operation string) {
	t.Helper()
	if err != nil {
		// Do not render DSNs or SQL parameters.
		t.Fatalf("%s failed: error_type=%T error=%s", operation, err, strings.ReplaceAll(err.Error(), os.Getenv("TOKAMAK_CORE_TEST_DB_DSN"), "<dsn>"))
	}
}

func newPGJournalRig(t testing.TB) *pgJournalRig {
	t.Helper()
	if os.Getenv("TOKAMAK_TEST_ALLOW_PIPELINE_FIXTURES") != "1" {
		t.Skip("set TOKAMAK_TEST_ALLOW_PIPELINE_FIXTURES=1 for the disposable usage-journal fixture")
	}
	u, err := url.Parse(os.Getenv("TOKAMAK_CORE_TEST_DB_DSN"))
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Path != "/"+pgJournalDatabase {
		t.Fatal("usage-journal fixtures require a PostgreSQL URL targeting tokamak_perf531_tests")
	}
	raw := make([]byte, 6)
	_, err = rand.Read(raw)
	pgJournalOK(t, err, "generate isolated schema suffix")
	schema := "p5_journal_" + hex.EncodeToString(raw)
	query := u.Query()
	query.Set("search_path", schema)
	query.Set("lock_timeout", "5000")
	query.Set("statement_timeout", "60000")
	u.RawQuery = query.Encode()
	db, err := database.Connect(database.Config{DatabaseURL: u.String(), MaxIdle: 4, MaxOpen: 16, LogLevel: gormlogger.Silent})
	pgJournalOK(t, err, "connect usage-journal fixture")
	connection, err := db.DB()
	pgJournalOK(t, err, "get usage-journal fixture connection")
	t.Cleanup(func() { _ = connection.Close() })
	var actual string
	pgJournalOK(t, db.Raw("SELECT current_database()").Scan(&actual).Error, "verify fixture database")
	if actual != pgJournalDatabase {
		t.Fatal("usage-journal fixture database identity mismatch; no mutations performed")
	}
	t.Cleanup(func() {
		pgJournalOK(t, db.Exec(fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schema)).Error, "drop isolated usage-journal schema")
	})
	pgJournalOK(t, database.AutoMigrate(db, schema), "migrate isolated usage-journal schema")
	pgJournalOK(t, db.Exec(`INSERT INTO organizations(id, public_id, name, slug) VALUES (?, 'org_p5_journal', 'Synthetic Journal', 'p5-journal')`, pgJournalOrg).Error, "seed organization")
	pgJournalOK(t, db.Exec(`INSERT INTO users(id, issuer, subject, email, name) VALUES (?, 'synthetic', 'p5-journal', 'p5-journal@example.invalid', 'Synthetic Journal')`, pgJournalUser).Error, "seed user")
	txdb := transaction.NewDatabase(db)
	limits := usagelimits.NewService(usagelimitsrepo.NewRepository(txdb))
	user := pgJournalUser
	ceiling := int64(1_000_000)
	_, err = limits.CreatePolicy(context.Background(), &usagelimits.Policy{ScopeKind: usagelimits.ScopeUser, ScopeID: &user,
		WindowKind: usagelimits.WindowCalendarMonth, LimitRequests: &ceiling, Enabled: true, EnforcementMode: usagelimits.EnforcementBlock})
	pgJournalOK(t, err, "seed usage-limit policy")
	return &pgJournalRig{db: db, dsn: u.String(), limits: limits, repo: tokenusagerepo.NewTokenUsageGormRepository(db)}
}

func (r *pgJournalRig) journal(t testing.TB, owner string, cfg DBConfig, fallback *Journal) *DB {
	t.Helper()
	cfg.Owner = owner
	return NewDB(r.db, fallback, cfg, zerolog.Nop())
}

// reserve admits one request against the seeded policy and returns its group.
func (r *pgJournalRig) reserve(t testing.TB) string {
	t.Helper()
	res, err := r.limits.CheckAndReserve(context.Background(), usagelimits.CheckRequest{
		Subject: usagelimits.Subject{UserID: pgJournalUser}, Amount: usagelimits.Amount{Requests: 1, TotalTokens: 10}})
	pgJournalOK(t, err, "reserve")
	require.NotNil(t, res.ReservationGroupID)
	return *res.ReservationGroupID
}

func pgEvent(group string, cost string, tokens int) usagetracking.UsageEvent {
	org := pgJournalOrg
	e := usagetracking.UsageEvent{
		UserID: pgJournalUser, OrganizationID: &org, OrganizationResolved: true,
		Model: "journal-test", Provider: "synthetic", Source: "proxy",
		ExecutionID: usagetracking.NewExecutionID(), RecordTokenUsage: true,
		InputTokens: tokens - tokens/3, OutputTokens: tokens / 3, TotalTokens: tokens,
		CostUSD: decimal.RequireFromString(cost), HasExplicitCost: true,
		CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	if group != "" {
		g := group
		e.UsageLimitReservationGroupID = &g
	}
	return e
}

// hookRepo wraps the real token_usage writer. before fails a call without
// writing; after fails it AFTER the rows were written inside the journal's
// transaction (a crash before commit).
type hookRepo struct {
	tokenusage.Repository
	mu     sync.Mutex
	calls  int
	before func(rows []*tokenusage.TokenUsage) error
	after  func(rows []*tokenusage.TokenUsage) error
}

func (r *hookRepo) CreateBatchWithRollups(ctx context.Context, rows []*tokenusage.TokenUsage) (int64, error) {
	r.mu.Lock()
	r.calls++
	before, after := r.before, r.after
	r.mu.Unlock()
	if before != nil {
		if err := before(rows); err != nil {
			return 0, err
		}
	}
	n, err := r.Repository.CreateBatchWithRollups(ctx, rows)
	if err == nil && after != nil {
		if err := after(rows); err != nil {
			return 0, err
		}
	}
	return n, err
}

func (r *hookRepo) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// countingFinalizer counts finalizations per group around the real one.
type countingFinalizer struct {
	inner usagetracking.UsageLimitFinalizer
	mu    sync.Mutex
	calls map[string]int
	fail  func(group string) error
}

func newCountingFinalizer(inner usagetracking.UsageLimitFinalizer) *countingFinalizer {
	return &countingFinalizer{inner: inner, calls: map[string]int{}}
}

func (f *countingFinalizer) FinalizeReservationGroup(ctx context.Context, group string, actual usagelimits.Amount) error {
	f.mu.Lock()
	f.calls[group]++
	fail := f.fail
	f.mu.Unlock()
	if fail != nil {
		if err := fail(group); err != nil {
			return err
		}
	}
	return f.inner.FinalizeReservationGroup(ctx, group, actual)
}

func (f *countingFinalizer) count(group string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[group]
}

// intake submits through a service so events are normalized exactly as in
// production before Put.
func intake(t testing.TB, j usagetracking.JournalIntake, events ...usagetracking.UsageEvent) {
	t.Helper()
	svc := usagetracking.NewService(nil, nil, nil, zerolog.Nop())
	svc.ConfigureJournal(j)
	for _, e := range events {
		require.True(t, svc.Submit(e), "intake refused")
	}
}

// replayOnce runs exactly one durable replay tick: Start replays immediately,
// Stop waits for it.
func replayOnce(j usagetracking.JournalIntake, repo tokenusage.Repository, finalizer usagetracking.UsageLimitFinalizer, batch int) {
	svc := usagetracking.NewService(tokenusage.NewService(repo), finalizer, nil, zerolog.New(os.Stderr))
	svc.ConfigureJournal(j)
	svc.ConfigureWriter(usagetracking.WriterConfig{BatchSize: batch, FlushInterval: time.Hour})
	svc.Start()
	svc.Stop()
}

func (r *pgJournalRig) count(t testing.TB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	pgJournalOK(t, r.db.Raw(query, args...).Scan(&n).Error, "count")
	return n
}

func (r *pgJournalRig) str(t testing.TB, query string, args ...any) string {
	t.Helper()
	var s string
	pgJournalOK(t, r.db.Raw(query, args...).Scan(&s).Error, "read")
	return s
}

func execIDs(events ...usagetracking.UsageEvent) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.ExecutionID.String()
	}
	return out
}

func (r *pgJournalRig) usageRows(t testing.TB, events ...usagetracking.UsageEvent) int64 {
	t.Helper()
	ids := execIDs(events...)
	return r.count(t, `SELECT count(*) FROM token_usage WHERE execution_id::text IN ?`, ids)
}

func TestPGJournalReplayPersistsExactValuesAndAcknowledgesAtomically(t *testing.T) {
	rig := newPGJournalRig(t)
	j := rig.journal(t, "replica-a", DBConfig{}, nil)
	group := rig.reserve(t)
	priced := pgEvent(group, "0.000123456789", 123456789)
	plain := pgEvent("", "12.345678901234", 42)
	intake(t, j, priced, plain)
	require.Equal(t, int64(2), rig.count(t, `SELECT count(*) FROM usage_journal_entries`))
	// The payload keeps money as an exact decimal string.
	require.Equal(t, "0.000123456789", rig.str(t, `SELECT payload->>'CostUSD' FROM usage_journal_entries WHERE entry_key = ?`, priced.ExecutionID.String()))

	finalizer := newCountingFinalizer(rig.limits)
	replayOnce(j, rig.repo, finalizer, 50)

	require.Zero(t, rig.count(t, `SELECT count(*) FROM usage_journal_entries`), "acknowledged in the persisting transactions")
	require.Equal(t, int64(2), rig.usageRows(t, priced, plain))
	require.Equal(t, "0.000123456789", rig.str(t, `SELECT estimated_cost_usd::text FROM token_usage WHERE execution_id = ?`, priced.ExecutionID.String()))
	require.Equal(t, "12.345678901234", rig.str(t, `SELECT estimated_cost_usd::text FROM token_usage WHERE execution_id = ?`, plain.ExecutionID.String()))
	require.Equal(t, int64(123456789), rig.count(t, `SELECT total_tokens FROM token_usage WHERE execution_id = ?`, priced.ExecutionID.String()))
	require.Equal(t, int64(123456789-41152263), rig.count(t, `SELECT prompt_tokens FROM token_usage WHERE execution_id = ?`, priced.ExecutionID.String()))
	require.Equal(t, 1, finalizer.count(group))
	require.Equal(t, "finalized", rig.str(t, `SELECT status FROM usage_limit_reservations WHERE group_id = ?`, group))
	require.Equal(t, "0.000123456789", rig.str(t, `SELECT actual_cost_usd::text FROM usage_limit_reservations WHERE group_id = ?`, group))
	require.Equal(t, int64(123456789), rig.count(t, `SELECT actual_total_tokens FROM usage_limit_reservations WHERE group_id = ?`, group))
}

func TestPGJournalCrashBeforePersistCommitLeavesTheEntryIntact(t *testing.T) {
	rig := newPGJournalRig(t)
	j := rig.journal(t, "replica-a", DBConfig{BackoffBase: time.Millisecond}, nil)
	group := rig.reserve(t)
	event := pgEvent(group, "0.25", 10)
	intake(t, j, event)
	// The rows are written inside the journal transaction, then the process
	// "dies" before commit (every attempt of the ladder).
	crashing := &hookRepo{Repository: rig.repo, after: func([]*tokenusage.TokenUsage) error { return errors.New("process killed before commit") }}
	finalizer := newCountingFinalizer(rig.limits)
	replayOnce(j, crashing, finalizer, 10)

	require.Zero(t, rig.usageRows(t, event), "the usage write rolled back with the journal transaction")
	require.Zero(t, finalizer.count(group))
	require.Equal(t, "reserved", rig.str(t, `SELECT status FROM usage_limit_reservations WHERE group_id = ?`, group))
	require.Equal(t, int64(1), rig.count(t, `SELECT attempts FROM usage_journal_entries`))
	require.Equal(t, int64(0), rig.count(t, `SELECT count(*) FROM usage_journal_entries WHERE lease_owner IS NOT NULL OR persisted_at IS NOT NULL`))

	time.Sleep(20 * time.Millisecond) // past the 2ms backoff
	replayOnce(j, rig.repo, finalizer, 10)
	require.Equal(t, int64(1), rig.usageRows(t, event))
	require.Equal(t, 1, finalizer.count(group))
	require.Zero(t, rig.count(t, `SELECT count(*) FROM usage_journal_entries`))
}

func TestPGJournalCrashAfterPersistBeforeSettleSettlesOnceOnTakeover(t *testing.T) {
	rig := newPGJournalRig(t)
	dying := rig.journal(t, "replica-dying", DBConfig{Lease: 300 * time.Millisecond}, nil)
	group := rig.reserve(t)
	event := pgEvent(group, "0.000000000007", 77)
	intake(t, dying, event)

	// Replica A claims and commits the persist step, then dies before Settle.
	lease, entries, err := dying.Claim(context.Background(), 10)
	pgJournalOK(t, err, "claim")
	require.Len(t, entries, 1)
	usageSvc := tokenusage.NewService(rig.repo)
	pgJournalOK(t, dying.Persist(context.Background(), lease, entries, func(ctx context.Context, held []usagetracking.ClaimedEntry) ([]usagetracking.ClaimedEntry, error) {
		e := held[0].Event
		org := int64(pgJournalOrg)
		exec := e.ExecutionID.String()
		_, err := usageSvc.RecordUsageBatch(ctx, []*tokenusage.TokenUsage{{
			UserID: fmt.Sprintf("%d", e.UserID), OrganizationID: &org, Model: e.Model, Provider: e.Provider, Source: e.Source,
			PromptTokens: e.InputTokens, CompletionTokens: e.OutputTokens, TotalTokens: e.TotalTokens,
			EstimatedCostUSD: e.CostUSD, ExecutionID: &exec, CreatedAt: e.CreatedAt,
		}})
		return held, err
	}), "persist")
	require.Equal(t, int64(1), rig.usageRows(t, event))
	require.Equal(t, int64(1), rig.count(t, `SELECT count(*) FROM usage_journal_entries WHERE persisted_at IS NOT NULL AND lease_owner = ?`, lease))

	// Before the lease expires nobody else may take it.
	b := rig.journal(t, "replica-b", DBConfig{}, nil)
	_, early, err := b.Claim(context.Background(), 10)
	pgJournalOK(t, err, "early claim")
	require.Empty(t, early, "an unexpired lease is not taken over")

	time.Sleep(400 * time.Millisecond)
	writes := &hookRepo{Repository: rig.repo}
	finalizer := newCountingFinalizer(rig.limits)
	replayOnce(b, writes, finalizer, 10)
	require.Zero(t, writes.callCount(), "a persisted entry is never written again")
	require.Equal(t, 1, finalizer.count(group))
	require.Equal(t, "0.000000000007", rig.str(t, `SELECT actual_cost_usd::text FROM usage_limit_reservations WHERE group_id = ?`, group))
	require.Equal(t, int64(1), rig.usageRows(t, event))
	require.Zero(t, rig.count(t, `SELECT count(*) FROM usage_journal_entries`))

	// The dead replica's late Settle finds nothing it holds.
	held, err := dying.Settle(context.Background(), lease, entries[0].ID, func(context.Context) error {
		t.Fatal("a fenced lease must not settle")
		return nil
	})
	pgJournalOK(t, err, "late settle")
	require.False(t, held)
}

func TestPGJournalTwoReplicasNeverProcessAnEntryTwice(t *testing.T) {
	rig := newPGJournalRig(t)
	a := rig.journal(t, "replica-a", DBConfig{}, nil)
	b := rig.journal(t, "replica-b", DBConfig{}, nil)
	const n = 300
	events := make([]usagetracking.UsageEvent, 0, n)
	var groups []string
	for i := range n {
		group := ""
		if i%3 == 0 {
			group = rig.reserve(t)
			groups = append(groups, group)
		}
		events = append(events, pgEvent(group, "0.000001000001", 11))
	}
	intake(t, a, events[:n/2]...)
	intake(t, b, events[n/2:]...)

	writesA, writesB := &hookRepo{Repository: rig.repo}, &hookRepo{Repository: rig.repo}
	finalizer := newCountingFinalizer(rig.limits)
	var rowsSeen sync.Map
	dup := make(chan string, n)
	track := func(rows []*tokenusage.TokenUsage) error {
		for _, row := range rows {
			if _, loaded := rowsSeen.LoadOrStore(*row.ExecutionID, true); loaded {
				dup <- *row.ExecutionID
			}
		}
		return nil
	}
	writesA.before, writesB.before = track, track
	var wg sync.WaitGroup
	for _, side := range []struct {
		j    *DB
		repo *hookRepo
	}{{a, writesA}, {b, writesB}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			deadline := time.Now().Add(time.Minute)
			for time.Now().Before(deadline) {
				replayOnce(side.j, side.repo, finalizer, 20)
				if rig.count(t, `SELECT count(*) FROM usage_journal_entries`) == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()
	close(dup)
	for id := range dup {
		t.Errorf("execution %s was written by two claims", id)
	}
	require.Zero(t, rig.count(t, `SELECT count(*) FROM usage_journal_entries`))
	require.Equal(t, int64(n), rig.usageRows(t, events...))
	for _, g := range groups {
		require.Equal(t, 1, finalizer.count(g), "group %s finalized more than once", g)
	}
	require.Positive(t, writesA.callCount(), "replica a took part")
	require.Positive(t, writesB.callCount(), "replica b took part")
	require.Equal(t, int64(len(groups)), rig.count(t, `SELECT used_requests FROM usage_limit_windows`))
}

func TestPGJournalExpiredLeaseIsTakenOverAndTheOldOwnerIsFenced(t *testing.T) {
	rig := newPGJournalRig(t)
	stalled := rig.journal(t, "replica-stalled", DBConfig{Lease: 200 * time.Millisecond}, nil)
	group := rig.reserve(t)
	events := []usagetracking.UsageEvent{pgEvent(group, "0.1", 5), pgEvent("", "0.2", 6)}
	intake(t, stalled, events...)
	lease, entries, err := stalled.Claim(context.Background(), 10)
	pgJournalOK(t, err, "claim")
	require.Len(t, entries, 2)

	time.Sleep(300 * time.Millisecond)
	successor := rig.journal(t, "replica-successor", DBConfig{}, nil)
	newLease, taken, err := successor.Claim(context.Background(), 10)
	pgJournalOK(t, err, "take over")
	require.Len(t, taken, 2, "an expired lease is claimable")

	// The stalled replica wakes up while the successor holds the entries: it
	// must neither write, settle, fail nor release them.
	called := false
	pgJournalOK(t, stalled.Persist(context.Background(), lease, entries, func(context.Context, []usagetracking.ClaimedEntry) ([]usagetracking.ClaimedEntry, error) {
		called = true
		return nil, nil
	}), "late persist")
	require.False(t, called, "a taken-over lease must not write")
	held, err := stalled.Settle(context.Background(), lease, entries[0].ID, func(context.Context) error {
		called = true
		return nil
	})
	pgJournalOK(t, err, "late settle")
	require.False(t, held)
	require.False(t, called, "a taken-over lease must not settle")
	pgJournalOK(t, stalled.Fail(context.Background(), lease, []string{entries[0].ID}, errors.New("late"), true), "late fail")
	pgJournalOK(t, stalled.Release(context.Background(), lease, []string{entries[1].ID}), "late release")
	require.Equal(t, int64(2), rig.count(t, `SELECT count(*) FROM usage_journal_entries WHERE lease_owner = ? AND attempts = 0 AND dead_lettered_at IS NULL`, newLease),
		"the successor's lease is untouched")
	require.Zero(t, rig.usageRows(t, events...))

	pgJournalOK(t, successor.Release(context.Background(), newLease, []string{taken[0].ID, taken[1].ID}), "release")
	finalizer := newCountingFinalizer(rig.limits)
	replayOnce(successor, rig.repo, finalizer, 10)
	require.Equal(t, int64(2), rig.usageRows(t, events...))
	require.Equal(t, 1, finalizer.count(group))
	require.Zero(t, rig.count(t, `SELECT count(*) FROM usage_journal_entries`))
}

func TestPGJournalDuplicateExecutionIDIsOneEntryAndOneRow(t *testing.T) {
	rig := newPGJournalRig(t)
	j := rig.journal(t, "replica-a", DBConfig{}, nil)
	event := pgEvent("", "0.5", 9)
	intake(t, j, event, event)
	require.Equal(t, int64(1), rig.count(t, `SELECT count(*) FROM usage_journal_entries`))
	// Redelivered after its first copy was already persisted and deleted.
	replayOnce(j, rig.repo, nil, 10)
	intake(t, j, event)
	replayOnce(j, rig.repo, nil, 10)
	require.Equal(t, int64(1), rig.usageRows(t, event), "token_usage deduplicates the execution id")
	require.Zero(t, rig.count(t, `SELECT count(*) FROM usage_journal_entries`))

	// Reservation-only events (no usage row, no execution id) get distinct keys.
	group := rig.reserve(t)
	skipped := pgEvent(group, "0", 0)
	skipped.RecordTokenUsage, skipped.ExecutionID = false, nil
	intake(t, j, skipped)
	require.Equal(t, int64(1), rig.count(t, `SELECT count(*) FROM usage_journal_entries`))
	finalizer := newCountingFinalizer(rig.limits)
	replayOnce(j, rig.repo, finalizer, 10)
	require.Equal(t, 1, finalizer.count(group))
	require.Zero(t, rig.count(t, `SELECT count(*) FROM usage_journal_entries`))
}

func TestPGJournalOutageFallsBackToFileAndDrainsIntoTheTable(t *testing.T) {
	rig := newPGJournalRig(t)
	dir := t.TempDir()
	fallback, err := New(dir)
	pgJournalOK(t, err, "file fallback")

	t.Run("insert timeout", func(t *testing.T) {
		j := rig.journal(t, "replica-a", DBConfig{PutTimeout: 300 * time.Millisecond}, fallback)
		// Hold the table so the insert cannot finish within PutTimeout.
		tx := rig.db.Begin()
		pgJournalOK(t, tx.Exec(`LOCK TABLE usage_journal_entries IN ACCESS EXCLUSIVE MODE`).Error, "lock journal")
		event := pgEvent("", "0.75", 12)
		start := time.Now()
		intake(t, j, event)
		elapsed := time.Since(start)
		pgJournalOK(t, tx.Rollback().Error, "unlock journal")
		require.Less(t, elapsed, 3*time.Second, "intake waits at most PutTimeout before the fallback")
		depth, err := fallback.Depth()
		pgJournalOK(t, err, "depth")
		require.Equal(t, 1, depth, "parked in the file fallback")
		require.Zero(t, rig.count(t, `SELECT count(*) FROM usage_journal_entries`))

		replayOnce(j, rig.repo, nil, 10) // drains, then persists
		depth, _ = fallback.Depth()
		require.Zero(t, depth)
		require.Equal(t, int64(1), rig.usageRows(t, event))
		require.Zero(t, rig.count(t, `SELECT count(*) FROM usage_journal_entries`))
	})

	t.Run("database unreachable", func(t *testing.T) {
		dead, err := database.Connect(database.Config{DatabaseURL: rig.dsn, MaxIdle: 1, MaxOpen: 1, LogLevel: gormlogger.Silent})
		pgJournalOK(t, err, "connect")
		sqlDB, _ := dead.DB()
		_ = sqlDB.Close()
		down := NewDB(dead, fallback, DBConfig{Owner: "replica-down"}, zerolog.Nop())
		event := pgEvent(rig.reserve(t), "0.000000000001", 3)
		intake(t, down, event)
		depth, _ := fallback.Depth()
		require.Equal(t, 1, depth)

		// Recovery on another replica (or the same one after restart): DrainAll
		// at startup, twice to prove the move is idempotent.
		up := rig.journal(t, "replica-up", DBConfig{}, fallback)
		moved, err := up.DrainAll(context.Background())
		pgJournalOK(t, err, "drain")
		require.Equal(t, 1, moved)
		moved, err = up.DrainAll(context.Background())
		pgJournalOK(t, err, "drain again")
		require.Zero(t, moved)
		require.Equal(t, int64(1), rig.count(t, `SELECT count(*) FROM usage_journal_entries WHERE entry_key = ?`, event.ExecutionID.String()))
		finalizer := newCountingFinalizer(rig.limits)
		replayOnce(up, rig.repo, finalizer, 10)
		require.Equal(t, int64(1), rig.usageRows(t, event))
		require.Equal(t, 1, finalizer.count(*event.UsageLimitReservationGroupID))
	})

	t.Run("no fallback refuses intake", func(t *testing.T) {
		dead, err := database.Connect(database.Config{DatabaseURL: rig.dsn, MaxIdle: 1, MaxOpen: 1, LogLevel: gormlogger.Silent})
		pgJournalOK(t, err, "connect")
		sqlDB, _ := dead.DB()
		_ = sqlDB.Close()
		svc := usagetracking.NewService(nil, nil, nil, zerolog.Nop())
		svc.ConfigureJournal(NewDB(dead, nil, DBConfig{}, zerolog.Nop()))
		require.False(t, svc.Submit(pgEvent("", "1", 1)), "the caller keeps ownership when nothing is durable")
	})
}

func TestPGJournalPoisonIsIsolatedBackedOffAndDeadLettered(t *testing.T) {
	rig := newPGJournalRig(t)
	j := rig.journal(t, "replica-a", DBConfig{BackoffBase: 5 * time.Second, MaxAttempts: 3}, nil)
	events := make([]usagetracking.UsageEvent, 9)
	for i := range events {
		events[i] = pgEvent("", "0.01", 4)
	}
	poison := events[4].ExecutionID.String()
	intake(t, j, events...)
	repo := &hookRepo{Repository: rig.repo, before: func(rows []*tokenusage.TokenUsage) error {
		for _, row := range rows {
			if row.ExecutionID != nil && *row.ExecutionID == poison {
				return errors.New("synthetic poison \x00 refused – ünïcode")
			}
		}
		return nil
	}}
	replayOnce(j, repo, nil, 50)
	require.Equal(t, int64(8), rig.usageRows(t, append(events[:4:4], events[5:]...)...), "the poison does not hold back its page")
	require.Equal(t, int64(1), rig.count(t, `SELECT count(*) FROM usage_journal_entries`))
	require.Equal(t, int64(1), rig.count(t, `SELECT attempts FROM usage_journal_entries`))
	require.Equal(t, int64(1), rig.count(t, `SELECT count(*) FROM usage_journal_entries WHERE next_attempt_at > clock_timestamp() AND lease_owner IS NULL AND dead_lettered_at IS NULL`), "backed off on the database clock")
	lastErr := rig.str(t, `SELECT last_error FROM usage_journal_entries`)
	require.Contains(t, lastErr, "synthetic poison")
	require.NotContains(t, lastErr, "\x00")

	// Not due yet: a tick neither claims nor counts it.
	calls := repo.callCount()
	replayOnce(j, repo, nil, 50)
	require.Equal(t, calls, repo.callCount())

	for attempt := int64(2); attempt <= 3; attempt++ {
		require.NoError(t, rig.db.Exec(`UPDATE usage_journal_entries SET next_attempt_at = clock_timestamp()`).Error)
		calls = repo.callCount()
		replayOnce(j, repo, nil, 50)
		require.Equal(t, calls+1, repo.callCount(), "a retried entry gets one attempt per tick, alone")
		require.Equal(t, attempt, rig.count(t, `SELECT attempts FROM usage_journal_entries`))
	}
	require.Equal(t, int64(1), rig.count(t, `SELECT count(*) FROM usage_journal_entries WHERE dead_lettered_at IS NOT NULL`), "dead-lettered at the cap, retained")
	backlog, err := j.Backlog(context.Background())
	pgJournalOK(t, err, "backlog")
	require.Equal(t, usagetracking.JournalBacklog{Pending: 0, DeadLettered: 1}, backlog)
	require.NoError(t, rig.db.Exec(`UPDATE usage_journal_entries SET next_attempt_at = clock_timestamp() - interval '1 day'`).Error)
	_, claimed, err := j.Claim(context.Background(), 10)
	pgJournalOK(t, err, "claim")
	require.Empty(t, claimed, "a dead-lettered entry is never claimed")

	// The operator requeue documented in usage-metering.md.
	require.NoError(t, rig.db.Exec(`UPDATE usage_journal_entries SET dead_lettered_at = NULL, attempts = 0, next_attempt_at = now() WHERE dead_lettered_at IS NOT NULL`).Error)
	replayOnce(j, rig.repo, nil, 50)
	require.Equal(t, int64(9), rig.usageRows(t, events...))
}

func TestPGJournalClaimOrderIsDueFirstThenFIFO(t *testing.T) {
	rig := newPGJournalRig(t)
	j := rig.journal(t, "replica-a", DBConfig{BackoffBase: time.Hour}, nil)
	var events []usagetracking.UsageEvent
	for range 3 {
		e := pgEvent("", "0.01", 4)
		events = append(events, e)
		intake(t, j, e)
	}
	lease, first, err := j.Claim(context.Background(), 1)
	pgJournalOK(t, err, "claim first")
	require.Len(t, first, 1)
	require.Equal(t, events[0].ExecutionID, first[0].Event.ExecutionID, "oldest first")
	pgJournalOK(t, j.Fail(context.Background(), lease, []string{first[0].ID}, errors.New("transient"), false), "fail")

	lease2, rest, err := j.Claim(context.Background(), 10)
	pgJournalOK(t, err, "claim rest")
	require.Len(t, rest, 2, "a backed-off entry does not block fresh ones")
	require.Equal(t, events[1].ExecutionID, rest[0].Event.ExecutionID)
	require.Equal(t, events[2].ExecutionID, rest[1].Event.ExecutionID)
	pgJournalOK(t, j.Release(context.Background(), lease2, []string{rest[0].ID, rest[1].ID}), "release")

	// Once due again it is the oldest due entry and comes first.
	require.NoError(t, rig.db.Exec(`UPDATE usage_journal_entries SET next_attempt_at = created_at WHERE id = ?`, first[0].ID).Error)
	late := pgEvent("", "0.01", 4)
	intake(t, j, late)
	_, page, err := j.Claim(context.Background(), 10)
	pgJournalOK(t, err, "claim page")
	require.Len(t, page, 4)
	require.Equal(t, events[0].ExecutionID, page[0].Event.ExecutionID)
	require.Equal(t, 1, page[0].Attempts)
	require.Equal(t, late.ExecutionID, page[3].Event.ExecutionID)
}

func TestPGJournalClientTelemetryNeverEntersUsage(t *testing.T) {
	rig := newPGJournalRig(t)
	fallback, err := New(t.TempDir())
	pgJournalOK(t, err, "file fallback")
	j := rig.journal(t, "replica-a", DBConfig{}, fallback)
	otlp := pgEvent("", "1", 5)
	otlp.Source = usagetracking.SourceOTLP
	require.ErrorIs(t, j.Put(otlp), usagetracking.ErrClientTelemetryNotUsage)
	require.Zero(t, rig.count(t, `SELECT count(*) FROM usage_journal_entries`))

	// A legacy file journal may still hold OTLP records: drained dead-lettered.
	pgJournalOK(t, fallback.Put(otlp), "legacy file entry")
	replayOnce(j, rig.repo, nil, 10)
	require.Zero(t, rig.usageRows(t, otlp))
	require.Equal(t, int64(1), rig.count(t, `SELECT count(*) FROM usage_journal_entries WHERE dead_lettered_at IS NOT NULL AND last_error LIKE 'client telemetry%'`))
	replayOnce(j, rig.repo, nil, 10)
	require.Zero(t, rig.usageRows(t, otlp))
}

func TestPGJournalLastErrorIsBoundedAndBacklogUsesDatabaseClock(t *testing.T) {
	rig := newPGJournalRig(t)
	j := rig.journal(t, "replica-a", DBConfig{}, nil)
	intake(t, j, pgEvent("", "0.01", 4))
	require.NoError(t, rig.db.Exec(`UPDATE usage_journal_entries SET created_at = clock_timestamp() - interval '90 seconds'`).Error)
	backlog, err := j.Backlog(context.Background())
	pgJournalOK(t, err, "backlog")
	require.Equal(t, 1, backlog.Pending)
	require.InDelta(t, 90, backlog.OldestAge.Seconds(), 5)

	lease, entries, err := j.Claim(context.Background(), 1)
	pgJournalOK(t, err, "claim")
	huge := errors.New(strings.Repeat("é", 2000) + "\x00" + string([]byte{0xff, 0xfe}))
	pgJournalOK(t, j.Fail(context.Background(), lease, []string{entries[0].ID}, huge, false), "fail with a huge error")
	require.LessOrEqual(t, rig.count(t, `SELECT octet_length(last_error) FROM usage_journal_entries`), int64(maxLastError))
}

func TestPGJournalRefusesInvalidIDsAndReportsReadiness(t *testing.T) {
	rig := newPGJournalRig(t)
	j := rig.journal(t, "replica-a", DBConfig{}, nil)
	pgJournalOK(t, j.Ready(context.Background()), "ready")
	pgJournalOK(t, rig.db.Exec(`ALTER TABLE usage_journal_entries RENAME TO usage_journal_entries_moved`).Error, "hide table")
	require.ErrorContains(t, j.Ready(context.Background()), "core schema migrations")
	pgJournalOK(t, rig.db.Exec(`ALTER TABLE usage_journal_entries_moved RENAME TO usage_journal_entries`).Error, "restore table")
	require.Error(t, j.Release(context.Background(), "x", []string{"1; DROP TABLE token_usage"}))
	_, err := j.Settle(context.Background(), "x", "-1", func(context.Context) error { return nil })
	require.Error(t, err)
}
