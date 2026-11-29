package migrationtest

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Test000065_BreakerKeyIsCompleteOrRefused. An empty key component is the SQL
// spelling of a wildcard, and a wildcard trip either takes down routes that were
// never mispriced or matches nothing while looking like it worked.
func Test000065_BreakerKeyIsCompleteOrRefused(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	for _, row := range []string{
		`('', 'anthropic', 'pv1-a')`,
		`('chat.completions', '', 'pv1-a')`,
		`('chat.completions', 'anthropic', '')`,
		`('chat.completions', '   ', 'pv1-a')`,
	} {
		h.ExecExpectError(t, `
			INSERT INTO billing_overage_breakers
			    (route_producer, provider_key, pricing_version, tripped_at, last_overage_at,
			     excess_total, reason)
			SELECT k.a, k.b, k.c, now(), now(), 0.25, 'x'
			  FROM (VALUES `+row+`) AS k(a, b, c)`,
			"billing_overage_breakers_key_not_blank")
	}
}

// Test000065_ALiveBreakerRequiresAGenuineOverage is AZ-28j at the schema level.
//
// A row whose accumulated excess is zero is a live breaker with no overage behind
// it — the state the rule forbids in as many words ("keyed on a genuine ceiling
// overage and nothing else"). Permitting zero would let a repair command or a
// console session take a route offline for no recorded reason.
func Test000065_ALiveBreakerRequiresAGenuineOverage(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	for _, excess := range []string{"0", "-0.25"} {
		h.ExecExpectError(t, `
			INSERT INTO billing_overage_breakers
			    (route_producer, provider_key, pricing_version, tripped_at, last_overage_at,
			     excess_total, reason)
			VALUES ('chat.completions', 'anthropic', 'pv1-a', now(), now(), `+excess+`, 'x')`,
			"billing_overage_breakers_excess_positive")
	}
}

// Test000065_TrippedAtIsWriteOnceInTheDatabase.
//
// The domain enforces it too, and both layers are wanted: the trigger is what a
// repair command cannot route around. "When did this start" is the first question
// an investigation asks and an overwritten answer destroys it.
func Test000065_TrippedAtIsWriteOnceInTheDatabase(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	h.Exec(t, `
		INSERT INTO billing_overage_breakers
		    (route_producer, provider_key, pricing_version, tripped_at, last_overage_at,
		     excess_total, reason)
		VALUES ('chat.completions', 'anthropic', 'pv1-a',
		        now() - interval '1 hour', now() - interval '1 hour', 0.25, 'first overage')`)

	// The counters accumulate freely — that is a normal later overage.
	h.Exec(t, `
		UPDATE billing_overage_breakers
		   SET overages = overages + 1, excess_total = excess_total + 0.1, last_overage_at = now()`)
	require.Equal(t, int64(2), h.QueryInt(t, `SELECT overages FROM billing_overage_breakers`))

	// tripped_at may not move.
	h.ExecExpectError(t,
		`UPDATE billing_overage_breakers SET tripped_at = now()`,
		"write-once")

	// A cleared breaker may not be un-cleared in place: the way to re-arm is a new
	// overage, the way to disarm is a review.
	h.Exec(t, `
		UPDATE billing_overage_breakers
		   SET cleared_at = now(), cleared_by = 'ops@example.com'`)
	h.ExecExpectError(t,
		`UPDATE billing_overage_breakers SET cleared_at = NULL, cleared_by = NULL`,
		"un-cleared by hand")
}

// Test000065_ClearRequiresAnActor. AZ-29's "until reviewed" is a statement about a
// person, so an unattributed clear is a re-arm nobody owns.
func Test000065_ClearRequiresAnActor(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	h.Exec(t, `
		INSERT INTO billing_overage_breakers
		    (route_producer, provider_key, pricing_version, tripped_at, last_overage_at,
		     excess_total, reason)
		VALUES ('chat.completions', 'anthropic', 'pv1-a', now(), now(), 0.25, 'overage')`)

	h.ExecExpectError(t,
		`UPDATE billing_overage_breakers SET cleared_at = now()`,
		"billing_overage_breakers_cleared_attribution")
	h.ExecExpectError(t,
		`UPDATE billing_overage_breakers SET cleared_at = now(), cleared_by = '  '`,
		"billing_overage_breakers_cleared_attribution")

	// A clear that predates the trip is refused too: it would be a review of
	// something that had not happened.
	h.ExecExpectError(t, `
		UPDATE billing_overage_breakers
		   SET cleared_at = tripped_at - interval '1 second', cleared_by = 'ops@example.com'`,
		"billing_overage_breakers_cleared_after_trip")
}

// Test000065_ExposureQueryCountsOnlyLiveCreditAuthorizedAttempts is the read the
// per-subject caps are evaluated against, run against the real index and the real
// rows.
//
// The two exclusions are the ones that would break the cap if they were wrong: a
// SETTLED or CANCELLED attempt holds nothing, and a SHADOW attempt never held
// anything (AT-3 gives it no authorized_amount), so counting either would let an
// org's finished or unbilled traffic consume a cap that exists to bound live holds.
func Test000065_ExposureQueryCountsOnlyLiveCreditAuthorizedAttempts(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	// Every attempt is born CREATED and WALKED to its target state, because
	// the schema's AT-6 trigger refuses a row born anywhere else and its edge table
	// refuses an illegal jump. Seeding through the real transitions is what makes
	// this a test of the query against rows the machine can actually produce.
	insert := func(kind, mode, state, amount string) {
		charge := "NULL"
		if kind == "CREDIT_AUTHORIZED" {
			charge = "gen_random_uuid()"
		}
		id := "seed_" + kind + "_" + state
		h.Exec(t, `
			INSERT INTO billing_attempts
			    (execution_id, charge_event_id, billing_subject_id, credential_id,
			     admission_kind, billing_mode, activation_epoch, currency,
			     route_producer, pricing_version, settlement_policy_version, state,
			     state_changed_at, created_at, updated_at)
			VALUES (gen_random_uuid(), `+charge+`, 'org_00000000000000ab', $1,
			        '`+kind+`', '`+mode+`', 1, 'USD', 'chat.completions', 'pv-1',
			        'bm-v1', 'CREATED', now(), now(), now())`, id)
		if state == "CREATED" {
			if amount != "NULL" {
				h.Exec(t, `UPDATE billing_attempts SET authorized_amount = `+amount+
					` WHERE credential_id = $1`, id)
			}
			return
		}
		// CREATED -> ADMITTED is where the ceiling is frozen (AT-12).
		h.Exec(t, `
			UPDATE billing_attempts
			   SET state = 'ADMITTED', state_changed_at = now(), authorized_amount = `+amount+`
			 WHERE credential_id = $1`, id)
		if state == "ADMITTED" {
			return
		}
		h.Exec(t, `
			UPDATE billing_attempts SET state = $2, state_changed_at = now()
			 WHERE credential_id = $1`, id, state)
	}

	// Live and credit-authorized: counted.
	insert("CREDIT_AUTHORIZED", "ENFORCED", "ADMITTED", "1.500000000000")
	insert("CREDIT_AUTHORIZED", "ENFORCED", "CREATED", "2.000000000000")
	// Terminal: not counted.
	insert("CREDIT_AUTHORIZED", "ENFORCED", "CANCELLED", "9.000000000000")
	// Shadow: no hold, never counted.
	insert("SHADOW", "SHADOW", "ADMITTED", "NULL")

	require.Equal(t, int64(2), h.QueryInt(t, `
		SELECT count(*) FROM billing_attempts
		 WHERE billing_subject_id = 'org_00000000000000ab'
		   AND admission_kind = 'CREDIT_AUTHORIZED'
		   AND state NOT IN ('SETTLED', 'CANCELLED')`))

	// COALESCE, because SUM over zero rows is NULL and a NULL scanned into a
	// decimal is a decode error rather than a zero — which would surface as
	// "exposure unknown" on every subject's first request.
	//
	// Scaled by 100 rather than cast to int, because the figure is MONEY: 1.5 +
	// 2.0 = 3.5, and `::int` rounds it to 4. A test that rounded the exposure
	// would pass while the cap it protects compared the wrong number.
	require.Equal(t, int64(350), h.QueryInt(t, `
		SELECT COALESCE(SUM(authorized_amount) * 100, 0)::bigint FROM billing_attempts
		 WHERE billing_subject_id = 'org_00000000000000ab'
		   AND admission_kind = 'CREDIT_AUTHORIZED'
		   AND state NOT IN ('SETTLED', 'CANCELLED')`))

	// The zero-rows case: COALESCE is what makes it a zero rather than a NULL.
	require.Equal(t, int64(0), h.QueryInt(t, `
		SELECT COALESCE(SUM(authorized_amount) * 100, 0)::bigint FROM billing_attempts
		 WHERE billing_subject_id = 'org_does_not_exist'
		   AND admission_kind = 'CREDIT_AUTHORIZED'
		   AND state NOT IN ('SETTLED', 'CANCELLED')`))
}
