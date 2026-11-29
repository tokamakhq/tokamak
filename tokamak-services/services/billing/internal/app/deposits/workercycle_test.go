package deposits

// The operability suite for the background loops (plan §5 E3, E4, E5).
//
// It is an IN-PACKAGE test, unlike the rest of the deposit suite, and that is
// deliberate rather than convenient. What is under test here is the wrapper every
// loop runs inside and the choice of where a gauge's number comes from — neither
// is reachable through the exported surface, and both are exactly the kind of
// plumbing that "passes" while being wired to the wrong source. The money paths
// stay in the DB-backed `deposits_test` suite next door, where a real UNIQUE
// constraint is doing the work.
//
// Every fake here embeds its port as a nil interface, the pattern the HTTP
// suite's `listStore` uses: the methods a test does not name panic with a nil
// dereference instead of silently answering zero, so a fake is a specification
// of what the code under test is allowed to touch.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"tokamak/billing/internal/domain/billing"
)

// ─────────────────────────────────────────────────────────────────────────────
// Fakes
// ─────────────────────────────────────────────────────────────────────────────

// fakeLease runs the pass without a database. `held` makes it answer "the lease
// is somebody else's", which is the branch that never incremented its counter.
type fakeLease struct {
	held     bool
	err      error
	names    []string
	releases int
}

func (l *fakeLease) Owner() string { return "test-owner" }

func (l *fakeLease) Guarded(
	ctx context.Context, name string,
	_, _ time.Duration,
	_ func() time.Time,
	fn func(context.Context) error,
) (bool, error) {
	l.names = append(l.names, name)
	if l.err != nil {
		return false, l.err
	}
	if l.held {
		return false, nil
	}
	// The real Guarded releases the lease from a deferred call, so a panic in the
	// pass unwinds THROUGH it and the lease is freed anyway. Mirrored here, because
	// the recover's PLACEMENT — outside this call, not inside the pass — is what
	// makes that true, and a fake that returned before the defer would let a wrong
	// placement pass.
	defer func() { l.releases++ }()
	return true, fn(ctx)
}

// sweepStore is the deposit store the four passes read.
type sweepStore struct {
	billing.DepositStore

	page      []billing.Deposit
	pageErr   error
	pageCalls int

	inbox     []billing.PaymentEvent
	inboxErr  error
	inboxSeen int

	gauges     billing.DepositGaugeSnapshot
	gaugeErr   error
	gaugeCalls int
	outcomes   int
	watermarks map[billing.ProviderName]billing.DisputeDiscoveryWatermark
}

func (s *sweepStore) ListNonterminalDeposits(
	_ context.Context, _ billing.DepositSweepQuery) ([]billing.Deposit, error) {
	s.pageCalls++
	if s.pageErr != nil {
		return nil, s.pageErr
	}
	return s.page, nil
}

func (s *sweepStore) ListInboxEvents(
	_ context.Context, _ billing.InboxQuery) ([]billing.PaymentEvent, error) {
	s.inboxSeen++
	if s.inboxErr != nil {
		return nil, s.inboxErr
	}
	return s.inbox, nil
}

func (s *sweepStore) RecordReconcileOutcome(
	_ context.Context, _ string, _ int, _ time.Time, _ string) error {
	s.outcomes++
	return nil
}

func (s *sweepStore) DepositGauges(_ context.Context) (billing.DepositGaugeSnapshot, error) {
	s.gaugeCalls++
	if s.gaugeErr != nil {
		return billing.DepositGaugeSnapshot{}, s.gaugeErr
	}
	return s.gauges, nil
}

// The discovery pass's ports: a watermark the store keeps in memory, and a
// provider that declares DisputeListingByTime and can be made to fail its
// listing.
func (s *sweepStore) ReadDisputeDiscoveryWatermark(_ context.Context, p billing.ProviderName) (billing.DisputeDiscoveryWatermark, bool, error) {
	wm, ok := s.watermarks[p]
	return wm, ok, nil
}

func (s *sweepStore) PutDisputeDiscoveryWatermark(_ context.Context, wm billing.DisputeDiscoveryWatermark) error {
	if s.watermarks == nil {
		s.watermarks = map[billing.ProviderName]billing.DisputeDiscoveryWatermark{}
	}
	s.watermarks[wm.Provider] = wm
	return nil
}

type discoveringProvider struct {
	refusingProvider
	err   error
	calls *int
}

func (d discoveringProvider) Name() billing.ProviderName { return billing.ProviderAirwallex }
func (d discoveringProvider) Capabilities() billing.ProviderCapabilities {
	return billing.ProviderCapabilities{DisputeListingByTime: true}
}
func (d discoveringProvider) DiscoverDisputes(_ context.Context, _, _ time.Time) (billing.DisputeDiscovery, error) {
	*d.calls++
	if d.err != nil {
		return billing.DisputeDiscovery{}, d.err
	}
	return billing.DisputeDiscovery{Complete: true}, nil
}

// withDiscovery swaps the fixture's registry for one that also holds a
// provider the discovery pass runs for. The pass needs the dispute port too.
func (f *cycleFixture) withDiscovery(t *testing.T, listErr error) *int {
	t.Helper()
	calls := new(int)
	r, err := billing.NewProviderRegistry(billing.ProviderStripe, refusingProvider{},
		discoveringProvider{err: listErr, calls: calls})
	if err != nil {
		t.Fatal(err)
	}
	f.svc.providers = r
	// A watermark two hours behind the clock, so the pass has a window to list:
	// a FIRST pass initialises the watermark at the clock and lists nothing.
	f.store.watermarks = map[billing.ProviderName]billing.DisputeDiscoveryWatermark{
		billing.ProviderAirwallex: {Provider: billing.ProviderAirwallex, UpdatedAt: f.now.Add(-2 * time.Hour), Window: time.Hour},
	}
	return calls
}

// fakeDisputes and fakeRefunds cover the two gauge-publishing riders.
type fakeDisputes struct {
	billing.DisputeStore
	snap  billing.DisputeGaugeSnapshot
	err   error
	calls int
}

// ListDisputesForReread answers "nothing is due". The re-read pass is not what
// these tests are about — the GAUGES it publishes afterwards are, because those
// are the signals the early return used to strand.
func (d *fakeDisputes) ListDisputesForReread(
	_ context.Context, _ billing.DisputeRereadQuery) ([]billing.DisputeListing, error) {
	return nil, nil
}

func (d *fakeDisputes) DisputeGauges(_ context.Context) (billing.DisputeGaugeSnapshot, error) {
	d.calls++
	if d.err != nil {
		return billing.DisputeGaugeSnapshot{}, d.err
	}
	return d.snap, nil
}

type fakeRefunds struct {
	billing.RefundStore
	snap  billing.RefundGaugeSnapshot
	err   error
	calls int
}

func (r *fakeRefunds) ListRefundOrdersForResume(
	_ context.Context, _ billing.RefundOrderResumeQuery) ([]billing.RefundOrder, error) {
	return nil, nil
}

func (r *fakeRefunds) RefundGauges(_ context.Context) (billing.RefundGaugeSnapshot, error) {
	r.calls++
	if r.err != nil {
		return billing.RefundGaugeSnapshot{}, r.err
	}
	return r.snap, nil
}

// refusingProvider answers every read with a transient failure.
//
// The sweep's per-deposit visit is not what these tests are about, but a page row
// only reaches the age arithmetic if the pass actually visits it — so the visit
// has to happen and has to end somewhere harmless. A provider that refuses ends
// it in `recordReconcileFailure`, which touches one store method and moves no
// money.
type refusingProvider struct {
	billing.PaymentProvider
}

func (refusingProvider) Name() billing.ProviderName { return billing.ProviderStripe }
func (refusingProvider) Livemode() bool             { return false }
func (refusingProvider) Capabilities() billing.ProviderCapabilities {
	return billing.ProviderCapabilities{HostedSessions: true}
}
func (refusingProvider) IdempotencyPolicy() billing.IdempotencyPolicy {
	return billing.IdempotencyPolicy{MaxKeyLen: 255, RetentionWindow: 24 * time.Hour}
}
func (refusingProvider) ReadPayment(
	_ context.Context, _ string) (billing.ProviderPaymentFacts, error) {
	return billing.ProviderPaymentFacts{}, errors.New("provider unreachable")
}

// refusingRegistry is the one-member registry the fixture's service holds.
func refusingRegistry(t *testing.T) *billing.ProviderRegistry {
	t.Helper()
	r, err := billing.NewProviderRegistry(billing.ProviderStripe, refusingProvider{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// ─────────────────────────────────────────────────────────────────────────────
// Harness
// ─────────────────────────────────────────────────────────────────────────────

type cycleFixture struct {
	svc      *Service
	worker   *Worker
	metrics  *Metrics
	store    *sweepStore
	disputes *fakeDisputes
	refunds  *fakeRefunds
	lease    *fakeLease
	now      time.Time
}

func newCycleFixture(t *testing.T) *cycleFixture {
	t.Helper()
	f := &cycleFixture{
		metrics:  NewMetrics(),
		store:    &sweepStore{},
		disputes: &fakeDisputes{},
		refunds:  &fakeRefunds{},
		lease:    &fakeLease{},
		now:      time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC),
	}
	f.svc = &Service{
		store:     f.store,
		providers: refusingRegistry(t),
		disputes:  f.disputes,
		refunds:   f.refunds,
		cfg:       Config{ReturnBaseURL: "https://api.tokamak.test"}.withDefaults(),
		metrics:   f.metrics,
		now:       func() time.Time { return f.now },
	}
	f.worker = &Worker{
		svc:  f.svc,
		lock: f.lease,
		cfg:  WorkerConfig{}.withDefaults(),
		now:  func() time.Time { return f.now },
	}
	return f
}

func (f *cycleFixture) spec(job string) loopSpec {
	return loopSpec{
		name: "billing:" + job, job: job, kind: job,
		interval: time.Minute, atMostFor: time.Minute, atLeastFor: time.Second,
	}
}

// metricValue reads one collector's current value.
//
// Hand-rolled rather than `prometheus/testutil`, which would add a module to
// go.mod for one function. `Write` is the same interface the /metrics handler
// uses, so this reads exactly what an operator would scrape.
func metricValue(t *testing.T, m prometheus.Metric) float64 {
	t.Helper()
	var out dto.Metric
	if err := m.Write(&out); err != nil {
		t.Fatalf("read metric: %v", err)
	}
	switch {
	case out.Gauge != nil:
		return out.Gauge.GetValue()
	case out.Counter != nil:
		return out.Counter.GetValue()
	}
	t.Fatalf("metric is neither a gauge nor a counter: %v", out.String())
	return 0
}

func lastSuccess(t *testing.T, m *Metrics, job string) float64 {
	t.Helper()
	return metricValue(t, m.JobLastSuccess.WithLabelValues(job))
}

func panicCount(t *testing.T, m *Metrics, job string) float64 {
	t.Helper()
	return metricValue(t, m.JobPanics.WithLabelValues(job))
}

func gaugeOf(t *testing.T, g prometheus.Gauge) float64 {
	t.Helper()
	return metricValue(t, g)
}

// ─────────────────────────────────────────────────────────────────────────────
// E3 — a panicking pass must not take the process with it
// ─────────────────────────────────────────────────────────────────────────────

// TestACyclePanicIsContainedCountedAndTheLoopKeepsTicking is plan §5 E3.
//
// The loops run in their own goroutines inside the process that also serves
// billing's HTTP surface, and an unrecovered panic in a goroutine cannot be
// recovered by anyone else: it kills the program. One malformed deposit row
// therefore stopped the inbox drain, both sweeps and the auto top-up job — every
// moving part of the money machinery — and the only evidence was a restart.
//
// The test asserts all three properties the fix has to have: the panic does not
// escape, the loop runs again afterwards, and the panic is COUNTED by job. The
// last one is what separates the fix from a bare recover(): a loop that panics
// every tick is a total outage of the deposit machinery wearing the costume of a
// healthy process.
func TestACyclePanicIsContainedCountedAndTheLoopKeepsTicking(t *testing.T) {
	f := newCycleFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const wanted = 3
	calls := 0
	done := make(chan struct{})
	spec := f.spec(jobDepositScanFull)
	spec.interval = time.Millisecond

	go func() {
		defer close(done)
		f.worker.loop(ctx, spec, func(context.Context) error {
			calls++
			if calls >= wanted {
				cancel()
			}
			panic("a deposit row the sweep could not read")
		})
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop never returned; a panicking pass has hung or killed it")
	}

	// AT LEAST `wanted`, NOT EXACTLY. The callback cancels from inside the third
	// panic, and `loop`'s select then has both `ctx.Done()` and an already-fired
	// 1ms ticker ready — Go picks between ready cases at random, so a fourth pass
	// before the loop notices cancellation is lawful. Demanding exactly three
	// asserts the scheduler's choice rather than the property, which is the
	// definition of a flaky test.
	//
	// The property is: a panicking pass does not stop the loop, and every panic
	// is counted. Pinning the counter to `calls` rather than to a constant is
	// what keeps that second half exact — a swallowed panic still fails here.
	if calls < wanted {
		t.Fatalf("the pass ran %d times, want at least %d: a loop that stops after the first "+
			"panic has taken the deposit machinery down with one bad row", calls, wanted)
	}
	if got := panicCount(t, f.metrics, jobDepositScanFull); got != float64(calls) {
		t.Errorf("tokamak_billing_job_panics_total{job=%q} = %v, want %v (one per panicking pass)",
			jobDepositScanFull, got, float64(calls))
	}
	// Labelled by job, so "which loop is crash-looping" is answerable. A sibling's
	// series must not have moved.
	if got := panicCount(t, f.metrics, jobInboxDrain); got != 0 {
		t.Errorf("the drain's panic counter moved to %v; the label is not per-loop", got)
	}
	// A panicking cycle is not a successful one.
	if got := lastSuccess(t, f.metrics, jobDepositScanFull); got != 0 {
		t.Errorf("a panicking cycle stamped a success at %v", got)
	}
}

// TestAPanicLeavesTheLeaseReleasable pins where the recover sits.
//
// It has to be OUTSIDE the Guarded call: the panic then unwinds through it, its
// deferred release runs, and the lease is freed as though the pass had merely
// failed. Recovering inside the pass would also work for a panicking pass, but
// not for a panic raised by the lease code itself — and the lease is held for its
// full `atMostFor` if nothing releases it, which on the full sweep is half an
// hour of no deposit reconciliation at all.
func TestAPanicLeavesTheLeaseReleasable(t *testing.T) {
	f := newCycleFixture(t)
	f.worker.runCycle(context.Background(), f.spec(jobDepositScanFull),
		func(context.Context) error { panic("boom") })
	if len(f.lease.names) != 1 {
		t.Fatalf("the cycle took the lease %d times, want 1", len(f.lease.names))
	}
	// And the next cycle can take it again.
	f.worker.runCycle(context.Background(), f.spec(jobDepositScanFull),
		func(context.Context) error { return nil })
	if got := lastSuccess(t, f.metrics, jobDepositScanFull); got != float64(f.now.Unix()) {
		t.Errorf("the cycle after a panic did not record a success (%v)", got)
	}
}

// TestALeaseHeldElsewhereIncrementsSkippedLock closes the documented-but-dead
// label (plan §5 E4).
//
// `reconcile_sweeps_total{outcome="skipped_lock"}` has been documented since B3
// as the way to tell a sweep that never wins its lease from a healthy one, and
// nothing ever incremented it. Lock contention is real information — normal on N
// replicas, and a stuck lease when it is the only outcome a job records — so the
// branch increments rather than the documentation shrinking.
func TestALeaseHeldElsewhereIncrementsSkippedLock(t *testing.T) {
	f := newCycleFixture(t)
	f.lease.held = true
	spec := f.spec(jobDepositScanFull)
	spec.kind = string(ScanFull)

	f.worker.runCycle(context.Background(), spec, func(context.Context) error {
		t.Fatal("the pass ran while the lease was held elsewhere")
		return nil
	})

	got := metricValue(t, f.metrics.ReconcileSweeps.WithLabelValues(string(ScanFull), "skipped_lock"))
	if got != 1 {
		t.Errorf("reconcile_sweeps_total{kind=%q,outcome=\"skipped_lock\"} = %v, want 1",
			ScanFull, got)
	}
	// Losing the lease is not a success: the work did not happen here.
	if got := lastSuccess(t, f.metrics, jobDepositScanFull); got != 0 {
		t.Errorf("a skipped cycle stamped a success at %v", got)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// E4 — one failing query must not take four signals with it
// ─────────────────────────────────────────────────────────────────────────────

// TestAFailedDepositQueryStillRunsTheOtherPasses is plan §5 E4.
//
// The full sweep used to return at the first error, and the deposit sweep is
// first. A broken deposit query therefore skipped the inbox, dispute, freeze and
// refund passes — and each of those publishes a GAUGE. An unwritten gauge keeps
// its last value, so the dashboard went on reporting the last healthy numbers for
// four subsystems while none of them had run, and every alert stayed green during
// exactly the incident they exist for.
func TestAFailedDepositQueryStillRunsTheOtherPasses(t *testing.T) {
	f := newCycleFixture(t)
	f.store.pageErr = errors.New("deposits: relation does not exist")
	f.store.inbox = []billing.PaymentEvent{{
		ProviderEventID: "evt_stuck", Provider: "stripe", ReceivedAt: f.now.Add(-9 * time.Hour),
	}}
	f.disputes.snap = billing.DisputeGaugeSnapshot{
		OpenDisputes: 2, FrozenWallets: 1, OldestOpenedAt: f.now.Add(-72 * time.Hour),
	}
	f.refunds.snap = billing.RefundGaugeSnapshot{
		InFlight: 3, OldestCreatedAt: f.now.Add(-30 * time.Minute),
	}
	// The deposit figures come from a DIFFERENT query than the page, so a broken
	// page does not make them unknown.
	f.store.gauges = billing.DepositGaugeSnapshot{
		Nonterminal: 5, OldestCreatedAt: f.now.Add(-40 * time.Hour),
	}
	// An earlier healthy pass, so the assertion below is "the stale value was
	// KEPT" rather than "the series is empty" — a reset to zero would page for a
	// different reason and hide this one.
	f.svc.markJobSuccess(jobDepositSweep)
	before := lastSuccess(t, f.metrics, jobDepositSweep)
	f.now = f.now.Add(time.Hour)

	err := f.worker.fullSweepOnce(context.Background())
	if err == nil {
		t.Fatal("a sweep whose deposit query failed returned nil; the scheduler cannot " +
			"distinguish it from a clean run")
	}

	// The four signals the early return used to strand.
	if got := gaugeOf(t, f.metrics.StuckInboxEvents); got != 1 {
		t.Errorf("tokamak_billing_inbox_stuck_events = %v, want 1: the inbox pass did not run", got)
	}
	if got := gaugeOf(t, f.metrics.OpenDisputes); got != 2 {
		t.Errorf("tokamak_billing_disputes_open = %v, want 2: the dispute pass did not run", got)
	}
	if got := gaugeOf(t, f.metrics.FrozenWallets); got != 1 {
		t.Errorf("tokamak_billing_wallets_frozen_by_dispute = %v, want 1: the freeze signal "+
			"rides on the dispute pass and did not run", got)
	}
	if got := gaugeOf(t, f.metrics.RefundOrdersInFlight); got != 3 {
		t.Errorf("tokamak_billing_refund_orders_in_flight = %v, want 3: the refund pass did not run", got)
	}
	// And its own gauges, which the failing pass used to strand along with the
	// others: they are published from an aggregate the page's failure does not
	// touch, and they go out BEFORE the error is returned.
	if got := gaugeOf(t, f.metrics.NonterminalDeposits); got != 5 {
		t.Errorf("tokamak_billing_deposits_nonterminal = %v, want 5: the deposit gauges come "+
			"from a different query and must survive a broken page", got)
	}
	if f.store.inboxSeen != 1 || f.disputes.calls != 1 || f.refunds.calls != 1 {
		t.Errorf("passes ran inbox=%d disputes=%d refunds=%d, want 1 each",
			f.store.inboxSeen, f.disputes.calls, f.refunds.calls)
	}

	// The liveness stamps: three advanced, the failed one did not.
	if got := lastSuccess(t, f.metrics, jobDepositSweep); got != before {
		t.Errorf("the failed deposit pass stamped %v, want the stale %v: a job that failed "+
			"must not report a fresh success, or nothing can tell a stale gauge from a good one",
			got, before)
	}
	for _, job := range []string{jobInboxSweep, jobDisputeSweep, jobRefundOrderSweep} {
		if got := lastSuccess(t, f.metrics, job); got != float64(f.now.Unix()) {
			t.Errorf("last_success_timestamp_seconds{job=%q} = %v, want %v",
				job, got, float64(f.now.Unix()))
		}
	}
}

// TestEveryPassErrorIsCollected pins the "all of them" half of E4.
//
// First-wins is not enough. "The deposit query failed" and "the deposit query
// AND the dispute re-read AND the refund resume failed" are a bad row and a
// database that is gone, they need different responses, and a joined error is the
// only place that difference survives — the gauges cannot carry it, because the
// passes that failed are exactly the ones that published nothing.
func TestEveryPassErrorIsCollected(t *testing.T) {
	f := newCycleFixture(t)
	f.store.pageErr = errors.New("deposit page is broken")
	f.store.inboxErr = errors.New("inbox listing is broken")
	f.disputes.err = errors.New("dispute gauges are broken")
	f.refunds.err = errors.New("refund gauges are broken")
	f.withDiscovery(t, errors.New("dispute listing is broken"))

	err := f.worker.fullSweepOnce(context.Background())
	if err == nil {
		t.Fatal("five failed passes returned nil")
	}
	for _, want := range []string{
		"deposit page is broken",
		"inbox listing is broken",
		"dispute gauges are broken",
		"dispute listing is broken",
		"refund gauges are broken",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the joined error does not mention %q:\n%s", want, err.Error())
		}
	}
	for _, job := range []string{jobDepositSweep, jobInboxSweep, jobDisputeSweep, jobDisputeDiscovery, jobRefundOrderSweep} {
		if got := lastSuccess(t, f.metrics, job); got != 0 {
			t.Errorf("job %q stamped a success (%v) on a pass that failed", job, got)
		}
	}
}

// TestAFailedDiscoveryPassIsIsolatedAndUnstamped pins E4 for the pass plan §5.7
// added: the provider's listing fails, the other passes still run and stamp,
// the discovery job does not, and its failure is in the joined error.
func TestAFailedDiscoveryPassIsIsolatedAndUnstamped(t *testing.T) {
	f := newCycleFixture(t)
	listed := f.withDiscovery(t, errors.New("airwallex dispute listing is down"))
	f.svc.markJobSuccess(jobDisputeDiscovery)
	before := lastSuccess(t, f.metrics, jobDisputeDiscovery)
	f.now = f.now.Add(time.Hour)

	err := f.worker.fullSweepOnce(context.Background())
	if err == nil || !strings.Contains(err.Error(), "airwallex dispute listing is down") {
		t.Fatalf("a failed discovery pass must fail the sweep and be named, got %v", err)
	}
	if *listed != 1 {
		t.Errorf("listed %d times, want 1", *listed)
	}
	if got := lastSuccess(t, f.metrics, jobDisputeDiscovery); got != before {
		t.Errorf("the failed discovery pass stamped %v, want the stale %v", got, before)
	}
	for _, job := range []string{jobDepositSweep, jobInboxSweep, jobDisputeSweep, jobRefundOrderSweep} {
		if got := lastSuccess(t, f.metrics, job); got != float64(f.now.Unix()) {
			t.Errorf("last_success_timestamp_seconds{job=%q} = %v, want %v: the other passes must still run",
				job, got, float64(f.now.Unix()))
		}
	}
	if f.store.inboxSeen != 1 || f.disputes.calls != 1 || f.refunds.calls != 1 {
		t.Errorf("passes ran inbox=%d disputes=%d refunds=%d, want 1 each",
			f.store.inboxSeen, f.disputes.calls, f.refunds.calls)
	}
}

// TestACleanSweepStampsEveryPass is the other side of the staleness signal: the
// timestamps have to MOVE on a healthy run, or the alert is a permanent page.
func TestACleanSweepStampsEveryPass(t *testing.T) {
	f := newCycleFixture(t)
	listed := f.withDiscovery(t, nil)
	if err := f.worker.fullSweepOnce(context.Background()); err != nil {
		t.Fatalf("a clean sweep returned %v", err)
	}
	for _, job := range []string{jobDepositSweep, jobInboxSweep, jobDisputeSweep, jobDisputeDiscovery, jobRefundOrderSweep} {
		if got := lastSuccess(t, f.metrics, job); got != float64(f.now.Unix()) {
			t.Errorf("last_success_timestamp_seconds{job=%q} = %v, want %v",
				job, got, float64(f.now.Unix()))
		}
	}
	if *listed != 1 {
		t.Errorf("the discovery pass listed %d times, want 1: the clean stamp must come from a pass that RAN", *listed)
	}
	// And the loop-level stamp, which says the whole cycle came back clean.
	f.worker.runCycle(context.Background(), f.spec(jobDepositScanFull), f.worker.fullSweepOnce)
	if got := lastSuccess(t, f.metrics, jobDepositScanFull); got != float64(f.now.Unix()) {
		t.Errorf("the loop-level stamp for %q is %v, want %v",
			jobDepositScanFull, got, float64(f.now.Unix()))
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// E5 — the oldest-deposit gauge must not exclude the oldest deposits
// ─────────────────────────────────────────────────────────────────────────────

// depositOnPage builds a nonterminal deposit the sweep will visit.
func depositOnPage(id string, created time.Time) billing.Deposit {
	return billing.Deposit{
		DepositID:         id,
		Provider:          billing.ProviderStripe,
		PaymentStatus:     billing.PaymentCheckoutCreated,
		ProviderSessionID: "cs_" + id,
		CreatedAt:         created,
	}
}

// TestTheAgeGaugeComesFromTheAggregateNotThePage is plan §5 E5.
//
// The sweep walks a LIMITed page ordered by backoff deadline. A per-deposit
// exponential backoff makes "oldest" and "next due" OPPOSED orderings — the
// oldest deposit has failed the most times, so it carries the largest deadline
// and sorts last — so under a backlog the oldest rows are precisely the ones the
// page does not contain. A gauge computed from the page therefore reports the age
// of the NEWEST nonterminal deposits, and reports it as the oldest: the age
// signal systematically misses the rows it exists to find, and it does so at the
// moment the backlog makes it matter.
func TestTheAgeGaugeComesFromTheAggregateNotThePage(t *testing.T) {
	f := newCycleFixture(t)
	// The page: three young deposits, which is all the LIMIT had room for.
	f.store.page = []billing.Deposit{
		depositOnPage("young-a", f.now.Add(-30*time.Minute)),
		depositOnPage("young-b", f.now.Add(-20*time.Minute)),
		depositOnPage("young-c", f.now.Add(-10*time.Minute)),
	}
	// The truth: nine nonterminal deposits, and the oldest — eleven days of a
	// customer's payment going nowhere — is off the page.
	oldest := 11 * 24 * time.Hour
	f.store.gauges = billing.DepositGaugeSnapshot{
		Nonterminal:     9,
		OldestCreatedAt: f.now.Add(-oldest),
	}

	res, err := f.svc.Scan(context.Background(), ScanOptions{
		Kind: ScanFull, Limit: 3, AlertAfter: 6 * time.Hour,
	})
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.Visited != 3 {
		t.Fatalf("the pass visited %d deposits, want its page of 3", res.Visited)
	}
	if got := gaugeOf(t, f.metrics.OldestNonterminalAgeSeconds); got != oldest.Seconds() {
		t.Errorf("tokamak_billing_deposits_oldest_nonterminal_age_seconds = %v, want %v: the "+
			"gauge is being computed from the sweep's page, which cannot contain the oldest "+
			"deposits when there is a backlog (the page's own oldest is %v)",
			got, oldest.Seconds(), (30 * time.Minute).Seconds())
	}
	if got := gaugeOf(t, f.metrics.NonterminalDeposits); got != 9 {
		t.Errorf("tokamak_billing_deposits_nonterminal = %v, want 9: a count taken off a capped "+
			"page stops growing at the cap and reports a healthy number for an unhealthy backlog", got)
	}
	if f.store.gaugeCalls != 1 {
		t.Errorf("the aggregate was read %d times, want exactly 1 per full sweep", f.store.gaugeCalls)
	}
}

// TestTheShortScanPublishesNoGauges pins the one thing that must NOT change: the
// responsive pass sees a filtered subset, so its figures would be a fraction of
// the truth, and a gauge that alternates between the real number and a fraction
// of it is worse than no gauge.
func TestTheShortScanPublishesNoGauges(t *testing.T) {
	f := newCycleFixture(t)
	f.store.gauges = billing.DepositGaugeSnapshot{Nonterminal: 9}
	if _, err := f.svc.Scan(context.Background(), ScanOptions{
		Kind: ScanShort, Limit: 3, AlertAfter: time.Hour,
	}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if f.store.gaugeCalls != 0 {
		t.Errorf("the short scan read the gauge aggregate %d times, want 0", f.store.gaugeCalls)
	}
}

// TestParkedDepositsAppearOnTheirOwnGauges is the second half of E5.
//
// Parking takes a deposit out of every automatic sweep, which is right: an alert
// that fires every fifteen minutes about a condition only a person can change is
// an alert that gets filtered. But it also took the deposit out of every GAUGE,
// so the one deposit guaranteed to need a human was the one nothing counted —
// invisible to the count, to the age gauge and to every alert built on them.
func TestParkedDepositsAppearOnTheirOwnGauges(t *testing.T) {
	f := newCycleFixture(t)
	parkedFor := 4 * 24 * time.Hour
	f.store.gauges = billing.DepositGaugeSnapshot{
		Nonterminal:    0,
		Parked:         2,
		OldestParkedAt: f.now.Add(-parkedFor),
	}
	if _, err := f.svc.Scan(context.Background(), ScanOptions{
		Kind: ScanFull, Limit: 100, AlertAfter: 6 * time.Hour,
	}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if got := gaugeOf(t, f.metrics.ParkedDeposits); got != 2 {
		t.Errorf("tokamak_billing_deposits_parked = %v, want 2", got)
	}
	if got := gaugeOf(t, f.metrics.OldestParkedAgeSeconds); got != parkedFor.Seconds() {
		t.Errorf("tokamak_billing_deposits_oldest_parked_age_seconds = %v, want %v",
			got, parkedFor.Seconds())
	}
	// The two sets partition the unfinished deposits: a parked row must not also
	// be counted as nonterminal, or the machine looks like it is still working on
	// something it has given up on.
	if got := gaugeOf(t, f.metrics.NonterminalDeposits); got != 0 {
		t.Errorf("tokamak_billing_deposits_nonterminal = %v, want 0", got)
	}
}

// TestAFailedAggregateLeavesTheGaugesAloneAndFailsThePass keeps the fix from
// introducing the defect plan §5 E1 describes in core.
//
// A failed count must not publish zero. Zeroes on these gauges silently resolve
// every "money is outstanding" alert, which is the most dangerous thing a
// monitoring path can do: it is indistinguishable from the problem being fixed.
// So the gauges keep their last values, the error travels back, and the pass
// records no success — which is what the timestamp beside them is for.
func TestAFailedAggregateLeavesTheGaugesAloneAndFailsThePass(t *testing.T) {
	f := newCycleFixture(t)
	f.store.gauges = billing.DepositGaugeSnapshot{Nonterminal: 7, Parked: 2,
		OldestCreatedAt: f.now.Add(-8 * time.Hour), OldestParkedAt: f.now.Add(-time.Hour)}
	if _, err := f.svc.Scan(context.Background(), ScanOptions{
		Kind: ScanFull, Limit: 10, AlertAfter: 6 * time.Hour,
	}); err != nil {
		t.Fatalf("the healthy pass failed: %v", err)
	}

	f.store.gaugeErr = errors.New("aggregate query failed")
	if _, err := f.svc.Scan(context.Background(), ScanOptions{
		Kind: ScanFull, Limit: 10, AlertAfter: 6 * time.Hour,
	}); err == nil {
		t.Fatal("a sweep that could not read its gauges returned nil, so its liveness stamp " +
			"would advance and the stale gauges would look fresh")
	}
	if got := gaugeOf(t, f.metrics.NonterminalDeposits); got != 7 {
		t.Errorf("tokamak_billing_deposits_nonterminal = %v after a failed read, want the "+
			"retained 7 (a published zero resolves every outstanding-money alert)", got)
	}
	if got := gaugeOf(t, f.metrics.ParkedDeposits); got != 2 {
		t.Errorf("tokamak_billing_deposits_parked = %v after a failed read, want the retained 2", got)
	}
	if got := metricValue(t,
		f.metrics.ReconcileSweeps.WithLabelValues(string(ScanFull), "gauge_error")); got != 1 {
		t.Errorf("reconcile_sweeps_total{kind=\"full\",outcome=\"gauge_error\"} = %v, want 1", got)
	}
}

// TestAStoreWithoutTheAggregatePortFallsBackToThePage pins the optional port's
// off-position. A store that predates the aggregate keeps the old behaviour
// rather than crashing or publishing nothing — wrong-but-unchanged, which is what
// an optional port has to mean when the thing it feeds is an alert.
func TestAStoreWithoutTheAggregatePortFallsBackToThePage(t *testing.T) {
	f := newCycleFixture(t)
	f.store.page = []billing.Deposit{depositOnPage("only", f.now.Add(-2*time.Hour))}
	f.svc.store = gaugelessStore{inner: f.store}
	if _, err := f.svc.Scan(context.Background(), ScanOptions{
		Kind: ScanFull, Limit: 10, AlertAfter: 6 * time.Hour,
	}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if got := gaugeOf(t, f.metrics.OldestNonterminalAgeSeconds); got != (2 * time.Hour).Seconds() {
		t.Errorf("the fallback published %v, want the page's own %v",
			got, (2 * time.Hour).Seconds())
	}
}

// gaugelessStore hides the aggregate port from the fake without hiding the rest.
//
// It wraps rather than embeds `*sweepStore` as an interface value, because a
// struct that embedded the concrete fake would inherit its DepositGauges method
// and satisfy the very port the test needs it not to satisfy.
type gaugelessStore struct {
	// The embedded nil answers every method the sweep does not call, as elsewhere
	// in this file.
	billing.DepositStore
	inner *sweepStore
}

func (g gaugelessStore) ListNonterminalDeposits(
	ctx context.Context, q billing.DepositSweepQuery) ([]billing.Deposit, error) {
	return g.inner.ListNonterminalDeposits(ctx, q)
}

func (g gaugelessStore) RecordReconcileOutcome(
	ctx context.Context, id string, attempts int, next time.Time, lastErr string) error {
	return g.inner.RecordReconcileOutcome(ctx, id, attempts, next, lastErr)
}

func (g gaugelessStore) ReadDeposit(ctx context.Context, id string) (billing.Deposit, error) {
	return g.inner.ReadDeposit(ctx, id)
}

// TestASweepThatFailedTwiceSaysSo.
//
// The two failures a full sweep can have are independent: individual deposits
// that would not reconcile, and a gauge aggregate that would not read. They were
// written to one `outcome` variable last-write-wins, so a pass that suffered both
// recorded only `gauge_error` — and the half that matters more, that customer
// payments went unreconciled, disappeared from the series entirely.
func TestASweepThatFailedTwiceSaysSo(t *testing.T) {
	gaugeErr := errors.New("aggregate query failed")

	for _, tc := range []struct {
		name     string
		failed   int
		gaugeErr error
		want     string
	}{
		{"a clean pass", 0, nil, "ok"},
		{"deposits that would not reconcile", 3, nil, "partial"},
		{"a gauge that would not read", 0, gaugeErr, "gauge_error"},
		{"both, and neither hides the other", 3, gaugeErr, "partial_gauge_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sweepOutcome(tc.failed, tc.gaugeErr); got != tc.want {
				t.Errorf("sweepOutcome(%d, %v) = %q, want %q", tc.failed, tc.gaugeErr, got, tc.want)
			}
		})
	}
}
