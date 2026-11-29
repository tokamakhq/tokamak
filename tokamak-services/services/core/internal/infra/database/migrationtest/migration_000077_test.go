package migrationtest

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// seedOutbox inserts one envelope row for an attempt seeded by seedAttempt.
//
// Every field a CHECK cares about is passed explicitly so a test that wants to
// violate one overrides only that field — the same shape seedAttempt uses, and
// for the same reason: a helper that hides the constrained columns makes the
// negative tests unwritable.
func seedOutbox(t *testing.T, h *Harness, execID, chargeEvent, resolution string, fence int64) {
	t.Helper()
	_, err := h.DB.Exec(`
		INSERT INTO billing_charge_outbox
		    (execution_id, charge_event_id, billing_subject_id, resolution, envelope, fence_token)
		VALUES ($1, $2, 'org_0123456789abcdef', $3, '{"v":1}'::jsonb, $4)`,
		execID, chargeEvent, resolution, fence)
	require.NoError(t, err)
}

// resolutionInsertSQL seeds one settlement resolution:
// $1 execution id, $2 charge event id, $3 rated actual, $4 customer charge,
// $5 authorized amount.
//
// It is shared rather than repeated because the schema makes a resolution part of a
// TRANSACTION rather than a row: the deferred constraint trigger requires exactly one
// sealed token_usage row alongside it, so every seed of one now has to be paired with
// its usage row through Harness.ExecTx. A copy of this statement that drifted would
// read as a passing test of a rule it was no longer exercising.
const resolutionInsertSQL = `
	INSERT INTO billing_settlement_resolutions
	    (execution_id, charge_event_id, resolution, rated_actual_known, evidence_kind,
	     rated_actual, customer_charge, authorized_amount, loss_kind, currency,
	     pricing_version, settlement_policy_version, fence_token, operation_epoch,
	     occurred_at)
	VALUES ($1, $2, 'CAPTURE', true, '', $3, $4, $5, 'NONE', 'USD',
	        'pv1', 'bm-v1', 1, now(), now())`

// Test000077_OneEnvelopePerAttempt is AT-I11 made structural.
//
// Two envelopes for one attempt would be two money messages racing, and the loser
// would be indistinguishable from a redelivery — so the primary key refuses the
// second rather than the dispatcher having to notice.
func Test000077_OneEnvelopePerAttempt(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-000000000001"
	charge := "bbbbbbbb-0000-4000-8000-000000000001"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "1.000000000000")
	seedOutbox(t, h, exec, charge, "CAPTURE", 1)

	h.ExecExpectError(t, `
		INSERT INTO billing_charge_outbox
		    (execution_id, charge_event_id, billing_subject_id, resolution, envelope, fence_token)
		VALUES ($1, $2, 'org_0123456789abcdef', 'RELEASE', '{"v":1}'::jsonb, 2)`,
		"billing_charge_outbox_pkey", exec, "bbbbbbbb-0000-4000-8000-000000000002")

	// And one charge event cannot be resolved by two attempts' envelopes either.
	// That is the join reconciliation reads the other way round, and a duplicate
	// there would let two settlements claim the same authorization.
	exec2 := "aaaaaaaa-0000-4000-8000-000000000002"
	seedAttempt(t, h, exec2, "CREATED", "CREDIT_AUTHORIZED",
		"bbbbbbbb-0000-4000-8000-000000000003", "1.000000000000")
	h.ExecExpectError(t, `
		INSERT INTO billing_charge_outbox
		    (execution_id, charge_event_id, billing_subject_id, resolution, envelope, fence_token)
		VALUES ($1, $2, 'org_0123456789abcdef', 'CAPTURE', '{"v":1}'::jsonb, 1)`,
		"uq_billing_charge_outbox_charge_event", exec2, charge)
}

// Test000077_TheEnvelopeIsImmutableAndDispatchStateIsNot draws the AT-19a line
// exactly where the design puts it.
//
// Every delivery, redrive and disaster replay sends the STORED bytes, because
// current attempt state changes after settlement and a re-derived envelope could
// silently differ from one already delivered. Dispatch bookkeeping — attempts,
// backoff, the claim — is not part of that promise and has to be writable, which
// is why the trigger names columns instead of refusing every UPDATE.
func Test000077_TheEnvelopeIsImmutableAndDispatchStateIsNot(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-000000000010"
	charge := "bbbbbbbb-0000-4000-8000-000000000010"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "1.000000000000")
	seedOutbox(t, h, exec, charge, "CAPTURE", 3)

	for _, tc := range []struct{ name, sql string }{
		{"the envelope bytes", `UPDATE billing_charge_outbox SET envelope = '{"v":2}'::jsonb WHERE execution_id = $1`},
		{"the resolution kind", `UPDATE billing_charge_outbox SET resolution = 'RELEASE' WHERE execution_id = $1`},
		{"the fence token", `UPDATE billing_charge_outbox SET fence_token = 9 WHERE execution_id = $1`},
		{"the charge event", `UPDATE billing_charge_outbox SET charge_event_id = gen_random_uuid() WHERE execution_id = $1`},
		{"the subject", `UPDATE billing_charge_outbox SET billing_subject_id = 'org_fedcba9876543210' WHERE execution_id = $1`},
	} {
		t.Run(tc.name+" is immutable", func(t *testing.T) {
			h.ExecExpectError(t, tc.sql, "envelope is immutable", exec)
		})
	}

	// Dispatch bookkeeping IS writable, or the dispatcher could not back off.
	h.Exec(t, `
		UPDATE billing_charge_outbox
		SET attempts = attempts + 1, next_attempt_at = now() + interval '5 seconds',
		    last_error = 'peer 503', claim_generation = claim_generation + 1,
		    claimed_by = 'worker-1', claim_until = now() + interval '2 minutes'
		WHERE execution_id = $1`, exec)
	require.Equal(t, int64(1),
		h.QueryInt(t, "SELECT attempts FROM billing_charge_outbox WHERE execution_id = $1", exec))

	// A DELIVERED row cannot go back to pending — that would send a second CAPTURE
	// for one settlement — and its TIMESTAMP cannot be moved either. The second half
	// is the one that looked like bookkeeping and was not: `dispatched_at` is what
	// the retention trigger measures the AZ-11 replay window from, so anything able
	// to update this table could backdate it and immediately delete the evidence a
	// disaster replay is reconstructed from.
	h.Exec(t, `UPDATE billing_charge_outbox SET dispatched_at = now() WHERE execution_id = $1`, exec)
	h.ExecExpectError(t,
		`UPDATE billing_charge_outbox SET dispatched_at = NULL WHERE execution_id = $1`,
		"delivery happened once", exec)
	h.ExecExpectError(t, `
		UPDATE billing_charge_outbox
		SET dispatched_at = now() - interval '90 days' WHERE execution_id = $1`,
		"delivery happened once", exec)

	// And the claim fence is monotone, for the same reason the attempt's settlement
	// fence is: a generation that went backwards would let a stale worker's release
	// match again.
	h.ExecExpectError(t,
		`UPDATE billing_charge_outbox SET claim_generation = 0 WHERE execution_id = $1`,
		"must be monotone", exec)
}

// Test000077_ARowIsDeliveredOrDeadLetteredNeverBoth.
//
// Both set would make "is this resolution outstanding" have two answers, and the
// reconciler asks exactly that question.
func Test000077_ARowIsDeliveredOrDeadLetteredNeverBoth(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-000000000020"
	charge := "bbbbbbbb-0000-4000-8000-000000000020"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "1.000000000000")
	seedOutbox(t, h, exec, charge, "CAPTURE", 1)

	h.ExecExpectError(t, `
		UPDATE billing_charge_outbox
		SET dispatched_at = now(), dead_lettered_at = now(), dead_letter_reason = 'both'
		WHERE execution_id = $1`,
		"billing_charge_outbox_terminal_chk", exec)

	// A dead-letter must carry its reason, and a row that is not dead-lettered must
	// not carry one: an unexplained park is a money message an operator cannot
	// triage, and a reason with no park is a row that reads as parked and is not.
	h.ExecExpectError(t, `
		UPDATE billing_charge_outbox SET dead_lettered_at = now() WHERE execution_id = $1`,
		"billing_charge_outbox_dlq_reason_chk", exec)
	h.ExecExpectError(t, `
		UPDATE billing_charge_outbox SET dead_letter_reason = 'orphan' WHERE execution_id = $1`,
		"billing_charge_outbox_dlq_reason_chk", exec)
	h.Exec(t, `
		UPDATE billing_charge_outbox
		SET dead_lettered_at = now(), dead_letter_reason = 'the peer refused 12 times'
		WHERE execution_id = $1`, exec)
}

// Test000077_TheEnvelopeRequiresAPositiveFenceAndAKnownResolution.
//
// AT-19 requires a positive fence token on every CAPTURE/RELEASE, and zero is the
// never-claimed value — so an envelope carrying it was written by a worker that
// never raised the fence, which is the writer AT-19a exists to exclude.
func Test000077_TheEnvelopeRequiresAPositiveFenceAndAKnownResolution(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-000000000030"
	charge := "bbbbbbbb-0000-4000-8000-000000000030"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "1.000000000000")

	h.ExecExpectError(t, `
		INSERT INTO billing_charge_outbox
		    (execution_id, charge_event_id, billing_subject_id, resolution, envelope, fence_token)
		VALUES ($1, $2, 'org_0123456789abcdef', 'CAPTURE', '{"v":1}'::jsonb, 0)`,
		"billing_charge_outbox_fence_chk", exec, charge)

	// AT-22: only CREDIT_AUTHORIZED attempts produce CAPTURE/RELEASE, so a shadow
	// observation has no spelling that reaches this table at all.
	h.ExecExpectError(t, `
		INSERT INTO billing_charge_outbox
		    (execution_id, charge_event_id, billing_subject_id, resolution, envelope, fence_token)
		VALUES ($1, $2, 'org_0123456789abcdef', 'SHADOW_OBSERVATION', '{"v":1}'::jsonb, 1)`,
		"billing_charge_outbox_resolution_chk", exec, charge)

	// And the subject shape is checked here as it is everywhere else, so a
	// mis-derived key cannot become a message addressed to nothing.
	h.ExecExpectError(t, `
		INSERT INTO billing_charge_outbox
		    (execution_id, charge_event_id, billing_subject_id, resolution, envelope, fence_token)
		VALUES ($1, $2, 'user_42', 'CAPTURE', '{"v":1}'::jsonb, 1)`,
		"billing_charge_outbox_subject_shape_chk", exec, charge)
}

// Test000077_AnEnvelopeCannotOutliveItsAttempt.
//
// ON DELETE RESTRICT rather than CASCADE: an undelivered envelope is money owed,
// and cascading it away with its attempt would delete the obligation along with
// the record of it.
func Test000077_AnEnvelopeCannotOutliveItsAttempt(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-000000000040"
	charge := "bbbbbbbb-0000-4000-8000-000000000040"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "1.000000000000")
	seedOutbox(t, h, exec, charge, "CAPTURE", 1)

	h.ExecExpectError(t, `DELETE FROM billing_attempts WHERE execution_id = $1`,
		"billing_charge_outbox", exec)
}

// Test000077_ShadowObservationsCannotClaimAnUnknownFigure is AT-28l applied to
// the counterfactual.
//
// "We never obtained a rated figure" and "the provider said it cost nothing" are
// different facts that both leave the column at zero. Letting the first one carry
// a non-zero would-have-charged is claiming to know what we would have billed for
// an interaction nobody priced.
func Test000077_ShadowObservationsCannotClaimAnUnknownFigure(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-000000000050"
	seedAttempt(t, h, exec, "CREATED", "SHADOW", nil, nil)

	h.ExecExpectError(t, `
		INSERT INTO billing_shadow_observations
		    (execution_id, billing_subject_id, admission_kind, route_producer,
		     rated_actual_known, rated_actual, would_have_charged,
		     pricing_version, settlement_policy_version)
		VALUES ($1, 'org_0123456789abcdef', 'SHADOW', 'chat.completions',
		        false, 0, 0.5, 'pv1', 'spv1')`,
		"billing_shadow_observations_known_chk", exec)

	// A CREDIT_AUTHORIZED attempt has no business here: it is billable, so its
	// settlement produces an envelope rather than a counterfactual.
	h.ExecExpectError(t, `
		INSERT INTO billing_shadow_observations
		    (execution_id, billing_subject_id, admission_kind, route_producer,
		     rated_actual_known, rated_actual, would_have_charged,
		     pricing_version, settlement_policy_version)
		VALUES ($1, 'org_0123456789abcdef', 'CREDIT_AUTHORIZED', 'chat.completions',
		        true, 1, 1, 'pv1', 'spv1')`,
		"billing_shadow_observations_kind_chk", exec)

	h.Exec(t, `
		INSERT INTO billing_shadow_observations
		    (execution_id, billing_subject_id, admission_kind, route_producer,
		     rated_actual_known, rated_actual, would_have_charged,
		     pricing_version, settlement_policy_version)
		VALUES ($1, 'org_0123456789abcdef', 'SHADOW', 'chat.completions',
		        true, 0.25, 0.25, 'pv1', 'spv1')`, exec)
	require.Equal(t, int64(1),
		h.QueryInt(t, "SELECT COUNT(*) FROM billing_shadow_observations WHERE execution_id = $1", exec))
}

// Test000077_TheRepairLogIsAppendOnlyAndAttributed.
//
// AT-36 audits the discretionary release "precisely because it is a discretionary
// loss", and the same reasoning covers a redrive (it re-sends a money message) and
// a forced dead-letter (it stops one being sent). A log the operator can edit is
// not a log, and an unattributed repair is a money movement nobody owns.
func Test000077_TheRepairLogIsAppendOnlyAndAttributed(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-000000000060"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED",
		"bbbbbbbb-0000-4000-8000-000000000060", "1.000000000000")

	h.ExecExpectError(t, `
		INSERT INTO billing_settlement_repairs (execution_id, action, actor, reason)
		VALUES ($1, 'redrive', '', 'because')`,
		"billing_settlement_repairs_actor_chk", exec)
	h.ExecExpectError(t, `
		INSERT INTO billing_settlement_repairs (execution_id, action, actor, reason)
		VALUES ($1, 'redrive', 'ops@example.com', '')`,
		"billing_settlement_repairs_reason_chk", exec)
	h.ExecExpectError(t, `
		INSERT INTO billing_settlement_repairs (execution_id, action, actor, reason)
		VALUES ($1, 'delete_the_evidence', 'ops@example.com', 'because')`,
		"billing_settlement_repairs_action_chk", exec)

	h.Exec(t, `
		INSERT INTO billing_settlement_repairs (execution_id, action, actor, reason)
		VALUES ($1, 'redrive', 'ops@example.com', 'the peer was down for an hour')`, exec)
	h.ExecExpectError(t,
		`UPDATE billing_settlement_repairs SET reason = 'nothing happened' WHERE execution_id = $1`,
		"append-only", exec)
	h.ExecExpectError(t,
		`DELETE FROM billing_settlement_repairs WHERE execution_id = $1`,
		"append-only", exec)
}

// Test000077_TheReconcileWatermarkIsASingleton.
//
// There is ONE reconciliation cursor. A second row would give two workers two
// different ideas of what has been proved, and the one that ran last would win.
func Test000077_TheReconcileWatermarkIsASingleton(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	h.ExecExpectError(t,
		`INSERT INTO billing_reconcile_watermark (id) VALUES (false)`,
		"billing_reconcile_watermark_singleton_chk")
	h.ExecExpectError(t,
		`INSERT INTO billing_reconcile_watermark (id) VALUES (true)`,
		"billing_reconcile_watermark_pkey")
	require.Equal(t, int64(1), h.QueryInt(t, "SELECT COUNT(*) FROM billing_reconcile_watermark"))

	// The seeded cursor starts before every settlement, so the first pass examines
	// every settled attempt rather than silently skipping the ones that predate it.
	//
	// IT IS THE EPOCH AND NOT '-infinity'. Postgres returns '-infinity' as the
	// STRING "-infinity", which no Go driver scans into a time.Time — so the
	// reconciler's very first read on a fresh install failed outright, and the check
	// could never run on the deployments that most need it. This assertion is what
	// keeps somebody from "tidying" the default back.
	require.Equal(t, int64(1), h.QueryInt(t, `
		SELECT COUNT(*) FROM billing_reconcile_watermark
		WHERE watermark_settled_at = '1970-01-01 00:00:00+00'::timestamptz`))
}

// Test000077_AnUnresolvedEnvelopeCannotBeDeleted.
//
// The immutability trigger guards UPDATE, which left the sharpest way to lose money
// wide open: a cleanup query, a retention job or a hand-run DELETE erases the only
// message that will ever tell billing about a settled attempt. After that the
// customer's hold stands forever, and reconciliation stays green because the row is
// behind its forward watermark.
func Test000077_AnUnresolvedEnvelopeCannotBeDeleted(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-000000000070"
	charge := "bbbbbbbb-0000-4000-8000-000000000070"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "1.000000000000")
	seedOutbox(t, h, exec, charge, "CAPTURE", 1)

	h.ExecExpectError(t,
		`DELETE FROM billing_charge_outbox WHERE execution_id = $1`,
		"never been delivered", exec)

	// A DEAD-LETTERED row is still money owed, so it is still undeletable — the
	// remedy is an audited redrive, not a DELETE.
	h.Exec(t, `
		UPDATE billing_charge_outbox
		SET dead_lettered_at = now(), dead_letter_reason = 'the peer refused'
		WHERE execution_id = $1`, exec)
	h.ExecExpectError(t,
		`DELETE FROM billing_charge_outbox WHERE execution_id = $1`,
		"never been delivered", exec)

	// A DELIVERED row has done its job — but not YET. The table's retention rule is
	// the ADR-0001 AZ-11 disaster-replay window, and a cleanup job that deleted a
	// delivered envelope the same day would destroy the evidence that replay is
	// reconstructed from. Stating the rule in a comment is not enforcing it.
	h.Exec(t, `
		UPDATE billing_charge_outbox
		SET dead_lettered_at = NULL, dead_letter_reason = '', dispatched_at = now()
		WHERE execution_id = $1`, exec)
	h.ExecExpectError(t,
		`DELETE FROM billing_charge_outbox WHERE execution_id = $1`,
		"replay window", exec)

	// Past the window it deletes, because past AZ-18's horizon billing would refuse
	// the operation as outside_replay_horizon anyway — the envelope could not be
	// replayed even if it were kept.
	//
	// THE OLD DELIVERY IS SEEDED WITH THE TRIGGER SUSPENDED, and that is the point
	// rather than a convenience. `dispatched_at` is now written from the DATABASE
	// clock on the first transition and is immutable after it, so there is no
	// production path that can produce a delivery in the past — a test that reached
	// this state through an ordinary UPDATE would be demonstrating the bypass instead
	// of the rule.
	old := "aaaaaaaa-0000-4000-8000-000000000071"
	oldCharge := "bbbbbbbb-0000-4000-8000-000000000071"
	seedAttempt(t, h, old, "CREATED", "CREDIT_AUTHORIZED", oldCharge, "1.000000000000")
	seedOutbox(t, h, old, oldCharge, "CAPTURE", 1)
	h.Exec(t, `ALTER TABLE billing_charge_outbox DISABLE TRIGGER trg_billing_charge_outbox_envelope_immutable`)
	h.Exec(t, `
		UPDATE billing_charge_outbox
		SET dispatched_at = now() - interval '31 days' WHERE execution_id = $1`, old)
	h.Exec(t, `ALTER TABLE billing_charge_outbox ENABLE TRIGGER trg_billing_charge_outbox_envelope_immutable`)
	h.Exec(t, `DELETE FROM billing_charge_outbox WHERE execution_id = $1`, old)
	require.Equal(t, int64(0),
		h.QueryInt(t, "SELECT COUNT(*) FROM billing_charge_outbox WHERE execution_id = $1", old))
}

// Test000077_TheDeliveryInstantComesFromTheDatabaseClock.
//
// Immutability alone protected the timestamp only AFTER it existed, which left the
// retention window walkable in one step: mark a fresh envelope delivered thirty-one
// days ago and delete it immediately. The instant the trigger writes IS the instant
// the row became delivered, and nothing upstream can propose another.
func Test000077_TheDeliveryInstantComesFromTheDatabaseClock(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-0000000000e0"
	charge := "bbbbbbbb-0000-4000-8000-0000000000e0"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "1.000000000000")
	seedOutbox(t, h, exec, charge, "CAPTURE", 1)

	// A caller proposing a delivery a year ago gets the real instant instead.
	h.Exec(t, `
		UPDATE billing_charge_outbox
		SET dispatched_at = now() - interval '365 days' WHERE execution_id = $1`, exec)
	require.Equal(t, int64(1), h.QueryInt(t, `
		SELECT COUNT(*) FROM billing_charge_outbox
		 WHERE execution_id = $1 AND dispatched_at > now() - interval '1 minute'`, exec))

	// And the row is inside the replay window, so it is not deletable.
	h.ExecExpectError(t,
		`DELETE FROM billing_charge_outbox WHERE execution_id = $1`,
		"replay window", exec)
}

// Test000077_ASettledUsageRowIsSealed.
//
// The seal is a column on the row rather than a cross-table lookup, and both earlier
// shapes were wrong the same way. Asking "does a resolution exist" protects the row
// only AFTER one is written — leaving every C1-era row awaiting adoption deletable in
// exactly the window where losing it strands the settlement — and it cannot tell the
// settlement's own correction from a later rewrite, because the settle transaction
// writes the resolution first.
func Test000077_ASettledUsageRowIsSealed(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-0000000000f0"
	charge := "bbbbbbbb-0000-4000-8000-0000000000f0"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "1.000000000000")
	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     estimated_cost_usd, execution_id, source, created_at)
		VALUES ('42', 'gpt-5', 'openai', 10, 5, 15, 0.5, $1, 'proxy', now())`, exec)
	h.DeriveRollups(t)

	// A SEAL IS EARNED. Without a settlement behind it the row is frozen against the
	// very correction a real settlement would make, so the guard refuses it — and
	// this is the shape the previous version of this test had, which is how the hole
	// was demonstrable.
	h.ExecExpectError(t, `
		UPDATE token_usage SET estimated_cost_usd = 1.25, settled_at = now()
		WHERE execution_id = $1`,
		"has no settlement resolution", exec)

	// A RESOLUTION WITHOUT ITS SEALED ROW DOES NOT COMMIT. This is the reverse
	// invariant, and it is the half a seal check alone cannot carry: the seal stops a
	// sealed row being rewritten, and this stops a settlement existing over a row that
	// was never sealed at all — a customer-facing charge anything can still move, which
	// the forward watermark would never re-examine.
	h.ExecTxExpectError(t, "EXACTLY one sealed token_usage row",
		S(resolutionInsertSQL, exec, charge, 1.25, 1.25, 2))

	// The settle transaction writes the resolution FIRST and seals after it, which the
	// DEFERRED check accommodates — it runs at COMMIT, when both statements are in.
	h.ExecTx(t,
		S(resolutionInsertSQL, exec, charge, 1.25, 1.25, 2),
		S(`UPDATE token_usage SET estimated_cost_usd = 1.25, settled_at = now()
		   WHERE execution_id = $1`, exec))

	// Every later rewrite is refused — including one that would have been faithfully
	// propagated into both rollups, leaving the immutable resolution recording one
	// charge and the customer's own view another.
	h.ExecExpectError(t,
		`UPDATE token_usage SET estimated_cost_usd = 99 WHERE execution_id = $1`,
		"sealed by a settlement", exec)
	h.ExecExpectError(t,
		`UPDATE token_usage SET prompt_tokens = 9999 WHERE execution_id = $1`,
		"sealed by a settlement", exec)
	h.ExecExpectError(t,
		`DELETE FROM token_usage WHERE execution_id = $1`,
		"financial record", exec)
}

// Test000077_AnUnsettledUsageRowOfALiveAttemptIsNotDeletable.
//
// This is the window a resolution-existence check could not see: a C1-era row waiting
// for C2 to adopt it. Losing it strands the settlement that was going to correct it.
func Test000077_AnUnsettledUsageRowOfALiveAttemptIsNotDeletable(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-0000000000f1"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED",
		"bbbbbbbb-0000-4000-8000-0000000000f1", "1.000000000000")
	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     estimated_cost_usd, execution_id, source, created_at)
		VALUES ('42', 'gpt-5', 'openai', 10, 5, 15, 0.5, $1, 'proxy', now())`, exec)
	h.DeriveRollups(t)

	h.ExecExpectError(t,
		`DELETE FROM token_usage WHERE execution_id = $1`,
		"still resolvable", exec)

	// A row with no billing attempt behind it is ordinary analytics and deletes.
	orphan := "aaaaaaaa-0000-4000-8000-0000000000f2"
	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     execution_id, source, created_at)
		VALUES ('42', 'gpt-5', 'openai', 1, 1, 2, $1, 'otlp', now())`, orphan)
	h.DeriveRollups(t)
	h.Exec(t, `DELETE FROM token_usage WHERE execution_id = $1`, orphan)
}

// Test000077_ARollupBucketCannotBeDeleted.
//
// The correction trigger REFUSES when a bucket is missing, which is right for
// tampering and wrong to leave reachable: a deleted bucket would abort every
// finalizer pass deterministically, holding a customer's credit over an analytics
// aggregate. The way to make that unreachable is to make the deletion impossible.
func Test000077_ARollupBucketCannotBeDeleted(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     estimated_cost_usd, execution_id, source, created_at)
		VALUES ('42', 'gpt-5', 'openai', 10, 5, 15, 0.5,
		        'aaaaaaaa-0000-4000-8000-0000000000f3', 'proxy', now())`)
	h.DeriveRollups(t)

	h.ExecExpectError(t, `DELETE FROM token_usage_5min WHERE user_id = '42'`,
		"cannot be recomputed")
	h.ExecExpectError(t, `DELETE FROM token_usage_daily WHERE user_id = '42'`,
		"cannot be recomputed")
}

// Test000077_ASettledUsageRowIsPartOfTheFinancialRecord.
//
// `token_usage.estimated_cost_usd` is what AT-30 makes the customer's charge, and
// the reconciler compares it against the resolution. Deleting the row after the
// attempt passes the forward watermark removes the charge from every rollup and from
// the customer's own view, with nothing that would ever look again.
func Test000077_ASettledUsageRowIsPartOfTheFinancialRecord(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-0000000000b0"
	charge := "bbbbbbbb-0000-4000-8000-0000000000b0"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "1.000000000000")
	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     estimated_cost_usd, execution_id, source, created_at)
		VALUES ('42', 'gpt-5', 'openai', 10, 5, 15, 0.5, $1, 'proxy', now())`, exec)
	h.DeriveRollups(t)

	// Before a settlement exists it is ordinary analytics and deletes.
	plain := "aaaaaaaa-0000-4000-8000-0000000000b1"
	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     execution_id, source, created_at)
		VALUES ('42', 'gpt-5', 'openai', 1, 1, 2, $1, 'proxy', now())`, plain)
	h.DeriveRollups(t)
	h.Exec(t, `DELETE FROM token_usage WHERE execution_id = $1`, plain)

	// Once the settlement SEALS it, it does not. The seal is what the guard reads —
	// see Test000077_ASettledUsageRowIsSealed for why a resolution-existence check
	// could not do this job.
	h.ExecTx(t,
		S(resolutionInsertSQL, exec, charge, 0.5, 0.5, 1),
		S(`UPDATE token_usage SET settled_at = now() WHERE execution_id = $1`, exec))
	h.ExecExpectError(t,
		`DELETE FROM token_usage WHERE execution_id = $1`,
		"financial record", exec)
}

// Test000077_AUsageRowCannotBeMovedBetweenRollupBuckets.
//
// The 5-minute and daily aggregates are maintained by INSERT triggers and cannot be
// recomputed, so moving a row leaves the original bucket overstated and the new one
// understated — and the forward watermark guarantees no pass ever looks again. The
// guard fires on ANY update of those columns, not only when the cost changes with
// them.
func Test000077_AUsageRowCannotBeMovedBetweenRollupBuckets(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-0000000000c0"
	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     estimated_cost_usd, execution_id, source, created_at)
		VALUES ('42', 'gpt-5', 'openai', 10, 5, 15, 0.5, $1, 'proxy', now())`, exec)
	h.DeriveRollups(t)

	for _, mutation := range []string{
		`SET model = 'gpt-4'`,
		`SET provider = 'anthropic'`,
		`SET user_id = '43'`,
		`SET organization_id = 99`,
		`SET created_at = now() - interval '2 days'`,
		`SET execution_id = gen_random_uuid()`,
	} {
		h.ExecExpectError(t,
			`UPDATE token_usage `+mutation+` WHERE execution_id = $1`,
			"cannot be moved between buckets", exec)
	}

	// The ONE correction the settle transaction makes is still permitted, and it
	// reaches both aggregates.
	before5 := h.QueryInt(t, `
		SELECT (estimated_cost_usd * 1000000)::bigint FROM token_usage_5min
		 WHERE user_id = '42' AND model = 'gpt-5' AND provider = 'openai'`)
	h.Exec(t, `
		UPDATE token_usage SET estimated_cost_usd = 1.25 WHERE execution_id = $1`, exec)
	after5 := h.QueryInt(t, `
		SELECT (estimated_cost_usd * 1000000)::bigint FROM token_usage_5min
		 WHERE user_id = '42' AND model = 'gpt-5' AND provider = 'openai'`)
	require.Equal(t, int64(750000), after5-before5,
		"the 5-minute bucket must receive the delta, or the row and the aggregate "+
			"disagree permanently")

	afterDaily := h.QueryInt(t, `
		SELECT (estimated_cost_usd * 1000000)::bigint FROM token_usage_daily
		 WHERE user_id = '42' AND model = 'gpt-5' AND provider = 'openai'`)
	require.Equal(t, int64(1250000), afterDaily)

	// And a correction whose bucket has been removed is REFUSED rather than silently
	// skipped: an UPDATE that matches nothing succeeds, which is how an aggregate
	// drifts with nothing to notice.
	//
	// Producing that state now needs the bucket's own DELETE guard suspended, which
	// is the point: the refusal is a backstop for tampering, and tampering is what it
	// takes to reach it.
	h.Exec(t, `ALTER TABLE token_usage_5min DISABLE TRIGGER trg_token_usage_5min_no_delete`)
	h.Exec(t, `DELETE FROM token_usage_5min WHERE user_id = '42'`)
	h.Exec(t, `ALTER TABLE token_usage_5min ENABLE TRIGGER trg_token_usage_5min_no_delete`)
	h.ExecExpectError(t,
		`UPDATE token_usage SET estimated_cost_usd = 2 WHERE execution_id = $1`,
		"rollup bucket for this row is missing", exec)
}

// Test000077_AnUnsettleableAuthorizationCannotBeStored.
//
// billingceiling refuses to COMPUTE a ceiling above what a settlement can represent.
// This is the same rule where an administrative write, a later repository or a row
// that predates the check cannot route around it: such a hold is deterministically
// unsettleable, so the settler and every finalizer pass refuse it forever.
func Test000077_AnUnsettleableAuthorizationCannotBeStored(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	// The amount is FROZEN at admission by the schema's own trigger (AT-12/AT-I8), so it
	// can only ever be stored on the way in — which is where this CHECK sits. The two
	// together mean an unsettleable hold cannot be created by any writer, in any
	// order.
	//
	// int64's ceiling at the 12-digit storage scale is 9223372.036854775807.
	h.ExecExpectError(t, `
		INSERT INTO billing_attempts
		    (execution_id, charge_event_id, billing_subject_id, credential_id,
		     admission_kind, billing_mode, activation_epoch, authorized_amount,
		     route_producer, pricing_version, settlement_policy_version, state)
		VALUES ('aaaaaaaa-0000-4000-8000-0000000000d0',
		        'bbbbbbbb-0000-4000-8000-0000000000d0', 'org_0123456789abcdef', 'key_1',
		        'CREDIT_AUTHORIZED', 'ENFORCED', 1, 9223373,
		        'chat.completions', 'pv1', 'spv1', 'CREATED')`,
		"billing_attempts_authorized_settleable_chk")

	// And exactly at the bound is fine: the settlement can represent it.
	h.Exec(t, `
		INSERT INTO billing_attempts
		    (execution_id, charge_event_id, billing_subject_id, credential_id,
		     admission_kind, billing_mode, activation_epoch, authorized_amount,
		     route_producer, pricing_version, settlement_policy_version, state)
		VALUES ('aaaaaaaa-0000-4000-8000-0000000000d1',
		        'bbbbbbbb-0000-4000-8000-0000000000d1', 'org_0123456789abcdef', 'key_1',
		        'CREDIT_AUTHORIZED', 'ENFORCED', 1, 9223372.036854775807,
		        'chat.completions', 'pv1', 'spv1', 'CREATED')`)
}

// Test000077_SettlementFactsCannotBeDeleted.
//
// Reconciliation runs FORWARD from a watermark, so a row removed after it was proved
// consistent is never re-examined and every later pass stays green over the gap.
// The schema made a resolution immutable against UPDATE; DELETE was open on it
// and on the shadow observation.
func Test000077_SettlementFactsCannotBeDeleted(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-000000000090"
	charge := "bbbbbbbb-0000-4000-8000-000000000090"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "1.000000000000")
	h.ExecTx(t,
		S(resolutionInsertSQL, exec, charge, 0.5, 0.5, 1),
		S(`INSERT INTO token_usage
		       (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		        estimated_cost_usd, execution_id, source, created_at, settled_at)
		   VALUES ('42', 'gpt-5', 'openai', 10, 5, 15, 0.5, $1, 'proxy', now(), now())`, exec))
	// the schema's own immutability trigger is BEFORE UPDATE OR DELETE, so the
	// resolution is already covered. Asserting it here rather than adding a second
	// trigger is the point: two guards saying the same thing is two places to keep
	// in step, and the first to fire decides the message.
	h.ExecExpectError(t,
		`DELETE FROM billing_settlement_resolutions WHERE execution_id = $1`,
		"immutable", exec)

	shadow := "aaaaaaaa-0000-4000-8000-000000000091"
	seedAttempt(t, h, shadow, "CREATED", "SHADOW", nil, nil)
	h.Exec(t, `
		INSERT INTO billing_shadow_observations
		    (execution_id, billing_subject_id, admission_kind, route_producer,
		     rated_actual_known, rated_actual, would_have_charged,
		     pricing_version, settlement_policy_version)
		VALUES ($1, 'org_0123456789abcdef', 'SHADOW', 'chat.completions',
		        true, 0.25, 0.25, 'pv1', 'spv1')`, shadow)
	h.ExecExpectError(t,
		`DELETE FROM billing_shadow_observations WHERE execution_id = $1`,
		"financial history", shadow)
}

// Test000077_APostDispatchAttemptMustCarryItsStaleAfter.
//
// stale_after is what makes an abandoned attempt findable: the reaper strands past
// it and the finalizer settles past it, and BOTH queries require it to be non-null
// because a post-dispatch row without one cannot be told apart from a request that
// is still streaming. Excluding NULL from the queries is right; without this
// constraint it would turn a row that should not exist into an invisible,
// permanently held customer credit that no sweep ever looks at.
func Test000077_APostDispatchAttemptMustCarryItsStaleAfter(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-0000000000a0"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED",
		"bbbbbbbb-0000-4000-8000-0000000000a0", "1.000000000000")

	// A pre-dispatch state legitimately has none.
	h.Exec(t, `UPDATE billing_attempts SET state = 'ADMITTED' WHERE execution_id = $1`, exec)

	// Every post-dispatch state must have one.
	h.ExecExpectError(t,
		`UPDATE billing_attempts SET state = 'DISPATCHING' WHERE execution_id = $1`,
		"billing_attempts_post_dispatch_stale_after_chk", exec)

	h.Exec(t, `
		UPDATE billing_attempts
		SET state = 'DISPATCHING', stale_after = now() + interval '10 minutes'
		WHERE execution_id = $1`, exec)
	h.ExecExpectError(t,
		`UPDATE billing_attempts SET stale_after = NULL WHERE execution_id = $1`,
		"billing_attempts_post_dispatch_stale_after_chk", exec)
}

// Test000077_TheAnalyticsIdentityIsBackfilledFromTheRowsC1Wrote.
//

// Test000077_TheLegacyMergeIsTheOneDeclaredExceptionToTheUsageGuards.
//
// The guards on `token_usage` and its rollups exist to stop UNATTRIBUTED mutation of
// a financial record. Exactly one operation in this system mutates it legitimately:
// the admin legacy-user merge, which re-points a duplicate account's history onto the
// real one and moves the rollup buckets alongside — so it changes WHO a row belongs
// to and never what it cost.
//
// Without this exception the guards would have broken that feature outright, which is
// the failure mode of a rule written from one side of the system.
func Test000077_TheLegacyMergeIsTheOneDeclaredException(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-000000000100"
	charge := "bbbbbbbb-0000-4000-8000-000000000100"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "1.000000000000")
	h.ExecTx(t,
		S(resolutionInsertSQL, exec, charge, 0.5, 0.5, 1),
		S(`INSERT INTO token_usage
		       (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		        estimated_cost_usd, execution_id, source, created_at, settled_at)
		   VALUES ('900', 'gpt-5', 'openai', 10, 5, 15, 0.5, $1, 'proxy', now(), now())`, exec))

	// The surviving account's own history, in the same period for the same model and
	// provider. This is what makes the merge a FOLD rather than a move, and it has to
	// be produced the way the system produces buckets — through token_usage — because
	// a bucket cannot be written directly any more.
	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     estimated_cost_usd, execution_id, source, created_at)
		VALUES ('901', 'gpt-5', 'openai', 2, 1, 3, 0.25,
		        'aaaaaaaa-0000-4000-8000-000000000101', 'proxy', now())`)
	h.DeriveRollups(t)

	// And one bucket the surviving account has NO counterpart for, which the merge
	// moves rather than folds. Both halves of the merge are exercised because they
	// meet different guards: the fold meets the value rule, the move meets the key one.
	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     estimated_cost_usd, execution_id, source, created_at)
		VALUES ('900', 'gpt-4', 'openai', 4, 2, 6, 0.1,
		        'aaaaaaaa-0000-4000-8000-000000000102', 'proxy', now())`)
	h.DeriveRollups(t)

	// Undeclared, the sealed row cannot be re-attributed and the bucket cannot go.
	h.ExecExpectError(t,
		`UPDATE token_usage SET user_id = '901' WHERE execution_id = $1`,
		"sealed by a settlement", exec)
	h.ExecExpectError(t,
		`DELETE FROM token_usage_5min WHERE user_id = '900'`,
		"cannot be recomputed")

	// DECLARED — the shape the merge runs in — all three statements are permitted. The
	// declaration is transaction-local, so it cannot outlive the statement block that
	// set it.
	tx, err := h.DB.Begin()
	require.NoError(t, err)
	_, err = tx.Exec(`SET LOCAL tokamak.usage_maintenance = 'on'`)
	require.NoError(t, err)
	_, err = tx.Exec(`UPDATE token_usage SET user_id = '901' WHERE execution_id = $1`, exec)
	require.NoError(t, err, "the merge must be able to re-point a settled row's owner")
	// The fold: the destination GROWS by EVERY total the source held. All five, and
	// the organisation in the predicate, because the conservation check added in
	// section 13 compares them all — which is how it found that the real merge was
	// dropping the 5-minute aggregate's cost and matching without organization_id.
	_, err = tx.Exec(`
		UPDATE token_usage_daily dst
		SET total_prompt_tokens = dst.total_prompt_tokens + src.total_prompt_tokens,
		    total_completion_tokens = dst.total_completion_tokens + src.total_completion_tokens,
		    total_tokens = dst.total_tokens + src.total_tokens,
		    request_count = dst.request_count + src.request_count,
		    estimated_cost_usd = COALESCE(dst.estimated_cost_usd, 0) + COALESCE(src.estimated_cost_usd, 0)
		FROM token_usage_daily src
		WHERE src.user_id = '900' AND dst.user_id = '901'
		  AND dst.usage_date = src.usage_date AND dst.model = src.model
		  AND dst.provider = src.provider
		  AND dst.organization_id = src.organization_id`)
	require.NoError(t, err, "the merge adds the source bucket's totals into the destination")
	// … and only then does the source go.
	_, err = tx.Exec(`
		DELETE FROM token_usage_daily legacy
		USING token_usage_daily surviving
		WHERE legacy.user_id = '900' AND surviving.user_id = '901'
		  AND legacy.usage_date = surviving.usage_date
		  AND legacy.model = surviving.model AND legacy.provider = surviving.provider
		  AND legacy.organization_id = surviving.organization_id`)
	require.NoError(t, err, "the merge removes a source bucket after folding it into the "+
		"destination")
	// A bucket with no counterpart is MOVED rather than folded, which is the third
	// statement of the real merge.
	_, err = tx.Exec(`UPDATE token_usage_daily SET user_id = '901' WHERE user_id = '900'`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	// The fold arrived: the surviving account carries both accounts' gpt-5 usage and
	// its own bucket for the model only the duplicate had.
	require.Equal(t, int64(18), h.QueryInt(t, `
		SELECT total_tokens FROM token_usage_daily
		 WHERE user_id = '901' AND model = 'gpt-5'`))
	require.Equal(t, int64(1), h.QueryInt(t, `
		SELECT COUNT(*) FROM token_usage_daily WHERE user_id = '901' AND model = 'gpt-4'`))
	require.Equal(t, int64(0), h.QueryInt(t, `
		SELECT COUNT(*) FROM token_usage_daily WHERE user_id = '900'`))

	// And the declaration did NOT survive the transaction.
	h.ExecExpectError(t,
		`UPDATE token_usage SET user_id = '902' WHERE execution_id = $1`,
		"sealed by a settlement", exec)
}

// Test000077_TheDeclaredWindowGrantsOwnershipAndNothingElse.
//
// The declaration is a bearer flag — any session on the runtime role can set it — so
// what it GRANTS is the only part of it a migration can make safe. Round seven found
// the grant was still "everything": it disabled the bucket-key guard entirely, the
// totals guard entirely, and the delete guard entirely, so one flag turned every
// financial guard in this file off at once.
//
// Each case below is a thing the merge never does and therefore may not do.
func Test000077_TheDeclaredWindowGrantsOwnershipAndNothingElse(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-000000000130"
	charge := "bbbbbbbb-0000-4000-8000-000000000130"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "1.000000000000")
	h.ExecTx(t,
		S(resolutionInsertSQL, exec, charge, 0.5, 0.5, 1),
		S(`INSERT INTO token_usage
		       (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		        estimated_cost_usd, execution_id, source, created_at, settled_at)
		   VALUES ('700', 'gpt-5', 'openai', 10, 5, 15, 0.5, $1, 'proxy', now(), now())`, exec))
	// The bucket this test then tries to mutate. The schema retired the INSERT triggers
	// that used to create it, so without this the UPDATEs below match zero rows and
	// the transaction commits — the test would pass by finding nothing to refuse.
	h.DeriveRollups(t)

	declared := func(sql string, args ...any) []Stmt {
		return []Stmt{S(`SET LOCAL tokamak.usage_maintenance = 'on'`), S(sql, args...)}
	}

	// THE BUCKET'S PERIOD, MODEL, PROVIDER AND PROJECT ARE FROZEN OUTRIGHT. The merge
	// re-points an owner; it never restates what a customer used or when.
	for _, mutation := range []string{
		`SET model = 'gpt-4'`,
		`SET provider = 'anthropic'`,
		`SET project_id = 'other'`,
		`SET bucket_time = bucket_time - interval '1 day'`,
	} {
		h.ExecTxExpectError(t, "a rollup bucket's identity",
			declared(`UPDATE token_usage_5min `+mutation+` WHERE user_id = '700'`)...)
	}

	// A TOTAL MAY GROW INSIDE THE WINDOW AND MAY NEVER SHRINK, because the merge's one
	// value change is a fold. Erasure is the loss that matters.
	h.ExecTxExpectError(t, "may only grow inside it",
		declared(`UPDATE token_usage_daily SET total_tokens = 0 WHERE user_id = '700'`)...)
	h.ExecTxExpectError(t, "may only grow inside it",
		declared(`UPDATE token_usage_daily SET estimated_cost_usd = 0 WHERE user_id = '700'`)...)

	// A BUCKET CANNOT BE DELETED WITHOUT BEING FOLDED. Nothing grew to absorb it, so
	// the removal has no counterpart and the transaction does not commit.
	h.ExecTxExpectError(t, "a fold must CONSERVE",
		declared(`DELETE FROM token_usage_daily WHERE user_id = '700'`)...)

	// AND THE SEALED ROW'S OWN GRANT IS user_id ALONE — checked as a whitelist, so the
	// primary key and every column added later are covered without being listed.
	h.ExecTxExpectError(t, "re-points a row's OWNER",
		declared(`UPDATE token_usage SET id = id + 100000 WHERE execution_id = $1`, exec)...)
	h.ExecTxExpectError(t, "re-points a row's OWNER",
		declared(`UPDATE token_usage SET conversation_id = 'c-9' WHERE execution_id = $1`, exec)...)
	h.ExecTxExpectError(t, "re-points a row's OWNER",
		declared(`UPDATE token_usage SET estimated_cost_usd = 9 WHERE execution_id = $1`, exec)...)
}

// Test000077_AFoldMustConserve.
//
// "A total may grow" and "a bucket with a sibling may go" are row-local rules, and a
// pair of row-local rules is not a conservation law: a declared transaction could
// still delete a source nothing had absorbed, grow a destination by less than the
// source and pocket the difference, or grow one out of nothing. Each falsifies an
// aggregate the forward watermark guarantees nobody re-examines.
//
// The two halves are recorded as they happen and matched at COMMIT. Every case below
// is a fold that does not add up.
func Test000077_AFoldMustConserve(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	// Two accounts with usage in the same day, model and provider — the shape a merge
	// folds. Produced through token_usage, because a bucket cannot be written directly.
	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     estimated_cost_usd, execution_id, source, created_at)
		VALUES ('600', 'gpt-5', 'openai', 10, 5, 15, 0.5,
		        'aaaaaaaa-0000-4000-8000-000000000150', 'proxy', now()),
		       ('601', 'gpt-5', 'openai', 2, 1, 3, 0.25,
		        'aaaaaaaa-0000-4000-8000-000000000151', 'proxy', now())`)
	h.DeriveRollups(t)

	fold := func(setClause string) []Stmt {
		return []Stmt{
			S(`SET LOCAL tokamak.usage_maintenance = 'on'`),
			S(`UPDATE token_usage_daily dst SET ` + setClause + `
			   FROM token_usage_daily src
			   WHERE src.user_id = '600' AND dst.user_id = '601'
			     AND dst.usage_date = src.usage_date AND dst.model = src.model
			     AND dst.provider = src.provider
			     AND dst.organization_id = src.organization_id`),
			S(`DELETE FROM token_usage_daily legacy
			   USING token_usage_daily surviving
			   WHERE legacy.user_id = '600' AND surviving.user_id = '601'
			     AND legacy.usage_date = surviving.usage_date
			     AND legacy.model = surviving.model
			     AND legacy.provider = surviving.provider
			     AND legacy.organization_id = surviving.organization_id`),
		}
	}

	// A fold that moves the token counts and drops the COST — which is precisely what
	// the real merge was doing to the 5-minute aggregate before this check existed.
	h.ExecTxExpectError(t, "a fold must CONSERVE", fold(`
		total_prompt_tokens = dst.total_prompt_tokens + src.total_prompt_tokens,
		total_completion_tokens = dst.total_completion_tokens + src.total_completion_tokens,
		total_tokens = dst.total_tokens + src.total_tokens,
		request_count = dst.request_count + src.request_count`)...)

	// A fold that moves LESS than the source held.
	h.ExecTxExpectError(t, "a fold must CONSERVE", fold(`
		total_prompt_tokens = dst.total_prompt_tokens + src.total_prompt_tokens - 1,
		total_completion_tokens = dst.total_completion_tokens + src.total_completion_tokens,
		total_tokens = dst.total_tokens + src.total_tokens,
		request_count = dst.request_count + src.request_count,
		estimated_cost_usd = COALESCE(dst.estimated_cost_usd, 0) + COALESCE(src.estimated_cost_usd, 0)`)...)

	// A growth with no removal behind it is usage invented from nothing.
	h.ExecTxExpectError(t, "a fold must CONSERVE",
		S(`SET LOCAL tokamak.usage_maintenance = 'on'`),
		S(`UPDATE token_usage_daily SET total_tokens = total_tokens + 1000,
		       estimated_cost_usd = COALESCE(estimated_cost_usd, 0) + 50
		   WHERE user_id = '601'`))

	// And the honest fold commits, moving every total across intact.
	h.ExecTx(t, fold(`
		total_prompt_tokens = dst.total_prompt_tokens + src.total_prompt_tokens,
		total_completion_tokens = dst.total_completion_tokens + src.total_completion_tokens,
		total_tokens = dst.total_tokens + src.total_tokens,
		request_count = dst.request_count + src.request_count,
		estimated_cost_usd = COALESCE(dst.estimated_cost_usd, 0) + COALESCE(src.estimated_cost_usd, 0)`)...)

	require.Equal(t, int64(18), h.QueryInt(t, `
		SELECT total_tokens FROM token_usage_daily WHERE user_id = '601'`))
	require.Equal(t, int64(750000), h.QueryInt(t, `
		SELECT (estimated_cost_usd * 1000000)::bigint FROM token_usage_daily
		 WHERE user_id = '601'`), "0.5 + 0.25 — the cost crosses with the counts")
	require.Equal(t, int64(0), h.QueryInt(t, `
		SELECT COUNT(*) FROM token_usage_daily WHERE user_id = '600'`))

	// Both halves are on the record, and the record cannot be edited afterwards.
	require.Equal(t, int64(2), h.QueryInt(t,
		`SELECT COUNT(*) FROM token_usage_rollup_folds`))
	h.ExecExpectError(t, `DELETE FROM token_usage_rollup_folds`, "append-only")
	h.ExecExpectError(t, `UPDATE token_usage_rollup_folds SET d_total = 0`, "append-only")

	// AND THE COMMITTED PROOF CANNOT SATISFY A LATER TRANSACTION. The two rows above
	// now sit in an append-only table that outlives every transaction, so a check
	// scoped by anything a restore can duplicate — the server's txid counter was the
	// first attempt — would let this pair vouch for a fold that never happened.
	//
	// Set up the same shape again and delete WITHOUT folding: the historical match is
	// worth nothing.
	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     estimated_cost_usd, execution_id, source, created_at)
		VALUES ('602', 'gpt-5', 'openai', 10, 5, 15, 0.5,
		        'aaaaaaaa-0000-4000-8000-000000000152', 'proxy', now())`)
	h.DeriveRollups(t)
	h.ExecTxExpectError(t, "a fold must CONSERVE",
		S(`SET LOCAL tokamak.usage_maintenance = 'on'`),
		S(`DELETE FROM token_usage_daily WHERE user_id = '602'`))
}

// Test000077_TwoIdenticalFoldsInOneTransactionAreStillAFold.
//
// The conservation check began as a per-row pairing and that was too narrow in two
// directions at once: two folds with identical figures gave every row two counterparts
// and were refused, and a fold of several sources into ONE destination — one growth of
// the combined total — had no single counterpart at all. Conservation does not care
// how a movement was split, only that it adds up per bucket.
func Test000077_TwoIdenticalFoldsInOneTransactionAreStillAFold(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	// Three accounts with IDENTICAL usage in the same day, model and provider: two
	// duplicates to fold and one survivor to fold them into.
	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     estimated_cost_usd, execution_id, source, created_at)
		VALUES ('700', 'gpt-5', 'openai', 10, 5, 15, 0.5,
		        'aaaaaaaa-0000-4000-8000-000000000160', 'proxy', now()),
		       ('701', 'gpt-5', 'openai', 10, 5, 15, 0.5,
		        'aaaaaaaa-0000-4000-8000-000000000161', 'proxy', now()),
		       ('702', 'gpt-5', 'openai', 10, 5, 15, 0.5,
		        'aaaaaaaa-0000-4000-8000-000000000162', 'proxy', now())`)
	h.DeriveRollups(t)

	// ONE growth of the combined total, TWO removals of equal halves.
	h.ExecTx(t,
		S(`SET LOCAL tokamak.usage_maintenance = 'on'`),
		S(`UPDATE token_usage_daily dst
		   SET total_prompt_tokens = dst.total_prompt_tokens + 20,
		       total_completion_tokens = dst.total_completion_tokens + 10,
		       total_tokens = dst.total_tokens + 30,
		       request_count = dst.request_count + 2,
		       estimated_cost_usd = COALESCE(dst.estimated_cost_usd, 0) + 1.0
		   WHERE dst.user_id = '702'`),
		S(`DELETE FROM token_usage_daily WHERE user_id IN ('700', '701')`))

	require.Equal(t, int64(45), h.QueryInt(t, `
		SELECT total_tokens FROM token_usage_daily WHERE user_id = '702'`),
		"15 of its own plus 15 from each duplicate")
	require.Equal(t, int64(1500000), h.QueryInt(t, `
		SELECT (estimated_cost_usd * 1000000)::bigint FROM token_usage_daily
		 WHERE user_id = '702'`))
	require.Equal(t, int64(3), h.QueryInt(t,
		`SELECT COUNT(*) FROM token_usage_rollup_folds`),
		"one growth and two removals, all on the record")

	// And the same shape with the growth SHORT by one token does not commit.
	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     estimated_cost_usd, execution_id, source, created_at)
		VALUES ('703', 'gpt-5', 'anthropic', 10, 5, 15, 0.5,
		        'aaaaaaaa-0000-4000-8000-000000000163', 'proxy', now()),
		       ('704', 'gpt-5', 'anthropic', 10, 5, 15, 0.5,
		        'aaaaaaaa-0000-4000-8000-000000000164', 'proxy', now()),
		       ('705', 'gpt-5', 'anthropic', 10, 5, 15, 0.5,
		        'aaaaaaaa-0000-4000-8000-000000000165', 'proxy', now())`)
	h.DeriveRollups(t)
	h.ExecTxExpectError(t, "a fold must CONSERVE",
		S(`SET LOCAL tokamak.usage_maintenance = 'on'`),
		S(`UPDATE token_usage_daily dst
		   SET total_prompt_tokens = dst.total_prompt_tokens + 20,
		       total_completion_tokens = dst.total_completion_tokens + 10,
		       total_tokens = dst.total_tokens + 29,
		       request_count = dst.request_count + 2,
		       estimated_cost_usd = COALESCE(dst.estimated_cost_usd, 0) + 1.0
		   WHERE dst.user_id = '705'`),
		S(`DELETE FROM token_usage_daily WHERE user_id IN ('703', '704')`))
}

// Test000077_ARollupBucketCannotBeFabricated.
//
// The value guard covered UPDATE, which left the easier route open: INSERT a bucket
// with arbitrary totals and the next legitimate `ON CONFLICT DO UPDATE` from the
// token_usage triggers adds its delta to that base — the same permanent corruption,
// reached by the one verb the guard did not name.
func Test000077_ARollupBucketCannotBeFabricated(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	h.ExecExpectError(t, `
		INSERT INTO token_usage_5min
		    (bucket_time, user_id, model, provider, total_prompt_tokens,
		     total_completion_tokens, total_tokens, request_count)
		VALUES (date_trunc('hour', now()), '800', 'gpt-5', 'openai', 1, 1, 2, 1)`,
		"cannot be written directly")
	h.ExecExpectError(t, `
		INSERT INTO token_usage_daily
		    (usage_date, user_id, model, provider, total_prompt_tokens,
		     total_completion_tokens, total_tokens, request_count, estimated_cost_usd)
		VALUES (current_date, '800', 'gpt-5', 'openai', 1, 1, 2, 1, 99)`,
		"cannot be written directly")

	// Not even inside the declared window: no maintenance creates a bucket.
	h.ExecTxExpectError(t, "cannot be written directly",
		S(`SET LOCAL tokamak.usage_maintenance = 'on'`),
		S(`INSERT INTO token_usage_daily
		       (usage_date, user_id, model, provider, total_prompt_tokens,
		        total_completion_tokens, total_tokens, request_count)
		   VALUES (current_date, '800', 'gpt-5', 'openai', 1, 1, 2, 1)`))

	// The derived path still works: a token_usage row creates both buckets.
	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     estimated_cost_usd, execution_id, source, created_at)
		VALUES ('800', 'gpt-5', 'openai', 10, 5, 15, 0.5,
		        'aaaaaaaa-0000-4000-8000-000000000140', 'proxy', now())`)
	h.DeriveRollups(t)
	require.Equal(t, int64(1), h.QueryInt(t,
		`SELECT COUNT(*) FROM token_usage_5min WHERE user_id = '800'`))
	require.Equal(t, int64(1), h.QueryInt(t,
		`SELECT COUNT(*) FROM token_usage_daily WHERE user_id = '800'`))
}

// Test000077_AFalseSealIsRefused.
//
// The seal FREEZES the row, so one set by anything other than a settlement is a row
// that can never be corrected again — including by the adoption the C1-to-C2 upgrade
// path depends on. It would strand a live hold with no way back short of disabling a
// trigger, which is why the seal has to be earned rather than asserted.
func Test000077_AFalseSealIsRefused(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	// On the way IN.
	h.ExecExpectError(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     execution_id, source, created_at, settled_at)
		VALUES ('42', 'gpt-5', 'openai', 1, 1, 2,
		        'aaaaaaaa-0000-4000-8000-000000000110', 'proxy', now(), now())`,
		"has no settlement resolution")

	// And a settled row must carry the execution id its settlement is keyed on.
	h.ExecExpectError(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     source, created_at, settled_at)
		VALUES ('42', 'gpt-5', 'openai', 1, 1, 2, 'proxy', now(), now())`,
		"must carry the execution id")
}

// Test000077_ARollupBucketCannotBeMoved.
//
// Changing a bucket's identity removes the original key just as effectively as
// deleting it — and the correction trigger then raises on every later settlement, so
// the "abort forever" state was reachable by an ordinary UPDATE rather than by the
// DDL-level action the delete guard implies.
func Test000077_ARollupBucketCannotBeMoved(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	h.Exec(t, `
		INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     estimated_cost_usd, execution_id, source, created_at)
		VALUES ('42', 'gpt-5', 'openai', 10, 5, 15, 0.5,
		        'aaaaaaaa-0000-4000-8000-000000000120', 'proxy', now())`)
	h.DeriveRollups(t)

	for _, table := range []string{"token_usage_5min", "token_usage_daily"} {
		h.ExecExpectError(t,
			`UPDATE `+table+` SET user_id = '43' WHERE user_id = '42'`,
			"moving it leaves the original key missing")
		h.ExecExpectError(t,
			`UPDATE `+table+` SET model = 'gpt-4' WHERE user_id = '42'`,
			"moving it leaves the original key missing")
	}

	// The VALUES stay updatable, because the INSERT triggers maintain them.
	h.Exec(t, `
		UPDATE token_usage_5min SET estimated_cost_usd = estimated_cost_usd
		WHERE user_id = '42'`)
}

// Test000077_ADeliveredEnvelopeCannotBeInsertedBackdated.
//
// Round four normalised the first UPDATE; an INSERT that arrived already "delivered"
// thirty-one days ago created a retention-eligible envelope in one statement.
func Test000077_ADeliveredEnvelopeCannotBeInsertedBackdated(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	exec := "aaaaaaaa-0000-4000-8000-000000000130"
	charge := "bbbbbbbb-0000-4000-8000-000000000130"
	seedAttempt(t, h, exec, "CREATED", "CREDIT_AUTHORIZED", charge, "1.000000000000")
	h.Exec(t, `
		INSERT INTO billing_charge_outbox
		    (execution_id, charge_event_id, billing_subject_id, resolution, envelope,
		     fence_token, dispatched_at)
		VALUES ($1, $2, 'org_0123456789abcdef', 'CAPTURE', '{"v":1}'::jsonb, 1,
		        now() - interval '400 days')`, exec, charge)

	require.Equal(t, int64(1), h.QueryInt(t, `
		SELECT COUNT(*) FROM billing_charge_outbox
		 WHERE execution_id = $1 AND dispatched_at > now() - interval '1 minute'`, exec))
	h.ExecExpectError(t,
		`DELETE FROM billing_charge_outbox WHERE execution_id = $1`,
		"replay window", exec)
}
