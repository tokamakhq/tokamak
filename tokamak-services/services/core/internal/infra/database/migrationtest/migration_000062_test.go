package migrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
)

// Test000062_ClaimBlocksDispatchAtTheDatabase runs against the real predicate.
//
// The claim exists so a reaper that has already released a hold cannot be beaten
// to ADMITTED -> DISPATCHING by a handler. Asserting it in the repository test
// rather than only against a fake matters because the exclusion IS the WHERE
// clause: a fake can be written to agree with the code by accident.
func Test000062_ClaimBlocksDispatchAtTheDatabase(t *testing.T) {
	repo, uow, _ := repoHarness(t)
	ctx := context.Background()
	a := seedRepoAttempt(t, repo, uow)
	walkTo(t, repo, a, billingcontract.AttemptAdmitted)

	// The reaper claims it. Age it past the floor first, since a live admission is
	// deliberately not claimable.
	claimed, err := repo.ClaimForCompensation(ctx, billingattempt.CompensationClaim{
		OwnerID: "reaper-a",
		Now:     time.Now().Add(time.Hour),
		Lease:   time.Minute,
		MinAge:  time.Second,
		Limit:   10,
	})
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.True(t, claimed[0].CompensationClaimed())
	require.Equal(t, "reaper-a", *claimed[0].CompensationOwner)

	// Now the handler tries to dispatch. Its hold may already be gone.
	_, err = repo.Apply(ctx, billingattempt.Transition{
		ExecutionID:                a.ExecutionID,
		From:                       []billingcontract.AttemptState{billingcontract.AttemptAdmitted},
		To:                         billingcontract.AttemptDispatching,
		RequireNoCompensationClaim: true,
	})
	require.ErrorIs(t, err, billingattempt.ErrStateConflict)
	require.Contains(t, err.Error(), "claimed for compensation")

	// The row must not have moved.
	current, err := repo.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.Equal(t, billingcontract.AttemptAdmitted, current.State)
}

// Test000062_LiveAdmissionsAreNotClaimable is the other half. Without the age
// floor the claim makes things WORSE: every in-flight admission looks abandoned,
// gets claimed, has its hold cancelled, and its handler is then blocked from
// dispatching a request the customer is waiting on.
func Test000062_LiveAdmissionsAreNotClaimable(t *testing.T) {
	repo, uow, _ := repoHarness(t)
	ctx := context.Background()
	a := seedRepoAttempt(t, repo, uow)
	walkTo(t, repo, a, billingcontract.AttemptAdmitted)

	// A floor an hour wide: the attempt was created seconds ago.
	claimed, err := repo.ClaimForCompensation(ctx, billingattempt.CompensationClaim{
		OwnerID: "reaper-a", Now: time.Now(), Lease: time.Minute, MinAge: time.Hour, Limit: 10,
	})
	require.NoError(t, err)
	require.Empty(t, claimed, "a live in-flight admission must not be claimable")

	// And it can still be dispatched, which is the point.
	//
	// stale_after travels on the edge exactly as Coordinator.markDispatching writes
	// it. The schema makes it a CHECK on every post-dispatch state: a row
	// without one is invisible to both the reaper and the finalizer, which is a
	// permanently held customer credit no sweep ever looks at.
	staleAfter := time.Now().UTC().Add(11 * time.Minute)
	outcome, err := repo.Apply(ctx, billingattempt.Transition{
		ExecutionID:                a.ExecutionID,
		From:                       []billingcontract.AttemptState{billingcontract.AttemptAdmitted},
		To:                         billingcontract.AttemptDispatching,
		StaleAfter:                 &staleAfter,
		RequireNoCompensationClaim: true,
	})
	require.NoError(t, err)
	require.Equal(t, billingattempt.OutcomeApplied, outcome)
}

// Test000062_ExpiredClaimIsTakenOverButNeverCleared covers the takeover path and
// the write-once rule together.
//
// A compensator that crashed mid-cancel must not leave the attempt stuck, so the
// lease expiring lets another worker re-run the idempotent cancels. But the claim
// itself is never cleared: clearing it would re-open the attempt for dispatch
// after core had already asked billing to release its hold.
func Test000062_ExpiredClaimIsTakenOverButNeverCleared(t *testing.T) {
	repo, uow, gdb := repoHarness(t)
	ctx := context.Background()
	a := seedRepoAttempt(t, repo, uow)
	walkTo(t, repo, a, billingcontract.AttemptAdmitted)

	base := time.Now().Add(time.Hour)
	first, err := repo.ClaimForCompensation(ctx, billingattempt.CompensationClaim{
		OwnerID: "reaper-a", Now: base, Lease: time.Minute, MinAge: time.Second, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, first, 1)
	claimedAt := *first[0].CompensationClaimedAt

	// Inside the lease, nobody else gets it.
	second, err := repo.ClaimForCompensation(ctx, billingattempt.CompensationClaim{
		OwnerID: "reaper-b", Now: base.Add(30 * time.Second), Lease: time.Minute,
		MinAge: time.Second, Limit: 10,
	})
	require.NoError(t, err)
	require.Empty(t, second, "a live claim is exclusive")

	// Past it, another worker takes over — and the ORIGINAL claim timestamp
	// survives, because the claim is write-once.
	third, err := repo.ClaimForCompensation(ctx, billingattempt.CompensationClaim{
		OwnerID: "reaper-b", Now: base.Add(2 * time.Minute), Lease: time.Minute,
		MinAge: time.Second, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, third, 1, "an expired claim must be takeable, or the hold is stuck forever")
	require.Equal(t, "reaper-b", *third[0].CompensationOwner, "ownership moves")
	require.WithinDuration(t, claimedAt, *third[0].CompensationClaimedAt, time.Millisecond,
		"but the claim instant is write-once: the attempt has been compensated-against since then")

	// And the trigger refuses an attempt to clear it.
	err = gdb.Exec(
		"UPDATE billing_attempts SET compensation_claimed_at = NULL WHERE execution_id = ?",
		a.ExecutionID).Error
	require.Error(t, err)
	require.Contains(t, err.Error(), "may not be cleared")
}

// Test000062_StrandObligationSurvivesAndDischarges runs against the real predicate. A failed Strand that is only logged is forgotten: the
// reaper's recovery for an UNCERTAIN row is "finalize", never "strand again".
func Test000062_StrandObligationSurvivesAndDischarges(t *testing.T) {
	repo, uow, _ := repoHarness(t)
	ctx := context.Background()
	a := seedRepoAttempt(t, repo, uow)
	walkTo(t, repo, a, billingcontract.AttemptDispatching)

	// The transition into UNCERTAIN carries the obligation and its schedule
	// together — a pending obligation with no due time would either never be
	// picked up or spin.
	due := time.Now().Add(-time.Minute)
	_, err := repo.Apply(ctx, billingattempt.Transition{
		ExecutionID:        a.ExecutionID,
		From:               []billingcontract.AttemptState{billingcontract.AttemptDispatching},
		To:                 billingcontract.AttemptUncertain,
		SetStrandPending:   true,
		CompensationNextAt: &due,
	})
	require.NoError(t, err)

	current, err := repo.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.True(t, current.StrandPending)

	retries, err := repo.ClaimStrandRetries(ctx, billingattempt.CompensationClaim{
		OwnerID: "reaper-a", Now: time.Now(), Lease: time.Minute, MinAge: time.Second, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, retries, 1, "an unacknowledged strand must be retryable")

	// Inside the new lease it is not re-claimed, so two workers do not both retry.
	again, err := repo.ClaimStrandRetries(ctx, billingattempt.CompensationClaim{
		OwnerID: "reaper-b", Now: time.Now(), Lease: time.Minute, MinAge: time.Second, Limit: 10,
	})
	require.NoError(t, err)
	require.Empty(t, again)

	require.NoError(t, repo.DischargeStrandObligation(ctx, a.ExecutionID))
	current, err = repo.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.False(t, current.StrandPending)
	require.Nil(t, current.CompensationNextAt)

	// Discharged, it is never retried again.
	none, err := repo.ClaimStrandRetries(ctx, billingattempt.CompensationClaim{
		OwnerID: "reaper-a", Now: time.Now().Add(time.Hour), Lease: time.Minute,
		MinAge: time.Second, Limit: 10,
	})
	require.NoError(t, err)
	require.Empty(t, none)
}

// Test000062_ProviderChildStateAndKey covers the child-before-call schema
// (findings 3, 4): a DISPATCHING child cannot be billable, and the request key is
// unique because it IS the identity of a provider interaction — two rows sharing
// one would be a single interaction recorded twice, and a settlement summing the
// children would double-count its cost.
func Test000062_ProviderChildStateAndKey(t *testing.T) {
	repo, uow, gdb := repoHarness(t)
	ctx := context.Background()
	a := seedRepoAttempt(t, repo, uow)
	// A child may only be appended to a parent that admits one, and
	// ADMITTED is where the first call is opened from.
	walkTo(t, repo, a, billingcontract.AttemptAdmitted)

	key := uuid.New()
	require.NoError(t, uow.Within(ctx, func(txCtx context.Context) error {
		_, err := repo.AppendProvider(txCtx, &billingattempt.ProviderAttempt{
			ExecutionID:    a.ExecutionID,
			State:          billingattempt.ProviderDispatching,
			RequestKey:     &key,
			ProviderKey:    "anthropic",
			PricingVersion: "pv-1",
			StartedAt:      time.Now(),
		})
		return err
	}))

	kids, err := repo.ListProviders(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.Len(t, kids, 1)
	require.Equal(t, billingattempt.ProviderDispatching, kids[0].State)
	require.Equal(t, key, *kids[0].RequestKey)

	// A DISPATCHING child cannot be billable (AT-39): it has no evidence yet.
	// Over-determined — it breaks the schema's billable_needs_evidence rule as well —
	// so only the rejection is asserted here.
	err = gdb.Exec(
		"UPDATE billing_attempt_providers SET billable = true WHERE execution_id = ? AND child_seq = 0",
		a.ExecutionID).Error
	require.Error(t, err)

	// Isolated to the schema's own rule: a DISPATCHING child may not claim a rated
	// figure either. Nothing has been observed yet, so a figure here would let a
	// settlement rest on evidence nobody has (AT-28l), and billable stays false so
	// the schema rule is satisfied.
	err = gdb.Exec(
		"UPDATE billing_attempt_providers SET rated_actual_known = true "+
			"WHERE execution_id = ? AND child_seq = 0", a.ExecutionID).Error
	require.Error(t, err)
	require.Contains(t, err.Error(), "dispatching_has_no_evidence")

	// Resolving it is exactly-once: the predicate requires DISPATCHING, so a
	// retried annotation matches nothing rather than overwriting a resolution.
	reqID := "req_abc"
	require.NoError(t, repo.RecordProviderOutcome(ctx, billingattempt.ProviderOutcome{
		ExecutionID: a.ExecutionID, ChildSeq: 0,
		State: billingattempt.ProviderAccepted, ProviderRequestID: &reqID, At: time.Now(),
	}))
	kids, err = repo.ListProviders(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.Equal(t, billingattempt.ProviderAccepted, kids[0].State)
	require.Equal(t, reqID, *kids[0].ProviderRequestID)

	err = repo.RecordProviderOutcome(ctx, billingattempt.ProviderOutcome{
		ExecutionID: a.ExecutionID, ChildSeq: 0,
		State: billingattempt.ProviderFailed, At: time.Now(),
	})
	require.Error(t, err, "a resolved child must not be re-resolved")
	require.Contains(t, err.Error(), "already resolved")

	// The key is unique: reusing it is one interaction recorded twice, and a
	// settlement summing the children would double-count its cost.
	//
	// Asserted AFTER the first child resolved, so the only rule that can refuse it
	// is the request-key one. With the first child still DISPATCHING this insert
	// breaks the schema's one-in-flight index as well, and which of two unique indexes
	// reports the violation is not something a test may rely on.
	err = uow.Within(ctx, func(txCtx context.Context) error {
		_, appendErr := repo.AppendProvider(txCtx, &billingattempt.ProviderAttempt{
			ExecutionID:    a.ExecutionID,
			State:          billingattempt.ProviderDispatching,
			RequestKey:     &key,
			ProviderKey:    "openai",
			PricingVersion: "pv-1",
			StartedAt:      time.Now(),
		})
		return appendErr
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "uq_billing_attempt_providers_request_key")
}
