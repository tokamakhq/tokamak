package migrationtest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBaseline_FreshInstallWithoutCustomParameterGrants(t *testing.T) {
	h := New(t)
	ctx := context.Background()
	_, err := h.Conn.ExecContext(ctx, `CREATE ROLE baseline_unprivileged_owner NOLOGIN`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := h.Conn.ExecContext(ctx, `RESET ROLE`)
		require.NoError(t, err)
		_, err = h.Conn.ExecContext(ctx, `DROP SCHEMA `+SchemaName+` CASCADE`)
		require.NoError(t, err)
		_, err = h.Conn.ExecContext(ctx, `DROP ROLE baseline_unprivileged_owner`)
		require.NoError(t, err)
	})
	for _, statement := range []string{
		`ALTER SCHEMA ` + SchemaName + ` OWNER TO baseline_unprivileged_owner`,
		`ALTER TABLE ` + SchemaName + `.schema_migrations OWNER TO baseline_unprivileged_owner`,
		`SET ROLE baseline_unprivileged_owner`,
	} {
		_, err := h.Conn.ExecContext(ctx, statement)
		require.NoError(t, err)
	}

	h.MigrateTo(t, baselineVersion)
	tx, err := h.Conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx, `SET LOCAL tokamak.usage_rollup_write = 'off'`)
	require.NoError(t, err)
	var inserted int
	require.NoError(t, tx.QueryRowContext(ctx,
		`SELECT `+SchemaName+`.record_usage_batch('[]'::jsonb)`).Scan(&inserted))
	require.Zero(t, inserted)

	var setting, receipt string
	require.NoError(t, tx.QueryRowContext(ctx, `
		SELECT current_setting('tokamak.usage_rollup_write'),
		       current_setting('tokamak.usage_inserted_execution_ids')`).Scan(&setting, &receipt))
	require.Equal(t, "off", setting)
	require.Equal(t, "[]", receipt)

	var hasMergeAttribute bool
	require.NoError(t, tx.QueryRowContext(ctx, `
		SELECT COALESCE('tokamak.usage_maintenance=on' = ANY(proconfig), false)
		FROM pg_proc WHERE oid = $1::regprocedure`,
		SchemaName+`.merge_legacy_user_usage(text,text)`).Scan(&hasMergeAttribute))
	require.False(t, hasMergeAttribute, "a restricted migration role must leave billing activation gated")
}

// 000001_baseline is the squash of the former 000001..000158 chain. These tests
// pin what a fresh install must look like; the behaviour of the individual
// guards (billing state machine, outbox, sealed rows, budgets, capture,
// guardrails, member disable) is covered by the suites that run against it.

func TestBaseline_FreshInstall(t *testing.T) {
	h := New(t)
	require.EqualValues(t, 0, h.Version(t))
	h.MigrateTo(t, baselineVersion)
	require.EqualValues(t, baselineVersion, h.Version(t))
	// Idempotent: a second Up is a no-change, not an error or a re-apply.
	h.MigrateTo(t, baselineVersion)
	require.EqualValues(t, baselineVersion, h.Version(t))

	// 111 tables + the migrate driver's own schema_migrations (partitions excluded).
	require.EqualValues(t, 112, h.QueryInt(t, `
		SELECT count(*) FROM pg_class c
		 WHERE c.relnamespace = $1::regnamespace AND c.relkind IN ('r','p') AND NOT c.relispartition`, SchemaName),
		"table count of the baseline schema")

	for _, table := range []string{
		"organizations", "organization_members", "teams", "team_kinds", "providers", "provider_models",
		"token_usage", "token_usage_5min", "token_usage_daily", "billing_attempts",
		"billing_charge_outbox", "billing_settlement_resolutions", "usage_limit_policies",
		"guardrail_policies", "capture_records", "environment_reports",
	} {
		require.True(t, h.HasTable(t, table), "table %s must exist on a fresh install", table)
	}
}

func TestBaseline_SeedData(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	// Billing-attempt edge table the state machine reads.
	require.EqualValues(t, 14, h.QueryInt(t, `SELECT count(*) FROM billing_attempt_transitions`))
	// Singleton reconcile watermark.
	require.EqualValues(t, 1, h.QueryInt(t, `SELECT count(*) FROM billing_reconcile_watermark`))
	// Platform team kinds.
	require.Equal(t, "department,sub_department,team",
		h.QueryStr(t, `SELECT string_agg(key, ',' ORDER BY sort_order) FROM team_kinds WHERE organization_id IS NULL`))
	// The in-house tokamak-1-preview provider/model with its editable rate.
	require.EqualValues(t, 1, h.QueryInt(t, `
		SELECT count(*) FROM provider_models pm JOIN providers p ON p.id = pm.provider_id
		 WHERE p.public_id = 'prov_tokamakinhouse' AND NOT p.active
		   AND pm.model_public_id = 'tokamak-1-preview' AND pm.active
		   AND pm.pricing->'lines'->0->>'unit' = 'per_1k_prompt_tokens'
		   AND (pm.pricing->'lines'->0->>'amount_micro_usd')::int = 250
		   AND (pm.pricing->'lines'->1->>'amount_micro_usd')::int = 1250`))
	// Serial sequences continue after the explicit seed ids.
	h.Exec(t, `INSERT INTO providers (public_id, display_name, kind) VALUES ('prov_after_seed', 'After', 'custom')`)
	require.EqualValues(t, 2, h.QueryInt(t, `SELECT id FROM providers WHERE public_id = 'prov_after_seed'`))
}

func TestBaseline_TokenUsagePartitioning(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	require.Equal(t, "p", h.QueryStr(t, `SELECT relkind::text FROM pg_class WHERE oid = 'token_usage'::regclass`))
	require.EqualValues(t, 1, h.QueryInt(t, `
		SELECT count(*) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		 WHERE i.inhparent = 'token_usage'::regclass AND pg_get_expr(c.relpartbound, c.oid) = 'DEFAULT'`),
		"exactly one DEFAULT partition")
	// The current and the next UTC month, so the online sweep has somewhere to extend from.
	require.EqualValues(t, 2, h.QueryInt(t, `
		SELECT count(*) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		 WHERE i.inhparent = 'token_usage'::regclass AND c.relname ~ '^token_usage_y[0-9]{4}m[0-9]{2}$'`))
	require.EqualValues(t, 1, h.QueryInt(t, `
		SELECT count(*) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		 WHERE i.inhparent = 'token_usage'::regclass
		   AND c.relname = 'token_usage_y' || to_char(date_trunc('month', now() AT TIME ZONE 'UTC'), 'YYYY"m"MM')`),
		"the current UTC month's partition")

	// Source-scoped dedup guards survive; the cross-funnel index must not exist.
	for _, name := range []string{"uq_token_usage_execution_id", "uq_token_usage_otlp_request_id", "uq_token_usage_proxy_request_id"} {
		require.True(t, h.HasIndex(t, name), "%s must exist", name)
	}
	require.False(t, h.HasIndex(t, "idx_token_usage_request_id"))

	// The maintenance function can extend the set without a conversion.
	h.Exec(t, `SELECT ensure_usage_partition(date_trunc('month', now() AT TIME ZONE 'UTC') + interval '5 months')`)
	require.EqualValues(t, 3, h.QueryInt(t, `
		SELECT count(*) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		 WHERE i.inhparent = 'token_usage'::regclass AND c.relname ~ '^token_usage_y[0-9]{4}m[0-9]{2}$'`))
}

// The objects the removed PM/chat/wiki surface left behind (old migration
// 000158) and the pgvector extension (old 000001/000141) must not exist.
func TestBaseline_RemovedObjectsAreAbsent(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)

	for _, table := range []string{"exposed_models", "exposed_model_targets", "login_oauth_states"} {
		require.False(t, h.HasTable(t, table), "%s must not exist", table)
	}
	require.EqualValues(t, 0, h.QueryInt(t, `
		SELECT count(*) FROM pg_class WHERE relnamespace = $1::regnamespace AND relname LIKE 'archived\_0000%'`, SchemaName),
		"archived_0000* snapshot tables must not exist")
	require.EqualValues(t, 0, h.QueryInt(t, `
		SELECT count(*) FROM pg_proc WHERE pronamespace = $1::regnamespace AND proname LIKE 'tiptap%'`, SchemaName),
		"tiptap_* functions must not exist")
	require.EqualValues(t, 0, h.QueryInt(t, `
		SELECT count(*) FROM pg_type WHERE typnamespace = $1::regnamespace AND typname IN ('connector_type','relation_kind')`, SchemaName),
		"connector_type / relation_kind enums must not exist")
	// The member trigger 158 kept must still be there.
	require.True(t, h.QueryInt(t, `
		SELECT count(*) FROM pg_proc WHERE pronamespace = $1::regnamespace AND proname = 'trust_plane_bump_org'`, SchemaName) == 1)
	// pgvector is unused: nothing in the schema may need it.
	require.EqualValues(t, 0, h.QueryInt(t, `
		SELECT count(*) FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid
		 WHERE a.attrelid IN (SELECT oid FROM pg_class WHERE relnamespace = $1::regnamespace)
		   AND t.typname IN ('vector','halfvec','sparsevec') AND NOT a.attisdropped`, SchemaName))
	require.EqualValues(t, 0, h.QueryInt(t, `SELECT count(*) FROM pg_extension WHERE extname = 'vector'`))
}

func TestBaseline_DownRemovesEverythingAndUpRestores(t *testing.T) {
	h := New(t)
	h.MigrateTo(t, baselineVersion)
	first := h.SchemaSnapshot(t)
	require.NotEmpty(t, first)

	h.MigrateDown(t)
	require.EqualValues(t, 0, h.Version(t))
	require.EqualValues(t, 0, h.QueryInt(t, `
		SELECT count(*) FROM pg_class
		 WHERE relnamespace = $1::regnamespace AND relname <> 'schema_migrations' AND relkind IN ('r','p','v','m','S','f')`, SchemaName),
		"no relation may survive the baseline down")
	require.EqualValues(t, 0, h.QueryInt(t, `SELECT count(*) FROM pg_proc WHERE pronamespace = $1::regnamespace`, SchemaName))
	require.EqualValues(t, 0, h.QueryInt(t, `
		SELECT count(*) FROM pg_type WHERE typnamespace = $1::regnamespace AND typtype IN ('e','d','r')`, SchemaName))

	h.MigrateTo(t, baselineVersion)
	require.Equal(t, first, h.SchemaSnapshot(t), "down then up must converge on the same schema")
}
