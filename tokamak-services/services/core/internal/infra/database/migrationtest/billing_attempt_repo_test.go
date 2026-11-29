package migrationtest

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/infra/billing"
	"tokamak/core/internal/infra/database/repository/billingattemptrepo"
	"tokamak/core/internal/infra/database/transaction"
)

// repoHarness wires the real Postgres repository against the migrated schema.
//
// The concurrency properties this file tests are not expressible against an
// in-memory fake: FOR UPDATE, unique-constraint aborts and statement-level
// atomicity are all properties of the database, and a fake that modelled them
// would just be a worse Postgres.
func repoHarness(t *testing.T) (*billingattemptrepo.PostgresRepository, *billing.UnitOfWork, *gorm.DB) {
	t.Helper()
	h := New(t)
	// The newest billing migration, so the repository is always exercised against
	// the schema it will actually run on — the parent-state trigger and
	// one-in-flight-child index, the provider-call identity, the
	// provider-call lease, and the settlement columns.
	//
	// IT HAS TO MOVE WITH EVERY MIGRATION THAT TOUCHES THESE TABLES. Pinning it to an
	// older version is what makes the tests pass while the repository writes a column
	// production has and the test schema does not — a green suite over a schema
	// nothing runs on. The baseline carries the settlement columns this repository
	// writes, including usage_user_id.
	h.MigrateTo(t, baselineVersion)

	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)

	txDB := transaction.NewDatabase(gdb)
	return billingattemptrepo.NewPostgresRepository(txDB), billing.NewUnitOfWork(txDB), gdb
}

func seedRepoAttempt(t *testing.T, repo *billingattemptrepo.PostgresRepository, uow *billing.UnitOfWork) *billingattempt.Attempt {
	t.Helper()
	charge := uuid.New()
	a := &billingattempt.Attempt{
		ExecutionID:             uuid.New(),
		ChargeEventID:           &charge,
		BillingSubjectID:        "org_00000000000000ab",
		CredentialID:            "key_test",
		AdmissionKind:           billingcontract.AdmissionCreditAuthorized,
		BillingMode:             billingattempt.ModeEnforced,
		ActivationEpoch:         1,
		Currency:                "USD",
		RouteProducer:           billingroute.ProducerChatCompletions,
		PricingVersion:          "pv-1",
		SettlementPolicyVersion: "bm-v1",
		State:                   billingcontract.AttemptLimitReserved,
		StateChangedAt:          time.Now().UTC(),
		CreatedAt:               time.Now().UTC(),
		UpdatedAt:               time.Now().UTC(),
	}
	require.NoError(t, uow.Within(context.Background(), func(ctx context.Context) error {
		return repo.Insert(ctx, a)
	}))

	return a
}

// TestAppendProvider_SerialisesSequentialFallbacks is the reason AppendProvider
// locks the parent attempt.
//
// Computing MAX(child_seq)+1 inside the INSERT is atomic per statement but not
// serialised across transactions: two appends can both read the same maximum and
// the second loses to uq_billing_attempt_providers_seq. That is not a retryable
// nuisance — a unique violation aborts the whole Postgres transaction, so the
// caller cannot loop — and the child that lost carries the provider request id,
// the pricing snapshot and the billability evidence for a provider that WAS
// contacted. AT-39 makes a customer charge require durable evidence attributable
// to the serving provider, so losing that child turns a real provider cost into
// an evidence-free release.
//
// The fallbacks are SEQUENTIAL here — resolve, then append the successor — and
// that is not a weakening of the test. It is what AT-13 describes: a fallback
// succeeds a finished interaction. Six SIMULTANEOUS in-flight children are the
// duplication the schema forbids outright, and the test below asserts that
// instead.
func TestAppendProvider_SerialisesSequentialFallbacks(t *testing.T) {
	repo, uow, _ := repoHarness(t)
	a := seedRepoAttempt(t, repo, uow)
	walkTo(t, repo, a, billingcontract.AttemptDispatching)
	ctx := context.Background()

	const fallbacks = 6
	for i := 0; i < fallbacks; i++ {
		key := uuid.New()
		var seq int
		require.NoError(t, uow.Within(ctx, func(txCtx context.Context) error {
			var err error
			seq, err = repo.AppendProvider(txCtx, &billingattempt.ProviderAttempt{
				ExecutionID:    a.ExecutionID,
				State:          billingattempt.ProviderDispatching,
				RequestKey:     &key,
				ProviderKey:    "provider-" + string(rune('a'+i)),
				PricingVersion: "pv-1",
				StartedAt:      time.Now().UTC(),
			})
			return err
		}))
		require.Equal(t, i, seq, "child_seq must advance by one per interaction")
		// Resolve it, so the next append is a lawful successor rather than a second
		// simultaneous interaction.
		require.NoError(t, repo.RecordProviderOutcome(ctx, billingattempt.ProviderOutcome{
			ExecutionID: a.ExecutionID, ChildSeq: seq,
			State: billingattempt.ProviderFailed, Outcome: "provider down", At: time.Now().UTC(),
		}))
	}

	kids, err := repo.ListProviders(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.Len(t, kids, fallbacks, "every provider contacted must keep its evidence (AT-39)")

	seen := map[int]bool{}
	for _, k := range kids {
		require.False(t, seen[k.ChildSeq], "child_seq %d appeared twice", k.ChildSeq)
		seen[k.ChildSeq] = true
	}
	for i := 0; i < fallbacks; i++ {
		require.True(t, seen[i], "child_seq %d is missing, so a fallback's evidence was lost", i)
	}
}

// TestAppendProvider_RefusesASecondSimultaneousInteraction runs at the layer where it cannot be argued with.
//
// A DISPATCHING child means "a provider call was issued and its outcome is
// unknown". Two of them means either two simultaneous calls under one credit
// authorization — which v1 does not have, since AT-13's fallback SUCCEEDS a
// resolved child and the single authorization covers the route-plan maximum — or,
// far more likely, a retry that minted a second identity for one call. That is
// the case that costs money: provider_request_key exists so a provider honouring
// request idempotency cannot bill the generation twice, and a second key throws
// exactly that away.
//
// Six concurrent appenders, exactly one winner. Concurrency is the point: the
// exclusion has to be the DATABASE's, because two processes cannot agree with
// each other in Go.
func TestAppendProvider_RefusesASecondSimultaneousInteraction(t *testing.T) {
	repo, uow, _ := repoHarness(t)
	a := seedRepoAttempt(t, repo, uow)
	walkTo(t, repo, a, billingcontract.AttemptDispatching)

	const appenders = 6
	var wg sync.WaitGroup
	errs := make([]error, appenders)

	for i := 0; i < appenders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := uuid.New()
			errs[i] = uow.Within(context.Background(), func(ctx context.Context) error {
				_, err := repo.AppendProvider(ctx, &billingattempt.ProviderAttempt{
					ExecutionID:    a.ExecutionID,
					State:          billingattempt.ProviderDispatching,
					RequestKey:     &key,
					ProviderKey:    "provider-" + string(rune('a'+i)),
					PricingVersion: "pv-1",
					StartedAt:      time.Now().UTC(),
				})
				return err
			})
		}(i)
	}
	wg.Wait()

	won := 0
	for _, err := range errs {
		if err == nil {
			won++
			continue
		}
		require.Contains(t, err.Error(), "uq_billing_attempt_providers_one_in_flight",
			"a loser must be refused by the in-flight rule, not by an accidental collision")
	}
	require.Equal(t, 1, won, "exactly one interaction may be in flight for one attempt")

	kids, err := repo.ListProviders(context.Background(), a.ExecutionID)
	require.NoError(t, err)
	require.Len(t, kids, 1, "the losers must leave no child behind")
	require.Equal(t, billingattempt.ProviderDispatching, kids[0].State)
}

// TestClaimStaleProviderCall_HasExactlyOneWinner runs against the real predicate.
//
// Resuming an unresolved provider call used to be a read: the caller compared the
// child's age, decided no live caller could still own it, and returned its
// committed request key. Two retriers past the bound therefore both decided they
// had won — and the schema's unique index cannot stop them, because neither APPENDS
// anything. The exclusion has to be a WHERE clause, so this test is against
// Postgres rather than a fake: six concurrent takeovers, one winner.
func TestClaimStaleProviderCall_HasExactlyOneWinner(t *testing.T) {
	repo, uow, _ := repoHarness(t)
	ctx := context.Background()
	a := seedRepoAttempt(t, repo, uow)
	walkTo(t, repo, a, billingcontract.AttemptDispatching)

	key := uuid.New()
	opened := time.Now().UTC()
	// The opening caller's lease, already expired: every retrier below is entitled
	// to try, which is the only arrangement in which a read-then-act loses.
	expired := opened.Add(-time.Minute)
	require.NoError(t, uow.Within(ctx, func(txCtx context.Context) error {
		_, err := repo.AppendProvider(txCtx, &billingattempt.ProviderAttempt{
			ExecutionID:    a.ExecutionID,
			State:          billingattempt.ProviderDispatching,
			RequestKey:     &key,
			ProviderKey:    "anthropic",
			PricingVersion: "pv-1",
			StartedAt:      opened.Add(-2 * time.Minute),
			CallLeaseUntil: &expired,
			CallOwner:      ptrOf("worker-0"),
		})
		return err
	}))

	const retriers = 6
	var wg sync.WaitGroup
	won := make([]bool, retriers)
	errs := make([]error, retriers)
	for i := 0; i < retriers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			claimed, ok, err := repo.ClaimStaleProviderCall(ctx, billingattempt.ProviderCallClaim{
				ExecutionID: a.ExecutionID,
				ProviderKey: "anthropic",
				OwnerID:     "worker-" + string(rune('a'+i)),
				Now:         time.Now(),
				Lease:       time.Minute,
			})
			errs[i], won[i] = err, ok
			if ok {
				require.NotNil(t, claimed)
				require.Equal(t, key, *claimed.RequestKey,
					"the winner must be handed the key committed before the FIRST call")
			}
		}(i)
	}
	wg.Wait()

	winners := 0
	for i, ok := range won {
		require.NoError(t, errs[i])
		if ok {
			winners++
		}
	}
	require.Equal(t, 1, winners,
		"exactly one retrier may resume the call; more would be duplicate generations at a "+
			"provider without request idempotency, and their racing annotations would strand an "+
			"attempt whose provider answered")

	// The winner refreshed the lease, which is what refuses everyone else — now and
	// for another full bound.
	kids, err := repo.ListProviders(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.Len(t, kids, 1)
	require.NotNil(t, kids[0].CallLeaseUntil)
	require.True(t, kids[0].CallLeaseUntil.After(time.Now()),
		"a takeover that did not refresh the lease would leave the call immediately takeable "+
			"again, so the exclusion would mean nothing")
	require.NotNil(t, kids[0].CallOwner)
	require.NotEqual(t, "worker-0", *kids[0].CallOwner, "ownership moves to the winner")

	// And nobody may take it over again while that lease is live.
	_, ok, err := repo.ClaimStaleProviderCall(ctx, billingattempt.ProviderCallClaim{
		ExecutionID: a.ExecutionID, ProviderKey: "anthropic",
		OwnerID: "worker-late", Now: time.Now(), Lease: time.Minute,
	})
	require.NoError(t, err)
	require.False(t, ok)
}

// TestClaimStaleProviderCall_RefusesWhatIsNotResumable covers the rest of the
// predicate. Every clause is there because resuming under it would attribute one
// provider's interaction to another, or resurrect an interaction whose outcome is
// already recorded.
func TestClaimStaleProviderCall_RefusesWhatIsNotResumable(t *testing.T) {
	repo, uow, _ := repoHarness(t)
	ctx := context.Background()

	// open appends an already-expired DISPATCHING child and returns the attempt.
	open := func(t *testing.T, withKey bool) *billingattempt.Attempt {
		t.Helper()
		a := seedRepoAttempt(t, repo, uow)
		walkTo(t, repo, a, billingcontract.AttemptDispatching)
		expired := time.Now().UTC().Add(-time.Minute)
		child := &billingattempt.ProviderAttempt{
			ExecutionID:    a.ExecutionID,
			State:          billingattempt.ProviderDispatching,
			ProviderKey:    "anthropic",
			PricingVersion: "pv-1",
			StartedAt:      time.Now().UTC().Add(-2 * time.Minute),
			CallLeaseUntil: &expired,
		}
		if withKey {
			key := uuid.New()
			child.RequestKey = &key
		}
		require.NoError(t, uow.Within(ctx, func(txCtx context.Context) error {
			_, err := repo.AppendProvider(txCtx, child)
			return err
		}))
		return a
	}
	claim := func(a *billingattempt.Attempt, provider string) bool {
		_, ok, err := repo.ClaimStaleProviderCall(ctx, billingattempt.ProviderCallClaim{
			ExecutionID: a.ExecutionID, ProviderKey: provider,
			OwnerID: "worker-1", Now: time.Now(), Lease: time.Minute,
		})
		require.NoError(t, err)
		return ok
	}

	t.Run("a different provider", func(t *testing.T) {
		a := open(t, true)
		require.False(t, claim(a, "openai"),
			"the child's request key was minted for anthropic; resuming it as openai would file "+
				"openai's request id against anthropic's evidence")
		require.True(t, claim(a, "anthropic"), "and the right provider still wins")
	})

	t.Run("a resolved interaction", func(t *testing.T) {
		a := open(t, true)
		require.NoError(t, repo.RecordProviderOutcome(ctx, billingattempt.ProviderOutcome{
			ExecutionID: a.ExecutionID, ChildSeq: 0,
			State: billingattempt.ProviderAccepted, At: time.Now(),
		}))
		require.False(t, claim(a, "anthropic"),
			"a resolved child's outcome is recorded; calling the provider again under its key "+
				"would be a second interaction wearing the first one's identity")
	})

	t.Run("no request key", func(t *testing.T) {
		a := open(t, false)
		require.False(t, claim(a, "anthropic"),
			"with no committed key there is nothing to present that keeps the provider from "+
				"billing the generation twice")
	})

	t.Run("no unresolved child at all", func(t *testing.T) {
		a := seedRepoAttempt(t, repo, uow)
		walkTo(t, repo, a, billingcontract.AttemptDispatching)
		require.False(t, claim(a, "anthropic"))
	})
}

func ptrOf[T any](v T) *T { return &v }

// TestAppendProvider_ValidatesTheLockedParentState is the other half of finding
// 1: AppendProvider locked the parent and never looked at it, so a child could be
// appended to an attempt in any state at all.
//
// Both layers are asserted, because they fail for different reasons and a future
// writer will only meet one of them: the repository's own check gives a readable
// state conflict, and the trigger is what a repair command or a second service
// cannot route around.
func TestAppendProvider_ValidatesTheLockedParentState(t *testing.T) {
	repo, uow, gdb := repoHarness(t)
	ctx := context.Background()

	// Refused: every state where a provider call is either unauthorised or already
	// accounted for.
	for _, state := range []billingcontract.AttemptState{
		billingcontract.AttemptLimitReserved, // no admission: unmetered spend
		billingcontract.AttemptUncertain,     // the finalizer is resolving from evidence
		billingcontract.AttemptSettling,      // owned by a fence holder (AT-I11)
	} {
		a := seedRepoAttempt(t, repo, uow)
		walkTo(t, repo, a, state)

		err := uow.Within(ctx, func(txCtx context.Context) error {
			key := uuid.New()
			_, appendErr := repo.AppendProvider(txCtx, &billingattempt.ProviderAttempt{
				ExecutionID:    a.ExecutionID,
				State:          billingattempt.ProviderDispatching,
				RequestKey:     &key,
				ProviderKey:    "anthropic",
				PricingVersion: "pv-1",
				StartedAt:      time.Now().UTC(),
			})
			return appendErr
		})
		require.ErrorIs(t, err, billingattempt.ErrStateConflict,
			"%s must not gain a provider child", state)
		require.Contains(t, err.Error(), "admits no provider child")
	}

	// Allowed: the states from which a provider call may be issued or resumed.
	for _, state := range []billingcontract.AttemptState{
		billingcontract.AttemptAdmitted,
		billingcontract.AttemptDispatching,
		billingcontract.AttemptProviderAccepted,
	} {
		a := seedRepoAttempt(t, repo, uow)
		walkTo(t, repo, a, state)
		key := uuid.New()
		require.NoError(t, uow.Within(ctx, func(txCtx context.Context) error {
			_, appendErr := repo.AppendProvider(txCtx, &billingattempt.ProviderAttempt{
				ExecutionID:    a.ExecutionID,
				State:          billingattempt.ProviderDispatching,
				RequestKey:     &key,
				ProviderKey:    "anthropic",
				PricingVersion: "pv-1",
				StartedAt:      time.Now().UTC(),
			})
			return appendErr
		}), "%s must admit a provider child", state)
	}

	// And the trigger holds against a writer that never goes through the
	// repository at all.
	a := seedRepoAttempt(t, repo, uow)
	walkTo(t, repo, a, billingcontract.AttemptUncertain)
	err := gdb.Exec(`
		INSERT INTO billing_attempt_providers
		    (execution_id, child_seq, state, provider_request_key, provider_key,
		     pricing_version, pricing_snapshot, started_at)
		VALUES (?, 0, 'DISPATCHING', ?, 'anthropic', 'pv-1', '{}'::jsonb, now())`,
		a.ExecutionID, uuid.New()).Error
	require.Error(t, err)
	require.Contains(t, err.Error(), "admits no provider child")
}

// TestAppendProvider_RefusesOutsideATransaction. The FOR UPDATE lock is only
// meaningful inside a transaction — outside one it is taken and released by the
// same statement — so degrading silently would lose the serialisation the test
// above depends on, without anything failing to say so.
func TestAppendProvider_RefusesOutsideATransaction(t *testing.T) {
	repo, uow, _ := repoHarness(t)
	a := seedRepoAttempt(t, repo, uow)

	_, err := repo.AppendProvider(context.Background(), &billingattempt.ProviderAttempt{
		ExecutionID:    a.ExecutionID,
		State:          billingattempt.ProviderDispatching,
		ProviderKey:    "anthropic",
		PricingVersion: "pv-1",
		StartedAt:      time.Now().UTC(),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "must run inside a transaction")
}

// TestAppendProvider_RefusesAnOrphanChild: without a parent the insert would fail
// on the foreign key anyway; reporting ErrNotFound distinguishes "the attempt is
// gone" from a constraint name.
func TestAppendProvider_RefusesAnOrphanChild(t *testing.T) {
	repo, uow, _ := repoHarness(t)

	err := uow.Within(context.Background(), func(ctx context.Context) error {
		_, appendErr := repo.AppendProvider(ctx, &billingattempt.ProviderAttempt{
			ExecutionID:    uuid.New(),
			State:          billingattempt.ProviderDispatching,
			ProviderKey:    "anthropic",
			PricingVersion: "pv-1",
			StartedAt:      time.Now().UTC(),
		})
		return appendErr
	})
	require.ErrorIs(t, err, billingattempt.ErrNotFound)
}

// TestClaimOneForCompensation_IsMutuallyExclusiveWithDispatch runs against the real predicates.
//
// The synchronous compensation paths read the state and then called billing, so a
// dispatcher could win ADMITTED -> DISPATCHING between the read and the release.
// The fix is a claim on the SAME row the dispatch transition updates, so Postgres
// serialises the two and exactly one wins. Asserting it here rather than only
// against a fake matters because the exclusion IS the two WHERE clauses.
func TestClaimOneForCompensation_IsMutuallyExclusiveWithDispatch(t *testing.T) {
	repo, uow, _ := repoHarness(t)
	ctx := context.Background()
	claim := func(owner string, now time.Time) billingattempt.AttemptClaim {
		return billingattempt.AttemptClaim{OwnerID: owner, Now: now, Lease: time.Minute}
	}

	t.Run("claim first, then the dispatcher is refused", func(t *testing.T) {
		a := seedRepoAttempt(t, repo, uow)
		walkTo(t, repo, a, billingcontract.AttemptAdmitted)

		// NO age floor applies: this claim is taken by the worker that already owns
		// the attempt, so a seconds-old admission is claimable — unlike the batch
		// claim, which is speculatively picking rows that MIGHT be abandoned.
		row, claimed, err := repo.ClaimOneForCompensation(ctx, a.ExecutionID, claim("handler-1", time.Now()))
		require.NoError(t, err)
		require.True(t, claimed, "the worker that owns a live admission may claim it immediately")
		require.True(t, row.CompensationClaimed())
		require.Equal(t, "handler-1", *row.CompensationOwner)
		claimedAt := *row.CompensationClaimedAt

		_, err = repo.Apply(ctx, billingattempt.Transition{
			ExecutionID:                a.ExecutionID,
			From:                       []billingcontract.AttemptState{billingcontract.AttemptAdmitted},
			To:                         billingcontract.AttemptDispatching,
			RequireNoCompensationClaim: true,
		})
		require.ErrorIs(t, err, billingattempt.ErrCompensationClaimed,
			"a dispatcher must be told it lost to a claim, not merely that its view is stale: "+
				"compensating in response would be irreversible money work on somebody else's attempt")
		require.ErrorIs(t, err, billingattempt.ErrStateConflict)

		// Re-claiming is write-once on both the instant and the owner, so a second
		// compensator cannot erase the identity of one stuck mid-cancel.
		row, claimed, err = repo.ClaimOneForCompensation(ctx, a.ExecutionID,
			claim("handler-2", time.Now().Add(time.Minute)))
		require.NoError(t, err)
		require.True(t, claimed)
		require.WithinDuration(t, claimedAt, *row.CompensationClaimedAt, time.Millisecond)
		require.Equal(t, "handler-1", *row.CompensationOwner)
	})

	t.Run("dispatch first, then the claim is refused", func(t *testing.T) {
		a := seedRepoAttempt(t, repo, uow)
		walkTo(t, repo, a, billingcontract.AttemptDispatching)

		row, claimed, err := repo.ClaimOneForCompensation(ctx, a.ExecutionID, claim("handler-1", time.Now()))
		require.NoError(t, err)
		require.False(t, claimed,
			"past DISPATCHING there is no cancellation path at all (AT-8), so the claim must not "+
				"be granted and no Cancel may follow")
		require.NotNil(t, row, "the row is still returned: the caller decides what is owed from it")
		require.Equal(t, billingcontract.AttemptDispatching, row.State)
		require.False(t, row.CompensationClaimed(), "and nothing was written")
	})

	t.Run("a terminal attempt is not claimable", func(t *testing.T) {
		a := seedRepoAttempt(t, repo, uow)
		walkTo(t, repo, a, billingcontract.AttemptAdmitted)
		_, err := repo.Apply(ctx, billingattempt.Transition{
			ExecutionID: a.ExecutionID,
			From:        []billingcontract.AttemptState{billingcontract.AttemptAdmitted},
			To:          billingcontract.AttemptCancelled,
		})
		require.NoError(t, err)

		row, claimed, err := repo.ClaimOneForCompensation(ctx, a.ExecutionID, claim("handler-1", time.Now()))
		require.NoError(t, err)
		require.False(t, claimed)
		require.Equal(t, billingcontract.AttemptCancelled, row.State)
	})

	t.Run("no row is crash point K0, not a failure", func(t *testing.T) {
		_, _, err := repo.ClaimOneForCompensation(ctx, uuid.New(), claim("handler-1", time.Now()))
		require.ErrorIs(t, err, billingattempt.ErrNotFound,
			"nothing was ever committed, so nothing is owed — the caller must be able to tell "+
				"that from a read failure")
	})
}

// TestApply_IsConditionalAndIdempotentAgainstPostgres exercises the three
// outcomes of the conditional transition against the real triggers, which is
// where the edge set and the terminal-state rule actually live.
func TestApply_IsConditionalAndIdempotentAgainstPostgres(t *testing.T) {
	repo, uow, _ := repoHarness(t)
	a := seedRepoAttempt(t, repo, uow)
	ctx := context.Background()

	ceiling := decimal.RequireFromString("60.000000000000")
	out, err := repo.Apply(ctx, billingattempt.Transition{
		ExecutionID:      a.ExecutionID,
		From:             []billingcontract.AttemptState{billingcontract.AttemptLimitReserved},
		To:               billingcontract.AttemptAdmitted,
		AuthorizedAmount: &ceiling,
	})
	require.NoError(t, err)
	require.Equal(t, billingattempt.OutcomeApplied, out)

	// Idempotent: the same step again is a no-op, which is what makes every saga
	// step safely retryable after a crash.
	out, err = repo.Apply(ctx, billingattempt.Transition{
		ExecutionID:      a.ExecutionID,
		From:             []billingcontract.AttemptState{billingcontract.AttemptLimitReserved},
		To:               billingcontract.AttemptAdmitted,
		AuthorizedAmount: &ceiling,
	})
	require.NoError(t, err)
	require.Equal(t, billingattempt.OutcomeAlreadyAtTarget, out)

	// A transition from a state the row is not in is a conflict, not a silent
	// no-op: the caller's view of the world is wrong and it must not proceed.
	_, err = repo.Apply(ctx, billingattempt.Transition{
		ExecutionID: a.ExecutionID,
		From:        []billingcontract.AttemptState{billingcontract.AttemptDispatching},
		To:          billingcontract.AttemptProviderAccepted,
	})
	require.ErrorIs(t, err, billingattempt.ErrStateConflict)

	// AT-12: the ceiling is frozen at admission. The database trigger is what
	// enforces it, and the repository surfaces the failure rather than masking it.
	raised := decimal.RequireFromString("999.000000000000")
	_, err = repo.Apply(ctx, billingattempt.Transition{
		ExecutionID:      a.ExecutionID,
		From:             []billingcontract.AttemptState{billingcontract.AttemptAdmitted},
		To:               billingcontract.AttemptDispatching,
		AuthorizedAmount: &raised,
	})
	require.Error(t, err, "authorized_amount may only be written on the edge into ADMITTED")
}

// TestApply_ReportsFenceLostBeforeAlreadyAtTarget pins the classification order.
//
// A fenced-out worker MUST abort without retrying (AT-24). Reporting "already at
// target" invites the opposite — the caller reads it as success and carries on
// issuing writes under a token it no longer holds. The window is real because the
// re-read is a second statement: between the failed UPDATE and it, the winning
// worker can have moved the row to exactly this target.
func TestApply_ReportsFenceLostBeforeAlreadyAtTarget(t *testing.T) {
	dispatchStale := time.Now().UTC().Add(11 * time.Minute)
	repo, uow, _ := repoHarness(t)
	a := seedRepoAttempt(t, repo, uow)
	ctx := context.Background()

	ceiling := decimal.RequireFromString("60.000000000000")
	_, err := repo.Apply(ctx, billingattempt.Transition{
		ExecutionID:      a.ExecutionID,
		From:             []billingcontract.AttemptState{billingcontract.AttemptLimitReserved},
		To:               billingcontract.AttemptAdmitted,
		AuthorizedAmount: &ceiling,
	})
	require.NoError(t, err)
	_, err = repo.Apply(ctx, billingattempt.Transition{
		ExecutionID: a.ExecutionID,
		From:        []billingcontract.AttemptState{billingcontract.AttemptAdmitted},
		To:          billingcontract.AttemptDispatching,
		// stale_after, because the schema makes it a CHECK on every post-dispatch state.
		StaleAfter: &dispatchStale,
	})
	require.NoError(t, err)

	// A finalizer claims the fence at token 5.
	claimed, err := repo.ClaimFence(ctx, billingattempt.FenceClaim{
		ExecutionID: a.ExecutionID,
		NewToken:    5,
		OwnerID:     "worker-1",
		LeaseUntil:  time.Now().Add(time.Minute),
		Now:         time.Now(),
	})
	require.NoError(t, err)
	require.True(t, claimed)

	// Another worker steals it at 6 and drives the row to UNCERTAIN.
	// worker-1's lease has expired by this later "now", so worker-2 may take over
	// with a strictly higher token (AT-23).
	later := time.Now().Add(2 * time.Minute)
	claimed, err = repo.ClaimFence(ctx, billingattempt.FenceClaim{
		ExecutionID: a.ExecutionID,
		NewToken:    6,
		OwnerID:     "worker-2",
		LeaseUntil:  later.Add(time.Minute),
		Now:         later,
	})
	require.NoError(t, err)
	require.True(t, claimed)

	// worker-2 drives the row to the state worker-1 was about to write, through a
	// legal edge (forcing the column would trip the transition trigger).
	_, err = repo.Apply(ctx, billingattempt.Transition{
		ExecutionID: a.ExecutionID,
		From:        []billingcontract.AttemptState{billingcontract.AttemptDispatching},
		To:          billingcontract.AttemptUncertain,
	})
	require.NoError(t, err)

	// The evicted worker now attempts the transition it was going to make, under
	// its stale token, to the state the row has ALREADY reached. State-first
	// classification would answer "already at target" and let it carry on.
	held := int64(5)
	_, err = repo.Apply(ctx, billingattempt.Transition{
		ExecutionID:    a.ExecutionID,
		From:           []billingcontract.AttemptState{billingcontract.AttemptDispatching},
		To:             billingcontract.AttemptUncertain,
		HeldFenceToken: &held,
	})
	require.ErrorIs(t, err, billingattempt.ErrFenceLost,
		"a worker that lost the lease must be told so, not told it succeeded (AT-24)")
}

// TestClaimFence_HonoursTheADRPredicate covers AT-23 against the real table,
// including AT-23a's requirement that SETTLING be claimable — excluding it made
// crash point K11 unrecoverable, leaving the attempt in SETTLING forever with a
// dead owner and the customer's credit held.
func TestClaimFence_HonoursTheADRPredicate(t *testing.T) {
	repo, uow, _ := repoHarness(t)
	ctx := context.Background()

	for _, state := range billingcontract.FenceClaimableStates() {
		a := seedRepoAttempt(t, repo, uow)
		walkTo(t, repo, a, state)

		claimed, err := repo.ClaimFence(ctx, billingattempt.FenceClaim{
			ExecutionID: a.ExecutionID, NewToken: 1, OwnerID: "w1",
			LeaseUntil: time.Now().Add(time.Minute), Now: time.Now(),
		})
		require.NoError(t, err)
		require.True(t, claimed, "%s must be claimable (AT-23b)", state)

		// A live lease blocks a second claim.
		claimed, err = repo.ClaimFence(ctx, billingattempt.FenceClaim{
			ExecutionID: a.ExecutionID, NewToken: 2, OwnerID: "w2",
			LeaseUntil: time.Now().Add(time.Minute), Now: time.Now(),
		})
		require.NoError(t, err)
		require.False(t, claimed, "a live lease must not be stolen")

		// And once it expires, the token must still strictly increase: a claim at
		// the CURRENT token would let a superseded worker become current again,
		// which is the exact failure the fence exists to stop.
		later := time.Now().Add(2 * time.Minute)
		claimed, err = repo.ClaimFence(ctx, billingattempt.FenceClaim{
			ExecutionID: a.ExecutionID, NewToken: 1, OwnerID: "w3",
			LeaseUntil: later.Add(time.Minute), Now: later,
		})
		require.NoError(t, err)
		require.False(t, claimed, "the token must strictly increase (AT-23)")

		// A higher token after expiry does win — otherwise K11 would be
		// unrecoverable and the attempt would hold credit forever.
		claimed, err = repo.ClaimFence(ctx, billingattempt.FenceClaim{
			ExecutionID: a.ExecutionID, NewToken: 2, OwnerID: "w3",
			LeaseUntil: later.Add(time.Minute), Now: later,
		})
		require.NoError(t, err)
		require.True(t, claimed, "an expired lease must be takeable at a higher token (AT-23a)")
	}

	// The pre-dispatch states are NOT claimable: there is no provider work to
	// finalize (AT-23b).
	for _, state := range []billingcontract.AttemptState{
		billingcontract.AttemptLimitReserved,
		billingcontract.AttemptAdmitted,
	} {
		a := seedRepoAttempt(t, repo, uow)
		walkTo(t, repo, a, state)

		claimed, err := repo.ClaimFence(ctx, billingattempt.FenceClaim{
			ExecutionID: a.ExecutionID, NewToken: 1, OwnerID: "w1",
			LeaseUntil: time.Now().Add(time.Minute), Now: time.Now(),
		})
		require.NoError(t, err)
		require.False(t, claimed, "%s must not be claimable (AT-23b)", state)
	}
}

// walkTo drives an attempt from its birth state to target through LEGAL edges
// only. Forcing the column instead trips the schema's transition trigger —
// which is the trigger working — so the test walks, and the walk itself proves
// the claimable set is reachable.
func walkTo(t *testing.T, repo *billingattemptrepo.PostgresRepository, a *billingattempt.Attempt, target billingcontract.AttemptState) {
	t.Helper()
	ctx := context.Background()
	ceiling := decimal.RequireFromString("60.000000000000")

	// The DISPATCHING edge carries stale_after, exactly as Coordinator.markDispatching
	// writes it (`now + max_request_duration + clock_skew`). It is not decoration
	// here: the schema makes it a CHECK on every post-dispatch state, because a
	// post-dispatch row without one is invisible to both the reaper and the finalizer
	// — an invisible, permanently held customer credit. A test helper that skipped it
	// would be writing a row the real coordinator cannot produce.
	staleAfter := time.Now().UTC().Add(11 * time.Minute)

	step := func(from billingcontract.AttemptState, to billingcontract.AttemptState, amount *decimal.Decimal) {
		t.Helper()
		tr := billingattempt.Transition{
			ExecutionID:      a.ExecutionID,
			From:             []billingcontract.AttemptState{from},
			To:               to,
			AuthorizedAmount: amount,
		}
		if to == billingcontract.AttemptDispatching {
			tr.StaleAfter = &staleAfter
		}
		_, err := repo.Apply(ctx, tr)
		require.NoError(t, err, "walking to %s: %s -> %s", target, from, to)
	}

	if target == billingcontract.AttemptLimitReserved {
		return
	}
	step(billingcontract.AttemptLimitReserved, billingcontract.AttemptAdmitted, &ceiling)
	if target == billingcontract.AttemptAdmitted {
		return
	}
	step(billingcontract.AttemptAdmitted, billingcontract.AttemptDispatching, nil)
	if target == billingcontract.AttemptDispatching {
		return
	}
	if target == billingcontract.AttemptUncertain {
		step(billingcontract.AttemptDispatching, billingcontract.AttemptUncertain, nil)
		return
	}
	step(billingcontract.AttemptDispatching, billingcontract.AttemptProviderAccepted, nil)
	if target == billingcontract.AttemptProviderAccepted {
		return
	}
	step(billingcontract.AttemptProviderAccepted, billingcontract.AttemptSettling, nil)
	require.Equal(t, billingcontract.AttemptSettling, target, "walkTo has no route to %s", target)
}
