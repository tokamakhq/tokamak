package usagereportrepo

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/usagereport"
)

// doneReport inserts a finished report row directly, for announcement filters.
func (f p5ReportFixture) doneReport(t testing.TB, org uint, m usagereport.Month, trigger usagereport.Trigger, state string,
	finishedAt time.Time, attempts int, notifiedAt *time.Time) string {
	t.Helper()
	id := uuid.NewString()
	p5ReportOK(t, f.db.Exec(`INSERT INTO org_usage_reports (id, organization_id, period_month, state, trigger, snapshot,
		created_at, started_at, finished_at, notify_attempts, notified_at)
		VALUES (?, ?, ?, ?, ?, '{"schema_version":1}'::jsonb, ?, ?, ?, ?, ?)`,
		id, org, m.Start(), state, string(trigger), finishedAt.Add(-time.Minute), finishedAt.Add(-time.Minute), finishedAt,
		attempts, notifiedAt).Error, "insert finished report")
	return id
}

// Announcements are due only for finished SCHEDULED reports of organizations
// that email their admins, not yet notified, under the try cap, and finished
// within the window (inclusive at its start), oldest first.
func TestP5ReportPendingNotificationsFilters(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	since := now.Add(-7 * 24 * time.Hour)
	notified := now.Add(-time.Hour)
	m := func(i int) usagereport.Month { return usagereport.Month{Year: 2026, Month: time.Month(i)} }
	sched, manual := usagereport.TriggerSchedule, usagereport.TriggerManual

	due := f.doneReport(t, p5ReportOrgOne, m(1), sched, "done", now.Add(-24*time.Hour), 0, nil)
	atBoundary := f.doneReport(t, p5ReportOrgOne, m(2), sched, "done", since, 0, nil)
	fourTries := f.doneReport(t, p5ReportOrgOne, m(3), sched, "done", now.Add(-2*time.Hour), 4, nil)
	optedIn := f.doneReport(t, p5ReportOrgManual, m(4), sched, "done", now.Add(-3*time.Hour), 0, nil)
	f.doneReport(t, p5ReportOrgOne, m(5), manual, "done", now.Add(-time.Hour), 0, nil)
	f.doneReport(t, p5ReportOrgOne, m(6), sched, "done", now.Add(-time.Hour), 0, &notified)
	f.doneReport(t, p5ReportOrgOne, m(7), sched, "done", now.Add(-time.Hour), 5, nil)
	f.doneReport(t, p5ReportOrgOne, m(8), sched, "done", since.Add(-time.Microsecond), 0, nil)
	f.doneReport(t, p5ReportOrgOne, m(9), sched, "failed", now.Add(-time.Hour), 0, nil)
	f.doneReport(t, p5ReportOrgOff, m(1), sched, "done", now.Add(-time.Hour), 0, nil) // no settings row: email is off
	p5ReportOK(t, f.repo.SaveSettings(ctx, usagereport.Settings{OrganizationID: p5ReportOrgTwo, MonthlyAuto: true, EmailAdmins: false, UpdatedAt: now}),
		"turn org two email off")
	f.doneReport(t, p5ReportOrgTwo, m(1), sched, "done", now.Add(-time.Hour), 0, nil)

	pending, err := f.repo.PendingNotifications(ctx, since, 5, 20)
	p5ReportOK(t, err, "pending notifications")
	var ids []string
	for _, r := range pending {
		ids = append(ids, r.ID)
	}
	require.Equal(t, []string{atBoundary, due, optedIn, fourTries}, ids, "oldest finished first")

	limited, err := f.repo.PendingNotifications(ctx, since, 5, 2)
	p5ReportOK(t, err, "pending notifications limited")
	require.Len(t, limited, 2)
}

// Against PostgreSQL: a failing mail transport is retried up to five tries and
// then stops, recording the error and leaving notified_at empty.
func TestP5ReportNotifyAttemptCap(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	now := p5ReportSettled.Add(time.Hour)
	failing := &p5ReportFailMail{}
	svc := f.service(nil, failing, p5ReportAt(now))
	queued, err := svc.ScheduleOnce(ctx)
	p5ReportOK(t, err, "schedule")
	require.Equal(t, 2, queued, "org one and org two")
	for svc.RunOnce(ctx) {
	}
	for i := 0; i < 8; i++ {
		_, err := svc.NotifyOnce(ctx)
		p5ReportOK(t, err, "notify")
	}
	var rows []reportRow
	p5ReportOK(t, f.db.Raw(`SELECT `+listColumns+` FROM org_usage_reports WHERE trigger = 'schedule' ORDER BY organization_id`).Scan(&rows).Error, "read scheduled")
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, 5, row.NotifyAttempts)
		require.Nil(t, row.NotifiedAt)
		require.NotNil(t, row.NotifyError)
		require.Contains(t, *row.NotifyError, "synthetic transport down")
	}
	require.Equal(t, 5*3, failing.calls, "five tries for org one's two recipients plus org two's one")
}

// A healthy transport sends one email per live owner and admin, then nothing.
func TestP5ReportNotifySendsOncePerRecipient(t *testing.T) {
	f2 := p5ReportTestDB(t)
	ctx := context.Background()
	now := p5ReportSettled.Add(time.Hour)
	mail := &p5ReportMail{}
	svc2 := f2.service(nil, mail, p5ReportAt(now))
	_, err := svc2.ScheduleOnce(ctx)
	p5ReportOK(t, err, "schedule")
	for svc2.RunOnce(ctx) {
	}
	for i := 0; i < 3; i++ {
		_, err := svc2.NotifyOnce(ctx)
		p5ReportOK(t, err, "notify")
	}
	require.Equal(t, map[string]int{
		"p5-report-admin-one@example.invalid": 1,
		"p5-report-owner-one@example.invalid": 1,
		"p5-report-owner-two@example.invalid": 1,
	}, mail.sent)
}

// Past the seven-day window a finished scheduled report is not announced.
func TestP5ReportNotifyWindowExpires(t *testing.T) {
	f3 := p5ReportTestDB(t)
	ctx := context.Background()
	now := p5ReportSettled.Add(time.Hour)
	late := &p5ReportMail{}
	svc3 := f3.service(nil, late, p5ReportAt(now))
	_, err := svc3.ScheduleOnce(ctx)
	p5ReportOK(t, err, "schedule")
	for svc3.RunOnce(ctx) {
	}
	n, err := f3.service(nil, late, p5ReportAt(now.Add(7*24*time.Hour+time.Microsecond))).NotifyOnce(ctx)
	p5ReportOK(t, err, "late notify")
	require.Zero(t, n)
	require.Empty(t, late.sent)
}

type p5ReportFailMail struct{ calls int }

func (m *p5ReportFailMail) Notify(context.Context, string, string, string) error {
	m.calls++
	return errors.New("synthetic transport down")
}

// The schedule picks organizations with the feature on, monthly generation on,
// not archived and existing before the month ended — once per month. A failed
// scheduled report is not retried. A manual full report still queued when the
// schedule runs defers the scheduled one to a later pass.
func TestP5ReportScheduleCandidatesAndOnce(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	ids, err := f.repo.ScheduleCandidates(ctx, p5ReportSep, 100)
	p5ReportOK(t, err, "candidates")
	require.Equal(t, []uint{p5ReportOrgOne, p5ReportOrgTwo}, ids)
	ids, err = f.repo.ScheduleCandidates(ctx, p5ReportSep, 1)
	p5ReportOK(t, err, "candidates limited")
	require.Equal(t, []uint{p5ReportOrgOne}, ids)

	now := p5ReportSettled.Add(time.Hour)
	svc := f.service(nil, nil, p5ReportAt(now))
	manual, err := svc.Request(ctx, p5ReportOrgOne, p5ReportSep, false, nil, usagereport.TriggerManual)
	p5ReportOK(t, err, "manual request")
	queued, err := svc.ScheduleOnce(ctx)
	p5ReportOK(t, err, "schedule with a manual report queued")
	require.Equal(t, 1, queued, "org one is deferred by its queued manual report")
	ids, err = f.repo.ScheduleCandidates(ctx, p5ReportSep, 100)
	p5ReportOK(t, err, "candidates after first pass")
	require.Equal(t, []uint{p5ReportOrgOne}, ids)

	// Org two's scheduled build fails: claim it and fail it under its lease.
	for {
		r, err := f.repo.Claim(ctx, now, now.Add(p5ReportLease), p5ReportMaxAttempts)
		p5ReportOK(t, err, "claim")
		if r == nil {
			break
		}
		if r.OrganizationID == p5ReportOrgTwo {
			p5ReportOK(t, f.repo.Fail(ctx, r.ID, *r.LeaseUntil, "synthetic build failure", now), "fail")
			continue
		}
		require.Equal(t, manual.ID, r.ID)
		ok, err := f.repo.Finish(ctx, r.ID, *r.LeaseUntil, []byte(`{"schema_version":1}`), false, now)
		p5ReportOK(t, err, "finish")
		require.True(t, ok)
	}
	queued, err = svc.ScheduleOnce(ctx)
	p5ReportOK(t, err, "schedule second pass")
	require.Equal(t, 1, queued, "org one now gets its scheduled report; org two's failure is not retried")
	queued, err = svc.ScheduleOnce(ctx)
	p5ReportOK(t, err, "schedule third pass")
	require.Zero(t, queued)
	require.Equal(t, int64(1), f.count(t, `SELECT count(*) FROM org_usage_reports WHERE organization_id = ? AND trigger = 'schedule'`, p5ReportOrgOne))
	require.Equal(t, int64(1), f.count(t, `SELECT count(*) FROM org_usage_reports WHERE organization_id = ? AND trigger = 'schedule'`, p5ReportOrgTwo))
}

// p5HookStore runs a hook between a read and its return, to interleave a
// second worker with the real Service code deterministically.
type p5HookStore struct {
	*Repository
	afterPending    func()
	afterCandidates func()
}

func (s *p5HookStore) PendingNotifications(ctx context.Context, since time.Time, maxAttempts, limit int) ([]usagereport.Report, error) {
	out, err := s.Repository.PendingNotifications(ctx, since, maxAttempts, limit)
	if hook := s.afterPending; hook != nil {
		s.afterPending = nil
		hook()
	}
	return out, err
}

func (s *p5HookStore) ScheduleCandidates(ctx context.Context, m usagereport.Month, limit int) ([]uint, error) {
	out, err := s.Repository.ScheduleCandidates(ctx, m, limit)
	if hook := s.afterCandidates; hook != nil {
		s.afterCandidates = nil
		hook()
	}
	return out, err
}

// Two core replicas each run the usage-reports job. Announcements are read
// without a claim and marked without a fence, so a second replica that read
// the pending list before the first marked it emails every recipient again.
// The documented contract is "It is sent once".
func TestP5ReportConcurrentNotifiersSendOnce(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	now := p5ReportSettled.Add(time.Hour)
	setup := f.service(nil, nil, p5ReportAt(now))
	_, err := setup.ScheduleOnce(ctx)
	p5ReportOK(t, err, "schedule")
	for setup.RunOnce(ctx) {
	}

	mailA, mailB := &p5ReportMail{}, &p5ReportMail{}
	replicaA := f.service(nil, mailA, p5ReportAt(now))
	hook := &p5HookStore{Repository: f.repo}
	hook.afterPending = func() {
		_, err := replicaA.NotifyOnce(ctx)
		p5ReportOK(t, err, "replica A notify")
	}
	replicaB := f.service(hook, mailB, p5ReportAt(now))
	_, err = replicaB.NotifyOnce(ctx)
	p5ReportOK(t, err, "replica B notify")

	total := map[string]int{}
	for to, n := range mailA.sent {
		total[to] += n
	}
	for to, n := range mailB.sent {
		total[to] += n
	}
	require.Len(t, total, 3)
	var attempts []int
	p5ReportOK(t, f.db.Raw(`SELECT notify_attempts FROM org_usage_reports WHERE trigger = 'schedule' ORDER BY organization_id`).Scan(&attempts).Error,
		"read attempts")
	for to, n := range total {
		if n != 1 {
			t.Errorf("DEFECT: %s received %d copies of one announcement from two overlapping NotifyOnce passes "+
				"(PendingNotifications takes no claim; MarkNotified is not fenced on notified_at/notify_attempts); stored notify_attempts=%v",
				to, n, attempts)
		}
	}
}

// Two replicas schedule the same month. Replica B reads its candidates; before
// it inserts, replica A queues, generates and finishes the same organizations'
// scheduled reports. B's insert is not stopped by the one-per-month index (it
// covers only queued/running rows) and ScheduleOnce passes regenerate=true, so
// a second scheduled report — and a second announcement — is created.
func TestP5ReportConcurrentSchedulersQueueOnce(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	now := p5ReportSettled.Add(time.Hour)
	replicaA := f.service(nil, nil, p5ReportAt(now))
	hook := &p5HookStore{Repository: f.repo}
	hook.afterCandidates = func() {
		_, err := replicaA.ScheduleOnce(ctx)
		p5ReportOK(t, err, "replica A schedule")
		for replicaA.RunOnce(ctx) {
		}
	}
	replicaB := f.service(hook, nil, p5ReportAt(now))
	_, err := replicaB.ScheduleOnce(ctx)
	p5ReportOK(t, err, "replica B schedule")

	for _, org := range []uint{p5ReportOrgOne, p5ReportOrgTwo} {
		n := f.count(t, `SELECT count(*) FROM org_usage_reports WHERE organization_id = ? AND period_month = ? AND trigger = 'schedule'`,
			org, p5ReportSep.Start())
		if n != 1 {
			t.Errorf("DEFECT: organization %d has %d scheduled reports for %s after two overlapping ScheduleOnce passes "+
				"(read-then-insert with regenerate=true; the partial unique index ignores done rows)", org, n, p5ReportSep)
		}
	}
}

// p5ReportBounceMail fails for the listed recipients and counts deliveries.
type p5ReportBounceMail struct {
	fail map[string]bool
	sent map[string]int
}

func (m *p5ReportBounceMail) Notify(_ context.Context, to, _, _ string) error {
	if m.fail[to] {
		return errors.New("synthetic mailbox unavailable")
	}
	if m.sent == nil {
		m.sent = map[string]int{}
	}
	m.sent[to]++
	return nil
}

// Against PostgreSQL: one bouncing recipient is retried within the cap while
// the recipients already reached are not sent again; the stored delivery set
// holds keys, not addresses.
func TestP5ReportNotifyRetriesOnlyUndelivered(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	now := p5ReportSettled.Add(time.Hour)
	setup := f.service(nil, nil, p5ReportAt(now))
	_, err := setup.ScheduleOnce(ctx)
	p5ReportOK(t, err, "schedule")
	for setup.RunOnce(ctx) {
	}
	bounce := "p5-report-admin-one@example.invalid"
	mail := &p5ReportBounceMail{fail: map[string]bool{bounce: true}}
	svc := f.service(nil, mail, p5ReportAt(now))
	for i := 0; i < 3; i++ {
		_, err := svc.NotifyOnce(ctx)
		p5ReportOK(t, err, "notify")
	}
	require.Equal(t, map[string]int{"p5-report-owner-one@example.invalid": 1, "p5-report-owner-two@example.invalid": 1}, mail.sent)
	var row struct {
		NotifyAttempts  int
		NotifiedAt      *time.Time
		NotifyDelivered string
	}
	p5ReportOK(t, f.db.Raw(`SELECT notify_attempts, notified_at, array_to_string(notify_delivered, ',') AS notify_delivered
		FROM org_usage_reports WHERE organization_id = ? AND trigger = 'schedule'`, p5ReportOrgOne).Scan(&row).Error, "read org one")
	require.Equal(t, 3, row.NotifyAttempts)
	require.Nil(t, row.NotifiedAt)
	require.Equal(t, usagereport.DeliveryKey("p5-report-owner-one@example.invalid"), row.NotifyDelivered)

	mail.fail = nil
	_, err = svc.NotifyOnce(ctx)
	p5ReportOK(t, err, "notify after recovery")
	require.Equal(t, 1, mail.sent[bounce])
	require.Equal(t, 1, mail.sent["p5-report-owner-one@example.invalid"])
	require.Zero(t, f.count(t, `SELECT count(*) FROM org_usage_reports WHERE trigger = 'schedule' AND notified_at IS NULL`))
	require.Zero(t, f.count(t, `SELECT count(*) FROM org_usage_reports WHERE notify_lease_until IS NOT NULL`), "every lease released")
}

// The announcement lease: a live lease refuses a second claim, an expired one
// is taken over with a new token, the stale owner's mark is refused and
// cannot overwrite the new owner's outcome, and the cap counts each claim.
func TestP5ReportNotifyLeaseFence(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 2, 7, 0, 0, 0, time.UTC)
	since := now.Add(-7 * 24 * time.Hour)
	id := f.doneReport(t, p5ReportOrgOne, p5ReportSep, usagereport.TriggerSchedule, "done", now.Add(-time.Hour), 0, nil)

	leaseA := now.Add(p5ReportLease)
	a, err := f.repo.ClaimNotification(ctx, id, since, now, leaseA, 5)
	p5ReportOK(t, err, "claim A")
	require.Equal(t, 1, a.Attempt)
	b, err := f.repo.ClaimNotification(ctx, id, since, leaseA, leaseA.Add(p5ReportLease), 5)
	p5ReportOK(t, err, "claim B at the lease end")
	require.Nil(t, b, "a lease is live through its last instant")

	later := leaseA.Add(time.Microsecond)
	leaseB := later.Add(p5ReportLease)
	b, err = f.repo.ClaimNotification(ctx, id, since, later, leaseB, 5)
	p5ReportOK(t, err, "claim B after expiry")
	require.Equal(t, 2, b.Attempt)
	keyA := usagereport.DeliveryKey("a@example.invalid")
	ok, err := f.repo.MarkNotified(ctx, id, leaseA, &now, "", []string{keyA})
	p5ReportOK(t, err, "stale mark")
	require.False(t, ok, "the expired owner is fenced out")
	row := f.row(t, id)
	require.Nil(t, row.NotifiedAt)

	keyB := usagereport.DeliveryKey("b@example.invalid")
	ok, err = f.repo.MarkNotified(ctx, id, leaseB, nil, "synthetic", []string{keyB, keyB})
	p5ReportOK(t, err, "owner mark")
	require.True(t, ok)
	ok, err = f.repo.MarkNotified(ctx, id, leaseB, &now, "", nil)
	p5ReportOK(t, err, "mark twice")
	require.False(t, ok, "a released lease is not a token")
	c, err := f.repo.ClaimNotification(ctx, id, since, later, leaseB.Add(time.Second), 5)
	p5ReportOK(t, err, "claim C")
	require.Equal(t, []string{keyB}, c.Delivered, "keys merge without duplicates; the fenced-out keys were never stored")
	past := leaseB.Add(time.Hour) // every lease has expired; only the cap refuses
	other, err := f.repo.ClaimNotification(ctx, id, since, past, past.Add(p5ReportLease), 3)
	p5ReportOK(t, err, "claim over the cap")
	require.Nil(t, other)
}

// Overlapping schedulers queue a month once even after the first report
// finished or failed, while an admin's regenerate still adds manual reports.
func TestP5ReportScheduledSlotKeepsManualRegenerate(t *testing.T) {
	f := p5ReportTestDB(t)
	ctx := context.Background()
	now := p5ReportSettled.Add(time.Hour)
	svc := f.service(nil, nil, p5ReportAt(now))
	queued, err := svc.ScheduleOnce(ctx)
	p5ReportOK(t, err, "schedule")
	require.Equal(t, 2, queued)
	for svc.RunOnce(ctx) {
	}
	_, err = svc.Request(ctx, p5ReportOrgOne, p5ReportSep, true, nil, usagereport.TriggerSchedule)
	require.ErrorIs(t, err, usagereport.ErrExists, "a done scheduled report holds the month")
	for i := 0; i < 2; i++ {
		_, err = svc.Request(ctx, p5ReportOrgOne, p5ReportSep, true, nil, usagereport.TriggerManual)
		p5ReportOK(t, err, "manual regenerate")
		for svc.RunOnce(ctx) {
		}
	}
	require.Equal(t, int64(1), f.count(t, `SELECT count(*) FROM org_usage_reports WHERE organization_id = ? AND trigger = 'schedule'`, p5ReportOrgOne))
	require.Equal(t, int64(2), f.count(t, `SELECT count(*) FROM org_usage_reports WHERE organization_id = ? AND trigger = 'manual'`, p5ReportOrgOne))
	require.Equal(t, int64(0), f.count(t, `SELECT count(*) FROM org_usage_reports WHERE trigger = 'manual' AND schedule_month IS NOT NULL`))
}
