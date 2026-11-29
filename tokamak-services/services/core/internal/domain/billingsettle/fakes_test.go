package billingsettle

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingcharge"
	"tokamak/core/internal/domain/billingroute"
)

// ── Fakes ───────────────────────────────────────────────────────────────────
//
// They are IN-MEMORY AND TRANSACTIONAL, which is the property the kill matrix
// needs. AT-17's claim is "no partial settlement is observable", and a set of
// fakes that committed each write independently could not distinguish a settler
// that respects the transaction from one that does not — every crash point would
// leave debris and the test would pass for the wrong reason.
//
// So `memUOW` snapshots every store on entry and RESTORES the snapshot on
// failure. A crash injected at any point inside Settle therefore has to leave the
// stores exactly as they were, and that is what the kill-matrix test asserts.

// errBoom is the injected failure. It is a distinct sentinel so a test can tell
// the crash it caused from one the code produced.
var errBoom = errors.New("injected crash")

// memStores is everything one settlement writes, snapshot-able as a unit.
type memStores struct {
	attempts       map[uuid.UUID]billingattempt.Attempt
	resolutions    map[uuid.UUID]Resolution
	observations   map[uuid.UUID]Observation
	usage          map[uuid.UUID]UsageRow
	envelopes      map[uuid.UUID]billingcharge.Row
	finalized      map[string]decimal.Decimal
	finalizedTotal map[string]int
	trips          []trip
	breakerWork    map[string]PendingTrip
	breakerDone    map[string]bool

	breakerDeferred []string

	// failAt names the port that should fail, so the kill matrix can drive one
	// crash point per run without a bespoke fake per point.
	failAt string
}

type trip struct {
	producer       billingroute.Producer
	provider       string
	pricingVersion string
	excess         decimal.Decimal
}

func newStores() *memStores {
	return &memStores{
		attempts:       map[uuid.UUID]billingattempt.Attempt{},
		resolutions:    map[uuid.UUID]Resolution{},
		observations:   map[uuid.UUID]Observation{},
		usage:          map[uuid.UUID]UsageRow{},
		envelopes:      map[uuid.UUID]billingcharge.Row{},
		finalized:      map[string]decimal.Decimal{},
		finalizedTotal: map[string]int{},
		breakerWork:    map[string]PendingTrip{},
		breakerDone:    map[string]bool{},
	}
}

// snapshot copies every store. Cheap at test sizes and exact, which is what
// matters: the rollback must restore the state a reader would have seen.
func (m *memStores) snapshot() *memStores {
	out := newStores()
	out.failAt = m.failAt
	for k, v := range m.attempts {
		out.attempts[k] = v
	}
	for k, v := range m.resolutions {
		out.resolutions[k] = v
	}
	for k, v := range m.observations {
		out.observations[k] = v
	}
	for k, v := range m.usage {
		out.usage[k] = v
	}
	for k, v := range m.envelopes {
		out.envelopes[k] = v
	}
	for k, v := range m.finalized {
		out.finalized[k] = v
	}
	for k, v := range m.breakerWork {
		out.breakerWork[k] = v
	}
	for k, v := range m.breakerDone {
		out.breakerDone[k] = v
	}
	out.trips = append(out.trips, m.trips...)
	return out
}

func (m *memStores) restore(s *memStores) {
	m.attempts, m.resolutions, m.observations = s.attempts, s.resolutions, s.observations
	m.usage, m.envelopes, m.finalized, m.trips = s.usage, s.envelopes, s.finalized, s.trips
	m.breakerWork, m.breakerDone = s.breakerWork, s.breakerDone
}

// fail reports whether this port is the injected crash point, and consumes it so
// a retry in the same test proceeds.
func (m *memStores) fail(port string) error {
	if m.failAt != port {
		return nil
	}
	m.failAt = ""
	return fmt.Errorf("%s: %w", port, errBoom)
}

// ── The attempt repository ──────────────────────────────────────────────────

type memAttempts struct{ s *memStores }

func (r memAttempts) Insert(_ context.Context, a *billingattempt.Attempt) error {
	r.s.attempts[a.ExecutionID] = *a
	return nil
}

func (r memAttempts) Get(_ context.Context, id uuid.UUID) (*billingattempt.Attempt, error) {
	a, ok := r.s.attempts[id]
	if !ok {
		return nil, billingattempt.ErrNotFound
	}
	return &a, nil
}

// Apply reproduces the repository's own three-way answer, which is the part the
// settler's correctness rests on: a fence mismatch is ErrFenceLost (the holder
// must not retry, AT-24), a state mismatch is ErrStateConflict, and a row already
// at the target is OutcomeAlreadyAtTarget.
func (r memAttempts) Apply(_ context.Context, t billingattempt.Transition) (billingattempt.TransitionOutcome, error) {
	if err := r.s.fail("attempts.Apply"); err != nil {
		return "", err
	}
	if err := t.Validate(); err != nil {
		return "", err
	}
	a, ok := r.s.attempts[t.ExecutionID]
	if !ok {
		return "", billingattempt.ErrNotFound
	}
	if a.State == t.To {
		return billingattempt.OutcomeAlreadyAtTarget, nil
	}
	matched := false
	for _, f := range t.From {
		if a.State == f {
			matched = true
			break
		}
	}
	if !matched {
		return "", billingattempt.ErrStateConflict
	}
	if t.HeldFenceToken != nil && a.SettlementFenceToken != *t.HeldFenceToken {
		return "", billingattempt.ErrFenceLost
	}
	a.State = t.To
	if t.SetFenceToken != nil {
		a.SettlementFenceToken = *t.SetFenceToken
		a.SettlementOwner, a.SettlementLeaseUntil = nil, nil
	}
	if t.LastError != "" {
		a.LastError = t.LastError
	}
	r.s.attempts[t.ExecutionID] = a
	return billingattempt.OutcomeApplied, nil
}

func (r memAttempts) ClaimFence(_ context.Context, c billingattempt.FenceClaim) (bool, error) {
	a, ok := r.s.attempts[c.ExecutionID]
	if !ok {
		return false, billingattempt.ErrNotFound
	}
	if a.SettlementLeaseUntil != nil && a.SettlementLeaseUntil.After(c.Now) {
		return false, nil
	}
	if c.NewToken <= a.SettlementFenceToken {
		return false, nil
	}
	a.SettlementFenceToken = c.NewToken
	owner, until := c.OwnerID, c.LeaseUntil
	a.SettlementOwner, a.SettlementLeaseUntil = &owner, &until
	r.s.attempts[c.ExecutionID] = a
	return true, nil
}

// ListFinalizable mirrors the real query INCLUDING its staleness predicate. That
// matters more than the state filter: a fake that returned every lease-free
// PROVIDER_ACCEPTED row would let the fencing tests pass while the production
// query raced every live streaming request.
func (r memAttempts) ListFinalizable(_ context.Context, now time.Time, limit int) ([]billingattempt.Attempt, error) {
	var out []billingattempt.Attempt
	for _, a := range r.s.attempts {
		switch a.State {
		case billingcontract.AttemptProviderAccepted,
			billingcontract.AttemptSettling,
			billingcontract.AttemptUncertain:
		default:
			continue
		}
		if a.SettlementLeaseUntil != nil && a.SettlementLeaseUntil.After(now) {
			continue
		}
		if a.State != billingcontract.AttemptUncertain &&
			(a.StaleAfter == nil || a.StaleAfter.After(now)) {
			// Its request may still be running.
			continue
		}
		out = append(out, a)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r memAttempts) CountUncertain(context.Context) (int64, error) {
	var n int64
	for _, a := range r.s.attempts {
		if a.State == billingcontract.AttemptUncertain {
			n++
		}
	}
	return n, nil
}

// CountUnfinished counts what has not reached a terminal state, derived from the
// held attempts for the reason CountUncertain is: settlement's tests assert the
// backlog a pass leaves behind, and a stubbed zero would satisfy that without
// measuring anything.
func (r memAttempts) CountUnfinished(context.Context) (int64, error) {
	var n int64
	for _, a := range r.s.attempts {
		if !a.State.IsTerminal() {
			n++
		}
	}
	return n, nil
}

// The rest of the port is the compensation half, which settlement never calls.
func (r memAttempts) ClaimForCompensation(context.Context, billingattempt.CompensationClaim) ([]billingattempt.Attempt, error) {
	return nil, nil
}

func (r memAttempts) ClaimOneForCompensation(context.Context, uuid.UUID, billingattempt.AttemptClaim) (*billingattempt.Attempt, bool, error) {
	return nil, false, nil
}

func (r memAttempts) ClaimStrandRetries(context.Context, billingattempt.CompensationClaim) ([]billingattempt.Attempt, error) {
	return nil, nil
}
func (r memAttempts) DischargeStrandObligation(context.Context, uuid.UUID) error { return nil }

func (r memAttempts) ListStale(context.Context, time.Time, int) ([]billingattempt.Attempt, error) {
	return nil, nil
}

func (r memAttempts) RecordCompensationFailure(context.Context, uuid.UUID, string, time.Time) error {
	return nil
}

// ── The provider children ───────────────────────────────────────────────────

type memProviders struct {
	kids map[uuid.UUID][]billingattempt.ProviderAttempt
}

func newProviders() *memProviders {
	return &memProviders{kids: map[uuid.UUID][]billingattempt.ProviderAttempt{}}
}

func (p *memProviders) AppendProvider(_ context.Context, c *billingattempt.ProviderAttempt) (int, error) {
	seq := len(p.kids[c.ExecutionID]) + 1
	c.ChildSeq = seq
	p.kids[c.ExecutionID] = append(p.kids[c.ExecutionID], *c)
	return seq, nil
}

func (p *memProviders) ListProviders(_ context.Context, id uuid.UUID) ([]billingattempt.ProviderAttempt, error) {
	return p.kids[id], nil
}

func (p *memProviders) ClaimStaleProviderCall(context.Context, billingattempt.ProviderCallClaim) (*billingattempt.ProviderAttempt, bool, error) {
	return nil, false, nil
}
func (p *memProviders) RecordProviderOutcome(context.Context, billingattempt.ProviderOutcome) error {
	return nil
}
func (p *memProviders) AnnotateProvider(context.Context, *billingattempt.ProviderAttempt) error {
	return nil
}

// ── The unit of work ────────────────────────────────────────────────────────

type memUOW struct{ s *memStores }

// Within snapshots on entry and restores on failure, so a settlement that fails
// part-way is not observable — which is the AT-17 property under test.
func (u memUOW) Within(ctx context.Context, fn func(context.Context) error) error {
	before := u.s.snapshot()
	if err := fn(ctx); err != nil {
		u.s.restore(before)
		return err
	}
	return nil
}

func (u memUOW) InTransaction(context.Context) bool { return false }

// ── The settlement ports ────────────────────────────────────────────────────

type memResolutions struct{ s *memStores }

func (r memResolutions) Insert(_ context.Context, res Resolution) error {
	if err := r.s.fail("resolutions.Insert"); err != nil {
		return err
	}
	if _, ok := r.s.resolutions[res.ExecutionID]; ok {
		return ErrAlreadySettled
	}
	r.s.resolutions[res.ExecutionID] = res
	return nil
}

func (r memResolutions) Get(_ context.Context, id uuid.UUID) (*Resolution, error) {
	res, ok := r.s.resolutions[id]
	if !ok {
		return nil, nil
	}
	return &res, nil
}

type memObservations struct{ s *memStores }

func (o memObservations) Record(_ context.Context, obs Observation) error {
	if err := o.s.fail("observations.Record"); err != nil {
		return err
	}
	o.s.observations[obs.ExecutionID] = obs
	return nil
}

type memUsage struct{ s *memStores }

func (u memUsage) Record(_ context.Context, row UsageRow) error {
	if err := u.s.fail("usage.Record"); err != nil {
		return err
	}
	u.s.usage[row.ExecutionID] = row
	return nil
}

type memLimits struct{ s *memStores }

func (l memLimits) Finalize(_ context.Context, group string, total int, cost decimal.Decimal) error {
	if err := l.s.fail("limits.Finalize"); err != nil {
		return err
	}
	l.s.finalized[group] = cost
	l.s.finalizedTotal[group] = total
	return nil
}

type memOutbox struct{ s *memStores }

func (o memOutbox) Append(_ context.Context, row billingcharge.Row) error {
	if err := o.s.fail("outbox.Append"); err != nil {
		return err
	}
	if _, ok := o.s.envelopes[row.ExecutionID]; ok {
		return billingcharge.ErrAlreadyQueued
	}
	o.s.envelopes[row.ExecutionID] = row
	return nil
}

// memBreakerWork is the durable owed-trip queue, modelled with the one property the
// settler's correctness rests on: Enqueue is idempotent on (execution_id, child_seq),
// so a retried settlement owes one trip rather than two.
type memBreakerWork struct{ s *memStores }

func (w memBreakerWork) key(id uuid.UUID, seq int) string {
	return id.String() + ":" + strconv.Itoa(seq)
}

func (w memBreakerWork) Enqueue(_ context.Context, items []PendingTrip) error {
	if err := w.s.fail("breakerwork.Enqueue"); err != nil {
		return err
	}
	for _, it := range items {
		k := w.key(it.ExecutionID, it.ChildSeq)
		if _, ok := w.s.breakerWork[k]; ok {
			continue
		}
		w.s.breakerWork[k] = it
	}
	return nil
}

func (w memBreakerWork) ClaimPending(_ context.Context, _ time.Time, limit int) ([]PendingTrip, error) {
	var out []PendingTrip
	for k, it := range w.s.breakerWork {
		if w.s.breakerDone[k] {
			continue
		}
		out = append(out, it)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (w memBreakerWork) Complete(_ context.Context, id uuid.UUID, seq int, _ time.Time) error {
	w.s.breakerDone[w.key(id, seq)] = true
	return nil
}

func (w memBreakerWork) Defer(_ context.Context, id uuid.UUID, seq int, reason string, _ time.Time) error {
	k := w.key(id, seq)
	if it, ok := w.s.breakerWork[k]; ok {
		it.Attempts++
		w.s.breakerWork[k] = it
	}
	w.s.breakerDeferred = append(w.s.breakerDeferred, reason)
	return nil
}

func (w memBreakerWork) PendingCount(context.Context) (int64, error) {
	var n int64
	for k := range w.s.breakerWork {
		if !w.s.breakerDone[k] {
			n++
		}
	}
	return n, nil
}

type memBreaker struct{ s *memStores }

func (b memBreaker) Trip(_ context.Context, producer billingroute.Producer,
	provider, pricingVersion string, excess decimal.Decimal, _ string) error {
	if err := b.s.fail("breaker.Trip"); err != nil {
		return err
	}
	b.s.trips = append(b.s.trips, trip{producer, provider, pricingVersion, excess})
	return nil
}

// ── Clock ───────────────────────────────────────────────────────────────────

type fixedClock struct{ at time.Time }

func (c *fixedClock) Now() time.Time { return c.at }

// ── Construction helpers ────────────────────────────────────────────────────

func testSettler(s *memStores) *Settler {
	return NewSettler(Deps{
		Attempts:     memAttempts{s: s},
		UOW:          memUOW{s: s},
		Resolutions:  memResolutions{s: s},
		Observations: memObservations{s: s},
		Usage:        memUsage{s: s},
		Limits:       memLimits{s: s},
		Outbox:       memOutbox{s: s},
		Breaker:      memBreaker{s: s},
		BreakerWork:  memBreakerWork{s: s},
		Clock:        &fixedClock{at: testNow},
	}, zerolog.Nop())
}

var testNow = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// billableAttempt is a CREDIT_AUTHORIZED attempt at PROVIDER_ACCEPTED holding the
// ceiling `authorized`, i.e. the ordinary shape a live handler settles.
//
// ITS stale_after IS IN THE FUTURE, because that is what a live request's row looks
// like: MarkDispatching writes `now + max_request_duration + clock_skew`. The
// finalizer must NOT be able to claim it — see abandon() for the rows that are its
// business.
func billableAttempt(s *memStores, authorized string) *billingattempt.Attempt {
	id := uuid.New()
	charge := uuid.New()
	amount := decimal.RequireFromString(authorized)
	group := "grp-" + id.String()
	a := billingattempt.Attempt{
		ExecutionID:                  id,
		ChargeEventID:                &charge,
		BillingSubjectID:             "org_0123456789abcdef",
		CredentialID:                 "key_1",
		AdmissionKind:                billingcontract.AdmissionCreditAuthorized,
		BillingMode:                  billingattempt.ModeEnforced,
		ActivationEpoch:              1,
		AuthorizedAmount:             &amount,
		Currency:                     "USD",
		RouteProducer:                billingroute.Producer("chat.completions"),
		PricingVersion:               "pv1",
		SettlementPolicyVersion:      string(V1),
		UsageLimitReservationGroupID: &group,
		State:                        billingcontract.AttemptProviderAccepted,
		StateChangedAt:               testNow,
		StaleAfter:                   ptrTime(testNow.Add(11 * time.Minute)),
		EvidenceWindowUntil:          ptrTime(testNow.Add(24 * time.Hour)),
		CreatedAt:                    testNow,
		UpdatedAt:                    testNow,
		UsageUserID:                  7,
		UsageModel:                   "gpt-5",
		UsageProvider:                "openai",
	}
	s.attempts[id] = a
	return &a
}

// shadowAttempt is the AT-4 counterfactual shape: no charge event, no ceiling.
func shadowAttempt(s *memStores) *billingattempt.Attempt {
	id := uuid.New()
	a := billingattempt.Attempt{
		ExecutionID:             id,
		BillingSubjectID:        "org_0123456789abcdef",
		CredentialID:            "key_1",
		AdmissionKind:           billingcontract.AdmissionShadow,
		BillingMode:             billingattempt.ModeShadow,
		ActivationEpoch:         1,
		Currency:                "USD",
		RouteProducer:           billingroute.Producer("chat.completions"),
		PricingVersion:          "pv1",
		SettlementPolicyVersion: string(V1),
		State:                   billingcontract.AttemptProviderAccepted,
		StateChangedAt:          testNow,
		StaleAfter:              ptrTime(testNow.Add(11 * time.Minute)),
		CreatedAt:               testNow,
		UpdatedAt:               testNow,
	}
	s.attempts[id] = a
	return &a
}

// abandon makes an attempt the FINALIZER's business: its request cannot still be
// running, because stale_after has passed.
//
// It is a separate step from creating the attempt on purpose. Every finalizer test
// has to say which rows are abandoned, so a test that forgot would fail rather than
// silently exercising the race that used to exist.
func abandon(s *memStores, a *billingattempt.Attempt) *billingattempt.Attempt {
	a.StaleAfter = ptrTime(testNow.Add(-time.Minute))
	s.attempts[a.ExecutionID] = *a
	return a
}

// observedCost is the ordinary "the provider reported usage and we rated it" shape.
func observedCost(amount string) Observed {
	return Observed{
		RatedActualKnown: true,
		EvidenceKind:     billingcontract.EvidenceAuthoritative,
		RatedActual:      decimal.RequireFromString(amount),
		PromptTokens:     100,
		CompletionTokens: 50,
	}
}

// ptrTime is the pointer-to-time helper the attempt's optional timestamps need.
func ptrTime(t time.Time) *time.Time { return &t }
