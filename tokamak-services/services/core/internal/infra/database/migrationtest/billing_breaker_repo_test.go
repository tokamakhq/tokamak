package migrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/billingbreaker"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/infra/database/repository/billingbreakerrepo"
	"tokamak/core/internal/infra/database/transaction"
)

// breakerRepo builds the AZ-29 breaker repository against a live Postgres at the
// newest billing migration, so the repository is exercised against the schema it
// will actually run on — including the schema's write-once trigger and CHECKs.
func breakerRepo(t *testing.T) *billingbreakerrepo.PostgresRepository {
	t.Helper()
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	// The search_path goes in the DSN, not in a SET statement: gorm pools
	// connections, so a SET on one does not bind the others and an unqualified
	// table name would resolve differently depending on which connection served
	// the query.
	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	return billingbreakerrepo.NewPostgresRepository(transaction.NewDatabase(gdb))
}

// nowUTC is the instant the repository is handed. UTC because the column is
// timestamptz and comparing a local-zone value against a stored one is a source
// of test flakiness that has nothing to do with the code under test.
func nowUTC() time.Time { return time.Now().UTC() }

func breakerKey() billingbreaker.Key {
	return billingbreaker.Key{
		Producer:       billingroute.ProducerChatCompletions,
		Provider:       "anthropic",
		PricingVersion: "pv1-deadbeefdeadbeef",
	}
}

// TestBreakerRepo_TripIsIdempotentOnTheKeyAndAccumulates.
//
// The UPSERT is ONE statement, and that is not a micro-optimisation: two
// settlements can exceed their ceilings on the same triple concurrently, and a
// read-then-write would have both read overages=3, both write 4, and lose one —
// understating how bad a mispricing is, in the counter an operator uses to judge
// urgency.
func TestBreakerRepo_TripIsIdempotentOnTheKeyAndAccumulates(t *testing.T) {
	repo := breakerRepo(t)
	ctx := context.Background()
	k := breakerKey()

	first, err := repo.Trip(ctx, k, nowUTC(), decimal.RequireFromString("0.250000000000"), "first overage")
	require.NoError(t, err)
	require.True(t, first.Tripped())
	require.Equal(t, int64(1), first.Overages)
	require.Equal(t, k, first.Key)

	second, err := repo.Trip(ctx, k, nowUTC(), decimal.RequireFromString("0.100000000000"), "second overage")
	require.NoError(t, err)
	require.Equal(t, int64(2), second.Overages)
	require.True(t, second.ExcessTotal.Equal(decimal.RequireFromString("0.35")),
		"the excesses accumulate: got %s", second.ExcessTotal)
	require.Truef(t, first.TrippedAt.Equal(second.TrippedAt),
		"tripped_at is write-once: %s became %s", first.TrippedAt, second.TrippedAt)
	require.Equal(t, "first overage", second.Reason,
		"the FIRST description is kept: a later overage describes the same defect")
}

// TestBreakerRepo_GetAndListReflectTheLiveState.
func TestBreakerRepo_GetAndListReflectTheLiveState(t *testing.T) {
	repo := breakerRepo(t)
	ctx := context.Background()
	k := breakerKey()

	_, found, err := repo.Get(ctx, k)
	require.NoError(t, err)
	require.False(t, found, "never tripped is a normal answer, not an error")

	_, err = repo.Trip(ctx, k, nowUTC(), decimal.RequireFromString("0.25"), "overage")
	require.NoError(t, err)

	st, found, err := repo.Get(ctx, k)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, st.Tripped())

	tripped, err := repo.ListTripped(ctx, 10)
	require.NoError(t, err)
	require.Len(t, tripped, 1)
	require.Equal(t, k, tripped[0].Key)

	cleared, err := repo.Clear(ctx, k, nowUTC(), "ops@example.com")
	require.NoError(t, err)
	require.True(t, cleared)

	st, found, err = repo.Get(ctx, k)
	require.NoError(t, err)
	require.True(t, found, "the row is RETAINED: it is the audit trail")
	require.False(t, st.Tripped())
	require.NotNil(t, st.ClearedBy)

	tripped, err = repo.ListTripped(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, tripped, "a cleared breaker is history, not a live refusal")

	// Clearing again reports false rather than pretending: an operator who cleared
	// the wrong triple needs to be told.
	cleared, err = repo.Clear(ctx, k, nowUTC(), "ops@example.com")
	require.NoError(t, err)
	require.False(t, cleared)
}

// TestBreakerRepo_ANewOverageRetripsAClearedRow. A new overage after a review
// means the review's conclusion was wrong, or the mispricing came back — and it
// is the only lawful way to re-arm.
func TestBreakerRepo_ANewOverageRetripsAClearedRow(t *testing.T) {
	repo := breakerRepo(t)
	ctx := context.Background()
	k := breakerKey()

	first, err := repo.Trip(ctx, k, nowUTC(), decimal.RequireFromString("0.25"), "overage")
	require.NoError(t, err)
	_, err = repo.Clear(ctx, k, nowUTC(), "ops@example.com")
	require.NoError(t, err)

	again, err := repo.Trip(ctx, k, nowUTC(), decimal.RequireFromString("0.05"), "again")
	require.NoError(t, err)
	require.True(t, again.Tripped())
	require.Nil(t, again.ClearedAt)
	require.Equal(t, int64(2), again.Overages)
	require.True(t, first.TrippedAt.Equal(again.TrippedAt),
		"even a re-trip does not move tripped_at: the mispricing started when it started")
}

// TestBreakerRepo_RefusesAPartialKeyAndANonPositiveExcess. Both refusals are
// AZ-28j/ErrIncompleteKey enforced at the repository boundary as well as in the
// domain, because a repair command reaches the repository.
func TestBreakerRepo_RefusesAPartialKeyAndANonPositiveExcess(t *testing.T) {
	repo := breakerRepo(t)
	ctx := context.Background()

	_, err := repo.Trip(ctx, billingbreaker.Key{Producer: billingroute.ProducerChatCompletions},
		nowUTC(), decimal.RequireFromString("1"), "x")
	require.ErrorIs(t, err, billingbreaker.ErrIncompleteKey)

	_, err = repo.Trip(ctx, breakerKey(), nowUTC(), decimal.Zero, "under the ceiling")
	require.Error(t, err)
	require.Contains(t, err.Error(), "AZ-28j")

	_, found, err := repo.Get(ctx, breakerKey())
	require.NoError(t, err)
	require.False(t, found, "neither refusal may have written a row")
}
