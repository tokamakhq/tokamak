package migrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billinggeneration"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/infra/billing"
	"tokamak/core/internal/infra/database/repository/billingattemptrepo"
	"tokamak/core/internal/infra/database/repository/billinggenerationrepo"
	"tokamak/core/internal/infra/database/repository/billingsettlerepo"
	"tokamak/core/internal/infra/database/transaction"
)

// ── The generation read, against a real Postgres (plan §4.6) ────────────────
//
// This query is four tables, two OUTER joins and a LATERAL pick, and none of
// that is expressible against an in-memory fake — a fake would agree with
// whatever the test expected. What is actually under test:
//
//  1. THE SCOPE IS IN THE WHERE CLAUSE. A foreign subject's generation is not
//     returned, and the test proves it by seeding one and asking for it.
//  2. The OUTER joins hold. An attempt with no settlement and no usage row still
//     resolves, as `pending`, with no charge.
//  3. The LATERAL pick names the SERVING provider after a fallback, not the
//     highest child_seq and not the first.
//  4. A request billing never admitted — no attempt row at all — is still
//     reachable, scoped by the numeric organization id.
//  5. The correlation search returns a LIST, newest first, bounded.

type generationRig struct {
	gens        *billinggenerationrepo.PostgresRepository
	attempts    *billingattemptrepo.PostgresRepository
	resolutions *billingsettlerepo.PostgresRepository
	uow         *billing.UnitOfWork
	db          *transaction.Database
	gdb         *gorm.DB
}

func generationHarness(t *testing.T) *generationRig {
	t.Helper()
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	gdb, err := gorm.Open(postgres.Open(BoundDSN(t)), &gorm.Config{})
	require.NoError(t, err)

	txDB := transaction.NewDatabase(gdb)
	return &generationRig{
		gens:        billinggenerationrepo.NewPostgresRepository(txDB),
		attempts:    billingattemptrepo.NewPostgresRepository(txDB),
		resolutions: billingsettlerepo.NewPostgresRepository(txDB),
		uow:         billing.NewUnitOfWork(txDB),
		db:          txDB,
		gdb:         gdb,
	}
}

const (
	genSubject      = "org_00000000000000ab"
	genOtherSubject = "org_00000000000000cd"
	genOrgID        = int64(4242)
)

// seedGenerationAttempt inserts a freshly admitted attempt with the default
// ceiling.
func seedGenerationAttempt(t *testing.T, attempts *billingattemptrepo.PostgresRepository,
	subject string, clientRequestID *string, createdAt time.Time) *billingattempt.Attempt {
	t.Helper()
	return seedGenerationAttemptWithCeiling(t, attempts, subject, clientRequestID, createdAt,
		decimal.RequireFromString("0.500000000000"))
}

// seedGenerationAttemptWithCeiling inserts an attempt whose authorized amount the
// caller chooses.
//
// The ceiling is a parameter because AT-12 freezes it at admission and migration
// the schema's trigger refuses to change it once non-NULL, so a test that needs a
// CAPPED capture — rated above the ceiling, which is the case where `rated_cost`
// and `total_cost` diverge — has to name it here rather than adjust it later.
func seedGenerationAttemptWithCeiling(t *testing.T, attempts *billingattemptrepo.PostgresRepository,
	subject string, clientRequestID *string, createdAt time.Time,
	ceiling decimal.Decimal) *billingattempt.Attempt {
	t.Helper()
	charge := uuid.New()
	a := &billingattempt.Attempt{
		ExecutionID:             uuid.New(),
		ChargeEventID:           &charge,
		BillingSubjectID:        subject,
		CredentialID:            "key_test",
		ClientRequestID:         clientRequestID,
		AdmissionKind:           billingcontract.AdmissionCreditAuthorized,
		BillingMode:             billingattempt.ModeEnforced,
		ActivationEpoch:         1,
		AuthorizedAmount:        &ceiling,
		Currency:                "USD",
		RouteProducer:           billingroute.ProducerChatCompletions,
		PricingVersion:          "pv-1",
		SettlementPolicyVersion: "bm-v1",
		State:                   billingcontract.AttemptLimitReserved,
		StateChangedAt:          createdAt,
		CreatedAt:               createdAt,
		UpdatedAt:               createdAt,
	}
	require.NoError(t, attempts.Insert(context.Background(), a))
	return a
}

// advance walks an attempt through the legal edges to the target state.
//
// The per-edge extras are the ones the repository requires on those specific
// edges — the ceiling is frozen on ADMITTED (AT-12), the two clocks start on
// DISPATCHING (AT-9, AT-34), first contact is stamped with PROVIDER_ACCEPTED, and
// SETTLED needs a positive fence token (AT-19). Passing them anywhere else is a
// caller error the repository refuses, which is why this is a switch and not a
// single literal.
func advance(t *testing.T, attempts *billingattemptrepo.PostgresRepository,
	a *billingattempt.Attempt, states ...billingcontract.AttemptState) {
	t.Helper()
	now := time.Now().UTC()
	from := a.State
	for _, to := range states {
		tr := billingattempt.Transition{
			ExecutionID: a.ExecutionID,
			From:        []billingcontract.AttemptState{from},
			To:          to,
		}
		switch to {
		case billingcontract.AttemptAdmitted:
			tr.AuthorizedAmount = a.AuthorizedAmount
		case billingcontract.AttemptDispatching:
			stale := now.Add(2 * time.Minute)
			window := now.Add(time.Hour)
			tr.StaleAfter = &stale
			tr.EvidenceWindowUntil = &window
		case billingcontract.AttemptProviderAccepted:
			contact := now
			tr.ProviderFirstContactAt = &contact
		case billingcontract.AttemptSettled:
			token := int64(1)
			held := a.SettlementFenceToken
			tr.HeldFenceToken = &held
			tr.SetFenceToken = &token
		default:
			// the remaining states need no extra transition fields
		}
		_, err := attempts.Apply(context.Background(), tr)
		require.NoError(t, err, "transition %s -> %s", from, to)
		from = to
	}
	a.State = from
}

func TestGenerationReadIsScopedToTheSubject(t *testing.T) {
	r := generationHarness(t)
	gens, attempts := r.gens, r.attempts
	ctx := context.Background()

	mine := seedGenerationAttempt(t, attempts, genSubject, nil, time.Now().UTC())
	theirs := seedGenerationAttempt(t, attempts, genOtherSubject, nil, time.Now().UTC())

	scope := billinggeneration.Scope{BillingSubjectID: genSubject, OrganizationID: uint(genOrgID)}

	got, err := gens.Get(ctx, scope, mine.ExecutionID)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, mine.ExecutionID, got.ExecutionID)
	require.Equal(t, billinggeneration.StatusPending, got.Status,
		"admitted and unsettled is pending, and pending publishes no charge")
	require.Nil(t, got.Money.CustomerCharge)
	require.NotNil(t, got.Money.AuthorizedAmount, "the ceiling it was admitted under is visible")

	// 1. THE SCOPE IS IN THE WHERE CLAUSE.
	foreign, err := gens.Get(ctx, scope, theirs.ExecutionID)
	require.NoError(t, err)
	require.Nil(t, foreign,
		"another subject's generation must not resolve; the handler answers 404 on this nil")
}

func TestGenerationReadJoinsTheSettlementAndTheUsageRow(t *testing.T) {
	r := generationHarness(t)
	gens, attempts, resolutions, gdb := r.gens, r.attempts, r.resolutions, r.gdb
	ctx := context.Background()

	// A CAPPED CAPTURE: the rated cost exceeded the ceiling, so AT-28d makes the
	// charge exactly the ceiling and books the excess as REALIZED platform loss.
	// It is the interesting case for this endpoint, because it is the one where
	// `rated_cost` and `total_cost` are different numbers — and publishing the
	// larger one as the charge is the specific mistake AT-27 exists to prevent.
	charge := decimal.RequireFromString("0.001234567891")
	rated := decimal.RequireFromString("0.002000000000")
	loss := rated.Sub(charge)

	a := seedGenerationAttemptWithCeiling(t, attempts, genSubject, nil, time.Now().UTC(), charge)
	execStr := a.ExecutionID.String()

	// THE PROVIDER CHILDREN GO ON BEFORE THE ATTEMPT SETTLES. The schema
	// refuses a child appended to a SETTLED attempt — a child records a provider
	// call, and one appended afterwards is an interaction the settlement either
	// never accounted for or has already closed (AT-13, AT-15). Seeding them in the
	// legal window is not test ceremony; it is the production ordering.
	advance(t, attempts, a,
		billingcontract.AttemptAdmitted,
		billingcontract.AttemptDispatching)

	// A FAILED primary, a BILLABLE fallback, and a LATER failure — so "highest
	// child_seq" and "the one that served" disagree, which is the whole point of
	// the LATERAL pick.
	require.NoError(t, gdb.Exec(`
		INSERT INTO billing_attempt_providers
		    (execution_id, child_seq, provider_key, pricing_version, billable, outcome)
		VALUES (?, 0, 'primary-provider', 'pv-1', FALSE, 'failed')`, execStr).Error)
	require.NoError(t, gdb.Exec(`
		INSERT INTO billing_attempt_providers
		    (execution_id, child_seq, provider_key, provider_request_id, pricing_version,
		     evidence_kind, rated_actual_known, rated_actual, billable, outcome)
		VALUES (?, 1, 'serving-provider', 'req_upstream_1', 'pv-1',
		        'authoritative', TRUE, ?, TRUE, 'success')`, execStr, rated).Error)
	require.NoError(t, gdb.Exec(`
		INSERT INTO billing_attempt_providers
		    (execution_id, child_seq, provider_key, pricing_version, billable, outcome)
		VALUES (?, 2, 'late-failed-provider', 'pv-1', FALSE, 'failed')`, execStr).Error)

	advance(t, attempts, a,
		billingcontract.AttemptProviderAccepted,
		billingcontract.AttemptSettled)

	// The latency span is derived from the timestamp the PROVIDER_ACCEPTED
	// transition actually stamped, read back rather than assumed: the endpoint
	// reports provider-first-contact to settlement, and a test that invented both
	// ends would not be measuring the same thing the query does.
	stored, err := attempts.Get(ctx, a.ExecutionID)
	require.NoError(t, err)
	require.NotNil(t, stored.ProviderFirstContactAt)
	contact := *stored.ProviderFirstContactAt
	settled := contact.Add(1500 * time.Millisecond)

	require.NoError(t, r.uow.Within(ctx, func(txCtx context.Context) error {
		// THE RESOLUTION FIRST, THEN THE USAGE ROW — the order the real settle
		// transaction uses, and the only order that satisfies both guards. The seal
		// check is SYNCHRONOUS (a sealed row must already have a matching resolution
		// carrying the same charge), while the resolution's "exactly one sealed usage
		// row" check is DEFERRED to commit. Writing them the other way round fails
		// the first; writing them in separate transactions fails the second.
		if err := resolutions.Insert(txCtx, billingsettle.Resolution{
			ExecutionID:   a.ExecutionID,
			ChargeEventID: a.ChargeEventID,
			Kind:          billingcontract.ResolutionCapture,
			Money: billingsettle.Money{
				RatedActualKnown: true,
				// NO evidence kind on a CAPTURE. AT-19c makes it required on a RELEASE
				// and omittable on a capture — whose figure IS its evidence — and
				// the schema enforces the omission, so stating one here is refused.
				RatedActual:      rated,
				CustomerCharge:   charge,
				AuthorizedAmount: *a.AuthorizedAmount,
				LossKind:         billingcontract.LossRealized,
				LossAmount:       loss,
			},
			Currency:                "USD",
			PricingVersion:          "pv-1",
			SettlementPolicyVersion: "bm-v1",
			FenceToken:              1,
			OperationEpoch:          time.Now().UTC(),
			OccurredAt:              time.Now().UTC(),
		}); err != nil {
			return err
		}
		return r.db.GetTx(txCtx).Exec(`
			INSERT INTO token_usage (user_id, organization_id, model, provider, routing_target,
			                         prompt_tokens, completion_tokens, total_tokens,
			                         cache_read_tokens, cache_creation_tokens,
			                         estimated_cost_usd, execution_id, stream, settled_at, created_at)
			VALUES ('7', ?, 'vendor/model', 'openai', 'vendor/model-upstream',
			        100, 50, 150, 3, 4, ?, ?, TRUE, ?, ?)`,
			genOrgID, charge, execStr, settled, contact).Error
	}))

	got, err := gens.Get(ctx, billinggeneration.Scope{
		BillingSubjectID: genSubject, OrganizationID: uint(genOrgID),
	}, a.ExecutionID)
	require.NoError(t, err)
	require.NotNil(t, got)

	require.Equal(t, billinggeneration.StatusFinal, got.Status)
	require.Equal(t, string(billingcontract.ResolutionCapture), got.Resolution)
	require.NotNil(t, got.Money.CustomerCharge)
	require.True(t, charge.Equal(*got.Money.CustomerCharge),
		"the charge is the settlement's customer_charge; got %v", got.Money.CustomerCharge)
	require.NotNil(t, got.Money.RatedActual)
	require.True(t, rated.Equal(*got.Money.RatedActual))
	require.True(t, got.Money.RatedActual.GreaterThan(*got.Money.CustomerCharge),
		"a capped capture's rated cost EXCEEDS its charge; the two must not be collapsed")

	require.NotNil(t, got.Usage)
	require.Equal(t, 100, got.Usage.PromptTokens)
	require.Equal(t, 50, got.Usage.CompletionTokens)
	require.Equal(t, 3, got.Usage.CacheReadTokens)
	require.Equal(t, 4, got.Usage.CacheWriteTokens)
	require.Equal(t, "vendor/model", got.Model)
	require.Equal(t, "vendor/model-upstream", got.RoutingTarget)
	require.True(t, got.Streamed)

	// 3. THE LATERAL PICK NAMES THE SERVING PROVIDER, not child 0 and not child 2.
	require.Equal(t, "serving-provider", got.ServingProvider)
	require.Equal(t, "req_upstream_1", got.ProviderRequestID)

	require.NotNil(t, got.LatencyMs)
	require.Equal(t, int64(1500), *got.LatencyMs)
}

// TestAnUnbilledGenerationIsReachableByOrganization is property 4. Every
// generation on a DISABLED deployment has no attempt row at all, and scoping only
// by the subject string would make all of them invisible to their own customer.
func TestAnUnbilledGenerationIsReachableByOrganization(t *testing.T) {
	r := generationHarness(t)
	gens, gdb := r.gens, r.gdb
	ctx := context.Background()

	execID := uuid.New()
	require.NoError(t, gdb.Exec(`
		INSERT INTO token_usage (user_id, organization_id, model, provider,
		                         prompt_tokens, completion_tokens, total_tokens,
		                         estimated_cost_usd, execution_id, created_at)
		VALUES ('7', ?, 'vendor/model', 'openai', 10, 20, 30, 0.5, ?, now())`,
		genOrgID, execID.String()).Error)

	got, err := gens.Get(ctx, billinggeneration.Scope{OrganizationID: uint(genOrgID)}, execID)
	require.NoError(t, err)
	require.NotNil(t, got, "a request billing never admitted still has a generation record")
	require.Equal(t, billinggeneration.StatusNotBilled, got.Status)
	require.Nil(t, got.Money.CustomerCharge, "there is no charge to publish")
	require.NotNil(t, got.Usage)
	require.Equal(t, 30, got.Usage.TotalTokens)

	// And it is scoped: another org cannot read it.
	foreign, err := gens.Get(ctx, billinggeneration.Scope{OrganizationID: 1}, execID)
	require.NoError(t, err)
	require.Nil(t, foreign)
}

// TestAForeignAttemptIsNotReachableThroughTheUsageRow is the tenancy boundary
// the usage-only fallback could have opened.
//
// The fallback exists for a generation billing never admitted, and it is reached
// whenever the subject-scoped query finds nothing — WHICH INCLUDES THE CASE
// WHERE THE ATTEMPT EXISTS AND BELONGS TO SOMEBODY ELSE. Scoping it on
// `token_usage.organization_id` alone would then hand the caller another
// subject's generation, because that column is filled by a sole-membership
// lookup and by producers that resolve it separately from the billing subject:
// the two are not guaranteed to agree, and a tenancy boundary may not rest on
// their agreeing.
//
// So the fallback requires that NO attempt exists, and this test seeds exactly
// the disagreement: a foreign subject's attempt beside a usage row carrying the
// caller's organization id.
func TestAForeignAttemptIsNotReachableThroughTheUsageRow(t *testing.T) {
	r := generationHarness(t)
	gens, attempts, gdb := r.gens, r.attempts, r.gdb
	ctx := context.Background()

	theirs := seedGenerationAttempt(t, attempts, genOtherSubject, nil, time.Now().UTC())
	require.NoError(t, gdb.Exec(`
		INSERT INTO token_usage (user_id, organization_id, model, provider,
		                         prompt_tokens, completion_tokens, total_tokens,
		                         estimated_cost_usd, execution_id, created_at)
		VALUES ('7', ?, 'vendor/model', 'openai', 10, 20, 30, 0.5, ?, now())`,
		genOrgID, theirs.ExecutionID.String()).Error)

	// The caller's own subject, and the organization id the usage row carries.
	got, err := gens.Get(ctx, billinggeneration.Scope{
		BillingSubjectID: genSubject, OrganizationID: uint(genOrgID),
	}, theirs.ExecutionID)
	require.NoError(t, err)
	require.Nil(t, got,
		"an attempt owned by another subject must not become readable through a "+
			"usage row that happens to carry this organization id")

	// And with no subject at all — the shape a caller has before enrolment — the
	// answer is the same.
	got, err = gens.Get(ctx, billinggeneration.Scope{OrganizationID: uint(genOrgID)},
		theirs.ExecutionID)
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestListByClientRequestIDIsScopedOrderedAndBounded(t *testing.T) {
	r := generationHarness(t)
	gens, attempts := r.gens, r.attempts
	ctx := context.Background()

	crid := "retry-loop-7"
	base := time.Now().UTC().Add(-time.Hour)
	older := seedGenerationAttempt(t, attempts, genSubject, &crid, base)
	newer := seedGenerationAttempt(t, attempts, genSubject, &crid, base.Add(time.Minute))
	// Same correlation value, different subject: must not appear.
	seedGenerationAttempt(t, attempts, genOtherSubject, &crid, base.Add(2*time.Minute))
	// Same subject, different correlation value: must not appear.
	other := "something-else"
	seedGenerationAttempt(t, attempts, genSubject, &other, base.Add(3*time.Minute))

	scope := billinggeneration.Scope{BillingSubjectID: genSubject, OrganizationID: uint(genOrgID)}

	list, err := gens.ListByClientRequestID(ctx, scope, crid, 50)
	require.NoError(t, err)
	require.Len(t, list, 2, "one subject's matches only")
	require.Equal(t, newer.ExecutionID, list[0].ExecutionID, "newest first")
	require.Equal(t, older.ExecutionID, list[1].ExecutionID)
	require.NotNil(t, list[0].ClientRequestID)
	require.Equal(t, crid, *list[0].ClientRequestID)

	// Bounded.
	page, err := gens.ListByClientRequestID(ctx, scope, crid, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, newer.ExecutionID, page[0].ExecutionID)

	// An empty scope matches nothing rather than everything.
	none, err := gens.ListByClientRequestID(ctx, billinggeneration.Scope{}, crid, 50)
	require.NoError(t, err)
	require.Empty(t, none)
}

// TestACancelledAttemptReportsCancelled — AT-8 makes CANCELLED a structural claim
// that no provider was contacted, which is a stronger statement than "not billed"
// and must not be collapsed into it.
func TestACancelledAttemptReportsCancelled(t *testing.T) {
	r := generationHarness(t)
	gens, attempts := r.gens, r.attempts
	ctx := context.Background()

	a := seedGenerationAttempt(t, attempts, genSubject, nil, time.Now().UTC())
	advance(t, attempts, a, billingcontract.AttemptCancelled)

	got, err := gens.Get(ctx, billinggeneration.Scope{
		BillingSubjectID: genSubject, OrganizationID: uint(genOrgID),
	}, a.ExecutionID)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, billinggeneration.StatusCancelled, got.Status)
	require.Nil(t, got.Usage, "a request no provider saw produced no usage row")
}

// TestAShadowGenerationPublishesNoCharge is the case the endpoint's own
// invariant forbids and the repository nevertheless produced.
//
// A SHADOW admission always resolves — `planShadow` writes a SHADOW_OBSERVATION
// row with `customer_charge = 0` — so `Resolution != nil` was true and the
// charge was copied. The result was a single object asserting both
// `billing_status: "not_billed"` and `total_cost: "0"`: two fields contradicting
// each other, and the zero is exactly the "claim rather than a silence" the DTO
// forbids. A structural zero is not a decided zero.
//
// None of the sibling tests seeded this shape, which is why the contradiction
// survived: the settled test asserts a real charge, and the unbilled test has no
// attempt at all. This one has an attempt, a resolution, and no bill.
func TestAShadowGenerationPublishesNoCharge(t *testing.T) {
	r := generationHarness(t)
	gens, attempts, resolutions := r.gens, r.attempts, r.resolutions
	ctx := context.Background()

	// Seeded SHADOW at INSERT, not updated afterwards: `admission_kind` is
	// immutable in the database (AT-I8), and rightly so — an attempt that could
	// change its admission kind after the fact could retroactively become
	// billable. The guard refusing the UPDATE is the schema working.
	now := time.Now().UTC()
	a := &billingattempt.Attempt{
		ExecutionID: uuid.New(),
		// NO charge_event_id. AT-3 makes it present if and only if the admission is
		// CREDIT_AUTHORIZED — a shadow attempt authorises no charge, so it has no
		// charge event to name.
		ChargeEventID:    nil,
		BillingSubjectID: genSubject,
		CredentialID:     "key_test",
		// SHADOW: observed, never debited, and authorising nothing.
		AdmissionKind:   billingcontract.AdmissionShadow,
		BillingMode:     billingattempt.ModeShadow,
		ActivationEpoch: 1,
		// NO ceiling either: AT-12 records one only for CREDIT_AUTHORIZED. A shadow
		// attempt has nothing to be over, which is the same fact the settlement side
		// relies on when it refuses to trip the overage breaker.
		AuthorizedAmount:        nil,
		Currency:                "USD",
		RouteProducer:           billingroute.ProducerChatCompletions,
		PricingVersion:          "pv-1",
		SettlementPolicyVersion: "bm-v1",
		State:                   billingcontract.AttemptLimitReserved,
		StateChangedAt:          now,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	require.NoError(t, attempts.Insert(ctx, a))

	advance(t, attempts, a,
		billingcontract.AttemptAdmitted,
		billingcontract.AttemptDispatching,
		billingcontract.AttemptProviderAccepted,
		billingcontract.AttemptSettled)

	zero := decimal.Zero
	execStr := a.ExecutionID.String()
	require.NoError(t, r.uow.Within(ctx, func(txCtx context.Context) error {
		// The resolution first, then its sealed usage row — AT-17/AT-30 require
		// exactly one, and the ordering is the settle transaction's own.
		if err := resolutions.Insert(txCtx, billingsettle.Resolution{
			ExecutionID:   a.ExecutionID,
			ChargeEventID: nil,
			Kind:          billingcontract.ResolutionShadowObservation,
			Money: billingsettle.Money{
				RatedActualKnown: true,
				EvidenceKind:     billingcontract.EvidenceAuthoritative,
				RatedActual:      decimal.RequireFromString("0.002000000000"),
				CustomerCharge:   zero, // structural, not decided
				AuthorizedAmount: zero, // a shadow attempt authorises nothing
				LossKind:         billingcontract.LossNone,
			},
			Currency:                "USD",
			PricingVersion:          "pv-1",
			SettlementPolicyVersion: "bm-v1",
			FenceToken:              1,
			OperationEpoch:          time.Now().UTC(),
			OccurredAt:              time.Now().UTC(),
		}); err != nil {
			return err
		}
		// settled_at seals it. The charge column carries the structural zero — which
		// is exactly the value the endpoint must NOT publish.
		return r.db.GetTx(txCtx).Exec(`
			INSERT INTO token_usage (user_id, organization_id, model, provider,
			                         prompt_tokens, completion_tokens, total_tokens,
			                         estimated_cost_usd, execution_id, settled_at, created_at)
			VALUES ('7', ?, 'vendor/model', 'openai', 10, 20, 30, ?, ?, ?, ?)`,
			genOrgID, zero, execStr, now, now).Error
	}))

	got, err := gens.Get(ctx, billinggeneration.Scope{
		BillingSubjectID: genSubject, OrganizationID: uint(genOrgID),
	}, a.ExecutionID)
	require.NoError(t, err)
	require.NotNil(t, got)

	require.Equal(t, billinggeneration.StatusNotBilled, got.Status,
		"a shadow admission is never debited")
	require.Nil(t, got.Money.CustomerCharge,
		"a shadow generation must publish NO charge: rendering the structural zero "+
			"contradicts billing_status=not_billed in the same object, and a rendered "+
			"zero is a claim rather than a silence")
}
