package migrationtest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingbreaker"
	"tokamak/core/internal/domain/billingcharge"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/billing"
	"tokamak/core/internal/infra/database/repository/billingattemptrepo"
	"tokamak/core/internal/infra/database/repository/billingbreakerrepo"
	"tokamak/core/internal/infra/database/repository/billingchargerepo"
	"tokamak/core/internal/infra/database/repository/billingsettlerepo"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
	"tokamak/core/internal/infra/database/transaction"
)

// ── The settlement half, end to end, against a real Postgres ─────────────────
//
// WHY THIS IS THE E2E AND NOT A LIVE BILLING SERVICE. `services/billing` does not
// exist in this module: it is a separate Go module on a separate branch stack, so a
// test here cannot start it. What CAN be built faithfully is the half that matters
// for these invariants — the whole core-side transaction over real tables, with the
// peer replaced by a store-backed authorization the ADR-0001 protocol is driven
// against (see storeBackedBilling below). That is a fake of the TRANSPORT, not of
// the protocol: the state machine it applies is billingcontract's own, so a
// settlement that would be refused by the real peer is refused here too.
//
// Everything else is real: the attempt repository, the resolution table with its
// CHECK constraints and immutability trigger, the token_usage insert with its three
// trigger-maintained rollups, the outbox with its claim and its fence, the
// dispatcher, and the reconciler reading it all back through four LEFT JOINs.

// settlementStack is every real component one settlement touches.
type settlementStack struct {
	attempts *billingattemptrepo.PostgresRepository
	settle   *billingsettlerepo.PostgresRepository
	outbox   *billingchargerepo.PostgresRepository
	breaker  *billingbreaker.Breaker
	uow      *billing.UnitOfWork
	gdb      *gorm.DB
	// h is kept so a test can derive the rollup buckets a raw seed cannot: the schema
	// retired the AFTER INSERT triggers that used to make them.
	h *Harness

	settler    *billingsettle.Settler
	dispatcher *billingcharge.Dispatcher
	reconciler *billingsettle.Reconciler
	peer       *storeBackedBilling
	clock      *e2eClock
}

type e2eClock struct{ at time.Time }

func (c *e2eClock) Now() time.Time { return c.at }

// storeBackedBilling is the peer, driven through the CONTRACT's own transition
// function rather than through a hand-written switch.
//
// That is what makes it a fake of the transport and not of the protocol: AZ-22's
// fence precedence, AZ-13's divergence check and the idempotent redelivery of a
// stored result are all decided by billingcontract.TransitionAuthorization, so this
// peer refuses exactly what the real one refuses. A bespoke switch would agree with
// whatever the test expected.
type storeBackedBilling struct {
	// state is the authorization as billing holds it, keyed on charge_event_id.
	state map[string]*peerAuthorization
	// fail makes the next N deliveries fail with a transport error, so the retry
	// and dead-letter paths can be driven without a network.
	fail int

	deliveries int
}

type peerAuthorization struct {
	state      billingcontract.AuthorizationState
	fenceToken int64
	// applied is the envelope that resolved it, kept so a redelivery can be
	// answered with the stored result rather than re-applied.
	applied *billingcharge.Envelope
}

func newStoreBackedBilling() *storeBackedBilling {
	return &storeBackedBilling{state: map[string]*peerAuthorization{}}
}

// authorize is the B-side of admission: it is called by the test rather than by
// core, because C1's admission path is not what this file exercises.
func (b *storeBackedBilling) authorize(chargeEventID string) {
	b.state[chargeEventID] = &peerAuthorization{state: billingcontract.AuthorizationActive}
}

// Resolve applies one envelope, or explains why it cannot.
//
// EVERY DECISION COMES FROM billingcontract.TransitionAuthorization. That is what
// makes this a fake of the transport rather than of the protocol: AZ-22's fence
// precedence, AZ-13's divergence verdict and the idempotent stored-result answer
// are the contract's own table, so this peer refuses exactly what the real one
// refuses. A hand-written switch would agree with whatever the test expected,
// which is the failure mode a protocol fake exists to avoid.
func (b *storeBackedBilling) Resolve(_ context.Context, e billingcharge.Envelope) error {
	b.deliveries++
	if b.fail > 0 {
		b.fail--
		// A TRANSPORT failure, which is emphatically not a statement about the
		// message: it is the case retries exist for.
		return fmt.Errorf("the billing peer is unreachable")
	}

	op := billingcontract.OpCapture
	if e.Resolution == string(billingcontract.ResolutionRelease) {
		op = billingcontract.OpRelease
	}

	auth, ok := b.state[e.ChargeEventID]
	if !ok {
		// No row at all. The contract answers this from AuthorizationAbsent, and the
		// answer is a refusal rather than an invention.
		return b.answer(billingcontract.AuthorizationAbsent, op, billingcontract.PayloadNA, nil, e)
	}

	// AZ-22: FENCE PRECEDENCE IS EVALUATED FIRST, before any payload comparison. It
	// is licensed to be first only because a lower fence proves a fenced-out writer
	// rather than an artefact of re-derivation — which holds because AT-19a makes the
	// envelope immutable, so nothing re-derives it.
	if e.FenceToken < auth.fenceToken {
		return peerRefusal{code: billingcontract.CodeFencedOut}
	}

	relation := billingcontract.PayloadNA
	if auth.applied != nil {
		relation = billingcontract.PayloadEqual
		if *auth.applied != e {
			relation = billingcontract.PayloadDivergent
		}
	}
	return b.answer(auth.state, op, relation, auth, e)
}

// answer applies the contract's outcome, mutating the stored authorization only
// when the outcome says money moved.
func (b *storeBackedBilling) answer(from billingcontract.AuthorizationState,
	op billingcontract.AuthorizationOp, relation billingcontract.PayloadRelation,
	auth *peerAuthorization, e billingcharge.Envelope) error {
	out, ok := billingcontract.TransitionAuthorization(from, op, relation)
	if !ok {
		return peerRefusal{code: "the transition table is incomplete"}
	}
	if out.HTTPStatus >= 400 {
		return peerRefusal{code: out.Code}
	}
	// A 2xx. The state advances to whatever the table says, and the envelope is
	// stored so a redelivery is answered with the stored result rather than applied
	// twice.
	if auth != nil {
		auth.state, auth.fenceToken = out.Next, e.FenceToken
		if auth.applied == nil {
			stored := e
			auth.applied = &stored
		}
	}
	return nil
}

// peerRefusal is the peer's 4xx, classified for permanence the same way the real
// transport classifies it (infra/billing.permanentResolutionCodes).
//
// fenced_out is deliberately NOT permanent: it means another worker holds a higher
// token, and the row this worker is holding will be superseded rather than needing a
// human.
type peerRefusal struct{ code string }

func (r peerRefusal) Error() string { return "billing refused: " + r.code }

func (r peerRefusal) Permanent() bool {
	switch r.code {
	case billingcontract.CodeNoncanonicalPayload,
		billingcontract.CodeSemanticsConflict,
		billingcontract.CodeCaptureConflict,
		billingcontract.CodeReleaseConflict,
		billingcontract.CodeAlreadyCaptured,
		billingcontract.CodeAlreadyReleased,
		billingcontract.CodeCancelOverCapture,
		billingcontract.CodeAuthorizationCancelled,
		billingcontract.CodeAlreadyTerminal,
		billingcontract.CodeUnknownAuthorization,
		billingcontract.CodeOutsideReplayHorizon:
		return true
	default:
		return false
	}
}

type openDeliveryGate struct{}

func (openDeliveryGate) DeliveryEnabled() bool { return true }

// noopLimits stands in for the usage-limit service.
//
// The reservation half is C0's and is covered by its own tests; what matters here
// is that the settler CALLS it inside the transaction, which the settler's unit
// tests assert. Wiring the real service would pull in policy and window tables
// that have nothing to do with the invariants under test.
type noopLimits struct{ calls int }

func (n *noopLimits) Finalize(context.Context, string, int, decimal.Decimal) error {
	n.calls++
	return nil
}

// breakerTripper adapts the real breaker, exactly as infra does.
type breakerTripper struct{ b *billingbreaker.Breaker }

func (t breakerTripper) Trip(ctx context.Context, producer billingroute.Producer,
	provider, pricingVersion string, excess decimal.Decimal, reason string) error {
	_, err := t.b.Trip(ctx, billingbreaker.Key{
		Producer: producer, Provider: provider, PricingVersion: pricingVersion,
	}, excess, reason)
	return err
}

// usageWriter is the real token_usage insert, joining the settle transaction.
type usageWriter struct{ svc *tokenusage.Service }

func (w usageWriter) Record(ctx context.Context, u billingsettle.UsageRow) error {
	execID := u.ExecutionID.String()
	var orgID *int64
	if u.OrganizationID != nil {
		v := int64(*u.OrganizationID)
		orgID = &v
	}
	return w.svc.RecordSettled(ctx, &tokenusage.TokenUsage{
		UserID:              fmt.Sprintf("%d", u.UserID),
		OrganizationID:      orgID,
		ExecutionID:         &execID,
		Model:               u.Model,
		Provider:            u.Provider,
		Source:              u.Source,
		PromptTokens:        u.PromptTokens,
		CompletionTokens:    u.CompletionTokens,
		CacheReadTokens:     u.CacheReadTokens,
		CacheCreationTokens: u.CacheWriteTokens,
		EstimatedCostUSD:    u.Cost,
		// Claude Pool attribution, exactly as infra/billing.SettlementUsageWriter copies it.
		CredentialSource: u.CredentialSource,
		PoolCredentialID: u.PoolCredentialID,
	})
}

func newSettlementStack(t *testing.T) *settlementStack {
	t.Helper()
	h := New(t)
	// LATEST, not a pinned version: the reconciler reads the schema's shortfall verb
	// (B2) and the usage writer emits the v081 columns, so the stack has to be at
	// least as new as both — and a stack pinned behind the schema the code was
	// written for is how a repository change ships untested.
	h.MigrateTo(t, baselineVersion)

	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)

	txDB := transaction.NewDatabase(gdb)
	attempts := billingattemptrepo.NewPostgresRepository(txDB)
	settle := billingsettlerepo.NewPostgresRepository(txDB)
	outbox := billingchargerepo.NewPostgresRepository(txDB)
	uow := billing.NewUnitOfWork(txDB)
	clock := &e2eClock{at: time.Now().UTC().Truncate(time.Microsecond)}

	breaker := billingbreaker.New(billingbreakerrepo.NewPostgresRepository(txDB),
		clock.Now, 0, zerolog.Nop())

	usage := usageWriter{svc: tokenusage.NewService(tokenusagerepo.NewTokenUsageGormRepository(gdb))}
	limits := &noopLimits{}

	settler := billingsettle.NewSettler(billingsettle.Deps{
		Attempts:     attempts,
		UOW:          uow,
		Resolutions:  settle,
		Observations: settle,
		Usage:        usage,
		Limits:       limits,
		Outbox:       outbox,
		Breaker:      breakerTripper{b: breaker},
		Clock:        clock,
	}, zerolog.Nop())

	peer := newStoreBackedBilling()
	dispatcher := billingcharge.NewDispatcher(outbox, peer, openDeliveryGate{}, clock, "e2e-worker",
		billingcharge.DispatcherConfig{Batch: 50, ClaimLease: time.Minute,
			BackoffBase: time.Second, BackoffMax: time.Minute, MaxAttempts: 3}, zerolog.Nop())

	return &settlementStack{
		attempts: attempts, settle: settle, outbox: outbox, breaker: breaker,
		uow: uow, gdb: gdb, h: h, settler: settler, dispatcher: dispatcher,
		reconciler: billingsettle.NewReconciler(settle, clock, 500, zerolog.Nop()),
		peer:       peer, clock: clock,
	}
}

// admit inserts an attempt and drives it to PROVIDER_ACCEPTED the way the saga
// does, so the settlement under test starts from a state the machine can reach.
func (s *settlementStack) admit(t *testing.T, kind billingcontract.AdmissionKind,
	authorized string) *billingattempt.Attempt {
	t.Helper()
	ctx := context.Background()
	now := s.clock.Now()

	a := &billingattempt.Attempt{
		ExecutionID:             uuid.New(),
		BillingSubjectID:        "org_00000000000000ab",
		CredentialID:            "key_e2e",
		AdmissionKind:           kind,
		BillingMode:             billingattempt.ModeEnforced,
		ActivationEpoch:         1,
		Currency:                "USD",
		RouteProducer:           billingroute.ProducerChatCompletions,
		PricingVersion:          "pv-1",
		SettlementPolicyVersion: string(billingsettle.V1),
		State:                   billingcontract.AttemptLimitReserved,
		StateChangedAt:          now,
		CreatedAt:               now,
		UpdatedAt:               now,
		UsageUserID:             42,
		UsageModel:              "gpt-5",
		UsageProvider:           "openai",
	}
	if kind == billingcontract.AdmissionCreditAuthorized {
		charge := uuid.New()
		a.ChargeEventID = &charge
		amount := decimal.RequireFromString(authorized)
		a.AuthorizedAmount = &amount
		s.peer.authorize(charge.String())
	}
	require.NoError(t, s.uow.Within(ctx, func(ctx context.Context) error {
		return s.attempts.Insert(ctx, a)
	}))

	// ADMITTED, then DISPATCHING, then PROVIDER_ACCEPTED: the edges ADR-0002 §2
	// gives, walked rather than short-circuited, so the trigger that enforces the
	// edge set is exercised too.
	for _, step := range []struct {
		from []billingcontract.AttemptState
		to   billingcontract.AttemptState
	}{
		{[]billingcontract.AttemptState{billingcontract.AttemptLimitReserved},
			billingcontract.AttemptAdmitted},
		{[]billingcontract.AttemptState{billingcontract.AttemptAdmitted},
			billingcontract.AttemptDispatching},
		{[]billingcontract.AttemptState{billingcontract.AttemptDispatching},
			billingcontract.AttemptProviderAccepted},
	} {
		tr := billingattempt.Transition{ExecutionID: a.ExecutionID, From: step.from, To: step.to}
		if step.to == billingcontract.AttemptAdmitted &&
			kind == billingcontract.AdmissionCreditAuthorized {
			tr.AuthorizedAmount = a.AuthorizedAmount
		}
		if step.to == billingcontract.AttemptDispatching {
			// stale_after, exactly as Coordinator.markDispatching writes it. Migration
			// the schema makes it a CHECK on every post-dispatch state, because a row without
			// one is invisible to both the reaper and the finalizer — a permanently held
			// customer credit no sweep will ever look at.
			stale := s.clock.Now().Add(11 * time.Minute)
			tr.StaleAfter = &stale
			evidence := s.clock.Now().Add(24 * time.Hour)
			tr.EvidenceWindowUntil = &evidence
		}
		_, err := s.attempts.Apply(context.Background(), tr)
		require.NoError(t, err, "walking to %s", step.to)
	}
	got, err := s.attempts.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	return got
}

// TestSettlementE2E_OneTransactionThenDeliveryThenAGreenReconciliation is the
// happy path, asserted through the tables rather than through the return values.
func TestSettlementE2E_OneTransactionThenDeliveryThenAGreenReconciliation(t *testing.T) {
	s := newSettlementStack(t)
	ctx := context.Background()
	a := s.admit(t, billingcontract.AdmissionCreditAuthorized, "2.000000000000")

	res, err := s.settler.Settle(ctx, billingsettle.SettleRequest{
		Attempt:         a,
		Outcome:         billingsettle.OutcomeProviderSuccess,
		Observed:        e2eObserved("1.250000000000"),
		ServingProvider: "openai",
		// The Claude Pool attribution the producer stamped; it must reach the row.
		Usage: billingsettle.UsageRow{CredentialSource: e2eStr("pool"), PoolCredentialID: e2eInt64(3)},
		Now:   s.clock.Now(),
	})
	require.NoError(t, err)
	require.True(t, res.Queued)

	// The attempt is SETTLED with a RAISED fence, and the three rows agree (AT-25).
	settled, err := s.attempts.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.Equal(t, billingcontract.AttemptSettled, settled.State)
	require.Equal(t, int64(1), settled.SettlementFenceToken)

	stored, err := s.settle.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, billingcontract.ResolutionCapture, stored.Kind)
	require.Equal(t, "1.250000000000", billingsettle.Canonical(stored.Money.CustomerCharge))
	require.Equal(t, int64(1), stored.FenceToken)

	// The usage row went through the REAL insert, so its three trigger-maintained
	// rollups were updated with the customer charge and nothing else (AT-30).
	var usageCount int64
	require.NoError(t, s.gdb.Raw(
		`SELECT count(*) FROM token_usage WHERE execution_id = ?`, a.ExecutionID).
		Scan(&usageCount).Error)
	require.Equal(t, int64(1), usageCount)
	var cost decimal.Decimal
	require.NoError(t, s.gdb.Raw(
		`SELECT estimated_cost_usd FROM token_usage WHERE execution_id = ?`, a.ExecutionID).
		Scan(&cost).Error)
	require.True(t, cost.Equal(decimal.RequireFromString("1.25")),
		"usage.cost is the customer charge and nothing else (AT-30); got %s", cost)

	// The credential attribution survived the settlement writer (the projection used to drop both columns on every credit-gated request).
	var credSrc *string
	var poolID *int64
	require.NoError(t, s.gdb.Raw(
		`SELECT credential_source, pool_credential_id FROM token_usage WHERE execution_id = ?`,
		a.ExecutionID).Row().Scan(&credSrc, &poolID))
	require.NotNil(t, credSrc)
	require.Equal(t, "pool", *credSrc)
	require.NotNil(t, poolID)
	require.Equal(t, int64(3), *poolID)

	// Nothing has been DELIVERED yet, so reconciliation is RED on AT-19b — the
	// settlement is committed on this side and unknown on the other, which is exactly
	// the state the check exists to catch.
	report, err := s.reconciler.Check(ctx)
	require.NoError(t, err)
	require.False(t, report.Clean())
	require.Equal(t, "AT-19b", report.Findings[0].Rule)

	// Deliver it.
	out, err := s.dispatcher.DispatchPending(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, out.Delivered)
	require.Equal(t, 1, s.peer.deliveries)

	// NOW reconciliation is green, and the watermark advances past the row.
	report, err = s.reconciler.Check(ctx)
	require.NoError(t, err)
	require.True(t, report.Clean(), "findings: %+v", report.Findings)
	require.Equal(t, int64(1), report.Checked)
	require.NotNil(t, report.AdvancedID)
	require.Equal(t, a.ExecutionID, *report.AdvancedID)
	require.Zero(t, report.UndeliveredEnvelopes)

	// And a second pass sees nothing, because the cursor moved.
	report, err = s.reconciler.Check(ctx)
	require.NoError(t, err)
	require.Zero(t, report.Checked)
}

// TestSettlementE2E_APreC2AttemptCanStillSettle is the upgrade path, against the
// real unique index that used to block it.
//
// PR C1 shipped admission WITHOUT settlement: its producers wrote the token_usage
// row from a fire-and-forget goroutine and left the attempt at PROVIDER_ACCEPTED for
// C2 to resolve. So on the day C2 deploys, every one of those attempts already has a
// usage row carrying its execution id — and a plain INSERT hits the schema's
// unique index, rolls the whole settlement back, and does so on every finalizer pass
// FOREVER. The customer's credit is never released.
//
// The settlement adopts the row instead: it corrects the cost to the customer charge
// (AT-30 — the legacy value is an analytics estimate) and leaves every other column
// as the handler wrote it, because the handler's own observation is better than
// anything a settlement can reconstruct afterwards.
func TestSettlementE2E_APreC2AttemptCanStillSettle(t *testing.T) {
	s := newSettlementStack(t)
	ctx := context.Background()
	a := s.admit(t, billingcontract.AdmissionCreditAuthorized, "2.000000000000")

	// The row C1's goroutine wrote: real analytics content, an ESTIMATED cost, and no
	// settlement behind it.
	require.NoError(t, s.gdb.Exec(`
		INSERT INTO token_usage
		    (user_id, organization_id, model, provider, prompt_tokens, completion_tokens,
		     total_tokens, estimated_cost_usd, execution_id, source, user_agent, created_at)
		VALUES ('42', 77, 'gpt-5', 'openai', 120, 60, 180, 0.999000000000, ?, 'proxy',
		        'curl/8.4.0', now())`, a.ExecutionID).Error)
	// C1's producer wrote this row through the batch writer, which derives the
	// buckets with it. The raw insert above cannot — the schema retired the triggers that
	// used to — and the settlement's cost correction REFUSES a row whose 5-minute
	// bucket is missing, so without this the test would assert on a shape production
	// never produces.
	s.h.DeriveRollups(t)

	res, err := s.settler.Settle(ctx, billingsettle.SettleRequest{
		Attempt: a, Outcome: billingsettle.OutcomeProviderSuccess,
		Observed: e2eObserved("1.250000000000"), ServingProvider: "openai",
		Now: s.clock.Now(),
	})
	require.NoError(t, err, "a pre-C2 attempt must be settleable; a plain INSERT here "+
		"rolls the settlement back on every pass and the customer's hold never clears")
	require.True(t, res.Queued)

	// STILL EXACTLY ONE ROW. Two would double-count the cost in three
	// trigger-maintained rollups that cannot be recomputed.
	var rows int64
	require.NoError(t, s.gdb.Raw(
		`SELECT count(*) FROM token_usage WHERE execution_id = ?`, a.ExecutionID).
		Scan(&rows).Error)
	require.Equal(t, int64(1), rows)

	// The COST is corrected to the customer charge (AT-30)...
	var cost decimal.Decimal
	require.NoError(t, s.gdb.Raw(
		`SELECT estimated_cost_usd FROM token_usage WHERE execution_id = ?`, a.ExecutionID).
		Scan(&cost).Error)
	require.True(t, cost.Equal(decimal.RequireFromString("1.25")),
		"the legacy estimate must be replaced by the settled charge; got %s", cost)

	// ...and NOTHING ELSE IS. The handler's own observation of the request is better
	// than the finalizer's reconstruction, so the adoption leaves it alone.
	var userAgent *string
	var prompt int
	require.NoError(t, s.gdb.Raw(
		`SELECT user_agent, prompt_tokens FROM token_usage WHERE execution_id = ?`,
		a.ExecutionID).Row().Scan(&userAgent, &prompt))
	require.NotNil(t, userAgent)
	require.Equal(t, "curl/8.4.0", *userAgent)
	require.Equal(t, 120, prompt, "the handler's own token counts survive the adoption")

	// And the settlement is complete: delivered, and reconciliation is green.
	out, err := s.dispatcher.DispatchPending(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, out.Delivered)
	report, err := s.reconciler.Check(ctx)
	require.NoError(t, err)
	require.True(t, report.Clean(), "findings: %+v", report.Findings)
}

// TestSettlementE2E_RedeliveryIsExactlyOnceInEffect.
//
// The dispatcher is at-least-once by construction: a crash between the peer's 2xx
// and MarkDelivered leaves the row claimable. What makes the CHARGE exactly-once is
// that the redelivered bytes are identical, so the peer answers with its stored
// result rather than applying a second capture.
func TestSettlementE2E_RedeliveryIsExactlyOnceInEffect(t *testing.T) {
	s := newSettlementStack(t)
	ctx := context.Background()
	a := s.admit(t, billingcontract.AdmissionCreditAuthorized, "2.000000000000")

	_, err := s.settler.Settle(ctx, billingsettle.SettleRequest{
		Attempt: a, Outcome: billingsettle.OutcomeProviderSuccess,
		Observed: e2eObserved("1.000000000000"), ServingProvider: "openai", Now: s.clock.Now(),
	})
	require.NoError(t, err)

	// The peer accepts, and core "crashes" before recording it: the delivery is
	// simulated by driving the peer directly with the stored envelope, then leaving
	// the row unmarked.
	row, err := s.outbox.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.NoError(t, s.peer.Resolve(ctx, row.Envelope))
	captured := s.peer.state[a.ChargeEventID.String()]
	require.Equal(t, billingcontract.AuthorizationCaptured, captured.state)

	// The next pass redelivers the SAME bytes. The peer recognises them and answers
	// with the stored result, so the authorization is captured ONCE.
	out, err := s.dispatcher.DispatchPending(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, out.Delivered)
	require.Equal(t, 2, s.peer.deliveries, "the envelope was sent twice")
	require.Equal(t, billingcontract.AuthorizationCaptured,
		s.peer.state[a.ChargeEventID.String()].state,
		"a redelivery must not apply a second capture")

	report, err := s.reconciler.Check(ctx)
	require.NoError(t, err)
	require.True(t, report.Clean(), "findings: %+v", report.Findings)
}

// TestSettlementE2E_ADeadLetteredResolutionKeepsReconciliationRedUntilRedriven.
//
// A dead-lettered envelope is money owed: billing has not been told, so the
// customer's hold is still standing. The reconciler must keep saying so — and the
// audited redrive is the only path back.
func TestSettlementE2E_ADeadLetteredResolutionKeepsReconciliationRedUntilRedriven(t *testing.T) {
	s := newSettlementStack(t)
	ctx := context.Background()
	a := s.admit(t, billingcontract.AdmissionCreditAuthorized, "2.000000000000")

	_, err := s.settler.Settle(ctx, billingsettle.SettleRequest{
		Attempt: a, Outcome: billingsettle.OutcomeProviderSuccess,
		Observed: e2eObserved("1.000000000000"), ServingProvider: "openai", Now: s.clock.Now(),
	})
	require.NoError(t, err)

	// Three transport failures with MaxAttempts 3 parks the row.
	s.peer.fail = 3
	for i := 0; i < 3; i++ {
		if _, err := s.dispatcher.DispatchPending(ctx); err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
		s.clock.at = s.clock.at.Add(time.Hour)
	}
	parked, err := s.outbox.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.NotNil(t, parked.DeadLetteredAt, "the row must be parked after the schedule runs out")

	report, err := s.reconciler.Check(ctx)
	require.NoError(t, err)
	require.False(t, report.Clean())
	require.Equal(t, "AT-19b", report.Findings[0].Rule)
	require.Equal(t, int64(1), report.DeadLettered)

	// THE AUDITED REDRIVE. The audit and the requeue commit together.
	ops := billingsettle.NewOps(s.outbox, s.settle, s.uow, s.clock, zerolog.Nop())
	require.NoError(t, ops.Repair(ctx, billingsettle.RepairCommand{
		ExecutionID: a.ExecutionID,
		Action:      billingsettle.RepairRedrive,
		Actor:       "ops@example.com",
		Reason:      "the peer was down for an hour and is back",
	}))
	var audits int64
	require.NoError(t, s.gdb.Raw(
		`SELECT count(*) FROM billing_settlement_repairs WHERE execution_id = ?`, a.ExecutionID).
		Scan(&audits).Error)
	require.Equal(t, int64(1), audits, "a repair with no audit row is a money movement nobody owns")

	s.clock.at = s.clock.at.Add(time.Hour)
	out, err := s.dispatcher.DispatchPending(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, out.Delivered)

	// The watermark never advanced past the broken row, so this pass re-examines it
	// and finds it clean.
	report, err = s.reconciler.Check(ctx)
	require.NoError(t, err)
	require.True(t, report.Clean(), "findings: %+v", report.Findings)
}

// TestSettlementE2E_AShadowSettlementNeverReachesTheAuthorizationSurface is AT-4 /
// AT-I10 / AT-22 through the real tables.
func TestSettlementE2E_AShadowSettlementNeverReachesTheAuthorizationSurface(t *testing.T) {
	s := newSettlementStack(t)
	ctx := context.Background()
	a := s.admit(t, billingcontract.AdmissionShadow, "")

	res, err := s.settler.Settle(ctx, billingsettle.SettleRequest{
		Attempt: a, Outcome: billingsettle.OutcomeProviderSuccess,
		Observed: e2eObserved("0.750000000000"), ServingProvider: "openai", Now: s.clock.Now(),
	})
	require.NoError(t, err)
	require.False(t, res.Queued)
	require.Equal(t, billingcontract.ResolutionShadowObservation, res.Resolution.Kind)

	row, err := s.outbox.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.Nil(t, row, "a shadow settlement must have NO envelope: there is no path from the "+
		"observation table to the authorization surface at all (AT-I10)")

	var wouldHave decimal.Decimal
	require.NoError(t, s.gdb.Raw(
		`SELECT would_have_charged FROM billing_shadow_observations WHERE execution_id = ?`,
		a.ExecutionID).Scan(&wouldHave).Error)
	require.True(t, wouldHave.Equal(decimal.RequireFromString("0.75")),
		"the counterfactual is the UNCAPPED rated cost: there is no ceiling on a shadow "+
			"attempt, and capping it against one that was never computed would understate "+
			"what enforcement is going to cost")

	// Reconciliation is GREEN with no envelope, because AT-I10 says there must not be
	// one. A checker that demanded an envelope for every settlement would be red here
	// forever and would be turned off.
	report, err := s.reconciler.Check(ctx)
	require.NoError(t, err)
	require.True(t, report.Clean(), "findings: %+v", report.Findings)
	require.Zero(t, s.peer.deliveries)
}

// TestSettlementE2E_ACappedCaptureTripsTheRealBreaker.
//
// The trip commits INSIDE the settle transaction, so this asserts the breaker row
// exists after the settlement — which is the property a crash between the two would
// break.
func TestSettlementE2E_ACappedCaptureTripsTheRealBreaker(t *testing.T) {
	s := newSettlementStack(t)
	ctx := context.Background()
	a := s.admit(t, billingcontract.AdmissionCreditAuthorized, "1.000000000000")

	_, err := s.settler.Settle(ctx, billingsettle.SettleRequest{
		Attempt: a, Outcome: billingsettle.OutcomeProviderSuccess,
		Observed: e2eObserved("2.500000000000"), ServingProvider: "openai",
		Now: s.clock.Now(),
	})
	require.NoError(t, err)

	var tripped int64
	require.NoError(t, s.gdb.Raw(`
		SELECT count(*) FROM billing_overage_breakers
		WHERE route_producer = ? AND provider_key = ? AND pricing_version = ?
		  AND cleared_at IS NULL`,
		string(billingroute.ProducerChatCompletions), "openai", "pv-1").
		Scan(&tripped).Error)
	require.Equal(t, int64(1), tripped,
		"a capped capture owes an AZ-29 trip, and it commits with the settlement that owed "+
			"it — a trip issued after the commit is a trip a crash can drop")

	// The customer was charged the CEILING and no more (AT-28d), with the excess
	// booked as realized platform loss.
	stored, err := s.settle.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.Equal(t, "1.000000000000", billingsettle.Canonical(stored.Money.CustomerCharge))
	require.Equal(t, billingcontract.LossRealized, stored.Money.LossKind)
	require.Equal(t, "1.500000000000", billingsettle.Canonical(stored.Money.LossAmount))
}

// TestSettlementE2E_TheReconcilerGoesRedOnAHandBrokenRow.
//
// A reconciler that has only ever been seen green is a reconciler nobody knows
// works. These are the three breaks an operator would actually produce with SQL,
// and each has to be caught with its rule named.
func TestSettlementE2E_TheReconcilerGoesRedOnAHandBrokenRow(t *testing.T) {
	for _, tc := range []struct {
		name     string
		breakIt  func(t *testing.T, s *settlementStack, a *billingattempt.Attempt)
		wantRule string
	}{
		{
			name: "the resolution is deleted from under a SETTLED attempt",
			breakIt: func(t *testing.T, s *settlementStack, a *billingattempt.Attempt) {
				// The resolution is immutable BY TRIGGER (AT-38), so producing this state
				// at all requires suspending it — which is the point worth stating: the
				// reconciler is a SECOND line of defence, and the first one already
				// refuses the write. A test that could break the row without this would
				// mean the trigger was not there.
				withoutTrigger(t, s, "billing_settlement_resolutions",
					"trg_billing_settlement_resolutions_immutable", func() {
						require.NoError(t, s.gdb.Exec(
							`DELETE FROM billing_settlement_resolutions WHERE execution_id = ?`,
							a.ExecutionID).Error)
					})
			},
			wantRule: "AT-I3",
		},
		{
			name: "the usage row is deleted",
			breakIt: func(t *testing.T, s *settlementStack, a *billingattempt.Attempt) {
				// A settled usage row is part of the financial record and the database
				// refuses to delete it. Producing this state therefore needs the
				// guard suspended — which is the same point the resolution and attempt
				// cases make: the reconciler is a SECOND line of defence, for rows that
				// arrive without going through a writer.
				withoutTrigger(t, s, "token_usage", "trg_token_usage_settled_is_sealed", func() {
					require.NoError(t, s.gdb.Exec(
						`DELETE FROM token_usage WHERE execution_id = ?`, a.ExecutionID).Error)
				})
			},
			wantRule: "EX-3",
		},
		{
			name: "a second usage row is inserted for the same execution",
			breakIt: func(t *testing.T, s *settlementStack, a *billingattempt.Attempt) {
				// The unique index refuses a duplicate execution_id, which is the point —
				// so the only way to produce this state is to disable it, and doing so
				// here proves the reconciler is a SECOND line of defence rather than the
				// only one.
				require.NoError(t, s.gdb.Exec(
					`ALTER TABLE token_usage DROP CONSTRAINT IF EXISTS uq_token_usage_execution_id`).Error)
				require.NoError(t, s.gdb.Exec(
					`DROP INDEX IF EXISTS uq_token_usage_execution_id`).Error)
				withoutTrigger(t, s, "token_usage", "token_usage_identity_guard", func() {
					require.NoError(t, s.gdb.Exec(`
					INSERT INTO token_usage
					    (user_id, model, provider, prompt_tokens, completion_tokens,
					     total_tokens, execution_id, source, created_at)
					VALUES ('42','gpt-5','openai',1,1,2, ?, 'proxy', now())`,
						a.ExecutionID).Error)
				})
			},
			wantRule: "EX-3",
		},
		{
			name: "the settlement's charge is missing from its 5-minute bucket",
			breakIt: func(t *testing.T, s *settlementStack, a *billingattempt.Attempt) {
				// The fold trigger put the charge in the bucket at commit; taking it back
				// out is what a lost fold looks like from the reconciler's side (B2). The
				// bucket cannot be shrunk (the rollup guards refuse a shrink) and it cannot
				// be deleted either (trg_token_usage_5min_no_delete), so producing the
				// state needs a guard suspended — the same point every case here makes:
				// the database refuses this first, and the reconciler catches the row that
				// got there another way, which in B2's case is every database that
				// settled a request before that schema change existed.
				withoutTrigger(t, s, "token_usage_5min", "trg_token_usage_5min_no_delete", func() {
					require.NoError(t, s.gdb.Exec(`
						DELETE FROM token_usage_5min
						 WHERE user_id IN (SELECT u.user_id::text FROM token_usage u
						                    WHERE u.execution_id = ?)`, a.ExecutionID).Error)
				})
			},
			wantRule: "B2",
		},
		{
			name: "the attempt's fence is bumped out from under its resolution",
			breakIt: func(t *testing.T, s *settlementStack, a *billingattempt.Attempt) {
				// SETTLED is terminal and immutable by trigger (AT-I1), so this break also
				// needs the guard suspended. Same reading as above: the database refuses it
				// first, and the reconciler is what catches a row that got there another
				// way — a restore from a stale backup, a migration written by hand.
				withoutTrigger(t, s, "billing_attempts", "trg_billing_attempts_guard", func() {
					require.NoError(t, s.gdb.Exec(
						`UPDATE billing_attempts SET settlement_fence_token = 99 WHERE execution_id = ?`,
						a.ExecutionID).Error)
				})
			},
			wantRule: "AT-25",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSettlementStack(t)
			ctx := context.Background()
			a := s.admit(t, billingcontract.AdmissionCreditAuthorized, "2.000000000000")

			_, err := s.settler.Settle(ctx, billingsettle.SettleRequest{
				Attempt: a, Outcome: billingsettle.OutcomeProviderSuccess,
				Observed: e2eObserved("1.000000000000"), ServingProvider: "openai",
				Now: s.clock.Now(),
			})
			require.NoError(t, err)
			_, err = s.dispatcher.DispatchPending(ctx)
			require.NoError(t, err)

			// Green first, so the test proves the break is what turned it red.
			report, err := s.reconciler.Check(ctx)
			require.NoError(t, err)
			require.True(t, report.Clean(), "findings before the break: %+v", report.Findings)

			// Rewind the cursor so the pass sees the row again, the way it would after a
			// break that predates the last pass.
			require.NoError(t, s.gdb.Exec(`
				UPDATE billing_reconcile_watermark
				SET watermark_settled_at = '1970-01-01 00:00:00+00'::timestamptz,
				    watermark_execution_id = NULL`).Error)

			tc.breakIt(t, s, a)

			report, err = s.reconciler.Check(ctx)
			require.NoError(t, err)
			require.False(t, report.Clean(), "the hand-broken row was not caught")
			var rules []string
			for _, f := range report.Findings {
				rules = append(rules, f.Rule)
			}
			require.Contains(t, rules, tc.wantRule)
		})
	}
}

// withoutTrigger suspends one trigger for the duration of fn.
//
// It exists ONLY for the hand-broken-row tests, and its necessity is itself an
// assertion: every state the reconciler is asked to catch is one the database
// already refuses to create. What the reconciler adds is coverage for the ways a
// row can arrive without going through a writer at all — a restore from a stale
// backup, a hand-written migration, a replication artefact.
func withoutTrigger(t *testing.T, s *settlementStack, table, trigger string, fn func()) {
	t.Helper()
	var mode string
	require.NoError(t, s.gdb.Raw(`SELECT tgenabled::text FROM pg_trigger WHERE tgrelid = ?::regclass AND tgname = ?`, table, trigger).Scan(&mode).Error)
	restore := map[string]string{"O": "ENABLE", "A": "ENABLE ALWAYS", "R": "ENABLE REPLICA", "D": "DISABLE"}[mode]
	require.NotEmpty(t, restore)
	require.NoError(t, s.gdb.Exec(
		fmt.Sprintf("ALTER TABLE %s DISABLE TRIGGER %s", table, trigger)).Error)
	defer func() {
		require.NoError(t, s.gdb.Exec(
			fmt.Sprintf("ALTER TABLE %s %s TRIGGER %s", table, restore, trigger)).Error)
	}()
	fn()
}

func e2eObserved(rated string) billingsettle.Observed {
	return billingsettle.Observed{
		RatedActualKnown: true,
		EvidenceKind:     billingcontract.EvidenceAuthoritative,
		RatedActual:      decimal.RequireFromString(rated),
		PromptTokens:     120,
		CompletionTokens: 60,
	}
}

// TestSettlementE2E_OneCorruptedEnvelopeDoesNotBlindTheReconciler.
//
// Every jsonb extraction in the reconciliation query used to be a throwing cast, so
// ONE malformed stored envelope would abort the whole batch — and a checker that
// fails closed on its own input is worse than one that reports the corruption: every
// row behind the bad one goes unexamined, silently, for as long as it stays there.
//
// The values here are the ones a cast cannot survive: a fence beyond bigint, a
// fractional version, and an epoch that is not a timestamp.
func TestSettlementE2E_OneCorruptedEnvelopeDoesNotBlindTheReconciler(t *testing.T) {
	s := newSettlementStack(t)
	ctx := context.Background()

	// A healthy settlement, delivered and consistent.
	healthy := s.admit(t, billingcontract.AdmissionCreditAuthorized, "2.000000000000")
	_, err := s.settler.Settle(ctx, billingsettle.SettleRequest{
		Attempt: healthy, Outcome: billingsettle.OutcomeProviderSuccess,
		Observed: e2eObserved("1.000000000000"), ServingProvider: "openai", Now: s.clock.Now(),
	})
	require.NoError(t, err)
	_, err = s.dispatcher.DispatchPending(ctx)
	require.NoError(t, err)

	// And one whose stored payload has been corrupted. The envelope is immutable by
	// trigger, so producing this needs the guard suspended — which is the point: it is
	// the shape a bad restore or a future writer would leave behind.
	broken := s.admit(t, billingcontract.AdmissionCreditAuthorized, "2.000000000000")
	_, err = s.settler.Settle(ctx, billingsettle.SettleRequest{
		Attempt: broken, Outcome: billingsettle.OutcomeProviderSuccess,
		Observed: e2eObserved("1.000000000000"), ServingProvider: "openai", Now: s.clock.Now(),
	})
	require.NoError(t, err)
	_, err = s.dispatcher.DispatchPending(ctx)
	require.NoError(t, err)

	withoutTrigger(t, s, "billing_charge_outbox",
		"trg_billing_charge_outbox_envelope_immutable", func() {
			require.NoError(t, s.gdb.Exec(`
				UPDATE billing_charge_outbox
				SET envelope = jsonb_set(
				        jsonb_set(
				            jsonb_set(envelope, '{fence_token}', '99999999999999999999'::jsonb),
				            '{v}', '1.5'::jsonb),
				        '{operation_epoch}', '"not-a-timestamp"'::jsonb)
				WHERE execution_id = ?`, broken.ExecutionID).Error)
		})

	// Rewind so both rows are examined in one pass.
	require.NoError(t, s.gdb.Exec(`
		UPDATE billing_reconcile_watermark
		SET watermark_settled_at = '1970-01-01 00:00:00+00'::timestamptz,
		    watermark_execution_id = NULL`).Error)

	// THE PASS COMPLETES. Before the guards it raised, and the healthy row behind the
	// corrupt one was never looked at.
	report, err := s.reconciler.Check(ctx)
	require.NoError(t, err, "one corrupted envelope must not abort the scan")
	require.Equal(t, int64(2), report.Checked, "both rows must be examined")

	// The corruption is a FINDING, named, and against the right row.
	require.False(t, report.Clean())
	var brokenRules []string
	for _, f := range report.Findings {
		require.Equal(t, broken.ExecutionID, f.ExecutionID,
			"the healthy settlement must not be implicated")
		brokenRules = append(brokenRules, f.Rule)
	}
	require.Contains(t, brokenRules, "AT-25", "the unreadable fence must be reported")
	require.Contains(t, brokenRules, "AT-19c", "the unreadable epoch and version must be reported")
}

func e2eStr(s string) *string { return &s }
func e2eInt64(v int64) *int64 { return &v }
