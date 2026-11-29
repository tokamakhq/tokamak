package usagereportrepo

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/usagereport"
)

const p5ReportLease = 10 * time.Minute

// p5ReportMaxAttempts is the service's generation cap (maxGenerateAttempts).
const p5ReportMaxAttempts = 5

// Many workers claim at once: exactly one wins each due report, and with
// several due reports every one is claimed by exactly one worker.
func TestP5ReportClaimSingleWinner(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 1, 7, 0, 0, 0, time.UTC)
	only := f.queue(t, p5ReportOrgOne, p5ReportSep, false, usagereport.TriggerManual, t0)

	claimAll := func(workers int, now time.Time) []*usagereport.Report {
		start := make(chan struct{})
		var wg sync.WaitGroup
		out := make([]*usagereport.Report, workers)
		errs := make([]error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				out[i], errs[i] = f.repo.Claim(ctx, now, now.Add(p5ReportLease).Add(time.Duration(i)*time.Microsecond), p5ReportMaxAttempts)
			}(i)
		}
		close(start)
		wg.Wait()
		for _, err := range errs {
			p5ReportOK(t, err, "concurrent claim")
		}
		return out
	}

	var winners []*usagereport.Report
	for _, r := range claimAll(8, t0) {
		if r != nil {
			winners = append(winners, r)
		}
	}
	require.Len(t, winners, 1, "one due report has exactly one owner")
	require.Equal(t, only.ID, winners[0].ID)
	row := f.row(t, only.ID)
	require.Equal(t, "running", row.State)
	require.True(t, row.LeaseUntil.Equal(*winners[0].LeaseUntil), "the stored lease is the winner's token")

	// Six more due reports, six concurrent workers, repeated until drained:
	// every report is claimed once and only once.
	due := map[string]bool{}
	for i := 0; i < 6; i++ {
		r := f.queue(t, p5ReportOrgTwo, usagereport.Month{Year: 2026, Month: time.Month(i + 1)}, false, usagereport.TriggerManual,
			t0.Add(time.Duration(i+1)*time.Second))
		due[r.ID] = true
	}
	seen := map[string]int{}
	for round := 0; round < 10 && len(seen) < len(due); round++ {
		for _, r := range claimAll(6, t0.Add(time.Minute)) {
			if r != nil {
				seen[r.ID]++
			}
		}
	}
	require.Len(t, seen, len(due))
	for id, n := range seen {
		require.True(t, due[id], "only due reports are claimed")
		require.Equal(t, 1, n, "report %s claimed %d times", id, n)
	}
}

// Claim order is oldest first, and a live lease is never claimed again.
func TestP5ReportClaimOrderAndLiveLease(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 1, 7, 0, 0, 0, time.UTC)
	newer := f.queue(t, p5ReportOrgOne, p5ReportSep, false, usagereport.TriggerManual, t0.Add(time.Second))
	older := f.queue(t, p5ReportOrgTwo, p5ReportSep, false, usagereport.TriggerManual, t0)

	first, err := f.repo.Claim(ctx, t0, t0.Add(p5ReportLease), p5ReportMaxAttempts)
	p5ReportOK(t, err, "claim")
	require.Equal(t, older.ID, first.ID)
	second, err := f.repo.Claim(ctx, t0, t0.Add(p5ReportLease), p5ReportMaxAttempts)
	p5ReportOK(t, err, "claim")
	require.Equal(t, newer.ID, second.ID)
	none, err := f.repo.Claim(ctx, t0.Add(p5ReportLease-time.Second), t0.Add(2*p5ReportLease), p5ReportMaxAttempts)
	p5ReportOK(t, err, "claim")
	require.Nil(t, none, "both leases are live")
}

// Lease expiry and takeover: the lease is reclaimable only strictly after it
// ends; the takeover keeps the first start time and writes a new token; the
// expired worker can neither finish nor fail the row, before or after the new
// owner completes it; and completing twice is a no-op.
func TestP5ReportLeaseExpiryTakeoverAndFence(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 1, 7, 0, 0, 0, time.UTC)
	r := f.queue(t, p5ReportOrgOne, p5ReportSep, false, usagereport.TriggerManual, t0)

	leaseA := t0.Add(p5ReportLease)
	a, err := f.repo.Claim(ctx, t0, leaseA, p5ReportMaxAttempts)
	p5ReportOK(t, err, "worker A claims")
	require.Equal(t, r.ID, a.ID)

	none, err := f.repo.Claim(ctx, leaseA, leaseA.Add(p5ReportLease), p5ReportMaxAttempts)
	p5ReportOK(t, err, "claim at the lease end")
	require.Nil(t, none, "a lease is live up to and including lease_until")

	takeoverAt := leaseA.Add(time.Microsecond)
	leaseB := takeoverAt.Add(p5ReportLease)
	b, err := f.repo.Claim(ctx, takeoverAt, leaseB, p5ReportMaxAttempts)
	p5ReportOK(t, err, "worker B takes over")
	require.NotNil(t, b, "an expired lease is reclaimable")
	require.Equal(t, r.ID, b.ID)
	require.True(t, b.StartedAt.Equal(t0), "takeover keeps the first start time")
	require.True(t, b.LeaseUntil.Equal(leaseB))

	ok, err := f.repo.Finish(ctx, r.ID, leaseA, []byte(`{"schema_version":1,"by":"A"}`), false, takeoverAt)
	p5ReportOK(t, err, "stale finish")
	require.False(t, ok, "the expired worker is fenced out")
	p5ReportOK(t, f.repo.Fail(ctx, r.ID, leaseA, "stale failure", takeoverAt), "stale fail")
	row := f.row(t, r.ID)
	require.Equal(t, "running", row.State, "a stale Fail cannot fail the new owner's run")
	require.Nil(t, row.Error)
	require.True(t, row.LeaseUntil.Equal(leaseB))

	doneAt := takeoverAt.Add(time.Minute)
	ok, err = f.repo.Finish(ctx, r.ID, leaseB, []byte(`{"schema_version":1,"by":"B"}`), false, doneAt)
	p5ReportOK(t, err, "owner finish")
	require.True(t, ok)

	ok, err = f.repo.Finish(ctx, r.ID, leaseA, []byte(`{"schema_version":1,"by":"A"}`), true, doneAt.Add(time.Minute))
	p5ReportOK(t, err, "stale finish after done")
	require.False(t, ok, "a stale worker cannot overwrite the newer owner's result")
	ok, err = f.repo.Finish(ctx, r.ID, leaseB, []byte(`{"schema_version":1,"by":"B-again"}`), true, doneAt.Add(time.Minute))
	p5ReportOK(t, err, "repeat finish")
	require.False(t, ok, "finishing twice is a no-op")
	p5ReportOK(t, f.repo.Fail(ctx, r.ID, leaseB, "late failure", doneAt.Add(time.Minute)), "fail after done")

	row = f.row(t, r.ID)
	require.Equal(t, "done", row.State)
	require.JSONEq(t, `{"schema_version":1,"by":"B"}`, string(row.Snapshot))
	require.False(t, row.Partial)
	require.Nil(t, row.Error)
	require.Nil(t, row.LeaseUntil)
	require.True(t, row.FinishedAt.Equal(doneAt))

	again, err := f.repo.Claim(ctx, doneAt.Add(24*time.Hour), doneAt.Add(25*time.Hour), p5ReportMaxAttempts)
	p5ReportOK(t, err, "claim after done")
	require.Nil(t, again, "a done report is never claimed again")
}

// The fence is the lease token, not wall-clock validity: a worker whose lease
// expired but was not taken over still completes its own run.
func TestP5ReportExpiredButUncontestedWorkerCompletes(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 1, 7, 0, 0, 0, time.UTC)
	r := f.queue(t, p5ReportOrgOne, p5ReportSep, false, usagereport.TriggerManual, t0)
	lease := t0.Add(p5ReportLease)
	_, err := f.repo.Claim(ctx, t0, lease, p5ReportMaxAttempts)
	p5ReportOK(t, err, "claim")
	ok, err := f.repo.Finish(ctx, r.ID, lease, []byte(`{"schema_version":1}`), false, lease.Add(time.Hour))
	p5ReportOK(t, err, "late finish")
	require.True(t, ok)
}

// Generation is capped: every claim counts one attempt (the worker that
// dies mid-build included), so a report whose worker keeps dying is reclaimed
// p5ReportMaxAttempts times and the next claim fails it instead of leasing it.
// The abandoning claim clears the lease, so the last holder's late Finish or
// Fail is fenced out, the one-per-month slot frees like any failure, and the
// report is never claimed again.
func TestP5ReportReclaimIsCappedAtMaxAttempts(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 1, 7, 0, 0, 0, time.UTC)
	r := f.queue(t, p5ReportOrgOne, p5ReportSep, false, usagereport.TriggerManual, t0)
	now := t0
	var lastLease time.Time
	for i := 1; i <= p5ReportMaxAttempts; i++ {
		lastLease = now.Add(p5ReportLease)
		got, err := f.repo.Claim(ctx, now, lastLease, p5ReportMaxAttempts)
		p5ReportOK(t, err, "reclaim")
		require.NotNil(t, got, "attempt %d", i)
		require.Equal(t, r.ID, got.ID)
		require.Equal(t, usagereport.StateRunning, got.State)
		require.Equal(t, i, got.GenerateAttempts, "the claim counts the attempt")
		now = now.Add(p5ReportLease + time.Second) // the worker died; its lease runs out
	}
	dup := r
	dup.ID = uuid.NewString()
	require.ErrorIs(t, f.repo.Create(ctx, dup), usagereport.ErrExists, "a running full month still blocks another")

	abandoned, err := f.repo.Claim(ctx, now, now.Add(p5ReportLease), p5ReportMaxAttempts)
	p5ReportOK(t, err, "claim past the cap")
	require.NotNil(t, abandoned, "the claim returns the report it abandoned")
	require.Equal(t, usagereport.StateFailed, abandoned.State)
	require.Equal(t, p5ReportMaxAttempts, abandoned.GenerateAttempts, "abandoning is not another attempt")
	require.Equal(t, AbandonedError(p5ReportMaxAttempts), abandoned.Error)

	row := f.row(t, r.ID)
	require.Equal(t, "failed", row.State)
	require.Nil(t, row.LeaseUntil)
	require.True(t, row.FinishedAt.Equal(now))
	require.True(t, row.StartedAt.Equal(t0), "started_at stays the first attempt")
	require.Nil(t, row.Snapshot)

	// The last holder wakes up after all: its lease is gone, so it records nothing.
	ok, err := f.repo.Finish(ctx, r.ID, lastLease, []byte(`{"schema_version":1}`), false, now.Add(time.Second))
	p5ReportOK(t, err, "late finish of the last holder")
	require.False(t, ok, "an abandoned report is not finished by a stale lease")
	p5ReportOK(t, f.repo.Fail(ctx, r.ID, lastLease, "late", now.Add(time.Second)), "late fail of the last holder")
	require.Equal(t, AbandonedError(p5ReportMaxAttempts), *f.row(t, r.ID).Error, "a stale Fail does not overwrite it")

	again, err := f.repo.Claim(ctx, now.Add(time.Hour), now.Add(time.Hour+p5ReportLease), p5ReportMaxAttempts)
	p5ReportOK(t, err, "claim after abandonment")
	require.Nil(t, again, "an abandoned report is never claimed again")
	p5ReportOK(t, f.repo.Create(ctx, dup), "a new full-month report after the abandonment")
}

// The cap does not cost a live worker anything: a report claimed once and
// finished never comes near it, and the counter of a queued report starts at
// zero whatever the cap.
func TestP5ReportAttemptCapIsPerReport(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 1, 7, 0, 0, 0, time.UTC)
	r := f.queue(t, p5ReportOrgOne, p5ReportSep, false, usagereport.TriggerManual, t0)
	require.Equal(t, 0, f.row(t, r.ID).GenerateAttempts)
	got, err := f.repo.Claim(ctx, t0, t0.Add(p5ReportLease), 1)
	p5ReportOK(t, err, "claim with a cap of one")
	require.Equal(t, usagereport.StateRunning, got.State)
	ok, err := f.repo.Finish(ctx, r.ID, t0.Add(p5ReportLease), []byte(`{"schema_version":1}`), false, t0.Add(time.Minute))
	p5ReportOK(t, err, "finish")
	require.True(t, ok)
	row := f.row(t, r.ID)
	require.Equal(t, "done", row.State)
	require.Equal(t, 1, row.GenerateAttempts)
}

// A scheduled report abandoned at the cap keeps its month's schedule slot:
// the schedule does not queue the month again, exactly as for a
// build failure.
func TestP5ReportAbandonedScheduledReportKeepsItsSlot(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	now := p5ReportSettled.Add(time.Hour)
	r := f.queue(t, p5ReportOrgOne, p5ReportSep, false, usagereport.TriggerSchedule, now)
	for i := 0; i < p5ReportMaxAttempts; i++ {
		_, err := f.repo.Claim(ctx, now, now.Add(p5ReportLease), p5ReportMaxAttempts)
		p5ReportOK(t, err, "reclaim")
		now = now.Add(p5ReportLease + time.Second)
	}
	got, err := f.repo.Claim(ctx, now, now.Add(p5ReportLease), p5ReportMaxAttempts)
	p5ReportOK(t, err, "abandon")
	require.Equal(t, usagereport.StateFailed, got.State)
	require.Equal(t, int64(1), f.count(t, `SELECT count(*) FROM org_usage_reports WHERE id = ? AND schedule_month = period_month`, r.ID))
	ids, err := f.repo.ScheduleCandidates(ctx, p5ReportSep, 100)
	p5ReportOK(t, err, "schedule candidates")
	require.NotContains(t, ids, p5ReportOrgOne, "the abandoned month is not rescheduled")
	again := r
	again.ID = uuid.NewString()
	require.ErrorIs(t, f.repo.Create(ctx, again), usagereport.ErrExists, "the slot still refuses a second scheduled report")
}

// A build failure is terminal: the row is failed with the message, its lease
// cleared, it is never claimed again, it no longer blocks a new full-month
// request, and the stored message is bounded.
func TestP5ReportFailIsTerminalAndUnblocks(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 1, 7, 0, 0, 0, time.UTC)
	r := f.queue(t, p5ReportOrgOne, p5ReportSep, false, usagereport.TriggerManual, t0)
	lease := t0.Add(p5ReportLease)
	_, err := f.repo.Claim(ctx, t0, lease, p5ReportMaxAttempts)
	p5ReportOK(t, err, "claim")
	dup := r
	dup.ID = uuid.NewString()
	require.ErrorIs(t, f.repo.Create(ctx, dup), usagereport.ErrExists, "a running full month blocks another")

	p5ReportOK(t, f.repo.Fail(ctx, r.ID, lease, strings.Repeat("x", 5000), t0.Add(time.Minute)), "fail")
	row := f.row(t, r.ID)
	require.Equal(t, "failed", row.State)
	require.Len(t, *row.Error, 2000, "the stored error is bounded")
	require.Nil(t, row.LeaseUntil)
	require.True(t, row.FinishedAt.Equal(t0.Add(time.Minute)))

	again, err := f.repo.Claim(ctx, t0.Add(time.Hour), t0.Add(time.Hour+p5ReportLease), p5ReportMaxAttempts)
	p5ReportOK(t, err, "claim after fail")
	require.Nil(t, again, "a failed report is not retried")
	latest, err := f.repo.LatestComplete(ctx, p5ReportOrgOne, p5ReportSep)
	p5ReportOK(t, err, "latest complete")
	require.Nil(t, latest, "a failed report does not count as the month's report")
	p5ReportOK(t, f.repo.Create(ctx, dup), "a new full-month report after a failure")
}

// Fail truncates the message to 2000 BYTES; a multi-byte character straddling
// the cut leaves invalid UTF-8, which PostgreSQL refuses, so the failure is
// not recorded and the row stays leased until it is reclaimed and rebuilt.
func TestP5ReportFailTruncatesOnRuneBoundary(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	t0 := time.Date(2026, 10, 1, 7, 0, 0, 0, time.UTC)
	r := f.queue(t, p5ReportOrgOne, p5ReportSep, false, usagereport.TriggerManual, t0)
	lease := t0.Add(p5ReportLease)
	_, err := f.repo.Claim(ctx, t0, lease, p5ReportMaxAttempts)
	p5ReportOK(t, err, "claim")
	msg := strings.Repeat("a", 1999) + "é" + strings.Repeat("b", 100) // byte 2000 splits "é"
	if err := f.repo.Fail(ctx, r.ID, lease, msg, t0.Add(time.Minute)); err != nil {
		t.Errorf("DEFECT: Repository.Fail cut a %d-byte message inside a UTF-8 rune and PostgreSQL refused it (error_type=%T); "+
			"the report stays 'running' until its lease expires and is rebuilt", len(msg), err)
		return
	}
	row := f.row(t, r.ID)
	require.Equal(t, "failed", row.State)
}

// MarkNotified has the same byte-cut on notify_error; with many owners and
// admins the joined per-recipient SMTP errors easily exceed 2000 bytes.
// Invalid UTF-8 and NUL bytes from a transport are made storable too.
func TestP5ReportMarkNotifiedTruncatesOnRuneBoundary(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 1, 7, 0, 0, 0, time.UTC)
	id := f.doneReport(t, p5ReportOrgOne, p5ReportSep, usagereport.TriggerSchedule, "done", now.Add(-time.Hour), 0, nil)
	lease := now.Add(p5ReportLease)
	claim, err := f.repo.ClaimNotification(ctx, id, now.Add(-7*24*time.Hour), now, lease, 5)
	p5ReportOK(t, err, "claim announcement")
	require.NotNil(t, claim)
	msg := strings.Repeat("a", 1999) + "ü" + strings.Repeat("b", 100)
	ok, err := f.repo.MarkNotified(ctx, id, lease, nil, msg, nil)
	if err != nil {
		t.Errorf("DEFECT: Repository.MarkNotified cut a %d-byte message inside a UTF-8 rune and PostgreSQL refused it (error_type=%T); "+
			"NotifyOnce returns the error and the attempt is not counted", len(msg), err)
		return
	}
	require.True(t, ok)
	row := f.row(t, id)
	require.Equal(t, 1, row.NotifyAttempts)
	require.Len(t, *row.NotifyError, 1999, "cut before the straddling rune")

	claim, err = f.repo.ClaimNotification(ctx, id, now.Add(-7*24*time.Hour), now, lease.Add(time.Second), 5)
	p5ReportOK(t, err, "claim announcement again")
	require.NotNil(t, claim)
	ok, err = f.repo.MarkNotified(ctx, id, lease.Add(time.Second), nil, "bad \xff byte and \x00 nul", nil)
	p5ReportOK(t, err, "mark with invalid UTF-8 and NUL")
	require.True(t, ok)
	require.Equal(t, "bad \uFFFD byte and \uFFFD nul", *f.row(t, id).NotifyError)
}

// Re-running a finished month is idempotent per request: a plain request is
// refused while a full report exists, regenerate adds a new row and keeps the
// old one, the newest becomes LatestComplete, and partial (month-to-date)
// reports are never deduplicated and never count as the month's report.
func TestP5ReportIdempotentRerunAndRegenerate(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	now := p5ReportSettled.Add(time.Hour)
	svc := f.service(nil, nil, p5ReportAt(now))

	first, err := svc.Request(ctx, p5ReportOrgOne, p5ReportSep, false, nil, usagereport.TriggerManual)
	p5ReportOK(t, err, "request")
	for svc.RunOnce(ctx) {
	}
	require.False(t, svc.RunOnce(ctx), "nothing left to run")
	_, err = svc.Request(ctx, p5ReportOrgOne, p5ReportSep, false, nil, usagereport.TriggerManual)
	require.ErrorIs(t, err, usagereport.ErrExists)

	later := now.Add(time.Minute)
	svc = f.service(nil, nil, p5ReportAt(later))
	second, err := svc.Request(ctx, p5ReportOrgOne, p5ReportSep, true, nil, usagereport.TriggerManual)
	p5ReportOK(t, err, "regenerate")
	for svc.RunOnce(ctx) {
	}
	latest, err := f.repo.LatestComplete(ctx, p5ReportOrgOne, p5ReportSep)
	p5ReportOK(t, err, "latest complete")
	require.Equal(t, second.ID, latest.ID)
	require.Equal(t, "done", f.row(t, first.ID).State, "regenerate supersedes without deleting")

	// Month to date: October is not settled on 2026-10-01T07:00Z.
	oct := usagereport.Month{Year: 2026, Month: time.October}
	p1, err := svc.Request(ctx, p5ReportOrgOne, oct, false, nil, usagereport.TriggerManual)
	p5ReportOK(t, err, "partial")
	p2, err := svc.Request(ctx, p5ReportOrgOne, oct, false, nil, usagereport.TriggerManual)
	p5ReportOK(t, err, "second partial")
	require.True(t, p1.Partial && p2.Partial)
	latest, err = f.repo.LatestComplete(ctx, p5ReportOrgOne, oct)
	p5ReportOK(t, err, "latest complete partial")
	require.Nil(t, latest, "month-to-date reports never block a full report")
	require.Equal(t, int64(4), f.count(t, `SELECT count(*) FROM org_usage_reports WHERE organization_id = ?`, p5ReportOrgOne))
}

// The six-hour settle lag decides partial at request time and again at
// generation time: requested one microsecond before it, the report is month to
// date; generated after it, the stored row becomes a full report.
func TestP5ReportSettleLagAgainstPostgres(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	before := p5ReportSettled.Add(-time.Microsecond)
	svc := f.service(nil, nil, p5ReportAt(before))
	early, err := svc.Request(ctx, p5ReportOrgOne, p5ReportSep, false, nil, usagereport.TriggerManual)
	p5ReportOK(t, err, "early request")
	require.True(t, early.Partial)
	require.True(t, f.row(t, early.ID).Partial)
	queued, err := svc.ScheduleOnce(ctx)
	p5ReportOK(t, err, "schedule before settle")
	require.Zero(t, queued, "nothing is scheduled before the lag")

	svc = f.service(nil, nil, p5ReportAt(p5ReportSettled))
	require.True(t, svc.RunOnce(ctx))
	row := f.row(t, early.ID)
	require.Equal(t, "done", row.State)
	require.False(t, row.Partial, "generated after the lag, the month is complete")
}

// Usage cost stays an exact decimal from token_usage through the jsonb
// snapshot, and each organization's report holds only its own rows.
func TestP5ReportExactCostAndTenantIsolation(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	in := func(day int) time.Time { return time.Date(2026, 9, day, 12, 0, 0, 0, time.UTC) }
	f.usage(t, p5ReportOrgOne, p5ReportOwnerOne, in(1), "synthetic/model-a", "0.000001")
	f.usage(t, p5ReportOrgOne, p5ReportOwnerOne, in(1), "synthetic/model-a", "0.000002")
	f.usage(t, p5ReportOrgOne, p5ReportAdminOne, in(15), "synthetic/model-b", "12.345678")
	f.usage(t, p5ReportOrgOne, p5ReportAdminOne, in(30), "synthetic/model-b", "1000.100000")
	f.usage(t, p5ReportOrgTwo, p5ReportOwnerTwo, in(15), "synthetic/model-z", "5.500000")
	f.usage(t, p5ReportOrgOne, p5ReportOwnerOne, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), "synthetic/model-a", "99")

	now := p5ReportSettled.Add(time.Hour)
	svc := f.service(nil, nil, p5ReportAt(now))
	one, err := svc.Request(ctx, p5ReportOrgOne, p5ReportSep, false, nil, usagereport.TriggerManual)
	p5ReportOK(t, err, "request one")
	two, err := svc.Request(ctx, p5ReportOrgTwo, p5ReportSep, false, nil, usagereport.TriggerManual)
	p5ReportOK(t, err, "request two")
	for svc.RunOnce(ctx) {
	}

	_, snapOne, err := svc.Snapshot(ctx, p5ReportOrgOne, one.ID)
	p5ReportOK(t, err, "snapshot one")
	want := decimal.RequireFromString("1012.445681")
	require.True(t, want.Equal(snapOne.Summary.CostUSD), "cost %s, want %s", snapOne.Summary.CostUSD, want)
	require.Equal(t, int64(4), snapOne.Summary.Requests)
	daily := decimal.Zero
	for _, p := range snapOne.Daily.Points {
		daily = daily.Add(p.CostUSD)
	}
	require.True(t, want.Equal(daily), "daily points sum exactly to the summary")
	require.Equal(t, p5ReportOrgOne, snapOne.Organization.ID)

	_, snapTwo, err := svc.Snapshot(ctx, p5ReportOrgTwo, two.ID)
	p5ReportOK(t, err, "snapshot two")
	require.True(t, decimal.RequireFromString("5.5").Equal(snapTwo.Summary.CostUSD))
	require.Equal(t, int64(1), snapTwo.Summary.Requests)
	for _, m := range snapTwo.Models.Top {
		require.NotContains(t, m.Model, "model-a")
		require.NotContains(t, m.Model, "model-b")
	}
	raw := string(f.row(t, two.ID).Snapshot)
	require.NotContains(t, raw, "Synthetic Report One")
	require.NotContains(t, raw, "p5-report-owner-one")
}

// No report, snapshot, listing or setting crosses organizations.
func TestP5ReportOrganizationScope(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	now := p5ReportSettled.Add(time.Hour)
	svc := f.service(nil, nil, p5ReportAt(now))
	r, err := svc.Request(ctx, p5ReportOrgOne, p5ReportSep, false, nil, usagereport.TriggerManual)
	p5ReportOK(t, err, "request")
	for svc.RunOnce(ctx) {
	}

	_, err = f.repo.Get(ctx, p5ReportOrgTwo, r.ID)
	require.ErrorIs(t, err, usagereport.ErrNotFound)
	_, _, err = svc.Snapshot(ctx, p5ReportOrgTwo, r.ID)
	require.ErrorIs(t, err, usagereport.ErrNotFound, "a download is never served to another organization")
	got, err := f.repo.Get(ctx, p5ReportOrgOne, r.ID)
	p5ReportOK(t, err, "own get")
	require.NotEmpty(t, got.Snapshot)

	list, err := f.repo.List(ctx, p5ReportOrgTwo, 60)
	p5ReportOK(t, err, "list two")
	require.Empty(t, list)
	latest, err := f.repo.LatestComplete(ctx, p5ReportOrgTwo, p5ReportSep)
	p5ReportOK(t, err, "latest two")
	require.Nil(t, latest)
	// Org two's own full month is not blocked by org one's report.
	_, err = svc.Request(ctx, p5ReportOrgTwo, p5ReportSep, false, nil, usagereport.TriggerManual)
	p5ReportOK(t, err, "org two request")

	p5ReportOK(t, f.repo.SaveSettings(ctx, usagereport.Settings{OrganizationID: p5ReportOrgOne, MonthlyAuto: false, EmailAdmins: false, UpdatedAt: now}), "save one")
	two, err := f.repo.Settings(ctx, p5ReportOrgTwo)
	p5ReportOK(t, err, "settings two")
	require.True(t, two.MonthlyAuto && two.EmailAdmins, "org one's settings do not touch org two")

	rcpt, err := f.repo.Recipients(ctx, p5ReportOrgOne)
	p5ReportOK(t, err, "recipients one")
	require.Equal(t, []string{"p5-report-admin-one@example.invalid", "p5-report-owner-one@example.invalid"}, rcpt,
		"live owners and admins of this organization only, lower-cased; not members, not deleted users, not another tenant's owner")
	rcpt, err = f.repo.Recipients(ctx, p5ReportOrgTwo)
	p5ReportOK(t, err, "recipients two")
	require.Equal(t, []string{"p5-report-owner-two@example.invalid"}, rcpt)
}

// Reports have no retention: nothing expires, deletes or archives a generated
// snapshot, and an old report stays downloadable. HTML and CSV are rendered on
// each download, so there is no stored artifact to expire.
func TestP5ReportNoArtifactExpiry(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	old := usagereport.Month{Year: 2025, Month: time.March}
	created := time.Date(2025, 4, 1, 7, 0, 0, 0, time.UTC)
	r := f.queue(t, p5ReportOrgOne, old, false, usagereport.TriggerManual, created)
	lease := created.Add(p5ReportLease)
	_, err := f.repo.Claim(ctx, created, lease, p5ReportMaxAttempts)
	p5ReportOK(t, err, "claim")
	ok, err := f.repo.Finish(ctx, r.ID, lease, []byte(`{"schema_version":1}`), false, created.Add(time.Minute))
	p5ReportOK(t, err, "finish")
	require.True(t, ok)

	svc := f.service(nil, nil, p5ReportAt(time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)))
	for svc.RunOnce(ctx) {
	}
	_, snap, err := svc.Snapshot(ctx, p5ReportOrgOne, r.ID)
	p5ReportOK(t, err, "old snapshot")
	require.Equal(t, 1, snap.SchemaVersion)
	t.Log("OBSERVED: no retention policy exists for org_usage_reports; snapshots are kept indefinitely")
}

// Create refuses a reused id instead of silently replacing a report.
func TestP5ReportCreateRefusesReusedID(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	r := f.queue(t, p5ReportOrgOne, p5ReportSep, true, usagereport.TriggerManual, time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC))
	err := f.repo.Create(ctx, r)
	require.Error(t, err)
	require.False(t, errors.Is(err, usagereport.ErrExists), "a primary-key clash is not the month dedup")
}
