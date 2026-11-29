package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/infra/database/migrationtest"
)

func TestParseWindowDefaultsToToNow(t *testing.T) {
	now := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	o, err := parseWindow("2026-01-01T00:00:00Z", "", now)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), o.From)
	require.Equal(t, now, o.To)
	_, err = parseWindow("", "", now)
	require.Error(t, err, "-from is required")
	_, err = parseWindow("yesterday", "", now)
	require.Error(t, err)
}

func TestOptionsValidateRefusesWhatTheVerbsWouldMisread(t *testing.T) {
	good := Options{Schema: "llm_api", From: time.Unix(0, 0), To: time.Unix(1, 0)}
	require.NoError(t, good.Validate())
	bad := good
	bad.Schema = "llm_api; DROP TABLE"
	require.Error(t, bad.Validate())
	bad = good
	bad.SetRole = "owner;--"
	require.Error(t, bad.Validate())
	bad = good
	bad.To = bad.From
	require.Error(t, bad.Validate(), "an empty window is a typo, not a request")
}

// TestRepairToolListsThenRepairsThenFindsNothing drives the tool against a
// database whose settlement never reached the rollups — the damage this tool exists for — through
// the migration harness. Dry run names the two short buckets and writes nothing;
// apply repairs both and the re-read finds nothing; a second apply is a no-op.
func TestRepairToolListsThenRepairsThenFindsNothing(t *testing.T) {
	h := migrationtest.New(t)
	h.MigrateTo(t, 1)

	// A sealed settlement row. The settlement fold normally writes both buckets
	// itself, so the historical damage (a settlement whose charge never reached
	// the aggregates) is recreated by switching that one trigger off for the insert.
	h.Exec(t, `ALTER TABLE token_usage DISABLE TRIGGER trg_token_usage_settled_rollup_fold`)
	const (
		exec   = "cccccccc-7777-4000-8000-000000000001"
		charge = "dddddddd-7777-4000-8000-000000000001"
		when   = "2026-02-10T03:07:00Z"
	)
	h.Exec(t, `INSERT INTO billing_attempts
	    (execution_id, charge_event_id, billing_subject_id, credential_id,
	     admission_kind, billing_mode, activation_epoch, authorized_amount,
	     route_producer, pricing_version, settlement_policy_version, state)
	  VALUES ($1, $2, 'org_0123456789abcdef', 'key_1', 'CREDIT_AUTHORIZED', 'ENFORCED', 1,
	          2.000000000000, 'chat.completions', 'pv1', 'spv1', 'CREATED')`, exec, charge)
	// The resolution and the sealed row go in ONE transaction, the way C2 commits
	// them: the seal is refused without a resolution, and the resolution is refused
	// without exactly one sealed row (AT-17, AT-30).
	h.ExecTx(t,
		migrationtest.S(`INSERT INTO billing_settlement_resolutions
		    (execution_id, charge_event_id, resolution, rated_actual_known, evidence_kind,
		     rated_actual, customer_charge, authorized_amount, loss_kind, currency,
		     pricing_version, settlement_policy_version, fence_token, operation_epoch, occurred_at)
		  VALUES ($1, $2, 'CAPTURE', true, '', 1.25, 1.25, 2, 'NONE', 'USD',
		          'pv1', 'bm-v1', 1, now(), now())`, exec, charge),
		migrationtest.S(`INSERT INTO token_usage
		    (user_id, model, provider, prompt_tokens, completion_tokens, total_tokens,
		     api_key_id, organization_id, team_id, estimated_cost_usd, execution_id, source,
		     created_at, settled_at)
		  VALUES ('repairtool', 'gpt-5', 'openai', 10, 5, 15,
		     'aaaaaaaa-7777-4000-8000-000000000001', 1, 0, 1.25, $1, 'proxy', $2, $2)`, exec, when))
	h.Exec(t, `ALTER TABLE token_usage ENABLE TRIGGER trg_token_usage_settled_rollup_fold`)

	ctx := context.Background()
	opts := Options{
		Schema: migrationtest.SchemaName,
		From:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
		To:     time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
	}

	dry, err := Run(ctx, h.DB, opts)
	require.NoError(t, err)
	require.Len(t, dry.Before, 2, "the 5-minute and the daily bucket are both short")
	require.Equal(t, int64(0), dry.Repaired)
	require.Equal(t, int64(0), h.QueryInt(t,
		`SELECT count(*) FROM token_usage_5min WHERE user_id = 'repairtool'`),
		"a dry run must write nothing")
	var out bytes.Buffer
	Print(&out, opts, dry)
	require.Contains(t, out.String(), "DRY RUN")
	require.Contains(t, out.String(), "missing_cost=1.25")

	opts.Apply = true
	applied, err := Run(ctx, h.DB, opts)
	require.NoError(t, err)
	require.Equal(t, int64(2), applied.Repaired)
	require.Empty(t, applied.Remaining, "the re-read after the repair must find nothing")
	require.Equal(t, int64(1250000), h.QueryInt(t,
		`SELECT (estimated_cost_usd * 1000000)::bigint FROM token_usage_5min WHERE user_id = 'repairtool'`))

	again, err := Run(ctx, h.DB, opts)
	require.NoError(t, err)
	require.Equal(t, int64(0), again.Repaired, "the verb is idempotent: a second pass computes zero")
	require.Empty(t, again.Before)
	out.Reset()
	Print(&out, opts, applied)
	require.True(t, strings.Contains(out.String(), "touched 2 bucket(s)"), out.String())
}
