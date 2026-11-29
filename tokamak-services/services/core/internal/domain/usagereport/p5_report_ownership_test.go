package usagereport

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// P5 report pipeline: ownership, lease, settle-lag and announcement decisions
// of Service and Job, driven against an in-memory store whose individual
// operations can be scripted. The PostgreSQL behaviour of the same decisions
// is in infra/database/repository/usagereportrepo/p5_report_*_pg_test.go.

// p5Store is fakeStore with scriptable lease and announcement hooks.
type p5Store struct {
	*fakeStore

	mu          sync.Mutex
	claimNow    []time.Time
	claimLease  []time.Time
	claimErr    error
	finishHeld  []time.Time
	finishAt    []time.Time
	finishOK    *bool // nil: delegate to fakeStore
	finishErr   error
	failHeld    []time.Time
	failMsg     []string
	failErr     error
	createErr   map[uint]error
	since       []time.Time
	maxAttempts []int
	markErr     error
	marks       []p5Mark
	// schedulePanic makes ScheduleCandidates panic (a phase panic in Job.tick).
	schedulePanic bool
}

func (s *p5Store) ScheduleCandidates(ctx context.Context, m Month, limit int) ([]uint, error) {
	if s.schedulePanic {
		panic("synthetic schedule panic")
	}
	return s.fakeStore.ScheduleCandidates(ctx, m, limit)
}

type p5Mark struct {
	id        string
	held      time.Time
	at        *time.Time
	errMsg    string
	delivered []string
}

func newP5Store() *p5Store { return &p5Store{fakeStore: newFakeStore(), createErr: map[uint]error{}} }

func (s *p5Store) Create(ctx context.Context, r Report) error {
	s.mu.Lock()
	err := s.createErr[r.OrganizationID]
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.fakeStore.Create(ctx, r)
}

func (s *p5Store) Claim(ctx context.Context, now, lease time.Time, maxAttempts int) (*Report, error) {
	s.mu.Lock()
	s.claimNow = append(s.claimNow, now)
	s.claimLease = append(s.claimLease, lease)
	err := s.claimErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.fakeStore.Claim(ctx, now, lease, maxAttempts)
}

func (s *p5Store) Finish(ctx context.Context, id string, held time.Time, snap []byte, partial bool, at time.Time) (bool, error) {
	s.mu.Lock()
	s.finishHeld = append(s.finishHeld, held)
	s.finishAt = append(s.finishAt, at)
	ok, err := s.finishOK, s.finishErr
	s.mu.Unlock()
	if err != nil {
		return false, err
	}
	if ok != nil {
		return *ok, nil
	}
	return s.fakeStore.Finish(ctx, id, held, snap, partial, at)
}

func (s *p5Store) Fail(ctx context.Context, id string, held time.Time, msg string, at time.Time) error {
	s.mu.Lock()
	s.failHeld = append(s.failHeld, held)
	s.failMsg = append(s.failMsg, msg)
	err := s.failErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.fakeStore.Fail(ctx, id, held, msg, at)
}

func (s *p5Store) PendingNotifications(ctx context.Context, since time.Time, maxAttempts, limit int) ([]Report, error) {
	s.mu.Lock()
	s.since = append(s.since, since)
	s.maxAttempts = append(s.maxAttempts, maxAttempts)
	s.mu.Unlock()
	return s.fakeStore.PendingNotifications(ctx, since, maxAttempts, limit)
}

func (s *p5Store) MarkNotified(ctx context.Context, id string, held time.Time, at *time.Time, errMsg string, delivered []string) (bool, error) {
	s.mu.Lock()
	s.marks = append(s.marks, p5Mark{id: id, held: held, at: at, errMsg: errMsg, delivered: delivered})
	err := s.markErr
	s.mu.Unlock()
	if err != nil {
		return false, err
	}
	return s.fakeStore.MarkNotified(ctx, id, held, at, errMsg, delivered)
}

func (s *p5Store) report(id string) Report {
	s.fakeStore.mu.Lock()
	defer s.fakeStore.mu.Unlock()
	return *s.fakeStore.reports[id] //nolint:staticcheck // p5Store has its own mu; the embedded fakeStore.mu is the one Claim holds
}

// p5Mailer fails for the listed recipients and records every delivery.
type p5Mailer struct {
	mu   sync.Mutex
	fail map[string]bool
	sent map[string]int
}

func (m *p5Mailer) Notify(_ context.Context, to, _, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail[to] {
		return errors.New("synthetic mailbox unavailable")
	}
	if m.sent == nil {
		m.sent = map[string]int{}
	}
	m.sent[to]++
	return nil
}

func p5Service(t *testing.T, store Store, notifier Notifier, now *time.Time) *Service {
	t.Helper()
	data, rel, routing := fixture()
	svc := NewService(store, NewBuilder(data, rel, routing, fakeFeatures{}), data, notifier, "https://app.example.invalid", zerolog.Nop())
	return svc.WithClock(func() time.Time { return *now })
}

// The lease a worker writes on claim is the exact fencing token it presents to
// Finish: now + lease, truncated to PostgreSQL's microsecond precision, so a
// nanosecond clock can never make the worker fence itself out.
func TestP5ReportRunOnceFencesOnTheClaimedLease(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := time.Date(2026, 10, 2, 9, 30, 15, 123456789, time.UTC)
	svc := p5Service(t, store, nil, &now)
	r, err := svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.NoError(t, err)

	require.True(t, svc.RunOnce(ctx))
	require.Len(t, store.claimLease, 1)
	want := now.Add(defaultLease).Truncate(time.Microsecond)
	require.True(t, store.claimLease[0].Equal(want), "lease %s, want %s", store.claimLease[0], want)
	require.Zero(t, store.claimLease[0].Nanosecond()%1000, "lease carries no sub-microsecond part")
	require.True(t, store.claimNow[0].Equal(now))
	require.Len(t, store.finishHeld, 1)
	require.True(t, store.finishHeld[0].Equal(store.claimLease[0]), "Finish presents the claimed lease")
	require.Empty(t, store.failHeld)
	require.Equal(t, StateDone, store.report(r.ID).State)
}

// A worker whose lease was taken over learns it from Finish and leaves the
// row alone: it does not record a failure over the new owner's run.
func TestP5ReportRunOnceTakenOverLeavesRowToNewOwner(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)
	svc := p5Service(t, store, nil, &now)
	r, err := svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.NoError(t, err)
	lost := false
	store.finishOK = &lost

	require.True(t, svc.RunOnce(ctx), "the claim counts as work so the loop moves on")
	require.Len(t, store.finishHeld, 1)
	require.Empty(t, store.failHeld, "a fenced-out worker must not Fail the new owner's row")
	require.Equal(t, StateRunning, store.report(r.ID).State)
}

// A store error on Finish is recorded as a failure under the SAME lease, so
// the fence still applies to the failure write.
func TestP5ReportRunOnceFinishErrorFailsUnderSameLease(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)
	svc := p5Service(t, store, nil, &now)
	r, err := svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.NoError(t, err)
	store.finishErr = errors.New("synthetic finish outage")

	require.True(t, svc.RunOnce(ctx))
	require.Len(t, store.failHeld, 1)
	require.True(t, store.failHeld[0].Equal(store.claimLease[0]))
	require.Contains(t, store.failMsg[0], "synthetic finish outage")
	got := store.report(r.ID)
	require.Equal(t, StateFailed, got.State)
	require.Contains(t, got.Error, "synthetic finish outage")
}

// A claim error stops the drain loop (RunOnce false) instead of spinning, and
// a failure that cannot be recorded still lets the loop advance: the row stays
// leased and is only reclaimable after the lease expires.
func TestP5ReportRunOnceErrorsDoNotSpin(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)
	svc := p5Service(t, store, nil, &now)
	store.claimErr = errors.New("synthetic claim outage")
	require.False(t, svc.RunOnce(ctx))

	failing := newP5Store()
	data, rel, routing := fixture()
	failSvc := NewService(failing, NewBuilder(failingData{data}, rel, routing, nil), data, nil, "", zerolog.Nop()).
		WithClock(func() time.Time { return now })
	r, err := failSvc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.NoError(t, err)
	failing.failErr = errors.New("synthetic fail outage")
	require.True(t, failSvc.RunOnce(ctx))
	require.Equal(t, StateRunning, failing.report(r.ID).State, "an unrecorded failure leaves the lease to expire")
	require.False(t, failSvc.RunOnce(ctx), "the leased row is not claimed again before expiry")
}

// Partial is decided at generation time, not at request time: a month-to-date
// request generated after the six-hour settle lag becomes a full report, and a
// full request can never be generated as month to date.
func TestP5ReportPartialFollowsGenerationTime(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := sep2026.End().Add(SettleLag - time.Nanosecond)
	svc := p5Service(t, store, nil, &now)
	r, err := svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.NoError(t, err)
	require.True(t, r.Partial, "one nanosecond before the settle lag the month is month to date")

	now = sep2026.End().Add(SettleLag)
	require.True(t, svc.RunOnce(ctx))
	got, snap, err := svc.Snapshot(ctx, 1, r.ID)
	require.NoError(t, err)
	require.False(t, got.Partial)
	require.False(t, snap.Partial)
	require.True(t, snap.Summary.CostUSD.Equal(usd("300.00")), "usage cost stays an exact decimal")
}

// The settle lag boundary is inclusive: the schedule queues last month at
// exactly end + 6 h and not one nanosecond earlier.
func TestP5ReportScheduleSettleLagBoundary(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	store.candidates = []uint{1}
	now := sep2026.End().Add(SettleLag - time.Nanosecond)
	svc := p5Service(t, store, nil, &now)
	n, err := svc.ScheduleOnce(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	require.Empty(t, store.reports)

	now = sep2026.End().Add(SettleLag)
	n, err = svc.ScheduleOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	for _, r := range store.reports {
		require.Equal(t, TriggerSchedule, r.Trigger)
		require.False(t, r.Partial)
		require.Nil(t, r.CreatedBy)
	}
}

// One organization's store error does not stop the others; already-queued and
// invalid organizations are skipped silently.
func TestP5ReportScheduleIsolatesPerOrganizationErrors(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	store.candidates = []uint{1, 2, 3, 4}
	store.createErr[2] = errors.New("synthetic insert outage")
	store.createErr[3] = ErrExists
	now := sep2026.End().Add(SettleLag + time.Hour)
	svc := p5Service(t, store, nil, &now)
	n, err := svc.ScheduleOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	orgs := map[uint]bool{}
	for _, r := range store.reports {
		orgs[r.OrganizationID] = true
	}
	require.Equal(t, map[uint]bool{1: true, 4: true}, orgs)
}

func p5ScheduledDone(t *testing.T, svc *Service, store *p5Store) Report {
	t.Helper()
	ctx := context.Background()
	store.candidates = []uint{1}
	n, err := svc.ScheduleOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.True(t, svc.RunOnce(ctx))
	for _, r := range store.reports {
		require.Equal(t, StateDone, r.State)
		return *r
	}
	t.Fatal("no scheduled report")
	return Report{}
}

// The announcement read is bounded by the seven-day window and the five-try
// cap the service passes to the store.
func TestP5ReportNotifyWindowAndCapArePassedToStore(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := sep2026.End().Add(SettleLag + time.Minute)
	svc := p5Service(t, store, &p5Mailer{}, &now)
	_, err := svc.NotifyOnce(ctx)
	require.NoError(t, err)
	require.Len(t, store.since, 1)
	require.True(t, store.since[0].Equal(now.Add(-7*24*time.Hour)))
	require.Equal(t, []int{5}, store.maxAttempts)
}

// An organization that emails its admins but has no owner or admin with an
// address consumes the announcement: it is marked notified with no email sent.
func TestP5ReportNotifyWithoutRecipientsConsumesTheAnnouncement(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := sep2026.End().Add(SettleLag + time.Minute)
	mail := &p5Mailer{}
	svc := p5Service(t, store, mail, &now)
	r := p5ScheduledDone(t, svc, store)
	store.settings[1] = Settings{OrganizationID: 1, MonthlyAuto: true, EmailAdmins: true}

	n, err := svc.NotifyOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Empty(t, mail.sent)
	got := store.report(r.ID)
	require.NotNil(t, got.NotifiedAt)
	require.Equal(t, 1, got.NotifyAttempts)
}

// A MarkNotified error aborts the pass after the email was delivered; the next
// pass sends it again (at-least-once delivery).
func TestP5ReportNotifyMarkErrorIsAtLeastOnce(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := sep2026.End().Add(SettleLag + time.Minute)
	mail := &p5Mailer{}
	svc := p5Service(t, store, mail, &now)
	p5ScheduledDone(t, svc, store)
	store.settings[1] = Settings{OrganizationID: 1, MonthlyAuto: true, EmailAdmins: true}
	store.recipients = []string{"owner@example.invalid"}
	store.markErr = errors.New("synthetic mark outage")

	n, err := svc.NotifyOnce(ctx)
	require.Error(t, err)
	require.Zero(t, n)
	store.markErr = nil
	_, err = svc.NotifyOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, mail.sent["owner@example.invalid"], "delivered once per pass; the lost mark repeats it")
}

// One bouncing recipient fails the announcement, and every retry sends only
// to the recipients no earlier attempt reached: the healthy recipient gets
// exactly one email (docs/reference/usage-reports.md: "It is sent once").
func TestP5ReportNotifyPartialFailureDoesNotResendDelivered(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := sep2026.End().Add(SettleLag + time.Minute)
	mail := &p5Mailer{fail: map[string]bool{"bounce@example.invalid": true}}
	svc := p5Service(t, store, mail, &now)
	r := p5ScheduledDone(t, svc, store)
	store.settings[1] = Settings{OrganizationID: 1, MonthlyAuto: true, EmailAdmins: true}
	store.recipients = []string{"bounce@example.invalid", "owner@example.invalid"}

	for i := 0; i < maxNotifyAttempts+2; i++ {
		_, err := svc.NotifyOnce(ctx)
		require.NoError(t, err)
	}
	got := store.report(r.ID)
	require.Equal(t, maxNotifyAttempts, got.NotifyAttempts, "retries stop at the cap")
	require.Nil(t, got.NotifiedAt)
	require.Contains(t, got.NotifyError, "bounce@example.invalid")
	require.Equal(t, 1, mail.sent["owner@example.invalid"], "a delivered recipient is never sent the same announcement again")

	// Once the bouncing mailbox recovers, a retry within the cap reaches only it.
	store2 := newP5Store()
	mail2 := &p5Mailer{fail: map[string]bool{"bounce@example.invalid": true}}
	svc2 := p5Service(t, store2, mail2, &now)
	r2 := p5ScheduledDone(t, svc2, store2)
	store2.settings[1] = Settings{OrganizationID: 1, MonthlyAuto: true, EmailAdmins: true}
	store2.recipients = []string{"bounce@example.invalid", "owner@example.invalid"}
	_, err := svc2.NotifyOnce(ctx)
	require.NoError(t, err)
	mail2.fail = nil
	_, err = svc2.NotifyOnce(ctx)
	require.NoError(t, err)
	got = store2.report(r2.ID)
	require.NotNil(t, got.NotifiedAt)
	require.Equal(t, 2, got.NotifyAttempts)
	require.Equal(t, map[string]int{"owner@example.invalid": 1, "bounce@example.invalid": 1}, mail2.sent)
}

// A notifier whose lease ran out mid-send stops before the next recipient and
// its fenced mark records nothing once another worker holds the lease.
func TestP5ReportNotifyStopsWhenLeaseExpires(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := sep2026.End().Add(SettleLag + time.Minute)
	svc := p5Service(t, store, nil, &now)
	r := p5ScheduledDone(t, svc, store)
	store.settings[1] = Settings{OrganizationID: 1, MonthlyAuto: true, EmailAdmins: true}
	store.recipients = []string{"a@example.invalid", "b@example.invalid"}
	slow := &p5SlowMailer{advance: func() { now = now.Add(defaultLease) }}
	svc.notifier = slow

	_, err := svc.NotifyOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"a@example.invalid"}, slow.sent, "the second recipient is not sent past the lease")
	got := store.report(r.ID)
	require.Nil(t, got.NotifiedAt)
	require.Contains(t, got.NotifyError, errNotifyLeaseExpired.Error())

	slow.advance = nil
	_, err = svc.NotifyOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"a@example.invalid", "b@example.invalid"}, slow.sent, "the retry sends only the remainder")
	require.NotNil(t, store.report(r.ID).NotifiedAt)
}

type p5SlowMailer struct {
	sent    []string
	advance func()
}

func (m *p5SlowMailer) Notify(_ context.Context, to, _, _ string) error {
	m.sent = append(m.sent, to)
	if m.advance != nil {
		m.advance()
	}
	return nil
}

// A build that panics ends in 'failed' under its lease, and the job keeps
// draining the queue.
func TestP5ReportRunOnceRecoversPanickingBuild(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := sep2026.End().Add(SettleLag + time.Minute)
	data, rel, routing := fixture()
	svc := NewService(store, NewBuilder(data, rel, routing, p5PanicFeatures{}), data, nil, "", zerolog.Nop()).
		WithClock(func() time.Time { return now })
	r, err := svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.NoError(t, err)
	require.True(t, svc.RunOnce(ctx))
	got := store.report(r.ID)
	require.Equal(t, StateFailed, got.State)
	require.Equal(t, "internal error while generating the report", got.Error)
	require.False(t, svc.RunOnce(ctx))
}

type p5PanicFeatures struct{}

func (p5PanicFeatures) FeatureEnabled(context.Context, uint, string) (bool, error) {
	panic("synthetic build panic")
}

// The build runs under a deadline inside the lease, leaving time for the
// fenced Finish or Fail.
func TestP5ReportBuildTimeoutInsideLease(t *testing.T) {
	require.Equal(t, 9*time.Minute, buildTimeout(10*time.Minute))
	require.Equal(t, 4*time.Second, buildTimeout(5*time.Second))
	require.Equal(t, time.Second, buildTimeout(time.Second))
}

// Snapshot and Get are scoped to the caller's organization in every state.
func TestP5ReportSnapshotScopeAndReadiness(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := sep2026.End().Add(SettleLag + time.Minute)
	svc := p5Service(t, store, nil, &now)
	r, err := svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.NoError(t, err)

	_, _, err = svc.Snapshot(ctx, 1, r.ID)
	require.ErrorIs(t, err, ErrNotReady, "queued")
	_, _, err = svc.Snapshot(ctx, 2, r.ID)
	require.ErrorIs(t, err, ErrNotFound, "queued, another organization")
	require.True(t, svc.RunOnce(ctx))
	_, snap, err := svc.Snapshot(ctx, 1, r.ID)
	require.NoError(t, err)
	require.Equal(t, uint(1), snap.Organization.ID)
	_, _, err = svc.Snapshot(ctx, 2, r.ID)
	require.ErrorIs(t, err, ErrNotFound, "done, another organization")
	list, err := svc.List(ctx, 2)
	require.NoError(t, err)
	require.Empty(t, list)
}

// Stored snapshots outside the readable schema range are refused rather than
// rendered with a layout this build does not know.
func TestP5ReportDecodeRefusesUnknownSchema(t *testing.T) {
	for _, raw := range []string{`{"schema_version":0}`, `{"schema_version":2}`, `{"schema_version":"1"}`, `not json`} {
		_, err := Decode([]byte(raw))
		require.Error(t, err, raw)
	}
	snap, err := Decode([]byte(`{"schema_version":1}`))
	require.NoError(t, err)
	require.Equal(t, 1, snap.SchemaVersion)
}

// The job drains every queued report on its first tick, then Stop ends the
// loop and is idempotent.
func TestP5ReportJobDrainsQueueAndStops(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := sep2026.End().Add(SettleLag + time.Minute)
	svc := p5Service(t, store, nil, &now)
	var ids []string
	for org := uint(1); org <= 3; org++ {
		r, err := svc.Request(ctx, org, sep2026, false, nil, TriggerManual)
		require.NoError(t, err)
		ids = append(ids, r.ID)
	}
	job := NewJob(svc, time.Hour, time.Hour)
	job.Start()
	deadline := time.Now().Add(10 * time.Second)
	for {
		done := 0
		for _, id := range ids {
			if store.report(id).State == StateDone {
				done++
			}
		}
		if done == len(ids) {
			break
		}
		if time.Now().After(deadline) {
			job.Stop()
			t.Fatalf("job finished %d of %d reports", done, len(ids))
		}
		time.Sleep(5 * time.Millisecond)
	}
	job.Stop()
	job.Stop()
	store.mu.Lock()
	claims := len(store.claimNow)
	store.mu.Unlock()
	require.Equal(t, len(ids)+1, claims, "one claim per report plus the empty claim that ends the drain")
}

// A report whose worker keeps dying is reclaimed at most maxGenerateAttempts
// times: the claim after the last one fails it without building, RunOnce
// reports it handled (the drain continues), and nothing claims it again.
func TestP5ReportRunOnceAbandonsAfterAttemptCap(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := sep2026.End().Add(SettleLag + time.Minute)
	svc := p5Service(t, store, nil, &now)
	r, err := svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.NoError(t, err)
	for i := 0; i < maxGenerateAttempts; i++ {
		// A worker claims and dies before Finish or Fail.
		got, err := store.Claim(ctx, now, now.Add(defaultLease), maxGenerateAttempts)
		require.NoError(t, err)
		require.Equal(t, StateRunning, got.State)
		now = now.Add(defaultLease + time.Second)
	}
	require.True(t, svc.RunOnce(ctx), "the abandoning claim counts as handled")
	got := store.report(r.ID)
	require.Equal(t, StateFailed, got.State)
	require.Equal(t, maxGenerateAttempts, got.GenerateAttempts)
	require.Nil(t, got.Snapshot, "nothing was built")
	require.Empty(t, store.finishHeld, "no Finish for an abandoned report")
	require.Empty(t, store.failMsg, "the claim recorded the failure; RunOnce adds no Fail")
	require.False(t, svc.RunOnce(ctx))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.claimNow, maxGenerateAttempts+2, "the dead workers' claims, the abandoning claim and the empty one")
}

// A notifier that panics mid-attempt does not lose the attempt: the panic
// becomes the attempt's error, the recipients reached before it are recorded
// (and not sent again), and the lease is released by MarkNotified.
func TestP5ReportNotifyPanicRecordsTheAttempt(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := sep2026.End().Add(SettleLag + time.Minute)
	svc := p5Service(t, store, nil, &now)
	r := p5ScheduledDone(t, svc, store)
	store.settings[1] = Settings{OrganizationID: 1, MonthlyAuto: true, EmailAdmins: true}
	store.recipients = []string{"a@example.invalid", "b@example.invalid"}
	mail := &p5PanicMailer{panicOn: "b@example.invalid"}
	svc.notifier = mail

	n, err := svc.NotifyOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Len(t, store.marks, 1, "the panicking attempt is still recorded")
	require.Equal(t, []string{DeliveryKey("a@example.invalid")}, store.marks[0].delivered)
	require.Contains(t, store.marks[0].errMsg, errNotifyPanicked.Error())
	got := store.report(r.ID)
	require.Nil(t, got.NotifiedAt)

	mail.panicOn = ""
	_, err = svc.NotifyOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"a@example.invalid", "b@example.invalid"}, mail.sent, "the retry reaches only the remainder")
	require.NotNil(t, store.report(r.ID).NotifiedAt)
}

type p5PanicMailer struct {
	panicOn string
	sent    []string
}

func (m *p5PanicMailer) Notify(_ context.Context, to, _, _ string) error {
	if to == m.panicOn {
		panic("synthetic mailer panic")
	}
	m.sent = append(m.sent, to)
	return nil
}

// A panic while scheduling does not stop the same tick from generating the
// queued reports.
func TestP5ReportJobPhasePanicStillGenerates(t *testing.T) {
	ctx := context.Background()
	store := newP5Store()
	now := sep2026.End().Add(SettleLag + time.Minute)
	svc := p5Service(t, store, nil, &now)
	r, err := svc.Request(ctx, 1, sep2026, false, nil, TriggerManual)
	require.NoError(t, err)
	store.schedulePanic = true
	job := NewJob(svc, time.Hour, time.Hour)
	var last time.Time
	require.NotPanics(t, func() { job.tick(&last) })
	require.Equal(t, StateDone, store.report(r.ID).State, "generation ran after the scheduling phase panicked")
}
