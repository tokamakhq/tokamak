package billingcharge

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"tokamak/contract/billingcontract"
)

// ── Fakes ───────────────────────────────────────────────────────────────────
//
// memRepo models the ONE property the dispatcher's correctness rests on: the
// claim, and the fence on the claim. A fake that ignored claim_generation would
// let every fenced-out test pass by accident, which is the opposite of useful —
// the whole reason MarkDelivered is fenced is that a worker whose lease expired
// cannot prove its own send is the one that landed.

var testNow = time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)

type memRepo struct {
	rows map[uuid.UUID]*Row

	claimCalls int
	failGet    error

	// failPending, failOldest and failDLQ break the three backlog queries
	// INDEPENDENTLY, because they are three separate statements in production and
	// the whole point of E1 is that a failure of any one of them must not publish a
	// figure of zero on a money gauge.
	failPending error
	failOldest  error
	failDLQ     error
}

func newMemRepo() *memRepo { return &memRepo{rows: map[uuid.UUID]*Row{}} }

func (r *memRepo) Append(_ context.Context, row Row) error {
	if _, ok := r.rows[row.ExecutionID]; ok {
		return ErrAlreadyQueued
	}
	copyRow := row
	r.rows[row.ExecutionID] = &copyRow
	return nil
}

// ClaimBatch bumps the claim generation, which is what makes the exclusion outlive
// the transaction (and what a stale worker's fenced write then fails against).
func (r *memRepo) ClaimBatch(_ context.Context, owner string, now, until time.Time, limit int) ([]Row, error) {
	r.claimCalls++
	var out []Row
	for _, row := range r.rows {
		if row.Terminal() {
			continue
		}
		if row.NextAttemptAt.After(now) {
			continue
		}
		if row.ClaimUntil != nil && row.ClaimUntil.After(now) {
			continue
		}
		row.ClaimGeneration++
		o, u := owner, until
		row.ClaimedBy, row.ClaimUntil = &o, &u
		out = append(out, *row)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *memRepo) MarkDelivered(_ context.Context, id uuid.UUID, gen int64, at time.Time) (bool, error) {
	row, ok := r.rows[id]
	if !ok || row.ClaimGeneration != gen || row.Terminal() {
		return false, nil
	}
	t := at
	row.DispatchedAt = &t
	row.ClaimedBy, row.ClaimUntil = nil, nil
	return true, nil
}

func (r *memRepo) RecordFailure(_ context.Context, id uuid.UUID, gen int64, reason string, next time.Time) (bool, error) {
	row, ok := r.rows[id]
	if !ok || row.ClaimGeneration != gen || row.Terminal() {
		return false, nil
	}
	row.Attempts++
	row.LastError = reason
	row.NextAttemptAt = next
	row.ClaimedBy, row.ClaimUntil = nil, nil
	return true, nil
}

func (r *memRepo) DeadLetter(_ context.Context, id uuid.UUID, gen int64, reason string, at time.Time) (bool, error) {
	row, ok := r.rows[id]
	if !ok || row.ClaimGeneration != gen || row.Terminal() {
		return false, nil
	}
	t := at
	row.DeadLetteredAt = &t
	row.DeadLetterReason = reason
	row.ClaimedBy, row.ClaimUntil = nil, nil
	return true, nil
}

func (r *memRepo) Get(_ context.Context, id uuid.UUID) (*Row, error) {
	if r.failGet != nil {
		return nil, r.failGet
	}
	row, ok := r.rows[id]
	if !ok {
		return nil, nil
	}
	out := *row
	return &out, nil
}

func (r *memRepo) Requeue(_ context.Context, id uuid.UUID, at time.Time) (bool, error) {
	row, ok := r.rows[id]
	if !ok || row.DeadLetteredAt == nil {
		return false, nil
	}
	row.DeadLetteredAt, row.DeadLetterReason = nil, ""
	row.Attempts, row.LastError = 0, ""
	row.NextAttemptAt = at
	row.ClaimGeneration++
	return true, nil
}

func (r *memRepo) PendingCount(context.Context) (int64, error) {
	if r.failPending != nil {
		return 0, r.failPending
	}
	var n int64
	for _, row := range r.rows {
		if !row.Terminal() {
			n++
		}
	}
	return n, nil
}

func (r *memRepo) OldestPendingAge(_ context.Context, now time.Time) (time.Duration, error) {
	if r.failOldest != nil {
		return 0, r.failOldest
	}
	var oldest time.Duration
	for _, row := range r.rows {
		if row.Terminal() {
			continue
		}
		if age := now.Sub(row.CreatedAt); age > oldest {
			oldest = age
		}
	}
	return oldest, nil
}

func (r *memRepo) DeadLetterCount(context.Context) (int64, error) {
	if r.failDLQ != nil {
		return 0, r.failDLQ
	}
	var n int64
	for _, row := range r.rows {
		if row.DeadLetteredAt != nil {
			n++
		}
	}
	return n, nil
}

// stubResolver answers a scripted sequence, so a test can say "fail twice then
// succeed" without a bespoke type per case.
type stubResolver struct {
	errs  []error
	calls int
	seen  []Envelope
}

func (s *stubResolver) Resolve(_ context.Context, e Envelope) error {
	s.seen = append(s.seen, e)
	i := s.calls
	s.calls++
	if i < len(s.errs) {
		return s.errs[i]
	}
	return nil
}

type openGate struct{ on bool }

func (g openGate) DeliveryEnabled() bool { return g.on }

type stubClock struct{ at time.Time }

func (c *stubClock) Now() time.Time { return c.at }

// refusal is a peer answer the transport has proved terminal.
type refusal struct{ code string }

func (r refusal) Error() string   { return "billing refused: " + r.code }
func (r refusal) Permanent() bool { return true }

// ── Helpers ─────────────────────────────────────────────────────────────────

func validRow(created time.Time) Row {
	exec, charge := uuid.New(), uuid.New()
	return Row{
		ExecutionID:      exec,
		ChargeEventID:    charge,
		BillingSubjectID: "org_0123456789abcdef",
		Resolution:       billingcontract.ResolutionCapture,
		FenceToken:       1,
		Envelope: Envelope{
			Version:          EnvelopeVersion,
			ChargeEventID:    charge.String(),
			ExecutionID:      exec.String(),
			Currency:         "USD",
			Resolution:       string(billingcontract.ResolutionCapture),
			RatedActualKnown: true,
			RatedActual:      "1.000000000000",
			CustomerCharge:   "1.000000000000",
			AuthorizedAmount: "2.000000000000",
			LossKind:         string(billingcontract.LossNone),
			LossAmount:       "0.000000000000",
			LossEstimate:     "0.000000000000",
			ExposureBound:    "0.000000000000",
			FenceToken:       1,
			OperationEpoch:   created,
			OccurredAt:       created,
			OpID:             uuid.New().String(),
		},
		NextAttemptAt: created,
		CreatedAt:     created,
	}
}

func testDispatcher(repo Repository, res Resolver, clock Clock, cfg DispatcherConfig) *Dispatcher {
	return NewDispatcher(repo, res, openGate{on: true}, clock, "worker-1", cfg, zerolog.Nop())
}

// ── Tests ───────────────────────────────────────────────────────────────────

// TestDeliveredOnlyOnABillingSuccess.
//
// The Resolver contract is "nil only on a 2xx", and the dispatcher's job is to
// honour it: a row marked delivered that billing did not apply leaves a hold
// standing or a charge untaken with a row that says otherwise.
func TestDeliveredOnlyOnABillingSuccess(t *testing.T) {
	repo := newMemRepo()
	row := validRow(testNow)
	if err := repo.Append(context.Background(), row); err != nil {
		t.Fatalf("append: %v", err)
	}
	clock := &stubClock{at: testNow}
	d := testDispatcher(repo, &stubResolver{}, clock, DispatcherConfig{})

	out, err := d.DispatchPending(context.Background())
	if err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if out.Delivered != 1 || out.Pending != 0 {
		t.Fatalf("want one delivery and an empty backlog, got %+v", out)
	}
	if repo.rows[row.ExecutionID].DispatchedAt == nil {
		t.Fatal("the row was not marked delivered")
	}

	// A delivered row is TERMINAL: the next pass must not send it again.
	out2, err := d.DispatchPending(context.Background())
	if err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if out2.Delivered != 0 {
		t.Fatalf("a delivered resolution was re-sent: %+v", out2)
	}
}

// TestTheEnvelopeIsSentBYTE-IDENTICALLY, which is AT-19b/AT-I11a.
//
// Nothing downstream re-derives a resolution at delivery time: current attempt
// state changes after settlement, so a re-derived envelope could silently differ
// from one already delivered — and ADR-0001 AZ-22a is licensed to evaluate fence
// precedence BEFORE payload equality only because a lower fence proves a
// fenced-out writer rather than an artefact of re-derivation.
func TestTheEnvelopeIsSentByteIdentically(t *testing.T) {
	repo := newMemRepo()
	row := validRow(testNow)
	// Two failures, then success: three sends of the same stored bytes.
	res := &stubResolver{errs: []error{errors.New("503"), errors.New("timeout")}}
	if err := repo.Append(context.Background(), row); err != nil {
		t.Fatalf("append: %v", err)
	}
	clock := &stubClock{at: testNow}
	d := testDispatcher(repo, res, clock, DispatcherConfig{BackoffBase: time.Second, MaxAttempts: 5})

	for i := 0; i < 3; i++ {
		if _, err := d.DispatchPending(context.Background()); err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
		clock.at = clock.at.Add(time.Hour)
	}
	if res.calls != 3 {
		t.Fatalf("the envelope was sent %d times, want 3", res.calls)
	}
	for i, got := range res.seen[1:] {
		if got != res.seen[0] {
			t.Fatalf("delivery %d differed from the first; every delivery sends the STORED "+
				"bytes (AT-19b)", i+1)
		}
	}
	if repo.rows[row.ExecutionID].DispatchedAt == nil {
		t.Fatal("the third send succeeded and was not recorded")
	}
}

// TestBackoffIsDeterministicAndCapped.
//
// The schedule is stored on the row, so a worker computing a random delay would
// write a next_attempt_at another worker cannot reason about — and the operator
// queue's "when will this retry" column would be a guess.
func TestBackoffIsDeterministicAndCapped(t *testing.T) {
	d := testDispatcher(newMemRepo(), &stubResolver{}, &stubClock{at: testNow},
		DispatcherConfig{BackoffBase: 5 * time.Second, BackoffMax: time.Minute})
	want := []time.Duration{
		5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second,
		time.Minute, time.Minute, time.Minute,
	}
	for attempts, exp := range want {
		if got := d.backoff(attempts); got != exp {
			t.Errorf("backoff(%d) = %s, want %s", attempts, got, exp)
		}
	}
}

// TestAPermanentRefusalSkipsTheRetryScheduleEntirely.
//
// A `noncanonical_payload` or a `capture_conflict` is a statement about the STORED
// envelope, and the envelope is immutable — so every retry produces the identical
// refusal forever. Those rows go straight to the DLQ where a human sees them,
// instead of consuming the backoff schedule and hiding behind a lag metric that
// only counts age.
func TestAPermanentRefusalSkipsTheRetryScheduleEntirely(t *testing.T) {
	repo := newMemRepo()
	row := validRow(testNow)
	if err := repo.Append(context.Background(), row); err != nil {
		t.Fatalf("append: %v", err)
	}
	res := &stubResolver{errs: []error{refusal{code: "noncanonical_payload"}}}
	d := testDispatcher(repo, res, &stubClock{at: testNow},
		DispatcherConfig{MaxAttempts: 12})

	out, err := d.DispatchPending(context.Background())
	if err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if out.DeadLettered != 1 || out.Deferred != 0 {
		t.Fatalf("a permanent refusal must be parked on the FIRST failure, got %+v", out)
	}
	stored := repo.rows[row.ExecutionID]
	if stored.DeadLetteredAt == nil {
		t.Fatal("the row was not parked")
	}
	if stored.DeadLetterReason == "" {
		t.Fatal("a parked row must carry its reason: an unexplained park is a money message " +
			"an operator cannot triage")
	}
	if out.DLQDepth != 1 {
		t.Errorf("DLQ depth = %d, want 1 — the standing depth is what an alert reads, because "+
			"the page fires once on entry", out.DLQDepth)
	}
}

// TestATransportFailureIsNotPermanent is the other half, and getting it wrong the
// other way would dead-letter every resolution during a peer restart.
func TestATransportFailureIsNotPermanent(t *testing.T) {
	repo := newMemRepo()
	row := validRow(testNow)
	if err := repo.Append(context.Background(), row); err != nil {
		t.Fatalf("append: %v", err)
	}
	res := &stubResolver{errs: []error{fmt.Errorf("dial tcp: connection refused")}}
	d := testDispatcher(repo, res, &stubClock{at: testNow},
		DispatcherConfig{BackoffBase: time.Second, MaxAttempts: 12})

	out, err := d.DispatchPending(context.Background())
	if err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if out.Deferred != 1 || out.DeadLettered != 0 {
		t.Fatalf("a transport failure must be deferred, not parked: %+v", out)
	}
	stored := repo.rows[row.ExecutionID]
	if stored.Attempts != 1 || !stored.NextAttemptAt.After(testNow) {
		t.Fatalf("the backoff was not recorded on the row: %+v", stored)
	}
	// The claim was RELEASED, so the next pass can pick the row up rather than
	// waiting for the lease to expire.
	if stored.ClaimUntil != nil {
		t.Error("a deferred row must release its claim")
	}
}

// TestTheDLQCatchesAnExhaustedRetrySchedule.
//
// MaxAttempts zero would disable the DLQ, which is NOT the safe default: a
// resolution that can never be delivered would then retry forever behind a lag
// metric — the "alert nobody looks at" failure in slow motion.
func TestTheDLQCatchesAnExhaustedRetrySchedule(t *testing.T) {
	repo := newMemRepo()
	row := validRow(testNow)
	if err := repo.Append(context.Background(), row); err != nil {
		t.Fatalf("append: %v", err)
	}
	errs := make([]error, 10)
	for i := range errs {
		errs[i] = errors.New("503")
	}
	res := &stubResolver{errs: errs}
	clock := &stubClock{at: testNow}
	d := testDispatcher(repo, res, clock,
		DispatcherConfig{BackoffBase: time.Second, BackoffMax: time.Second, MaxAttempts: 3})

	var parked bool
	for i := 0; i < 5; i++ {
		out, err := d.DispatchPending(context.Background())
		if err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
		if out.DeadLettered == 1 {
			parked = true
			if i != 2 {
				t.Errorf("parked on pass %d; with MaxAttempts 3 it must park on the third "+
					"failure", i)
			}
			break
		}
		clock.at = clock.at.Add(time.Hour)
	}
	if !parked {
		t.Fatal("the row was never dead-lettered, so it would retry forever")
	}
	if res.calls != 3 {
		t.Errorf("the envelope was sent %d times, want exactly MaxAttempts=3", res.calls)
	}
}

// TestAClaimExcludesASecondWorkerUntilItExpires.
//
// FOR UPDATE SKIP LOCKED alone serialises one PASS, and the pass ends when the
// transaction commits — so two replicas whose passes do not overlap would both
// pick up the same row and both send it. The claim is what makes the exclusion
// outlive the transaction, and it EXPIRES so a worker that dies mid-send does not
// park the row forever.
func TestAClaimExcludesASecondWorkerUntilItExpires(t *testing.T) {
	repo := newMemRepo()
	row := validRow(testNow)
	if err := repo.Append(context.Background(), row); err != nil {
		t.Fatalf("append: %v", err)
	}

	// Worker A claims and its send hangs (no result recorded).
	claimed, err := repo.ClaimBatch(context.Background(), "worker-A", testNow,
		testNow.Add(2*time.Minute), 10)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("worker A must claim the row (n=%d err=%v)", len(claimed), err)
	}

	// Worker B, one second later, sees nothing.
	res := &stubResolver{}
	b := NewDispatcher(repo, res, openGate{on: true}, &stubClock{at: testNow.Add(time.Second)},
		"worker-B", DispatcherConfig{ClaimLease: 2 * time.Minute}, zerolog.Nop())
	out, err := b.DispatchPending(context.Background())
	if err != nil {
		t.Fatalf("worker B: %v", err)
	}
	if out.Delivered != 0 || res.calls != 0 {
		t.Fatalf("a live claim must exclude the second worker: %+v", out)
	}

	// Once the claim EXPIRES, worker B takes it — and worker A's stale write is then
	// fenced out, which is the property that keeps a dead worker from reporting a
	// delivery it cannot prove.
	b2 := NewDispatcher(repo, res, openGate{on: true}, &stubClock{at: testNow.Add(3 * time.Minute)},
		"worker-B", DispatcherConfig{ClaimLease: 2 * time.Minute}, zerolog.Nop())
	out2, err := b2.DispatchPending(context.Background())
	if err != nil {
		t.Fatalf("worker B after expiry: %v", err)
	}
	if out2.Delivered != 1 {
		t.Fatalf("an expired claim must be re-claimable: %+v", out2)
	}
	staleGen := claimed[0].ClaimGeneration
	ok, err := repo.MarkDelivered(context.Background(), row.ExecutionID, staleGen,
		testNow.Add(4*time.Minute))
	if err != nil {
		t.Fatalf("MarkDelivered: %v", err)
	}
	if ok {
		t.Fatal("worker A's stale write matched; a worker whose claim was taken over cannot " +
			"prove its own send is the one that landed, so its write must match zero rows")
	}
}

// TestAMalformedStoredEnvelopeIsParkedRatherThanSent.
//
// A malformed envelope is not a transport problem and retrying it is not a
// recovery: the row is immutable, so every retry produces the identical refusal.
func TestAMalformedStoredEnvelopeIsParkedRatherThanSent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(*Row)
	}{
		{"a zero fence token", func(r *Row) { r.FenceToken, r.Envelope.FenceToken = 0, 0 }},
		{"no charge event", func(r *Row) { r.ChargeEventID = uuid.Nil }},
		{"a shadow resolution", func(r *Row) {
			r.Resolution = billingcontract.ResolutionShadowObservation
			r.Envelope.Resolution = string(billingcontract.ResolutionShadowObservation)
		}},
		{"an envelope from another version", func(r *Row) { r.Envelope.Version = 99 }},
		{"an envelope stamped for another attempt", func(r *Row) {
			r.Envelope.ExecutionID = uuid.New().String()
		}},
		{"a fence the row and the payload disagree about", func(r *Row) { r.Envelope.FenceToken = 7 }},
		{"no currency", func(r *Row) { r.Envelope.Currency = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMemRepo()
			row := validRow(testNow)
			tc.break_(&row)
			if err := repo.Append(context.Background(), row); err != nil {
				t.Fatalf("append: %v", err)
			}
			res := &stubResolver{}
			d := testDispatcher(repo, res, &stubClock{at: testNow}, DispatcherConfig{})

			out, err := d.DispatchPending(context.Background())
			if err != nil {
				t.Fatalf("DispatchPending: %v", err)
			}
			if res.calls != 0 {
				t.Fatal("a malformed envelope must not be SENT: validation runs before the peer " +
					"is contacted")
			}
			if out.DeadLettered != 1 {
				t.Fatalf("want the row parked, got %+v", out)
			}
		})
	}
}

// TestTheGateSkipsDeliveryWithoutLosingTheBacklog.
//
// Settlement always writes its envelope, so a deployment that later enables
// billing has the complete history rather than a hole. Skipped is reported
// distinctly from "nothing to do" so a stuck deployment can be told from an idle
// one.
func TestTheGateSkipsDeliveryWithoutLosingTheBacklog(t *testing.T) {
	repo := newMemRepo()
	if err := repo.Append(context.Background(), validRow(testNow)); err != nil {
		t.Fatalf("append: %v", err)
	}
	res := &stubResolver{}
	d := NewDispatcher(repo, res, openGate{on: false}, &stubClock{at: testNow}, "w",
		DispatcherConfig{}, zerolog.Nop())

	out, err := d.DispatchPending(context.Background())
	if err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if !out.Skipped {
		t.Fatal("a refused gate must report Skipped, not an empty pass")
	}
	if res.calls != 0 || repo.claimCalls != 0 {
		t.Fatal("a disabled deployment must not even claim rows")
	}
	if n, _ := repo.PendingCount(context.Background()); n != 1 {
		t.Fatalf("the backlog was consumed while delivery was disabled (%d pending)", n)
	}
	// And it is REPORTED — see TestASkippedPassStillMeasuresTheBacklog for why that
	// is the half that matters.
	if out.Pending != 1 {
		t.Errorf("pending = %d, want 1", out.Pending)
	}
}

// TestASkippedPassStillMeasuresTheBacklog.
//
// The gate returning early before observe() was a defect with a specific shape: a
// deployment holding undeliverable money messages reported a pending count of zero
// and an oldest-age of zero, so the one state that most needs an alarm looked
// identical to an idle system.
func TestASkippedPassStillMeasuresTheBacklog(t *testing.T) {
	repo := newMemRepo()
	old := validRow(testNow.Add(-2 * time.Hour))
	if err := repo.Append(context.Background(), old); err != nil {
		t.Fatalf("append: %v", err)
	}
	d := NewDispatcher(repo, &stubResolver{}, openGate{on: false},
		&stubClock{at: testNow}, "w", DispatcherConfig{}, zerolog.Nop())

	out, err := d.DispatchPending(context.Background())
	if err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if !out.Skipped {
		t.Fatal("a refused gate must report Skipped")
	}
	if out.Pending != 1 {
		t.Errorf("pending = %d, want 1: a deployment that cannot deliver is exactly the one "+
			"whose backlog has to be visible", out.Pending)
	}
	if out.OldestPending < 2*time.Hour {
		t.Errorf("oldest pending = %s, want at least 2h", out.OldestPending)
	}
}

// TestOneBadRowDoesNotAbortThePass.
//
// One subject's resolution failing must not stop every other subject's from being
// delivered.
func TestOneBadRowDoesNotAbortThePass(t *testing.T) {
	repo := newMemRepo()
	bad := validRow(testNow)
	bad.Envelope.Version = 99 // parked without a send
	good := validRow(testNow)
	for _, r := range []Row{bad, good} {
		if err := repo.Append(context.Background(), r); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	d := testDispatcher(repo, &stubResolver{}, &stubClock{at: testNow}, DispatcherConfig{})

	out, err := d.DispatchPending(context.Background())
	if err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if out.Delivered != 1 || out.DeadLettered != 1 {
		t.Fatalf("want one delivery and one park, got %+v", out)
	}
}

// TestTheLagSLOReportsBothNumbers.
//
// A backlog of 10 000 young rows is a throughput problem; a backlog of one row
// three hours old is a stuck resolution. An alert that can only see the first will
// not fire on the second.
func TestTheLagSLOReportsBothNumbers(t *testing.T) {
	repo := newMemRepo()
	old := validRow(testNow.Add(-3 * time.Hour))
	// Not due yet, so the pass leaves it pending — which is exactly the row an
	// age-based alert has to see.
	old.NextAttemptAt = testNow.Add(time.Hour)
	if err := repo.Append(context.Background(), old); err != nil {
		t.Fatalf("append: %v", err)
	}
	d := testDispatcher(repo, &stubResolver{}, &stubClock{at: testNow}, DispatcherConfig{})

	out, err := d.DispatchPending(context.Background())
	if err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if out.Pending != 1 {
		t.Errorf("pending = %d, want 1", out.Pending)
	}
	if out.OldestPending < 3*time.Hour {
		t.Errorf("oldest pending = %s, want at least 3h", out.OldestPending)
	}
}

// TestDeliveryEnabledWithNoResolverIsAnError, because it is a wiring mistake with
// money behind it: envelopes would accumulate silently while the deployment
// believes it is delivering them.
func TestDeliveryEnabledWithNoResolverIsAnError(t *testing.T) {
	d := NewDispatcher(newMemRepo(), nil, openGate{on: true}, &stubClock{at: testNow}, "w",
		DispatcherConfig{}, zerolog.Nop())
	if _, err := d.DispatchPending(context.Background()); err == nil {
		t.Fatal("delivery enabled with no resolver must be reported")
	}
	// And a nil dispatcher is inert, because the job registers unconditionally.
	var nilD *Dispatcher
	if _, err := nilD.DispatchPending(context.Background()); err != nil {
		t.Fatalf("a nil dispatcher must be inert, got %v", err)
	}
}

// TestASecondEnvelopeForOneAttemptIsRefused is AT-I11 at the port.
func TestASecondEnvelopeForOneAttemptIsRefused(t *testing.T) {
	repo := newMemRepo()
	row := validRow(testNow)
	if err := repo.Append(context.Background(), row); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := repo.Append(context.Background(), row); !errors.Is(err, ErrAlreadyQueued) {
		t.Fatalf("a second envelope must surface as ErrAlreadyQueued, got %v", err)
	}
}

// TestDecodeEnvelopeRefusesAnUnknownVersion.
//
// A redrive or a disaster replay may run against a build newer than the one that
// stored the row, and an envelope from a version this build does not understand
// must be refused rather than sent with fields it would silently drop.
func TestDecodeEnvelopeRefusesAnUnknownVersion(t *testing.T) {
	if _, err := DecodeEnvelope([]byte(`{"v":99}`)); err == nil {
		t.Fatal("an envelope from an unknown version must be refused")
	}
	if _, err := DecodeEnvelope([]byte(`not json`)); err == nil {
		t.Fatal("undecodable bytes must be refused")
	}
	e, err := DecodeEnvelope([]byte(`{"v":1,"currency":"USD"}`))
	if err != nil {
		t.Fatalf("a current envelope must decode: %v", err)
	}
	if e.Currency != "USD" {
		t.Fatalf("decoded envelope = %+v", e)
	}
}
