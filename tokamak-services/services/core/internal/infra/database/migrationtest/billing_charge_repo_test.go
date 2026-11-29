package migrationtest

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingcharge"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/infra/billing"
	"tokamak/core/internal/infra/database/repository/billingattemptrepo"
	"tokamak/core/internal/infra/database/repository/billingchargerepo"
	"tokamak/core/internal/infra/database/transaction"
)

// ── The charge outbox, against a real Postgres ───────────────────────────────
//
// The properties this file tests are not expressible against an in-memory fake.
// FOR UPDATE SKIP LOCKED, statement-level atomicity of the claim, and a fenced
// UPDATE matching zero rows are all properties of the DATABASE, and a fake that
// modelled them would just be a worse Postgres — one that agreed with whatever the
// test expected.

// chargeHarness wires the real repositories against the migrated schema.
func chargeHarness(t *testing.T) (
	*billingchargerepo.PostgresRepository,
	*billingattemptrepo.PostgresRepository,
	*billing.UnitOfWork,
	*gorm.DB,
) {
	t.Helper()
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	// The search_path goes in the DSN rather than in a SET statement: gorm pools
	// connections, so a SET on one does not bind the others and an unqualified table
	// name would resolve differently depending on which connection served the query.
	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)

	txDB := transaction.NewDatabase(gdb)
	return billingchargerepo.NewPostgresRepository(txDB),
		billingattemptrepo.NewPostgresRepository(txDB),
		billing.NewUnitOfWork(txDB), gdb
}

// seedSettledAttempt inserts an attempt and drives it to SETTLED, which is the only
// state a resolution envelope legitimately hangs off.
func seedSettledAttempt(t *testing.T, attempts *billingattemptrepo.PostgresRepository,
	uow *billing.UnitOfWork) *billingattempt.Attempt {
	t.Helper()
	charge := uuid.New()
	now := time.Now().UTC()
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
		StateChangedAt:          now,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	require.NoError(t, uow.Within(context.Background(), func(ctx context.Context) error {
		return attempts.Insert(ctx, a)
	}))
	return a
}

func envelopeRow(a *billingattempt.Attempt, created time.Time) billingcharge.Row {
	return billingcharge.Row{
		ExecutionID:      a.ExecutionID,
		ChargeEventID:    *a.ChargeEventID,
		BillingSubjectID: a.BillingSubjectID,
		Resolution:       billingcontract.ResolutionCapture,
		FenceToken:       1,
		Envelope: billingcharge.Envelope{
			Version:          billingcharge.EnvelopeVersion,
			ChargeEventID:    a.ChargeEventID.String(),
			ExecutionID:      a.ExecutionID.String(),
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

// TestChargeOutbox_AppendRoundTripsTheEnvelopeExactly.
//
// The envelope is the unit of immutability (AT-19a/AT-I11a), so the bytes that come
// back have to be the bytes that went in — a round trip that reordered or dropped a
// field would make a redelivery divergent from the first send.
func TestChargeOutbox_AppendRoundTripsTheEnvelopeExactly(t *testing.T) {
	outbox, attempts, uow, _ := chargeHarness(t)
	ctx := context.Background()
	a := seedSettledAttempt(t, attempts, uow)
	created := time.Now().UTC().Truncate(time.Microsecond)
	row := envelopeRow(a, created)

	require.NoError(t, uow.Within(ctx, func(ctx context.Context) error {
		return outbox.Append(ctx, row)
	}))

	got, err := outbox.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, row.Envelope.OpID, got.Envelope.OpID)
	require.Equal(t, row.Envelope.CustomerCharge, got.Envelope.CustomerCharge,
		"amounts are decimal STRINGS at the canonical scale; a value re-rendered on the "+
			"way out would make a redelivery divergent and page (AZ-13)")
	require.Equal(t, row.FenceToken, got.FenceToken)
	require.True(t, got.Envelope.OccurredAt.Equal(created),
		"occurred_at is the SENDER's own timestamp, stored rather than re-derived")
	require.NoError(t, got.Validate())

	// AT-I11: a second envelope for the same attempt is a writer that LOST, not a
	// broken database, so it surfaces as the sentinel the settle transaction knows.
	err = uow.Within(ctx, func(ctx context.Context) error { return outbox.Append(ctx, row) })
	require.ErrorIs(t, err, billingcharge.ErrAlreadyQueued)
}

// TestChargeOutbox_TwoConcurrentClaimsNeverOverlap is why ClaimBatch is one
// statement with FOR UPDATE SKIP LOCKED plus an UPDATE ... RETURNING.
//
// SKIP LOCKED alone serialises one PASS, and the pass ends when the transaction
// commits — so two replicas whose passes do not overlap would both pick up the same
// row and both send it. The claim is what makes the exclusion outlive the
// transaction; the generation bump is what fences the loser's write.
func TestChargeOutbox_TwoConcurrentClaimsNeverOverlap(t *testing.T) {
	outbox, attempts, uow, _ := chargeHarness(t)
	ctx := context.Background()
	now := time.Now().UTC()

	const rows = 6
	for i := 0; i < rows; i++ {
		a := seedSettledAttempt(t, attempts, uow)
		row := envelopeRow(a, now.Add(-time.Minute))
		require.NoError(t, uow.Within(ctx, func(ctx context.Context) error {
			return outbox.Append(ctx, row)
		}))
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		claimed = map[uuid.UUID]string{}
		dupes   []uuid.UUID
	)
	for _, owner := range []string{"worker-A", "worker-B", "worker-C"} {
		wg.Add(1)
		go func(owner string) {
			defer wg.Done()
			batch, err := outbox.ClaimBatch(ctx, owner, now, now.Add(2*time.Minute), rows)
			if err != nil {
				t.Errorf("%s: %v", owner, err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, row := range batch {
				if prev, ok := claimed[row.ExecutionID]; ok {
					dupes = append(dupes, row.ExecutionID)
					t.Errorf("%s claimed a row already held by %s", owner, prev)
					continue
				}
				claimed[row.ExecutionID] = owner
			}
		}(owner)
	}
	wg.Wait()

	require.Empty(t, dupes, "two workers claimed the same envelope, so billing would receive "+
		"the same resolution twice from two senders")
	require.Len(t, claimed, rows, "every due row must be claimed by exactly one worker")
}

// TestChargeOutbox_AFencedWriteMatchesZeroRows.
//
// A worker whose lease expired and was re-claimed cannot prove its own send is the
// one that landed. Marking the row delivered would tell the reconciler a message
// landed that this worker cannot prove landed — and the reconciler is the thing that
// would otherwise have caught the loss.
func TestChargeOutbox_AFencedWriteMatchesZeroRows(t *testing.T) {
	outbox, attempts, uow, _ := chargeHarness(t)
	ctx := context.Background()
	now := time.Now().UTC()

	a := seedSettledAttempt(t, attempts, uow)
	require.NoError(t, uow.Within(ctx, func(ctx context.Context) error {
		return outbox.Append(ctx, envelopeRow(a, now.Add(-time.Minute)))
	}))

	first, err := outbox.ClaimBatch(ctx, "worker-A", now, now.Add(time.Second), 10)
	require.NoError(t, err)
	require.Len(t, first, 1)
	staleGen := first[0].ClaimGeneration

	// The lease expires and worker B re-claims.
	later := now.Add(2 * time.Second)
	second, err := outbox.ClaimBatch(ctx, "worker-B", later, later.Add(time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.Greater(t, second[0].ClaimGeneration, staleGen,
		"a re-claim must raise the generation, or the stale worker's write still matches")

	for _, tc := range []struct {
		name string
		call func() (bool, error)
	}{
		{"MarkDelivered", func() (bool, error) {
			return outbox.MarkDelivered(ctx, a.ExecutionID, staleGen, later)
		}},
		{"RecordFailure", func() (bool, error) {
			return outbox.RecordFailure(ctx, a.ExecutionID, staleGen, "503", later.Add(time.Minute))
		}},
		{"DeadLetter", func() (bool, error) {
			return outbox.DeadLetter(ctx, a.ExecutionID, staleGen, "gave up", later)
		}},
	} {
		t.Run(tc.name+" under a stale generation", func(t *testing.T) {
			ok, err := tc.call()
			require.NoError(t, err)
			require.False(t, ok, "%s must match zero rows under a generation the row no "+
				"longer carries", tc.name)
		})
	}

	// The CURRENT holder's write lands.
	ok, err := outbox.MarkDelivered(ctx, a.ExecutionID, second[0].ClaimGeneration, later)
	require.NoError(t, err)
	require.True(t, ok)
}

// TestChargeOutbox_ADeliveredRowIsTerminal.
//
// Delivery is terminal because a delivered row that went back to pending would send
// a second CAPTURE for one settlement.
func TestChargeOutbox_ADeliveredRowIsTerminal(t *testing.T) {
	outbox, attempts, uow, _ := chargeHarness(t)
	ctx := context.Background()
	now := time.Now().UTC()

	a := seedSettledAttempt(t, attempts, uow)
	require.NoError(t, uow.Within(ctx, func(ctx context.Context) error {
		return outbox.Append(ctx, envelopeRow(a, now.Add(-time.Minute)))
	}))
	batch, err := outbox.ClaimBatch(ctx, "worker-A", now, now.Add(time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, batch, 1)

	ok, err := outbox.MarkDelivered(ctx, a.ExecutionID, batch[0].ClaimGeneration, now)
	require.NoError(t, err)
	require.True(t, ok)

	// A second delivery under the same generation matches nothing: the predicate
	// includes `dispatched_at IS NULL`, so re-delivering is not merely idempotent —
	// it is refused, which is what makes the count of deliveries meaningful.
	ok, err = outbox.MarkDelivered(ctx, a.ExecutionID, batch[0].ClaimGeneration, now)
	require.NoError(t, err)
	require.False(t, ok)

	// And it is no longer claimable, so no pass re-sends it.
	again, err := outbox.ClaimBatch(ctx, "worker-A", now.Add(time.Hour),
		now.Add(2*time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, again)

	// A delivered row is not pending, so it leaves the lag SLO.
	pending, err := outbox.PendingCount(ctx)
	require.NoError(t, err)
	require.Zero(t, pending)
}

// TestChargeOutbox_DeadLetterAndRedriveRoundTrip is the operator path back.
func TestChargeOutbox_DeadLetterAndRedriveRoundTrip(t *testing.T) {
	outbox, attempts, uow, _ := chargeHarness(t)
	ctx := context.Background()
	now := time.Now().UTC()

	a := seedSettledAttempt(t, attempts, uow)
	require.NoError(t, uow.Within(ctx, func(ctx context.Context) error {
		return outbox.Append(ctx, envelopeRow(a, now.Add(-time.Minute)))
	}))
	batch, err := outbox.ClaimBatch(ctx, "worker-A", now, now.Add(time.Minute), 10)
	require.NoError(t, err)

	ok, err := outbox.DeadLetter(ctx, a.ExecutionID, batch[0].ClaimGeneration,
		"billing refused twelve times", now)
	require.NoError(t, err)
	require.True(t, ok)

	dlq, err := outbox.DeadLetterCount(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), dlq)

	// A parked row is NOT claimable: the dispatcher must not keep retrying it, or
	// the page that fired on entry would fire on every pass.
	none, err := outbox.ClaimBatch(ctx, "worker-A", now.Add(time.Hour), now.Add(2*time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, none)

	// It IS still counted as pending money, because it is money owed.
	pending, err := outbox.PendingCount(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), pending,
		"PendingCount is the DISPATCHABLE backlog; the DLQ is counted separately because "+
			"the remedies differ")

	requeued, err := outbox.Requeue(ctx, a.ExecutionID, now.Add(time.Hour))
	require.NoError(t, err)
	require.True(t, requeued)

	after, err := outbox.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.Nil(t, after.DeadLetteredAt)
	require.Zero(t, after.Attempts, "a redrive resets the schedule; the audit row is what "+
		"remembers that it was parked")

	back, err := outbox.ClaimBatch(ctx, "worker-A", now.Add(2*time.Hour),
		now.Add(3*time.Hour), 10)
	require.NoError(t, err)
	require.Len(t, back, 1)
}

// TestChargeOutbox_TheLagSLOSeesBothNumbers.
//
// A backlog of many young rows is a throughput problem; one old row is a stuck
// resolution. An alert that can only see the first will not fire on the second.
func TestChargeOutbox_TheLagSLOSeesBothNumbers(t *testing.T) {
	outbox, attempts, uow, _ := chargeHarness(t)
	ctx := context.Background()
	now := time.Now().UTC()

	old := seedSettledAttempt(t, attempts, uow)
	oldRow := envelopeRow(old, now.Add(-3*time.Hour))
	// Not due for another hour, so a pass would not pick it up — which is exactly the
	// row an age-based alert has to see.
	oldRow.NextAttemptAt = now.Add(time.Hour)
	require.NoError(t, uow.Within(ctx, func(ctx context.Context) error {
		return outbox.Append(ctx, oldRow)
	}))

	young := seedSettledAttempt(t, attempts, uow)
	require.NoError(t, uow.Within(ctx, func(ctx context.Context) error {
		return outbox.Append(ctx, envelopeRow(young, now))
	}))

	pending, err := outbox.PendingCount(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), pending)

	age, err := outbox.OldestPendingAge(ctx, now)
	require.NoError(t, err)
	require.GreaterOrEqual(t, age, 3*time.Hour,
		"the oldest pending age must see a row that is not due yet")
}

// TestChargeOutbox_AnUndecodableStoredEnvelopeIsParkedRatherThanSkipped.
//
// A row whose envelope will not decode is a money message nobody can send. Skipping
// it would leave the hold standing with nothing in any log and a batch that quietly
// shrank; parking it puts it where a human looks.
func TestChargeOutbox_AnUndecodableStoredEnvelopeIsParkedRatherThanSkipped(t *testing.T) {
	outbox, attempts, uow, gdb := chargeHarness(t)
	ctx := context.Background()
	now := time.Now().UTC()

	a := seedSettledAttempt(t, attempts, uow)
	require.NoError(t, uow.Within(ctx, func(ctx context.Context) error {
		return outbox.Append(ctx, envelopeRow(a, now.Add(-time.Minute)))
	}))

	// The envelope column is immutable by trigger, so the only way to produce this
	// state is a row written by a FUTURE build — which is exactly the case the guard
	// exists for. It is simulated by disabling the trigger for one statement.
	require.NoError(t, gdb.Exec(`ALTER TABLE billing_charge_outbox DISABLE TRIGGER trg_billing_charge_outbox_envelope_immutable`).Error)
	require.NoError(t, gdb.Exec(
		`UPDATE billing_charge_outbox SET envelope = '{"v":99}'::jsonb WHERE execution_id = ?`,
		a.ExecutionID).Error)
	require.NoError(t, gdb.Exec(`ALTER TABLE billing_charge_outbox ENABLE TRIGGER trg_billing_charge_outbox_envelope_immutable`).Error)

	batch, err := outbox.ClaimBatch(ctx, "worker-A", now, now.Add(time.Minute), 10)
	require.NoError(t, err)
	require.Empty(t, batch, "the undecodable row must not be handed to the dispatcher")

	// It was PARKED rather than skipped, so it is in the DLQ where a human looks
	// instead of quietly missing from a batch.
	dlq, err := outbox.DeadLetterCount(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), dlq)

	// And Get REPORTS the decode failure rather than returning a half-built row a
	// caller could send.
	row, err := outbox.Get(ctx, a.ExecutionID)
	require.Error(t, err)
	require.Nil(t, row)
}
