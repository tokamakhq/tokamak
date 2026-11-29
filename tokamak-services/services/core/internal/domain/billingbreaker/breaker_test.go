package billingbreaker_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingbreaker"
	"tokamak/core/internal/domain/billingroute"
)

// fakeStore is an in-memory Repository with the same semantics the Postgres one
// implements: idempotent on the KEY, write-once tripped_at, accumulating counters.
type fakeStore struct {
	rows    map[string]billingbreaker.State
	getErr  error
	tripErr error
	gets    int
}

func newStore() *fakeStore { return &fakeStore{rows: map[string]billingbreaker.State{}} }

func (s *fakeStore) Trip(_ context.Context, k billingbreaker.Key, at time.Time, excess decimal.Decimal, reason string) (billingbreaker.State, error) {
	if s.tripErr != nil {
		return billingbreaker.State{}, s.tripErr
	}
	st, ok := s.rows[k.String()]
	if !ok {
		st = billingbreaker.State{
			Key: k, TrippedAt: at, LastOverageAt: at, Overages: 1,
			ExcessTotal: excess, Reason: reason,
		}
	} else {
		// tripped_at is NOT moved. A later overage on the same mispricing must not
		// destroy the record of when it started.
		st.LastOverageAt = at
		st.Overages++
		st.ExcessTotal = st.ExcessTotal.Add(excess)
		st.ClearedAt, st.ClearedBy = nil, nil
	}
	s.rows[k.String()] = st
	return st, nil
}

func (s *fakeStore) Get(_ context.Context, k billingbreaker.Key) (billingbreaker.State, bool, error) {
	s.gets++
	if s.getErr != nil {
		return billingbreaker.State{}, false, s.getErr
	}
	st, ok := s.rows[k.String()]
	return st, ok, nil
}

func (s *fakeStore) ListTripped(_ context.Context, limit int) ([]billingbreaker.State, error) {
	var out []billingbreaker.State
	for _, st := range s.rows {
		if st.Tripped() {
			out = append(out, st)
		}
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *fakeStore) Clear(_ context.Context, k billingbreaker.Key, at time.Time, by string) (bool, error) {
	st, ok := s.rows[k.String()]
	if !ok || !st.Tripped() {
		return false, nil
	}
	st.ClearedAt, st.ClearedBy = &at, &by
	s.rows[k.String()] = st
	return true, nil
}

// mustTripped asserts the breaker could answer, and returns the answer.
//
// Tripped returns (bool, error) because "not tripped" and "I could not find out"
// are different answers and only the first may admit. These tests are about the
// first; the UNKNOWN case has its own test, which asserts the error rather than
// going through here.
func mustTripped(t *testing.T, b *billingbreaker.Breaker, k billingbreaker.Key) bool {
	t.Helper()
	tripped, err := b.Tripped(context.Background(), k)
	require.NoError(t, err)
	return tripped
}

func key() billingbreaker.Key {
	return billingbreaker.Key{
		Producer:       billingroute.ProducerChatCompletions,
		Provider:       "anthropic",
		PricingVersion: "pv1-deadbeefdeadbeef",
	}
}

func newBreaker(store billingbreaker.Repository, now *time.Time) *billingbreaker.Breaker {
	clock := func() time.Time { return *now }
	// A zero TTL means "use the default"; these tests want no caching at all so
	// each assertion reads the store, so the clock is advanced past the TTL where
	// that matters and a 1ns TTL is used here.
	return billingbreaker.New(store, clock, time.Nanosecond, zerolog.New(io.Discard))
}

// TestBreaker_FirstOverageTripsAndSubsequentAdmissionsAreRefused is AZ-29 read
// literally: the FIRST overage on a triple invalidates that pricing version.
func TestBreaker_FirstOverageTripsAndSubsequentAdmissionsAreRefused(t *testing.T) {
	now := time.Now()
	store := newStore()
	b := newBreaker(store, &now)
	ctx := context.Background()

	require.False(t, mustTripped(t, b, key()), "nothing is tripped before an overage")

	st, err := b.Trip(ctx, key(), decimal.RequireFromString("0.25"), "rated 1.25 over a 1.00 ceiling")
	require.NoError(t, err)
	require.True(t, st.Tripped())
	require.Equal(t, int64(1), st.Overages)

	now = now.Add(time.Millisecond)
	require.True(t, mustTripped(t, b, key()), "the triple must now fail closed")

	// A DIFFERENT pricing version on the same route and provider is NOT tripped.
	// That is the whole point of content-addressing the version: correcting the
	// mispriced row produces a new triple, and fixing the price IS the review.
	other := key()
	other.PricingVersion = "pv1-0000000000000000"
	require.False(t, mustTripped(t, b, other))

	// A different provider serving the same route is not tripped either: taking
	// both offline because one was mispriced removes capacity for no reason.
	otherProvider := key()
	otherProvider.Provider = "openai"
	require.False(t, mustTripped(t, b, otherProvider))
}

// TestBreaker_TrippedAtIsWriteOnce. "When did this start" is the first question
// an investigation asks, and an overwritten answer destroys it.
func TestBreaker_TrippedAtIsWriteOnce(t *testing.T) {
	now := time.Now()
	store := newStore()
	b := newBreaker(store, &now)
	ctx := context.Background()

	first, err := b.Trip(ctx, key(), decimal.RequireFromString("0.10"), "first")
	require.NoError(t, err)

	now = now.Add(time.Hour)
	second, err := b.Trip(ctx, key(), decimal.RequireFromString("0.40"), "second")
	require.NoError(t, err)

	require.True(t, first.TrippedAt.Equal(second.TrippedAt), "tripped_at must not move")
	require.True(t, second.LastOverageAt.After(first.LastOverageAt))
	require.Equal(t, int64(2), second.Overages)
	require.Equal(t, "0.5", second.ExcessTotal.String(), "the excesses accumulate")
	require.Equal(t, "first", second.Reason, "the first description is kept")
}

// TestBreaker_RefusesToTripOnANonPositiveExcess is AZ-28j. The breaker is keyed
// on a GENUINE ceiling overage; a malformed record that stayed under its ceiling
// must trip nothing, because taking a route offline over a formatting error is a
// self-inflicted outage with no pricing defect behind it.
func TestBreaker_RefusesToTripOnANonPositiveExcess(t *testing.T) {
	now := time.Now()
	store := newStore()
	b := newBreaker(store, &now)
	ctx := context.Background()

	for _, excess := range []string{"0", "-0.01"} {
		_, err := b.Trip(ctx, key(), decimal.RequireFromString(excess), "under the ceiling")
		require.Error(t, err, "excess %s must not trip", excess)
		require.Contains(t, err.Error(), "AZ-28j")
	}
	require.False(t, mustTripped(t, b, key()))
	require.Empty(t, store.rows)
}

// TestBreaker_RefusesAPartialKey. A key missing a component is not a wildcard:
// one reading trips capacity that was never mispriced, the other trips nothing
// while looking like it worked.
func TestBreaker_RefusesAPartialKey(t *testing.T) {
	now := time.Now()
	b := newBreaker(newStore(), &now)
	ctx := context.Background()

	for name, k := range map[string]billingbreaker.Key{
		"no producer":        {Provider: "anthropic", PricingVersion: "pv1-x"},
		"no provider":        {Producer: billingroute.ProducerChatCompletions, PricingVersion: "pv1-x"},
		"no pricing version": {Producer: billingroute.ProducerChatCompletions, Provider: "anthropic"},
		"blank provider":     {Producer: billingroute.ProducerChatCompletions, Provider: "  ", PricingVersion: "pv1-x"},
	} {
		_, err := b.Trip(ctx, k, decimal.RequireFromString("1"), "x")
		require.Errorf(t, err, "%s must be refused", name)
		require.True(t, errors.Is(err, billingbreaker.ErrIncompleteKey), "%s", name)

		// Tripped ERRORS on a partial key rather than answering false. A caller bug
		// is not an absence of state, and answering "not tripped" would make the
		// check silently pass forever for whoever built the bad key.
		_, err = b.Tripped(ctx, k)
		require.Errorf(t, err, "%s: querying a partial key must be an error", name)
		require.True(t, errors.Is(err, billingbreaker.ErrIncompleteKey), "%s", name)
	}
}

// TestBreaker_ClearRequiresAnActorAndKeepsTheRow. AZ-29's "until reviewed" is a
// statement about a person, and the row is the only durable evidence that a
// platform loss had a cause.
func TestBreaker_ClearRequiresAnActorAndKeepsTheRow(t *testing.T) {
	now := time.Now()
	store := newStore()
	b := newBreaker(store, &now)
	ctx := context.Background()

	_, err := b.Trip(ctx, key(), decimal.RequireFromString("0.25"), "overage")
	require.NoError(t, err)

	_, err = b.Clear(ctx, key(), "   ")
	require.Error(t, err, "an unattributed clear is a review nobody performed")

	now = now.Add(time.Millisecond)
	cleared, err := b.Clear(ctx, key(), "ops@example.com")
	require.NoError(t, err)
	require.True(t, cleared)

	now = now.Add(time.Millisecond)
	require.False(t, mustTripped(t, b, key()), "admissions resume after a review")
	require.Len(t, store.rows, 1, "the row is retained as the audit trail")

	// Clearing again reports false rather than pretending: an operator who
	// cleared the wrong triple needs to be told.
	cleared, err = b.Clear(ctx, key(), "ops@example.com")
	require.NoError(t, err)
	require.False(t, cleared)

	// A NEW overage re-trips it, which is the only lawful way to re-arm.
	now = now.Add(time.Millisecond)
	st, err := b.Trip(ctx, key(), decimal.RequireFromString("0.05"), "again")
	require.NoError(t, err)
	require.True(t, st.Tripped())
}

// TestBreaker_AbsenceAdmitsButUNKNOWNFailsClosed is the distinction that is easy to get wrong, and the two halves need opposite answers.
//
// AN UNCONFIGURED STORE ADMITS. With no store, no triple has ever been tripped, so
// there is nothing to fail closed about — and answering "tripped" would refuse
// every ENFORCED admission in a deployment that simply has not enabled the
// feature, an outage to protect against a mispricing nobody has observed.
//
// AN UNREADABLE STORE FAILS CLOSED. Here the state is UNKNOWN, and AZ-29's
// "subsequent ENFORCED admissions MUST fail closed until reviewed" cannot be
// honoured by a reader that treats "I don't know" as "no". It is also the same
// answer every other unknown in this PR gives: an unresolvable activation state, an
// unusable status lease and an uncheckable grant all refuse.
//
// The TRIP fails closed in both cases: AZ-29a makes it a returned obligation, and
// a trip with nowhere to record it must be reported rather than swallowed.
func TestBreaker_AbsenceAdmitsButUnknownFailsClosed(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	unconfigured := billingbreaker.New(nil, func() time.Time { return now }, 0, zerolog.New(io.Discard))
	tripped, err := unconfigured.Tripped(ctx, key())
	require.NoError(t, err, "an unconfigured store is an absence of state, not an unknown")
	require.False(t, tripped)

	_, err = unconfigured.Trip(ctx, key(), decimal.RequireFromString("1"), "x")
	require.Error(t, err, "a trip with nowhere to go must be reported, not swallowed")

	broken := newStore()
	broken.getErr = errors.New("connection reset")
	b := newBreaker(broken, &now)

	_, err = b.Tripped(ctx, key())
	require.Error(t, err,
		"an unreadable breaker is UNKNOWN state, and the admission must fail closed")

	broken.tripErr = errors.New("connection reset")
	_, err = b.Trip(ctx, key(), decimal.RequireFromString("1"), "x")
	require.Error(t, err)
}

// TestBreaker_CachesTheAnswer keeps the hot-path read off the database. The
// asymmetry is deliberate: a stale NOT-TRIPPED answer costs a few more requests
// through a mispriced route (each bounded by its own ceiling), while a per-request
// query is on the p99 budget of every admission.
func TestBreaker_CachesTheAnswer(t *testing.T) {
	now := time.Now()
	store := newStore()
	b := billingbreaker.New(store, func() time.Time { return now }, time.Minute, zerolog.New(io.Discard))
	ctx := context.Background()

	for i := 0; i < 20; i++ {
		require.False(t, mustTripped(t, b, key()))
	}
	require.Equal(t, 1, store.gets, "20 admissions, one store read")

	// Past the TTL the answer is re-read.
	now = now.Add(2 * time.Minute)
	require.False(t, mustTripped(t, b, key()))
	require.Equal(t, 2, store.gets)

	// A trip refreshes the cache immediately rather than waiting out the TTL: the
	// process that recorded the overage must not keep admitting against it.
	_, err := b.Trip(ctx, key(), decimal.RequireFromString("1"), "overage")
	require.NoError(t, err)
	require.True(t, mustTripped(t, b, key()))
	require.Equal(t, 2, store.gets, "the trip primed the cache, so no extra read")
}

// TestBreaker_ListTrippedIsTheOpsSurface.
func TestBreaker_ListTrippedIsTheOpsSurface(t *testing.T) {
	now := time.Now()
	store := newStore()
	b := newBreaker(store, &now)
	ctx := context.Background()

	_, err := b.Trip(ctx, key(), decimal.RequireFromString("0.25"), "overage")
	require.NoError(t, err)

	tripped, err := b.ListTripped(ctx, 0)
	require.NoError(t, err)
	require.Len(t, tripped, 1)
	require.Equal(t, key(), tripped[0].Key)

	now = now.Add(time.Millisecond)
	_, err = b.Clear(ctx, key(), "ops@example.com")
	require.NoError(t, err)

	tripped, err = b.ListTripped(ctx, 0)
	require.NoError(t, err)
	require.Empty(t, tripped, "a cleared breaker is history, not a live refusal")
}
