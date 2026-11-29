package billingadmission_test

import (
	"context"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
)

// eventLog records the ORDER of the things that happened, across every fake.
//
// Order is what most of these tests are actually about. "DISPATCHING was
// committed" and "the provider was called" both happening is not the property
// AT-7 asks for; the property is that the first happened before the second, and
// only a shared, ordered log can assert that.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, fmt.Sprintf(format, args...))
}

func (l *eventLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// indexOf returns the position of the first event with the given prefix, or -1.
func (l *eventLog) indexOf(prefix string) int {
	for i, e := range l.all() {
		if len(e) >= len(prefix) && e[:len(prefix)] == prefix {
			return i
		}
	}
	return -1
}

// ── Clock and ids ───────────────────────────────────────────────────────────

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// seqIDs mints deterministic uuids. A crash-matrix test that cannot name the
// charge_event_id it is compensating cannot assert anything about idempotency,
// so the ids are predictable by construction.
type seqIDs struct {
	mu sync.Mutex
	n  int
}

func (s *seqIDs) NewUUID() uuid.UUID {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	var u uuid.UUID
	u[0] = 0x77
	u[15] = byte(s.n)
	u[14] = byte(s.n >> 8)
	// Set the version/variant bits so the value is a well-formed v4-shaped uuid,
	// which matters because the real column is typed uuid.
	u[6] = (u[6] & 0x0f) | 0x40
	u[8] = (u[8] & 0x3f) | 0x80
	return u
}

// ── Unit of work ────────────────────────────────────────────────────────────

// txKey marks a context as being inside the fake's transaction, so the fake
// repository can assert that Insert and Reserve really did run under one.
type txKey struct{}

type fakeUOW struct {
	respectCancellation bool
	log                 *eventLog
	// failCommit makes the outermost Within return an error after fn succeeded,
	// modelling crash point K0: the opening transaction never committed.
	failCommit bool
}

// InTransaction mirrors the real adapter: it reports whether the context already
// carries a transaction, which is what lets the coordinator enforce AT-31.
func (u *fakeUOW) InTransaction(ctx context.Context) bool {
	_, in := ctx.Value(txKey{}).(bool)
	return in
}

func (u *fakeUOW) Within(ctx context.Context, fn func(context.Context) error) error {
	if u.respectCancellation && ctx.Err() != nil {
		return ctx.Err()
	}
	if _, nested := ctx.Value(txKey{}).(bool); nested {
		// Flat reuse, matching transaction.Database.WithinTransaction.
		return fn(ctx)
	}
	// No nesting counter: two concurrent callers each open their own transaction, so
	// a shared depth field would be a data race that says nothing (nothing read it).
	u.log.add("tx:begin")
	err := fn(context.WithValue(ctx, txKey{}, true))
	if err != nil {
		u.log.add("tx:rollback")
		return err
	}
	if u.failCommit {
		u.log.add("tx:commit-failed")
		return fmt.Errorf("fake: commit failed")
	}
	u.log.add("tx:commit")
	return nil
}

// ── Attempt repository ──────────────────────────────────────────────────────

// fakeRepo is an in-memory attempt store that enforces the SAME rules the
// database does: born states, the contract's edge set, fence monotonicity,
// terminal immutability, and the fence predicate on guarded writes.
//
// Reimplementing the guards is the point. A permissive fake would let the
// coordinator make an illegal move and the test would still pass, so the fake is
// written to fail exactly where the schema's triggers fail.
type fakeRepo struct {
	mu       sync.Mutex
	log      *eventLog
	rows     map[uuid.UUID]*billingattempt.Attempt
	children map[uuid.UUID][]billingattempt.ProviderAttempt
	clock    *fakeClock

	// failInsert models a crash before the opening transaction commits.
	failInsert bool
	// failApplyTo makes the transition INTO this state fail, for the
	// "could not record admission" branches.
	failApplyTo billingcontract.AttemptState
	// failGet makes Get and the single-attempt claim fail, so a test can drive the
	// "durable state unreadable" branch of the compensation.
	failGet error

	// beforeClaimOne runs before the single-attempt compensation claim, OUTSIDE the
	// lock, so a test can force the compensator-versus-dispatcher interleaving
	// rather than hope for it.
	beforeClaimOne func()

	// claimOneOverride replaces the single-attempt claim's answer.
	//
	// It exists to drive the answers only a DISAGREEING repository can give — a
	// refusal on a row the predicate should have granted, or no row, no claim and no
	// error at all. Those branches cannot be reached through a correct
	// implementation, and a compensation that treated either as permission to
	// proceed would run the irreversible cancels without the claim that makes them
	// safe, which is the whole defect the claim exists to fix.
	claimOneOverride func(row *billingattempt.Attempt) (*billingattempt.Attempt, bool, error)

	// beforeClaimProviderCall runs before the provider-call takeover, OUTSIDE the
	// lock, so a test can stand two retriers at that line together.
	beforeClaimProviderCall func()
}

func newRepo(log *eventLog, clock *fakeClock) *fakeRepo {
	return &fakeRepo{
		log:      log,
		rows:     map[uuid.UUID]*billingattempt.Attempt{},
		children: map[uuid.UUID][]billingattempt.ProviderAttempt{},
		clock:    clock,
	}
}

func (r *fakeRepo) Insert(ctx context.Context, a *billingattempt.Attempt) error {
	if _, inTx := ctx.Value(txKey{}).(bool); !inTx {
		// AT-6: the attempt row and the usage-limit reservation are committed by
		// the SAME transaction. An insert outside one is the bug this catches.
		return fmt.Errorf("fake: Insert ran outside a transaction, violating AT-6")
	}
	if !billingattempt.IsBornState(a.State) {
		return fmt.Errorf("fake: an attempt is born CREATED or LIMIT_RESERVED, not %s (AT-6)", a.State)
	}
	if err := a.Validate(); err != nil {
		return err
	}
	if r.failInsert {
		return fmt.Errorf("fake: insert failed")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *a
	r.rows[a.ExecutionID] = &cp
	r.log.add("attempt:insert %s", a.State)
	return nil
}

func (r *fakeRepo) Get(_ context.Context, id uuid.UUID) (*billingattempt.Attempt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failGet != nil {
		return nil, r.failGet
	}
	row, ok := r.rows[id]
	if !ok {
		return nil, billingattempt.ErrNotFound
	}
	cp := *row
	return &cp, nil
}

func (r *fakeRepo) Apply(_ context.Context, t billingattempt.Transition) (billingattempt.TransitionOutcome, error) {
	if err := t.Validate(); err != nil {
		return "", err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	row, ok := r.rows[t.ExecutionID]
	if !ok {
		return "", billingattempt.ErrNotFound
	}
	// Fence before state, mirroring the real repository: a fenced-out worker must
	// abort rather than be told "already done" (AT-24).
	if t.HeldFenceToken != nil && *t.HeldFenceToken != row.SettlementFenceToken {
		return "", billingattempt.ErrFenceLost
	}
	// A claimed attempt is refused: the compensation owns it and its hold may
	// already be gone, so a transition leading to a provider call must not win.
	if t.RequireNoCompensationClaim && row.CompensationClaimedAt != nil {
		return "", fmt.Errorf("%w: %w: attempt is claimed for compensation",
			billingattempt.ErrStateConflict, billingattempt.ErrCompensationClaimed)
	}
	if row.State == t.To {
		// Idempotent: a retried step finds the work already done.
		r.log.add("attempt:already %s", t.To)
		return billingattempt.OutcomeAlreadyAtTarget, nil
	}
	if row.State.IsTerminal() {
		return "", fmt.Errorf("%w: %s is terminal", billingattempt.ErrStateConflict, row.State)
	}
	var allowed bool
	for _, f := range t.From {
		if f == row.State {
			allowed = true
		}
	}
	if !allowed {
		return "", fmt.Errorf("%w: row is %s, transition allows %v",
			billingattempt.ErrStateConflict, row.State, t.From)
	}
	if r.failApplyTo != "" && t.To == r.failApplyTo {
		return "", fmt.Errorf("fake: transition to %s failed", t.To)
	}

	row.State = t.To
	row.StateChangedAt = r.clock.Now()
	if t.AuthorizedAmount != nil {
		if row.AuthorizedAmount != nil {
			return "", billingattempt.ErrImmutable
		}
		row.AuthorizedAmount = t.AuthorizedAmount
	}
	if t.StaleAfter != nil {
		row.StaleAfter = t.StaleAfter
	}
	if t.EvidenceWindowUntil != nil {
		row.EvidenceWindowUntil = t.EvidenceWindowUntil
	}
	if t.ProviderFirstContactAt != nil {
		row.ProviderFirstContactAt = t.ProviderFirstContactAt
	}
	if t.LastError != "" {
		row.LastError = t.LastError
	}
	if t.ClearCompensation {
		row.CompensationAttempts = 0
		row.CompensationNextAt = nil
	}
	if t.SetStrandPending {
		row.StrandPending = true
	}
	if t.CompensationNextAt != nil {
		next := *t.CompensationNextAt
		row.CompensationNextAt = &next
	}
	r.log.add("attempt:%s", t.To)
	return billingattempt.OutcomeApplied, nil
}

// forceState stages a durable state directly, bypassing the edge set.
//
// It is for STAGING a row a test needs to observe from, never for exercising a
// transition. Several of the states tests need to stage are unreachable from
// ADMITTED through legal edges (SETTLED, for one), and walking the machine to get
// there would make the test about the walk rather than about the thing under
// test — while a test that could not stage them at all would simply not cover
// them.
func (r *fakeRepo) forceState(id uuid.UUID, s billingcontract.AttemptState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	row, ok := r.rows[id]
	if !ok {
		panic("fake: forceState on an attempt that does not exist")
	}
	row.State = s
}

func (r *fakeRepo) ClaimFence(_ context.Context, c billingattempt.FenceClaim) (bool, error) {
	if err := c.Validate(); err != nil {
		return false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	row, ok := r.rows[c.ExecutionID]
	if !ok {
		return false, billingattempt.ErrNotFound
	}
	if !billingcontract.IsFenceClaimable(row.State) {
		return false, nil
	}
	held := billingcontract.FenceClaim{HeldToken: row.SettlementFenceToken}
	if row.SettlementLeaseUntil != nil {
		held.LeaseUntilSec = row.SettlementLeaseUntil.Unix()
	}
	if !billingcontract.MayClaimFence(row.State, held, c.NewToken, c.Now.Unix()) {
		return false, nil
	}
	row.SettlementFenceToken = c.NewToken
	owner := c.OwnerID
	lease := c.LeaseUntil
	row.SettlementOwner = &owner
	row.SettlementLeaseUntil = &lease
	r.log.add("attempt:fence %d/%s", c.NewToken, c.OwnerID)
	return true, nil
}

func (r *fakeRepo) ClaimForCompensation(_ context.Context, c billingattempt.CompensationClaim) ([]billingattempt.Attempt, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []billingattempt.Attempt
	for _, row := range r.rows {
		if row.State.ProviderContactPossible() || row.State.IsTerminal() {
			continue
		}
		// MinAge: a younger attempt is a LIVE request, not an abandoned one. Without
		// this the reaper races the handler that is about to dispatch it.
		if !row.CreatedAt.Before(c.Now.Add(-c.MinAge)) {
			continue
		}
		if row.CompensationNextAt != nil && row.CompensationNextAt.After(c.Now) {
			continue
		}
		// Claim it, exactly as the real UPDATE ... RETURNING does.
		if row.CompensationClaimedAt == nil {
			at := c.Now
			row.CompensationClaimedAt = &at
		}
		owner := c.OwnerID
		row.CompensationOwner = &owner
		next := c.Now.Add(c.Lease)
		row.CompensationNextAt = &next
		r.log.add("attempt:claim %s", c.OwnerID)

		out = append(out, *row)
		if len(out) >= c.Limit && c.Limit > 0 {
			break
		}
	}
	return out, nil
}

// ClaimOneForCompensation mirrors the real single-statement claim: the state
// predicate is the pre-dispatch set, the claim instant and the owner are
// write-once, and a refusal still returns the row so the caller can decide what
// the durable state owes.
func (r *fakeRepo) ClaimOneForCompensation(
	_ context.Context,
	id uuid.UUID,
	c billingattempt.AttemptClaim,
) (*billingattempt.Attempt, bool, error) {
	if err := c.Validate(); err != nil {
		return nil, false, err
	}
	if r.beforeClaimOne != nil {
		// Outside the lock, so a test can force the interleaving that matters: a
		// dispatcher winning ADMITTED -> DISPATCHING while a compensator is on its
		// way to the claim.
		r.beforeClaimOne()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failGet != nil {
		return nil, false, r.failGet
	}
	row, ok := r.rows[id]
	if !ok {
		return nil, false, billingattempt.ErrNotFound
	}
	if r.claimOneOverride != nil {
		cp := *row
		return r.claimOneOverride(&cp)
	}
	if row.State.ProviderContactPossible() || row.State.IsTerminal() {
		cp := *row
		return &cp, false, nil
	}
	if row.CompensationClaimedAt == nil {
		at := c.Now
		row.CompensationClaimedAt = &at
	}
	if row.CompensationOwner == nil || *row.CompensationOwner == "" {
		owner := c.OwnerID
		row.CompensationOwner = &owner
	}
	next := c.Now.Add(c.Lease)
	row.CompensationNextAt = &next
	r.log.add("attempt:claim-one %s", c.OwnerID)
	cp := *row
	return &cp, true, nil
}

func (r *fakeRepo) ClaimStrandRetries(_ context.Context, c billingattempt.CompensationClaim) ([]billingattempt.Attempt, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []billingattempt.Attempt
	for _, row := range r.rows {
		if !row.StrandPending || row.State != billingcontract.AttemptUncertain {
			continue
		}
		if row.CompensationNextAt != nil && row.CompensationNextAt.After(c.Now) {
			continue
		}
		next := c.Now.Add(c.Lease)
		row.CompensationNextAt = &next
		out = append(out, *row)
		if len(out) >= c.Limit && c.Limit > 0 {
			break
		}
	}
	return out, nil
}

func (r *fakeRepo) DischargeStrandObligation(_ context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	row, ok := r.rows[id]
	if !ok {
		return billingattempt.ErrNotFound
	}
	row.StrandPending = false
	row.CompensationNextAt = nil
	r.log.add("attempt:strand-discharged")
	return nil
}

// ListFinalizable is the C2 finalizer's query. These tests exercise ADMISSION, so
// the fake answers "nothing to finalize" rather than duplicating the state filter
// the real repository and the finalizer's own tests already cover.
func (r *fakeRepo) ListFinalizable(context.Context, time.Time, int) ([]billingattempt.Attempt, error) {
	return nil, nil
}

func (r *fakeRepo) ListStale(_ context.Context, now time.Time, limit int) ([]billingattempt.Attempt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []billingattempt.Attempt
	for _, row := range r.rows {
		if !row.State.ProviderContactPossible() || row.State.IsTerminal() {
			continue
		}
		if row.State == billingcontract.AttemptUncertain {
			continue
		}
		if row.StaleAfter == nil || row.StaleAfter.After(now) {
			continue
		}
		out = append(out, *row)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *fakeRepo) CountUncertain(context.Context) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int64
	for _, row := range r.rows {
		if row.State == billingcontract.AttemptUncertain {
			n++
		}
	}
	return n, nil
}

func (r *fakeRepo) CountUnfinished(context.Context) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int64
	for _, row := range r.rows {
		if !row.State.IsTerminal() {
			n++
		}
	}
	return n, nil
}

func (r *fakeRepo) RecordCompensationFailure(_ context.Context, id uuid.UUID, reason string, next time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	row, ok := r.rows[id]
	if !ok {
		return billingattempt.ErrNotFound
	}
	row.CompensationAttempts++
	n := next
	row.CompensationNextAt = &n
	row.LastError = reason
	r.log.add("attempt:compensation-failed")
	return nil
}

// AppendProvider mirrors the real repository's two durable guards, because a
// permissive fake would let the coordinator append a child the database refuses
// and the test would still pass.
//
//   - the LOCKED PARENT STATE is validated (the schema's trigger): a child
//     records a provider call, and one appended to an UNCERTAIN, SETTLING or
//     terminal attempt is an interaction the settlement either never accounts for
//     or has already closed.
//   - at most ONE unresolved child per attempt (the schema's partial unique index):
//     two DISPATCHING children are either two simultaneous calls under one
//     authorization or a retry that minted a second identity for one call.
func (r *fakeRepo) AppendProvider(ctx context.Context, p *billingattempt.ProviderAttempt) (int, error) {
	if _, inTx := ctx.Value(txKey{}).(bool); !inTx {
		return 0, fmt.Errorf("fake: AppendProvider ran outside a transaction; the child and the " +
			"parent's state change must commit together")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	parent, ok := r.rows[p.ExecutionID]
	if !ok {
		return 0, billingattempt.ErrNotFound
	}
	switch parent.State {
	case billingcontract.AttemptAdmitted,
		billingcontract.AttemptDispatching,
		billingcontract.AttemptProviderAccepted:
	default:
		return 0, fmt.Errorf("%w: fake: attempt is %s, which admits no provider child",
			billingattempt.ErrStateConflict, parent.State)
	}
	if p.State == billingattempt.ProviderDispatching {
		for _, kid := range r.children[p.ExecutionID] {
			if kid.State == billingattempt.ProviderDispatching {
				return 0, fmt.Errorf(
					"fake: uq_billing_attempt_providers_one_in_flight: child %d is still "+
						"DISPATCHING, so a second simultaneous interaction is refused", kid.ChildSeq)
			}
		}
	}

	seq := len(r.children[p.ExecutionID])
	p.ChildSeq = seq
	r.children[p.ExecutionID] = append(r.children[p.ExecutionID], *p)
	r.log.add("provider:append seq=%d %s", seq, p.ProviderKey)
	return seq, nil
}

// ClaimStaleProviderCall mirrors the real conditional update, predicate for
// predicate. It has to: the whole property under test is that exactly ONE of
// several retriers past the lease can win, and a fake that granted every claim
// would let the coordinator issue duplicate provider calls with the test green.
func (r *fakeRepo) ClaimStaleProviderCall(
	_ context.Context,
	c billingattempt.ProviderCallClaim,
) (*billingattempt.ProviderAttempt, bool, error) {
	if err := c.Validate(); err != nil {
		return nil, false, err
	}
	if r.beforeClaimProviderCall != nil {
		// Outside the lock, so a test can stand two retriers at this line together
		// and make them race the claim itself rather than the read before it.
		r.beforeClaimProviderCall()
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	kids := r.children[c.ExecutionID]
	for i := range kids {
		kid := &kids[i]
		if kid.State != billingattempt.ProviderDispatching ||
			kid.ProviderKey != c.ProviderKey ||
			kid.RequestKey == nil {
			continue
		}
		if kid.CallLeaseUntil != nil && kid.CallLeaseUntil.After(c.Now) {
			// Still owned. Includes the lease the WINNER of this race just wrote,
			// which is what refuses everybody else.
			return nil, false, nil
		}
		until := c.Now.Add(c.Lease)
		owner := c.OwnerID
		kid.CallLeaseUntil = &until
		kid.CallOwner = &owner
		r.log.add("provider:call-claimed seq=%d %s", kid.ChildSeq, c.OwnerID)
		cp := *kid
		return &cp, true, nil
	}
	return nil, false, nil
}

// RecordProviderOutcome mirrors the real predicate: only a DISPATCHING child may
// be resolved, so a retried annotation matches nothing rather than overwriting a
// resolution.
func (r *fakeRepo) RecordProviderOutcome(_ context.Context, o billingattempt.ProviderOutcome) error {
	if err := o.Validate(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	kids := r.children[o.ExecutionID]
	if o.ChildSeq < 0 || o.ChildSeq >= len(kids) {
		return fmt.Errorf("fake: no provider child %d", o.ChildSeq)
	}
	if kids[o.ChildSeq].State != billingattempt.ProviderDispatching {
		return fmt.Errorf("fake: child %d is %s, not DISPATCHING", o.ChildSeq, kids[o.ChildSeq].State)
	}
	kids[o.ChildSeq].State = o.State
	if o.ProviderRequestID != nil {
		kids[o.ChildSeq].ProviderRequestID = o.ProviderRequestID
	}
	if o.Outcome != "" {
		kids[o.ChildSeq].Outcome = o.Outcome
	}
	at := o.At
	kids[o.ChildSeq].FinishedAt = &at
	r.log.add("provider:%s seq=%d", o.State, o.ChildSeq)
	return nil
}

func (r *fakeRepo) AnnotateProvider(_ context.Context, p *billingattempt.ProviderAttempt) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	kids := r.children[p.ExecutionID]
	if p.ChildSeq < 0 || p.ChildSeq >= len(kids) {
		return fmt.Errorf("fake: no child %d", p.ChildSeq)
	}
	kids[p.ChildSeq] = *p
	return nil
}

func (r *fakeRepo) ListProviders(_ context.Context, id uuid.UUID) ([]billingattempt.ProviderAttempt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]billingattempt.ProviderAttempt(nil), r.children[id]...), nil
}

// ── Billing peer ────────────────────────────────────────────────────────────

// fakeBilling is a billing peer implemented ON TOP OF the contract's own
// authorization transition table.
//
// That is deliberate and it is what makes the reordering tests meaningful. If
// the fake encoded my own idea of what a Cancel-before-Authorize should do, the
// test would prove the coordinator agrees with me. Driving it through
// billingcontract.TransitionAuthorization proves the coordinator agrees with
// ADR-0001 — including the parts I would not have thought to write, such as
// Authorize over a cancellation tombstone answering 409
// authorization_cancelled (AZ-8) rather than creating a fresh hold.
type fakeBilling struct {
	mu    sync.Mutex
	log   *eventLog
	state map[uuid.UUID]billingcontract.AuthorizationState

	// authorizeErr, when set, is returned instead of contacting the fake's state
	// machine — modelling crash point K2, where the request may or may not have
	// landed. landsAnyway says whether it landed despite the error.
	authorizeErr error
	landsAnyway  bool

	// refuse makes Authorize answer with a refusal rather than a grant.
	refuse *billingadmission.Refusal

	// cancelErr makes compensation fail, so the test can assert the attempt is
	// left non-terminal.
	cancelErr error

	// strandErr makes the Strand call fail, so the test can drive the durable
	// strand-obligation path.
	strandErr error

	// currency is what the grant claims to be denominated in. It defaults to the
	// coordinator's own so the happy path works, and a test overrides it to drive
	// the mismatch: a ceiling in another currency does not bound the request, and
	// every later comparison against it would be arithmetic between two units.
	currency string

	// beforeCancel runs at the instant before the hold is released — after the
	// compensation claim is committed and before anything irreversible. It is where
	// a test stands the dispatcher up, because that instant is where the race used
	// to be lost.
	beforeCancel func()

	granted decimal.Decimal
}

func newBilling(log *eventLog) *fakeBilling {
	return &fakeBilling{
		log:      log,
		state:    map[uuid.UUID]billingcontract.AuthorizationState{},
		granted:  decimal.RequireFromString("5.000000000000"),
		currency: "USD",
	}
}

func (b *fakeBilling) stateOf(id uuid.UUID) billingcontract.AuthorizationState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state[id]
}

// apply drives one operation through the contract's transition table.
func (b *fakeBilling) apply(id uuid.UUID, op billingcontract.AuthorizationOp) billingcontract.AuthorizationOutcome {
	b.mu.Lock()
	defer b.mu.Unlock()
	from := b.state[id]
	out, ok := billingcontract.TransitionAuthorization(from, op, billingcontract.PayloadNA)
	if !ok {
		panic(fmt.Sprintf("billingcontract has no outcome for (%s, %s) — the protocol is "+
			"supposed to be total (ADR-0001 §2a)", from, op))
	}
	b.state[id] = out.Next
	b.log.add("billing:%s %s->%s %d %s", op, from, out.Next, out.HTTPStatus, out.Code)
	return out
}

func (b *fakeBilling) Authorize(_ context.Context, req billingadmission.AuthorizeRequest) (billingadmission.AuthorizeResult, error) {
	if b.authorizeErr != nil {
		if b.landsAnyway {
			// The hold WAS created; only the response was lost. This is the case a
			// speculative Cancel has to clean up.
			b.apply(req.ChargeEventID, billingcontract.OpAuthorize)
		} else {
			b.log.add("billing:authorize-error")
		}
		return billingadmission.AuthorizeResult{}, b.authorizeErr
	}
	out := b.apply(req.ChargeEventID, billingcontract.OpAuthorize)
	if b.refuse != nil {
		return billingadmission.AuthorizeResult{Granted: false, Refusal: b.refuse}, nil
	}
	if out.Code == billingcontract.CodeAuthorizationCancelled {
		// AZ-8 / crash point K13: Authorize over a cancellation tombstone. Core
		// MUST NOT dispatch, and the client gets 503 — never a fresh hold.
		return billingadmission.AuthorizeResult{
			Granted: false,
			Refusal: &billingadmission.Refusal{
				HTTPStatus: 503,
				Code:       billingadmission.CodeBillingUnavailable,
				RetryAfter: true,
				Detail:     "authorize refused over a cancellation tombstone (AZ-8)",
			},
		}, nil
	}
	if out.Next != billingcontract.AuthorizationActive {
		return billingadmission.AuthorizeResult{
			Granted: false,
			Refusal: &billingadmission.Refusal{
				HTTPStatus: 503, Code: billingadmission.CodeBillingUnavailable,
				Detail: "authorize did not produce an ACTIVE hold: " + out.Code,
			},
		}, nil
	}
	return billingadmission.AuthorizeResult{
		Granted:          true,
		AuthorizedAmount: b.granted,
		Currency:         b.currency,
	}, nil
}

func (b *fakeBilling) Cancel(_ context.Context, req billingadmission.CancelRequest) error {
	if b.beforeCancel != nil {
		b.beforeCancel()
	}
	if b.cancelErr != nil {
		b.log.add("billing:cancel-error")
		return b.cancelErr
	}
	b.apply(req.ChargeEventID, billingcontract.OpCancel)
	return nil
}

func (b *fakeBilling) Strand(_ context.Context, req billingadmission.StrandRequest) error {
	if b.strandErr != nil {
		b.log.add("billing:strand-error")
		return b.strandErr
	}
	b.apply(req.ChargeEventID, billingcontract.OpStrand)
	return nil
}

// ── Usage limits ────────────────────────────────────────────────────────────

type fakeLimits struct {
	log *eventLog
	// group is the reservation group id handed back. Empty models a route with no
	// policy in force, which is the CREATED-versus-LIMIT_RESERVED distinction.
	group string
	// refuse makes the reservation answer "not allowed" with a typed error.
	refuse error
	// cancelErr makes the compensation fail.
	cancelErr error

	cancelled []string
}

func (l *fakeLimits) Reserve(ctx context.Context, _ billingadmission.LimitReserveRequest) (billingadmission.LimitReservation, error) {
	if _, inTx := ctx.Value(txKey{}).(bool); !inTx {
		return billingadmission.LimitReservation{}, fmt.Errorf(
			"fake: Reserve ran outside the attempt's transaction, violating AT-6")
	}
	if l.refuse != nil {
		l.log.add("limits:refused")
		return billingadmission.LimitReservation{Allowed: false, Err: l.refuse}, nil
	}
	l.log.add("limits:reserve %q", l.group)
	if l.group == "" {
		return billingadmission.LimitReservation{Allowed: true}, nil
	}
	g := l.group
	return billingadmission.LimitReservation{Allowed: true, GroupID: &g}, nil
}

func (l *fakeLimits) Cancel(_ context.Context, groupID string) error {
	if l.cancelErr != nil {
		l.log.add("limits:cancel-error")
		return l.cancelErr
	}
	l.cancelled = append(l.cancelled, groupID)
	l.log.add("limits:cancel %q", groupID)
	return nil
}

// ── Activation ──────────────────────────────────────────────────────────────

type fakeActivation struct {
	act billingadmission.Activation
	err error
}

func (a *fakeActivation) Resolve(context.Context, string) (billingadmission.Activation, error) {
	if a.err != nil {
		return billingadmission.Activation{}, a.err
	}
	return a.act, nil
}

// ── Harness ─────────────────────────────────────────────────────────────────

type harness struct {
	log        *eventLog
	clock      *fakeClock
	ids        *seqIDs
	repo       *fakeRepo
	uow        *fakeUOW
	limits     *fakeLimits
	billing    *fakeBilling
	activation *fakeActivation
	status     *fakeStatus
	breaker    *fakeBreaker
	exposure   *fakeExposure
	coord      *billingadmission.Coordinator

	// dec is the decision the last admit() produced, so a table-driven test can
	// build an admitted attempt in one place and reach it from the case body.
	dec billingadmission.Decision
}

// admit runs Admit OUTSIDE any transaction and remembers the decision.
func (h *harness) admit(t *testing.T) billingadmission.Decision {
	t.Helper()
	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.True(t, dec.Proceed, "the harness expects an admitted attempt")
	h.dec = dec
	return dec
}

// decisionFor returns the remembered decision.
func (h *harness) decisionFor(t *testing.T) billingadmission.Decision {
	t.Helper()
	require.NotNil(t, h.dec.Attempt, "the harness has no admitted attempt; call admit() first")
	return h.dec
}

const testSubject = "org_00000000000000ab"

func newHarness(mode billingattempt.Mode) *harness {
	return newHarnessWithConfig(mode, billingadmission.Config{
		MaxRequestDuration: 2 * time.Minute,
		ClockSkewAllowance: 30 * time.Second,
		EvidenceWindow:     time.Hour,
	})
}

// newHarnessWithConfig is newHarness with the coordinator's knobs supplied, for
// the C1 tests that drive the per-subject exposure caps — those are off by
// default (zero means "no cap"), so a test that wants one has to say so.
func newHarnessWithConfig(mode billingattempt.Mode, cfg billingadmission.Config) *harness {
	log := &eventLog{}
	clock := newClock()
	h := &harness{
		log:     log,
		clock:   clock,
		ids:     &seqIDs{},
		repo:    newRepo(log, clock),
		uow:     &fakeUOW{log: log},
		limits:  &fakeLimits{log: log, group: "grp-1"},
		billing: newBilling(log),
		activation: &fakeActivation{act: billingadmission.Activation{
			Mode:       mode,
			Epoch:      7,
			ValidUntil: clock.Now().Add(time.Hour),
		}},
	}
	h.status = &fakeStatus{}
	h.breaker = &fakeBreaker{}
	h.exposure = &fakeExposure{}
	h.coord = billingadmission.NewCoordinator(
		billingadmission.Deps{
			Attempts:   h.repo,
			Providers:  h.repo,
			UOW:        h.uow,
			Limits:     h.limits,
			Billing:    h.billing,
			Activation: h.activation,
			Clock:      h.clock,
			IDs:        h.ids,
			Status:     h.status,
			Breaker:    h.breaker,
			Exposure:   h.exposure,
		},
		cfg,
		zerolog.New(io.Discard),
	)
	return h
}

// ── C1 fakes ────────────────────────────────────────────────────────────────

// fakeStatus is the ADR-0001 §10 status-lease source. The zero value answers
// ErrNoStatusSource-shaped failure, so a test that does not set a lease sees the
// fail-closed behaviour AT-5 requires rather than an accidental free admission.
type fakeStatus struct {
	lease billingadmission.StatusLease
	err   error
	calls int
}

func (s *fakeStatus) Status(context.Context, string) (billingadmission.StatusLease, error) {
	s.calls++
	if s.err != nil {
		return billingadmission.StatusLease{}, s.err
	}
	if s.lease.LeaseID == "" {
		return billingadmission.StatusLease{}, billingadmission.ErrNoStatusSource
	}
	return s.lease, nil
}

// fakeBreaker reports whichever triples a test has tripped.
type fakeBreaker struct {
	// mu guards everything below. The breaker port is read from the DISPATCH path,
	// which the concurrent-retrier tests exercise from several goroutines at once —
	// so an unsynchronised fake makes `go test -race` unusable for this package and
	// hides any real race behind its own.
	mu      sync.Mutex
	tripped map[billingadmission.BreakerKey]bool
	// err makes the breaker's state UNKNOWN, which must fail the admission closed
	// rather than admit — the whole reason Tripped returns an error.
	err   error
	calls int
}

func (b *fakeBreaker) Tripped(_ context.Context, k billingadmission.BreakerKey) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls++
	if b.err != nil {
		return false, b.err
	}
	return b.tripped[k], nil
}

func (b *fakeBreaker) trip(k billingadmission.BreakerKey) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tripped == nil {
		b.tripped = map[billingadmission.BreakerKey]bool{}
	}
	b.tripped[k] = true
}

// fakeExposure reports a fixed outstanding exposure.
type fakeExposure struct {
	snap billingadmission.Exposure
	err  error
}

func (e *fakeExposure) Outstanding(context.Context, string) (billingadmission.Exposure, error) {
	if e.err != nil {
		return billingadmission.Exposure{}, e.err
	}
	return e.snap, nil
}

// testPlan is the provider plan every dispatch test uses.
func testPlan() billingadmission.ProviderPlan {
	return billingadmission.ProviderPlan{ProviderKey: "anthropic"}
}

// newTestReaper builds a reaper whose claim window is wide open, so a test that
// is not specifically about the minimum-age floor does not have to advance the
// clock past it. Tests that DO exercise the floor set MinAge explicitly.
func newTestReaper(h *harness) *billingadmission.Reaper {
	return billingadmission.NewReaper(h.coord, 10, "test-reaper", time.Minute, time.Nanosecond)
}

func (h *harness) admitRequest() billingadmission.AdmitRequest {
	return billingadmission.AdmitRequest{
		BillingSubjectID: testSubject,
		CredentialID:     "key_test",
		Classification:   billingRouteChat(),
		MaxAmount:        decimal.RequireFromString("5.000000000000"),
		CostIsBoundable:  true,
		PricingVersion:   "pv-1",
		ProviderKey:      "anthropic",
	}
}
