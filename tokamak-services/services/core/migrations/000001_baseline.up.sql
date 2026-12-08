-- 000001_baseline: the one-time squash of the former 000001..000158 chain.
--
-- A fresh install applies this file and nothing else. The resulting schema is
-- functionally identical to what the 158 historical migrations produced, and
-- it was generated and verified that way: a normalised schema-only pg_dump of
-- a database built from this file is byte-identical to one built from the old
-- chain, as are every pg_get_functiondef and the seeded row counts.
--
-- What it deliberately does NOT carry over:
--   * CREATE EXTENSION vector. pgvector was installed by 000001 for the removed
--     pm_knowledge_* / pm_memory_* embedding columns; no remaining column,
--     function or index uses it, so a plain Postgres image is enough.
--   * The seven archived_000083_* / archived_000085_* tables (conversation,
--     document and response snapshots left by the removed chat surface). Nothing
--     reads or writes them.
--   * The conditional runtime-role GRANT loops that 000095, 000096, 000108,
--     000109, 000143, 000145, 000146 and 000150 each ran for their own tables
--     ("copy the explicit token_usage writers onto the new table"). They are
--     no-ops on a fresh schema, where no role holds an explicit token_usage
--     grant yet. A deployment that splits the migration role from the runtime
--     role grants the runtime role its table privileges itself; a future
--     migration that adds tables to such a deployment must carry that loop.
--   * Statically named monthly token_usage partitions. They are created below
--     for the current and the next UTC month, exactly as 000071 did, so the
--     online sweep (ensure_usage_partition) has a partition to extend from.
--
-- Roles and ownership: nothing here names a role. The usage-maintenance
-- boundary is still installed by an operator through
-- install_usage_maintenance_boundary(owner, runtime), as before.
--
-- Everything runs in the single transaction golang-migrate wraps a file in, so
-- there is no CONCURRENTLY anywhere.

SET LOCAL check_function_bodies = false;
SET LOCAL TIME ZONE 'UTC';

--
-- Name: access_policies_target_in_tenant(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.access_policies_target_in_tenant() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.scope_kind = 'org' AND NEW.target_org_id IS DISTINCT FROM NEW.organization_id THEN
    RAISE EXCEPTION 'access_policies: org target (%) must be the owning organization (%)',
      NEW.target_org_id, NEW.organization_id;
  END IF;
  IF NEW.scope_kind = 'team' THEN
    PERFORM 1 FROM {{SCHEMA}}.teams t
     WHERE t.id = NEW.target_team_id AND t.organization_id = NEW.organization_id;
    IF NOT FOUND THEN
      RAISE EXCEPTION 'access_policies: team % does not belong to organization %',
        NEW.target_team_id, NEW.organization_id;
    END IF;
  END IF;
  IF NEW.scope_kind = 'user' THEN
    PERFORM 1 FROM {{SCHEMA}}.organization_members m
     WHERE m.user_id = NEW.target_user_id AND m.organization_id = NEW.organization_id;
    IF NOT FOUND THEN
      RAISE EXCEPTION 'access_policies: user % is not a member of organization %',
        NEW.target_user_id, NEW.organization_id;
    END IF;
  END IF;
  RETURN NEW;
END;
$$;

--
-- Name: backfill_token_usage_team_attribution(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.backfill_token_usage_team_attribution() RETURNS bigint
    LANGUAGE plpgsql
    SET "TimeZone" TO 'UTC'
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $_$
DECLARE
    attributed  bigint := 0;
    moved_5min  bigint := 0;
    moved_daily bigint := 0;
    collided    bigint := 0;
    previous_maintenance text := current_setting('tokamak.usage_maintenance', true);
    previous_rollup_write text := current_setting('tokamak.usage_rollup_write', true);
BEGIN
    -- Managed PostgreSQL may reject custom settings in a function declaration.
    -- Set them locally and restore them on success. An error rolls back the
    -- statement (or its subtransaction), including these local settings.
    PERFORM set_config('tokamak.usage_maintenance', 'on', true);
    PERFORM set_config('tokamak.usage_rollup_write', 'on', true);
    IF NOT {{SCHEMA}}.usage_maintenance_declared() THEN
        RAISE EXCEPTION
            'backfill_token_usage_team_attribution: this rewrites the owning team of '
            'existing usage rows, which only the usage-maintenance owner may do. Run it '
            'as that role (see install_usage_maintenance_boundary, migration 000080).'
            USING ERRCODE = '42501';
    END IF;

    -- The rule, once, shared by every statement below: the user's
    -- lowest-numbered live team in a given organization. Joined through users
    -- (R10) so an orphan roster row from an old dump attributes nothing, and
    -- archived teams are excluded because every core read filters them out —
    -- attributing spend to a team that renders nowhere is worse than leaving it
    -- unattributed.
    DROP TABLE IF EXISTS _first_team;
    CREATE TEMP TABLE _first_team ON COMMIT DROP AS
    SELECT m.user_id, t.organization_id, min(t.id) AS team_id
      FROM {{SCHEMA}}.team_members m
      JOIN {{SCHEMA}}.teams t ON t.id = m.team_id
      JOIN {{SCHEMA}}.users u ON u.id = m.user_id
     WHERE t.archived_at IS NULL
       AND u.deleted_at IS NULL
       AND t.organization_id IS NOT NULL
     GROUP BY m.user_id, t.organization_id;
    CREATE UNIQUE INDEX ON _first_team (user_id, organization_id);
    ANALYZE _first_team;

    -- 2a. The facts, and the replay registry that mirrors them.
    --
    -- guard_usage_identity records a payload per event on INSERT and compares a
    -- replay against it; team_id is inside that payload. Leaving the registry
    -- behind would make a later replay of a backfilled event look like the same
    -- identity carrying different evidence, and it would be REFUSED. So the
    -- registry is patched in the same statement, off the rows actually changed.
    --
    -- The regex guard skips the non-numeric user_ids legacy auth identities left
    -- behind, exactly as 000045 does. The 18-digit bound is inherited from it
    -- and is deliberately short of bigint's 19: a sequence-generated users.id
    -- reaching 10^18 is not a state this schema can arrive at, and widening the
    -- bound would only admit strings that cannot be an id anyway.
    WITH changed AS (
        UPDATE {{SCHEMA}}.token_usage tu
           SET team_id = ft.team_id
          FROM _first_team ft
         WHERE tu.team_id IS NULL
           AND tu.organization_id IS NOT NULL
           AND tu.organization_id = ft.organization_id
           AND tu.user_id ~ '^[0-9]{1,18}$'
           AND tu.user_id::bigint = ft.user_id
        RETURNING tu.id, tu.team_id, tu.execution_id, tu.request_id, tu.source, tu.user_id
    ), patched AS (
        UPDATE {{SCHEMA}}.usage_event_identities r
           SET payload = jsonb_set(r.payload, '{team_id}', to_jsonb(c.team_id))
          FROM changed c
         WHERE r.payload IS NOT NULL
           AND r.payload ? 'team_id'
           AND r.identity = CASE
                 WHEN c.execution_id IS NOT NULL THEN 'execution:' || c.execution_id::text
                 ELSE COALESCE(c.source, '') || ':' || c.user_id || ':' || c.request_id
               END
        RETURNING 1
    )
    SELECT count(*) INTO attributed FROM changed;

    -- 2b. The aggregates, moved rather than recomputed.
    --
    -- A bucket that already has a twin under the destination team is left alone
    -- and counted: merging two buckets means adding their totals, which is a
    -- FOLD — a deliberate operation with a conservation check — and not
    -- something a backfill should perform silently. It can only arise where
    -- post-cutover traffic has already landed in the same period under the same
    -- key, so it is expected to be zero when this runs before the cutover.
    UPDATE {{SCHEMA}}.token_usage_5min r
       SET team_id = ft.team_id, updated_at = now()
      FROM _first_team ft
     WHERE r.team_id = 0
       AND r.organization_id = ft.organization_id
       AND r.user_id ~ '^[0-9]{1,18}$'
       AND r.user_id::bigint = ft.user_id
       AND NOT EXISTS (
           SELECT 1 FROM {{SCHEMA}}.token_usage_5min x
            WHERE x.bucket_time = r.bucket_time AND x.user_id = r.user_id
              AND x.project_id = r.project_id AND x.model = r.model
              AND x.provider = r.provider AND x.organization_id = r.organization_id
              AND x.api_key_id = r.api_key_id AND x.team_id = ft.team_id);
    GET DIAGNOSTICS moved_5min = ROW_COUNT;

    UPDATE {{SCHEMA}}.token_usage_daily r
       SET team_id = ft.team_id, updated_at = now()
      FROM _first_team ft
     WHERE r.team_id = 0
       AND r.organization_id = ft.organization_id
       AND r.user_id ~ '^[0-9]{1,18}$'
       AND r.user_id::bigint = ft.user_id
       AND NOT EXISTS (
           SELECT 1 FROM {{SCHEMA}}.token_usage_daily x
            WHERE x.usage_date = r.usage_date AND x.user_id = r.user_id
              AND x.project_id = r.project_id AND x.model = r.model
              AND x.provider = r.provider AND x.organization_id = r.organization_id
              AND x.api_key_id = r.api_key_id AND x.team_id = ft.team_id);
    GET DIAGNOSTICS moved_daily = ROW_COUNT;

    -- Whatever is still sitting at team_id = 0 with a derivable team is a
    -- collision, by elimination: the UPDATE above moved everything else. BOTH
    -- rollups are counted — the day is the coarser key, so a daily bucket can
    -- collide while none of its five-minute buckets do, and reporting only the
    -- five-minute side would let an operator read "no collisions" over one.
    SELECT (SELECT count(*)
              FROM {{SCHEMA}}.token_usage_5min r
              JOIN _first_team ft
                ON ft.organization_id = r.organization_id
               AND r.user_id ~ '^[0-9]{1,18}$'
               AND r.user_id::bigint = ft.user_id
             WHERE r.team_id = 0)
         + (SELECT count(*)
              FROM {{SCHEMA}}.token_usage_daily r
              JOIN _first_team ft
                ON ft.organization_id = r.organization_id
               AND r.user_id ~ '^[0-9]{1,18}$'
               AND r.user_id::bigint = ft.user_id
             WHERE r.team_id = 0)
      INTO collided;
    IF collided > 0 THEN
        RAISE NOTICE
            '000106: % rollup bucket(s), across both tables, already have a same-key '
            'bucket under the destination team and were left unattributed; folding them '
            'together is a deliberate operation, not a backfill.', collided;
    END IF;

    RAISE NOTICE
        '000106: attributed % usage row(s); moved % five-minute and % daily bucket(s).',
        attributed, moved_5min, moved_daily;
    PERFORM set_config('tokamak.usage_rollup_write', COALESCE(previous_rollup_write, ''), true);
    PERFORM set_config('tokamak.usage_maintenance', COALESCE(previous_maintenance, ''), true);
    RETURN attributed;
END;
$_$;

--
-- Name: FUNCTION backfill_token_usage_team_attribution(); Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON FUNCTION {{SCHEMA}}.backfill_token_usage_team_attribution() IS 'Fills token_usage.team_id for historical rows from today''s rosters (the owner''s lowest-numbered live team in the row''s organization) and re-keys the matching rollup buckets in place. Idempotent; only ever fills a NULL. Requires the usage-maintenance owner.';

--
-- Name: billing_attempt_providers_parent_guard(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.billing_attempt_providers_parent_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    parent_state text;
BEGIN
    SELECT state INTO parent_state
      FROM {{SCHEMA}}.billing_attempts
     WHERE execution_id = NEW.execution_id;

    IF parent_state IS NULL THEN
        -- The foreign key would refuse this too; naming it here means the error
        -- says "the attempt is gone" rather than a constraint name.
        RAISE EXCEPTION
            'billing_attempt_providers %: no attempt row, so there is no admission a provider call could rest on',
            NEW.execution_id;
    END IF;

    IF parent_state NOT IN ('ADMITTED', 'DISPATCHING', 'PROVIDER_ACCEPTED') THEN
        RAISE EXCEPTION
            'billing_attempt_providers %: attempt is %, which admits no provider child — a child records a provider call, and one appended here is an interaction the settlement either never accounts for or has already closed (AT-13, AT-15, AT-I1)',
            NEW.execution_id, parent_state;
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: billing_attempts_birth_guard(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.billing_attempts_birth_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.state NOT IN ('CREATED', 'LIMIT_RESERVED') THEN
        RAISE EXCEPTION
            'billing_attempts %: an attempt is born CREATED or LIMIT_RESERVED, not % (AT-6)',
            NEW.execution_id, NEW.state;
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: billing_attempts_claim_guard(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.billing_attempts_claim_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.compensation_claimed_at IS NOT NULL AND NEW.compensation_claimed_at IS NULL THEN
        RAISE EXCEPTION
            'billing_attempts %: a compensation claim may not be cleared — the hold may already have been released, so re-opening the attempt for dispatch would send a request to a provider with nothing reserved behind it',
            OLD.execution_id;
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: billing_attempts_guard(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.billing_attempts_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- AT-I1: terminal means terminal. A repair command that "just fixes" a
    -- settled row is rewriting financial history.
    IF OLD.state IN ('SETTLED', 'CANCELLED') THEN
        RAISE EXCEPTION
            'billing_attempts %: state % is terminal and immutable (AT-I1)',
            OLD.execution_id, OLD.state;
    END IF;

    -- AT-I8: immutable identity, admission and policy fields.
    IF NEW.execution_id IS DISTINCT FROM OLD.execution_id
        OR NEW.charge_event_id IS DISTINCT FROM OLD.charge_event_id
        OR NEW.billing_subject_id IS DISTINCT FROM OLD.billing_subject_id
        OR NEW.credential_id IS DISTINCT FROM OLD.credential_id
        OR NEW.admission_kind IS DISTINCT FROM OLD.admission_kind
        OR NEW.billing_mode IS DISTINCT FROM OLD.billing_mode
        OR NEW.activation_epoch IS DISTINCT FROM OLD.activation_epoch
        OR NEW.settlement_policy_version IS DISTINCT FROM OLD.settlement_policy_version
        OR NEW.route_producer IS DISTINCT FROM OLD.route_producer
        OR NEW.created_at IS DISTINCT FROM OLD.created_at
    THEN
        RAISE EXCEPTION
            'billing_attempts %: attempted to modify an immutable field (AT-I8)',
            OLD.execution_id;
    END IF;

    -- authorized_amount is frozen at admission (AT-12), which means it may be
    -- written ONCE, on the transition out of a pre-admission state, and never
    -- again. Treating it as immutable from insert would forbid the S4 write
    -- itself; treating it as mutable would let a later worker raise the
    -- ceiling a settlement is validated against.
    IF OLD.authorized_amount IS NOT NULL
        AND NEW.authorized_amount IS DISTINCT FROM OLD.authorized_amount
    THEN
        RAISE EXCEPTION
            'billing_attempts %: authorized_amount is frozen at admission (AT-12, AT-I8)',
            OLD.execution_id;
    END IF;

    -- AT-23: the fence is monotone. A token that went backwards would make a
    -- superseded finalizer current again, which is the precise failure the
    -- fence exists to prevent.
    IF NEW.settlement_fence_token < OLD.settlement_fence_token THEN
        RAISE EXCEPTION
            'billing_attempts %: settlement_fence_token must be monotone (% -> %) (AT-23)',
            OLD.execution_id, OLD.settlement_fence_token, NEW.settlement_fence_token;
    END IF;

    -- The edge set. A self-update (state unchanged) is how the fence claim and
    -- the reaper's backoff bookkeeping write, so it is always allowed.
    IF NEW.state IS DISTINCT FROM OLD.state THEN
        IF NOT EXISTS (
            SELECT 1 FROM {{SCHEMA}}.billing_attempt_transitions t
            WHERE t.from_state = OLD.state AND t.to_state = NEW.state
        ) THEN
            RAISE EXCEPTION
                'billing_attempts %: illegal transition % -> % (ADR-0002 §2)',
                OLD.execution_id, OLD.state, NEW.state;
        END IF;
        NEW.state_changed_at := now();
    END IF;

    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

--
-- Name: billing_charge_outbox_delivery_clock(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.billing_charge_outbox_delivery_clock() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.dispatched_at IS NOT NULL THEN
        NEW.dispatched_at := clock_timestamp();
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: billing_charge_outbox_envelope_immutable(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.billing_charge_outbox_envelope_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.envelope IS DISTINCT FROM OLD.envelope
       OR NEW.resolution IS DISTINCT FROM OLD.resolution
       OR NEW.charge_event_id IS DISTINCT FROM OLD.charge_event_id
       OR NEW.fence_token IS DISTINCT FROM OLD.fence_token
       OR NEW.execution_id IS DISTINCT FROM OLD.execution_id
       OR NEW.billing_subject_id IS DISTINCT FROM OLD.billing_subject_id THEN
        RAISE EXCEPTION
            'billing_charge_outbox %: the resolution envelope is immutable; every delivery, '
            'redrive and replay sends the stored bytes (ADR-0002 AT-19a/AT-19b/AT-I11a)',
            OLD.execution_id;
    END IF;
    -- Delivery is terminal AND ITS TIMESTAMP IS IMMUTABLE. Un-delivering would send
    -- a second CAPTURE for one settlement, which ADR-0001 answers with the §11
    -- row-14 platform-loss page rather than an idempotent no-op if the first one had
    -- already been compensated.
    --
    -- CHANGING the instant is the subtler half, and without this guard the retention
    -- rule below was decorative: `dispatched_at` is what the DELETE trigger measures
    -- the 30-day replay window from, so anything able to UPDATE this table could
    -- backdate it and immediately destroy the evidence a disaster replay is
    -- reconstructed from. The timestamp is the record of an event that happened once.
    IF OLD.dispatched_at IS NOT NULL AND NEW.dispatched_at IS DISTINCT FROM OLD.dispatched_at THEN
        RAISE EXCEPTION
            'billing_charge_outbox %: delivery happened once, at %; its timestamp is the '
            'record of that event and is immutable (it is what the AZ-11 retention window '
            'is measured from)',
            OLD.execution_id, OLD.dispatched_at;
    END IF;
    -- AND THE FIRST VALUE COMES FROM THE DATABASE CLOCK, not from the caller.
    --
    -- Immutability alone protected the timestamp only AFTER it existed, which left the
    -- retention window walkable in one step: mark a fresh envelope delivered
    -- thirty-one days ago and delete it immediately. The instant this trigger writes
    -- is the instant the row became delivered, by definition, and nothing upstream can
    -- propose a different one.
    IF OLD.dispatched_at IS NULL AND NEW.dispatched_at IS NOT NULL THEN
        -- clock_timestamp(), not now(): now() is the TRANSACTION's start instant, so a
        -- long-running transaction would record a delivery minutes before it happened
        -- and shorten the retention window by that much.
        NEW.dispatched_at := clock_timestamp();
    END IF;
    -- The claim fence is monotone, for the same reason the attempt's settlement
    -- fence is: a generation that went backwards would let a stale worker's
    -- release match again.
    IF NEW.claim_generation < OLD.claim_generation THEN
        RAISE EXCEPTION
            'billing_charge_outbox %: claim_generation must be monotone (% -> %)',
            OLD.execution_id, OLD.claim_generation, NEW.claim_generation;
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: billing_charge_outbox_no_unresolved_delete(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.billing_charge_outbox_no_unresolved_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.dispatched_at IS NULL THEN
        RAISE EXCEPTION
            'billing_charge_outbox %: this resolution envelope has never been delivered, so '
            'deleting it discards the only message that will tell billing about a settled '
            'attempt and leaves the customer''s hold standing forever. Redrive it or resolve '
            'it; do not delete it.',
            OLD.execution_id;
    END IF;
    -- AND NOT UNTIL THE REPLAY WINDOW HAS PASSED. The table comment states the
    -- retention rule; stating it is not enforcing it, and a cleanup job that deleted
    -- a delivered envelope the same day would destroy the evidence ADR-0001 AZ-11's
    -- disaster replay is reconstructed from — the one procedure that exists for the
    -- case where the two sides have to be re-derived from scratch.
    --
    -- 30 days is AZ-18's replay horizon: past it billing refuses an operation as
    -- `outside_replay_horizon`, so an envelope older than that could not be replayed
    -- even if it were kept.
    IF OLD.dispatched_at > now() - interval '30 days' THEN
        RAISE EXCEPTION
            'billing_charge_outbox %: delivered at %, which is inside the 30-day replay '
            'window (ADR-0001 AZ-11/AZ-18). Deleting it now would destroy the evidence a '
            'disaster replay is reconstructed from.',
            OLD.execution_id, OLD.dispatched_at;
    END IF;
    RETURN OLD;
END;
$$;

--
-- Name: billing_overage_breaker_guard(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.billing_overage_breaker_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.tripped_at IS DISTINCT FROM OLD.tripped_at THEN
        RAISE EXCEPTION
            'billing_overage_breakers.tripped_at is write-once (AZ-29): the first overage on a '
            'triple is when the mispricing started, and overwriting it destroys the only record '
            'of how long the route has been wrong (was %, tried %)',
            OLD.tripped_at, NEW.tripped_at;
    END IF;
    -- A cleared breaker may only be re-armed BY A NEW OVERAGE, and the overage
    -- counter is the discriminator.
    --
    -- The rule being enforced: clearing cleared_at re-arms the breaker, so it must
    -- not be possible to do that by hand — an operator who changed their mind
    -- should record a new overage or leave the row alone, not silently reinstate a
    -- refusal nobody observed a cause for. But a genuine re-trip DOES need to clear
    -- it, because a new overage after a review means the review's conclusion was
    -- wrong or the mispricing came back.
    --
    -- The two are distinguishable because a re-trip is the UPSERT, and the UPSERT
    -- always increments overages in the same statement. A bare
    -- `SET cleared_at = NULL` does not.
    IF OLD.cleared_at IS NOT NULL AND NEW.cleared_at IS NULL
       AND NEW.overages <= OLD.overages THEN
        RAISE EXCEPTION
            'billing_overage_breakers: a cleared breaker cannot be un-cleared by hand; only a '
            'new overage (which increments overages in the same statement) re-arms it, and the '
            'row keeps its review provenance';
    END IF;
    NEW.updated_at := NOW();
    RETURN NEW;
END;
$$;

--
-- Name: billing_resolution_needs_sealed_usage(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.billing_resolution_needs_sealed_usage() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    sealed_rows integer;
BEGIN
    SELECT count(*) INTO sealed_rows
      FROM {{SCHEMA}}.token_usage u
     WHERE u.execution_id = NEW.execution_id
       AND u.settled_at IS NOT NULL;
    IF sealed_rows <> 1 THEN
        RAISE EXCEPTION
            'billing_settlement_resolutions %: a settlement commits with EXACTLY one '
            'sealed token_usage row (AT-17, AT-30) and this one has %; an unsealed row is '
            'a customer-facing charge anything can still rewrite, and reconciliation runs '
            'forward from a watermark so it would never be re-examined',
            NEW.execution_id, sealed_rows;
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: billing_settlement_facts_no_delete(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.billing_settlement_facts_no_delete() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION
        'settlement facts are financial history and are not deletable (%): reconciliation '
        'runs forward from a watermark, so a row removed after it was proved consistent is '
        'never re-examined and every later pass stays green over the gap',
        TG_TABLE_NAME;
END;
$$;

--
-- Name: billing_settlement_repairs_append_only(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.billing_settlement_repairs_append_only() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION
        'billing_settlement_repairs: the repair log is append-only (ADR-0003 LG-I5''s reasoning '
        'applied to the audit trail: a log the operator can edit is not a log)';
END;
$$;

--
-- Name: billing_settlement_resolutions_immutable(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.billing_settlement_resolutions_immutable() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION
        'billing_settlement_resolutions %: a settlement resolution is immutable; a correction is a new linked effect (AT-38)',
        OLD.execution_id;
END;
$$;

--
-- Name: billing_subject_versions_monotone(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.billing_subject_versions_monotone() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.version <= OLD.version THEN
        RAISE EXCEPTION
            'billing_subject_versions %: subject_version must strictly increase (% -> %) (A0 BS-11a)',
            OLD.billing_subject_id, OLD.version, NEW.version;
    END IF;
    IF NEW.billing_subject_id IS DISTINCT FROM OLD.billing_subject_id THEN
        RAISE EXCEPTION
            'billing_subject_versions: billing_subject_id is immutable (A0 BS-13: aliases resolve, they never rekey)';
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

--
-- Name: bound_usage_workload_label(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.bound_usage_workload_label() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE day date; BEGIN
 IF NEW.organization_id IS NULL OR NEW.workload_class IS NULL THEN RETURN NEW; END IF;
 day := (NEW.created_at AT TIME ZONE 'UTC')::date;
 PERFORM pg_advisory_xact_lock(hashtextextended('workload-label:' || NEW.organization_id::text || ':' || day::text, 0));
 IF EXISTS (SELECT 1 FROM {{SCHEMA}}.usage_workload_labels WHERE organization_id=NEW.organization_id AND usage_date=day AND label=NEW.workload_class) THEN RETURN NEW; END IF;
 IF (SELECT count(*) FROM {{SCHEMA}}.usage_workload_labels WHERE organization_id=NEW.organization_id AND usage_date=day) >= 200 THEN NEW.workload_class := 'other';
 ELSE INSERT INTO {{SCHEMA}}.usage_workload_labels VALUES (NEW.organization_id,day,NEW.workload_class) ON CONFLICT DO NOTHING; END IF;
 RETURN NEW;
END $$;

--
-- Name: correct_token_usage_rollups(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.correct_token_usage_rollups() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    SET "TimeZone" TO 'UTC'
    AS $$
DECLARE
    delta NUMERIC(24,12);
    bucket TIMESTAMP WITH TIME ZONE;
    touched INTEGER;
BEGIN
    -- The legacy-user merge moves rows AND their buckets in one transaction, so this
    -- trigger must not try to apply a delta to a bucket the merge is re-keying.
    IF {{SCHEMA}}.usage_maintenance_declared() THEN
        RETURN NEW;
    END IF;

    -- THE BUCKET-KEY CHECK COMES FIRST AND IS UNCONDITIONAL.
    --
    -- These columns decide WHICH aggregate row this usage landed in, and the writer
    -- has already added it there. Moving the row leaves the original bucket
    -- overstated and the new one understated, and no later pass would notice: the
    -- reconciler runs forward from a watermark, so a settled attempt is never
    -- re-examined.
    --
    -- team_id and api_key_id join the list in 000087. They were already part of the
    -- KEY (000068, 000079) and were missing from this guard, so a bare
    -- `UPDATE ... SET api_key_id = ...` re-keyed a row that both aggregates had
    -- already counted under its old key. The plan calls this half of B1 loose
    -- rather than broken — nothing in the system issues that update — and it is
    -- widened for consistency with the predicates below, which are broken.
    --
    -- The execution id is in the set for a different reason: it is the join between
    -- the metering half and the money half (A0 EX-3), so moving it re-attributes a
    -- charge to another generation.
    IF NEW.created_at IS DISTINCT FROM OLD.created_at
       OR NEW.user_id IS DISTINCT FROM OLD.user_id
       OR NEW.project_id IS DISTINCT FROM OLD.project_id
       OR NEW.model IS DISTINCT FROM OLD.model
       OR NEW.provider IS DISTINCT FROM OLD.provider
       OR NEW.organization_id IS DISTINCT FROM OLD.organization_id
       OR NEW.team_id IS DISTINCT FROM OLD.team_id
       OR NEW.api_key_id IS DISTINCT FROM OLD.api_key_id
       OR NEW.execution_id IS DISTINCT FROM OLD.execution_id THEN
        RAISE EXCEPTION
            'token_usage %: this row is already counted in a 5-minute and a daily rollup '
            'bucket keyed on (created_at, user, project, model, provider, org, team, '
            'api key), and those aggregates cannot be recomputed — so the row cannot be '
            'moved between buckets or re-attributed to another execution',
            NEW.id;
    END IF;

    delta := COALESCE(NEW.estimated_cost_usd, 0) - COALESCE(OLD.estimated_cost_usd, 0);
    IF delta = 0 THEN
        RETURN NEW;
    END IF;

    bucket := date_trunc('hour', NEW.created_at) +
              (floor(extract(minute from NEW.created_at) / 5) * interval '5 minutes');

    -- EXACTLY ONE ROW EACH, OR THE CORRECTION IS REFUSED.
    --
    -- Both statements are plain UPDATEs, and an UPDATE that matches nothing succeeds.
    -- Ignoring the count would let the base row's correction commit while an
    -- aggregate silently kept the old estimate — the exact drift this trigger exists
    -- to prevent, arriving through the trigger itself.
    --
    -- AND MATCHING TOO MANY IS THE SAME BUG WITH THE OPPOSITE SIGN, which is what
    -- 000087 fixes. With six columns in the predicate, two rows in one bucket-day
    -- differing only in api_key_id both matched: `touched = 2`, an exception, and a
    -- settle transaction that can never commit. The eight columns below are the
    -- aggregate's actual unique key.
    UPDATE {{SCHEMA}}.token_usage_5min
       SET estimated_cost_usd = estimated_cost_usd + delta,
           updated_at = NOW()
     WHERE bucket_time = bucket
       AND user_id = NEW.user_id
       AND project_id = COALESCE(NEW.project_id, '')
       AND model = NEW.model
       AND provider = NEW.provider
       AND organization_id = COALESCE(NEW.organization_id, 0)
       AND team_id = COALESCE(NEW.team_id, 0)
       AND api_key_id = COALESCE(NEW.api_key_id, '00000000-0000-0000-0000-000000000000');
    GET DIAGNOSTICS touched = ROW_COUNT;
    IF touched <> 1 THEN
        RAISE EXCEPTION
            'token_usage %: the 5-minute rollup bucket for this row is missing (% rows '
            'matched), so a cost correction cannot be applied without leaving the '
            'aggregate stale', NEW.id, touched;
    END IF;

    UPDATE {{SCHEMA}}.token_usage_daily
       SET estimated_cost_usd = estimated_cost_usd + delta,
           updated_at = NOW()
     WHERE usage_date = DATE(NEW.created_at)
       AND user_id = NEW.user_id
       AND project_id = COALESCE(NEW.project_id, '')
       AND model = NEW.model
       AND provider = NEW.provider
       AND organization_id = COALESCE(NEW.organization_id, 0)
       AND team_id = COALESCE(NEW.team_id, 0)
       AND api_key_id = COALESCE(NEW.api_key_id, '00000000-0000-0000-0000-000000000000');
    GET DIAGNOSTICS touched = ROW_COUNT;
    IF touched <> 1 THEN
        RAISE EXCEPTION
            'token_usage %: the daily rollup bucket for this row is missing (% rows '
            'matched), so a cost correction cannot be applied without leaving the '
            'aggregate stale', NEW.id, touched;
    END IF;

    RETURN NEW;
END;
$$;

--
-- Name: enqueue_budget_webhook(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.enqueue_budget_webhook() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.kind = 'budget.threshold' THEN
        INSERT INTO {{SCHEMA}}.notification_outbox (kind, organization_id, budget_event_id, payload)
        SELECT 'budget.threshold.webhook', NEW.organization_id, NEW.budget_event_id,
               jsonb_build_object('revision', endpoint.revision)
          FROM {{SCHEMA}}.notification_webhooks endpoint
          JOIN {{SCHEMA}}.budget_events event ON event.id = NEW.budget_event_id AND event.organization_id = endpoint.organization_id
         WHERE endpoint.organization_id = NEW.organization_id AND endpoint.enabled
        ON CONFLICT (budget_event_id) WHERE kind = 'budget.threshold.webhook' DO NOTHING;
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: ensure_usage_partition(timestamp with time zone); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.ensure_usage_partition(month_start timestamp with time zone) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    SET lock_timeout TO '5s'
    SET statement_timeout TO '60s'
    SET "TimeZone" TO 'UTC'
    AS $$
DECLARE
    from_date timestamptz := date_trunc('month', month_start, 'UTC');
    to_date timestamptz := from_date + interval '1 month';
    partition_name text := 'token_usage_y' || to_char(from_date, 'YYYY') || 'm' || to_char(from_date, 'MM');
    default_name text;
    has_facts boolean;
BEGIN
    IF month_start IS NULL THEN RAISE EXCEPTION 'month is required'; END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_partitioned_table WHERE partrelid = '{{SCHEMA}}.token_usage'::regclass) THEN RETURN; END IF;
    IF EXISTS (SELECT 1 FROM pg_inherits i JOIN pg_class c ON c.oid=i.inhrelid
        WHERE i.inhparent='{{SCHEMA}}.token_usage'::regclass AND c.relname=partition_name) THEN RETURN; END IF;
    -- ONLY avoids recursively locking the existing partitions. NOWAIT cannot
    -- queue a DDL lock behind live traffic and hold up later queries.
    LOCK TABLE ONLY {{SCHEMA}}.token_usage IN SHARE UPDATE EXCLUSIVE MODE NOWAIT;
    IF EXISTS (SELECT 1 FROM pg_inherits i JOIN pg_class c ON c.oid=i.inhrelid
        WHERE i.inhparent='{{SCHEMA}}.token_usage'::regclass AND c.relname=partition_name) THEN RETURN; END IF;
    SELECT c.relname INTO default_name FROM pg_inherits i JOIN pg_class c ON c.oid=i.inhrelid
        WHERE i.inhparent='{{SCHEMA}}.token_usage'::regclass AND pg_get_expr(c.relpartbound,c.oid)='DEFAULT';
    IF default_name IS NOT NULL THEN
        -- ATTACH must lock DEFAULT to change its bounds. Refuse immediately if
        -- it is busy, and refuse ANY populated DEFAULT rather than scanning
        -- retained history under this lock during the daily online sweep.
        EXECUTE format('LOCK TABLE %I.%I IN ACCESS EXCLUSIVE MODE NOWAIT', '{{SCHEMA}}', default_name);
        EXECUTE format('SELECT EXISTS (SELECT 1 FROM %I.%I)', '{{SCHEMA}}', default_name) INTO has_facts;
        IF has_facts THEN
            RAISE EXCEPTION 'usage_partition_maintenance_required: DEFAULT has facts; run relocate_usage_partition during a write maintenance window'
                USING ERRCODE = '55000';
        END IF;
    END IF;
    EXECUTE format('CREATE TABLE %I.%I (LIKE {{SCHEMA}}.token_usage INCLUDING ALL)', '{{SCHEMA}}', partition_name);
    EXECUTE format('ALTER TABLE {{SCHEMA}}.token_usage ATTACH PARTITION %I.%I FOR VALUES FROM (%L) TO (%L)',
        '{{SCHEMA}}',partition_name,from_date,to_date);
END $$;

--
-- Name: fold_team_rollup_buckets(bigint); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.fold_team_rollup_buckets(org_id bigint) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $_$
DECLARE
    folded_5min  bigint := 0;
    folded_daily bigint := 0;
    previous_maintenance text := current_setting('tokamak.usage_maintenance', true);
    previous_rollup_write text := current_setting('tokamak.usage_rollup_write', true);
BEGIN
    PERFORM set_config('tokamak.usage_maintenance', 'on', true);
    PERFORM set_config('tokamak.usage_rollup_write', 'on', true);
    IF NOT {{SCHEMA}}.usage_maintenance_declared() THEN
        RAISE EXCEPTION
            'fold_team_rollup_buckets: this merges usage buckets, which only the '
            'usage-maintenance owner may do. Run it as that role (see '
            'install_usage_maintenance_boundary, migration 000080).'
            USING ERRCODE = '42501';
    END IF;

    DROP TABLE IF EXISTS _fold_dst;
    CREATE TEMP TABLE _fold_dst ON COMMIT DROP AS
    SELECT m.user_id, t.organization_id, min(t.id) AS team_id
      FROM {{SCHEMA}}.team_members m
      JOIN {{SCHEMA}}.teams t ON t.id = m.team_id
      JOIN {{SCHEMA}}.users u ON u.id = m.user_id
     WHERE t.archived_at IS NULL
       AND u.deleted_at IS NULL
       AND t.organization_id IS NOT NULL
       AND (org_id IS NULL OR t.organization_id = org_id)
     GROUP BY m.user_id, t.organization_id;
    CREATE UNIQUE INDEX ON _fold_dst (user_id, organization_id);
    ANALYZE _fold_dst;

    -- The five-minute aggregate. Every column of uk_token_usage_5min except
    -- team_id is held equal on both sides: matching on fewer would fold one
    -- bucket and delete several, which is the silent data loss 000080 records
    -- having already been fixed once.
    UPDATE {{SCHEMA}}.token_usage_5min dst
       SET total_prompt_tokens     = dst.total_prompt_tokens + src.total_prompt_tokens,
           total_completion_tokens = dst.total_completion_tokens + src.total_completion_tokens,
           total_tokens            = dst.total_tokens + src.total_tokens,
           request_count           = dst.request_count + src.request_count,
           estimated_cost_usd      = COALESCE(dst.estimated_cost_usd, 0)
                                   + COALESCE(src.estimated_cost_usd, 0),
           updated_at              = now()
      FROM {{SCHEMA}}.token_usage_5min src
      JOIN _fold_dst ft
        ON ft.organization_id = src.organization_id
       AND src.user_id ~ '^[0-9]{1,18}$'
       AND src.user_id::bigint = ft.user_id
     WHERE src.team_id = 0
       AND dst.team_id = ft.team_id
       AND dst.bucket_time     = src.bucket_time
       AND dst.user_id         = src.user_id
       AND dst.project_id      = src.project_id
       AND dst.model           = src.model
       AND dst.provider        = src.provider
       AND dst.organization_id = src.organization_id
       AND dst.api_key_id      = src.api_key_id;
    GET DIAGNOSTICS folded_5min = ROW_COUNT;

    DELETE FROM {{SCHEMA}}.token_usage_5min src
     USING _fold_dst ft, {{SCHEMA}}.token_usage_5min dst
     WHERE src.team_id = 0
       AND ft.organization_id = src.organization_id
       AND src.user_id ~ '^[0-9]{1,18}$'
       AND src.user_id::bigint = ft.user_id
       AND dst.team_id = ft.team_id
       AND dst.bucket_time     = src.bucket_time
       AND dst.user_id         = src.user_id
       AND dst.project_id      = src.project_id
       AND dst.model           = src.model
       AND dst.provider        = src.provider
       AND dst.organization_id = src.organization_id
       AND dst.api_key_id      = src.api_key_id;

    -- The daily aggregate. The day is the coarser key, so a daily bucket can
    -- collide where none of its five-minute buckets do; both are folded and both
    -- are counted.
    UPDATE {{SCHEMA}}.token_usage_daily dst
       SET total_prompt_tokens     = dst.total_prompt_tokens + src.total_prompt_tokens,
           total_completion_tokens = dst.total_completion_tokens + src.total_completion_tokens,
           total_tokens            = dst.total_tokens + src.total_tokens,
           request_count           = dst.request_count + src.request_count,
           estimated_cost_usd      = COALESCE(dst.estimated_cost_usd, 0)
                                   + COALESCE(src.estimated_cost_usd, 0),
           updated_at              = now()
      FROM {{SCHEMA}}.token_usage_daily src
      JOIN _fold_dst ft
        ON ft.organization_id = src.organization_id
       AND src.user_id ~ '^[0-9]{1,18}$'
       AND src.user_id::bigint = ft.user_id
     WHERE src.team_id = 0
       AND dst.team_id = ft.team_id
       AND dst.usage_date     = src.usage_date
       AND dst.user_id        = src.user_id
       AND dst.project_id     = src.project_id
       AND dst.model          = src.model
       AND dst.provider       = src.provider
       AND dst.organization_id = src.organization_id
       AND dst.api_key_id     = src.api_key_id;
    GET DIAGNOSTICS folded_daily = ROW_COUNT;

    DELETE FROM {{SCHEMA}}.token_usage_daily src
     USING _fold_dst ft, {{SCHEMA}}.token_usage_daily dst
     WHERE src.team_id = 0
       AND ft.organization_id = src.organization_id
       AND src.user_id ~ '^[0-9]{1,18}$'
       AND src.user_id::bigint = ft.user_id
       AND dst.team_id = ft.team_id
       AND dst.usage_date     = src.usage_date
       AND dst.user_id        = src.user_id
       AND dst.project_id     = src.project_id
       AND dst.model          = src.model
       AND dst.provider       = src.provider
       AND dst.organization_id = src.organization_id
       AND dst.api_key_id     = src.api_key_id;

    RAISE NOTICE '000107: folded % five-minute and % daily bucket(s) into their team.',
        folded_5min, folded_daily;
    PERFORM set_config('tokamak.usage_rollup_write', COALESCE(previous_rollup_write, ''), true);
    PERFORM set_config('tokamak.usage_maintenance', COALESCE(previous_maintenance, ''), true);
    RETURN folded_5min + folded_daily;
END;
$_$;

--
-- Name: FUNCTION fold_team_rollup_buckets(org_id bigint); Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON FUNCTION {{SCHEMA}}.fold_team_rollup_buckets(org_id bigint) IS 'Folds every team_id = 0 rollup bucket into its same-key twin under the owner''s team, for one organization or (NULL) all of them. Completes backfill_token_usage_team_attribution, which leaves such twins alone by design. Conserving and idempotent; requires the usage-maintenance owner.';

--
-- Name: guard_usage_identity(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.guard_usage_identity() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    key text;
    candidate jsonb;
    recorded jsonb;
    claimed boolean;
BEGIN
    IF NEW.execution_id IS NOT NULL THEN
        key := 'execution:' || NEW.execution_id::text;
    ELSIF NEW.request_id IS NOT NULL THEN
        key := COALESCE(NEW.source, '') || ':' || NEW.user_id || ':' || NEW.request_id;
    ELSE
        RETURN NEW;
    END IF;
    -- Storage identity and settlement seals are not exporter evidence.
    candidate := to_jsonb(NEW) - ARRAY['id', 'created_at', 'settled_at', 'cost_basis', 'pricing_version', 'routing_decision'];
    IF NEW.run_id IS NULL THEN candidate := candidate - 'run_id'; END IF;
    -- Rows admitted without an agent assignment (and every row recorded before
    -- 000101) carry no agent evidence; keep their identities comparable.
    IF NEW.agent_id IS NULL THEN candidate := candidate - ARRAY['agent_type', 'agent_id', 'agent_revision']; END IF;
    -- Rows with no one-hour cache write (and every row recorded before 000125)
    -- carry no TTL-split evidence; keep their identities comparable.
    IF NEW.cache_creation_1h_tokens = 0 THEN candidate := candidate - 'cache_creation_1h_tokens'; END IF;
    -- Untagged rows (and every row recorded before 000126) carry no tag evidence.
    IF NEW.tags IS NULL THEN candidate := candidate - 'tags'; END IF;
    INSERT INTO {{SCHEMA}}.usage_event_identities(identity, payload)
        VALUES (key, candidate) ON CONFLICT DO NOTHING;
    claimed := FOUND;
    SELECT payload INTO recorded FROM {{SCHEMA}}.usage_event_identities
        WHERE identity = key FOR UPDATE;
    IF NOT claimed THEN
        IF recorded IS DISTINCT FROM candidate THEN
            RAISE EXCEPTION 'usage_identity_conflict: reused identity with different evidence'
                USING ERRCODE = '23514';
        END IF;
        RETURN NULL;
    END IF;
    RETURN NEW;
END $$;

--
-- Name: install_usage_maintenance_boundary(name, name); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.install_usage_maintenance_boundary(owner_role name, runtime_role name) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    part text;
    guard oid;
    sig text;
    binding text;
    seq record;
    col record;
    tbl text;
    stray text;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = owner_role) THEN
        RAISE EXCEPTION
            'install_usage_maintenance_boundary: role % does not exist. Creating it is the '
            'DBA half of this boundary — a migration running as the application role cannot '
            'create a role it is not allowed to become. See '
            'docs/reference/billing-activation-runbook.md', owner_role;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = runtime_role) THEN
        RAISE EXCEPTION
            'install_usage_maintenance_boundary: role % does not exist', runtime_role;
    END IF;
    IF owner_role = runtime_role THEN
        RAISE EXCEPTION
            'install_usage_maintenance_boundary: the owner and the runtime cannot be the same '
            'role (%) — the whole boundary is that one cannot become the other', owner_role;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = runtime_role AND rolsuper) THEN
        RAISE EXCEPTION
            'install_usage_maintenance_boundary: % is a SUPERUSER. A superuser bypasses every '
            'privilege check, so this would install a boundary that verifies and enforces '
            'nothing', runtime_role;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = runtime_role AND rolcreaterole) THEN
        RAISE EXCEPTION
            'install_usage_maintenance_boundary: % holds CREATEROLE and may be able to grant '
            'itself membership in %, which undoes this boundary in one statement. The '
            'application role has no reason to hold it', runtime_role, owner_role;
    END IF;
    IF pg_has_role(runtime_role, owner_role, 'MEMBER') THEN
        RAISE EXCEPTION
            'install_usage_maintenance_boundary: % is a member of % and can SET ROLE to it, '
            'so revoking privileges from it protects nothing. Revoke the membership first',
            runtime_role, owner_role;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_namespace
                WHERE nspname = '{{SCHEMA}}' AND pg_get_userbyid(nspowner) = runtime_role) THEN
        RAISE EXCEPTION
            'install_usage_maintenance_boundary: % OWNS schema {{SCHEMA}} and can therefore '
            'DROP the tables this boundary protects, whoever owns them. Move the schema to a '
            'DDL role the runtime is not a member of first', runtime_role;
    END IF;
    IF has_schema_privilege(runtime_role, '{{SCHEMA}}', 'CREATE') THEN
        RAISE EXCEPTION
            'install_usage_maintenance_boundary: % holds CREATE on schema {{SCHEMA}}. It could '
            'shadow an unqualified reference inside a SECURITY DEFINER guard, or pre-create an '
            'overload of one, and this function would then hand that overload to %. '
            'REVOKE CREATE ON SCHEMA {{SCHEMA}} FROM % first', runtime_role, owner_role,
            runtime_role;
    END IF;
    SELECT string_agg(format('%s (%s)', quote_ident(r.rolname),
                             {{SCHEMA}}.usage_maintenance_capability(r.rolname)), ', ')
      INTO stray
      FROM pg_roles r
     WHERE r.rolname <> runtime_role
       AND pg_has_role(runtime_role, r.oid, 'MEMBER')
       AND {{SCHEMA}}.usage_maintenance_capability(r.rolname) IS NOT NULL;
    IF stray IS NOT NULL THEN
        RAISE EXCEPTION
            'install_usage_maintenance_boundary: % can SET ROLE into a role that still holds '
            'the maintenance: %. Revoke those memberships first', runtime_role, stray;
    END IF;
    SELECT string_agg(p.oid::regprocedure::text, ', ') INTO stray
      FROM pg_proc p
      JOIN pg_namespace n ON n.oid = p.pronamespace
     WHERE n.nspname = '{{SCHEMA}}'
       AND p.proname = ANY (
           SELECT DISTINCT split_part(g.sig, '(', 1)
             FROM unnest({{SCHEMA}}.usage_maintenance_guard_functions()) AS g(sig))
       AND NOT EXISTS (
           SELECT 1 FROM unnest({{SCHEMA}}.usage_maintenance_guard_functions()) AS g(sig)
            WHERE {{SCHEMA}}.usage_maintenance_guard_oid(g.sig) = p.oid);
    IF stray IS NOT NULL THEN
        RAISE EXCEPTION
            'install_usage_maintenance_boundary: unexpected overloads of guard functions '
            'exist and would be handed to %: %. Drop them first', owner_role, stray;
    END IF;
    FOREACH tbl IN ARRAY ARRAY['token_usage', 'token_usage_5min',
                               'token_usage_daily', 'token_usage_rollup_folds', 'usage_event_identities']
    LOOP
        EXECUTE format('ALTER TABLE {{SCHEMA}}.%I OWNER TO %I', tbl, owner_role);
    END LOOP;
    FOR part IN
        SELECT c.relname
          FROM pg_inherits i
          JOIN pg_class c ON c.oid = i.inhrelid
          JOIN pg_class par ON par.oid = i.inhparent
          JOIN pg_namespace n ON n.oid = par.relnamespace
         WHERE n.nspname = '{{SCHEMA}}'
           AND par.relname IN ('token_usage', 'token_usage_5min',
                               'token_usage_daily', 'token_usage_rollup_folds', 'usage_event_identities')
    LOOP
        EXECUTE format('ALTER TABLE {{SCHEMA}}.%I OWNER TO %I', part, owner_role);
    END LOOP;
    FOREACH sig IN ARRAY {{SCHEMA}}.usage_maintenance_guard_functions()
    LOOP
        guard := {{SCHEMA}}.usage_maintenance_guard_oid(sig);
        IF guard IS NULL THEN
            RAISE EXCEPTION
                'install_usage_maintenance_boundary: guard %.% is missing; the boundary cannot '
                'be installed over an incomplete guard set', '{{SCHEMA}}', sig;
        END IF;
        EXECUTE format('ALTER FUNCTION %s OWNER TO %I', guard::regprocedure, owner_role);
        EXECUTE format('ALTER FUNCTION %s SET search_path = pg_catalog, pg_temp',
                       guard::regprocedure);
        IF sig = ANY ({{SCHEMA}}.usage_maintenance_definer_functions()) THEN
            EXECUTE format(
                'ALTER FUNCTION %s SECURITY DEFINER SET search_path = pg_catalog, pg_temp',
                guard::regprocedure);
            IF sig = 'merge_legacy_user_usage(text,text)' THEN
                BEGIN
                    EXECUTE format(
                        'ALTER FUNCTION %s SET tokamak.usage_maintenance = ''on''',
                        guard::regprocedure);
                EXCEPTION WHEN insufficient_privilege THEN
                    RAISE WARNING 'migration 000094: could not attach tokamak.usage_maintenance to %; callers must declare it (%)', guard::regprocedure, SQLERRM;
                END;
            END IF;
            EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC', guard::regprocedure);
        END IF;
    END LOOP;
    FOREACH binding IN ARRAY {{SCHEMA}}.usage_maintenance_guard_triggers()
    LOOP
        EXECUTE format('ALTER TABLE {{SCHEMA}}.%I ENABLE ALWAYS TRIGGER %I',
                       split_part(binding, ':', 1), split_part(binding, ':', 2));
    END LOOP;
    EXECUTE format('REVOKE ALL ON FUNCTION %s FROM PUBLIC',
        to_regprocedure('{{SCHEMA}}.merge_legacy_user_usage(text,text)')::regprocedure);
    EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO %I',
        to_regprocedure('{{SCHEMA}}.merge_legacy_user_usage(text,text)')::regprocedure,
        runtime_role);
    FOREACH tbl IN ARRAY ARRAY['token_usage', 'token_usage_5min',
                               'token_usage_daily', 'token_usage_rollup_folds', 'usage_event_identities']
    LOOP
        EXECUTE format('REVOKE ALL ON TABLE {{SCHEMA}}.%I FROM %I', tbl, runtime_role);
        FOR col IN
            SELECT a.attname
              FROM pg_attribute a
             WHERE a.attrelid = format('{{SCHEMA}}.%I', tbl)::regclass
               AND a.attnum > 0
               AND NOT a.attisdropped
        LOOP
            EXECUTE format('REVOKE ALL (%I) ON TABLE {{SCHEMA}}.%I FROM %I',
                           col.attname, tbl, runtime_role);
        END LOOP;
    END LOOP;
    -- Only the maintenance owner may create the online partition tables.
    EXECUTE format('GRANT USAGE, CREATE ON SCHEMA {{SCHEMA}} TO %I', owner_role);
    EXECUTE format('GRANT USAGE ON SCHEMA {{SCHEMA}} TO %I', runtime_role);
    EXECUTE format('GRANT SELECT, INSERT, UPDATE ON TABLE {{SCHEMA}}.token_usage TO %I', runtime_role);
    EXECUTE format('GRANT SELECT ON TABLE {{SCHEMA}}.token_usage_5min TO %I', runtime_role);
    EXECUTE format('GRANT SELECT ON TABLE {{SCHEMA}}.token_usage_daily TO %I', runtime_role);
    EXECUTE format('GRANT EXECUTE ON FUNCTION {{SCHEMA}}.record_usage_batch(jsonb) TO %I',
                   runtime_role);
    EXECUTE format('GRANT EXECUTE ON FUNCTION {{SCHEMA}}.ensure_usage_partition(timestamptz) TO %I', runtime_role);
    EXECUTE format('REVOKE ALL ON FUNCTION {{SCHEMA}}.relocate_usage_partition(timestamptz) FROM %I', runtime_role);
    EXECUTE format('GRANT SELECT ON TABLE {{SCHEMA}}.token_usage_rollup_folds TO %I', runtime_role);
    FOR seq IN
        SELECT DISTINCT s.oid::regclass AS name
          FROM pg_class s
          JOIN pg_depend d ON d.objid = s.oid AND d.classid = 'pg_class'::regclass
          JOIN pg_class t ON t.oid = d.refobjid
          JOIN pg_namespace n ON n.oid = t.relnamespace
         WHERE s.relkind = 'S'
           AND n.nspname = '{{SCHEMA}}'
           AND t.relname IN ('token_usage', 'token_usage_5min',
                             'token_usage_daily', 'token_usage_rollup_folds', 'usage_event_identities')
    LOOP
        EXECUTE format('GRANT USAGE, SELECT ON SEQUENCE %s TO %I', seq.name, runtime_role);
    END LOOP;
    IF NOT {{SCHEMA}}.usage_maintenance_boundary_installed(runtime_role) THEN
        SELECT string_agg(format('%s (%s)', b.check_name, b.detail), '; '
                          ORDER BY b.check_name)
          INTO stray
          FROM {{SCHEMA}}.usage_maintenance_boundary(runtime_role) b
         WHERE NOT b.holds;
        RAISE EXCEPTION
            'install_usage_maintenance_boundary: finished, but the boundary does not verify: %',
            stray;
    END IF;
END;
$$;

--
-- Name: invalidate_promotion_on_late_cost(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.invalidate_promotion_on_late_cost() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$ BEGIN
 IF NEW.run_id IS NOT NULL THEN
 UPDATE {{SCHEMA}}.workload_experiments SET promoted_at=NULL
 WHERE organization_id=NEW.organization_id AND NEW.run_id=ANY(included_run_ids) AND promoted_at IS NOT NULL;
 END IF;
 RETURN NEW;
END $$;

--
-- Name: invalidate_workload_promotion(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.invalidate_workload_promotion() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$ BEGIN
 UPDATE {{SCHEMA}}.workload_experiments e SET promoted_at=NULL
 WHERE e.organization_id=NEW.organization_id AND EXISTS(
 SELECT 1 FROM {{SCHEMA}}.outcome_run_allocations a JOIN {{SCHEMA}}.workload_runs w ON w.id=a.run_id
 WHERE a.outcome_id=NEW.id AND w.user_id=e.owner_id AND w.workload IN (e.baseline,e.candidate));
 RETURN NEW;
END $$;

--
-- Name: link_usage_run(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.link_usage_run() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE r {{SCHEMA}}.workload_runs; oid bigint; BEGIN
 IF NEW.run_id IS NOT NULL AND NEW.execution_id IS NOT NULL THEN
  SELECT * INTO r FROM {{SCHEMA}}.workload_runs WHERE id=NEW.run_id FOR UPDATE;
  IF NOT FOUND OR r.organization_id IS DISTINCT FROM NEW.organization_id OR
    (r.api_key_id IS NOT NULL AND r.api_key_id IS DISTINCT FROM NEW.api_key_id) OR
    (r.api_key_id IS NULL AND r.user_id::text IS DISTINCT FROM NEW.user_id) THEN
   RAISE EXCEPTION 'run does not belong to usage principal' USING ERRCODE='23514';
  END IF;
  INSERT INTO {{SCHEMA}}.workload_run_executions VALUES (NEW.execution_id,NEW.run_id) ON CONFLICT DO NOTHING;
  SELECT outcome_id INTO oid FROM {{SCHEMA}}.outcome_run_allocations WHERE run_id=NEW.run_id;
  IF oid IS NOT NULL THEN INSERT INTO {{SCHEMA}}.outcome_execution_allocations VALUES (NEW.execution_id,oid) ON CONFLICT DO NOTHING; END IF;
 END IF;
 SELECT outcome_id INTO oid FROM {{SCHEMA}}.outcome_execution_allocations WHERE execution_id=NEW.execution_id;
 IF oid IS NOT NULL THEN INSERT INTO {{SCHEMA}}.outcome_projection_queue(outcome_id) VALUES(oid) ON CONFLICT(outcome_id) DO UPDATE SET enqueued_at=now(); END IF;
 RETURN NEW;
END $$;

--
-- Name: merge_legacy_user_usage(text, text); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.merge_legacy_user_usage(legacy_user_id text, surviving_user_id text) RETURNS integer
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    tables_touched integer := 0;
    moved integer;
    folded integer;
    previous_maintenance text := current_setting('tokamak.usage_maintenance', true);
BEGIN
    -- A merge into itself is not a no-op, it is a fold whose source and
    -- destination are the same owner — which the conservation check refuses at
    -- COMMIT with a message about bucket identity. Refusing it here says what
    -- actually went wrong.
    IF legacy_user_id IS NULL OR surviving_user_id IS NULL THEN
        RAISE EXCEPTION
            'merge_legacy_user_usage: both the legacy and the surviving user id are required';
    END IF;
    IF legacy_user_id = surviving_user_id THEN
        RAISE EXCEPTION
            'merge_legacy_user_usage: the legacy and surviving user are the same (%); a merge '
            'moves history BETWEEN accounts', legacy_user_id;
    END IF;
    PERFORM set_config('tokamak.usage_maintenance', 'on', true);

    -- ── The base rows. `user_id` is the entire change; the seal guard checks
    -- that with a whole-row comparison, so any drift in this statement is
    -- refused rather than recorded.
    UPDATE {{SCHEMA}}.token_usage
       SET user_id = surviving_user_id
     WHERE user_id = legacy_user_id;
    GET DIAGNOSTICS moved = ROW_COUNT;
    IF moved > 0 THEN
        tables_touched := tables_touched + 1;
    END IF;

    -- ── The 5-minute aggregate. Fold into the destination that already exists,
    -- remove the folded source, then re-point whatever had no counterpart.
    -- `organization_id` is in the match because it is part of uk_token_usage_5min:
    -- without it a bucket folds across organisations or fails to fold into its
    -- own and is removed as a duplicate. `estimated_cost_usd` is in the sum
    -- because the daily fold always summed it and this one did not, so the two
    -- aggregates disagreed after every merge with nothing reporting it. Both
    -- were found by 000066's conservation check.    --
    -- team_id AND api_key_id ARE IN THE MATCH because 000079 widened
    -- uk_token_usage_5min / uk_token_usage_daily to eight columns. Matching on
    -- six was silent DATA LOSS, not a near miss: when a legacy user held rows
    -- colliding on the six but differing by team or api key, the UPDATE summed
    -- ONE of them into the destination while the DELETE below removed ALL of
    -- them as "already folded". The rest of the tokens and cost were gone, during
    -- an account merge, with nothing reporting it.
    --
    -- record_usage_batch's own upsert groups on all eight, so a six-column fold
    -- also left this procedure disagreeing with the writer standing next to it.
    UPDATE {{SCHEMA}}.token_usage_5min dst
       SET total_prompt_tokens = dst.total_prompt_tokens + src.total_prompt_tokens,
           total_completion_tokens = dst.total_completion_tokens + src.total_completion_tokens,
           total_tokens = dst.total_tokens + src.total_tokens,
           request_count = dst.request_count + src.request_count,
           estimated_cost_usd = COALESCE(dst.estimated_cost_usd, 0) + COALESCE(src.estimated_cost_usd, 0),
           updated_at = NOW()
      FROM {{SCHEMA}}.token_usage_5min src
     WHERE src.user_id = legacy_user_id
       AND dst.user_id = surviving_user_id
       AND dst.bucket_time = src.bucket_time
       AND dst.project_id = src.project_id
       AND dst.model = src.model
       AND dst.provider = src.provider
       AND dst.organization_id = src.organization_id
       AND dst.team_id = src.team_id
       AND dst.api_key_id = src.api_key_id;
    GET DIAGNOSTICS folded = ROW_COUNT;

    DELETE FROM {{SCHEMA}}.token_usage_5min legacy
     USING {{SCHEMA}}.token_usage_5min jwt
     WHERE legacy.user_id = legacy_user_id
       AND jwt.user_id = surviving_user_id
       AND legacy.bucket_time = jwt.bucket_time
       AND legacy.project_id = jwt.project_id
       AND legacy.model = jwt.model
       AND legacy.provider = jwt.provider
       AND legacy.organization_id = jwt.organization_id
       AND legacy.team_id = jwt.team_id
       AND legacy.api_key_id = jwt.api_key_id;

    UPDATE {{SCHEMA}}.token_usage_5min
       SET user_id = surviving_user_id
     WHERE user_id = legacy_user_id;
    GET DIAGNOSTICS moved = ROW_COUNT;
    IF folded > 0 OR moved > 0 THEN
        tables_touched := tables_touched + 1;
    END IF;

    -- ── The daily aggregate. COALESCE on the DESTINATION too:
    -- token_usage_daily.estimated_cost_usd is nullable and `NULL + x` is NULL, so
    -- a destination that had never been priced swallowed the source's cost
    -- instead of adopting it.
    UPDATE {{SCHEMA}}.token_usage_daily dst
       SET total_prompt_tokens = dst.total_prompt_tokens + src.total_prompt_tokens,
           total_completion_tokens = dst.total_completion_tokens + src.total_completion_tokens,
           total_tokens = dst.total_tokens + src.total_tokens,
           request_count = dst.request_count + src.request_count,
           estimated_cost_usd = COALESCE(dst.estimated_cost_usd, 0) + COALESCE(src.estimated_cost_usd, 0),
           updated_at = NOW()
      FROM {{SCHEMA}}.token_usage_daily src
     WHERE src.user_id = legacy_user_id
       AND dst.user_id = surviving_user_id
       AND dst.usage_date = src.usage_date
       AND dst.project_id = src.project_id
       AND dst.model = src.model
       AND dst.provider = src.provider
       AND dst.organization_id = src.organization_id
       AND dst.team_id = src.team_id
       AND dst.api_key_id = src.api_key_id;
    GET DIAGNOSTICS folded = ROW_COUNT;

    DELETE FROM {{SCHEMA}}.token_usage_daily legacy
     USING {{SCHEMA}}.token_usage_daily jwt
     WHERE legacy.user_id = legacy_user_id
       AND jwt.user_id = surviving_user_id
       AND legacy.usage_date = jwt.usage_date
       AND legacy.project_id = jwt.project_id
       AND legacy.model = jwt.model
       AND legacy.provider = jwt.provider
       AND legacy.organization_id = jwt.organization_id
       AND legacy.team_id = jwt.team_id
       AND legacy.api_key_id = jwt.api_key_id;

    UPDATE {{SCHEMA}}.token_usage_daily
       SET user_id = surviving_user_id
     WHERE user_id = legacy_user_id;
    GET DIAGNOSTICS moved = ROW_COUNT;
    IF folded > 0 OR moved > 0 THEN
        tables_touched := tables_touched + 1;
    END IF;

    PERFORM set_config('tokamak.usage_maintenance', COALESCE(previous_maintenance, ''), true);
    RETURN tables_touched;
END;
$$;

-- Keep the separate billing activation check intact on PostgreSQL servers that
-- grant SET on this parameter. A host that refuses the attribute can start core
-- with billing disabled, while the billing boundary check continues to fail closed.
DO $$
BEGIN
    ALTER FUNCTION {{SCHEMA}}.merge_legacy_user_usage(text, text) SET "tokamak.usage_maintenance" TO 'on';
EXCEPTION WHEN insufficient_privilege THEN
    RAISE NOTICE 'Database role cannot attach tokamak.usage_maintenance to the merge function; billing activation remains unavailable';
END;
$$;

--
-- Name: FUNCTION merge_legacy_user_usage(legacy_user_id text, surviving_user_id text); Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON FUNCTION {{SCHEMA}}.merge_legacy_user_usage(legacy_user_id text, surviving_user_id text) IS 'The ONE declared mutation of the usage record: re-points a duplicate account''s token_usage rows and folds its rollup buckets onto the surviving account. SECURITY DEFINER so that, once install_usage_maintenance_boundary has run, this body is the only execution context in which the usage-maintenance guards open at all.';

--
-- Name: organization_email_domains(jsonb); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.organization_email_domains(domains jsonb) RETURNS text[]
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
    AS $$
    SELECT COALESCE(array_agg(lower(btrim(domain))), ARRAY[]::text[])
    FROM jsonb_array_elements_text(domains) AS entries(domain)
$$;

--
-- Name: record_usage_batch(jsonb); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.record_usage_batch(rows jsonb) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    SET "TimeZone" TO 'UTC'
    AS $$
DECLARE
    previous_rollup_write text := current_setting('tokamak.usage_rollup_write', true);
    inserted bigint;
BEGIN
PERFORM set_config('tokamak.usage_rollup_write', 'on', true);
PERFORM 1 FROM {{SCHEMA}}.workload_runs w
 WHERE (w.id, w.organization_id) IN (
     SELECT r.run_id, r.organization_id
       FROM jsonb_to_recordset(rows) AS r(run_id uuid, organization_id bigint))
 ORDER BY w.id FOR UPDATE;
WITH ins AS (
    INSERT INTO {{SCHEMA}}.token_usage (
        user_id, project_id, conversation_id, organization_id, team_id,
        model, provider, routing_target,
        prompt_tokens, completion_tokens, total_tokens,
        cache_read_tokens, cache_creation_tokens,
        agent_type, agent_id, agent_revision,
        run_id, cost_basis, pricing_version, routing_decision, estimated_cost_usd, provider_cost_usd, request_id, stream,
        user_agent, client_name, source, workload_class,
        usage_limit_reservation_group_id,
        api_key_id, duration_ms, time_to_first_token_ms,
        status, upstream_status, error_class, finish_reason, usage_reported,
        credential_source, pool_credential_id, org_credential_id, list_cost_usd,
        launch_id, client_session_id, upstream_request_id,
        cache_creation_1h_tokens, tags,
        execution_id, created_at)
    SELECT r.user_id, r.project_id, r.conversation_id, r.organization_id, r.team_id,
           r.model, r.provider, r.routing_target,
           r.prompt_tokens, r.completion_tokens, r.total_tokens,
           r.cache_read_tokens, r.cache_creation_tokens,
           r.agent_type, r.agent_id, r.agent_revision,
           r.run_id, COALESCE(NULLIF(r.cost_basis, ''), 'unknown'), r.pricing_version, r.routing_decision, r.estimated_cost_usd, r.provider_cost_usd, r.request_id, r.stream,
           r.user_agent, r.client_name, r.source, r.workload_class,
           r.usage_limit_reservation_group_id,
           r.api_key_id, r.duration_ms, r.time_to_first_token_ms,
           r.status, r.upstream_status, r.error_class, r.finish_reason, r.usage_reported,
           r.credential_source, r.pool_credential_id, r.org_credential_id, r.list_cost_usd,
           r.launch_id, r.client_session_id, r.upstream_request_id,
           COALESCE(r.cache_creation_1h_tokens, 0), NULLIF(r.tags, '{}'::text[]),
           r.execution_id, COALESCE(r.created_at, now())
      FROM jsonb_to_recordset(rows) AS r(
           user_id text, project_id text, conversation_id text,
           organization_id bigint, team_id bigint,
           model text, provider text, routing_target text,
           prompt_tokens int, completion_tokens int, total_tokens int,
           cache_read_tokens int, cache_creation_tokens int,
           agent_type text, agent_id text, agent_revision int,
           run_id uuid, cost_basis text, pricing_version text, routing_decision jsonb, estimated_cost_usd numeric, provider_cost_usd numeric, request_id text, stream boolean,
           user_agent text, client_name text, source text, workload_class text,
           usage_limit_reservation_group_id uuid,
           api_key_id uuid, duration_ms int, time_to_first_token_ms int,
           status int, upstream_status int, error_class text, finish_reason text, usage_reported boolean,
           credential_source text, pool_credential_id bigint, org_credential_id bigint, list_cost_usd numeric,
           launch_id text, client_session_id text, upstream_request_id text,
           cache_creation_1h_tokens int, tags text[],
           execution_id uuid, created_at timestamptz)
    -- Preserve the organization/UTC-day lock order introduced by migration 98.
    ORDER BY r.organization_id, (COALESCE(r.created_at, now()) AT TIME ZONE 'UTC')::date,
             r.run_id, r.execution_id, r.source, r.user_id, r.request_id
    ON CONFLICT DO NOTHING
    RETURNING execution_id, created_at, user_id, project_id, model, provider, organization_id, team_id, api_key_id,
              prompt_tokens, completion_tokens, total_tokens, estimated_cost_usd
),
r5 AS (
    INSERT INTO {{SCHEMA}}.token_usage_5min (
        bucket_time, user_id, project_id, model, provider, organization_id, team_id, api_key_id,
        total_prompt_tokens, total_completion_tokens, total_tokens,
        request_count, estimated_cost_usd, updated_at)
    SELECT date_trunc('hour', ins.created_at)
               + (floor(extract(minute FROM ins.created_at) / 5) * interval '5 minutes'),
           ins.user_id, COALESCE(ins.project_id, ''), ins.model, ins.provider,
           COALESCE(ins.organization_id, 0), COALESCE(ins.team_id, 0),
           COALESCE(ins.api_key_id, '00000000-0000-0000-0000-000000000000'),
           SUM(ins.prompt_tokens), SUM(ins.completion_tokens), SUM(ins.total_tokens),
           COUNT(*), SUM(COALESCE(ins.estimated_cost_usd, 0)), NOW()
    FROM ins
    GROUP BY 1, 2, 3, 4, 5, 6, 7, 8
    ORDER BY 1, 2, 3, 4, 5, 6, 7, 8
    ON CONFLICT (bucket_time, user_id, project_id, model, provider, organization_id, team_id, api_key_id)
    DO UPDATE SET
        total_prompt_tokens = {{SCHEMA}}.token_usage_5min.total_prompt_tokens + EXCLUDED.total_prompt_tokens,
        total_completion_tokens = {{SCHEMA}}.token_usage_5min.total_completion_tokens + EXCLUDED.total_completion_tokens,
        total_tokens = {{SCHEMA}}.token_usage_5min.total_tokens + EXCLUDED.total_tokens,
        request_count = {{SCHEMA}}.token_usage_5min.request_count + EXCLUDED.request_count,
        estimated_cost_usd = {{SCHEMA}}.token_usage_5min.estimated_cost_usd + EXCLUDED.estimated_cost_usd,
        updated_at = NOW()
),
rd AS (
    INSERT INTO {{SCHEMA}}.token_usage_daily (
        usage_date, user_id, project_id, model, provider, organization_id, team_id, api_key_id,
        total_prompt_tokens, total_completion_tokens, total_tokens,
        request_count, estimated_cost_usd, updated_at)
    SELECT DATE(ins.created_at),
           ins.user_id, COALESCE(ins.project_id, ''), ins.model, ins.provider,
           COALESCE(ins.organization_id, 0), COALESCE(ins.team_id, 0),
           COALESCE(ins.api_key_id, '00000000-0000-0000-0000-000000000000'),
           SUM(ins.prompt_tokens), SUM(ins.completion_tokens), SUM(ins.total_tokens),
           COUNT(*), SUM(COALESCE(ins.estimated_cost_usd, 0)), NOW()
    FROM ins
    GROUP BY 1, 2, 3, 4, 5, 6, 7, 8
    ORDER BY 1, 2, 3, 4, 5, 6, 7, 8
    ON CONFLICT (usage_date, user_id, project_id, model, provider, organization_id, team_id, api_key_id)
    DO UPDATE SET
        total_prompt_tokens = {{SCHEMA}}.token_usage_daily.total_prompt_tokens + EXCLUDED.total_prompt_tokens,
        total_completion_tokens = {{SCHEMA}}.token_usage_daily.total_completion_tokens + EXCLUDED.total_completion_tokens,
        total_tokens = {{SCHEMA}}.token_usage_daily.total_tokens + EXCLUDED.total_tokens,
        request_count = {{SCHEMA}}.token_usage_daily.request_count + EXCLUDED.request_count,
        estimated_cost_usd = {{SCHEMA}}.token_usage_daily.estimated_cost_usd + EXCLUDED.estimated_cost_usd,
        updated_at = NOW()
)
SELECT (SELECT count(*) FROM ins)
INTO inserted
FROM (SELECT set_config('tokamak.usage_inserted_execution_ids',
      COALESCE(jsonb_agg(execution_id) FILTER (WHERE execution_id IS NOT NULL), '[]'::jsonb)::text, true)
      FROM ins) AS receipt;
PERFORM set_config('tokamak.usage_rollup_write', COALESCE(previous_rollup_write, ''), true);
RETURN inserted;
END;
$$;

--
-- Name: relocate_usage_partition(timestamp with time zone); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.relocate_usage_partition(month_start timestamp with time zone) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'pg_temp'
    SET lock_timeout TO '5s'
    SET statement_timeout TO '60s'
    SET "TimeZone" TO 'UTC'
    AS $_$
DECLARE
    from_date timestamptz := date_trunc('month', month_start, 'UTC');
    to_date timestamptz := from_date + interval '1 month';
    partition_name text := 'token_usage_y' || to_char(from_date, 'YYYY') || 'm' || to_char(from_date, 'MM');
    default_name text;
    trigger_states jsonb;
    trigger_state record;
BEGIN
    IF month_start IS NULL THEN RAISE EXCEPTION 'month is required'; END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_partitioned_table WHERE partrelid = '{{SCHEMA}}.token_usage'::regclass) THEN RETURN; END IF;
    LOCK TABLE {{SCHEMA}}.token_usage IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM pg_inherits i JOIN pg_class c ON c.oid=i.inhrelid
        WHERE i.inhparent='{{SCHEMA}}.token_usage'::regclass AND c.relname=partition_name) THEN RETURN; END IF;
    SELECT c.relname INTO default_name FROM pg_inherits i JOIN pg_class c ON c.oid=i.inhrelid
        WHERE i.inhparent='{{SCHEMA}}.token_usage'::regclass AND pg_get_expr(c.relpartbound,c.oid)='DEFAULT';
    EXECUTE format('CREATE TABLE %I.%I (LIKE {{SCHEMA}}.token_usage INCLUDING ALL)', '{{SCHEMA}}', partition_name);
    IF default_name IS NOT NULL THEN
        -- Moving existing facts does not create or delete usage. Parent lock
        -- excludes concurrent writes; transaction rollback restores all rows,
        -- trigger state and DDL on any failure. Rollups and seals are preserved.
        SELECT jsonb_agg(jsonb_build_object('name', t.tgname, 'enabled', t.tgenabled))
          INTO trigger_states FROM pg_trigger t
         WHERE t.tgrelid = format('%I.%I', '{{SCHEMA}}', default_name)::regclass
           AND NOT t.tgisinternal;
        EXECUTE format('ALTER TABLE %I.%I DISABLE TRIGGER USER', '{{SCHEMA}}', default_name);
        EXECUTE format('WITH moved AS (DELETE FROM %I.%I WHERE created_at >= $1 AND created_at < $2 RETURNING *) INSERT INTO %I.%I SELECT * FROM moved',
            '{{SCHEMA}}', default_name, '{{SCHEMA}}', partition_name) USING from_date,to_date;
        -- Preserve ALWAYS/REPLICA/DISABLED modes, including the financial guards.
        FOR trigger_state IN SELECT * FROM jsonb_to_recordset(trigger_states) AS s(name text, enabled text)
        LOOP
            EXECUTE format('ALTER TABLE %I.%I %s TRIGGER %I', '{{SCHEMA}}', default_name,
                CASE trigger_state.enabled WHEN 'A' THEN 'ENABLE ALWAYS' WHEN 'R' THEN 'ENABLE REPLICA'
                     WHEN 'D' THEN 'DISABLE' ELSE 'ENABLE' END, trigger_state.name);
        END LOOP;
    END IF;
    EXECUTE format('ALTER TABLE {{SCHEMA}}.token_usage ATTACH PARTITION %I.%I FOR VALUES FROM (%L) TO (%L)',
        '{{SCHEMA}}',partition_name,from_date,to_date);
END $_$;

--
-- Name: repair_settled_usage_rollups(timestamp with time zone, timestamp with time zone); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.repair_settled_usage_rollups(p_from timestamp with time zone, p_to timestamp with time zone) RETURNS bigint
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    SET "TimeZone" TO 'UTC'
    AS $$
DECLARE
    gap    record;
    fixed  bigint := 0;
    previous_rollup_write text := current_setting('tokamak.usage_rollup_write', true);
BEGIN
    PERFORM set_config('tokamak.usage_rollup_write', 'on', true);
    FOR gap IN
        SELECT * FROM {{SCHEMA}}.settled_usage_rollup_shortfall(p_from, p_to)
         ORDER BY rollup, bucket_start, user_id, project_id, model, provider,
                  organization_id, team_id, api_key_id
    LOOP
        -- GREATEST(...,0) per figure: the cost can be short while the token
        -- counts are not (a settlement corrects cost and nothing else), and a
        -- negative token delta must not ride along and shrink the bucket.
        IF gap.rollup = 'token_usage_5min' THEN
            INSERT INTO {{SCHEMA}}.token_usage_5min (
                bucket_time, user_id, project_id, model, provider, organization_id,
                team_id, api_key_id,
                total_prompt_tokens, total_completion_tokens, total_tokens,
                request_count, estimated_cost_usd, updated_at)
            VALUES (gap.bucket_start, gap.user_id, gap.project_id, gap.model, gap.provider,
                    gap.organization_id, gap.team_id, gap.api_key_id,
                    GREATEST(gap.missing_prompt, 0), GREATEST(gap.missing_completion, 0),
                    GREATEST(gap.missing_total, 0), GREATEST(gap.missing_requests, 0),
                    GREATEST(gap.missing_cost, 0), NOW())
            ON CONFLICT (bucket_time, user_id, project_id, model, provider,
                         organization_id, team_id, api_key_id)
            DO UPDATE SET
                total_prompt_tokens = {{SCHEMA}}.token_usage_5min.total_prompt_tokens
                                      + EXCLUDED.total_prompt_tokens,
                total_completion_tokens = {{SCHEMA}}.token_usage_5min.total_completion_tokens
                                          + EXCLUDED.total_completion_tokens,
                total_tokens = {{SCHEMA}}.token_usage_5min.total_tokens + EXCLUDED.total_tokens,
                request_count = {{SCHEMA}}.token_usage_5min.request_count
                                + EXCLUDED.request_count,
                estimated_cost_usd = {{SCHEMA}}.token_usage_5min.estimated_cost_usd
                                     + EXCLUDED.estimated_cost_usd,
                updated_at = NOW();
        ELSE
            INSERT INTO {{SCHEMA}}.token_usage_daily (
                usage_date, user_id, project_id, model, provider, organization_id,
                team_id, api_key_id,
                total_prompt_tokens, total_completion_tokens, total_tokens,
                request_count, estimated_cost_usd, updated_at)
            VALUES (DATE(gap.bucket_start), gap.user_id, gap.project_id, gap.model,
                    gap.provider, gap.organization_id, gap.team_id, gap.api_key_id,
                    GREATEST(gap.missing_prompt, 0), GREATEST(gap.missing_completion, 0),
                    GREATEST(gap.missing_total, 0), GREATEST(gap.missing_requests, 0),
                    GREATEST(gap.missing_cost, 0), NOW())
            ON CONFLICT (usage_date, user_id, project_id, model, provider,
                         organization_id, team_id, api_key_id)
            DO UPDATE SET
                total_prompt_tokens = {{SCHEMA}}.token_usage_daily.total_prompt_tokens
                                      + EXCLUDED.total_prompt_tokens,
                total_completion_tokens = {{SCHEMA}}.token_usage_daily.total_completion_tokens
                                          + EXCLUDED.total_completion_tokens,
                total_tokens = {{SCHEMA}}.token_usage_daily.total_tokens + EXCLUDED.total_tokens,
                request_count = {{SCHEMA}}.token_usage_daily.request_count
                                + EXCLUDED.request_count,
                estimated_cost_usd = {{SCHEMA}}.token_usage_daily.estimated_cost_usd
                                     + EXCLUDED.estimated_cost_usd,
                updated_at = NOW();
        END IF;
        fixed := fixed + 1;
    END LOOP;
    PERFORM set_config('tokamak.usage_rollup_write', COALESCE(previous_rollup_write, ''), true);
    RETURN fixed;
END;
$$;

--
-- Name: FUNCTION repair_settled_usage_rollups(p_from timestamp with time zone, p_to timestamp with time zone); Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON FUNCTION {{SCHEMA}}.repair_settled_usage_rollups(p_from timestamp with time zone, p_to timestamp with time zone) IS 'Ops verb: adds every shortfall settled_usage_rollup_shortfall reports in [p_from, p_to) to its bucket, creating the bucket when absent. Adds a positive delta only, so it is idempotent and can never shrink a bucket whose source partition has been dropped. Run it as the usage-maintenance owner once the boundary is installed; see docs/reference/usage-metering.md.';

--
-- Name: rollup_bucket_key(jsonb, text); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.rollup_bucket_key(row_json jsonb, time_col text) RETURNS jsonb
    LANGUAGE sql IMMUTABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT jsonb_build_object(
        'period',          row_json -> time_col,
        'project_id',      row_json -> 'project_id',
        'model',           row_json -> 'model',
        'provider',        row_json -> 'provider',
        'organization_id', row_json -> 'organization_id',
        'team_id',         row_json -> 'team_id',
        'api_key_id',      row_json -> 'api_key_id');
$$;

--
-- Name: settled_usage_rollup_shortfall(timestamp with time zone, timestamp with time zone); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.settled_usage_rollup_shortfall(p_from timestamp with time zone, p_to timestamp with time zone) RETURNS TABLE(rollup text, bucket_start timestamp with time zone, user_id text, project_id text, model text, provider text, organization_id bigint, team_id bigint, api_key_id uuid, settled_rows bigint, missing_prompt bigint, missing_completion bigint, missing_total bigint, missing_requests bigint, missing_cost numeric)
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    SET "TimeZone" TO 'UTC'
    AS $$
    WITH src AS (
        SELECT date_trunc('hour', u.created_at)
                   + (floor(extract(minute FROM u.created_at) / 5) * interval '5 minutes')
                   AS bucket_time,
               DATE(u.created_at) AS usage_date,
               u.user_id::text AS user_id,
               COALESCE(u.project_id, '')::text AS project_id,
               u.model::text AS model,
               u.provider::text AS provider,
               COALESCE(u.organization_id, 0) AS organization_id,
               COALESCE(u.team_id, 0) AS team_id,
               COALESCE(u.api_key_id, '00000000-0000-0000-0000-000000000000') AS api_key_id,
               count(*) FILTER (WHERE u.settled_at IS NOT NULL) AS settled_rows,
               SUM(COALESCE(u.prompt_tokens, 0))::bigint AS prompt_tokens,
               SUM(COALESCE(u.completion_tokens, 0))::bigint AS completion_tokens,
               SUM(COALESCE(u.total_tokens, 0))::bigint AS total_tokens,
               count(*) AS requests,
               SUM(COALESCE(u.estimated_cost_usd, 0)) AS cost
          FROM {{SCHEMA}}.token_usage u
         WHERE u.created_at >= p_from
           AND u.created_at < p_to
         GROUP BY 1, 2, 3, 4, 5, 6, 7, 8, 9
    )
    SELECT 'token_usage_5min'::text, s.bucket_time, s.user_id, s.project_id, s.model,
           s.provider, s.organization_id, s.team_id, s.api_key_id, s.settled_rows,
           s.prompt_tokens - COALESCE(b.total_prompt_tokens, 0),
           s.completion_tokens - COALESCE(b.total_completion_tokens, 0),
           s.total_tokens - COALESCE(b.total_tokens, 0),
           s.requests - COALESCE(b.request_count, 0),
           s.cost - COALESCE(b.estimated_cost_usd, 0)
      FROM src s
      LEFT JOIN {{SCHEMA}}.token_usage_5min b
             ON b.bucket_time = s.bucket_time
            AND b.user_id = s.user_id
            AND b.project_id = s.project_id
            AND b.model = s.model
            AND b.provider = s.provider
            AND b.organization_id = s.organization_id
            AND b.team_id = s.team_id
            AND b.api_key_id = s.api_key_id
     WHERE s.settled_rows > 0
       AND (s.cost > COALESCE(b.estimated_cost_usd, 0)
            OR s.total_tokens > COALESCE(b.total_tokens, 0)
            OR s.requests > COALESCE(b.request_count, 0))
    UNION ALL
    SELECT 'token_usage_daily'::text, s.usage_date::timestamptz, s.user_id, s.project_id,
           s.model, s.provider, s.organization_id, s.team_id, s.api_key_id,
           SUM(s.settled_rows)::bigint,
           SUM(s.prompt_tokens)::bigint - COALESCE(max(d.total_prompt_tokens), 0),
           SUM(s.completion_tokens)::bigint - COALESCE(max(d.total_completion_tokens), 0),
           SUM(s.total_tokens)::bigint - COALESCE(max(d.total_tokens), 0),
           SUM(s.requests)::bigint - COALESCE(max(d.request_count), 0),
           SUM(s.cost) - COALESCE(max(d.estimated_cost_usd), 0)
      FROM src s
      LEFT JOIN {{SCHEMA}}.token_usage_daily d
             ON d.usage_date = s.usage_date
            AND d.user_id = s.user_id
            AND d.project_id = s.project_id
            AND d.model = s.model
            AND d.provider = s.provider
            AND d.organization_id = s.organization_id
            AND d.team_id = s.team_id
            AND d.api_key_id = s.api_key_id
     GROUP BY s.usage_date, s.user_id, s.project_id, s.model, s.provider,
              s.organization_id, s.team_id, s.api_key_id
    HAVING SUM(s.settled_rows) > 0
       AND (SUM(s.cost) > COALESCE(max(d.estimated_cost_usd), 0)
            OR SUM(s.total_tokens) > COALESCE(max(d.total_tokens), 0)
            OR SUM(s.requests) > COALESCE(max(d.request_count), 0));
$$;

--
-- Name: FUNCTION settled_usage_rollup_shortfall(p_from timestamp with time zone, p_to timestamp with time zone); Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON FUNCTION {{SCHEMA}}.settled_usage_rollup_shortfall(p_from timestamp with time zone, p_to timestamp with time zone) IS 'Key groups containing a SEALED token_usage row whose 5-minute or daily bucket is SHORT of its own source rows — the signature of a settlement whose charge never reached the aggregates (plan B2). Shortfall only: a bucket may legitimately outlive a dropped partition, so a negative difference is history rather than damage.';

--
-- Name: token_usage_created_at_frozen(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.token_usage_created_at_frozen() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION
            'token_usage %: created_at is this table''s PARTITION KEY as well as its '
            'rollup bucket key, so changing it moves the row between partitions and '
            'between buckets at once — the row cannot be moved between buckets',
            COALESCE(OLD.execution_id::text, OLD.id::text);
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: token_usage_rollup_fold_conserves(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.token_usage_rollup_fold_conserves() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    grown record;
    removed record;
    self_folds integer;
    -- The bucket minus the dimension this fold is allowed to move. user_id was
    -- never in the key; team_id is dropped here for the same reason.
    match_key jsonb := NEW.bucket_key - 'team_id';
BEGIN
    SELECT COALESCE(sum(d_prompt), 0) AS p, COALESCE(sum(d_completion), 0) AS c,
           COALESCE(sum(d_total), 0) AS t, COALESCE(sum(d_requests), 0) AS q,
           COALESCE(sum(d_cost), 0) AS k
      INTO grown
      FROM {{SCHEMA}}.token_usage_rollup_folds f
     WHERE f.fold_nonce = NEW.fold_nonce
       AND f.rollup_table = NEW.rollup_table
       AND f.bucket_key - 'team_id' = match_key
       AND f.movement = 'GROWTH';

    SELECT COALESCE(sum(d_prompt), 0) AS p, COALESCE(sum(d_completion), 0) AS c,
           COALESCE(sum(d_total), 0) AS t, COALESCE(sum(d_requests), 0) AS q,
           COALESCE(sum(d_cost), 0) AS k
      INTO removed
      FROM {{SCHEMA}}.token_usage_rollup_folds f
     WHERE f.fold_nonce = NEW.fold_nonce
       AND f.rollup_table = NEW.rollup_table
       AND f.bucket_key - 'team_id' = match_key
       AND f.movement = 'REMOVAL';

    IF grown.p <> removed.p OR grown.c <> removed.c OR grown.t <> removed.t
       OR grown.q <> removed.q OR grown.k <> removed.k THEN
        RAISE EXCEPTION
            '%: a fold must CONSERVE — on bucket % this transaction added (prompt %, '
            'completion %, total %, requests %, cost %) and removed (prompt %, '
            'completion %, total %, requests %, cost %). The usage-maintenance window '
            'exists to MOVE history between owners, not to change how much of it there '
            'is',
            NEW.rollup_table, NEW.bucket_key,
            grown.p, grown.c, grown.t, grown.q, grown.k,
            removed.p, removed.c, removed.t, removed.q, removed.k;
    END IF;

    -- AND THE TWO ENDS MUST BE DIFFERENT OWNERS. Without this, growing a bucket and
    -- then deleting that same bucket would balance against itself whenever its prior
    -- totals were zero: two halves that cancel and prove nothing about a move.
    --
    -- "Owner" is now the PAIR (user_id, team_id), because either one of them
    -- moving is a real move. Comparing user_id alone would have called a team
    -- move a self-fold the moment the match above stopped separating teams.
    -- team_id is read back out of bucket_key rather than added as a column: the
    -- recorded identity still carries it, so there is nothing to store twice.
    SELECT count(*) INTO self_folds
      FROM {{SCHEMA}}.token_usage_rollup_folds a
      JOIN {{SCHEMA}}.token_usage_rollup_folds b
        ON b.fold_nonce = a.fold_nonce
       AND b.rollup_table = a.rollup_table
       AND b.bucket_key - 'team_id' = a.bucket_key - 'team_id'
       AND b.user_id = a.user_id
       AND b.bucket_key -> 'team_id' IS NOT DISTINCT FROM a.bucket_key -> 'team_id'
       AND b.movement = 'REMOVAL'
     WHERE a.fold_nonce = NEW.fold_nonce
       AND a.rollup_table = NEW.rollup_table
       AND a.bucket_key - 'team_id' = match_key
       AND a.movement = 'GROWTH';
    IF self_folds > 0 THEN
        RAISE EXCEPTION
            '%: on bucket % the same owner is both the source and the destination of a '
            'fold; a fold moves usage BETWEEN owners, and a bucket balanced against '
            'itself proves nothing about where the usage went',
            NEW.rollup_table, NEW.bucket_key;
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: token_usage_rollup_folds_append_only(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.token_usage_rollup_folds_append_only() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    RAISE EXCEPTION
        'token_usage_rollup_folds is append-only: it is the proof that each fold '
        'conserved, and a proof that can be rewritten is not one';
END;
$$;

--
-- Name: token_usage_rollup_insert_is_derived(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.token_usage_rollup_insert_is_derived() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    IF pg_trigger_depth() <= 1 AND NOT {{SCHEMA}}.usage_rollup_write_declared() THEN
        RAISE EXCEPTION
            '%: rollup buckets are DERIVED from token_usage and cannot be written '
            'directly; a fabricated bucket becomes the base every later maintenance and '
            'every settlement correction adds its delta to. The batch writer declares '
            'itself with SET LOCAL tokamak.usage_rollup_write', TG_TABLE_NAME;
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: token_usage_rollup_key_frozen(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.token_usage_rollup_key_frozen() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    old_json jsonb := to_jsonb(OLD);
    new_json jsonb := to_jsonb(NEW);
    time_col text := CASE TG_TABLE_NAME
                          WHEN 'token_usage_5min' THEN 'bucket_time'
                          ELSE 'usage_date'
                     END;
    key_col text;
BEGIN
    -- THE PERIOD, THE PROJECT, THE MODEL, THE PROVIDER AND THE ORGANISATION ARE FROZEN
    -- OUTRIGHT — not "unless declared". The merge re-points a bucket's OWNER and
    -- nothing else (legacy_merge.go §4), so nothing in this system has a reason to
    -- change them, and leaving them inside the window let one bearer of a flag rewrite
    -- what period or which model a customer's usage was recorded against.
    FOREACH key_col IN ARRAY ARRAY['project_id', 'model', 'provider',
                                   'organization_id', time_col]
    LOOP
        IF (new_json -> key_col) IS DISTINCT FROM (old_json -> key_col) THEN
            RAISE EXCEPTION
                '%: a rollup bucket''s identity (%) is what the INSERT triggers and the '
                'settlement''s cost correction find it by; moving it leaves the original '
                'key missing, which makes every later correction raise and holds a '
                'customer''s credit over an analytics row', TG_TABLE_NAME, key_col;
        END IF;
    END LOOP;

    -- The owner is the one dimension the merge moves, so it is the one the window
    -- opens — and only the window.
    IF NEW.user_id IS DISTINCT FROM OLD.user_id
       AND NOT {{SCHEMA}}.usage_maintenance_declared() THEN
        RAISE EXCEPTION
            '%: a rollup bucket''s identity (user_id) is what the INSERT triggers and the '
            'settlement''s cost correction find it by; moving it leaves the original key '
            'missing, which makes every later correction raise and holds a customer''s '
            'credit over an analytics row', TG_TABLE_NAME;
    END IF;

    -- AND THE TOTALS ARE MAINTAINED, NOT EDITED.
    --
    -- pg_trigger_depth() is what tells the two apart: an update issued by the
    -- token_usage triggers arrives nested (depth > 1) while a hand-run UPDATE arrives
    -- at depth 1. Without that distinction a caller could silently rewrite a
    -- customer's analytics and every later settlement correction would add its delta
    -- to an already-corrupt total.
    --
    -- The window does NOT lift this rule; it weakens it in one direction. The merge's
    -- only value change is a FOLD — dst := dst + src, followed by the source's removal
    -- — so a total may grow inside the window and may never shrink. Erasure is the loss
    -- that matters here, and this is the half of it a migration can actually refuse.
    IF pg_trigger_depth() <= 1 THEN
        IF {{SCHEMA}}.usage_maintenance_declared() THEN
            IF COALESCE(NEW.estimated_cost_usd, 0) < COALESCE(OLD.estimated_cost_usd, 0)
               OR NEW.total_tokens < OLD.total_tokens
               OR NEW.total_prompt_tokens < OLD.total_prompt_tokens
               OR NEW.total_completion_tokens < OLD.total_completion_tokens
               OR NEW.request_count < OLD.request_count THEN
                RAISE EXCEPTION
                    '%: the usage-maintenance window FOLDS one bucket into another, so a '
                    'total may only grow inside it; this update reduces one, which erases '
                    'usage rather than moving it', TG_TABLE_NAME;
            END IF;
            -- The growth half of the fold, recorded so section 13's deferred check can
            -- require it to equal a removal exactly. "May grow" is row-local and says
            -- nothing about where the usage came from; this is what ties the two ends
            -- of the move together.
            IF NEW.total_prompt_tokens <> OLD.total_prompt_tokens
               OR NEW.total_completion_tokens <> OLD.total_completion_tokens
               OR NEW.total_tokens <> OLD.total_tokens
               OR NEW.request_count <> OLD.request_count
               OR COALESCE(NEW.estimated_cost_usd, 0)
                  IS DISTINCT FROM COALESCE(OLD.estimated_cost_usd, 0) THEN
                INSERT INTO {{SCHEMA}}.token_usage_rollup_folds
                    (rollup_table, bucket_key, movement, user_id,
                     d_prompt, d_completion, d_total, d_requests, d_cost)
                VALUES (TG_TABLE_NAME,
                        {{SCHEMA}}.rollup_bucket_key(new_json, time_col),
                        'GROWTH', NEW.user_id,
                        NEW.total_prompt_tokens - OLD.total_prompt_tokens,
                        NEW.total_completion_tokens - OLD.total_completion_tokens,
                        NEW.total_tokens - OLD.total_tokens,
                        NEW.request_count - OLD.request_count,
                        COALESCE(NEW.estimated_cost_usd, 0)
                            - COALESCE(OLD.estimated_cost_usd, 0));
            END IF;
        -- THE DECLARED ROLLUP WRITE, and it must be permitted here as well as on the
        -- INSERT. This is the second half of the same 000064 problem, and covering
        -- only the insert covered almost nothing: the batch writer emits
        -- `INSERT ... ON CONFLICT DO UPDATE`, so it creates a bucket exactly once
        -- and UPDATES it on every subsequent write in that five-minute window. A
        -- guard that allowed the create and refused the update failed every write
        -- after the first — which in production is nearly all of them.
        --
        -- IT STILL MAY ONLY GROW. A declared write adds a delta; it never reduces a
        -- total, because a settlement correction later adds its own delta to
        -- whatever is stored and a shrunken base silently understates the charge.
        -- So the declaration buys the upsert its update and nothing else.
        ELSIF {{SCHEMA}}.usage_rollup_write_declared() THEN
            IF COALESCE(NEW.estimated_cost_usd, 0) < COALESCE(OLD.estimated_cost_usd, 0)
               OR NEW.total_tokens < OLD.total_tokens
               OR NEW.total_prompt_tokens < OLD.total_prompt_tokens
               OR NEW.total_completion_tokens < OLD.total_completion_tokens
               OR NEW.request_count < OLD.request_count THEN
                RAISE EXCEPTION
                    '%: a declared rollup write may only ADD to a bucket; this update '
                    'reduces a total, which erases usage rather than accumulating it',
                    TG_TABLE_NAME;
            END IF;
        ELSIF NEW.estimated_cost_usd IS DISTINCT FROM OLD.estimated_cost_usd
           OR NEW.total_tokens IS DISTINCT FROM OLD.total_tokens
           OR NEW.total_prompt_tokens IS DISTINCT FROM OLD.total_prompt_tokens
           OR NEW.total_completion_tokens IS DISTINCT FROM OLD.total_completion_tokens
           OR NEW.request_count IS DISTINCT FROM OLD.request_count THEN
            RAISE EXCEPTION
                '%: these totals are maintained by the application''s declared rollup '
                'write and cannot be edited directly; a later settlement correction '
                'would add its delta to whatever was written here', TG_TABLE_NAME;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: token_usage_rollup_no_delete(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.token_usage_rollup_no_delete() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    time_col text := CASE TG_TABLE_NAME
                          WHEN 'token_usage_5min' THEN 'bucket_time'
                          ELSE 'usage_date'
                     END;
BEGIN
    -- The legacy-user merge removes a source bucket AFTER adding its totals into the
    -- destination, which keeps every aggregate correct. See usage_maintenance_declared.
    --
    -- THE REMOVAL IS RECORDED AND MATCHED AT COMMIT (section 13). "A sibling exists"
    -- was the first shape of this check and it proved nothing: it permitted deleting a
    -- source whose destination had never absorbed it. What has to hold is conservation
    -- — the destination grew by exactly what this row held — and that is a property of
    -- the transaction rather than of the row, so it is checked where the transaction
    -- ends.
    IF {{SCHEMA}}.usage_maintenance_declared() THEN
        INSERT INTO {{SCHEMA}}.token_usage_rollup_folds
            (rollup_table, bucket_key, movement, user_id,
             d_prompt, d_completion, d_total, d_requests, d_cost)
        VALUES (TG_TABLE_NAME,
                {{SCHEMA}}.rollup_bucket_key(to_jsonb(OLD), time_col),
                'REMOVAL', OLD.user_id,
                OLD.total_prompt_tokens, OLD.total_completion_tokens, OLD.total_tokens,
                OLD.request_count, COALESCE(OLD.estimated_cost_usd, 0));
        RETURN OLD;
    END IF;
    RAISE EXCEPTION
        '%: rollup buckets are derived from token_usage by INSERT triggers and cannot be '
        'recomputed, so deleting one silently understates every total that reads it — and '
        'a settlement correcting a cost into a missing bucket is refused, which would hold '
        'a customer''s credit over an analytics row', TG_TABLE_NAME;
END;
$$;

--
-- Name: token_usage_seal_is_earned(timestamp with time zone, uuid, numeric, bigint); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.token_usage_seal_is_earned(sealed timestamp with time zone, execution uuid, charge numeric, row_id bigint) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    settled_charge numeric;
BEGIN
    IF sealed IS NULL THEN
        RETURN;
    END IF;
    IF execution IS NULL THEN
        RAISE EXCEPTION
            'token_usage %: a settled row must carry the execution id its settlement is '
            'keyed on (A0 EX-3)', row_id;
    END IF;
    SELECT r.customer_charge INTO settled_charge
      FROM {{SCHEMA}}.billing_settlement_resolutions r
     WHERE r.execution_id = execution;
    IF NOT FOUND THEN
        RAISE EXCEPTION
            'token_usage %: this row claims to be settled and execution % has no settlement '
            'resolution; a false seal freezes the row against the very correction a real '
            'settlement would make', row_id, execution;
    END IF;
    -- AND THE CHARGE HAS TO BE THE SETTLED ONE. The seal makes the row immutable, so
    -- admitting a wrong or NULL cost here creates a permanently inconsistent financial
    -- record that ordinary settlement code can no longer repair — AT-30's "usage.cost
    -- IS the customer charge", enforced where it cannot be skipped rather than only
    -- reported by the reconciler afterwards.
    IF charge IS DISTINCT FROM settled_charge THEN
        RAISE EXCEPTION
            'token_usage %: this row seals a cost of % while its settlement charged %; '
            'AT-30 makes usage.cost the customer charge, and the seal would freeze the '
            'disagreement', row_id, COALESCE(charge::text, 'NULL'), settled_charge;
    END IF;
END;
$$;

--
-- Name: token_usage_seal_on_insert(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.token_usage_seal_on_insert() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    PERFORM {{SCHEMA}}.token_usage_seal_is_earned(NEW.settled_at, NEW.execution_id,
        NEW.estimated_cost_usd, NEW.id);
    RETURN NEW;
END;
$$;

--
-- Name: token_usage_settled_is_sealed(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.token_usage_settled_is_sealed() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    -- The legacy-user merge re-points a duplicate account's history onto the real
    -- one, rollups included. It changes WHO a row is attributed to and never what it
    -- cost — so that is ALL the declaration lets it do, even on a sealed row. A
    -- DELETE is never permitted by it: the merge moves rows, it does not remove them.
    IF TG_OP = 'UPDATE' AND {{SCHEMA}}.usage_maintenance_declared() THEN
        IF {{SCHEMA}}.usage_row_change_is_ownership_only(OLD, NEW) THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION
            'token_usage %: the usage-maintenance window re-points a row''s OWNER and '
            'nothing else; this update also changes its cost, its counts, its execution '
            'id or its seal', OLD.id;
    END IF;

    IF TG_OP = 'DELETE' THEN
        IF OLD.settled_at IS NOT NULL THEN
            RAISE EXCEPTION
                'token_usage %: this row carries the customer charge of a settled billing '
                'attempt (AT-30) and is part of the financial record; deleting it removes '
                'the charge from the customer''s view and from two rollups that cannot be '
                'recomputed', OLD.id;
        END IF;
        -- An UNSETTLED row belonging to a live billable attempt is not deletable
        -- either: losing it strands the settlement that is going to adopt it, and the
        -- window where that matters is exactly the one a resolution-existence check
        -- could not see.
        IF OLD.execution_id IS NOT NULL AND EXISTS (
            SELECT 1 FROM {{SCHEMA}}.billing_attempts a
             WHERE a.execution_id = OLD.execution_id
               AND a.state NOT IN ('CANCELLED')
        ) THEN
            RAISE EXCEPTION
                'token_usage %: this row belongs to billing attempt %, which is still '
                'resolvable; deleting it now strands the settlement that will adopt it',
                OLD.id, OLD.execution_id;
        END IF;
        RETURN OLD;
    END IF;

    -- UPDATE. The one permitted transition is the settlement sealing the row.
    IF OLD.settled_at IS NOT NULL THEN
        RAISE EXCEPTION
            'token_usage %: this row was sealed by a settlement at % and its financial and '
            'evidence columns are immutable; the resolution and its envelope record the '
            'same charge, and reconciliation runs forward from a watermark so a later '
            'rewrite would never be re-examined', OLD.id, OLD.settled_at;
    END IF;
    PERFORM {{SCHEMA}}.token_usage_seal_is_earned(NEW.settled_at, NEW.execution_id,
        NEW.estimated_cost_usd, NEW.id);
    RETURN NEW;
END;
$$;

--
-- Name: token_usage_settled_rollup_fold(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.token_usage_settled_rollup_fold() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    SET "TimeZone" TO 'UTC'
    AS $$
DECLARE
    bucket TIMESTAMP WITH TIME ZONE;
BEGIN
    -- An UNSEALED row is analytics, and analytics is the batch writer's job. This
    -- is the whole scope of the trigger: the rows a settlement writes itself.
    IF NEW.settled_at IS NULL THEN
        RETURN NULL;
    END IF;
    -- A declared rollup writer folds its own rows. See the header.
    IF {{SCHEMA}}.usage_rollup_write_declared() THEN
        RETURN NULL;
    END IF;
    -- And the usage-maintenance window is re-keying buckets by hand; it accounts
    -- for its own movements in token_usage_rollup_folds and a fold from here
    -- would not conserve.
    IF {{SCHEMA}}.usage_maintenance_declared() THEN
        RETURN NULL;
    END IF;

    -- THE ARITHMETIC IS record_usage_batch'S, COLUMN FOR COLUMN — same
    -- five-minute floor, same COALESCE defaults, same eight-column conflict
    -- target. A settlement's row has to land in the bucket the batch writer
    -- would have created for it, because the corrector in section 1 looks the
    -- bucket up by that key on every later cost change.
    bucket := date_trunc('hour', NEW.created_at) +
              (floor(extract(minute from NEW.created_at) / 5) * interval '5 minutes');

    INSERT INTO {{SCHEMA}}.token_usage_5min (
        bucket_time, user_id, project_id, model, provider, organization_id, team_id, api_key_id,
        total_prompt_tokens, total_completion_tokens, total_tokens,
        request_count, estimated_cost_usd, updated_at)
    VALUES (bucket, NEW.user_id, COALESCE(NEW.project_id, ''), NEW.model, NEW.provider,
            COALESCE(NEW.organization_id, 0), COALESCE(NEW.team_id, 0),
            COALESCE(NEW.api_key_id, '00000000-0000-0000-0000-000000000000'),
            COALESCE(NEW.prompt_tokens, 0), COALESCE(NEW.completion_tokens, 0),
            COALESCE(NEW.total_tokens, 0),
            1, COALESCE(NEW.estimated_cost_usd, 0), NOW())
    ON CONFLICT (bucket_time, user_id, project_id, model, provider, organization_id,
                 team_id, api_key_id)
    DO UPDATE SET
        total_prompt_tokens = {{SCHEMA}}.token_usage_5min.total_prompt_tokens
                              + EXCLUDED.total_prompt_tokens,
        total_completion_tokens = {{SCHEMA}}.token_usage_5min.total_completion_tokens
                                  + EXCLUDED.total_completion_tokens,
        total_tokens = {{SCHEMA}}.token_usage_5min.total_tokens + EXCLUDED.total_tokens,
        request_count = {{SCHEMA}}.token_usage_5min.request_count + EXCLUDED.request_count,
        estimated_cost_usd = {{SCHEMA}}.token_usage_5min.estimated_cost_usd
                             + EXCLUDED.estimated_cost_usd,
        updated_at = NOW();

    INSERT INTO {{SCHEMA}}.token_usage_daily (
        usage_date, user_id, project_id, model, provider, organization_id, team_id, api_key_id,
        total_prompt_tokens, total_completion_tokens, total_tokens,
        request_count, estimated_cost_usd, updated_at)
    VALUES (DATE(NEW.created_at), NEW.user_id, COALESCE(NEW.project_id, ''), NEW.model,
            NEW.provider,
            COALESCE(NEW.organization_id, 0), COALESCE(NEW.team_id, 0),
            COALESCE(NEW.api_key_id, '00000000-0000-0000-0000-000000000000'),
            COALESCE(NEW.prompt_tokens, 0), COALESCE(NEW.completion_tokens, 0),
            COALESCE(NEW.total_tokens, 0),
            1, COALESCE(NEW.estimated_cost_usd, 0), NOW())
    ON CONFLICT (usage_date, user_id, project_id, model, provider, organization_id,
                 team_id, api_key_id)
    DO UPDATE SET
        total_prompt_tokens = {{SCHEMA}}.token_usage_daily.total_prompt_tokens
                              + EXCLUDED.total_prompt_tokens,
        total_completion_tokens = {{SCHEMA}}.token_usage_daily.total_completion_tokens
                                  + EXCLUDED.total_completion_tokens,
        total_tokens = {{SCHEMA}}.token_usage_daily.total_tokens + EXCLUDED.total_tokens,
        request_count = {{SCHEMA}}.token_usage_daily.request_count + EXCLUDED.request_count,
        estimated_cost_usd = {{SCHEMA}}.token_usage_daily.estimated_cost_usd
                             + EXCLUDED.estimated_cost_usd,
        updated_at = NOW();

    RETURN NULL;
END;
$$;

--
-- Name: FUNCTION token_usage_settled_rollup_fold(); Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON FUNCTION {{SCHEMA}}.token_usage_settled_rollup_fold() IS 'Folds a SETTLED token_usage row into token_usage_5min and token_usage_daily. The settlement writes its own row (AT-30 makes usage.cost the customer charge, so it cannot go through the batch writer, which re-rates), and since 000064 nothing else would have folded it — every credit-gated request was missing from both aggregates. Stands down when a rollup write is declared, so the batch writer keeps folding its own rows.';

--
-- Name: trust_plane_bump_org(bigint, boolean, boolean); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.trust_plane_bump_org(p_org_id bigint, p_bump_permission boolean, p_bump_policy boolean) RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF p_org_id IS NULL THEN
        RETURN;
    END IF;

    UPDATE {{SCHEMA}}.organizations
       SET permission_version = CASE
                WHEN p_bump_permission THEN COALESCE(permission_version, 1) + 1
                ELSE COALESCE(permission_version, 1)
            END,
           policy_version = CASE
                WHEN p_bump_policy THEN COALESCE(policy_version, 1) + 1
                ELSE COALESCE(policy_version, 1)
            END
     WHERE id = p_org_id;
END;
$$;

--
-- Name: trust_plane_org_member_version_trigger(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.trust_plane_org_member_version_trigger() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF pg_trigger_depth() > 1 THEN
        IF TG_OP = 'DELETE' THEN
            RETURN OLD;
        END IF;
        RETURN NEW;
    END IF;

    IF TG_OP = 'INSERT' THEN
        PERFORM {{SCHEMA}}.trust_plane_bump_org(NEW.organization_id, true, false);
    ELSIF TG_OP = 'DELETE' THEN
        PERFORM {{SCHEMA}}.trust_plane_bump_org(OLD.organization_id, true, false);
    ELSE
        PERFORM {{SCHEMA}}.trust_plane_bump_org(NEW.organization_id, true, false);
        IF OLD.organization_id IS DISTINCT FROM NEW.organization_id THEN
            PERFORM {{SCHEMA}}.trust_plane_bump_org(OLD.organization_id, true, false);
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;

--
-- Name: uninstall_usage_maintenance_boundary(name, name); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.uninstall_usage_maintenance_boundary(owner_role name, runtime_role name) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    part text;
    guard oid;
    sig text;
    binding text;
    tbl text;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = runtime_role) THEN
        RAISE EXCEPTION
            'uninstall_usage_maintenance_boundary: role % does not exist', runtime_role;
    END IF;
    EXECUTE format('GRANT USAGE, CREATE ON SCHEMA {{SCHEMA}} TO %I', runtime_role);
    FOREACH tbl IN ARRAY {{SCHEMA}}.usage_maintenance_tables()
    LOOP
        EXECUTE format('ALTER TABLE {{SCHEMA}}.%I OWNER TO %I', tbl, runtime_role);
        EXECUTE format('GRANT ALL ON TABLE {{SCHEMA}}.%I TO %I', tbl, runtime_role);
    END LOOP;
    FOR part IN
        SELECT c.relname
          FROM pg_inherits i
          JOIN pg_class c ON c.oid = i.inhrelid
          JOIN pg_class par ON par.oid = i.inhparent
          JOIN pg_namespace n ON n.oid = par.relnamespace
         WHERE n.nspname = '{{SCHEMA}}'
           AND par.relname = ANY ({{SCHEMA}}.usage_maintenance_tables())
    LOOP
        EXECUTE format('ALTER TABLE {{SCHEMA}}.%I OWNER TO %I', part, runtime_role);
        EXECUTE format('GRANT ALL ON TABLE {{SCHEMA}}.%I TO %I', part, runtime_role);
    END LOOP;
    FOREACH sig IN ARRAY {{SCHEMA}}.usage_maintenance_guard_functions()
    LOOP
        guard := {{SCHEMA}}.usage_maintenance_guard_oid(sig);
        CONTINUE WHEN guard IS NULL;
        EXECUTE format('ALTER FUNCTION %s OWNER TO %I', guard::regprocedure, runtime_role);
        IF sig = ANY ({{SCHEMA}}.usage_maintenance_definer_functions()) THEN
            IF sig = 'merge_legacy_user_usage(text,text)' THEN
                EXECUTE format(
                    'ALTER FUNCTION %s SECURITY DEFINER SET search_path = pg_catalog, pg_temp',
                    guard::regprocedure);
                BEGIN
                    EXECUTE format(
                        'ALTER FUNCTION %s SET tokamak.usage_maintenance = ''on''',
                        guard::regprocedure);
                EXCEPTION WHEN insufficient_privilege THEN
                    RAISE WARNING 'migration 000093: could not attach tokamak.usage_maintenance to %; callers must declare it (%)', guard::regprocedure, SQLERRM;
                END;
                EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO %I',
                               guard::regprocedure, runtime_role);
            ELSE
                EXECUTE format('ALTER FUNCTION %s SECURITY INVOKER', guard::regprocedure);
                EXECUTE format('ALTER FUNCTION %s SET search_path = pg_catalog, pg_temp',
                               guard::regprocedure);
                EXECUTE format('GRANT EXECUTE ON FUNCTION %s TO PUBLIC', guard::regprocedure);
            END IF;
        END IF;
    END LOOP;
    FOREACH binding IN ARRAY {{SCHEMA}}.usage_maintenance_guard_triggers()
    LOOP
        EXECUTE format('ALTER TABLE {{SCHEMA}}.%I ENABLE TRIGGER %I',
                       split_part(binding, ':', 1), split_part(binding, ':', 2));
    END LOOP;
    RAISE WARNING
        'the usage-maintenance boundary is OFF: % owns the usage record again and '
        'tokamak.usage_maintenance is a bearer flag once more. Re-run '
        'install_usage_maintenance_boundary(%L, %L) when the migration window closes',
        runtime_role, owner_role, runtime_role;
END;
$$;

--
-- Name: update_token_usage_5min(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.update_token_usage_5min() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    bucket TIMESTAMP WITH TIME ZONE;
    cost NUMERIC(24,12);
BEGIN
    -- Calculate 5-minute bucket: floor to nearest 5-minute interval
    bucket := date_trunc('hour', NEW.created_at) +
              (floor(extract(minute from NEW.created_at) / 5) * interval '5 minutes');

    cost := COALESCE(NEW.estimated_cost_usd, 0);

    INSERT INTO {{SCHEMA}}.token_usage_5min (
        bucket_time, user_id, project_id, model, provider, organization_id,
        total_prompt_tokens, total_completion_tokens, total_tokens,
        request_count, estimated_cost_usd, updated_at
    )
    VALUES (
        bucket,
        NEW.user_id,
        COALESCE(NEW.project_id, ''),
        NEW.model,
        NEW.provider,
        COALESCE(NEW.organization_id, 0),
        NEW.prompt_tokens,
        NEW.completion_tokens,
        NEW.total_tokens,
        1,
        cost,
        NOW()
    )
    ON CONFLICT (bucket_time, user_id, project_id, model, provider, organization_id)
    DO UPDATE SET
        total_prompt_tokens = {{SCHEMA}}.token_usage_5min.total_prompt_tokens + EXCLUDED.total_prompt_tokens,
        total_completion_tokens = {{SCHEMA}}.token_usage_5min.total_completion_tokens + EXCLUDED.total_completion_tokens,
        total_tokens = {{SCHEMA}}.token_usage_5min.total_tokens + EXCLUDED.total_tokens,
        request_count = {{SCHEMA}}.token_usage_5min.request_count + 1,
        estimated_cost_usd = {{SCHEMA}}.token_usage_5min.estimated_cost_usd + EXCLUDED.estimated_cost_usd,
        updated_at = NOW();

    RETURN NEW;
END;
$$;

--
-- Name: update_token_usage_daily(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.update_token_usage_daily() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    INSERT INTO {{SCHEMA}}.token_usage_daily (
        usage_date, user_id, project_id, model, provider, organization_id,
        total_prompt_tokens, total_completion_tokens, total_tokens,
        request_count, estimated_cost_usd, updated_at
    )
    VALUES (
        DATE(NEW.created_at),
        NEW.user_id,
        COALESCE(NEW.project_id, ''),
        NEW.model,
        NEW.provider,
        COALESCE(NEW.organization_id, 0),
        NEW.prompt_tokens,
        NEW.completion_tokens,
        NEW.total_tokens,
        1,
        COALESCE(NEW.estimated_cost_usd, 0),
        NOW()
    )
    ON CONFLICT (usage_date, user_id, project_id, model, provider, organization_id)
    DO UPDATE SET
        total_prompt_tokens = {{SCHEMA}}.token_usage_daily.total_prompt_tokens + EXCLUDED.total_prompt_tokens,
        total_completion_tokens = {{SCHEMA}}.token_usage_daily.total_completion_tokens + EXCLUDED.total_completion_tokens,
        total_tokens = {{SCHEMA}}.token_usage_daily.total_tokens + EXCLUDED.total_tokens,
        request_count = {{SCHEMA}}.token_usage_daily.request_count + 1,
        estimated_cost_usd = {{SCHEMA}}.token_usage_daily.estimated_cost_usd + EXCLUDED.estimated_cost_usd,
        updated_at = NOW();

    RETURN NEW;
END;
$$;

--
-- Name: update_updated_at_column(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.update_updated_at_column() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    NEW.updated_at = NOW();
    RETURN NEW;
END;
$$;

--
-- Name: usage_fold_nonce(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.usage_fold_nonce() RETURNS text
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    n text;
BEGIN
    n := NULLIF(current_setting('tokamak.usage_fold_nonce', true), '');
    IF n IS NULL THEN
        n := gen_random_uuid()::text;
        PERFORM set_config('tokamak.usage_fold_nonce', n, true);
    END IF;
    RETURN n;
END;
$$;

--
-- Name: usage_maintenance_boundary(name); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.usage_maintenance_boundary(runtime_role name DEFAULT NULL::name) RETURNS TABLE(check_name text, holds boolean, detail text)
    LANGUAGE plpgsql STABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    owner_role name := {{SCHEMA}}.usage_maintenance_owner();
    rt name := COALESCE(runtime_role, current_user);
    guard_names text[];
    merge_oid oid := to_regprocedure('{{SCHEMA}}.merge_legacy_user_usage(text,text)')::oid;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = rt) THEN
        RETURN QUERY SELECT 'runtime_role_exists'::text, false,
            format('no role named %L', rt);
        RETURN;
    END IF;

    RETURN QUERY SELECT 'merge_procedure_installed'::text, owner_role IS NOT NULL,
        COALESCE(format('owned by %s', quote_ident(owner_role)),
                 'merge_legacy_user_usage(text,text) is missing');
    IF owner_role IS NULL THEN
        RETURN;
    END IF;

    -- ── The roles.
    --
    -- ONE PREDICATE, applied to the runtime and to everything it can become.
    -- The first version asked in detail about the runtime and in a narrower form
    -- about assumable roles, and the narrow copy is where the holes were: it
    -- skipped superusers, looked at three tables instead of four, and never
    -- asked about the schema. Two copies of a security predicate diverge.
    RETURN QUERY SELECT 'runtime_holds_no_maintenance'::text,
        {{SCHEMA}}.usage_maintenance_capability(rt) IS NULL,
        COALESCE({{SCHEMA}}.usage_maintenance_capability(rt), 'holds nothing that matters');

    RETURN QUERY SELECT 'runtime_is_not_the_owner'::text, rt <> owner_role,
        format('runtime=%s owner=%s', quote_ident(rt), quote_ident(owner_role));

    -- 'MEMBER', NOT 'USAGE'. USAGE asks whether the owner's privileges are
    -- available WITHOUT SET ROLE, which is false for a NOINHERIT membership and
    -- for PostgreSQL 16's `GRANT … WITH INHERIT FALSE, SET TRUE` — either of
    -- which can still SET ROLE into the owner. On 16+ there is a narrower
    -- `SET` privilege that answers SET ROLE exactly; MEMBER is used instead
    -- because it is CONSERVATIVE — it is true whenever SET is, and refusing a
    -- membership that could not actually SET ROLE costs an operator one revoke
    -- while the converse costs the boundary.
    RETURN QUERY SELECT 'runtime_cannot_assume_owner'::text,
        NOT pg_has_role(rt, owner_role, 'MEMBER'),
        format('%s %s a member of %s', quote_ident(rt),
               CASE WHEN pg_has_role(rt, owner_role, 'MEMBER') THEN 'IS' ELSE 'is not' END,
               quote_ident(owner_role));

    RETURN QUERY
        SELECT 'no_assumable_role_holds_maintenance'::text,
               COALESCE(bool_and({{SCHEMA}}.usage_maintenance_capability(r.rolname) IS NULL),
                        true),
               COALESCE(string_agg(format('%s: %s', quote_ident(r.rolname),
                                          {{SCHEMA}}.usage_maintenance_capability(r.rolname)),
                                   '; ' ORDER BY r.rolname)
                        FILTER (WHERE {{SCHEMA}}.usage_maintenance_capability(r.rolname) IS NOT NULL),
                        'no role the runtime can become holds the maintenance')
          FROM pg_roles r
         WHERE r.rolname <> rt
           AND pg_has_role(rt, r.oid, 'MEMBER');

    -- ── Ownership, which is what stops a revoke from being undone by the party
    -- it was aimed at.
    RETURN QUERY
        SELECT 'usage_tables_owned_by_boundary'::text,
               COALESCE(bool_and(pg_get_userbyid(c.relowner) = owner_role), false)
               AND count(*) = array_length({{SCHEMA}}.usage_maintenance_tables(), 1),
               COALESCE(string_agg(format('%s=%s', c.relname,
                                          quote_ident(pg_get_userbyid(c.relowner))),
                                   ', ' ORDER BY c.relname),
                        'the usage tables are missing')
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = '{{SCHEMA}}'
           AND c.relname = ANY ({{SCHEMA}}.usage_maintenance_tables());

    -- Every guard must EXIST, at the exact signature, owned by the boundary.
    --
    -- `count(p.oid)`, not `count(*)`: the LEFT JOIN contributes one row per
    -- ARRAY ITEM whether or not it resolved, so `count(*)` counts the list back
    -- to itself and proves nothing about the catalog.
    RETURN QUERY
        SELECT 'usage_guards_present_and_owned'::text,
               count(p.oid) = array_length({{SCHEMA}}.usage_maintenance_guard_functions(), 1)
               AND COALESCE(bool_and(pg_get_userbyid(p.proowner) = owner_role), false),
               COALESCE(string_agg(
                   CASE WHEN p.oid IS NULL THEN g.sig || '=MISSING'
                        WHEN pg_get_userbyid(p.proowner) <> owner_role
                             THEN g.sig || '=' || quote_ident(pg_get_userbyid(p.proowner))
                   END, ', ' ORDER BY g.sig), 'all present and owned')
          FROM unnest({{SCHEMA}}.usage_maintenance_guard_functions()) AS g(sig)
          LEFT JOIN pg_proc p ON p.oid = {{SCHEMA}}.usage_maintenance_guard_oid(g.sig);

    -- AND EVERY GUARD MUST CARRY THE PINNED PATH. The four that execute as the
    -- owner are checked in more detail below; this covers the rest, which run in
    -- the runtime's own context and would otherwise resolve their unqualified
    -- pg_catalog calls through a search_path the runtime controls.
    RETURN QUERY
        SELECT 'usage_guards_are_pathsafe'::text,
               count(p.oid) = array_length({{SCHEMA}}.usage_maintenance_guard_functions(), 1)
               AND COALESCE(bool_and(p.proconfig IS NOT NULL
                                     AND 'search_path=pg_catalog, pg_temp' = ANY (p.proconfig)),
                            false),
               COALESCE(string_agg(g.sig || '=' ||
                            COALESCE(array_to_string(p.proconfig, ' '), '(no pinned path)'),
                            ', ' ORDER BY g.sig)
                        FILTER (WHERE p.oid IS NULL
                                   OR p.proconfig IS NULL
                                   OR NOT 'search_path=pg_catalog, pg_temp' = ANY (p.proconfig)),
                        'every guard resolves through pg_catalog only')
          FROM unnest({{SCHEMA}}.usage_maintenance_guard_functions()) AS g(sig)
          LEFT JOIN pg_proc p ON p.oid = {{SCHEMA}}.usage_maintenance_guard_oid(g.sig);

    -- Two signatures resolving to one function would let the count above pass
    -- with a guard missing.
    RETURN QUERY
        SELECT 'guard_signatures_are_distinct'::text,
               count(DISTINCT g.sig) = array_length(
                   {{SCHEMA}}.usage_maintenance_guard_functions(), 1),
               'the guard list must not repeat a signature'
          FROM unnest({{SCHEMA}}.usage_maintenance_guard_functions()) AS g(sig);

    -- AND NO OTHER FUNCTION MAY CARRY A GUARD'S NAME. An overload is how a
    -- runtime gets its own code marked SECURITY DEFINER and owned by the
    -- maintenance role.
    SELECT array_agg(DISTINCT split_part(sig, '(', 1))
      INTO guard_names
      FROM unnest({{SCHEMA}}.usage_maintenance_guard_functions()) AS g(sig);
    RETURN QUERY
        SELECT 'no_unexpected_guard_overloads'::text, count(*) = 0,
               COALESCE(string_agg(p.oid::regprocedure::text, ', '),
                        'no overloads')
          FROM pg_proc p
          JOIN pg_namespace n ON n.oid = p.pronamespace
         WHERE n.nspname = '{{SCHEMA}}'
           AND p.proname = ANY (guard_names)
           AND NOT EXISTS (
               SELECT 1 FROM unnest({{SCHEMA}}.usage_maintenance_guard_functions()) AS g(sig)
                WHERE {{SCHEMA}}.usage_maintenance_guard_oid(g.sig) = p.oid);

    -- ── The FOUR functions that execute as the owner. They are the escalation
    -- surface, so what they are and what they trust is checked, not assumed.
    --
    -- A LEFT JOIN from the signature list, not an inner one: an inner join lets
    -- this check pass on the remaining rows when a writer is missing entirely,
    -- which is the state in which it means least.
    --
    -- merge_legacy_user_usage is in here now. It was omitted, and it is the one
    -- of the four a caller can invoke DIRECTLY — so a lost `SECURITY DEFINER`,
    -- a reset search_path or a PUBLIC execute grant on it is worth more to an
    -- attacker than on the three that are only reachable through a trigger.
    RETURN QUERY
        SELECT 'owner_executed_functions_are_pathsafe'::text,
               count(p.oid) = array_length({{SCHEMA}}.usage_maintenance_definer_functions(), 1)
               AND COALESCE(bool_and(
                   p.prosecdef
                   AND p.proconfig IS NOT NULL
                   AND 'search_path=pg_catalog, pg_temp' = ANY (p.proconfig)
                   AND NOT has_function_privilege('public', p.oid, 'EXECUTE')), false),
               COALESCE(string_agg(
                   CASE WHEN p.oid IS NULL THEN d.sig || '=MISSING'
                        ELSE format('%s secdef=%s path=%s public_exec=%s',
                                    p.oid::regprocedure, p.prosecdef,
                                    COALESCE(array_to_string(p.proconfig, ' '), '(none)'),
                                    has_function_privilege('public', p.oid, 'EXECUTE'))
                   END, ', ' ORDER BY d.sig), 'none resolved')
          FROM unnest({{SCHEMA}}.usage_maintenance_definer_functions()) AS d(sig)
          LEFT JOIN pg_proc p ON p.oid = {{SCHEMA}}.usage_maintenance_guard_oid(d.sig);

    -- The merge procedure carries one more thing the others do not: the
    -- declaration itself. Without it the window never opens and the merge fails
    -- closed, which is safe — but silently, at 3am, on a support ticket.
    RETURN QUERY SELECT 'merge_declares_the_window'::text,
        merge_oid IS NOT NULL AND EXISTS (
            SELECT 1 FROM pg_proc p
             WHERE p.oid = merge_oid
               AND p.proconfig IS NOT NULL
               AND 'tokamak.usage_maintenance=on' = ANY (p.proconfig)),
        'the window is a function attribute, so it is restored on every exit path';

    -- ── The triggers. Present, ENABLED, and bound to the right function for the
    -- right event — see usage_maintenance_guard_triggers for why the last part
    -- is not pedantry.
    RETURN QUERY
        SELECT 'usage_guard_triggers_intact'::text,
               array_length({{SCHEMA}}.usage_maintenance_guard_triggers(), 1) > 0
               AND count(*) = 0,
               COALESCE(string_agg(b.binding || '=' || b.why, '; ' ORDER BY b.binding),
                        'every expected guard trigger is present, enabled and correctly bound')
          FROM (
              SELECT e.binding,
                     CASE
                         WHEN t.oid IS NULL THEN 'MISSING'
                         WHEN t.tgenabled = 'D' THEN 'DISABLED'
                         WHEN t.tgenabled <> 'A' THEN
                             format('enabled as %L, not ALWAYS — session_replication_role '
                                    'would stop it firing', t.tgenabled)
                         WHEN t.tgtype <> split_part(e.binding, ':', 4)::int2 THEN
                             format('fires on tgtype %s, expected %s',
                                    t.tgtype, split_part(e.binding, ':', 4))
                         WHEN t.tgqual IS NOT NULL THEN
                             'carries a WHEN clause, which is a condition under which the '
                             'guard does not apply'
                     END AS why
                FROM unnest({{SCHEMA}}.usage_maintenance_guard_triggers()) AS e(binding)
                LEFT JOIN (
                    pg_trigger t
                    JOIN pg_class c ON c.oid = t.tgrelid
                    JOIN pg_namespace tn ON tn.oid = c.relnamespace AND tn.nspname = '{{SCHEMA}}'
                    JOIN pg_proc tp ON tp.oid = t.tgfoid
                ) ON c.relname = split_part(e.binding, ':', 1)
                 AND t.tgname = split_part(e.binding, ':', 2)
                 AND tp.oid = {{SCHEMA}}.usage_maintenance_guard_oid(
                                  split_part(e.binding, ':', 3) || '()')
                 AND NOT t.tgisinternal
          ) b
         WHERE b.why IS NOT NULL;

    -- AND NOTHING ELSE MAY BE ATTACHED TO THESE TABLES.
    --
    -- A trigger needs only the table's TRIGGER privilege plus EXECUTE on the
    -- function — not CREATE on the schema — and PostgreSQL runs it with the
    -- privileges of whoever MODIFIES the table. So a trigger the runtime bound
    -- before the handoff, or through an inherited TRIGGER grant, executes inside
    -- the maintenance owner's context every time a definer writer touches the
    -- aggregate. Revoking EXECUTE afterwards does not detach it.
    RETURN QUERY
        SELECT 'no_unexpected_usage_triggers'::text, count(*) = 0,
               COALESCE(string_agg(format('%s on %s', t.tgname, c.relname), ', '),
                        'only the expected guards are attached')
          FROM pg_trigger t
          JOIN pg_class c ON c.oid = t.tgrelid
          JOIN pg_namespace n ON n.oid = c.relnamespace
          JOIN pg_proc tp ON tp.oid = t.tgfoid
         WHERE n.nspname = '{{SCHEMA}}'
           AND NOT t.tgisinternal
           AND c.relname = ANY ({{SCHEMA}}.usage_maintenance_tables())
           AND NOT EXISTS (
               SELECT 1 FROM unnest({{SCHEMA}}.usage_maintenance_guard_triggers()) AS e(binding)
                WHERE c.relname = split_part(e.binding, ':', 1)
                  AND t.tgname = split_part(e.binding, ':', 2))
           -- The schema's own non-guard triggers on token_usage (workload run
           -- linking and the workload label bound). They are allowed by trigger
           -- name AND by the function they call, which must live in this schema:
           -- a runtime-bound trigger of the same name calling another function
           -- is still unexpected.
           AND NOT (c.relname = 'token_usage'
                    AND tp.pronamespace = n.oid
                    AND (t.tgname, tp.proname) IN (
                        ('late_cost_invalidates_promotion', 'invalidate_promotion_on_late_cost'),
                        ('token_usage_aaa_workload_bound', 'bound_usage_workload_label'),
                        ('token_usage_link_run', 'link_usage_run')));

    -- ── And the half that must still work. A boundary that also stopped the
    -- request path would be found by an outage rather than by this report.
    --
    -- THE THREE VERBS ARE ASKED SEPARATELY. A comma list in has_table_privilege
    -- means ANY of the listed privileges, not all of them — so
    -- `'SELECT, INSERT, UPDATE'` would report the hot path intact for a runtime
    -- that had lost INSERT and kept SELECT, which is a settlement outage
    -- certified as healthy. The revoked checks are unaffected: there the ANY
    -- reading is the one wanted, since `NOT any` is `has none`.
    --
    -- Schema USAGE is in here because moving the schema off the runtime can take
    -- away the only access it had implicitly, and every table grant below it is
    -- then unreachable.
    -- AND THE HOT-PATH WRITER ITSELF. Since 000080 every usage write on the request
    -- path goes through record_usage_batch(jsonb), a SECURITY DEFINER function the
    -- installer grants EXECUTE on to the runtime and to nobody else. The first
    -- version of this check asked about the merge procedure's EXECUTE and never
    -- about this one — so a revoke on record_usage_batch left every row of this
    -- report green while every usage write on the request path failed. The
    -- function is resolved by signature and a MISSING function is a failed check,
    -- not a NULL that short-circuits to true.
    RETURN QUERY SELECT 'hot_path_intact'::text,
        has_schema_privilege(rt, '{{SCHEMA}}', 'USAGE')
        AND has_table_privilege(rt, '{{SCHEMA}}.token_usage', 'SELECT')
        AND has_table_privilege(rt, '{{SCHEMA}}.token_usage', 'INSERT')
        AND has_table_privilege(rt, '{{SCHEMA}}.token_usage', 'UPDATE')
        AND has_table_privilege(rt, '{{SCHEMA}}.token_usage_5min', 'SELECT')
        AND has_table_privilege(rt, '{{SCHEMA}}.token_usage_daily', 'SELECT')
        AND has_table_privilege(rt, '{{SCHEMA}}.token_usage_rollup_folds', 'SELECT')
        AND merge_oid IS NOT NULL
        AND has_function_privilege(rt, merge_oid, 'EXECUTE')
        AND to_regprocedure('{{SCHEMA}}.record_usage_batch(jsonb)') IS NOT NULL
        AND has_function_privilege(rt, to_regprocedure('{{SCHEMA}}.record_usage_batch(jsonb)')::oid, 'EXECUTE'),
        'use the schema, insert usage through record_usage_batch, seal a settlement, read the aggregates, run the merge';
END;
$$;

--
-- Name: FUNCTION usage_maintenance_boundary(runtime_role name); Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON FUNCTION {{SCHEMA}}.usage_maintenance_boundary(runtime_role name) IS 'The deploy gate''s report on the usage-maintenance boundary, one row per property. hot_path_intact verifies EXECUTE on record_usage_batch(jsonb), the hot-path writer, as well as the table grants and the merge procedure (000088).';

--
-- Name: usage_maintenance_boundary_installed(name); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.usage_maintenance_boundary_installed(runtime_role name DEFAULT NULL::name) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT COALESCE(bool_and(holds), false)
      FROM {{SCHEMA}}.usage_maintenance_boundary(runtime_role);
$$;

--
-- Name: FUNCTION usage_maintenance_boundary_installed(runtime_role name); Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON FUNCTION {{SCHEMA}}.usage_maintenance_boundary_installed(runtime_role name) IS 'The deploy gate. False until a DBA has created the owner role, taken schema DDL away from the runtime, and run install_usage_maintenance_boundary; see docs/reference/billing-activation-runbook.md.';

--
-- Name: usage_maintenance_capability(name); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.usage_maintenance_capability(role_name name) RETURNS text
    LANGUAGE plpgsql STABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $_$
DECLARE
    held text[] := ARRAY[]::text[];
    tbl text;
    may_set boolean;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = role_name) THEN
        RETURN format('there is no role named %L', role_name);
    END IF;
    IF (SELECT rolsuper FROM pg_roles WHERE rolname = role_name) THEN
        RETURN 'is a SUPERUSER and bypasses every privilege check';
    END IF;
    IF (SELECT rolcreaterole FROM pg_roles WHERE rolname = role_name) THEN
        held := held || 'holds CREATEROLE and may be able to grant itself the owner'::text;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_namespace
                WHERE nspname = '{{SCHEMA}}' AND pg_get_userbyid(nspowner) = role_name) THEN
        held := held || 'OWNS the schema and can drop the protected tables'::text;
    END IF;
    IF has_schema_privilege(role_name, '{{SCHEMA}}', 'CREATE') THEN
        held := held || 'holds CREATE on the schema'::text;
    END IF;
    IF has_table_privilege(role_name, '{{SCHEMA}}.token_usage', 'DELETE')
       OR has_table_privilege(role_name, '{{SCHEMA}}.token_usage', 'TRUNCATE') THEN
        held := held || 'can DELETE or TRUNCATE token_usage'::text;
    END IF;
    FOREACH tbl IN ARRAY ARRAY['token_usage_5min', 'token_usage_daily',
                               'token_usage_rollup_folds', 'usage_event_identities']
    LOOP
        IF has_any_column_privilege(role_name, format('{{SCHEMA}}.%I', tbl), 'INSERT')
           OR has_any_column_privilege(role_name, format('{{SCHEMA}}.%I', tbl), 'UPDATE')
           OR has_table_privilege(role_name, format('{{SCHEMA}}.%I', tbl), 'DELETE')
           OR has_table_privilege(role_name, format('{{SCHEMA}}.%I', tbl), 'TRUNCATE') THEN
            held := held || format('can write %s', tbl)::text;
        END IF;
    END LOOP;
    IF to_regprocedure('pg_catalog.has_parameter_privilege(name,text,text)') IS NOT NULL THEN
        EXECUTE 'SELECT has_parameter_privilege($1, ''session_replication_role'', ''SET'')'
           INTO may_set USING role_name;
        IF may_set THEN
            held := held || 'may SET session_replication_role, which stops every guard trigger firing'::text;
        END IF;
    END IF;
    IF array_length(held, 1) IS NULL THEN
        RETURN NULL;
    END IF;
    RETURN array_to_string(held, '; ');
END;
$_$;

--
-- Name: usage_maintenance_declared(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.usage_maintenance_declared() RETURNS boolean
    LANGUAGE plpgsql STABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    owner_role name;
BEGIN
    IF COALESCE(current_setting('tokamak.usage_maintenance', true), '') <> 'on' THEN
        RETURN false;
    END IF;
    owner_role := {{SCHEMA}}.usage_maintenance_owner();
    RETURN owner_role IS NOT NULL AND current_user = owner_role;
END;
$$;

--
-- Name: FUNCTION usage_maintenance_declared(); Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON FUNCTION {{SCHEMA}}.usage_maintenance_declared() IS 'True only inside the maintenance owner''s execution context WITH the transaction-local declaration set. The declaration alone is not sufficient: that was the bearer-flag defect 000066 recorded as a release blocker.';

--
-- Name: usage_maintenance_definer_functions(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.usage_maintenance_definer_functions() RETURNS text[]
    LANGUAGE sql IMMUTABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT ARRAY[
        'ensure_usage_partition(timestamptz)',
        'relocate_usage_partition(timestamptz)',
        'guard_usage_identity()',
        'merge_legacy_user_usage(text,text)',
        'backfill_token_usage_team_attribution()',
        'fold_team_rollup_buckets(bigint)',
        'update_token_usage_5min()',
        'update_token_usage_daily()',
        'correct_token_usage_rollups()',
        'token_usage_settled_rollup_fold()'
    ];
$$;

--
-- Name: usage_maintenance_guard_functions(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.usage_maintenance_guard_functions() RETURNS text[]
    LANGUAGE sql IMMUTABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT ARRAY[
        'ensure_usage_partition(timestamptz)',
        'relocate_usage_partition(timestamptz)',
        'guard_usage_identity()',
        'merge_legacy_user_usage(text,text)',
        'backfill_token_usage_team_attribution()',
        'fold_team_rollup_buckets(bigint)',
        'record_usage_batch(jsonb)',
        'usage_maintenance_declared()',
        'usage_maintenance_owner()',
        'usage_maintenance_guard_functions()',
        'usage_maintenance_guard_triggers()',
        'usage_maintenance_guard_oid(text)',
        'usage_maintenance_tables()',
        'usage_maintenance_capability(name)',
        'usage_maintenance_definer_functions()',
        'usage_maintenance_boundary(name)',
        'usage_maintenance_boundary_installed(name)',
        'install_usage_maintenance_boundary(name,name)',
        'uninstall_usage_maintenance_boundary(name,name)',
        'usage_row_change_is_ownership_only({{SCHEMA}}.token_usage,{{SCHEMA}}.token_usage)',
        'rollup_bucket_key(jsonb,text)',
        'usage_fold_nonce()',
        'token_usage_rollup_no_delete()',
        'token_usage_rollup_key_frozen()',
        'token_usage_rollup_insert_is_derived()',
        'token_usage_rollup_fold_conserves()',
        'token_usage_rollup_folds_append_only()',
        'token_usage_settled_is_sealed()',
        'token_usage_seal_is_earned(timestamptz,uuid,numeric,bigint)',
        'token_usage_seal_on_insert()',
        'correct_token_usage_rollups()',
        'token_usage_settled_rollup_fold()',
        'update_token_usage_5min()',
        'update_token_usage_daily()'
    ];
$$;

--
-- Name: usage_maintenance_guard_oid(text); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.usage_maintenance_guard_oid(sig text) RETURNS oid
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT to_regprocedure('{{SCHEMA}}.' || sig)::oid;
$$;

--
-- Name: usage_maintenance_guard_triggers(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.usage_maintenance_guard_triggers() RETURNS text[]
    LANGUAGE sql IMMUTABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT ARRAY[
        'token_usage:token_usage_identity_guard:guard_usage_identity:7',
        'token_usage:trg_correct_token_usage_rollups:correct_token_usage_rollups:17',
        'token_usage:trg_token_usage_settled_rollup_fold:token_usage_settled_rollup_fold:5',
        'token_usage:trg_token_usage_created_at_frozen:token_usage_created_at_frozen:19',
        'token_usage:trg_token_usage_settled_is_sealed:token_usage_settled_is_sealed:27',
        'token_usage:trg_token_usage_seal_on_insert:token_usage_seal_on_insert:7',
        'token_usage_5min:trg_token_usage_5min_no_delete:token_usage_rollup_no_delete:11',
        'token_usage_daily:trg_token_usage_daily_no_delete:token_usage_rollup_no_delete:11',
        'token_usage_5min:trg_token_usage_5min_insert_is_derived:token_usage_rollup_insert_is_derived:7',
        'token_usage_daily:trg_token_usage_daily_insert_is_derived:token_usage_rollup_insert_is_derived:7',
        'token_usage_5min:trg_token_usage_5min_key_frozen:token_usage_rollup_key_frozen:19',
        'token_usage_daily:trg_token_usage_daily_key_frozen:token_usage_rollup_key_frozen:19',
        'token_usage_rollup_folds:trg_token_usage_rollup_fold_conserves:token_usage_rollup_fold_conserves:5',
        'token_usage_rollup_folds:trg_token_usage_rollup_folds_append_only:token_usage_rollup_folds_append_only:27'
    ];
$$;

--
-- Name: usage_maintenance_owner(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.usage_maintenance_owner() RETURNS name
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT pg_get_userbyid(p.proowner)
      FROM pg_proc p
     WHERE p.oid = to_regprocedure('{{SCHEMA}}.merge_legacy_user_usage(text,text)')::oid;
$$;

--
-- Name: usage_maintenance_tables(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.usage_maintenance_tables() RETURNS text[]
    LANGUAGE sql IMMUTABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
    SELECT ARRAY['token_usage', 'token_usage_5min', 'token_usage_daily',
                 'token_usage_rollup_folds', 'usage_event_identities'];
$$;

--
-- Name: usage_rollup_write_declared(); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.usage_rollup_write_declared() RETURNS boolean
    LANGUAGE plpgsql STABLE
    AS $$
BEGIN
    RETURN COALESCE(current_setting('tokamak.usage_rollup_write', true), '') = 'on';
END;
$$;

--
-- Name: token_usage; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.token_usage (
    id bigint NOT NULL,
    user_id character varying(255) NOT NULL,
    project_id character varying(255),
    conversation_id character varying(255),
    model character varying(255) NOT NULL,
    provider character varying(255) NOT NULL,
    prompt_tokens integer DEFAULT 0 NOT NULL,
    completion_tokens integer DEFAULT 0 NOT NULL,
    total_tokens integer DEFAULT 0 NOT NULL,
    estimated_cost_usd numeric(24,12),
    request_id character varying(255),
    stream boolean DEFAULT false,
    created_at timestamp with time zone DEFAULT now() CONSTRAINT token_usage_p_created_at_not_null NOT NULL,
    user_agent character varying(512),
    client_name character varying(255),
    source character varying(20) DEFAULT 'proxy'::character varying,
    cache_read_tokens integer DEFAULT 0,
    cache_creation_tokens integer DEFAULT 0,
    routing_target character varying(255),
    organization_id bigint,
    usage_limit_reservation_group_id uuid,
    execution_id uuid,
    api_key_id uuid,
    duration_ms integer,
    time_to_first_token_ms integer,
    status smallint,
    upstream_status smallint,
    error_class character varying(64),
    finish_reason character varying(32),
    team_id bigint,
    settled_at timestamp with time zone,
    credential_source character varying(16),
    pool_credential_id bigint,
    provider_cost_usd numeric(24,12),
    workload_class text,
    usage_reported boolean,
    cost_basis text DEFAULT 'unknown'::text NOT NULL,
    pricing_version text,
    routing_decision jsonb,
    run_id uuid,
    agent_type text,
    agent_id text,
    agent_revision integer,
    launch_id text,
    client_session_id text,
    upstream_request_id text,
    org_credential_id bigint,
    list_cost_usd numeric(24,12),
    cache_creation_1h_tokens integer DEFAULT 0 NOT NULL,
    tags text[]
)
PARTITION BY RANGE (created_at);

--
-- Name: COLUMN token_usage.settled_at; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.token_usage.settled_at IS 'Set by the AT-17 settle transaction when this row carries a settled customer charge (AT-30). Once set, the row''s cost, token counts and execution id are immutable and the row cannot be deleted: it is the customer-facing half of a financial record, and reconciliation runs forward from a watermark so a later change would never be re-examined.';

--
-- Name: COLUMN token_usage.provider_cost_usd; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.token_usage.provider_cost_usd IS 'What the provider charged for this request, from the provider model''s catalog price lines at record time. NULL when the model had no price line. estimated_cost_usd is the price charged; this is the cost to serve.';

--
-- Name: COLUMN token_usage.workload_class; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.token_usage.workload_class IS 'Caller-declared workload class from X-Tokamak-Workload-Class: lower-case, <= 64 chars, open vocabulary (the Big-T taxonomy''s tiers when published). NULL when the request carried none.';

--
-- Name: COLUMN token_usage.agent_type; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.token_usage.agent_type IS 'Manual agent classification of the admitting API key at request time: claude_code | codex | opencode | custom. NULL = unassigned / session traffic / history.';

--
-- Name: COLUMN token_usage.agent_id; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.token_usage.agent_id IS 'Stable agent grouping identity at request time (contract/agentattr.Identity). Never back-filled from the key''s current assignment.';

--
-- Name: COLUMN token_usage.agent_revision; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.token_usage.agent_revision IS 'The key''s agent assignment revision the request observed (auth api_keys.agent_revision).';

--
-- Name: COLUMN token_usage.launch_id; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.token_usage.launch_id IS 'X-Tokamak-Launch-Id the client sent: one random id per `tokamak launch` process, shared with its OTLP exports. Label only; never authorization.';

--
-- Name: COLUMN token_usage.client_session_id; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.token_usage.client_session_id IS 'The client-declared session id found in the request (Anthropic metadata.user_id session_id, OpenAI prompt_cache_key, session/thread headers), bounded to 64 chars. Label only.';

--
-- Name: COLUMN token_usage.upstream_request_id; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.token_usage.upstream_request_id IS 'The request id the CLIENT saw on the response: the upstream''s request-id header, else the gateway request id the forward added. What Claude Code records as api_request.request_id.';

--
-- Name: COLUMN token_usage.org_credential_id; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.token_usage.org_credential_id IS 'org_provider_credentials.id when an organization''s own key served the row (credential_source org_key); NULL otherwise.';

--
-- Name: COLUMN token_usage.list_cost_usd; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.token_usage.list_cost_usd IS 'Tokamak list value of a BYOK-served request. estimated_cost_usd holds the org''s internal price; nothing was charged.';

--
-- Name: COLUMN token_usage.cache_creation_1h_tokens; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.token_usage.cache_creation_1h_tokens IS 'Part of cache_creation_tokens written with a one-hour cache TTL; the rest is 5m. Not added to total_tokens. 0 on rows before 000125.';

--
-- Name: COLUMN token_usage.tags; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.token_usage.tags IS 'Caller X-Tokamak-Tag labels, normalised (lower-case, sorted, <=16 x <=64 chars). NULL when none. Labels only. 000126.';

--
-- Name: usage_row_change_is_ownership_only({{SCHEMA}}.token_usage, {{SCHEMA}}.token_usage); Type: FUNCTION; Schema: {{SCHEMA}}; Owner: -
--

CREATE FUNCTION {{SCHEMA}}.usage_row_change_is_ownership_only(old_row {{SCHEMA}}.token_usage, new_row {{SCHEMA}}.token_usage) RETURNS boolean
    LANGUAGE plpgsql IMMUTABLE
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    -- user_id and team_id are the two attribution dimensions. Everything else —
    -- the cost, the counts, the execution id, the seal — is the financial record
    -- and stays outside the window.
    RETURN (to_jsonb(new_row) - 'user_id' - 'team_id')
         = (to_jsonb(old_row) - 'user_id' - 'team_id');
END;
$$;

--
-- Name: access_policies; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.access_policies (
    id bigint NOT NULL,
    public_id text NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    organization_id bigint,
    scope_kind text NOT NULL,
    target_org_id bigint,
    target_team_id bigint,
    target_user_id bigint,
    target_api_key_id uuid,
    allowed_models jsonb DEFAULT '[]'::jsonb NOT NULL,
    allowed_providers jsonb DEFAULT '[]'::jsonb NOT NULL,
    enforcement_mode text DEFAULT 'observe'::text NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT access_policies_allowed_models_check CHECK (((jsonb_typeof(allowed_models) = 'array'::text) AND (NOT jsonb_path_exists(allowed_models, '$[*]?(@.type() != "string")'::jsonpath)))),
    CONSTRAINT access_policies_allowed_providers_check CHECK (((jsonb_typeof(allowed_providers) = 'array'::text) AND (NOT jsonb_path_exists(allowed_providers, '$[*]?(@.type() != "string")'::jsonpath)))),
    CONSTRAINT ck_access_policies_enforcement_mode CHECK ((enforcement_mode = ANY (ARRAY['observe'::text, 'block'::text]))),
    CONSTRAINT ck_access_policies_scope_kind CHECK ((scope_kind = ANY (ARRAY['platform'::text, 'org'::text, 'team'::text, 'user'::text, 'api_key'::text]))),
    CONSTRAINT ck_access_policies_target_matches_kind CHECK ((((scope_kind = 'platform'::text) AND (target_org_id IS NULL) AND (target_team_id IS NULL) AND (target_user_id IS NULL) AND (target_api_key_id IS NULL) AND (organization_id IS NULL)) OR ((scope_kind = 'org'::text) AND (target_org_id IS NOT NULL) AND (target_team_id IS NULL) AND (target_user_id IS NULL) AND (target_api_key_id IS NULL) AND (organization_id IS NOT NULL)) OR ((scope_kind = 'team'::text) AND (target_team_id IS NOT NULL) AND (target_org_id IS NULL) AND (target_user_id IS NULL) AND (target_api_key_id IS NULL) AND (organization_id IS NOT NULL)) OR ((scope_kind = 'user'::text) AND (target_user_id IS NOT NULL) AND (target_org_id IS NULL) AND (target_team_id IS NULL) AND (target_api_key_id IS NULL) AND (organization_id IS NOT NULL)) OR ((scope_kind = 'api_key'::text) AND (target_api_key_id IS NOT NULL) AND (target_org_id IS NULL) AND (target_team_id IS NULL) AND (target_user_id IS NULL) AND (organization_id IS NOT NULL))))
);

--
-- Name: access_policies_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.access_policies_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: access_policies_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.access_policies_id_seq OWNED BY {{SCHEMA}}.access_policies.id;

--
-- Name: admin_config; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.admin_config (
    id integer NOT NULL,
    config_key character varying(255) NOT NULL,
    config_value text DEFAULT ''::text NOT NULL,
    env_value text DEFAULT ''::text NOT NULL,
    source character varying(20) DEFAULT 'env'::character varying NOT NULL,
    is_sensitive boolean DEFAULT false NOT NULL,
    category character varying(100) DEFAULT 'general'::character varying NOT NULL,
    description text,
    updated_by character varying(255),
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT admin_config_source_check CHECK (((source)::text = ANY (ARRAY[('env'::character varying)::text, ('admin'::character varying)::text])))
);

--
-- Name: admin_config_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.admin_config_id_seq
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: admin_config_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.admin_config_id_seq OWNED BY {{SCHEMA}}.admin_config.id;

--
-- Name: api_keys; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.api_keys (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id integer NOT NULL,
    name character varying(128) NOT NULL,
    prefix character varying(32) NOT NULL,
    suffix character varying(8) NOT NULL,
    hash character varying(128) NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    last_used_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    is_system boolean DEFAULT false NOT NULL,
    source character varying(32) DEFAULT 'manual'::character varying NOT NULL
);

--
-- Name: audit_logs; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.audit_logs (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    admin_user_id character varying(255) NOT NULL,
    admin_email character varying(255) NOT NULL,
    action character varying(100) NOT NULL,
    resource_type character varying(50) NOT NULL,
    resource_id character varying(255),
    payload jsonb,
    ip_address character varying(45),
    user_agent text,
    status_code integer,
    error_message text,
    created_at timestamp with time zone DEFAULT now()
);

--
-- Name: auth_sync_outbox; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.auth_sync_outbox (
    id bigint NOT NULL,
    kind character varying(40) NOT NULL,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    dispatched_at timestamp with time zone
);

--
-- Name: auth_sync_outbox_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.auth_sync_outbox_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: auth_sync_outbox_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.auth_sync_outbox_id_seq OWNED BY {{SCHEMA}}.auth_sync_outbox.id;

--
-- Name: billing_attempt_providers; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.billing_attempt_providers (
    id bigint NOT NULL,
    execution_id uuid NOT NULL,
    child_seq integer NOT NULL,
    provider_key character varying(128) NOT NULL,
    provider_model character varying(255),
    provider_request_id character varying(255),
    pricing_version character varying(64) NOT NULL,
    pricing_snapshot jsonb DEFAULT '{}'::jsonb NOT NULL,
    evidence_kind character varying(16) DEFAULT ''::character varying NOT NULL,
    rated_actual_known boolean DEFAULT false NOT NULL,
    rated_actual numeric(24,12),
    billable boolean DEFAULT false NOT NULL,
    outcome character varying(32) DEFAULT ''::character varying NOT NULL,
    prompt_tokens integer,
    completion_tokens integer,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    finished_at timestamp with time zone,
    provider_request_key uuid,
    state character varying(24) DEFAULT 'ACCEPTED'::character varying NOT NULL,
    call_lease_until timestamp with time zone,
    call_owner character varying(128),
    CONSTRAINT billing_attempt_providers_billable_needs_evidence_chk CHECK (((NOT billable) OR (rated_actual_known AND ((evidence_kind)::text <> 'absent'::text)))),
    CONSTRAINT billing_attempt_providers_dispatching_has_no_evidence_chk CHECK ((((state)::text <> 'DISPATCHING'::text) OR ((NOT billable) AND (NOT rated_actual_known)))),
    CONSTRAINT billing_attempt_providers_evidence_chk CHECK (((evidence_kind)::text = ANY (ARRAY['', 'absent', 'partial', 'authoritative']::character varying[]))),
    CONSTRAINT billing_attempt_providers_evidence_coherence_chk CHECK (((((evidence_kind)::text <> 'absent'::text) OR (NOT rated_actual_known)) AND (((evidence_kind)::text <> 'authoritative'::text) OR rated_actual_known))),
    CONSTRAINT billing_attempt_providers_rated_known_chk CHECK ((rated_actual_known OR (rated_actual IS NULL) OR (rated_actual = (0)::numeric))),
    CONSTRAINT billing_attempt_providers_rated_nonneg_chk CHECK (((rated_actual IS NULL) OR (rated_actual >= (0)::numeric))),
    CONSTRAINT billing_attempt_providers_seq_chk CHECK ((child_seq >= 0)),
    CONSTRAINT billing_attempt_providers_state_chk CHECK (((state)::text = ANY (ARRAY['DISPATCHING', 'ACCEPTED', 'FAILED']::character varying[])))
);

--
-- Name: TABLE billing_attempt_providers; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.billing_attempt_providers IS 'ADR-0002 AT-13 child provider-attempt records: evidence, not financial statements (AT-15). Retained for at least as long as the parent attempt; ON DELETE RESTRICT so evidence cannot outlive-by-deletion the charge it justifies.';

--
-- Name: COLUMN billing_attempt_providers.provider_request_key; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.billing_attempt_providers.provider_request_key IS 'Core-minted idempotency key, committed BEFORE the outbound provider call (the AT-7 argument applied to the child). A crash-retry presents the same key so a provider that honours request idempotency cannot bill the generation twice, and the finalizer has a handle even when the provider never returned one of its own.';

--
-- Name: COLUMN billing_attempt_providers.state; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.billing_attempt_providers.state IS 'DISPATCHING = committed before the call, outcome unknown. ACCEPTED = the provider replied and provider_request_id (or first-byte evidence) is recorded. FAILED = the call failed without acceptance; the cost is still platform loss under AT-14, so the row is kept as evidence rather than deleted. The DEFAULT is ACCEPTED so rows written by the pre-000062 code path keep their meaning.';

--
-- Name: COLUMN billing_attempt_providers.call_lease_until; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.billing_attempt_providers.call_lease_until IS 'The instant until which the caller that opened — or last took over — this provider call OWNS it. A takeover is a conditional UPDATE on this column (state = DISPATCHING AND call_lease_until <= now AND provider_key matches), so exactly one of several retriers can win and the loser is refused rather than issuing a duplicate call under the same request key. Refreshed by the winner. NULL means no owner was ever declared, which is claimable: an unresumable child would leave the interaction permanently unrecoverable.';

--
-- Name: COLUMN billing_attempt_providers.call_owner; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.billing_attempt_providers.call_owner IS 'The process holding the call lease, so a stuck provider call can be traced to one rather than merely observed. Set by the winner of each takeover.';

--
-- Name: billing_attempt_providers_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.billing_attempt_providers_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: billing_attempt_providers_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.billing_attempt_providers_id_seq OWNED BY {{SCHEMA}}.billing_attempt_providers.id;

--
-- Name: billing_attempt_transitions; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.billing_attempt_transitions (
    from_state character varying(24) NOT NULL,
    to_state character varying(24) NOT NULL,
    rule character varying(32) NOT NULL
);

--
-- Name: billing_attempts; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.billing_attempts (
    execution_id uuid NOT NULL,
    charge_event_id uuid,
    billing_subject_id character varying(64) NOT NULL,
    credential_id character varying(128) NOT NULL,
    client_request_id character varying(255),
    admission_kind character varying(24) NOT NULL,
    billing_mode character varying(16) NOT NULL,
    activation_epoch bigint NOT NULL,
    authorized_amount numeric(24,12),
    currency character(3) DEFAULT 'USD'::bpchar NOT NULL,
    route_producer character varying(64) NOT NULL,
    pricing_version character varying(64) NOT NULL,
    settlement_policy_version character varying(64) NOT NULL,
    usage_limit_reservation_group_id uuid,
    state character varying(24) NOT NULL,
    state_changed_at timestamp with time zone DEFAULT now() NOT NULL,
    stale_after timestamp with time zone,
    evidence_window_until timestamp with time zone,
    settlement_fence_token bigint DEFAULT 0 NOT NULL,
    settlement_owner character varying(128),
    settlement_lease_until timestamp with time zone,
    compensation_attempts integer DEFAULT 0 NOT NULL,
    compensation_next_at timestamp with time zone,
    last_error text DEFAULT ''::text NOT NULL,
    provider_first_contact_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    compensation_claimed_at timestamp with time zone,
    compensation_owner character varying(128),
    strand_pending boolean DEFAULT false NOT NULL,
    usage_user_id bigint DEFAULT 0 NOT NULL,
    usage_organization_id bigint,
    usage_model character varying(255) DEFAULT ''::character varying NOT NULL,
    usage_provider character varying(255) DEFAULT ''::character varying NOT NULL,
    CONSTRAINT billing_attempts_admission_kind_chk CHECK (((admission_kind)::text = ANY (ARRAY['SHADOW', 'FREE_STATUS_APPROVED', 'CREDIT_AUTHORIZED']::character varying[]))),
    CONSTRAINT billing_attempts_authorized_amount_chk CHECK (((((admission_kind)::text = 'CREDIT_AUTHORIZED'::text) AND ((authorized_amount IS NULL) OR (authorized_amount >= (0)::numeric))) OR (((admission_kind)::text <> 'CREDIT_AUTHORIZED'::text) AND (authorized_amount IS NULL)))),
    CONSTRAINT billing_attempts_authorized_settleable_chk CHECK (((authorized_amount IS NULL) OR (authorized_amount <= 9223372.036854775807))),
    CONSTRAINT billing_attempts_billing_mode_chk CHECK (((billing_mode)::text = ANY (ARRAY['DISABLED', 'SHADOW', 'ENFORCING', 'ENFORCED', 'PAUSED_CLOSED']::character varying[]))),
    CONSTRAINT billing_attempts_ceiling_frozen_by_admission_chk CHECK ((((admission_kind)::text <> 'CREDIT_AUTHORIZED'::text) OR ((state)::text = ANY (ARRAY['CREATED', 'LIMIT_RESERVED', 'CANCELLED']::character varying[])) OR (authorized_amount IS NOT NULL))),
    CONSTRAINT billing_attempts_charge_event_iff_credit_chk CHECK ((((admission_kind)::text = 'CREDIT_AUTHORIZED'::text) = (charge_event_id IS NOT NULL))),
    CONSTRAINT billing_attempts_fence_nonneg_chk CHECK ((settlement_fence_token >= 0)),
    CONSTRAINT billing_attempts_lease_owner_chk CHECK (((settlement_owner IS NULL) = (settlement_lease_until IS NULL))),
    CONSTRAINT billing_attempts_post_dispatch_stale_after_chk CHECK ((((state)::text <> ALL (ARRAY['DISPATCHING', 'PROVIDER_ACCEPTED', 'SETTLING', 'UNCERTAIN']::character varying[])) OR (stale_after IS NOT NULL))),
    CONSTRAINT billing_attempts_state_chk CHECK (((state)::text = ANY (ARRAY['CREATED', 'LIMIT_RESERVED', 'ADMITTED', 'DISPATCHING', 'PROVIDER_ACCEPTED', 'SETTLING', 'UNCERTAIN', 'SETTLED', 'CANCELLED']::character varying[]))),
    CONSTRAINT billing_attempts_subject_shape_chk CHECK (((billing_subject_id)::text ~ '^org_[0-9a-f]{16}$'::text))
);

--
-- Name: TABLE billing_attempts; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.billing_attempts IS 'ADR-0002 attempt rows. RETENTION: attempts are NOT prunable on an age policy alone. An attempt may only be deleted once (a) it is SETTLED or CANCELLED, (b) its resolution has been acknowledged by billing, and (c) it is older than max(replay_horizon, tombstone_retention, client_retry_budget, dispatcher_retention, disaster_replay_window) as validated by billingcontract.RetentionPolicy (ADR-0001 AZ-11). Deleting an attempt inside that window destroys the only record that can tell a delayed operation from a new one, so the reaper and the finalizer would answer a replay as a first attempt. Non-terminal attempts are NEVER prunable: an UNCERTAIN row is a live customer hold (AT-11).';

--
-- Name: COLUMN billing_attempts.compensation_claimed_at; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.billing_attempts.compensation_claimed_at IS 'Set by the reaper BEFORE it issues any external cancel, and never cleared while the attempt lives. Once set, MarkDispatching refuses the attempt: we may already have told billing to release the hold, so dispatching afterwards would send a request to a provider with nothing reserved behind it. A claim whose lease (compensation_next_at) has expired is taken over by the next reaper, which re-runs the idempotent cancels — that is what makes a crashed compensator recoverable rather than terminal.';

--
-- Name: COLUMN billing_attempts.strand_pending; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.billing_attempts.strand_pending IS 'True when the local transition to UNCERTAIN committed but billing has not acknowledged the Strand. The reaper retries until it does. Without it a failed Strand is invisible: the hold stays ACTIVE on the billing side with no alarm attached (AZ-1), while core believes the attempt is safely stranded.';

--
-- Name: COLUMN billing_attempts.usage_user_id; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.billing_attempts.usage_user_id IS 'Analytics attribution for the token_usage row the settle transaction writes (AT-17, A0 EX-3). Zero means the attempt predates these columns AND had no usage row to backfill from — i.e. nobody knows who it was. NEVER read for a money decision: the subject is billing_subject_id, the credential is credential_id, the route is route_producer.';

--
-- Name: billing_breaker_work; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.billing_breaker_work (
    execution_id uuid NOT NULL,
    child_seq integer NOT NULL,
    route_producer character varying(64) NOT NULL,
    provider_key character varying(128) NOT NULL,
    pricing_version character varying(64) NOT NULL,
    excess numeric(24,12) NOT NULL,
    reason text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text DEFAULT ''::text NOT NULL,
    completed_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT billing_breaker_work_attempts_chk CHECK ((attempts >= 0)),
    CONSTRAINT billing_breaker_work_excess_chk CHECK ((excess > (0)::numeric))
);

--
-- Name: TABLE billing_breaker_work; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.billing_breaker_work IS 'AZ-29 trips owed by provider interactions that did not serve their request (AT-14), committed WITH the settlement and discharged after it. The work is durable; the doing of it is retried. A row here is a route that may be mispriced and is still serving.';

--
-- Name: billing_charge_outbox; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.billing_charge_outbox (
    execution_id uuid NOT NULL,
    charge_event_id uuid NOT NULL,
    billing_subject_id character varying(64) NOT NULL,
    resolution character varying(24) NOT NULL,
    envelope jsonb NOT NULL,
    fence_token bigint NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text DEFAULT ''::text NOT NULL,
    dispatched_at timestamp with time zone,
    claimed_by character varying(128),
    claim_until timestamp with time zone,
    claim_generation bigint DEFAULT 0 NOT NULL,
    dead_lettered_at timestamp with time zone,
    dead_letter_reason text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT billing_charge_outbox_attempts_chk CHECK ((attempts >= 0)),
    CONSTRAINT billing_charge_outbox_claim_pair_chk CHECK (((claimed_by IS NULL) = (claim_until IS NULL))),
    CONSTRAINT billing_charge_outbox_dlq_reason_chk CHECK (((dead_lettered_at IS NULL) = (dead_letter_reason = ''::text))),
    CONSTRAINT billing_charge_outbox_fence_chk CHECK ((fence_token > 0)),
    CONSTRAINT billing_charge_outbox_resolution_chk CHECK (((resolution)::text = ANY (ARRAY['CAPTURE', 'RELEASE']::character varying[]))),
    CONSTRAINT billing_charge_outbox_subject_shape_chk CHECK (((billing_subject_id)::text ~ '^org_[0-9a-f]{16}$'::text)),
    CONSTRAINT billing_charge_outbox_terminal_chk CHECK (((dispatched_at IS NULL) OR (dead_lettered_at IS NULL)))
);

--
-- Name: TABLE billing_charge_outbox; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.billing_charge_outbox IS 'ADR-0002 AT-19 resolution envelopes, appended in the settle transaction (AT-17) and delivered to billing''s /internal/v1/authorizations/{id}/resolve. One row per attempt (AT-I11), envelope immutable (AT-I11a), delivered only on a billing 2xx. RETENTION: a row is prunable only once dispatched_at is set AND it is older than the ADR-0001 AZ-11 disaster-replay window. An undelivered or dead-lettered row is money owed and is NEVER prunable.';

--
-- Name: billing_outbox; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.billing_outbox (
    id bigint NOT NULL,
    event_id uuid NOT NULL,
    kind character varying(40) NOT NULL,
    billing_subject_id character varying(64) NOT NULL,
    subject_version bigint NOT NULL,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    dispatched_at timestamp with time zone,
    CONSTRAINT billing_outbox_attempts_chk CHECK ((attempts >= 0)),
    CONSTRAINT billing_outbox_kind_chk CHECK (((kind)::text = ANY (ARRAY['org.created', 'org.renamed', 'org.archived', 'org.unarchived', 'org.delete_requested', 'org.delete_cancelled', 'org.deleted', 'org.merged']::character varying[]))),
    CONSTRAINT billing_outbox_subject_shape_chk CHECK (((billing_subject_id)::text ~ '^org_[0-9a-f]{16}$'::text)),
    CONSTRAINT billing_outbox_version_chk CHECK ((subject_version > 0))
);

--
-- Name: TABLE billing_outbox; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.billing_outbox IS 'A0 BS-16 org lifecycle facts for the billing service. Ordered per subject by the monotone subject_version of BS-11a (allocated from billing_subject_versions in the enqueueing transaction). RETENTION: rows are retained until delivered AND older than the ADR-0001 AZ-11 disaster-replay window — a pruned undelivered event is a lifecycle fact billing will never learn, and a pruned delivered one cannot be replayed into a restored billing database. Emission is unconditional; DELIVERY is gated on billing mode (plan §4.8), so rows accumulate harmlessly while mode is DISABLED.';

--
-- Name: COLUMN billing_outbox.billing_subject_id; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.billing_outbox.billing_subject_id IS 'For org.merged this is the FROM subject — the one transitioning to MERGED_AWAY — because BS-11a scopes the version to one subject and the merge changes that subject''s state. The INTO subject is carried in the payload as into_subject_id and gets its own events for its own changes.';

--
-- Name: billing_outbox_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.billing_outbox_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: billing_outbox_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.billing_outbox_id_seq OWNED BY {{SCHEMA}}.billing_outbox.id;

--
-- Name: billing_overage_breakers; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.billing_overage_breakers (
    route_producer character varying(64) NOT NULL,
    provider_key character varying(128) NOT NULL,
    pricing_version character varying(64) NOT NULL,
    tripped_at timestamp with time zone NOT NULL,
    last_overage_at timestamp with time zone NOT NULL,
    overages bigint DEFAULT 1 NOT NULL,
    excess_total numeric(24,12) NOT NULL,
    reason text DEFAULT ''::text NOT NULL,
    cleared_at timestamp with time zone,
    cleared_by character varying(128),
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT billing_overage_breakers_cleared_after_trip CHECK (((cleared_at IS NULL) OR (cleared_at >= tripped_at))),
    CONSTRAINT billing_overage_breakers_cleared_attribution CHECK ((((cleared_at IS NULL) AND (cleared_by IS NULL)) OR ((cleared_at IS NOT NULL) AND (cleared_by IS NOT NULL) AND (length(btrim((cleared_by)::text)) > 0)))),
    CONSTRAINT billing_overage_breakers_counts_positive CHECK ((overages >= 1)),
    CONSTRAINT billing_overage_breakers_excess_positive CHECK ((excess_total > (0)::numeric)),
    CONSTRAINT billing_overage_breakers_key_not_blank CHECK (((length(btrim((route_producer)::text)) > 0) AND (length(btrim((provider_key)::text)) > 0) AND (length(btrim((pricing_version)::text)) > 0))),
    CONSTRAINT billing_overage_breakers_last_after_first CHECK ((last_overage_at >= tripped_at))
);

--
-- Name: TABLE billing_overage_breakers; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.billing_overage_breakers IS 'ADR-0001 AZ-29 overage circuit breaker, keyed on (route_producer, provider_key, pricing_version). A row means a settlement exceeded its authorized ceiling on that triple; while cleared_at IS NULL, ENFORCED admissions on it fail closed. Cleared rows are retained as the audit trail.';

--
-- Name: billing_reconcile_watermark; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.billing_reconcile_watermark (
    id boolean DEFAULT true NOT NULL,
    watermark_settled_at timestamp with time zone DEFAULT '1970-01-01 00:00:00+00'::timestamp with time zone NOT NULL,
    watermark_execution_id uuid,
    last_run_at timestamp with time zone,
    last_checked bigint DEFAULT 0 NOT NULL,
    last_inconsistent bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    history_settled_at timestamp with time zone,
    history_execution_id uuid,
    CONSTRAINT billing_reconcile_watermark_counts_chk CHECK (((last_checked >= 0) AND (last_inconsistent >= 0))),
    CONSTRAINT billing_reconcile_watermark_singleton_chk CHECK (id)
);

--
-- Name: TABLE billing_reconcile_watermark; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.billing_reconcile_watermark IS 'The forward cursor of the row-level settlement reconciliation (billing plan §4.4). It advances only past attempts proved consistent, so a discrepancy keeps being re-examined and keeps alarming until it is repaired — a reconciler rather than a report.';

--
-- Name: billing_settlement_evidence; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.billing_settlement_evidence (
    execution_id uuid NOT NULL,
    payload jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT billing_settlement_evidence_payload_check CHECK ((jsonb_typeof(payload) = 'object'::text))
);

--
-- Name: billing_settlement_repairs; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.billing_settlement_repairs (
    id bigint NOT NULL,
    execution_id uuid NOT NULL,
    action character varying(32) NOT NULL,
    actor character varying(128) NOT NULL,
    reason text NOT NULL,
    before_state jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT billing_settlement_repairs_action_chk CHECK (((action)::text = ANY (ARRAY['redrive', 'dead_letter', 'requeue_from_dlq']::character varying[]))),
    CONSTRAINT billing_settlement_repairs_actor_chk CHECK (((actor)::text <> ''::text)),
    CONSTRAINT billing_settlement_repairs_reason_chk CHECK ((reason <> ''::text))
);

--
-- Name: billing_settlement_repairs_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.billing_settlement_repairs_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: billing_settlement_repairs_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.billing_settlement_repairs_id_seq OWNED BY {{SCHEMA}}.billing_settlement_repairs.id;

--
-- Name: billing_settlement_resolutions; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.billing_settlement_resolutions (
    execution_id uuid NOT NULL,
    charge_event_id uuid,
    resolution character varying(24) NOT NULL,
    rated_actual_known boolean NOT NULL,
    evidence_kind character varying(16) DEFAULT ''::character varying NOT NULL,
    rated_actual numeric(24,12) DEFAULT 0 NOT NULL,
    customer_charge numeric(24,12) DEFAULT 0 NOT NULL,
    authorized_amount numeric(24,12) DEFAULT 0 NOT NULL,
    loss_kind character varying(16) NOT NULL,
    loss_amount numeric(24,12),
    loss_estimate numeric(24,12),
    exposure_bound numeric(24,12),
    release_reason character varying(64) DEFAULT ''::character varying NOT NULL,
    currency character(3) DEFAULT 'USD'::bpchar NOT NULL,
    pricing_version character varying(64) NOT NULL,
    settlement_policy_version character varying(64) CONSTRAINT billing_settlement_resolutio_settlement_policy_version_not_null NOT NULL,
    fence_token bigint NOT NULL,
    operation_epoch timestamp with time zone NOT NULL,
    occurred_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT bsr_capture_charge_equation_chk CHECK ((((resolution)::text <> 'CAPTURE'::text) OR (customer_charge = LEAST(rated_actual, authorized_amount)))),
    CONSTRAINT bsr_capture_has_figure_chk CHECK ((((resolution)::text <> 'CAPTURE'::text) OR rated_actual_known)),
    CONSTRAINT bsr_capture_no_phantom_loss_chk CHECK ((((resolution)::text <> 'CAPTURE'::text) OR (rated_actual > authorized_amount) OR ((loss_kind)::text <> 'REALIZED'::text))),
    CONSTRAINT bsr_capture_omits_evidence_kind_chk CHECK ((((resolution)::text <> 'CAPTURE'::text) OR ((evidence_kind)::text = ''::text) OR ((loss_kind)::text = 'ESTIMATED'::text))),
    CONSTRAINT bsr_capture_overage_chk CHECK ((((resolution)::text <> 'CAPTURE'::text) OR (rated_actual <= authorized_amount) OR (((loss_kind)::text = 'REALIZED'::text) AND (loss_amount = (rated_actual - customer_charge))))),
    CONSTRAINT bsr_charge_event_iff_billable_chk CHECK ((((resolution)::text = 'SHADOW_OBSERVATION'::text) = (charge_event_id IS NULL))),
    CONSTRAINT bsr_charge_within_ceiling_chk CHECK ((customer_charge <= authorized_amount)),
    CONSTRAINT bsr_estimate_bound_chk CHECK ((((resolution)::text <> 'RELEASE'::text) OR ((loss_kind)::text <> 'ESTIMATED'::text) OR (rated_actual_known AND (loss_estimate <= rated_actual)) OR ((NOT rated_actual_known) AND (loss_estimate <= authorized_amount)))),
    CONSTRAINT bsr_estimated_needs_partial_evidence_chk CHECK ((((loss_kind)::text <> 'ESTIMATED'::text) OR ((evidence_kind)::text = 'partial'::text))),
    CONSTRAINT bsr_estimated_not_over_known_zero_chk CHECK ((((resolution)::text <> 'RELEASE'::text) OR ((loss_kind)::text <> 'ESTIMATED'::text) OR (NOT (rated_actual_known AND (rated_actual = (0)::numeric))))),
    CONSTRAINT bsr_evidence_absent_has_no_figure_chk CHECK ((((evidence_kind)::text <> 'absent'::text) OR (NOT rated_actual_known))),
    CONSTRAINT bsr_evidence_authoritative_has_figure_chk CHECK ((((evidence_kind)::text <> 'authoritative'::text) OR rated_actual_known)),
    CONSTRAINT bsr_evidence_kind_chk CHECK (((evidence_kind)::text = ANY (ARRAY['', 'absent', 'partial', 'authoritative']::character varying[]))),
    CONSTRAINT bsr_exposure_only_chk CHECK ((((loss_kind)::text <> 'EXPOSURE_ONLY'::text) OR ((NOT rated_actual_known) AND (rated_actual = (0)::numeric) AND ((evidence_kind)::text = 'absent'::text) AND (authorized_amount > (0)::numeric) AND (exposure_bound = authorized_amount)))),
    CONSTRAINT bsr_fence_chk CHECK (((((resolution)::text = 'SHADOW_OBSERVATION'::text) AND (fence_token >= 0)) OR (fence_token > 0))),
    CONSTRAINT bsr_loss_amount_exclusivity_chk CHECK (((((loss_kind)::text = 'NONE'::text) AND (loss_amount IS NULL) AND (loss_estimate IS NULL) AND (exposure_bound IS NULL)) OR (((loss_kind)::text = 'REALIZED'::text) AND (loss_amount > (0)::numeric) AND (loss_estimate IS NULL) AND (exposure_bound IS NULL)) OR (((loss_kind)::text = 'ESTIMATED'::text) AND (loss_estimate > (0)::numeric) AND (loss_amount IS NULL) AND (exposure_bound IS NULL)) OR (((loss_kind)::text = 'EXPOSURE_ONLY'::text) AND (exposure_bound > (0)::numeric) AND (loss_amount IS NULL) AND (loss_estimate IS NULL)))),
    CONSTRAINT bsr_loss_coherent_with_resolution_chk CHECK (((((resolution)::text = 'CAPTURE'::text) AND ((loss_kind)::text <> 'EXPOSURE_ONLY'::text)) OR ((resolution)::text = 'RELEASE'::text) OR (((resolution)::text = 'SHADOW_OBSERVATION'::text) AND ((loss_kind)::text = 'NONE'::text)))),
    CONSTRAINT bsr_loss_kind_chk CHECK (((loss_kind)::text = ANY (ARRAY['NONE', 'REALIZED', 'ESTIMATED', 'EXPOSURE_ONLY']::character varying[]))),
    CONSTRAINT bsr_no_figure_means_zero_chk CHECK ((rated_actual_known OR (rated_actual = (0)::numeric))),
    CONSTRAINT bsr_nonneg_chk CHECK (((rated_actual >= (0)::numeric) AND (customer_charge >= (0)::numeric) AND (authorized_amount >= (0)::numeric) AND ((loss_amount IS NULL) OR (loss_amount >= (0)::numeric)) AND ((loss_estimate IS NULL) OR (loss_estimate >= (0)::numeric)) AND ((exposure_bound IS NULL) OR (exposure_bound >= (0)::numeric)))),
    CONSTRAINT bsr_realized_needs_figure_chk CHECK ((((loss_kind)::text <> 'REALIZED'::text) OR rated_actual_known)),
    CONSTRAINT bsr_release_absorbs_cost_chk CHECK ((((resolution)::text <> 'RELEASE'::text) OR (rated_actual = (0)::numeric) OR ((loss_kind)::text <> 'NONE'::text))),
    CONSTRAINT bsr_release_realized_equals_rated_chk CHECK ((((resolution)::text <> 'RELEASE'::text) OR ((loss_kind)::text <> 'REALIZED'::text) OR (loss_amount = rated_actual))),
    CONSTRAINT bsr_release_reason_chk CHECK (((((resolution)::text = 'RELEASE'::text) AND ((release_reason)::text <> ''::text)) OR (((resolution)::text <> 'RELEASE'::text) AND ((release_reason)::text = ''::text)))),
    CONSTRAINT bsr_release_states_evidence_chk CHECK ((((resolution)::text <> 'RELEASE'::text) OR ((evidence_kind)::text <> ''::text))),
    CONSTRAINT bsr_release_unknown_is_not_none_chk CHECK ((((resolution)::text <> 'RELEASE'::text) OR rated_actual_known OR ((loss_kind)::text = ANY (ARRAY['ESTIMATED', 'EXPOSURE_ONLY']::character varying[])))),
    CONSTRAINT bsr_resolution_chk CHECK (((resolution)::text = ANY (ARRAY['CAPTURE', 'RELEASE', 'SHADOW_OBSERVATION']::character varying[]))),
    CONSTRAINT bsr_shadow_has_no_ceiling_chk CHECK ((((resolution)::text <> 'SHADOW_OBSERVATION'::text) OR (authorized_amount = (0)::numeric))),
    CONSTRAINT bsr_zero_charge_unless_capture_chk CHECK ((((resolution)::text = 'CAPTURE'::text) OR (customer_charge = (0)::numeric)))
);

--
-- Name: TABLE billing_settlement_resolutions; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.billing_settlement_resolutions IS 'ADR-0002 AT-18/AT-35: exactly one resolution per attempt, enforced by the execution_id primary key. Immutable (AT-38). Written by PR C2. Retention follows billing_attempts.';

--
-- Name: billing_shadow_observations; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.billing_shadow_observations (
    execution_id uuid NOT NULL,
    billing_subject_id character varying(64) NOT NULL,
    admission_kind character varying(24) NOT NULL,
    route_producer character varying(64) NOT NULL,
    provider_key character varying(128) DEFAULT ''::character varying NOT NULL,
    rated_actual_known boolean NOT NULL,
    rated_actual numeric(24,12) DEFAULT 0 NOT NULL,
    would_have_charged numeric(24,12) DEFAULT 0 NOT NULL,
    currency character(3) DEFAULT 'USD'::bpchar NOT NULL,
    pricing_version character varying(64) NOT NULL,
    settlement_policy_version character varying(64) NOT NULL,
    observed_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT billing_shadow_observations_kind_chk CHECK (((admission_kind)::text = ANY (ARRAY['SHADOW', 'FREE_STATUS_APPROVED']::character varying[]))),
    CONSTRAINT billing_shadow_observations_known_chk CHECK ((rated_actual_known OR ((rated_actual = (0)::numeric) AND (would_have_charged = (0)::numeric)))),
    CONSTRAINT billing_shadow_observations_nonneg_chk CHECK (((rated_actual >= (0)::numeric) AND (would_have_charged >= (0)::numeric))),
    CONSTRAINT billing_shadow_observations_subject_shape_chk CHECK (((billing_subject_id)::text ~ '^org_[0-9a-f]{16}$'::text))
);

--
-- Name: TABLE billing_shadow_observations; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.billing_shadow_observations IS 'ADR-0002 AT-4/AT-I10: what a SHADOW or FREE_STATUS_APPROVED attempt WOULD have been charged. Written by the settle transaction alongside a SHADOW_OBSERVATION resolution; never dispatched anywhere, never joined to a charge effect. It exists because the resolution row is constrained to a zero charge, which is correct and leaves the counterfactual — the whole point of the plan §9 soak — with nowhere else to live.';

--
-- Name: billing_subject_versions; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.billing_subject_versions (
    billing_subject_id character varying(64) NOT NULL,
    version bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT billing_subject_versions_shape_chk CHECK (((billing_subject_id)::text ~ '^org_[0-9a-f]{16}$'::text)),
    CONSTRAINT billing_subject_versions_version_chk CHECK ((version >= 0))
);

--
-- Name: budget_events; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.budget_events (
    id bigint NOT NULL,
    policy_id bigint NOT NULL,
    organization_id bigint,
    subject_key character varying(255) NOT NULL,
    period_start timestamp with time zone NOT NULL,
    period_end timestamp with time zone NOT NULL,
    kind character varying(32) NOT NULL,
    threshold smallint NOT NULL,
    dimension character varying(16) NOT NULL,
    used numeric(24,12) NOT NULL,
    limit_value numeric(24,12) NOT NULL,
    occurred_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT budget_events_dimension_check CHECK (((dimension)::text = ANY (ARRAY['usd', 'requests', 'total_tokens']::character varying[]))),
    CONSTRAINT budget_events_kind_check CHECK (((kind)::text = 'threshold'::text)),
    CONSTRAINT budget_events_threshold_check CHECK (((threshold >= 1) AND (threshold <= 100)))
);

--
-- Name: budget_events_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.budget_events_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: budget_events_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.budget_events_id_seq OWNED BY {{SCHEMA}}.budget_events.id;

--
-- Name: capture_blocks; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.capture_blocks (
    organization_id bigint NOT NULL,
    sha256 text NOT NULL,
    bytes integer NOT NULL,
    storage_provider text NOT NULL,
    first_seen timestamp with time zone DEFAULT now() NOT NULL,
    last_seen timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: capture_exports; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.capture_exports (
    id text NOT NULL,
    organization_id bigint NOT NULL,
    format text NOT NULL,
    request jsonb NOT NULL,
    state text DEFAULT 'queued'::text NOT NULL,
    storage_provider text DEFAULT 'platform'::text NOT NULL,
    object_prefix text,
    files jsonb DEFAULT '[]'::jsonb NOT NULL,
    sessions integer DEFAULT 0 NOT NULL,
    steps integer DEFAULT 0 NOT NULL,
    bytes bigint DEFAULT 0 NOT NULL,
    error text,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    lease_until timestamp with time zone,
    skipped integer DEFAULT 0 NOT NULL,
    scope text DEFAULT 'org'::text NOT NULL,
    subject_user_id text,
    CONSTRAINT capture_exports_format_check CHECK ((format = ANY (ARRAY['atif'::text, 'trl'::text, 'sharegpt'::text, 'lerobot'::text, 'native'::text]))),
    CONSTRAINT capture_exports_scope_check CHECK ((((scope = 'org'::text) AND (subject_user_id IS NULL)) OR ((scope = 'self'::text) AND (subject_user_id IS NOT NULL)))),
    CONSTRAINT capture_exports_state_check CHECK ((state = ANY (ARRAY['queued'::text, 'running'::text, 'done'::text, 'failed'::text])))
);

--
-- Name: capture_outbox; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.capture_outbox (
    id bigint NOT NULL,
    execution_id text NOT NULL,
    organization_id bigint NOT NULL,
    destination text NOT NULL,
    object_key text NOT NULL,
    payload bytea NOT NULL,
    blocks bytea,
    index_row jsonb NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text,
    dead_lettered_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT capture_outbox_destination_check CHECK ((destination = ANY (ARRAY['platform'::text, 'org'::text])))
);

--
-- Name: capture_outbox_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.capture_outbox_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: capture_outbox_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.capture_outbox_id_seq OWNED BY {{SCHEMA}}.capture_outbox.id;

--
-- Name: capture_records; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.capture_records (
    execution_id text NOT NULL,
    organization_id bigint NOT NULL,
    user_id text,
    team_id bigint,
    api_key_id text,
    launch_id text,
    client_session_id text,
    run_id text,
    route text NOT NULL,
    dialect text NOT NULL,
    model_requested text,
    model_upstream text,
    provider text,
    client_name text,
    workload_class text,
    tags text[],
    tags_rejected smallint DEFAULT 0 NOT NULL,
    capture_mode text NOT NULL,
    status integer,
    upstream_status integer,
    error_class text,
    finish_reason text,
    stream boolean DEFAULT false NOT NULL,
    partial boolean DEFAULT false NOT NULL,
    truncated boolean DEFAULT false NOT NULL,
    content_omitted boolean DEFAULT false NOT NULL,
    reassembly_error text,
    prompt_tokens integer DEFAULT 0 NOT NULL,
    completion_tokens integer DEFAULT 0 NOT NULL,
    cache_read_tokens integer DEFAULT 0 NOT NULL,
    cache_creation_tokens integer DEFAULT 0 NOT NULL,
    duration_ms integer,
    ttft_ms integer,
    request_bytes integer DEFAULT 0 NOT NULL,
    response_bytes integer DEFAULT 0 NOT NULL,
    redactions integer DEFAULT 0 NOT NULL,
    block_count integer DEFAULT 0 NOT NULL,
    storage_provider text NOT NULL,
    bucket text NOT NULL,
    object_key text NOT NULL,
    stored_bytes integer DEFAULT 0 NOT NULL,
    preview_text text,
    preview tsvector,
    created_at timestamp with time zone NOT NULL,
    uploaded_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    session_key text GENERATED ALWAYS AS (COALESCE(client_session_id, launch_id, execution_id)) STORED,
    CONSTRAINT capture_records_storage_provider_check CHECK ((storage_provider = ANY (ARRAY['platform'::text, 'org'::text])))
);

--
-- Name: capture_sessions; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.capture_sessions (
    organization_id bigint NOT NULL,
    session_key text NOT NULL,
    user_id text,
    client_name text,
    tags text[] DEFAULT '{}'::text[] NOT NULL,
    models text[] DEFAULT '{}'::text[] NOT NULL,
    title text,
    record_count integer DEFAULT 0 NOT NULL,
    prompt_tokens bigint DEFAULT 0 NOT NULL,
    completion_tokens bigint DEFAULT 0 NOT NULL,
    first_at timestamp with time zone NOT NULL,
    last_at timestamp with time zone NOT NULL,
    storage_provider text DEFAULT 'platform'::text NOT NULL,
    manifest_key text,
    manifest_at timestamp with time zone,
    labels text[] DEFAULT '{}'::text[] NOT NULL,
    resolved boolean,
    reward numeric(6,4),
    label_source text,
    note text,
    label_time timestamp with time zone,
    labelled_by bigint,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT capture_sessions_label_source_check CHECK (((label_source IS NULL) OR (label_source = ANY (ARRAY['tests'::text, 'user'::text, 'llm_judge'::text, 'heuristic'::text])))),
    CONSTRAINT capture_sessions_reward_check CHECK (((reward IS NULL) OR ((reward >= (0)::numeric) AND (reward <= (1)::numeric))))
);

--
-- Name: claude_pool_credentials; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.claude_pool_credentials (
    id bigint NOT NULL,
    organization_id bigint NOT NULL,
    user_id bigint,
    created_by bigint NOT NULL,
    shared boolean DEFAULT true NOT NULL,
    provider_kind character varying(32) DEFAULT 'anthropic'::character varying NOT NULL,
    token_type character varying(16) NOT NULL,
    ciphertext text NOT NULL,
    key_id character varying(32) NOT NULL,
    token_hint character varying(8),
    account_fingerprint character varying(64),
    alias character varying(64),
    status character varying(16) DEFAULT 'active'::character varying NOT NULL,
    rate_limited_until timestamp with time zone,
    util_5h numeric(6,4),
    util_7d numeric(6,4),
    util_reset_at timestamp with time zone,
    last_used_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    revoked_at timestamp with time zone,
    CONSTRAINT claude_pool_credentials_status_check CHECK (((status)::text = ANY (ARRAY['active', 'paused', 'revoked', 'invalid']::character varying[]))),
    CONSTRAINT claude_pool_credentials_token_type_check CHECK (((token_type)::text = ANY (ARRAY['setup_token', 'api_key']::character varying[])))
);

--
-- Name: claude_pool_credentials_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.claude_pool_credentials_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: claude_pool_credentials_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.claude_pool_credentials_id_seq OWNED BY {{SCHEMA}}.claude_pool_credentials.id;

--
-- Name: claude_pool_org_settings; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.claude_pool_org_settings (
    organization_id bigint NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    credential_order character varying(32) DEFAULT 'pool_first'::character varying NOT NULL,
    updated_by bigint,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT claude_pool_org_settings_credential_order_check CHECK (((credential_order)::text = ANY (ARRAY['pool_first', 'provider_first']::character varying[])))
);

--
-- Name: client_prompt_captures; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.client_prompt_captures (
    id bigint NOT NULL,
    event_id text NOT NULL,
    organization_id bigint NOT NULL,
    user_id bigint NOT NULL,
    session_row_id text NOT NULL,
    occurred_at timestamp with time zone NOT NULL,
    prompt text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT client_prompt_captures_event_id_check CHECK ((length(event_id) = 64)),
    CONSTRAINT client_prompt_captures_prompt_check CHECK (((length(prompt) >= 1) AND (length(prompt) <= 16384)))
);

--
-- Name: TABLE client_prompt_captures; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.client_prompt_captures IS 'Prompt text awaiting summarisation, written only for organizations with pulse_prompt_summaries on. Deleted once summarised; swept after TOKAMAK_PULSE_SUMMARY_CAPTURE_RETENTION regardless.';

--
-- Name: client_prompt_captures_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.client_prompt_captures_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: client_prompt_captures_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.client_prompt_captures_id_seq OWNED BY {{SCHEMA}}.client_prompt_captures.id;

--
-- Name: client_session_summaries; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.client_session_summaries (
    session_row_id text NOT NULL,
    organization_id bigint NOT NULL,
    user_id bigint NOT NULL,
    summary text DEFAULT ''::text NOT NULL,
    themes text[] DEFAULT '{}'::text[] NOT NULL,
    requests jsonb DEFAULT '[]'::jsonb NOT NULL,
    prompts_covered integer DEFAULT 0 NOT NULL,
    prompts_pending integer DEFAULT 0 NOT NULL,
    model text DEFAULT ''::text NOT NULL,
    generated_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT client_session_summaries_model_check CHECK ((length(model) <= 200)),
    CONSTRAINT client_session_summaries_summary_check CHECK ((length(summary) <= 4000))
);

--
-- Name: TABLE client_session_summaries; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.client_session_summaries IS 'Generated summary of one client session: paragraph, themes, one line per prompt with the tools that followed. Never quotes prompt text.';

--
-- Name: client_sessions; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.client_sessions (
    id text NOT NULL,
    organization_id bigint NOT NULL,
    user_id bigint NOT NULL,
    team_id bigint,
    api_key_id text,
    client_name text NOT NULL,
    session_id text NOT NULL,
    started_at timestamp with time zone NOT NULL,
    last_seen_at timestamp with time zone NOT NULL,
    start_type text DEFAULT ''::text NOT NULL,
    terminal_type text DEFAULT ''::text NOT NULL,
    entrypoint text DEFAULT ''::text NOT NULL,
    app_version text DEFAULT ''::text NOT NULL,
    repository text DEFAULT ''::text NOT NULL,
    models text[] DEFAULT '{}'::text[] NOT NULL,
    prompts bigint DEFAULT 0 NOT NULL,
    api_requests bigint DEFAULT 0 NOT NULL,
    api_errors bigint DEFAULT 0 NOT NULL,
    tool_results bigint DEFAULT 0 NOT NULL,
    tool_decisions bigint DEFAULT 0 NOT NULL,
    lines_added bigint DEFAULT 0 NOT NULL,
    lines_removed bigint DEFAULT 0 NOT NULL,
    commits bigint DEFAULT 0 NOT NULL,
    pull_requests bigint DEFAULT 0 NOT NULL,
    reported_input_tokens bigint DEFAULT 0 NOT NULL,
    reported_output_tokens bigint DEFAULT 0 NOT NULL,
    reported_cache_read_tokens bigint DEFAULT 0 NOT NULL,
    reported_cache_creation_tokens bigint DEFAULT 0 NOT NULL,
    reported_cost_usd numeric(18,8) DEFAULT 0 NOT NULL,
    active_seconds double precision DEFAULT 0 NOT NULL,
    events bigint DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    source text DEFAULT 'otel'::text NOT NULL,
    launch_id text,
    metered_requests bigint DEFAULT 0 NOT NULL,
    metered_input_tokens bigint DEFAULT 0 NOT NULL,
    metered_output_tokens bigint DEFAULT 0 NOT NULL,
    metered_cache_read_tokens bigint DEFAULT 0 NOT NULL,
    metered_cache_creation_tokens bigint DEFAULT 0 NOT NULL,
    metered_total_tokens bigint DEFAULT 0 NOT NULL,
    metered_cost_usd numeric(18,8) DEFAULT 0 NOT NULL,
    link_quality text DEFAULT 'none'::text NOT NULL,
    linked_at timestamp with time zone,
    CONSTRAINT client_sessions_app_version_check CHECK ((length(app_version) <= 64)),
    CONSTRAINT client_sessions_client_name_check CHECK ((length(client_name) <= 32)),
    CONSTRAINT client_sessions_entrypoint_check CHECK ((length(entrypoint) <= 32)),
    CONSTRAINT client_sessions_id_check CHECK ((length(id) = 64)),
    CONSTRAINT client_sessions_repository_check CHECK ((length(repository) <= 200)),
    CONSTRAINT client_sessions_session_id_check CHECK (((length(session_id) >= 1) AND (length(session_id) <= 64))),
    CONSTRAINT client_sessions_source_kind CHECK (((source = ANY (ARRAY['otel'::text, 'api'::text, 'mixed'::text])) AND (link_quality = ANY (ARRAY['request'::text, 'session'::text, 'launch'::text, 'window'::text, 'none'::text])) AND ((launch_id IS NULL) OR ((length(launch_id) >= 1) AND (length(launch_id) <= 64))))),
    CONSTRAINT client_sessions_start_type_check CHECK ((length(start_type) <= 32)),
    CONSTRAINT client_sessions_terminal_type_check CHECK ((length(terminal_type) <= 64)),
    CONSTRAINT client_sessions_time_order CHECK ((last_seen_at >= started_at))
);

--
-- Name: TABLE client_sessions; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.client_sessions IS 'Nonbilling projection of client telemetry per (organization, user, session.id). Folded at ingest from accepted client_telemetry_events only; expires with them (93 days).';

--
-- Name: COLUMN client_sessions.source; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.client_sessions.source IS 'otel: folded from client telemetry only. api: built by the reconciler from metered requests alone (no telemetry). mixed: telemetry session with metered requests linked to it.';

--
-- Name: COLUMN client_sessions.metered_cost_usd; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.client_sessions.metered_cost_usd IS 'SUM(token_usage.estimated_cost_usd) over session_usage_links. A projection of the metering authority, maintained by the reconciler; never written by ingest.';

--
-- Name: COLUMN client_sessions.link_quality; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.client_sessions.link_quality IS 'Best tier among the session''s links: request (upstream request id), session (client session id on the request), launch (launch id), window (owner+key+time), none.';

--
-- Name: client_telemetry_events; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.client_telemetry_events (
    id text NOT NULL,
    organization_id bigint NOT NULL,
    user_id bigint NOT NULL,
    team_id bigint,
    api_key_id text,
    signal text NOT NULL,
    client_name text NOT NULL,
    name text NOT NULL,
    operation text NOT NULL,
    model text NOT NULL,
    occurred_at timestamp with time zone NOT NULL,
    duration_ms double precision,
    failed boolean DEFAULT false NOT NULL,
    data jsonb DEFAULT '{}'::jsonb NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    session_id text,
    attrs jsonb DEFAULT '{}'::jsonb NOT NULL,
    kind text DEFAULT 'unknown'::text NOT NULL,
    launch_id text,
    prompt_id text,
    request_ref text,
    CONSTRAINT client_telemetry_events_client_name_check CHECK ((length(client_name) <= 32)),
    CONSTRAINT client_telemetry_events_id_check CHECK ((length(id) = 64)),
    CONSTRAINT client_telemetry_events_model_check CHECK ((length(model) <= 200)),
    CONSTRAINT client_telemetry_events_name_check CHECK ((length(name) <= 96)),
    CONSTRAINT client_telemetry_events_operation_check CHECK ((length(operation) <= 32)),
    CONSTRAINT client_telemetry_events_signal_check CHECK ((signal = ANY (ARRAY['logs'::text, 'metrics'::text, 'traces'::text])))
);

--
-- Name: COLUMN client_telemetry_events.session_id; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.client_telemetry_events.session_id IS 'Client-declared session identity (OTel session.id), bounded to 64 chars. Groups events into a client_sessions row; never grants scope.';

--
-- Name: COLUMN client_telemetry_events.attrs; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.client_telemetry_events.attrs IS 'Allowlisted low-cardinality attributes only (start_type, terminal_type, entrypoint, app_version, repository, type, tool_name, decision). Never bodies, prompts or arbitrary attributes.';

--
-- Name: COLUMN client_telemetry_events.kind; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.client_telemetry_events.kind IS 'Canonical event kind the adapter registry mapped the record to (user_prompt, api_request, token_usage, …, unknown). Per-client names stay in `name`.';

--
-- Name: COLUMN client_telemetry_events.launch_id; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.client_telemetry_events.launch_id IS 'X-Tokamak-Launch-Id / tokamak.launch.id the export carried; the same id the client put on its inference requests.';

--
-- Name: COLUMN client_telemetry_events.request_ref; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.client_telemetry_events.request_ref IS 'The request id the client recorded for an api_request (Claude Code api_request.request_id and kin), bounded. Joins token_usage.upstream_request_id.';

--
-- Name: delegation_revocations; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.delegation_revocations (
    jti text NOT NULL,
    revoked_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    reason text
);

--
-- Name: TABLE delegation_revocations; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.delegation_revocations IS 'Revoked delegation JWT jtis. Read by serviceauth.SnapshotRevocation on a timer; rows self-expire at expires_at (<= now() + 300s).';

--
-- Name: domain_mappings; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.domain_mappings (
    id bigint NOT NULL,
    source_domain character varying(255) NOT NULL,
    target_domain character varying(255) NOT NULL,
    created_by_user_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: domain_mappings_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.domain_mappings_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: domain_mappings_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.domain_mappings_id_seq OWNED BY {{SCHEMA}}.domain_mappings.id;

--
-- Name: environment_reports; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.environment_reports (
    environment character varying(8) NOT NULL,
    service character varying(16) NOT NULL,
    pod character varying(253) NOT NULL,
    payload jsonb NOT NULL,
    observed_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT environment_reports_environment_check CHECK (((environment)::text = ANY (ARRAY['dev', 'stag', 'prod']::character varying[]))),
    CONSTRAINT environment_reports_service_check CHECK (((service)::text = ANY (ARRAY['core', 'auth', 'billing', 'gateway']::character varying[])))
);

--
-- Name: feature_flags; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.feature_flags (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    key character varying(50) NOT NULL,
    name character varying(255) NOT NULL,
    description text,
    category character varying(50),
    metadata jsonb,
    created_at timestamp with time zone DEFAULT now(),
    updated_at timestamp with time zone DEFAULT now()
);

--
-- Name: github_deliveries; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.github_deliveries (
    delivery_id uuid NOT NULL,
    digest text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: github_evidence_queue; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.github_evidence_queue (
    installation_id bigint NOT NULL,
    repository text NOT NULL,
    pr_number bigint NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    available_at timestamp with time zone DEFAULT now() NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    last_error text
);

--
-- Name: github_installations; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.github_installations (
    id bigint NOT NULL,
    organization_id bigint NOT NULL,
    approved_by bigint NOT NULL,
    reporter_ns text NOT NULL,
    required_checks jsonb NOT NULL,
    approved_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: github_pr_evidence; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.github_pr_evidence (
    installation_id bigint NOT NULL,
    repository text NOT NULL,
    pr_number bigint NOT NULL,
    head_sha text DEFAULT ''::text NOT NULL,
    merge_sha text DEFAULT ''::text NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    merged_at timestamp with time zone,
    reverted_at timestamp with time zone,
    ci_green boolean DEFAULT false NOT NULL,
    review_rounds integer DEFAULT 0 NOT NULL,
    changes_requested integer DEFAULT 0 NOT NULL,
    outcome_id bigint,
    check_id bigint,
    refreshed_at timestamp with time zone
);

--
-- Name: github_reverts; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.github_reverts (
    installation_id bigint NOT NULL,
    repository text NOT NULL,
    merge_sha text NOT NULL,
    observed_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: guardrail_events; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.guardrail_events (
    id bigint NOT NULL,
    public_id text NOT NULL,
    organization_id bigint NOT NULL,
    execution_id text,
    api_key_id text,
    user_id text,
    team_id bigint,
    client text,
    policy_id bigint,
    policy_name text DEFAULT ''::text NOT NULL,
    policy_version integer DEFAULT 0 NOT NULL,
    ruleset_version text DEFAULT ''::text NOT NULL,
    rule_id text NOT NULL,
    rule_type text NOT NULL,
    entity text DEFAULT ''::text NOT NULL,
    stage text NOT NULL,
    action text NOT NULL,
    match_count integer DEFAULT 1 NOT NULL,
    json_path text,
    route text DEFAULT ''::text NOT NULL,
    model text,
    score real DEFAULT 0 NOT NULL,
    sample text,
    false_positive_by text,
    false_positive_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT guardrail_events_action_check CHECK ((action = ANY (ARRAY['flag'::text, 'mask'::text, 'cloak'::text, 'block'::text]))),
    CONSTRAINT guardrail_events_stage_check CHECK ((stage = ANY (ARRAY['input'::text, 'output'::text])))
);

--
-- Name: guardrail_events_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.guardrail_events_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: guardrail_events_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.guardrail_events_id_seq OWNED BY {{SCHEMA}}.guardrail_events.id;

--
-- Name: guardrail_key_bindings; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.guardrail_key_bindings (
    organization_id bigint NOT NULL,
    api_key_id text NOT NULL,
    key_name text DEFAULT ''::text NOT NULL,
    policy_id bigint NOT NULL,
    bound_by text DEFAULT ''::text NOT NULL,
    bound_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: guardrail_platform_settings; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.guardrail_platform_settings (
    id smallint DEFAULT 1 NOT NULL,
    enforcement text DEFAULT 'enforce'::text NOT NULL,
    updated_by text DEFAULT ''::text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT guardrail_platform_settings_enforcement_check CHECK ((enforcement = ANY (ARRAY['enforce'::text, 'flag_only'::text, 'off'::text]))),
    CONSTRAINT guardrail_platform_settings_id_check CHECK ((id = 1))
);

--
-- Name: guardrail_policies; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.guardrail_policies (
    id bigint NOT NULL,
    public_id text NOT NULL,
    organization_id bigint NOT NULL,
    name character varying(64) NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    is_default boolean DEFAULT false NOT NULL,
    rules jsonb DEFAULT '[]'::jsonb NOT NULL,
    version integer DEFAULT 1 NOT NULL,
    created_by text DEFAULT ''::text NOT NULL,
    updated_by text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    allow_unscreened_voice boolean DEFAULT false NOT NULL,
    CONSTRAINT guardrail_policies_version_check CHECK ((version >= 1))
);

--
-- Name: guardrail_policies_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.guardrail_policies_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: guardrail_policies_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.guardrail_policies_id_seq OWNED BY {{SCHEMA}}.guardrail_policies.id;

--
-- Name: guardrail_policy_versions; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.guardrail_policy_versions (
    policy_id bigint NOT NULL,
    version integer NOT NULL,
    name character varying(64) NOT NULL,
    enabled boolean NOT NULL,
    rules jsonb NOT NULL,
    changed_by text DEFAULT ''::text NOT NULL,
    changed_at timestamp with time zone DEFAULT now() NOT NULL,
    change_note text,
    allow_unscreened_voice boolean DEFAULT false NOT NULL
);

--
-- Name: inference_capacity_cooldowns; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.inference_capacity_cooldowns (
    scope_key character varying(256) NOT NULL,
    cooldown_until timestamp with time zone NOT NULL
);

--
-- Name: inference_capacity_leases; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.inference_capacity_leases (
    lease_id uuid NOT NULL,
    scope_key character varying(256) NOT NULL,
    expires_at timestamp with time zone NOT NULL
);

--
-- Name: inference_capacity_windows; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.inference_capacity_windows (
    scope_key character varying(256) NOT NULL,
    window_start timestamp with time zone NOT NULL,
    requests bigint NOT NULL,
    tokens bigint NOT NULL,
    CONSTRAINT inference_capacity_windows_requests_check CHECK ((requests >= 0)),
    CONSTRAINT inference_capacity_windows_tokens_check CHECK ((tokens >= 0))
);

--
-- Name: insights_day_digests; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.insights_day_digests (
    id bigint NOT NULL,
    organization_id bigint NOT NULL,
    scope_kind text NOT NULL,
    scope_id bigint DEFAULT 0 NOT NULL,
    tz_offset_minutes integer DEFAULT 0 NOT NULL,
    day date NOT NULL,
    headline text DEFAULT ''::text NOT NULL,
    bullets jsonb DEFAULT '[]'::jsonb NOT NULL,
    themes jsonb DEFAULT '[]'::jsonb NOT NULL,
    sessions integer DEFAULT 0 NOT NULL,
    summarised_sessions integer DEFAULT 0 NOT NULL,
    model text DEFAULT ''::text NOT NULL,
    generated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT insights_day_digests_headline_check CHECK ((length(headline) <= 1000)),
    CONSTRAINT insights_day_digests_model_check CHECK ((length(model) <= 200)),
    CONSTRAINT insights_day_digests_scope_kind_check CHECK ((scope_kind = ANY (ARRAY['org'::text, 'member'::text, 'team'::text]))),
    CONSTRAINT insights_day_digests_tz_offset_minutes_check CHECK (((tz_offset_minutes >= '-840'::integer) AND (tz_offset_minutes <= 840)))
);

--
-- Name: TABLE insights_day_digests; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.insights_day_digests IS 'Generated text for one local day of one Insights scope; a finished day is written once and reused by every window that covers it.';

--
-- Name: insights_day_digests_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.insights_day_digests_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: insights_day_digests_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.insights_day_digests_id_seq OWNED BY {{SCHEMA}}.insights_day_digests.id;

--
-- Name: insights_digests; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.insights_digests (
    id bigint CONSTRAINT pulse_digests_id_not_null NOT NULL,
    organization_id bigint CONSTRAINT pulse_digests_organization_id_not_null NOT NULL,
    scope_kind text CONSTRAINT pulse_digests_scope_kind_not_null NOT NULL,
    scope_id bigint DEFAULT 0 CONSTRAINT pulse_digests_scope_id_not_null NOT NULL,
    period_start timestamp with time zone CONSTRAINT pulse_digests_period_start_not_null NOT NULL,
    period_end timestamp with time zone CONSTRAINT pulse_digests_period_end_not_null NOT NULL,
    summary text DEFAULT ''::text CONSTRAINT pulse_digests_summary_not_null NOT NULL,
    themes jsonb DEFAULT '[]'::jsonb CONSTRAINT pulse_digests_themes_not_null NOT NULL,
    by_day jsonb DEFAULT '[]'::jsonb CONSTRAINT pulse_digests_by_day_not_null NOT NULL,
    sessions integer DEFAULT 0 CONSTRAINT pulse_digests_sessions_not_null NOT NULL,
    prompts integer DEFAULT 0 CONSTRAINT pulse_digests_prompts_not_null NOT NULL,
    model text DEFAULT ''::text CONSTRAINT pulse_digests_model_not_null NOT NULL,
    generated_at timestamp with time zone DEFAULT now() CONSTRAINT pulse_digests_generated_at_not_null NOT NULL,
    summarised_sessions integer DEFAULT 0 NOT NULL,
    tz_offset_minutes integer DEFAULT 0 NOT NULL,
    headline text DEFAULT ''::text NOT NULL,
    highlights jsonb DEFAULT '[]'::jsonb NOT NULL,
    source_fingerprint text DEFAULT ''::text NOT NULL,
    CONSTRAINT insights_digests_headline_check CHECK ((length(headline) <= 1000)),
    CONSTRAINT insights_digests_period_order CHECK ((period_end > period_start)),
    CONSTRAINT insights_digests_tz_offset_check CHECK (((tz_offset_minutes >= '-840'::integer) AND (tz_offset_minutes <= 840))),
    CONSTRAINT pulse_digests_model_check CHECK ((length(model) <= 200)),
    CONSTRAINT pulse_digests_scope_kind_check CHECK ((scope_kind = ANY (ARRAY['org'::text, 'member'::text, 'team'::text]))),
    CONSTRAINT pulse_digests_summary_check CHECK ((length(summary) <= 6000))
);

--
-- Name: TABLE insights_digests; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.insights_digests IS 'Generated narrative per scope (organization, member, team) and day-edged window; the Insights digest cache. Was pulse_digests until 000112.';

--
-- Name: COLUMN insights_digests.summarised_sessions; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.insights_digests.summarised_sessions IS 'Sessions in the window that had a generated summary when this digest was written; the cache rule compares it with the current count.';

--
-- Name: COLUMN insights_digests.source_fingerprint; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.insights_digests.source_fingerprint IS 'The day digests (day, generation time, summarised count) this period text was written from; a different fingerprint makes it stale.';

--
-- Name: insights_link_cursor; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.insights_link_cursor (
    id smallint DEFAULT 1 NOT NULL,
    scan_floor bigint DEFAULT 0 NOT NULL,
    pending_floor bigint DEFAULT 0 NOT NULL,
    pending_at timestamp with time zone,
    optin_fingerprint text DEFAULT ''::text NOT NULL,
    full_scan_at timestamp with time zone,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT insights_link_cursor_id_check CHECK ((id = 1)),
    CONSTRAINT insights_link_cursor_optin_fingerprint_check CHECK ((length(optin_fingerprint) <= 64)),
    CONSTRAINT insights_link_cursor_pending_floor_check CHECK ((pending_floor >= 0)),
    CONSTRAINT insights_link_cursor_scan_floor_check CHECK ((scan_floor >= 0))
);

--
-- Name: TABLE insights_link_cursor; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.insights_link_cursor IS 'Insights reconciler scan progress over token_usage ids (one row). A cache of work done: deleting it only makes the next tick a full scan. Never billing evidence or authorization.';

--
-- Name: insights_summary_claims; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.insights_summary_claims (
    session_row_id text NOT NULL,
    organization_id bigint NOT NULL,
    user_id bigint NOT NULL,
    owner_token text,
    fence bigint NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    claimed_at timestamp with time zone,
    lease_until timestamp with time zone,
    claim_deadline timestamp with time zone,
    last_attempt_at timestamp with time zone NOT NULL,
    next_attempt_at timestamp with time zone NOT NULL,
    CONSTRAINT insights_summary_claims_attempts_check CHECK (((attempts >= 0) AND (attempts <= 32))),
    CONSTRAINT insights_summary_claims_fence_check CHECK ((fence > 0)),
    CONSTRAINT insights_summary_claims_owner_token_check CHECK (((length(owner_token) >= 1) AND (length(owner_token) <= 100))),
    CONSTRAINT insights_summary_claims_ownership CHECK ((((owner_token IS NULL) AND (claimed_at IS NULL) AND (lease_until IS NULL) AND (claim_deadline IS NULL)) OR ((owner_token IS NOT NULL) AND (claimed_at IS NOT NULL) AND (lease_until IS NOT NULL) AND (claim_deadline IS NOT NULL) AND (lease_until > claimed_at) AND (lease_until <= claim_deadline) AND (claim_deadline <= (claimed_at + '00:05:00'::interval)))))
);

--
-- Name: TABLE insights_summary_claims; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.insights_summary_claims IS 'Durable short session-summary leases, persistent monotone fences and retry eligibility; never billing evidence or authorization.';

--
-- Name: invite_requests; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.invite_requests (
    id character varying(36) NOT NULL,
    email character varying(320) NOT NULL,
    status character varying(20) DEFAULT 'pending'::character varying NOT NULL,
    invite_token character varying(255),
    requested_at timestamp with time zone DEFAULT now() NOT NULL,
    reviewed_at timestamp with time zone,
    reviewed_by character varying(36),
    expires_at timestamp with time zone,
    used_at timestamp with time zone,
    notes text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    organization_id bigint,
    created_by bigint NOT NULL
);

--
-- Name: login_events; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.login_events (
    id bigint NOT NULL,
    user_id bigint NOT NULL,
    occurred_at timestamp with time zone DEFAULT now() NOT NULL,
    method text DEFAULT 'session'::text NOT NULL,
    provider text DEFAULT ''::text NOT NULL,
    client_name text DEFAULT ''::text NOT NULL,
    ip_hash text DEFAULT ''::text NOT NULL,
    user_agent text DEFAULT ''::text NOT NULL,
    actor_user_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: TABLE login_events; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.login_events IS 'Append-only session-start history. One row per distinct sign-in (the writer de-duplicates within a window), unlike users.last_login_at which is overwritten. History begins when this migration ran; there is nothing to backfill from.';

--
-- Name: COLUMN login_events.ip_hash; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.login_events.ip_hash IS 'SHA-256 of the client address, never the address itself. Answers "same origin as last time" without identifying the origin.';

--
-- Name: COLUMN login_events.actor_user_id; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.login_events.actor_user_id IS 'For method=impersonation, the platform operator who assumed this account. NULL for ordinary sign-ins.';

--
-- Name: login_events_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.login_events_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: login_events_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.login_events_id_seq OWNED BY {{SCHEMA}}.login_events.id;

--
-- Name: mcp_access_history; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.mcp_access_history (
    id bigint NOT NULL,
    organization_id bigint NOT NULL,
    actor_id bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    request_id character varying(64) DEFAULT ''::character varying NOT NULL,
    grant_id character varying(64) DEFAULT ''::character varying NOT NULL,
    trace_id character varying(32) DEFAULT ''::character varying NOT NULL,
    http_method character varying(12) NOT NULL,
    http_status integer NOT NULL,
    mcp_method character varying(40) NOT NULL,
    tool character varying(64) NOT NULL,
    outcome character varying(24) NOT NULL,
    duration_ms bigint NOT NULL,
    CONSTRAINT mcp_access_history_actor_id_check CHECK ((actor_id > 0)),
    CONSTRAINT mcp_access_history_duration_ms_check CHECK ((duration_ms >= 0)),
    CONSTRAINT mcp_access_history_http_status_check CHECK (((http_status >= 100) AND (http_status <= 599)))
);

--
-- Name: mcp_access_history_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.mcp_access_history_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: mcp_access_history_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.mcp_access_history_id_seq OWNED BY {{SCHEMA}}.mcp_access_history.id;

--
-- Name: media_objects; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.media_objects (
    id character varying(40) NOT NULL,
    storage_provider character varying(32) NOT NULL,
    storage_key character varying(255) NOT NULL,
    mime_type character varying(255) NOT NULL,
    bytes bigint NOT NULL,
    sha256 character(64) NOT NULL,
    created_by character varying(64),
    retention_until timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    organization_id bigint,
    owner_id bigint,
    CONSTRAINT media_owner_scope CHECK ((((organization_id IS NULL) AND (owner_id IS NULL)) OR ((organization_id IS NOT NULL) AND (owner_id IS NOT NULL) AND (organization_id > 0) AND (owner_id > 0))))
);

--
-- Name: model_aliases; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.model_aliases (
    id bigint NOT NULL,
    model_public_id character varying(128) NOT NULL,
    alias character varying(160) NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ck_model_aliases_alias_normalised CHECK ((((alias)::text = lower(btrim((alias)::text))) AND ((alias)::text <> ''::text))),
    CONSTRAINT ck_model_aliases_not_self CHECK (((alias)::text <> (model_public_id)::text))
);

--
-- Name: model_aliases_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.model_aliases_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: model_aliases_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.model_aliases_id_seq OWNED BY {{SCHEMA}}.model_aliases.id;

--
-- Name: model_catalogs; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.model_catalogs (
    id integer NOT NULL,
    public_id character varying(64) NOT NULL,
    supported_parameters jsonb NOT NULL,
    architecture jsonb NOT NULL,
    tags jsonb,
    notes text,
    is_moderated boolean,
    active boolean DEFAULT true,
    status character varying(32) DEFAULT 'init'::character varying NOT NULL,
    extras jsonb,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    supports_images boolean DEFAULT false NOT NULL,
    supports_embeddings boolean DEFAULT false NOT NULL,
    supports_reasoning boolean DEFAULT false NOT NULL,
    supports_audio boolean DEFAULT false NOT NULL,
    supports_video boolean DEFAULT false NOT NULL,
    family character varying(128),
    experimental boolean DEFAULT false NOT NULL,
    model_display_name character varying(255) DEFAULT ''::character varying NOT NULL,
    context_length integer,
    description text,
    requires_feature_flag character varying(50),
    supports_tools boolean DEFAULT true NOT NULL,
    supports_instruct boolean DEFAULT false NOT NULL,
    supports_browser boolean DEFAULT false NOT NULL,
    organization_id bigint,
    lifecycle character varying(16) DEFAULT 'draft'::character varying NOT NULL,
    CONSTRAINT model_catalogs_lifecycle_check CHECK (((lifecycle)::text = ANY (ARRAY['draft', 'live', 'retired']::character varying[])))
);

--
-- Name: model_catalogs_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.model_catalogs_id_seq
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: model_catalogs_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.model_catalogs_id_seq OWNED BY {{SCHEMA}}.model_catalogs.id;

--
-- Name: model_router_policies; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.model_router_policies (
    id bigint NOT NULL,
    organization_id bigint,
    enabled boolean DEFAULT false NOT NULL,
    classifier_model character varying(128) DEFAULT 'jev/jev-latest'::character varying NOT NULL,
    min_confidence numeric(4,3) DEFAULT 0.5 NOT NULL,
    classifier_timeout_ms integer DEFAULT 1500 NOT NULL,
    fallback_tier character varying(32),
    tiers jsonb DEFAULT '[]'::jsonb NOT NULL,
    version integer DEFAULT 1 NOT NULL,
    updated_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    tasks jsonb DEFAULT '[]'::jsonb NOT NULL,
    task_min_confidence numeric(4,3) DEFAULT 0.5 NOT NULL,
    prefer_native_api boolean DEFAULT false NOT NULL,
    escalate_on_correction boolean DEFAULT false NOT NULL,
    sticky_min_context_tokens integer DEFAULT 0 NOT NULL,
    CONSTRAINT ck_model_router_policies_classifier CHECK ((((classifier_model)::text = lower(btrim((classifier_model)::text))) AND ((classifier_model)::text <> ''::text))),
    CONSTRAINT ck_model_router_policies_min_confidence CHECK (((min_confidence >= (0)::numeric) AND (min_confidence <= (1)::numeric))),
    CONSTRAINT ck_model_router_policies_sticky_min_context_tokens CHECK (((sticky_min_context_tokens >= 0) AND (sticky_min_context_tokens <= 2000000))),
    CONSTRAINT ck_model_router_policies_task_min_confidence CHECK (((task_min_confidence >= (0)::numeric) AND (task_min_confidence <= (1)::numeric))),
    CONSTRAINT ck_model_router_policies_tasks CHECK ((jsonb_typeof(tasks) = 'array'::text)),
    CONSTRAINT ck_model_router_policies_tiers CHECK ((jsonb_typeof(tiers) = 'array'::text)),
    CONSTRAINT ck_model_router_policies_timeout CHECK (((classifier_timeout_ms >= 100) AND (classifier_timeout_ms <= 10000)))
);

--
-- Name: model_router_policies_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.model_router_policies_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: model_router_policies_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.model_router_policies_id_seq OWNED BY {{SCHEMA}}.model_router_policies.id;

--
-- Name: model_sell_prices; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.model_sell_prices (
    id bigint NOT NULL,
    model_catalog_id integer NOT NULL,
    provider_model_id integer,
    organization_id bigint,
    price jsonb NOT NULL,
    effective_from timestamp with time zone DEFAULT now() NOT NULL,
    superseded_at timestamp with time zone,
    created_by bigint,
    reason text DEFAULT ''::text NOT NULL,
    CONSTRAINT model_sell_prices_organization_id_check CHECK ((organization_id IS NULL))
);

--
-- Name: model_sell_prices_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.model_sell_prices_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: model_sell_prices_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.model_sell_prices_id_seq OWNED BY {{SCHEMA}}.model_sell_prices.id;

--
-- Name: notification_deliveries; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.notification_deliveries (
    id bigint NOT NULL,
    outbox_id bigint NOT NULL,
    channel character varying(16) NOT NULL,
    recipient character varying(320) NOT NULL,
    status character varying(16) NOT NULL,
    error text,
    attempted_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT notification_deliveries_channel_check CHECK (((channel)::text = ANY (ARRAY['email', 'webhook']::character varying[]))),
    CONSTRAINT notification_deliveries_status_check CHECK (((status)::text = ANY (ARRAY['sent', 'failed', 'skipped']::character varying[])))
);

--
-- Name: notification_deliveries_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.notification_deliveries_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: notification_deliveries_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.notification_deliveries_id_seq OWNED BY {{SCHEMA}}.notification_deliveries.id;

--
-- Name: notification_outbox; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.notification_outbox (
    id bigint NOT NULL,
    kind character varying(64) NOT NULL,
    organization_id bigint,
    budget_event_id bigint,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    status character varying(16) DEFAULT 'pending'::character varying NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    last_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    completed_at timestamp with time zone,
    CONSTRAINT notification_outbox_status_check CHECK (((status)::text = ANY (ARRAY['pending', 'delivered', 'failed']::character varying[])))
);

--
-- Name: notification_outbox_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.notification_outbox_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: notification_outbox_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.notification_outbox_id_seq OWNED BY {{SCHEMA}}.notification_outbox.id;

--
-- Name: notification_webhooks; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.notification_webhooks (
    organization_id bigint NOT NULL,
    revision uuid NOT NULL,
    url text NOT NULL,
    secret_ciphertext text NOT NULL,
    secret_key_id text NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: offering_costs; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.offering_costs (
    id bigint NOT NULL,
    provider_model_id integer NOT NULL,
    price jsonb NOT NULL,
    source character varying(8) NOT NULL,
    effective_from timestamp with time zone DEFAULT now() NOT NULL,
    superseded_at timestamp with time zone,
    created_by bigint,
    reason text DEFAULT ''::text NOT NULL,
    CONSTRAINT offering_costs_source_check CHECK (((source)::text = ANY (ARRAY['legacy', 'synced', 'manual']::character varying[])))
);

--
-- Name: offering_costs_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.offering_costs_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: offering_costs_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.offering_costs_id_seq OWNED BY {{SCHEMA}}.offering_costs.id;

--
-- Name: org_byok_settings; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.org_byok_settings (
    organization_id bigint NOT NULL,
    precedence character varying(16) DEFAULT 'org_first'::character varying NOT NULL,
    fee_bps integer DEFAULT 0 NOT NULL,
    allow_fallback boolean DEFAULT true NOT NULL,
    allowed_kinds text[] DEFAULT ARRAY['anthropic'::text, 'openai'::text] NOT NULL,
    updated_by bigint,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT org_byok_settings_fee_bps_check CHECK (((fee_bps >= 0) AND (fee_bps <= 10000))),
    CONSTRAINT org_byok_settings_precedence_check CHECK (((precedence)::text = ANY (ARRAY['org_first', 'org_only', 'platform_first']::character varying[])))
);

--
-- Name: org_capture_destinations; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.org_capture_destinations (
    organization_id bigint NOT NULL,
    bucket text NOT NULL,
    region text DEFAULT 'us-east-1'::text NOT NULL,
    endpoint text DEFAULT ''::text NOT NULL,
    prefix text DEFAULT ''::text NOT NULL,
    path_style boolean DEFAULT false NOT NULL,
    access_key_id text NOT NULL,
    secret_ciphertext text NOT NULL,
    key_id text NOT NULL,
    verified_at timestamp with time zone,
    last_error text,
    updated_by bigint,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT org_capture_destinations_bucket_check CHECK (((length(bucket) >= 3) AND (length(bucket) <= 255)))
);

--
-- Name: org_capture_settings; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.org_capture_settings (
    organization_id bigint NOT NULL,
    mode text DEFAULT 'metadata_only'::text NOT NULL,
    images text DEFAULT 'sidecar'::text NOT NULL,
    raw_sse boolean DEFAULT false NOT NULL,
    retention_days integer DEFAULT 90 NOT NULL,
    member_opt_out_allowed boolean DEFAULT true NOT NULL,
    require_tag boolean DEFAULT false NOT NULL,
    redact boolean DEFAULT true NOT NULL,
    default_tags text[] DEFAULT '{}'::text[] NOT NULL,
    dropped_count bigint DEFAULT 0 NOT NULL,
    updated_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    member_self_export boolean DEFAULT false NOT NULL,
    CONSTRAINT org_capture_settings_images_check CHECK ((images = ANY (ARRAY['sidecar'::text, 'inline'::text, 'drop'::text]))),
    CONSTRAINT org_capture_settings_mode_check CHECK ((mode = ANY (ARRAY['off'::text, 'metadata_only'::text, 'full'::text]))),
    CONSTRAINT org_capture_settings_retention_days_check CHECK (((retention_days >= 1) AND (retention_days <= 730)))
);

--
-- Name: org_credential_events; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.org_credential_events (
    id bigint NOT NULL,
    credential_id bigint NOT NULL,
    organization_id bigint NOT NULL,
    kind character varying(32) NOT NULL,
    detail character varying(400) DEFAULT ''::character varying NOT NULL,
    actor_user_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: org_credential_events_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.org_credential_events_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: org_credential_events_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.org_credential_events_id_seq OWNED BY {{SCHEMA}}.org_credential_events.id;

--
-- Name: org_credential_models; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.org_credential_models (
    id bigint NOT NULL,
    credential_id bigint NOT NULL,
    organization_id bigint NOT NULL,
    model_public_id character varying(128) NOT NULL,
    upstream_model_id character varying(255) NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    access character varying(16) DEFAULT 'unknown'::character varying NOT NULL,
    access_detail character varying(200),
    verified_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT org_credential_models_access_check CHECK (((access)::text = ANY (ARRAY['verified', 'denied', 'unlisted', 'unknown']::character varying[])))
);

--
-- Name: org_credential_models_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.org_credential_models_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: org_credential_models_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.org_credential_models_id_seq OWNED BY {{SCHEMA}}.org_credential_models.id;

--
-- Name: org_guardrail_settings; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.org_guardrail_settings (
    organization_id bigint NOT NULL,
    fail_mode text DEFAULT 'open'::text NOT NULL,
    log_matched_content boolean DEFAULT false NOT NULL,
    retention_days integer DEFAULT 30 NOT NULL,
    max_scan_bytes integer DEFAULT 4194304 NOT NULL,
    on_truncate text DEFAULT 'allow'::text NOT NULL,
    cloak_key_version integer DEFAULT 1 NOT NULL,
    cloak_key_rotated_at timestamp with time zone,
    updated_by text DEFAULT ''::text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT org_guardrail_settings_fail_mode_check CHECK ((fail_mode = ANY (ARRAY['open'::text, 'closed'::text]))),
    CONSTRAINT org_guardrail_settings_on_truncate_check CHECK ((on_truncate = ANY (ARRAY['allow'::text, 'block'::text]))),
    CONSTRAINT org_guardrail_settings_retention_days_check CHECK (((retention_days >= 1) AND (retention_days <= 365)))
);

--
-- Name: org_model_prices; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.org_model_prices (
    id bigint NOT NULL,
    organization_id bigint NOT NULL,
    model_public_id character varying(128) NOT NULL,
    source character varying(16) NOT NULL,
    discount_bps integer,
    lines jsonb NOT NULL,
    version character varying(40) NOT NULL,
    effective_from timestamp with time zone DEFAULT now() NOT NULL,
    superseded_at timestamp with time zone,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT org_model_prices_discount_bps_check CHECK (((discount_bps IS NULL) OR ((discount_bps >= 0) AND (discount_bps <= 10000)))),
    CONSTRAINT org_model_prices_source_check CHECK (((source)::text = ANY (ARRAY['discount', 'custom']::character varying[])))
);

--
-- Name: org_model_prices_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.org_model_prices_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: org_model_prices_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.org_model_prices_id_seq OWNED BY {{SCHEMA}}.org_model_prices.id;

--
-- Name: org_provider_credentials; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.org_provider_credentials (
    id bigint NOT NULL,
    public_id character varying(40) DEFAULT ('opc_'::text || substr(replace((gen_random_uuid())::text, '-'::text, ''::text), 1, 20)) NOT NULL,
    organization_id bigint NOT NULL,
    kind character varying(32) NOT NULL,
    alias character varying(80) NOT NULL,
    ciphertext text NOT NULL,
    key_id character varying(32) NOT NULL,
    secret_hint character varying(32) NOT NULL,
    account_fingerprint character varying(64) DEFAULT ''::character varying NOT NULL,
    account_label character varying(120),
    status character varying(16) DEFAULT 'active'::character varying NOT NULL,
    invalid_reason character varying(200),
    last_error_code character varying(80),
    last_error_at timestamp with time zone,
    last_used_at timestamp with time zone,
    pinned boolean DEFAULT false NOT NULL,
    sort_order integer DEFAULT 1 NOT NULL,
    template_version character varying(64),
    created_by bigint,
    updated_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    CONSTRAINT org_provider_credentials_kind_check CHECK (((kind)::text = ANY (ARRAY['anthropic', 'openai', 'google']::character varying[]))),
    CONSTRAINT org_provider_credentials_sort_order_check CHECK (((sort_order >= 0) AND (sort_order <= 1000))),
    CONSTRAINT org_provider_credentials_status_check CHECK (((status)::text = ANY (ARRAY['active', 'disabled', 'invalid']::character varying[])))
);

--
-- Name: org_provider_credentials_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.org_provider_credentials_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: org_provider_credentials_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.org_provider_credentials_id_seq OWNED BY {{SCHEMA}}.org_provider_credentials.id;

--
-- Name: org_usage_report_settings; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.org_usage_report_settings (
    organization_id bigint NOT NULL,
    monthly_auto boolean DEFAULT true NOT NULL,
    email_admins boolean DEFAULT false NOT NULL,
    updated_by bigint,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: org_usage_reports; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.org_usage_reports (
    id text NOT NULL,
    organization_id bigint NOT NULL,
    period_month date NOT NULL,
    state text DEFAULT 'queued'::text NOT NULL,
    partial boolean DEFAULT false NOT NULL,
    trigger text DEFAULT 'manual'::text NOT NULL,
    schema_version integer DEFAULT 1 NOT NULL,
    snapshot jsonb,
    error text,
    created_by bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    lease_until timestamp with time zone,
    notified_at timestamp with time zone,
    notify_attempts integer DEFAULT 0 NOT NULL,
    notify_error text,
    schedule_month date,
    notify_lease_until timestamp with time zone,
    notify_delivered text[] DEFAULT '{}'::text[] NOT NULL,
    generate_attempts integer DEFAULT 0 NOT NULL,
    CONSTRAINT org_usage_reports_generate_attempts CHECK ((generate_attempts >= 0)),
    CONSTRAINT org_usage_reports_period_month_check CHECK ((EXTRACT(day FROM period_month) = (1)::numeric)),
    CONSTRAINT org_usage_reports_schedule_month CHECK (((schedule_month IS NULL) OR ((trigger = 'schedule'::text) AND (schedule_month = period_month)))),
    CONSTRAINT org_usage_reports_state_check CHECK ((state = ANY (ARRAY['queued'::text, 'running'::text, 'done'::text, 'failed'::text]))),
    CONSTRAINT org_usage_reports_trigger_check CHECK ((trigger = ANY (ARRAY['manual'::text, 'schedule'::text])))
);

--
-- Name: organization_domains; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.organization_domains (
    id bigint NOT NULL,
    public_id character varying(64) NOT NULL,
    organization_id bigint NOT NULL,
    domain character varying(253) NOT NULL,
    status character varying(16) DEFAULT 'pending'::character varying NOT NULL,
    verification_method character varying(16) DEFAULT 'dns_txt'::character varying NOT NULL,
    verification_token character varying(128) NOT NULL,
    auto_join boolean DEFAULT false NOT NULL,
    created_by_user_id bigint,
    verified_at timestamp with time zone,
    last_checked_at timestamp with time zone,
    last_check_error text,
    failing_since timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT organization_domains_auto_join_verified_chk CHECK (((NOT auto_join) OR ((status)::text = 'verified'::text))),
    CONSTRAINT organization_domains_lowercase_chk CHECK ((((domain)::text = lower(btrim((domain)::text))) AND ((domain)::text <> ''::text))),
    CONSTRAINT organization_domains_method_chk CHECK (((verification_method)::text = ANY (ARRAY['dns_txt', 'legacy']::character varying[]))),
    CONSTRAINT organization_domains_status_chk CHECK (((status)::text = ANY (ARRAY['pending', 'verified']::character varying[]))),
    CONSTRAINT organization_domains_verified_at_chk CHECK ((((status)::text = 'verified'::text) = (verified_at IS NOT NULL)))
);

--
-- Name: organization_domains_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.organization_domains_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: organization_domains_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.organization_domains_id_seq OWNED BY {{SCHEMA}}.organization_domains.id;

--
-- Name: organization_members; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.organization_members (
    id bigint NOT NULL,
    public_id character varying(32) NOT NULL,
    organization_id bigint NOT NULL,
    user_id bigint NOT NULL,
    role character varying(20) DEFAULT 'member'::character varying NOT NULL,
    joined_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    disabled_at timestamp with time zone,
    disabled_by bigint,
    CONSTRAINT ck_organization_members_role CHECK (((role)::text = ANY (ARRAY['owner'::text, 'admin'::text, 'billing_admin'::text, 'member'::text])))
);

--
-- Name: organization_members_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.organization_members_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: organization_members_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.organization_members_id_seq OWNED BY {{SCHEMA}}.organization_members.id;

--
-- Name: organizations; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.organizations (
    id bigint NOT NULL,
    public_id character varying(32) NOT NULL,
    name character varying(255) NOT NULL,
    slug character varying(100) NOT NULL,
    is_default boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    allowed_email_domains jsonb DEFAULT '[]'::jsonb NOT NULL,
    permission_version bigint DEFAULT 1 NOT NULL,
    policy_version bigint DEFAULT 1 NOT NULL,
    archived_at timestamp with time zone,
    enabled_features jsonb DEFAULT '{}'::jsonb NOT NULL,
    internal_model character varying(128) DEFAULT ''::character varying NOT NULL,
    owner_id bigint,
    is_personal boolean DEFAULT false NOT NULL,
    budget_time_zone character varying(64) DEFAULT 'UTC'::character varying NOT NULL
);

--
-- Name: organizations_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.organizations_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: organizations_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.organizations_id_seq OWNED BY {{SCHEMA}}.organizations.id;

--
-- Name: outcome_execution_allocations; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.outcome_execution_allocations (
    execution_id uuid NOT NULL,
    outcome_id bigint NOT NULL
);

--
-- Name: outcome_projection_queue; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.outcome_projection_queue (
    outcome_id bigint NOT NULL,
    enqueued_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: outcome_reporters; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.outcome_reporters (
    organization_id bigint NOT NULL,
    namespace text NOT NULL,
    user_id bigint,
    api_key_id uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: outcome_revisions; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.outcome_revisions (
    outcome_id bigint NOT NULL,
    revision bigint NOT NULL,
    actor text NOT NULL,
    reason text NOT NULL,
    payload jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: outcome_run_allocations; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.outcome_run_allocations (
    run_id uuid NOT NULL,
    outcome_id bigint NOT NULL
);

--
-- Name: pool_contributions_legacy_2026_09; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.pool_contributions_legacy_2026_09 (
    id bigint CONSTRAINT pool_contributions_id_not_null NOT NULL,
    user_id bigint CONSTRAINT pool_contributions_user_id_not_null NOT NULL,
    token_type character varying(16) CONSTRAINT pool_contributions_token_type_not_null NOT NULL,
    encrypted_token text CONSTRAINT pool_contributions_encrypted_token_not_null NOT NULL,
    encrypted_refresh_token text,
    setup_token text,
    token_expires_at timestamp with time zone,
    token_hint character varying(16),
    account_fingerprint character varying(64),
    usage_limit_pct smallint DEFAULT 100 CONSTRAINT pool_contributions_usage_limit_pct_not_null NOT NULL,
    shared boolean DEFAULT false CONSTRAINT pool_contributions_shared_not_null NOT NULL,
    status character varying(16) DEFAULT 'active'::character varying CONSTRAINT pool_contributions_status_not_null NOT NULL,
    rate_limited_at timestamp with time zone,
    rate_limit_reset_at timestamp with time zone,
    last_used_at timestamp with time zone,
    total_requests bigint DEFAULT 0 CONSTRAINT pool_contributions_total_requests_not_null NOT NULL,
    total_tokens_served bigint DEFAULT 0 CONSTRAINT pool_contributions_total_tokens_served_not_null NOT NULL,
    created_at timestamp with time zone DEFAULT now() CONSTRAINT pool_contributions_created_at_not_null NOT NULL,
    updated_at timestamp with time zone DEFAULT now() CONSTRAINT pool_contributions_updated_at_not_null NOT NULL,
    deleted_at timestamp with time zone,
    provider character varying(32) DEFAULT 'claude'::character varying CONSTRAINT pool_contributions_provider_not_null NOT NULL,
    encrypted_auth_json text,
    alias character varying(64),
    organization_id bigint CONSTRAINT pool_contributions_organization_id_not_null NOT NULL,
    CONSTRAINT pool_contributions_status_check CHECK (((status)::text = ANY (ARRAY[('active'::character varying)::text, ('paused'::character varying)::text, ('revoked'::character varying)::text]))),
    CONSTRAINT pool_contributions_token_type_check CHECK (((token_type)::text = ANY (ARRAY[('api_key'::character varying)::text, ('session'::character varying)::text, ('setup_token'::character varying)::text, ('auth_json'::character varying)::text, ('proxy_router'::character varying)::text, ('access_token'::character varying)::text]))),
    CONSTRAINT pool_contributions_usage_limit_pct_check CHECK (((usage_limit_pct >= 1) AND (usage_limit_pct <= 100)))
);

--
-- Name: pool_contributions_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.pool_contributions_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: pool_contributions_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.pool_contributions_id_seq OWNED BY {{SCHEMA}}.pool_contributions_legacy_2026_09.id;

--
-- Name: provider_discovered_models; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.provider_discovered_models (
    id bigint NOT NULL,
    provider_id integer NOT NULL,
    upstream_model_id character varying(255) NOT NULL,
    raw jsonb NOT NULL,
    reported_price jsonb,
    reported_limits jsonb,
    suggested_model_public_id character varying(128),
    provider_model_id integer,
    first_seen_at timestamp with time zone NOT NULL,
    last_seen_at timestamp with time zone NOT NULL,
    ignored_at timestamp with time zone,
    acknowledged_cost_version_id bigint,
    CONSTRAINT provider_discovered_models_raw_check CHECK ((pg_column_size(raw) <= 65536))
);

--
-- Name: provider_discovered_models_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.provider_discovered_models_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: provider_discovered_models_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.provider_discovered_models_id_seq OWNED BY {{SCHEMA}}.provider_discovered_models.id;

--
-- Name: provider_models; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.provider_models (
    id integer NOT NULL,
    provider_id integer NOT NULL,
    public_id character varying(64) NOT NULL,
    kind character varying(64) NOT NULL,
    model_catalog_id integer,
    model_public_id character varying(128) NOT NULL,
    provider_original_model_id character varying(255) NOT NULL,
    pricing jsonb NOT NULL,
    token_limits jsonb,
    active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    model_display_name character varying(255) DEFAULT ''::character varying NOT NULL,
    category character varying(128) DEFAULT ''::character varying NOT NULL,
    category_order_number integer DEFAULT 0 NOT NULL,
    model_order_number integer DEFAULT 0 NOT NULL,
    supports_auto_mode boolean DEFAULT false NOT NULL,
    supports_thinking_mode boolean DEFAULT false NOT NULL,
    default_conversation_mode character varying(64) DEFAULT 'standard'::character varying NOT NULL,
    provider_flags jsonb,
    reasoning_config jsonb,
    organization_id bigint,
    pricing_source character varying(16) DEFAULT 'synced'::character varying NOT NULL,
    route_position integer,
    paused_at timestamp with time zone,
    paused_reason character varying(16),
    missed_syncs integer DEFAULT 0 NOT NULL,
    last_miss_listed_at timestamp with time zone,
    offerings_backfilled_at timestamp with time zone,
    CONSTRAINT provider_models_paused_check CHECK (((paused_at IS NULL) = (paused_reason IS NULL))),
    CONSTRAINT provider_models_paused_reason_check CHECK (((paused_reason)::text = ANY (ARRAY['missed_syncs', 'admin']::character varying[]))),
    CONSTRAINT provider_models_pricing_source_check CHECK (((pricing_source)::text = ANY (ARRAY['synced', 'manual']::character varying[])))
);

--
-- Name: provider_models_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.provider_models_id_seq
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: provider_models_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.provider_models_id_seq OWNED BY {{SCHEMA}}.provider_models.id;

--
-- Name: providers; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.providers (
    id integer NOT NULL,
    public_id character varying(64) NOT NULL,
    display_name character varying(255) NOT NULL,
    kind character varying(64) NOT NULL,
    base_url character varying(512),
    encrypted_api_key text,
    api_key_hint character varying(128),
    is_moderated boolean DEFAULT false NOT NULL,
    active boolean DEFAULT true NOT NULL,
    metadata jsonb,
    last_synced_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    endpoints jsonb,
    category character varying(20) DEFAULT 'llm'::character varying NOT NULL,
    organization_id bigint,
    misses_counted_at timestamp with time zone
);

--
-- Name: providers_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.providers_id_seq
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: providers_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.providers_id_seq OWNED BY {{SCHEMA}}.providers.id;

--
-- Name: pulse_digests_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.pulse_digests_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: pulse_digests_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.pulse_digests_id_seq OWNED BY {{SCHEMA}}.insights_digests.id;

--
-- Name: refresh_tokens; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.refresh_tokens (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id integer NOT NULL,
    token_hash character varying(128) NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: request_archives; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.request_archives (
    id bigint NOT NULL,
    request_id character varying(64) NOT NULL,
    user_id character varying(255) NOT NULL,
    conversation_id character varying(255),
    chat_project_id character varying(255),
    model character varying(255) NOT NULL,
    provider character varying(255) NOT NULL,
    prompt_tokens integer DEFAULT 0 NOT NULL,
    completion_tokens integer DEFAULT 0 NOT NULL,
    total_tokens integer DEFAULT 0 NOT NULL,
    request_type character varying(20) DEFAULT 'chat'::character varying NOT NULL,
    s3_bucket character varying(255) NOT NULL,
    s3_key character varying(1024) NOT NULL,
    payload_size_bytes bigint DEFAULT 0 NOT NULL,
    compressed_size_bytes bigint DEFAULT 0 NOT NULL,
    archived_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: request_archives_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.request_archives_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: request_archives_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.request_archives_id_seq OWNED BY {{SCHEMA}}.request_archives.id;

--
-- Name: request_prompt_captures; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.request_prompt_captures (
    event_id text NOT NULL,
    organization_id bigint NOT NULL,
    user_id bigint NOT NULL,
    session_row_id text NOT NULL,
    occurred_at timestamp with time zone NOT NULL,
    prompt text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    adopted_at timestamp with time zone,
    CONSTRAINT request_prompt_captures_event_id_check CHECK ((length(event_id) = 64)),
    CONSTRAINT request_prompt_captures_prompt_check CHECK (((length(prompt) >= 1) AND (length(prompt) <= 16384))),
    CONSTRAINT request_prompt_captures_session_row_id_check CHECK (((length(session_row_id) >= 1) AND (length(session_row_id) <= 128))),
    CONSTRAINT request_prompt_captures_text_until_adopted CHECK (((adopted_at IS NULL) = (prompt IS NOT NULL)))
);

--
-- Name: TABLE request_prompt_captures; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.request_prompt_captures IS 'Prompt text read off request bodies for request-derived sessions, written only for organizations with insights_prompt_summaries on. Adopted into client_prompt_captures once the session row exists, which blanks prompt; the text-free row is the replay ledger until its session row goes. Unadopted text is swept after TOKAMAK_INSIGHTS_SUMMARY_CAPTURE_RETENTION.';

--
-- Name: response_routes; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.response_routes (
    response_id text NOT NULL,
    provider_id bigint,
    user_id bigint NOT NULL,
    organization_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    model_public_id character varying(128),
    org_credential_id bigint,
    CONSTRAINT ck_response_routes_one_owner CHECK (((provider_id IS NULL) <> (org_credential_id IS NULL)))
);

--
-- Name: session_usage_links; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.session_usage_links (
    token_usage_id bigint NOT NULL,
    usage_created_at timestamp with time zone NOT NULL,
    organization_id bigint NOT NULL,
    session_row_id text,
    tier text NOT NULL,
    linked_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT session_usage_links_tier_check CHECK ((tier = ANY (ARRAY['request'::text, 'session'::text, 'launch'::text, 'window'::text, 'none'::text]))),
    CONSTRAINT session_usage_links_tier_target CHECK (((tier = 'none'::text) = (session_row_id IS NULL)))
);

--
-- Name: TABLE session_usage_links; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.session_usage_links IS 'One row per metered request the Pulse reconciler examined: the client session it was joined to and by which evidence tier. Projection of token_usage; rebuilt, never authoritative.';

--
-- Name: team_kinds; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.team_kinds (
    id bigint NOT NULL,
    organization_id bigint,
    key character varying(40) NOT NULL,
    label character varying(80) NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    sort_order integer DEFAULT 100 NOT NULL,
    archived_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ck_team_kinds_key CHECK (((key)::text ~ '^[a-z][a-z0-9_]{0,39}$'::text))
);

--
-- Name: team_kinds_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.team_kinds_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: team_kinds_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.team_kinds_id_seq OWNED BY {{SCHEMA}}.team_kinds.id;

--
-- Name: team_members; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.team_members (
    id bigint NOT NULL,
    public_id text NOT NULL,
    team_id bigint NOT NULL,
    user_id bigint NOT NULL,
    role character varying(20) DEFAULT 'member'::character varying NOT NULL,
    joined_at timestamp with time zone DEFAULT now() NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT team_members_role_check CHECK (((role)::text = ANY (ARRAY['owner'::text, 'admin'::text, 'member'::text])))
);

--
-- Name: team_members_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.team_members_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: team_members_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.team_members_id_seq OWNED BY {{SCHEMA}}.team_members.id;

--
-- Name: teams; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.teams (
    id bigint NOT NULL,
    public_id text NOT NULL,
    organization_id bigint NOT NULL,
    name character varying(255) NOT NULL,
    slug character varying(100) NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    owner_id bigint,
    created_by bigint,
    archived_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    parent_team_id bigint,
    kind_id bigint NOT NULL,
    ancestor_ids bigint[] DEFAULT '{}'::bigint[] NOT NULL,
    CONSTRAINT ck_teams_max_depth CHECK ((cardinality(ancestor_ids) <= 4)),
    CONSTRAINT ck_teams_parent_not_self CHECK (((parent_team_id IS NULL) OR (parent_team_id <> id)))
);

--
-- Name: teams_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.teams_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: teams_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.teams_id_seq OWNED BY {{SCHEMA}}.teams.id;

--
-- Name: telemetry_vocabulary_samples; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.telemetry_vocabulary_samples (
    client_name text NOT NULL,
    signal text NOT NULL,
    name text NOT NULL,
    kind text DEFAULT 'unknown'::text NOT NULL,
    seen bigint DEFAULT 1 NOT NULL,
    first_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    last_seen_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT telemetry_vocabulary_samples_client_name_check CHECK ((length(client_name) <= 32)),
    CONSTRAINT telemetry_vocabulary_samples_kind_check CHECK ((length(kind) BETWEEN 1 AND 32)),
    CONSTRAINT telemetry_vocabulary_samples_name_check CHECK (((length(name) >= 1) AND (length(name) <= 96))),
    CONSTRAINT telemetry_vocabulary_samples_signal_check CHECK ((signal = ANY (ARRAY['logs'::text, 'metrics'::text, 'traces'::text])))
);

--
-- Name: TABLE telemetry_vocabulary_samples; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.telemetry_vocabulary_samples IS 'Operator diagnostic: record NAMES (never values) each client exported and how the adapter registry classified them, at most 64 per client and signal. Tells us what to map next.';

--
-- Name: token_usage_5min; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.token_usage_5min (
    id bigint NOT NULL,
    bucket_time timestamp with time zone NOT NULL,
    user_id character varying(255) NOT NULL,
    project_id character varying(255) DEFAULT ''::character varying NOT NULL,
    model character varying(255) NOT NULL,
    provider character varying(255) NOT NULL,
    total_prompt_tokens bigint DEFAULT 0 NOT NULL,
    total_completion_tokens bigint DEFAULT 0 NOT NULL,
    total_tokens bigint DEFAULT 0 NOT NULL,
    request_count integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now(),
    updated_at timestamp with time zone DEFAULT now(),
    estimated_cost_usd numeric(24,12) DEFAULT 0 NOT NULL,
    organization_id bigint DEFAULT 0 NOT NULL,
    team_id bigint DEFAULT 0 NOT NULL,
    api_key_id uuid DEFAULT '00000000-0000-0000-0000-000000000000'::uuid NOT NULL
);

--
-- Name: token_usage_5min_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.token_usage_5min_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: token_usage_5min_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.token_usage_5min_id_seq OWNED BY {{SCHEMA}}.token_usage_5min.id;

--
-- Name: token_usage_daily; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.token_usage_daily (
    id bigint NOT NULL,
    usage_date date NOT NULL,
    user_id character varying(255) NOT NULL,
    project_id character varying(255) DEFAULT ''::character varying NOT NULL,
    model character varying(255) NOT NULL,
    provider character varying(255) NOT NULL,
    total_prompt_tokens bigint DEFAULT 0 NOT NULL,
    total_completion_tokens bigint DEFAULT 0 NOT NULL,
    total_tokens bigint DEFAULT 0 NOT NULL,
    request_count integer DEFAULT 0 NOT NULL,
    estimated_cost_usd numeric(24,12),
    created_at timestamp with time zone DEFAULT now(),
    updated_at timestamp with time zone DEFAULT now(),
    organization_id bigint DEFAULT 0 NOT NULL,
    team_id bigint DEFAULT 0 NOT NULL,
    api_key_id uuid DEFAULT '00000000-0000-0000-0000-000000000000'::uuid NOT NULL
);

--
-- Name: token_usage_daily_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.token_usage_daily_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: token_usage_daily_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.token_usage_daily_id_seq OWNED BY {{SCHEMA}}.token_usage_daily.id;

--
-- Name: token_usage_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.token_usage_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: token_usage_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.token_usage_id_seq OWNED BY {{SCHEMA}}.token_usage.id;

--
-- Name: token_usage_default; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.token_usage_default (
    id bigint DEFAULT nextval('{{SCHEMA}}.token_usage_id_seq'::regclass) CONSTRAINT token_usage_id_not_null NOT NULL,
    user_id character varying(255) CONSTRAINT token_usage_user_id_not_null NOT NULL,
    project_id character varying(255),
    conversation_id character varying(255),
    model character varying(255) CONSTRAINT token_usage_model_not_null NOT NULL,
    provider character varying(255) CONSTRAINT token_usage_provider_not_null NOT NULL,
    prompt_tokens integer DEFAULT 0 CONSTRAINT token_usage_prompt_tokens_not_null NOT NULL,
    completion_tokens integer DEFAULT 0 CONSTRAINT token_usage_completion_tokens_not_null NOT NULL,
    total_tokens integer DEFAULT 0 CONSTRAINT token_usage_total_tokens_not_null NOT NULL,
    estimated_cost_usd numeric(24,12),
    request_id character varying(255),
    stream boolean DEFAULT false,
    created_at timestamp with time zone DEFAULT now() CONSTRAINT token_usage_p_created_at_not_null NOT NULL,
    user_agent character varying(512),
    client_name character varying(255),
    source character varying(20) DEFAULT 'proxy'::character varying,
    cache_read_tokens integer DEFAULT 0,
    cache_creation_tokens integer DEFAULT 0,
    routing_target character varying(255),
    organization_id bigint,
    usage_limit_reservation_group_id uuid,
    execution_id uuid,
    api_key_id uuid,
    duration_ms integer,
    time_to_first_token_ms integer,
    status smallint,
    upstream_status smallint,
    error_class character varying(64),
    finish_reason character varying(32),
    team_id bigint,
    settled_at timestamp with time zone,
    credential_source character varying(16),
    pool_credential_id bigint,
    provider_cost_usd numeric(24,12),
    workload_class text,
    usage_reported boolean,
    cost_basis text DEFAULT 'unknown'::text CONSTRAINT token_usage_cost_basis_not_null NOT NULL,
    pricing_version text,
    routing_decision jsonb,
    run_id uuid,
    agent_type text,
    agent_id text,
    agent_revision integer,
    launch_id text,
    client_session_id text,
    upstream_request_id text,
    org_credential_id bigint,
    list_cost_usd numeric(24,12),
    cache_creation_1h_tokens integer DEFAULT 0 CONSTRAINT token_usage_cache_creation_1h_tokens_not_null NOT NULL,
    tags text[]
);

--
-- Name: token_usage_rollup_folds; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.token_usage_rollup_folds (
    id bigint NOT NULL,
    fold_nonce text DEFAULT {{SCHEMA}}.usage_fold_nonce() NOT NULL,
    txid bigint DEFAULT txid_current() NOT NULL,
    rollup_table text NOT NULL,
    bucket_key jsonb NOT NULL,
    movement text NOT NULL,
    user_id character varying(255) NOT NULL,
    d_prompt bigint NOT NULL,
    d_completion bigint NOT NULL,
    d_total bigint NOT NULL,
    d_requests bigint NOT NULL,
    d_cost numeric(24,12) NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT token_usage_rollup_folds_movement_check CHECK ((movement = ANY (ARRAY['GROWTH'::text, 'REMOVAL'::text]))),
    CONSTRAINT token_usage_rollup_folds_rollup_table_check CHECK ((rollup_table = ANY (ARRAY['token_usage_5min'::text, 'token_usage_daily'::text])))
);

--
-- Name: TABLE token_usage_rollup_folds; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.token_usage_rollup_folds IS 'Both halves of every rollup fold performed inside the declared usage-maintenance window, matched at COMMIT so a fold that does not conserve is refused. Append-only: it is also the audit trail of every mutation of the usage aggregates.';

--
-- Name: token_usage_rollup_folds_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.token_usage_rollup_folds_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: token_usage_rollup_folds_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.token_usage_rollup_folds_id_seq OWNED BY {{SCHEMA}}.token_usage_rollup_folds.id;

--
-- Name: usage_event_identities; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.usage_event_identities (
    identity text NOT NULL,
    payload jsonb,
    first_seen_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: usage_journal_entries; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.usage_journal_entries (
    id bigint NOT NULL,
    entry_key uuid NOT NULL,
    payload jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_attempt_at timestamp with time zone DEFAULT now() NOT NULL,
    lease_owner text,
    lease_until timestamp with time zone,
    persisted_at timestamp with time zone,
    last_error text,
    dead_lettered_at timestamp with time zone,
    CONSTRAINT usage_journal_entries_attempts_check CHECK (((attempts >= 0) AND (attempts <= 1000))),
    CONSTRAINT usage_journal_entries_dead_letter_unleased CHECK (((dead_lettered_at IS NULL) OR (lease_owner IS NULL))),
    CONSTRAINT usage_journal_entries_last_error_bound CHECK (((last_error IS NULL) OR (octet_length(last_error) <= 1024))),
    CONSTRAINT usage_journal_entries_lease CHECK ((((lease_owner IS NULL) AND (lease_until IS NULL)) OR ((lease_owner IS NOT NULL) AND (lease_until IS NOT NULL) AND ((length(lease_owner) >= 1) AND (length(lease_owner) <= 100))))),
    CONSTRAINT usage_journal_entries_payload_object CHECK ((jsonb_typeof(payload) = 'object'::text))
)
WITH (fillfactor='80', autovacuum_vacuum_scale_factor='0', autovacuum_vacuum_threshold='5000', autovacuum_analyze_scale_factor='0', autovacuum_analyze_threshold='5000');

--
-- Name: TABLE usage_journal_entries; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.usage_journal_entries IS 'Durable usage intake shared by every core replica: normalized usage events awaiting token_usage persistence and reservation settlement. Never billing evidence or authorization.';

--
-- Name: usage_journal_entries_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE {{SCHEMA}}.usage_journal_entries ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME {{SCHEMA}}.usage_journal_entries_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);

--
-- Name: usage_limit_policies; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.usage_limit_policies (
    id bigint NOT NULL,
    scope_kind character varying(32) NOT NULL,
    scope_id bigint,
    allocation character varying(32) DEFAULT 'shared'::character varying NOT NULL,
    window_seconds integer DEFAULT 18000 NOT NULL,
    limit_usd numeric(12,6),
    limit_requests bigint,
    limit_total_tokens bigint,
    provider character varying(255),
    model character varying(255),
    source character varying(32),
    enabled boolean DEFAULT true NOT NULL,
    enforcement_mode character varying(32) DEFAULT 'observe'::character varying NOT NULL,
    description text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    window_kind character varying(32) DEFAULT 'fixed'::character varying NOT NULL,
    organization_id bigint,
    exclude_org_key boolean DEFAULT false NOT NULL,
    name character varying(120),
    rolling_days integer,
    starts_at timestamp with time zone,
    ends_at timestamp with time zone,
    time_zone character varying(64) DEFAULT 'UTC'::character varying NOT NULL,
    model_ids text[] DEFAULT '{}'::text[] NOT NULL,
    model_patterns text[] DEFAULT '{}'::text[] NOT NULL,
    alert_thresholds smallint[] DEFAULT '{50,80,100}'::smallint[] NOT NULL,
    tag_match text[] DEFAULT '{}'::text[] NOT NULL,
    tag_key character varying(32),
    CONSTRAINT usage_limit_policies_agent_anchor_check CHECK ((((scope_kind)::text <> 'agent'::text) OR ((organization_id IS NOT NULL) AND ((allocation)::text <> 'per_user'::text)))),
    CONSTRAINT usage_limit_policies_alert_thresholds_check CHECK (((cardinality(alert_thresholds) <= 5) AND (0 < ALL (alert_thresholds)) AND (100 >= ALL (alert_thresholds)))),
    CONSTRAINT usage_limit_policies_allocation_check CHECK (((allocation)::text = ANY (ARRAY['shared', 'per_user', 'per_tag']::character varying[]))),
    CONSTRAINT usage_limit_policies_date_range_check CHECK (((((window_kind)::text = 'date_range'::text) = ((starts_at IS NOT NULL) AND (ends_at IS NOT NULL))) AND ((ends_at IS NULL) OR (starts_at < ends_at)))),
    CONSTRAINT usage_limit_policies_enforcement_mode_check CHECK (((enforcement_mode)::text = ANY (ARRAY['observe', 'block']::character varying[]))),
    CONSTRAINT usage_limit_policies_has_limit_check CHECK (((limit_usd IS NOT NULL) OR (limit_requests IS NOT NULL) OR (limit_total_tokens IS NOT NULL))),
    CONSTRAINT usage_limit_policies_limit_requests_check CHECK (((limit_requests IS NULL) OR (limit_requests >= 0))),
    CONSTRAINT usage_limit_policies_limit_total_tokens_check CHECK (((limit_total_tokens IS NULL) OR (limit_total_tokens >= 0))),
    CONSTRAINT usage_limit_policies_limit_usd_check CHECK (((limit_usd IS NULL) OR (limit_usd >= (0)::numeric))),
    CONSTRAINT usage_limit_policies_org_anchor_check CHECK (((organization_id IS NULL) OR ((organization_id > 0) AND ((scope_kind)::text = ANY (ARRAY['user', 'team', 'agent']::character varying[]))))),
    CONSTRAINT usage_limit_policies_rolling_days_check CHECK (((((window_kind)::text = 'rolling'::text) = (rolling_days IS NOT NULL)) AND ((rolling_days IS NULL) OR ((rolling_days >= 1) AND (rolling_days <= 90))))),
    CONSTRAINT usage_limit_policies_scope_id_check CHECK (((((scope_kind)::text = 'platform'::text) AND (scope_id IS NULL)) OR (((scope_kind)::text <> 'platform'::text) AND (scope_id IS NOT NULL)))),
    CONSTRAINT usage_limit_policies_scope_kind_check CHECK (((scope_kind)::text = ANY (ARRAY['platform', 'organization', 'team', 'user', 'agent']::character varying[]))),
    CONSTRAINT usage_limit_policies_tag_key_check CHECK ((((allocation)::text = 'per_tag'::text) = (tag_key IS NOT NULL))),
    CONSTRAINT usage_limit_policies_tag_scope_check CHECK ((((scope_kind)::text = 'agent'::text) OR ((cardinality(tag_match) = 0) AND (tag_key IS NULL) AND ((allocation)::text <> 'per_tag'::text)))),
    CONSTRAINT usage_limit_policies_window_kind_check CHECK (((window_kind)::text = ANY (ARRAY['fixed', 'calendar_month', 'calendar_week', 'calendar_quarter', 'calendar_year', 'rolling', 'date_range']::character varying[]))),
    CONSTRAINT usage_limit_policies_window_seconds_check CHECK ((window_seconds > 0))
);

--
-- Name: usage_limit_policies_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE {{SCHEMA}}.usage_limit_policies ALTER COLUMN id ADD GENERATED BY DEFAULT AS IDENTITY (
    SEQUENCE NAME {{SCHEMA}}.usage_limit_policies_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);

--
-- Name: usage_limit_reservations; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.usage_limit_reservations (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    group_id uuid NOT NULL,
    policy_id bigint NOT NULL,
    window_id bigint NOT NULL,
    status character varying(32) DEFAULT 'reserved'::character varying NOT NULL,
    estimated_requests bigint DEFAULT 0 NOT NULL,
    estimated_total_tokens bigint DEFAULT 0 NOT NULL,
    estimated_cost_usd numeric(24,12) DEFAULT 0 NOT NULL,
    actual_requests bigint DEFAULT 0 NOT NULL,
    actual_total_tokens bigint DEFAULT 0 NOT NULL,
    actual_cost_usd numeric(24,12) DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    finalized_at timestamp with time zone,
    canceled_at timestamp with time zone,
    CONSTRAINT usage_limit_reservations_status_check CHECK (((status)::text = ANY (ARRAY['reserved', 'finalized', 'canceled']::character varying[])))
);

--
-- Name: usage_limit_window_adjustments; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.usage_limit_window_adjustments (
    id bigint NOT NULL,
    policy_id bigint NOT NULL,
    window_id bigint NOT NULL,
    subject_key character varying(255) NOT NULL,
    kind character varying(16) NOT NULL,
    amount_usd numeric(24,12) DEFAULT 0 NOT NULL,
    note character varying(500),
    actor_user_id bigint,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT usage_limit_window_adjustments_amount_usd_check CHECK ((amount_usd >= (0)::numeric)),
    CONSTRAINT usage_limit_window_adjustments_kind_check CHECK (((kind)::text = ANY (ARRAY['extend', 'reset']::character varying[])))
);

--
-- Name: usage_limit_window_adjustments_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.usage_limit_window_adjustments_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: usage_limit_window_adjustments_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.usage_limit_window_adjustments_id_seq OWNED BY {{SCHEMA}}.usage_limit_window_adjustments.id;

--
-- Name: usage_limit_windows; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.usage_limit_windows (
    id bigint NOT NULL,
    policy_id bigint NOT NULL,
    subject_key character varying(255) NOT NULL,
    window_start timestamp with time zone NOT NULL,
    window_end timestamp with time zone NOT NULL,
    used_requests bigint DEFAULT 0 NOT NULL,
    used_total_tokens bigint DEFAULT 0 NOT NULL,
    used_cost_usd numeric(24,12) DEFAULT 0 NOT NULL,
    reserved_requests bigint DEFAULT 0 NOT NULL,
    reserved_total_tokens bigint DEFAULT 0 NOT NULL,
    reserved_cost_usd numeric(24,12) DEFAULT 0 NOT NULL,
    status character varying(32) DEFAULT 'active'::character varying NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    extra_cost_usd numeric(24,12) DEFAULT 0 NOT NULL,
    CONSTRAINT usage_limit_windows_bounds_check CHECK ((window_end > window_start)),
    CONSTRAINT usage_limit_windows_extra_cost_usd_check CHECK ((extra_cost_usd >= (0)::numeric)),
    CONSTRAINT usage_limit_windows_status_check CHECK (((status)::text = ANY (ARRAY['active', 'reset']::character varying[])))
);

--
-- Name: usage_limit_windows_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE {{SCHEMA}}.usage_limit_windows ALTER COLUMN id ADD GENERATED BY DEFAULT AS IDENTITY (
    SEQUENCE NAME {{SCHEMA}}.usage_limit_windows_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);

--
-- Name: usage_outcomes; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.usage_outcomes (
    id bigint NOT NULL,
    organization_id bigint NOT NULL,
    team_id bigint,
    user_id bigint,
    api_key_id uuid,
    kind text NOT NULL,
    source text DEFAULT 'api'::text NOT NULL,
    external_id text,
    repo text,
    ref text,
    title text,
    url text,
    workload_class text,
    metrics jsonb DEFAULT '{}'::jsonb NOT NULL,
    execution_ids uuid[] DEFAULT '{}'::uuid[] NOT NULL,
    window_start timestamp with time zone,
    window_end timestamp with time zone,
    attribution text DEFAULT 'none'::text NOT NULL,
    attributed_cost_usd numeric(24,12) DEFAULT 0 NOT NULL,
    attributed_tokens bigint DEFAULT 0 NOT NULL,
    attributed_requests bigint DEFAULT 0 NOT NULL,
    occurred_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    reporter_ns text NOT NULL,
    revision bigint DEFAULT 1 NOT NULL,
    payload_hash text DEFAULT ''::text NOT NULL,
    attribution_state text DEFAULT 'legacy'::text NOT NULL,
    acceptance_status text DEFAULT 'reported'::text NOT NULL,
    rubric_version text DEFAULT 'report-v1'::text NOT NULL,
    CONSTRAINT usage_outcomes_attributed_nonnegative CHECK (((attributed_cost_usd >= (0)::numeric) AND (attributed_tokens >= 0) AND (attributed_requests >= 0))),
    CONSTRAINT usage_outcomes_attribution_kind CHECK ((attribution = ANY (ARRAY['none'::text, 'executions'::text, 'window'::text, 'runs'::text]))),
    CONSTRAINT usage_outcomes_external_id_len CHECK (((external_id IS NULL) OR ((external_id <> ''::text) AND (length(external_id) <= 256)))),
    CONSTRAINT usage_outcomes_kind_shape CHECK ((kind ~ '^[a-z][a-z0-9_]{0,31}$'::text)),
    CONSTRAINT usage_outcomes_metrics_is_object CHECK ((jsonb_typeof(metrics) = 'object'::text)),
    CONSTRAINT usage_outcomes_source_shape CHECK ((source ~ '^[a-z][a-z0-9_.-]{0,31}$'::text)),
    CONSTRAINT usage_outcomes_text_len CHECK (((length(COALESCE(repo, ''::text)) <= 256) AND (length(COALESCE(ref, ''::text)) <= 256) AND (length(COALESCE(title, ''::text)) <= 512) AND (length(COALESCE(url, ''::text)) <= 1024))),
    CONSTRAINT usage_outcomes_window_ordered CHECK (((window_start IS NULL) OR (window_end IS NULL) OR (window_end >= window_start))),
    CONSTRAINT usage_outcomes_workload_class_shape CHECK (((workload_class IS NULL) OR (workload_class ~ '^[a-z0-9][a-z0-9._:/-]{0,63}$'::text)))
);

--
-- Name: TABLE usage_outcomes; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON TABLE {{SCHEMA}}.usage_outcomes IS 'Business outcomes reported against AI spend (Tokenomics "value" link): what the tokens bought, with the executions or window that produced it and the cost attributed at report time.';

--
-- Name: COLUMN usage_outcomes.metrics; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.usage_outcomes.metrics IS 'Flat JSON object of numbers: loc_added, loc_deleted, files_changed, tests_added, review_comments, quality_score, story_points, … Sums are what analytics reports.';

--
-- Name: COLUMN usage_outcomes.attribution; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON COLUMN {{SCHEMA}}.usage_outcomes.attribution IS 'How attributed_* was computed: executions (sum over execution_ids), window (sum over the reporter''s usage in [window_start, window_end)), none.';

--
-- Name: usage_outcomes_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.usage_outcomes_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: usage_outcomes_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.usage_outcomes_id_seq OWNED BY {{SCHEMA}}.usage_outcomes.id;

--
-- Name: usage_workload_labels; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.usage_workload_labels (
    organization_id bigint NOT NULL,
    usage_date date NOT NULL,
    label text NOT NULL
);

--
-- Name: users; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.users (
    id integer NOT NULL,
    auth_provider character varying(50) DEFAULT 'keycloak'::character varying NOT NULL,
    issuer character varying(255) NOT NULL,
    subject character varying(255) NOT NULL,
    username character varying(150),
    email character varying(320),
    name character varying(255),
    picture character varying(512),
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    deleted_at timestamp with time zone,
    github_username character varying(150),
    last_login_at timestamp with time zone
);

--
-- Name: users_id_seq; Type: SEQUENCE; Schema: {{SCHEMA}}; Owner: -
--

CREATE SEQUENCE {{SCHEMA}}.users_id_seq
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

--
-- Name: users_id_seq; Type: SEQUENCE OWNED BY; Schema: {{SCHEMA}}; Owner: -
--

ALTER SEQUENCE {{SCHEMA}}.users_id_seq OWNED BY {{SCHEMA}}.users.id;

--
-- Name: workload_definitions; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.workload_definitions (
    organization_id bigint NOT NULL,
    name text NOT NULL,
    reporter_ns text NOT NULL,
    owner_id bigint NOT NULL,
    purpose text NOT NULL,
    acceptance text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

--
-- Name: workload_experiments; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.workload_experiments (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    organization_id bigint NOT NULL,
    owner_id bigint NOT NULL,
    external_id text NOT NULL,
    baseline text NOT NULL,
    candidate text NOT NULL,
    basis text NOT NULL,
    slo_ms bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    promoted_at timestamp with time zone,
    promoted_by bigint,
    evidence jsonb,
    included_run_ids uuid[] DEFAULT '{}'::uuid[] NOT NULL,
    CONSTRAINT workload_experiments_slo_ms_check CHECK ((slo_ms > 0))
);

--
-- Name: workload_run_executions; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.workload_run_executions (
    execution_id uuid NOT NULL,
    run_id uuid NOT NULL
);

--
-- Name: workload_runs; Type: TABLE; Schema: {{SCHEMA}}; Owner: -
--

CREATE TABLE {{SCHEMA}}.workload_runs (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    organization_id bigint NOT NULL,
    reporter_ns text NOT NULL,
    user_id bigint NOT NULL,
    api_key_id uuid,
    external_id text NOT NULL,
    workload text NOT NULL,
    acceptance text NOT NULL,
    state text DEFAULT 'running'::text NOT NULL,
    started_at timestamp with time zone DEFAULT now() NOT NULL,
    ended_at timestamp with time zone,
    CONSTRAINT workload_runs_acceptance_check CHECK (((length(acceptance) >= 1) AND (length(acceptance) <= 512))),
    CONSTRAINT workload_runs_external_id_check CHECK (((length(external_id) >= 1) AND (length(external_id) <= 256))),
    CONSTRAINT workload_runs_state_check CHECK ((state = ANY (ARRAY['running'::text, 'completed'::text, 'failed'::text]))),
    CONSTRAINT workload_runs_workload_check CHECK ((workload ~ '^[a-z0-9][a-z0-9._:/-]{0,63}$'::text))
);

--
-- Name: token_usage_default; Type: TABLE ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.token_usage ATTACH PARTITION {{SCHEMA}}.token_usage_default DEFAULT;

--
-- Name: access_policies id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.access_policies ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.access_policies_id_seq'::regclass);

--
-- Name: admin_config id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.admin_config ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.admin_config_id_seq'::regclass);

--
-- Name: auth_sync_outbox id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.auth_sync_outbox ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.auth_sync_outbox_id_seq'::regclass);

--
-- Name: billing_attempt_providers id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_attempt_providers ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.billing_attempt_providers_id_seq'::regclass);

--
-- Name: billing_outbox id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_outbox ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.billing_outbox_id_seq'::regclass);

--
-- Name: billing_settlement_repairs id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_settlement_repairs ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.billing_settlement_repairs_id_seq'::regclass);

--
-- Name: budget_events id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.budget_events ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.budget_events_id_seq'::regclass);

--
-- Name: capture_outbox id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.capture_outbox ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.capture_outbox_id_seq'::regclass);

--
-- Name: claude_pool_credentials id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.claude_pool_credentials ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.claude_pool_credentials_id_seq'::regclass);

--
-- Name: client_prompt_captures id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_prompt_captures ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.client_prompt_captures_id_seq'::regclass);

--
-- Name: domain_mappings id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.domain_mappings ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.domain_mappings_id_seq'::regclass);

--
-- Name: guardrail_events id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.guardrail_events ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.guardrail_events_id_seq'::regclass);

--
-- Name: guardrail_policies id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.guardrail_policies ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.guardrail_policies_id_seq'::regclass);

--
-- Name: insights_day_digests id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.insights_day_digests ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.insights_day_digests_id_seq'::regclass);

--
-- Name: insights_digests id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.insights_digests ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.pulse_digests_id_seq'::regclass);

--
-- Name: login_events id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.login_events ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.login_events_id_seq'::regclass);

--
-- Name: mcp_access_history id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.mcp_access_history ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.mcp_access_history_id_seq'::regclass);

--
-- Name: model_aliases id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_aliases ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.model_aliases_id_seq'::regclass);

--
-- Name: model_catalogs id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_catalogs ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.model_catalogs_id_seq'::regclass);

--
-- Name: model_router_policies id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_router_policies ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.model_router_policies_id_seq'::regclass);

--
-- Name: model_sell_prices id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_sell_prices ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.model_sell_prices_id_seq'::regclass);

--
-- Name: notification_deliveries id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.notification_deliveries ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.notification_deliveries_id_seq'::regclass);

--
-- Name: notification_outbox id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.notification_outbox ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.notification_outbox_id_seq'::regclass);

--
-- Name: offering_costs id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.offering_costs ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.offering_costs_id_seq'::regclass);

--
-- Name: org_credential_events id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_credential_events ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.org_credential_events_id_seq'::regclass);

--
-- Name: org_credential_models id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_credential_models ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.org_credential_models_id_seq'::regclass);

--
-- Name: org_model_prices id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_model_prices ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.org_model_prices_id_seq'::regclass);

--
-- Name: org_provider_credentials id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_provider_credentials ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.org_provider_credentials_id_seq'::regclass);

--
-- Name: organization_domains id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organization_domains ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.organization_domains_id_seq'::regclass);

--
-- Name: organization_members id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organization_members ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.organization_members_id_seq'::regclass);

--
-- Name: organizations id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organizations ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.organizations_id_seq'::regclass);

--
-- Name: pool_contributions_legacy_2026_09 id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.pool_contributions_legacy_2026_09 ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.pool_contributions_id_seq'::regclass);

--
-- Name: provider_discovered_models id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.provider_discovered_models ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.provider_discovered_models_id_seq'::regclass);

--
-- Name: provider_models id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.provider_models ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.provider_models_id_seq'::regclass);

--
-- Name: providers id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.providers ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.providers_id_seq'::regclass);

--
-- Name: request_archives id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.request_archives ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.request_archives_id_seq'::regclass);

--
-- Name: team_kinds id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.team_kinds ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.team_kinds_id_seq'::regclass);

--
-- Name: team_members id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.team_members ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.team_members_id_seq'::regclass);

--
-- Name: teams id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.teams ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.teams_id_seq'::regclass);

--
-- Name: token_usage id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.token_usage ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.token_usage_id_seq'::regclass);

--
-- Name: token_usage_5min id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.token_usage_5min ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.token_usage_5min_id_seq'::regclass);

--
-- Name: token_usage_daily id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.token_usage_daily ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.token_usage_daily_id_seq'::regclass);

--
-- Name: token_usage_rollup_folds id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.token_usage_rollup_folds ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.token_usage_rollup_folds_id_seq'::regclass);

--
-- Name: usage_limit_window_adjustments id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_limit_window_adjustments ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.usage_limit_window_adjustments_id_seq'::regclass);

--
-- Name: usage_outcomes id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_outcomes ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.usage_outcomes_id_seq'::regclass);

--
-- Name: users id; Type: DEFAULT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.users ALTER COLUMN id SET DEFAULT nextval('{{SCHEMA}}.users_id_seq'::regclass);

--
-- Name: access_policies access_policies_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.access_policies
    ADD CONSTRAINT access_policies_pkey PRIMARY KEY (id);

--
-- Name: access_policies access_policies_public_id_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.access_policies
    ADD CONSTRAINT access_policies_public_id_key UNIQUE (public_id);

--
-- Name: admin_config admin_config_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.admin_config
    ADD CONSTRAINT admin_config_pkey PRIMARY KEY (id);

--
-- Name: api_keys api_keys_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.api_keys
    ADD CONSTRAINT api_keys_pkey PRIMARY KEY (id);

--
-- Name: audit_logs audit_logs_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.audit_logs
    ADD CONSTRAINT audit_logs_pkey PRIMARY KEY (id);

--
-- Name: auth_sync_outbox auth_sync_outbox_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.auth_sync_outbox
    ADD CONSTRAINT auth_sync_outbox_pkey PRIMARY KEY (id);

--
-- Name: billing_attempt_providers billing_attempt_providers_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_attempt_providers
    ADD CONSTRAINT billing_attempt_providers_pkey PRIMARY KEY (id);

--
-- Name: billing_attempt_transitions billing_attempt_transitions_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_attempt_transitions
    ADD CONSTRAINT billing_attempt_transitions_pkey PRIMARY KEY (from_state, to_state);

--
-- Name: billing_attempts billing_attempts_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_attempts
    ADD CONSTRAINT billing_attempts_pkey PRIMARY KEY (execution_id);

--
-- Name: billing_breaker_work billing_breaker_work_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_breaker_work
    ADD CONSTRAINT billing_breaker_work_pkey PRIMARY KEY (execution_id, child_seq);

--
-- Name: billing_charge_outbox billing_charge_outbox_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_charge_outbox
    ADD CONSTRAINT billing_charge_outbox_pkey PRIMARY KEY (execution_id);

--
-- Name: billing_outbox billing_outbox_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_outbox
    ADD CONSTRAINT billing_outbox_pkey PRIMARY KEY (id);

--
-- Name: billing_overage_breakers billing_overage_breakers_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_overage_breakers
    ADD CONSTRAINT billing_overage_breakers_pkey PRIMARY KEY (route_producer, provider_key, pricing_version);

--
-- Name: billing_reconcile_watermark billing_reconcile_watermark_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_reconcile_watermark
    ADD CONSTRAINT billing_reconcile_watermark_pkey PRIMARY KEY (id);

--
-- Name: billing_settlement_evidence billing_settlement_evidence_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_settlement_evidence
    ADD CONSTRAINT billing_settlement_evidence_pkey PRIMARY KEY (execution_id);

--
-- Name: billing_settlement_repairs billing_settlement_repairs_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_settlement_repairs
    ADD CONSTRAINT billing_settlement_repairs_pkey PRIMARY KEY (id);

--
-- Name: billing_settlement_resolutions billing_settlement_resolutions_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_settlement_resolutions
    ADD CONSTRAINT billing_settlement_resolutions_pkey PRIMARY KEY (execution_id);

--
-- Name: billing_shadow_observations billing_shadow_observations_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_shadow_observations
    ADD CONSTRAINT billing_shadow_observations_pkey PRIMARY KEY (execution_id);

--
-- Name: billing_subject_versions billing_subject_versions_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_subject_versions
    ADD CONSTRAINT billing_subject_versions_pkey PRIMARY KEY (billing_subject_id);

--
-- Name: budget_events budget_events_once; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.budget_events
    ADD CONSTRAINT budget_events_once UNIQUE (policy_id, subject_key, period_start, kind, threshold);

--
-- Name: budget_events budget_events_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.budget_events
    ADD CONSTRAINT budget_events_pkey PRIMARY KEY (id);

--
-- Name: capture_blocks capture_blocks_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.capture_blocks
    ADD CONSTRAINT capture_blocks_pkey PRIMARY KEY (organization_id, storage_provider, sha256);

--
-- Name: capture_exports capture_exports_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.capture_exports
    ADD CONSTRAINT capture_exports_pkey PRIMARY KEY (id);

--
-- Name: capture_outbox capture_outbox_execution_id_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.capture_outbox
    ADD CONSTRAINT capture_outbox_execution_id_key UNIQUE (execution_id);

--
-- Name: capture_outbox capture_outbox_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.capture_outbox
    ADD CONSTRAINT capture_outbox_pkey PRIMARY KEY (id);

--
-- Name: capture_records capture_records_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.capture_records
    ADD CONSTRAINT capture_records_pkey PRIMARY KEY (execution_id);

--
-- Name: capture_sessions capture_sessions_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.capture_sessions
    ADD CONSTRAINT capture_sessions_pkey PRIMARY KEY (organization_id, session_key);

--
-- Name: claude_pool_credentials claude_pool_credentials_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.claude_pool_credentials
    ADD CONSTRAINT claude_pool_credentials_pkey PRIMARY KEY (id);

--
-- Name: claude_pool_org_settings claude_pool_org_settings_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.claude_pool_org_settings
    ADD CONSTRAINT claude_pool_org_settings_pkey PRIMARY KEY (organization_id);

--
-- Name: client_prompt_captures client_prompt_captures_event_id_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_prompt_captures
    ADD CONSTRAINT client_prompt_captures_event_id_key UNIQUE (event_id);

--
-- Name: client_prompt_captures client_prompt_captures_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_prompt_captures
    ADD CONSTRAINT client_prompt_captures_pkey PRIMARY KEY (id);

--
-- Name: client_session_summaries client_session_summaries_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_session_summaries
    ADD CONSTRAINT client_session_summaries_pkey PRIMARY KEY (session_row_id);

--
-- Name: client_sessions client_sessions_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_sessions
    ADD CONSTRAINT client_sessions_pkey PRIMARY KEY (id);

--
-- Name: client_telemetry_events client_telemetry_events_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_telemetry_events
    ADD CONSTRAINT client_telemetry_events_pkey PRIMARY KEY (id);

--
-- Name: client_telemetry_events client_telemetry_refs_shape; Type: CHECK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE {{SCHEMA}}.client_telemetry_events
    ADD CONSTRAINT client_telemetry_refs_shape CHECK (((length(kind) BETWEEN 1 AND 32) AND ((launch_id IS NULL) OR ((length(launch_id) >= 1) AND (length(launch_id) <= 64))) AND ((prompt_id IS NULL) OR ((length(prompt_id) >= 1) AND (length(prompt_id) <= 128))) AND ((request_ref IS NULL) OR ((length(request_ref) >= 1) AND (length(request_ref) <= 128))))) NOT VALID;

--
-- Name: client_telemetry_events client_telemetry_session_id_shape; Type: CHECK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE {{SCHEMA}}.client_telemetry_events
    ADD CONSTRAINT client_telemetry_session_id_shape CHECK (((session_id IS NULL) OR ((length(session_id) >= 1) AND (length(session_id) <= 64)))) NOT VALID;

--
-- Name: delegation_revocations delegation_revocations_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.delegation_revocations
    ADD CONSTRAINT delegation_revocations_pkey PRIMARY KEY (jti);

--
-- Name: domain_mappings domain_mappings_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.domain_mappings
    ADD CONSTRAINT domain_mappings_pkey PRIMARY KEY (id);

--
-- Name: environment_reports environment_reports_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.environment_reports
    ADD CONSTRAINT environment_reports_pkey PRIMARY KEY (environment, service, pod);

--
-- Name: feature_flags feature_flags_key_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.feature_flags
    ADD CONSTRAINT feature_flags_key_key UNIQUE (key);

--
-- Name: feature_flags feature_flags_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.feature_flags
    ADD CONSTRAINT feature_flags_pkey PRIMARY KEY (id);

--
-- Name: github_deliveries github_deliveries_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.github_deliveries
    ADD CONSTRAINT github_deliveries_pkey PRIMARY KEY (delivery_id);

--
-- Name: github_evidence_queue github_evidence_queue_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.github_evidence_queue
    ADD CONSTRAINT github_evidence_queue_pkey PRIMARY KEY (installation_id, repository, pr_number);

--
-- Name: github_installations github_installations_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.github_installations
    ADD CONSTRAINT github_installations_pkey PRIMARY KEY (id);

--
-- Name: github_pr_evidence github_pr_evidence_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.github_pr_evidence
    ADD CONSTRAINT github_pr_evidence_pkey PRIMARY KEY (installation_id, repository, pr_number);

--
-- Name: github_reverts github_reverts_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.github_reverts
    ADD CONSTRAINT github_reverts_pkey PRIMARY KEY (installation_id, repository, merge_sha);

--
-- Name: guardrail_events guardrail_events_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.guardrail_events
    ADD CONSTRAINT guardrail_events_pkey PRIMARY KEY (id);

--
-- Name: guardrail_key_bindings guardrail_key_bindings_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.guardrail_key_bindings
    ADD CONSTRAINT guardrail_key_bindings_pkey PRIMARY KEY (organization_id, api_key_id);

--
-- Name: guardrail_platform_settings guardrail_platform_settings_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.guardrail_platform_settings
    ADD CONSTRAINT guardrail_platform_settings_pkey PRIMARY KEY (id);

--
-- Name: guardrail_policies guardrail_policies_organization_id_name_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.guardrail_policies
    ADD CONSTRAINT guardrail_policies_organization_id_name_key UNIQUE (organization_id, name);

--
-- Name: guardrail_policies guardrail_policies_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.guardrail_policies
    ADD CONSTRAINT guardrail_policies_pkey PRIMARY KEY (id);

--
-- Name: guardrail_policies guardrail_policies_public_id_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.guardrail_policies
    ADD CONSTRAINT guardrail_policies_public_id_key UNIQUE (public_id);

--
-- Name: guardrail_policy_versions guardrail_policy_versions_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.guardrail_policy_versions
    ADD CONSTRAINT guardrail_policy_versions_pkey PRIMARY KEY (policy_id, version);

--
-- Name: inference_capacity_cooldowns inference_capacity_cooldowns_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.inference_capacity_cooldowns
    ADD CONSTRAINT inference_capacity_cooldowns_pkey PRIMARY KEY (scope_key);

--
-- Name: inference_capacity_leases inference_capacity_leases_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.inference_capacity_leases
    ADD CONSTRAINT inference_capacity_leases_pkey PRIMARY KEY (lease_id, scope_key);

--
-- Name: inference_capacity_windows inference_capacity_windows_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.inference_capacity_windows
    ADD CONSTRAINT inference_capacity_windows_pkey PRIMARY KEY (scope_key, window_start);

--
-- Name: insights_day_digests insights_day_digests_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.insights_day_digests
    ADD CONSTRAINT insights_day_digests_pkey PRIMARY KEY (id);

--
-- Name: insights_day_digests insights_day_digests_scope; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.insights_day_digests
    ADD CONSTRAINT insights_day_digests_scope UNIQUE (organization_id, scope_kind, scope_id, tz_offset_minutes, day);

--
-- Name: insights_digests insights_digests_scope; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.insights_digests
    ADD CONSTRAINT insights_digests_scope UNIQUE (organization_id, scope_kind, scope_id, tz_offset_minutes, period_start, period_end);

--
-- Name: insights_link_cursor insights_link_cursor_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.insights_link_cursor
    ADD CONSTRAINT insights_link_cursor_pkey PRIMARY KEY (id);

--
-- Name: insights_summary_claims insights_summary_claims_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.insights_summary_claims
    ADD CONSTRAINT insights_summary_claims_pkey PRIMARY KEY (session_row_id);

--
-- Name: invite_requests invite_requests_invite_token_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.invite_requests
    ADD CONSTRAINT invite_requests_invite_token_key UNIQUE (invite_token);

--
-- Name: invite_requests invite_requests_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.invite_requests
    ADD CONSTRAINT invite_requests_pkey PRIMARY KEY (id);

--
-- Name: login_events login_events_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.login_events
    ADD CONSTRAINT login_events_pkey PRIMARY KEY (id);

--
-- Name: mcp_access_history mcp_access_history_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.mcp_access_history
    ADD CONSTRAINT mcp_access_history_pkey PRIMARY KEY (id);

--
-- Name: media_objects media_objects_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.media_objects
    ADD CONSTRAINT media_objects_pkey PRIMARY KEY (id);

--
-- Name: model_aliases model_aliases_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_aliases
    ADD CONSTRAINT model_aliases_pkey PRIMARY KEY (id);

--
-- Name: model_catalogs model_catalogs_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_catalogs
    ADD CONSTRAINT model_catalogs_pkey PRIMARY KEY (id);

--
-- Name: model_catalogs model_catalogs_public_id_unique; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_catalogs
    ADD CONSTRAINT model_catalogs_public_id_unique UNIQUE (public_id);

--
-- Name: model_router_policies model_router_policies_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_router_policies
    ADD CONSTRAINT model_router_policies_pkey PRIMARY KEY (id);

--
-- Name: model_sell_prices model_sell_prices_interval_check; Type: CHECK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE {{SCHEMA}}.model_sell_prices
    ADD CONSTRAINT model_sell_prices_interval_check CHECK (((superseded_at IS NULL) OR (superseded_at >= effective_from))) NOT VALID;

--
-- Name: model_sell_prices model_sell_prices_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_sell_prices
    ADD CONSTRAINT model_sell_prices_pkey PRIMARY KEY (id);

--
-- Name: notification_deliveries notification_deliveries_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.notification_deliveries
    ADD CONSTRAINT notification_deliveries_pkey PRIMARY KEY (id);

--
-- Name: notification_outbox notification_outbox_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.notification_outbox
    ADD CONSTRAINT notification_outbox_pkey PRIMARY KEY (id);

--
-- Name: notification_webhooks notification_webhooks_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.notification_webhooks
    ADD CONSTRAINT notification_webhooks_pkey PRIMARY KEY (organization_id);

--
-- Name: offering_costs offering_costs_interval_check; Type: CHECK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE {{SCHEMA}}.offering_costs
    ADD CONSTRAINT offering_costs_interval_check CHECK (((superseded_at IS NULL) OR (superseded_at >= effective_from))) NOT VALID;

--
-- Name: offering_costs offering_costs_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.offering_costs
    ADD CONSTRAINT offering_costs_pkey PRIMARY KEY (id);

--
-- Name: org_byok_settings org_byok_settings_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_byok_settings
    ADD CONSTRAINT org_byok_settings_pkey PRIMARY KEY (organization_id);

--
-- Name: org_capture_destinations org_capture_destinations_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_capture_destinations
    ADD CONSTRAINT org_capture_destinations_pkey PRIMARY KEY (organization_id);

--
-- Name: org_capture_settings org_capture_settings_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_capture_settings
    ADD CONSTRAINT org_capture_settings_pkey PRIMARY KEY (organization_id);

--
-- Name: org_credential_events org_credential_events_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_credential_events
    ADD CONSTRAINT org_credential_events_pkey PRIMARY KEY (id);

--
-- Name: org_credential_models org_credential_models_credential_id_model_public_id_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_credential_models
    ADD CONSTRAINT org_credential_models_credential_id_model_public_id_key UNIQUE (credential_id, model_public_id);

--
-- Name: org_credential_models org_credential_models_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_credential_models
    ADD CONSTRAINT org_credential_models_pkey PRIMARY KEY (id);

--
-- Name: org_guardrail_settings org_guardrail_settings_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_guardrail_settings
    ADD CONSTRAINT org_guardrail_settings_pkey PRIMARY KEY (organization_id);

--
-- Name: org_model_prices org_model_prices_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_model_prices
    ADD CONSTRAINT org_model_prices_pkey PRIMARY KEY (id);

--
-- Name: org_provider_credentials org_provider_credentials_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_provider_credentials
    ADD CONSTRAINT org_provider_credentials_pkey PRIMARY KEY (id);

--
-- Name: org_provider_credentials org_provider_credentials_public_id_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_provider_credentials
    ADD CONSTRAINT org_provider_credentials_public_id_key UNIQUE (public_id);

--
-- Name: org_usage_report_settings org_usage_report_settings_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_usage_report_settings
    ADD CONSTRAINT org_usage_report_settings_pkey PRIMARY KEY (organization_id);

--
-- Name: org_usage_reports org_usage_reports_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_usage_reports
    ADD CONSTRAINT org_usage_reports_pkey PRIMARY KEY (id);

--
-- Name: organization_domains organization_domains_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organization_domains
    ADD CONSTRAINT organization_domains_pkey PRIMARY KEY (id);

--
-- Name: organization_members organization_members_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organization_members
    ADD CONSTRAINT organization_members_pkey PRIMARY KEY (id);

--
-- Name: organization_members organization_members_public_id_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organization_members
    ADD CONSTRAINT organization_members_public_id_key UNIQUE (public_id);

--
-- Name: organizations organizations_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organizations
    ADD CONSTRAINT organizations_pkey PRIMARY KEY (id);

--
-- Name: organizations organizations_public_id_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organizations
    ADD CONSTRAINT organizations_public_id_key UNIQUE (public_id);

--
-- Name: organizations organizations_slug_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organizations
    ADD CONSTRAINT organizations_slug_key UNIQUE (slug);

--
-- Name: outcome_execution_allocations outcome_execution_allocations_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.outcome_execution_allocations
    ADD CONSTRAINT outcome_execution_allocations_pkey PRIMARY KEY (execution_id);

--
-- Name: outcome_projection_queue outcome_projection_queue_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.outcome_projection_queue
    ADD CONSTRAINT outcome_projection_queue_pkey PRIMARY KEY (outcome_id);

--
-- Name: outcome_reporters outcome_reporters_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.outcome_reporters
    ADD CONSTRAINT outcome_reporters_pkey PRIMARY KEY (organization_id, namespace);

--
-- Name: outcome_revisions outcome_revisions_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.outcome_revisions
    ADD CONSTRAINT outcome_revisions_pkey PRIMARY KEY (outcome_id, revision);

--
-- Name: outcome_run_allocations outcome_run_allocations_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.outcome_run_allocations
    ADD CONSTRAINT outcome_run_allocations_pkey PRIMARY KEY (run_id);

--
-- Name: pool_contributions_legacy_2026_09 pool_contributions_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.pool_contributions_legacy_2026_09
    ADD CONSTRAINT pool_contributions_pkey PRIMARY KEY (id);

--
-- Name: provider_discovered_models provider_discovered_models_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.provider_discovered_models
    ADD CONSTRAINT provider_discovered_models_pkey PRIMARY KEY (id);

--
-- Name: provider_discovered_models provider_discovered_models_provider_id_upstream_model_id_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.provider_discovered_models
    ADD CONSTRAINT provider_discovered_models_provider_id_upstream_model_id_key UNIQUE (provider_id, upstream_model_id);

--
-- Name: provider_models provider_models_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.provider_models
    ADD CONSTRAINT provider_models_pkey PRIMARY KEY (id);

--
-- Name: providers providers_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.providers
    ADD CONSTRAINT providers_pkey PRIMARY KEY (id);

--
-- Name: insights_digests pulse_digests_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.insights_digests
    ADD CONSTRAINT pulse_digests_pkey PRIMARY KEY (id);

--
-- Name: refresh_tokens refresh_tokens_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.refresh_tokens
    ADD CONSTRAINT refresh_tokens_pkey PRIMARY KEY (id);

--
-- Name: refresh_tokens refresh_tokens_token_hash_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.refresh_tokens
    ADD CONSTRAINT refresh_tokens_token_hash_key UNIQUE (token_hash);

--
-- Name: request_archives request_archives_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.request_archives
    ADD CONSTRAINT request_archives_pkey PRIMARY KEY (id);

--
-- Name: request_prompt_captures request_prompt_captures_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.request_prompt_captures
    ADD CONSTRAINT request_prompt_captures_pkey PRIMARY KEY (event_id);

--
-- Name: response_routes response_routes_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.response_routes
    ADD CONSTRAINT response_routes_pkey PRIMARY KEY (response_id, user_id);

--
-- Name: session_usage_links session_usage_links_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.session_usage_links
    ADD CONSTRAINT session_usage_links_pkey PRIMARY KEY (token_usage_id);

--
-- Name: team_kinds team_kinds_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.team_kinds
    ADD CONSTRAINT team_kinds_pkey PRIMARY KEY (id);

--
-- Name: team_members team_members_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.team_members
    ADD CONSTRAINT team_members_pkey PRIMARY KEY (id);

--
-- Name: team_members team_members_public_id_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.team_members
    ADD CONSTRAINT team_members_public_id_key UNIQUE (public_id);

--
-- Name: teams teams_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.teams
    ADD CONSTRAINT teams_pkey PRIMARY KEY (id);

--
-- Name: teams teams_public_id_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.teams
    ADD CONSTRAINT teams_public_id_key UNIQUE (public_id);

--
-- Name: telemetry_vocabulary_samples telemetry_vocabulary_samples_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.telemetry_vocabulary_samples
    ADD CONSTRAINT telemetry_vocabulary_samples_pkey PRIMARY KEY (client_name, signal, name);

--
-- Name: token_usage_5min token_usage_5min_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.token_usage_5min
    ADD CONSTRAINT token_usage_5min_pkey PRIMARY KEY (id);

--
-- Name: token_usage_daily token_usage_daily_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.token_usage_daily
    ADD CONSTRAINT token_usage_daily_pkey PRIMARY KEY (id);

--
-- Name: token_usage token_usage_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.token_usage
    ADD CONSTRAINT token_usage_pkey PRIMARY KEY (id, created_at);

--
-- Name: token_usage_default token_usage_default_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.token_usage_default
    ADD CONSTRAINT token_usage_default_pkey PRIMARY KEY (id, created_at);

--
-- Name: token_usage_rollup_folds token_usage_rollup_folds_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.token_usage_rollup_folds
    ADD CONSTRAINT token_usage_rollup_folds_pkey PRIMARY KEY (id);

--
-- Name: billing_attempt_providers uq_billing_attempt_providers_seq; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_attempt_providers
    ADD CONSTRAINT uq_billing_attempt_providers_seq UNIQUE (execution_id, child_seq);

--
-- Name: billing_outbox uq_billing_outbox_event_id; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_outbox
    ADD CONSTRAINT uq_billing_outbox_event_id UNIQUE (event_id);

--
-- Name: billing_outbox uq_billing_outbox_subject_version; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_outbox
    ADD CONSTRAINT uq_billing_outbox_subject_version UNIQUE (billing_subject_id, subject_version);

--
-- Name: domain_mappings uq_domain_mappings_source; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.domain_mappings
    ADD CONSTRAINT uq_domain_mappings_source UNIQUE (source_domain);

--
-- Name: model_aliases uq_model_aliases_alias; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_aliases
    ADD CONSTRAINT uq_model_aliases_alias UNIQUE (alias);

--
-- Name: model_aliases uq_model_aliases_model_public_id; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_aliases
    ADD CONSTRAINT uq_model_aliases_model_public_id UNIQUE (model_public_id);

--
-- Name: organization_members uq_organization_members_org_user; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organization_members
    ADD CONSTRAINT uq_organization_members_org_user UNIQUE (organization_id, user_id);

--
-- Name: usage_event_identities usage_event_identities_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_event_identities
    ADD CONSTRAINT usage_event_identities_pkey PRIMARY KEY (identity);

--
-- Name: usage_journal_entries usage_journal_entries_entry_key_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_journal_entries
    ADD CONSTRAINT usage_journal_entries_entry_key_key UNIQUE (entry_key);

--
-- Name: usage_journal_entries usage_journal_entries_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_journal_entries
    ADD CONSTRAINT usage_journal_entries_pkey PRIMARY KEY (id);

--
-- Name: usage_limit_policies usage_limit_policies_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_limit_policies
    ADD CONSTRAINT usage_limit_policies_pkey PRIMARY KEY (id);

--
-- Name: usage_limit_reservations usage_limit_reservations_group_window_unique; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_limit_reservations
    ADD CONSTRAINT usage_limit_reservations_group_window_unique UNIQUE (group_id, window_id);

--
-- Name: usage_limit_reservations usage_limit_reservations_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_limit_reservations
    ADD CONSTRAINT usage_limit_reservations_pkey PRIMARY KEY (id);

--
-- Name: usage_limit_window_adjustments usage_limit_window_adjustments_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_limit_window_adjustments
    ADD CONSTRAINT usage_limit_window_adjustments_pkey PRIMARY KEY (id);

--
-- Name: usage_limit_windows usage_limit_windows_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_limit_windows
    ADD CONSTRAINT usage_limit_windows_pkey PRIMARY KEY (id);

--
-- Name: usage_outcomes usage_outcomes_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_outcomes
    ADD CONSTRAINT usage_outcomes_pkey PRIMARY KEY (id);

--
-- Name: usage_workload_labels usage_workload_labels_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_workload_labels
    ADD CONSTRAINT usage_workload_labels_pkey PRIMARY KEY (organization_id, usage_date, label);

--
-- Name: users users_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.users
    ADD CONSTRAINT users_pkey PRIMARY KEY (id);

--
-- Name: admin_config ux_admin_config_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.admin_config
    ADD CONSTRAINT ux_admin_config_key UNIQUE (config_key);

--
-- Name: provider_models ux_provider_model_public_id; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.provider_models
    ADD CONSTRAINT ux_provider_model_public_id UNIQUE (provider_id, model_public_id);

--
-- Name: users ux_users_issuer_subject; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.users
    ADD CONSTRAINT ux_users_issuer_subject UNIQUE (issuer, subject);

--
-- Name: workload_definitions workload_definitions_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.workload_definitions
    ADD CONSTRAINT workload_definitions_pkey PRIMARY KEY (organization_id, name, reporter_ns);

--
-- Name: workload_experiments workload_experiments_organization_id_owner_id_external_id_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.workload_experiments
    ADD CONSTRAINT workload_experiments_organization_id_owner_id_external_id_key UNIQUE (organization_id, owner_id, external_id);

--
-- Name: workload_experiments workload_experiments_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.workload_experiments
    ADD CONSTRAINT workload_experiments_pkey PRIMARY KEY (id);

--
-- Name: workload_run_executions workload_run_executions_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.workload_run_executions
    ADD CONSTRAINT workload_run_executions_pkey PRIMARY KEY (execution_id);

--
-- Name: workload_runs workload_runs_organization_id_reporter_ns_external_id_key; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.workload_runs
    ADD CONSTRAINT workload_runs_organization_id_reporter_ns_external_id_key UNIQUE (organization_id, reporter_ns, external_id);

--
-- Name: workload_runs workload_runs_pkey; Type: CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.workload_runs
    ADD CONSTRAINT workload_runs_pkey PRIMARY KEY (id);

--
-- Name: capture_blocks_last_seen; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_blocks_last_seen ON {{SCHEMA}}.capture_blocks USING btree (last_seen);

--
-- Name: capture_exports_org; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_exports_org ON {{SCHEMA}}.capture_exports USING btree (organization_id, created_at DESC);

--
-- Name: capture_exports_queued; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_exports_queued ON {{SCHEMA}}.capture_exports USING btree (created_at) WHERE (state = ANY (ARRAY['queued'::text, 'running'::text]));

--
-- Name: capture_outbox_dead; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_outbox_dead ON {{SCHEMA}}.capture_outbox USING btree (organization_id) WHERE (dead_lettered_at IS NOT NULL);

--
-- Name: capture_outbox_due; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_outbox_due ON {{SCHEMA}}.capture_outbox USING btree (next_attempt_at) WHERE (dead_lettered_at IS NULL);

--
-- Name: capture_records_expiry; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_records_expiry ON {{SCHEMA}}.capture_records USING btree (expires_at);

--
-- Name: capture_records_org_model; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_records_org_model ON {{SCHEMA}}.capture_records USING btree (organization_id, model_requested);

--
-- Name: capture_records_org_session; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_records_org_session ON {{SCHEMA}}.capture_records USING btree (organization_id, client_session_id);

--
-- Name: capture_records_org_session_key; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_records_org_session_key ON {{SCHEMA}}.capture_records USING btree (organization_id, session_key, created_at);

--
-- Name: capture_records_org_status; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_records_org_status ON {{SCHEMA}}.capture_records USING btree (organization_id, status);

--
-- Name: capture_records_org_time; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_records_org_time ON {{SCHEMA}}.capture_records USING btree (organization_id, created_at DESC);

--
-- Name: capture_records_org_user_time; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_records_org_user_time ON {{SCHEMA}}.capture_records USING btree (organization_id, user_id, created_at DESC);

--
-- Name: capture_records_preview; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_records_preview ON {{SCHEMA}}.capture_records USING gin (preview);

--
-- Name: capture_records_tags; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_records_tags ON {{SCHEMA}}.capture_records USING gin (tags);

--
-- Name: capture_sessions_manifest_due; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_sessions_manifest_due ON {{SCHEMA}}.capture_sessions USING btree (updated_at) WHERE ((manifest_at IS NULL) OR (manifest_at < updated_at));

--
-- Name: capture_sessions_org_last; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_sessions_org_last ON {{SCHEMA}}.capture_sessions USING btree (organization_id, last_at DESC);

--
-- Name: capture_sessions_tags; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX capture_sessions_tags ON {{SCHEMA}}.capture_sessions USING gin (tags);

--
-- Name: client_prompt_captures_created; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_prompt_captures_created ON {{SCHEMA}}.client_prompt_captures USING btree (created_at);

--
-- Name: client_prompt_captures_session_time; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_prompt_captures_session_time ON {{SCHEMA}}.client_prompt_captures USING btree (session_row_id, occurred_at);

--
-- Name: client_session_summaries_org_user; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_session_summaries_org_user ON {{SCHEMA}}.client_session_summaries USING btree (organization_id, user_id, generated_at DESC);

--
-- Name: client_sessions_org_seen; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_sessions_org_seen ON {{SCHEMA}}.client_sessions USING btree (organization_id, last_seen_at DESC);

--
-- Name: client_sessions_org_started; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_sessions_org_started ON {{SCHEMA}}.client_sessions USING btree (organization_id, started_at);

--
-- Name: client_sessions_team_seen; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_sessions_team_seen ON {{SCHEMA}}.client_sessions USING btree (team_id, last_seen_at DESC) WHERE (team_id IS NOT NULL);

--
-- Name: client_sessions_user_key_started; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_sessions_user_key_started ON {{SCHEMA}}.client_sessions USING btree (user_id, api_key_id, started_at) WHERE (api_key_id IS NOT NULL);

--
-- Name: client_sessions_user_launch; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_sessions_user_launch ON {{SCHEMA}}.client_sessions USING btree (user_id, launch_id) WHERE (launch_id IS NOT NULL);

--
-- Name: client_sessions_user_seen; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_sessions_user_seen ON {{SCHEMA}}.client_sessions USING btree (user_id, last_seen_at DESC);

--
-- Name: client_telemetry_expiry; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_telemetry_expiry ON {{SCHEMA}}.client_telemetry_events USING btree (occurred_at);

--
-- Name: client_telemetry_org_time; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_telemetry_org_time ON {{SCHEMA}}.client_telemetry_events USING btree (organization_id, occurred_at DESC);

--
-- Name: client_telemetry_request_ref; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_telemetry_request_ref ON {{SCHEMA}}.client_telemetry_events USING btree (user_id, request_ref) WHERE (request_ref IS NOT NULL);

--
-- Name: client_telemetry_session_time; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_telemetry_session_time ON {{SCHEMA}}.client_telemetry_events USING btree (user_id, session_id, occurred_at) WHERE (session_id IS NOT NULL);

--
-- Name: client_telemetry_user_time; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX client_telemetry_user_time ON {{SCHEMA}}.client_telemetry_events USING btree (user_id, occurred_at DESC);

--
-- Name: environment_reports_observed_at_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX environment_reports_observed_at_idx ON {{SCHEMA}}.environment_reports USING btree (observed_at);

--
-- Name: guardrail_events_org_time; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX guardrail_events_org_time ON {{SCHEMA}}.guardrail_events USING btree (organization_id, created_at DESC, id DESC);

--
-- Name: guardrail_events_public; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX guardrail_events_public ON {{SCHEMA}}.guardrail_events USING btree (public_id);

--
-- Name: guardrail_events_time; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX guardrail_events_time ON {{SCHEMA}}.guardrail_events USING btree (created_at);

--
-- Name: idx_access_policies_org; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_access_policies_org ON {{SCHEMA}}.access_policies USING btree (organization_id);

--
-- Name: idx_admin_config_category; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_admin_config_category ON {{SCHEMA}}.admin_config USING btree (category);

--
-- Name: idx_admin_config_source; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_admin_config_source ON {{SCHEMA}}.admin_config USING btree (source);

--
-- Name: idx_api_keys_expires_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_api_keys_expires_at ON {{SCHEMA}}.api_keys USING btree (expires_at);

--
-- Name: idx_api_keys_hash; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_api_keys_hash ON {{SCHEMA}}.api_keys USING btree (hash);

--
-- Name: idx_api_keys_is_system; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_api_keys_is_system ON {{SCHEMA}}.api_keys USING btree (is_system);

--
-- Name: idx_api_keys_prefix; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_api_keys_prefix ON {{SCHEMA}}.api_keys USING btree (prefix);

--
-- Name: idx_api_keys_source; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_api_keys_source ON {{SCHEMA}}.api_keys USING btree (source);

--
-- Name: idx_api_keys_user_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_api_keys_user_id ON {{SCHEMA}}.api_keys USING btree (user_id);

--
-- Name: idx_api_keys_user_id_revoked_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_api_keys_user_id_revoked_at ON {{SCHEMA}}.api_keys USING btree (user_id, revoked_at);

--
-- Name: idx_api_keys_user_system_active; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_api_keys_user_system_active ON {{SCHEMA}}.api_keys USING btree (user_id, is_system, expires_at) WHERE (revoked_at IS NULL);

--
-- Name: idx_audit_logs_admin_user_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_audit_logs_admin_user_id ON {{SCHEMA}}.audit_logs USING btree (admin_user_id);

--
-- Name: idx_audit_logs_created_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_audit_logs_created_at ON {{SCHEMA}}.audit_logs USING btree (created_at DESC);

--
-- Name: idx_audit_logs_resource_type; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_audit_logs_resource_type ON {{SCHEMA}}.audit_logs USING btree (resource_type);

--
-- Name: idx_auth_sync_outbox_pending; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_auth_sync_outbox_pending ON {{SCHEMA}}.auth_sync_outbox USING btree (next_attempt_at) WHERE (dispatched_at IS NULL);

--
-- Name: idx_billing_attempt_providers_request_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_attempt_providers_request_id ON {{SCHEMA}}.billing_attempt_providers USING btree (provider_request_id) WHERE (provider_request_id IS NOT NULL);

--
-- Name: idx_billing_attempts_client_request_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_attempts_client_request_id ON {{SCHEMA}}.billing_attempts USING btree (client_request_id, created_at DESC) WHERE (client_request_id IS NOT NULL);

--
-- Name: idx_billing_attempts_fence_claimable; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_attempts_fence_claimable ON {{SCHEMA}}.billing_attempts USING btree (settlement_lease_until) WHERE ((state)::text = ANY (ARRAY['DISPATCHING', 'PROVIDER_ACCEPTED', 'SETTLING', 'UNCERTAIN']::character varying[]));

--
-- Name: idx_billing_attempts_pending_compensation; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_attempts_pending_compensation ON {{SCHEMA}}.billing_attempts USING btree (compensation_next_at) WHERE ((state)::text = ANY (ARRAY['CREATED', 'LIMIT_RESERVED', 'ADMITTED']::character varying[]));

--
-- Name: idx_billing_attempts_settled_watermark; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_attempts_settled_watermark ON {{SCHEMA}}.billing_attempts USING btree (state_changed_at, execution_id) WHERE ((state)::text = 'SETTLED'::text);

--
-- Name: idx_billing_attempts_stale; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_attempts_stale ON {{SCHEMA}}.billing_attempts USING btree (stale_after) WHERE ((state)::text = ANY (ARRAY['DISPATCHING', 'PROVIDER_ACCEPTED', 'SETTLING']::character varying[]));

--
-- Name: idx_billing_attempts_strand_pending; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_attempts_strand_pending ON {{SCHEMA}}.billing_attempts USING btree (compensation_next_at) WHERE strand_pending;

--
-- Name: idx_billing_attempts_subject_created; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_attempts_subject_created ON {{SCHEMA}}.billing_attempts USING btree (billing_subject_id, created_at DESC);

--
-- Name: idx_billing_attempts_subject_exposure; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_attempts_subject_exposure ON {{SCHEMA}}.billing_attempts USING btree (billing_subject_id) INCLUDE (authorized_amount) WHERE (((admission_kind)::text = 'CREDIT_AUTHORIZED'::text) AND ((state)::text <> ALL (ARRAY['SETTLED', 'CANCELLED']::character varying[])));

--
-- Name: idx_billing_attempts_uncertain; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_attempts_uncertain ON {{SCHEMA}}.billing_attempts USING btree (evidence_window_until) WHERE ((state)::text = 'UNCERTAIN'::text);

--
-- Name: idx_billing_breaker_work_pending; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_breaker_work_pending ON {{SCHEMA}}.billing_breaker_work USING btree (next_attempt_at) WHERE (completed_at IS NULL);

--
-- Name: idx_billing_charge_outbox_dlq; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_charge_outbox_dlq ON {{SCHEMA}}.billing_charge_outbox USING btree (dead_lettered_at) WHERE (dead_lettered_at IS NOT NULL);

--
-- Name: idx_billing_charge_outbox_pending; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_charge_outbox_pending ON {{SCHEMA}}.billing_charge_outbox USING btree (next_attempt_at) WHERE ((dispatched_at IS NULL) AND (dead_lettered_at IS NULL));

--
-- Name: idx_billing_outbox_pending; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_outbox_pending ON {{SCHEMA}}.billing_outbox USING btree (next_attempt_at) WHERE (dispatched_at IS NULL);

--
-- Name: idx_billing_outbox_subject; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_outbox_subject ON {{SCHEMA}}.billing_outbox USING btree (billing_subject_id, subject_version);

--
-- Name: idx_billing_overage_breakers_tripped; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_overage_breakers_tripped ON {{SCHEMA}}.billing_overage_breakers USING btree (tripped_at DESC) WHERE (cleared_at IS NULL);

--
-- Name: idx_billing_settlement_repairs_execution; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_settlement_repairs_execution ON {{SCHEMA}}.billing_settlement_repairs USING btree (execution_id, created_at DESC);

--
-- Name: idx_billing_shadow_observations_subject; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_billing_shadow_observations_subject ON {{SCHEMA}}.billing_shadow_observations USING btree (billing_subject_id, observed_at);

--
-- Name: idx_budget_events_org; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_budget_events_org ON {{SCHEMA}}.budget_events USING btree (organization_id, occurred_at DESC);

--
-- Name: idx_budget_events_policy; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_budget_events_policy ON {{SCHEMA}}.budget_events USING btree (policy_id, occurred_at DESC);

--
-- Name: idx_claude_pool_credentials_key_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_claude_pool_credentials_key_id ON {{SCHEMA}}.claude_pool_credentials USING btree (key_id);

--
-- Name: idx_claude_pool_credentials_org_select; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_claude_pool_credentials_org_select ON {{SCHEMA}}.claude_pool_credentials USING btree (organization_id, status, last_used_at);

--
-- Name: idx_delegation_revocations_expires_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_delegation_revocations_expires_at ON {{SCHEMA}}.delegation_revocations USING btree (expires_at);

--
-- Name: idx_domain_mappings_source; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_domain_mappings_source ON {{SCHEMA}}.domain_mappings USING btree (source_domain);

--
-- Name: idx_domain_mappings_target; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_domain_mappings_target ON {{SCHEMA}}.domain_mappings USING btree (target_domain);

--
-- Name: idx_feature_flags_category; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_feature_flags_category ON {{SCHEMA}}.feature_flags USING btree (category);

--
-- Name: idx_feature_flags_key; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_feature_flags_key ON {{SCHEMA}}.feature_flags USING btree (key);

--
-- Name: idx_invite_requests_created_by; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_invite_requests_created_by ON {{SCHEMA}}.invite_requests USING btree (created_by);

--
-- Name: idx_invite_requests_email; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_invite_requests_email ON {{SCHEMA}}.invite_requests USING btree (email);

--
-- Name: idx_invite_requests_organization; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_invite_requests_organization ON {{SCHEMA}}.invite_requests USING btree (organization_id);

--
-- Name: idx_invite_requests_requested_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_invite_requests_requested_at ON {{SCHEMA}}.invite_requests USING btree (requested_at DESC);

--
-- Name: idx_invite_requests_status; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_invite_requests_status ON {{SCHEMA}}.invite_requests USING btree (status);

--
-- Name: idx_invite_requests_token; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_invite_requests_token ON {{SCHEMA}}.invite_requests USING btree (invite_token) WHERE (invite_token IS NOT NULL);

--
-- Name: idx_login_events_time; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_login_events_time ON {{SCHEMA}}.login_events USING btree (occurred_at DESC);

--
-- Name: idx_login_events_user_time; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_login_events_user_time ON {{SCHEMA}}.login_events USING btree (user_id, occurred_at DESC);

--
-- Name: idx_media_objects_created_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_media_objects_created_at ON {{SCHEMA}}.media_objects USING btree (created_at);

--
-- Name: idx_media_objects_created_by; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_media_objects_created_by ON {{SCHEMA}}.media_objects USING btree (created_by);

--
-- Name: idx_media_objects_owner_hash; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_media_objects_owner_hash ON {{SCHEMA}}.media_objects USING btree (organization_id, owner_id, sha256);

--
-- Name: idx_media_objects_retention_until; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_media_objects_retention_until ON {{SCHEMA}}.media_objects USING btree (retention_until);

--
-- Name: idx_model_catalogs_active; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_active ON {{SCHEMA}}.model_catalogs USING btree (active);

--
-- Name: idx_model_catalogs_deleted_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_deleted_at ON {{SCHEMA}}.model_catalogs USING btree (deleted_at);

--
-- Name: idx_model_catalogs_experimental; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_experimental ON {{SCHEMA}}.model_catalogs USING btree (experimental);

--
-- Name: idx_model_catalogs_family; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_family ON {{SCHEMA}}.model_catalogs USING btree (family);

--
-- Name: idx_model_catalogs_is_moderated; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_is_moderated ON {{SCHEMA}}.model_catalogs USING btree (is_moderated);

--
-- Name: idx_model_catalogs_org; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_org ON {{SCHEMA}}.model_catalogs USING btree (organization_id);

--
-- Name: idx_model_catalogs_requires_feature_flag; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_requires_feature_flag ON {{SCHEMA}}.model_catalogs USING btree (requires_feature_flag);

--
-- Name: idx_model_catalogs_status; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_status ON {{SCHEMA}}.model_catalogs USING btree (status);

--
-- Name: idx_model_catalogs_status_active; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_status_active ON {{SCHEMA}}.model_catalogs USING btree (status, active);

--
-- Name: idx_model_catalogs_supports_audio; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_supports_audio ON {{SCHEMA}}.model_catalogs USING btree (supports_audio) WHERE (supports_audio = true);

--
-- Name: idx_model_catalogs_supports_browser; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_supports_browser ON {{SCHEMA}}.model_catalogs USING btree (supports_browser) WHERE (supports_browser = true);

--
-- Name: idx_model_catalogs_supports_embeddings; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_supports_embeddings ON {{SCHEMA}}.model_catalogs USING btree (supports_embeddings) WHERE (supports_embeddings = true);

--
-- Name: idx_model_catalogs_supports_images; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_supports_images ON {{SCHEMA}}.model_catalogs USING btree (supports_images) WHERE (supports_images = true);

--
-- Name: idx_model_catalogs_supports_instruct; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_supports_instruct ON {{SCHEMA}}.model_catalogs USING btree (supports_instruct) WHERE (supports_instruct = true);

--
-- Name: idx_model_catalogs_supports_reasoning; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_supports_reasoning ON {{SCHEMA}}.model_catalogs USING btree (supports_reasoning) WHERE (supports_reasoning = true);

--
-- Name: idx_model_catalogs_supports_tools; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_supports_tools ON {{SCHEMA}}.model_catalogs USING btree (supports_tools) WHERE (supports_tools = true);

--
-- Name: idx_model_catalogs_supports_video; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_model_catalogs_supports_video ON {{SCHEMA}}.model_catalogs USING btree (supports_video) WHERE (supports_video = true);

--
-- Name: idx_notification_deliveries_outbox; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_notification_deliveries_outbox ON {{SCHEMA}}.notification_deliveries USING btree (outbox_id, attempted_at);

--
-- Name: idx_notification_outbox_due; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_notification_outbox_due ON {{SCHEMA}}.notification_outbox USING btree (next_attempt_at) WHERE ((status)::text = 'pending'::text);

--
-- Name: idx_org_credential_events_cred; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_org_credential_events_cred ON {{SCHEMA}}.org_credential_events USING btree (credential_id, created_at DESC);

--
-- Name: idx_org_credential_models_route; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_org_credential_models_route ON {{SCHEMA}}.org_credential_models USING btree (organization_id, model_public_id) WHERE enabled;

--
-- Name: idx_org_provider_credentials_key_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_org_provider_credentials_key_id ON {{SCHEMA}}.org_provider_credentials USING btree (key_id) WHERE (deleted_at IS NULL);

--
-- Name: idx_org_provider_credentials_org; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_org_provider_credentials_org ON {{SCHEMA}}.org_provider_credentials USING btree (organization_id, status) WHERE (deleted_at IS NULL);

--
-- Name: idx_organization_members_org; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_organization_members_org ON {{SCHEMA}}.organization_members USING btree (organization_id);

--
-- Name: idx_organization_members_user; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_organization_members_user ON {{SCHEMA}}.organization_members USING btree (user_id);

--
-- Name: idx_organizations_owner_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_organizations_owner_id ON {{SCHEMA}}.organizations USING btree (owner_id) WHERE (owner_id IS NOT NULL);

--
-- Name: idx_pool_contributions_org_status; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_pool_contributions_org_status ON {{SCHEMA}}.pool_contributions_legacy_2026_09 USING btree (organization_id, status);

--
-- Name: idx_pool_contributions_provider; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_pool_contributions_provider ON {{SCHEMA}}.pool_contributions_legacy_2026_09 USING btree (provider);

--
-- Name: idx_pool_contributions_user_status; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_pool_contributions_user_status ON {{SCHEMA}}.pool_contributions_legacy_2026_09 USING btree (user_id, status) WHERE (deleted_at IS NULL);

--
-- Name: idx_pool_fingerprint; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_pool_fingerprint ON {{SCHEMA}}.pool_contributions_legacy_2026_09 USING btree (account_fingerprint) WHERE ((deleted_at IS NULL) AND (account_fingerprint IS NOT NULL));

--
-- Name: idx_pool_rate_limit; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_pool_rate_limit ON {{SCHEMA}}.pool_contributions_legacy_2026_09 USING btree (rate_limited_at) WHERE (deleted_at IS NULL);

--
-- Name: idx_pool_status; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_pool_status ON {{SCHEMA}}.pool_contributions_legacy_2026_09 USING btree (status) WHERE (deleted_at IS NULL);

--
-- Name: idx_provider_models_active; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_active ON {{SCHEMA}}.provider_models USING btree (active);

--
-- Name: idx_provider_models_auto_mode; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_auto_mode ON {{SCHEMA}}.provider_models USING btree (supports_auto_mode) WHERE (supports_auto_mode = true);

--
-- Name: idx_provider_models_catalog_active; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_catalog_active ON {{SCHEMA}}.provider_models USING btree (model_catalog_id, active);

--
-- Name: idx_provider_models_category; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_category ON {{SCHEMA}}.provider_models USING btree (category);

--
-- Name: idx_provider_models_category_order; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_category_order ON {{SCHEMA}}.provider_models USING btree (category_order_number);

--
-- Name: idx_provider_models_category_sorting; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_category_sorting ON {{SCHEMA}}.provider_models USING btree (category_order_number, model_order_number);

--
-- Name: idx_provider_models_deleted_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_deleted_at ON {{SCHEMA}}.provider_models USING btree (deleted_at);

--
-- Name: idx_provider_models_kind; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_kind ON {{SCHEMA}}.provider_models USING btree (kind);

--
-- Name: idx_provider_models_model_catalog_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_model_catalog_id ON {{SCHEMA}}.provider_models USING btree (model_catalog_id);

--
-- Name: idx_provider_models_model_order; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_model_order ON {{SCHEMA}}.provider_models USING btree (model_order_number);

--
-- Name: idx_provider_models_model_public_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_model_public_id ON {{SCHEMA}}.provider_models USING btree (model_public_id);

--
-- Name: idx_provider_models_org; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_org ON {{SCHEMA}}.provider_models USING btree (organization_id);

--
-- Name: idx_provider_models_provider_active; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_provider_active ON {{SCHEMA}}.provider_models USING btree (provider_id, active);

--
-- Name: idx_provider_models_provider_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_provider_id ON {{SCHEMA}}.provider_models USING btree (provider_id);

--
-- Name: idx_provider_models_thinking_mode; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_provider_models_thinking_mode ON {{SCHEMA}}.provider_models USING btree (supports_thinking_mode) WHERE (supports_thinking_mode = true);

--
-- Name: idx_providers_active; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_providers_active ON {{SCHEMA}}.providers USING btree (active);

--
-- Name: idx_providers_active_category; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_providers_active_category ON {{SCHEMA}}.providers USING btree (active, category) WHERE (active = true);

--
-- Name: idx_providers_active_kind; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_providers_active_kind ON {{SCHEMA}}.providers USING btree (active, kind);

--
-- Name: idx_providers_category; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_providers_category ON {{SCHEMA}}.providers USING btree (category);

--
-- Name: idx_providers_deleted_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_providers_deleted_at ON {{SCHEMA}}.providers USING btree (deleted_at);

--
-- Name: idx_providers_is_moderated; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_providers_is_moderated ON {{SCHEMA}}.providers USING btree (is_moderated);

--
-- Name: idx_providers_kind; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_providers_kind ON {{SCHEMA}}.providers USING btree (kind);

--
-- Name: idx_providers_multi_endpoint; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_providers_multi_endpoint ON {{SCHEMA}}.providers USING btree (((jsonb_array_length(endpoints) > 1))) WHERE (endpoints IS NOT NULL);

--
-- Name: idx_providers_org; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_providers_org ON {{SCHEMA}}.providers USING btree (organization_id);

--
-- Name: idx_refresh_tokens_hash; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_refresh_tokens_hash ON {{SCHEMA}}.refresh_tokens USING btree (token_hash);

--
-- Name: idx_refresh_tokens_user; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_refresh_tokens_user ON {{SCHEMA}}.refresh_tokens USING btree (user_id);

--
-- Name: idx_request_archives_conversation; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_request_archives_conversation ON {{SCHEMA}}.request_archives USING btree (conversation_id) WHERE (conversation_id IS NOT NULL);

--
-- Name: idx_request_archives_created_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_request_archives_created_at ON {{SCHEMA}}.request_archives USING btree (created_at);

--
-- Name: idx_request_archives_request_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_request_archives_request_id ON {{SCHEMA}}.request_archives USING btree (request_id);

--
-- Name: idx_request_archives_user_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_request_archives_user_id ON {{SCHEMA}}.request_archives USING btree (user_id);

--
-- Name: idx_response_routes_created_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_response_routes_created_at ON {{SCHEMA}}.response_routes USING btree (created_at);

--
-- Name: idx_team_kinds_organization_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_team_kinds_organization_id ON {{SCHEMA}}.team_kinds USING btree (organization_id);

--
-- Name: idx_team_members_user_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_team_members_user_id ON {{SCHEMA}}.team_members USING btree (user_id);

--
-- Name: idx_teams_ancestor_ids; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_teams_ancestor_ids ON {{SCHEMA}}.teams USING gin (ancestor_ids);

--
-- Name: idx_teams_archived_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_teams_archived_at ON {{SCHEMA}}.teams USING btree (archived_at);

--
-- Name: idx_teams_organization_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_teams_organization_id ON {{SCHEMA}}.teams USING btree (organization_id);

--
-- Name: idx_teams_parent_team_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_teams_parent_team_id ON {{SCHEMA}}.teams USING btree (parent_team_id) WHERE (parent_team_id IS NOT NULL);

--
-- Name: idx_token_usage_5min_bucket; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_5min_bucket ON {{SCHEMA}}.token_usage_5min USING btree (bucket_time);

--
-- Name: idx_token_usage_5min_user_bucket; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_5min_user_bucket ON {{SCHEMA}}.token_usage_5min USING btree (user_id, bucket_time);

--
-- Name: idx_token_usage_agent_created; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_agent_created ON ONLY {{SCHEMA}}.token_usage USING btree (agent_id, created_at) WHERE (agent_id IS NOT NULL);

--
-- Name: idx_token_usage_api_key_created; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_api_key_created ON ONLY {{SCHEMA}}.token_usage USING btree (api_key_id, created_at) WHERE (api_key_id IS NOT NULL);

--
-- Name: idx_token_usage_created_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_created_at ON ONLY {{SCHEMA}}.token_usage USING btree (created_at);

--
-- Name: idx_token_usage_daily_date; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_daily_date ON {{SCHEMA}}.token_usage_daily USING btree (usage_date);

--
-- Name: idx_token_usage_daily_org_date; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_daily_org_date ON {{SCHEMA}}.token_usage_daily USING btree (organization_id, usage_date);

--
-- Name: idx_token_usage_daily_team_date; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_daily_team_date ON {{SCHEMA}}.token_usage_daily USING btree (team_id, usage_date) WHERE (team_id <> 0);

--
-- Name: idx_token_usage_daily_user_date; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_daily_user_date ON {{SCHEMA}}.token_usage_daily USING btree (user_id, usage_date);

--
-- Name: idx_token_usage_daily_user_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_daily_user_id ON {{SCHEMA}}.token_usage_daily USING btree (user_id);

--
-- Name: idx_token_usage_errors; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_errors ON ONLY {{SCHEMA}}.token_usage USING btree (created_at) WHERE (error_class IS NOT NULL);

--
-- Name: idx_token_usage_model; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_model ON ONLY {{SCHEMA}}.token_usage USING btree (model);

--
-- Name: idx_token_usage_organization_created; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_organization_created ON ONLY {{SCHEMA}}.token_usage USING btree (organization_id, created_at) WHERE (organization_id IS NOT NULL);

--
-- Name: idx_token_usage_project_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_project_id ON ONLY {{SCHEMA}}.token_usage USING btree (project_id);

--
-- Name: idx_token_usage_provider; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_provider ON ONLY {{SCHEMA}}.token_usage USING btree (provider);

--
-- Name: idx_token_usage_reservation_group; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_reservation_group ON ONLY {{SCHEMA}}.token_usage USING btree (usage_limit_reservation_group_id) WHERE (usage_limit_reservation_group_id IS NOT NULL);

--
-- Name: idx_token_usage_rollup_folds_tx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_rollup_folds_tx ON {{SCHEMA}}.token_usage_rollup_folds USING btree (fold_nonce, rollup_table, movement);

--
-- Name: idx_token_usage_source; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_source ON ONLY {{SCHEMA}}.token_usage USING btree (source);

--
-- Name: idx_token_usage_team_created; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_team_created ON ONLY {{SCHEMA}}.token_usage USING btree (team_id, created_at) WHERE (team_id IS NOT NULL);

--
-- Name: idx_token_usage_user_agent; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_user_agent ON ONLY {{SCHEMA}}.token_usage USING btree (user_agent);

--
-- Name: idx_token_usage_user_created; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_user_created ON ONLY {{SCHEMA}}.token_usage USING btree (user_id, created_at);

--
-- Name: idx_token_usage_user_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_token_usage_user_id ON ONLY {{SCHEMA}}.token_usage USING btree (user_id);

--
-- Name: idx_usage_limit_policies_enabled; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_usage_limit_policies_enabled ON {{SCHEMA}}.usage_limit_policies USING btree (enabled, enforcement_mode) WHERE (enabled = true);

--
-- Name: idx_usage_limit_policies_org_anchor; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_usage_limit_policies_org_anchor ON {{SCHEMA}}.usage_limit_policies USING btree (organization_id, scope_kind, scope_id) WHERE (organization_id IS NOT NULL);

--
-- Name: idx_usage_limit_policies_scope; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_usage_limit_policies_scope ON {{SCHEMA}}.usage_limit_policies USING btree (scope_kind, scope_id);

--
-- Name: idx_usage_limit_reservations_group; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_usage_limit_reservations_group ON {{SCHEMA}}.usage_limit_reservations USING btree (group_id, status);

--
-- Name: idx_usage_limit_reservations_window; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_usage_limit_reservations_window ON {{SCHEMA}}.usage_limit_reservations USING btree (window_id, status);

--
-- Name: idx_usage_limit_windows_active; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_usage_limit_windows_active ON {{SCHEMA}}.usage_limit_windows USING btree (window_end) WHERE ((status)::text = 'active'::text);

--
-- Name: idx_usage_limit_windows_policy_subject_end; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_usage_limit_windows_policy_subject_end ON {{SCHEMA}}.usage_limit_windows USING btree (policy_id, subject_key, window_end DESC);

--
-- Name: idx_users_deleted_at; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX idx_users_deleted_at ON {{SCHEMA}}.users USING btree (deleted_at);

--
-- Name: inference_capacity_live_scope; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX inference_capacity_live_scope ON {{SCHEMA}}.inference_capacity_leases USING btree (scope_key, expires_at);

--
-- Name: mcp_access_history_actor; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX mcp_access_history_actor ON {{SCHEMA}}.mcp_access_history USING btree (organization_id, actor_id, id DESC);

--
-- Name: mcp_access_history_org; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX mcp_access_history_org ON {{SCHEMA}}.mcp_access_history USING btree (organization_id, id DESC);

--
-- Name: mcp_access_history_period; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX mcp_access_history_period ON {{SCHEMA}}.mcp_access_history USING btree (organization_id, created_at);

--
-- Name: mcp_access_history_retention; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX mcp_access_history_retention ON {{SCHEMA}}.mcp_access_history USING btree (created_at, id);

--
-- Name: model_sell_prices_history; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX model_sell_prices_history ON {{SCHEMA}}.model_sell_prices USING btree (model_catalog_id, effective_from);

--
-- Name: model_sell_prices_one_open; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX model_sell_prices_one_open ON {{SCHEMA}}.model_sell_prices USING btree (model_catalog_id, COALESCE(provider_model_id, 0)) WHERE (superseded_at IS NULL);

--
-- Name: notification_webhook_event_once; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX notification_webhook_event_once ON {{SCHEMA}}.notification_outbox USING btree (budget_event_id) WHERE ((kind)::text = 'budget.threshold.webhook'::text);

--
-- Name: offering_costs_history; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX offering_costs_history ON {{SCHEMA}}.offering_costs USING btree (provider_model_id, effective_from);

--
-- Name: offering_costs_one_open; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX offering_costs_one_open ON {{SCHEMA}}.offering_costs USING btree (provider_model_id, source) WHERE (superseded_at IS NULL);

--
-- Name: org_usage_reports_one_per_month; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX org_usage_reports_one_per_month ON {{SCHEMA}}.org_usage_reports USING btree (organization_id, period_month) WHERE ((NOT partial) AND (state = ANY (ARRAY['queued'::text, 'running'::text])));

--
-- Name: org_usage_reports_one_scheduled; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX org_usage_reports_one_scheduled ON {{SCHEMA}}.org_usage_reports USING btree (organization_id, schedule_month) WHERE (schedule_month IS NOT NULL);

--
-- Name: org_usage_reports_org; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX org_usage_reports_org ON {{SCHEMA}}.org_usage_reports USING btree (organization_id, period_month DESC, created_at DESC);

--
-- Name: org_usage_reports_queued; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX org_usage_reports_queued ON {{SCHEMA}}.org_usage_reports USING btree (created_at) WHERE (state = ANY (ARRAY['queued'::text, 'running'::text]));

--
-- Name: organization_domains_org_domain_uq; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX organization_domains_org_domain_uq ON {{SCHEMA}}.organization_domains USING btree (organization_id, domain);

--
-- Name: organization_domains_public_id_uq; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX organization_domains_public_id_uq ON {{SCHEMA}}.organization_domains USING btree (public_id);

--
-- Name: organization_domains_recheck_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX organization_domains_recheck_idx ON {{SCHEMA}}.organization_domains USING btree (last_checked_at NULLS FIRST) WHERE (((status)::text = 'verified'::text) AND ((verification_method)::text = 'dns_txt'::text));

--
-- Name: organization_domains_verified_domain_uq; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX organization_domains_verified_domain_uq ON {{SCHEMA}}.organization_domains USING btree (domain) WHERE ((status)::text = 'verified'::text);

--
-- Name: organizations_live_email_domains_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX organizations_live_email_domains_idx ON {{SCHEMA}}.organizations USING gin ({{SCHEMA}}.organization_email_domains(allowed_email_domains)) WHERE ((archived_at IS NULL) AND (is_personal = false));

--
-- Name: outcome_execution_allocations_outcome_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX outcome_execution_allocations_outcome_idx ON {{SCHEMA}}.outcome_execution_allocations USING btree (outcome_id);

--
-- Name: provider_discovered_models_provider_model; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX provider_discovered_models_provider_model ON {{SCHEMA}}.provider_discovered_models USING btree (provider_model_id) WHERE (provider_model_id IS NOT NULL);

--
-- Name: provider_models_public_id_unique; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX provider_models_public_id_unique ON {{SCHEMA}}.provider_models USING btree (public_id);

--
-- Name: providers_public_id_unique; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX providers_public_id_unique ON {{SCHEMA}}.providers USING btree (public_id);

--
-- Name: request_prompt_captures_ledger; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX request_prompt_captures_ledger ON {{SCHEMA}}.request_prompt_captures USING btree (created_at) WHERE (adopted_at IS NOT NULL);

--
-- Name: request_prompt_captures_pending; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX request_prompt_captures_pending ON {{SCHEMA}}.request_prompt_captures USING btree (created_at) WHERE (adopted_at IS NULL);

--
-- Name: request_prompt_captures_session; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX request_prompt_captures_session ON {{SCHEMA}}.request_prompt_captures USING btree (session_row_id);

--
-- Name: session_usage_links_session; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX session_usage_links_session ON {{SCHEMA}}.session_usage_links USING btree (session_row_id) WHERE (session_row_id IS NOT NULL);

--
-- Name: session_usage_links_stale; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX session_usage_links_stale ON {{SCHEMA}}.session_usage_links USING btree (usage_created_at, linked_at);

--
-- Name: token_usage_client_session; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_client_session ON ONLY {{SCHEMA}}.token_usage USING btree (client_session_id, created_at) WHERE (client_session_id IS NOT NULL);

--
-- Name: token_usage_default_agent_id_created_at_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_agent_id_created_at_idx ON {{SCHEMA}}.token_usage_default USING btree (agent_id, created_at) WHERE (agent_id IS NOT NULL);

--
-- Name: token_usage_default_api_key_id_created_at_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_api_key_id_created_at_idx ON {{SCHEMA}}.token_usage_default USING btree (api_key_id, created_at) WHERE (api_key_id IS NOT NULL);

--
-- Name: token_usage_default_client_session_id_created_at_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_client_session_id_created_at_idx ON {{SCHEMA}}.token_usage_default USING btree (client_session_id, created_at) WHERE (client_session_id IS NOT NULL);

--
-- Name: token_usage_default_created_at_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_created_at_idx ON {{SCHEMA}}.token_usage_default USING btree (created_at);

--
-- Name: token_usage_default_created_at_idx1; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_created_at_idx1 ON {{SCHEMA}}.token_usage_default USING btree (created_at) WHERE (error_class IS NOT NULL);

--
-- Name: uq_token_usage_execution_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_token_usage_execution_id ON ONLY {{SCHEMA}}.token_usage USING btree (execution_id, created_at) WHERE (execution_id IS NOT NULL);

--
-- Name: token_usage_default_execution_id_created_at_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX token_usage_default_execution_id_created_at_idx ON {{SCHEMA}}.token_usage_default USING btree (execution_id, created_at) WHERE (execution_id IS NOT NULL);

--
-- Name: token_usage_launch; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_launch ON ONLY {{SCHEMA}}.token_usage USING btree (launch_id, created_at) WHERE (launch_id IS NOT NULL);

--
-- Name: token_usage_default_launch_id_created_at_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_launch_id_created_at_idx ON {{SCHEMA}}.token_usage_default USING btree (launch_id, created_at) WHERE (launch_id IS NOT NULL);

--
-- Name: token_usage_default_model_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_model_idx ON {{SCHEMA}}.token_usage_default USING btree (model);

--
-- Name: token_usage_default_organization_id_created_at_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_organization_id_created_at_idx ON {{SCHEMA}}.token_usage_default USING btree (organization_id, created_at) WHERE (organization_id IS NOT NULL);

--
-- Name: token_usage_org_workload_created_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_org_workload_created_idx ON ONLY {{SCHEMA}}.token_usage USING btree (organization_id, workload_class, created_at);

--
-- Name: token_usage_default_organization_id_workload_class_created__idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_organization_id_workload_class_created__idx ON {{SCHEMA}}.token_usage_default USING btree (organization_id, workload_class, created_at);

--
-- Name: token_usage_default_project_id_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_project_id_idx ON {{SCHEMA}}.token_usage_default USING btree (project_id);

--
-- Name: token_usage_default_provider_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_provider_idx ON {{SCHEMA}}.token_usage_default USING btree (provider);

--
-- Name: uq_token_usage_otlp_request_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_token_usage_otlp_request_id ON ONLY {{SCHEMA}}.token_usage USING btree (request_id, created_at) WHERE ((request_id IS NOT NULL) AND ((source)::text = 'otlp'::text));

--
-- Name: token_usage_default_request_id_created_at_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX token_usage_default_request_id_created_at_idx ON {{SCHEMA}}.token_usage_default USING btree (request_id, created_at) WHERE ((request_id IS NOT NULL) AND ((source)::text = 'otlp'::text));

--
-- Name: uq_token_usage_proxy_request_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_token_usage_proxy_request_id ON ONLY {{SCHEMA}}.token_usage USING btree (request_id, created_at) WHERE ((request_id IS NOT NULL) AND ((source IS NULL) OR ((source)::text <> 'otlp'::text)));

--
-- Name: token_usage_default_request_id_created_at_idx1; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX token_usage_default_request_id_created_at_idx1 ON {{SCHEMA}}.token_usage_default USING btree (request_id, created_at) WHERE ((request_id IS NOT NULL) AND ((source IS NULL) OR ((source)::text <> 'otlp'::text)));

--
-- Name: token_usage_default_source_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_source_idx ON {{SCHEMA}}.token_usage_default USING btree (source);

--
-- Name: token_usage_default_team_id_created_at_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_team_id_created_at_idx ON {{SCHEMA}}.token_usage_default USING btree (team_id, created_at) WHERE (team_id IS NOT NULL);

--
-- Name: token_usage_default_usage_limit_reservation_group_id_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_usage_limit_reservation_group_id_idx ON {{SCHEMA}}.token_usage_default USING btree (usage_limit_reservation_group_id) WHERE (usage_limit_reservation_group_id IS NOT NULL);

--
-- Name: token_usage_default_user_agent_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_user_agent_idx ON {{SCHEMA}}.token_usage_default USING btree (user_agent);

--
-- Name: token_usage_default_user_id_created_at_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_user_id_created_at_idx ON {{SCHEMA}}.token_usage_default USING btree (user_id, created_at);

--
-- Name: token_usage_default_user_id_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX token_usage_default_user_id_idx ON {{SCHEMA}}.token_usage_default USING btree (user_id);

--
-- Name: uk_request_archives_s3_key; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uk_request_archives_s3_key ON {{SCHEMA}}.request_archives USING btree (s3_bucket, s3_key);

--
-- Name: uk_token_usage_5min; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uk_token_usage_5min ON {{SCHEMA}}.token_usage_5min USING btree (bucket_time, user_id, project_id, model, provider, organization_id, team_id, api_key_id);

--
-- Name: uk_token_usage_daily; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uk_token_usage_daily ON {{SCHEMA}}.token_usage_daily USING btree (usage_date, user_id, project_id, model, provider, organization_id, team_id, api_key_id);

--
-- Name: uq_access_policies_api_key; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_access_policies_api_key ON {{SCHEMA}}.access_policies USING btree (target_api_key_id) WHERE ((scope_kind = 'api_key'::text) AND enabled);

--
-- Name: uq_access_policies_org; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_access_policies_org ON {{SCHEMA}}.access_policies USING btree (target_org_id) WHERE ((scope_kind = 'org'::text) AND enabled);

--
-- Name: uq_access_policies_platform; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_access_policies_platform ON {{SCHEMA}}.access_policies USING btree ((true)) WHERE ((scope_kind = 'platform'::text) AND enabled);

--
-- Name: uq_access_policies_team; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_access_policies_team ON {{SCHEMA}}.access_policies USING btree (target_team_id) WHERE ((scope_kind = 'team'::text) AND enabled);

--
-- Name: uq_access_policies_user; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_access_policies_user ON {{SCHEMA}}.access_policies USING btree (organization_id, target_user_id) WHERE ((scope_kind = 'user'::text) AND enabled);

--
-- Name: uq_billing_attempt_providers_one_in_flight; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_billing_attempt_providers_one_in_flight ON {{SCHEMA}}.billing_attempt_providers USING btree (execution_id) WHERE ((state)::text = 'DISPATCHING'::text);

--
-- Name: INDEX uq_billing_attempt_providers_one_in_flight; Type: COMMENT; Schema: {{SCHEMA}}; Owner: -
--

COMMENT ON INDEX {{SCHEMA}}.uq_billing_attempt_providers_one_in_flight IS 'At most one unresolved provider interaction per attempt. A second DISPATCHING child is either two simultaneous provider calls under one credit authorization (which AT-13 does not describe — a fallback SUCCEEDS a resolved child) or a retry that minted a second identity for one call, which throws away the double-billing protection provider_request_key exists for. Also the finalizer''s queue index: children contacted but never resolved.';

--
-- Name: uq_billing_attempt_providers_request_key; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_billing_attempt_providers_request_key ON {{SCHEMA}}.billing_attempt_providers USING btree (provider_request_key) WHERE (provider_request_key IS NOT NULL);

--
-- Name: uq_billing_attempts_charge_event_id; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_billing_attempts_charge_event_id ON {{SCHEMA}}.billing_attempts USING btree (charge_event_id) WHERE (charge_event_id IS NOT NULL);

--
-- Name: uq_billing_charge_outbox_charge_event; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_billing_charge_outbox_charge_event ON {{SCHEMA}}.billing_charge_outbox USING btree (charge_event_id);

--
-- Name: uq_invite_requests_active_email; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_invite_requests_active_email ON {{SCHEMA}}.invite_requests USING btree (lower((email)::text)) WHERE (((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('approved'::character varying)::text])) AND (deleted_at IS NULL));

--
-- Name: uq_model_router_policies_organization; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_model_router_policies_organization ON {{SCHEMA}}.model_router_policies USING btree (organization_id) WHERE (organization_id IS NOT NULL);

--
-- Name: uq_model_router_policies_platform; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_model_router_policies_platform ON {{SCHEMA}}.model_router_policies USING btree ((true)) WHERE (organization_id IS NULL);

--
-- Name: uq_organizations_default; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_organizations_default ON {{SCHEMA}}.organizations USING btree (is_default) WHERE (is_default = true);

--
-- Name: uq_organizations_personal_owner; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_organizations_personal_owner ON {{SCHEMA}}.organizations USING btree (owner_id) WHERE (is_personal AND (owner_id IS NOT NULL));

--
-- Name: uq_team_kinds_org_key; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_team_kinds_org_key ON {{SCHEMA}}.team_kinds USING btree (COALESCE(organization_id, (0)::bigint), key);

--
-- Name: uq_team_member; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_team_member ON {{SCHEMA}}.team_members USING btree (team_id, user_id);

--
-- Name: uq_teams_parent_slug; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX uq_teams_parent_slug ON {{SCHEMA}}.teams USING btree (organization_id, COALESCE(parent_team_id, (0)::bigint), slug) WHERE (archived_at IS NULL);

--
-- Name: usage_journal_entries_dead_lettered; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX usage_journal_entries_dead_lettered ON {{SCHEMA}}.usage_journal_entries USING btree (dead_lettered_at, id) WHERE (dead_lettered_at IS NOT NULL);

--
-- Name: usage_journal_entries_due; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX usage_journal_entries_due ON {{SCHEMA}}.usage_journal_entries USING btree (next_attempt_at, id) WHERE (dead_lettered_at IS NULL);

--
-- Name: usage_limit_window_adjustments_policy_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX usage_limit_window_adjustments_policy_idx ON {{SCHEMA}}.usage_limit_window_adjustments USING btree (policy_id, created_at DESC);

--
-- Name: usage_limit_window_adjustments_window_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX usage_limit_window_adjustments_window_idx ON {{SCHEMA}}.usage_limit_window_adjustments USING btree (window_id);

--
-- Name: usage_outcomes_api_key_occurred_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX usage_outcomes_api_key_occurred_idx ON {{SCHEMA}}.usage_outcomes USING btree (api_key_id, occurred_at DESC) WHERE (api_key_id IS NOT NULL);

--
-- Name: usage_outcomes_org_occurred_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX usage_outcomes_org_occurred_idx ON {{SCHEMA}}.usage_outcomes USING btree (organization_id, occurred_at DESC);

--
-- Name: usage_outcomes_reporter_external_uq; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX usage_outcomes_reporter_external_uq ON {{SCHEMA}}.usage_outcomes USING btree (organization_id, reporter_ns, kind, external_id) WHERE (external_id IS NOT NULL);

--
-- Name: usage_outcomes_team_occurred_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX usage_outcomes_team_occurred_idx ON {{SCHEMA}}.usage_outcomes USING btree (team_id, occurred_at DESC) WHERE (team_id IS NOT NULL);

--
-- Name: usage_outcomes_user_occurred_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX usage_outcomes_user_occurred_idx ON {{SCHEMA}}.usage_outcomes USING btree (user_id, occurred_at DESC) WHERE (user_id IS NOT NULL);

--
-- Name: ux_guardrail_one_default; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX ux_guardrail_one_default ON {{SCHEMA}}.guardrail_policies USING btree (organization_id) WHERE is_default;

--
-- Name: ux_org_model_prices_current; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE UNIQUE INDEX ux_org_model_prices_current ON {{SCHEMA}}.org_model_prices USING btree (organization_id, model_public_id) WHERE (superseded_at IS NULL);

--
-- Name: workload_run_executions_run_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX workload_run_executions_run_idx ON {{SCHEMA}}.workload_run_executions USING btree (run_id);

--
-- Name: workload_runs_org_started_idx; Type: INDEX; Schema: {{SCHEMA}}; Owner: -
--

CREATE INDEX workload_runs_org_started_idx ON {{SCHEMA}}.workload_runs USING btree (organization_id, started_at);

--
-- Name: token_usage_default_agent_id_created_at_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_agent_created ATTACH PARTITION {{SCHEMA}}.token_usage_default_agent_id_created_at_idx;

--
-- Name: token_usage_default_api_key_id_created_at_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_api_key_created ATTACH PARTITION {{SCHEMA}}.token_usage_default_api_key_id_created_at_idx;

--
-- Name: token_usage_default_client_session_id_created_at_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.token_usage_client_session ATTACH PARTITION {{SCHEMA}}.token_usage_default_client_session_id_created_at_idx;

--
-- Name: token_usage_default_created_at_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_created_at ATTACH PARTITION {{SCHEMA}}.token_usage_default_created_at_idx;

--
-- Name: token_usage_default_created_at_idx1; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_errors ATTACH PARTITION {{SCHEMA}}.token_usage_default_created_at_idx1;

--
-- Name: token_usage_default_execution_id_created_at_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.uq_token_usage_execution_id ATTACH PARTITION {{SCHEMA}}.token_usage_default_execution_id_created_at_idx;

--
-- Name: token_usage_default_launch_id_created_at_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.token_usage_launch ATTACH PARTITION {{SCHEMA}}.token_usage_default_launch_id_created_at_idx;

--
-- Name: token_usage_default_model_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_model ATTACH PARTITION {{SCHEMA}}.token_usage_default_model_idx;

--
-- Name: token_usage_default_organization_id_created_at_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_organization_created ATTACH PARTITION {{SCHEMA}}.token_usage_default_organization_id_created_at_idx;

--
-- Name: token_usage_default_organization_id_workload_class_created__idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.token_usage_org_workload_created_idx ATTACH PARTITION {{SCHEMA}}.token_usage_default_organization_id_workload_class_created__idx;

--
-- Name: token_usage_default_pkey; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.token_usage_pkey ATTACH PARTITION {{SCHEMA}}.token_usage_default_pkey;

--
-- Name: token_usage_default_project_id_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_project_id ATTACH PARTITION {{SCHEMA}}.token_usage_default_project_id_idx;

--
-- Name: token_usage_default_provider_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_provider ATTACH PARTITION {{SCHEMA}}.token_usage_default_provider_idx;

--
-- Name: token_usage_default_request_id_created_at_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.uq_token_usage_otlp_request_id ATTACH PARTITION {{SCHEMA}}.token_usage_default_request_id_created_at_idx;

--
-- Name: token_usage_default_request_id_created_at_idx1; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.uq_token_usage_proxy_request_id ATTACH PARTITION {{SCHEMA}}.token_usage_default_request_id_created_at_idx1;

--
-- Name: token_usage_default_source_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_source ATTACH PARTITION {{SCHEMA}}.token_usage_default_source_idx;

--
-- Name: token_usage_default_team_id_created_at_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_team_created ATTACH PARTITION {{SCHEMA}}.token_usage_default_team_id_created_at_idx;

--
-- Name: token_usage_default_usage_limit_reservation_group_id_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_reservation_group ATTACH PARTITION {{SCHEMA}}.token_usage_default_usage_limit_reservation_group_id_idx;

--
-- Name: token_usage_default_user_agent_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_user_agent ATTACH PARTITION {{SCHEMA}}.token_usage_default_user_agent_idx;

--
-- Name: token_usage_default_user_id_created_at_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_user_created ATTACH PARTITION {{SCHEMA}}.token_usage_default_user_id_created_at_idx;

--
-- Name: token_usage_default_user_id_idx; Type: INDEX ATTACH; Schema: {{SCHEMA}}; Owner: -
--

ALTER INDEX {{SCHEMA}}.idx_token_usage_user_id ATTACH PARTITION {{SCHEMA}}.token_usage_default_user_id_idx;

--
-- Name: access_policies access_policies_updated_at; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER access_policies_updated_at BEFORE UPDATE ON {{SCHEMA}}.access_policies FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.update_updated_at_column();

--
-- Name: api_keys api_keys_updated_at; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER api_keys_updated_at BEFORE UPDATE ON {{SCHEMA}}.api_keys FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.update_updated_at_column();

--
-- Name: billing_overage_breakers billing_overage_breaker_guard_trg; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER billing_overage_breaker_guard_trg BEFORE UPDATE ON {{SCHEMA}}.billing_overage_breakers FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_overage_breaker_guard();

--
-- Name: notification_outbox enqueue_budget_webhook; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER enqueue_budget_webhook AFTER INSERT ON {{SCHEMA}}.notification_outbox FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.enqueue_budget_webhook();

--
-- Name: token_usage late_cost_invalidates_promotion; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER late_cost_invalidates_promotion AFTER INSERT OR UPDATE OF estimated_cost_usd, pricing_version ON {{SCHEMA}}.token_usage FOR EACH ROW WHEN ((new.run_id IS NOT NULL)) EXECUTE FUNCTION {{SCHEMA}}.invalidate_promotion_on_late_cost();

--
-- Name: model_catalogs model_catalogs_updated_at; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER model_catalogs_updated_at BEFORE UPDATE ON {{SCHEMA}}.model_catalogs FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.update_updated_at_column();

--
-- Name: usage_outcomes outcome_invalidates_promotion; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER outcome_invalidates_promotion AFTER UPDATE OF acceptance_status, rubric_version ON {{SCHEMA}}.usage_outcomes FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.invalidate_workload_promotion();

--
-- Name: provider_models provider_models_updated_at; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER provider_models_updated_at BEFORE UPDATE ON {{SCHEMA}}.provider_models FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.update_updated_at_column();

--
-- Name: providers providers_updated_at; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER providers_updated_at BEFORE UPDATE ON {{SCHEMA}}.providers FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.update_updated_at_column();

--
-- Name: token_usage token_usage_aaa_workload_bound; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER token_usage_aaa_workload_bound BEFORE INSERT ON {{SCHEMA}}.token_usage FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.bound_usage_workload_label();

--
-- Name: token_usage token_usage_identity_guard; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER token_usage_identity_guard BEFORE INSERT ON {{SCHEMA}}.token_usage FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.guard_usage_identity();

ALTER TABLE {{SCHEMA}}.token_usage ENABLE ALWAYS TRIGGER token_usage_identity_guard;

--
-- Name: token_usage token_usage_link_run; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER token_usage_link_run AFTER INSERT OR UPDATE OF estimated_cost_usd ON {{SCHEMA}}.token_usage FOR EACH ROW WHEN ((new.run_id IS NOT NULL)) EXECUTE FUNCTION {{SCHEMA}}.link_usage_run();

--
-- Name: access_policies trg_access_policies_target_in_tenant; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_access_policies_target_in_tenant BEFORE INSERT OR UPDATE ON {{SCHEMA}}.access_policies FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.access_policies_target_in_tenant();

--
-- Name: billing_attempt_providers trg_billing_attempt_providers_parent_guard; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_billing_attempt_providers_parent_guard BEFORE INSERT ON {{SCHEMA}}.billing_attempt_providers FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_attempt_providers_parent_guard();

--
-- Name: billing_attempts trg_billing_attempts_birth_guard; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_billing_attempts_birth_guard BEFORE INSERT ON {{SCHEMA}}.billing_attempts FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_attempts_birth_guard();

--
-- Name: billing_attempts trg_billing_attempts_claim_guard; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_billing_attempts_claim_guard BEFORE UPDATE ON {{SCHEMA}}.billing_attempts FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_attempts_claim_guard();

--
-- Name: billing_attempts trg_billing_attempts_guard; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_billing_attempts_guard BEFORE UPDATE ON {{SCHEMA}}.billing_attempts FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_attempts_guard();

--
-- Name: billing_charge_outbox trg_billing_charge_outbox_delivery_clock; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_billing_charge_outbox_delivery_clock BEFORE INSERT ON {{SCHEMA}}.billing_charge_outbox FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_charge_outbox_delivery_clock();

--
-- Name: billing_charge_outbox trg_billing_charge_outbox_envelope_immutable; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_billing_charge_outbox_envelope_immutable BEFORE UPDATE ON {{SCHEMA}}.billing_charge_outbox FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_charge_outbox_envelope_immutable();

--
-- Name: billing_charge_outbox trg_billing_charge_outbox_no_unresolved_delete; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_billing_charge_outbox_no_unresolved_delete BEFORE DELETE ON {{SCHEMA}}.billing_charge_outbox FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_charge_outbox_no_unresolved_delete();

--
-- Name: billing_settlement_resolutions trg_billing_resolution_needs_sealed_usage; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE CONSTRAINT TRIGGER trg_billing_resolution_needs_sealed_usage AFTER INSERT ON {{SCHEMA}}.billing_settlement_resolutions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_resolution_needs_sealed_usage();

--
-- Name: billing_settlement_repairs trg_billing_settlement_repairs_append_only; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_billing_settlement_repairs_append_only BEFORE DELETE OR UPDATE ON {{SCHEMA}}.billing_settlement_repairs FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_settlement_repairs_append_only();

--
-- Name: billing_settlement_resolutions trg_billing_settlement_resolutions_immutable; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_billing_settlement_resolutions_immutable BEFORE DELETE OR UPDATE ON {{SCHEMA}}.billing_settlement_resolutions FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_settlement_resolutions_immutable();

--
-- Name: billing_shadow_observations trg_billing_shadow_observations_immutable; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_billing_shadow_observations_immutable BEFORE DELETE OR UPDATE ON {{SCHEMA}}.billing_shadow_observations FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_settlement_facts_no_delete();

--
-- Name: billing_subject_versions trg_billing_subject_versions_monotone; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_billing_subject_versions_monotone BEFORE UPDATE ON {{SCHEMA}}.billing_subject_versions FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.billing_subject_versions_monotone();

--
-- Name: token_usage trg_correct_token_usage_rollups; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_correct_token_usage_rollups AFTER UPDATE ON {{SCHEMA}}.token_usage FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.correct_token_usage_rollups();

--
-- Name: token_usage_5min trg_token_usage_5min_insert_is_derived; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_token_usage_5min_insert_is_derived BEFORE INSERT ON {{SCHEMA}}.token_usage_5min FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.token_usage_rollup_insert_is_derived();

--
-- Name: token_usage_5min trg_token_usage_5min_key_frozen; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_token_usage_5min_key_frozen BEFORE UPDATE ON {{SCHEMA}}.token_usage_5min FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.token_usage_rollup_key_frozen();

--
-- Name: token_usage_5min trg_token_usage_5min_no_delete; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_token_usage_5min_no_delete BEFORE DELETE ON {{SCHEMA}}.token_usage_5min FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.token_usage_rollup_no_delete();

--
-- Name: token_usage trg_token_usage_created_at_frozen; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_token_usage_created_at_frozen BEFORE UPDATE ON {{SCHEMA}}.token_usage FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.token_usage_created_at_frozen();

--
-- Name: token_usage_daily trg_token_usage_daily_insert_is_derived; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_token_usage_daily_insert_is_derived BEFORE INSERT ON {{SCHEMA}}.token_usage_daily FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.token_usage_rollup_insert_is_derived();

--
-- Name: token_usage_daily trg_token_usage_daily_key_frozen; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_token_usage_daily_key_frozen BEFORE UPDATE ON {{SCHEMA}}.token_usage_daily FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.token_usage_rollup_key_frozen();

--
-- Name: token_usage_daily trg_token_usage_daily_no_delete; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_token_usage_daily_no_delete BEFORE DELETE ON {{SCHEMA}}.token_usage_daily FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.token_usage_rollup_no_delete();

--
-- Name: token_usage_rollup_folds trg_token_usage_rollup_fold_conserves; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE CONSTRAINT TRIGGER trg_token_usage_rollup_fold_conserves AFTER INSERT ON {{SCHEMA}}.token_usage_rollup_folds DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.token_usage_rollup_fold_conserves();

--
-- Name: token_usage_rollup_folds trg_token_usage_rollup_folds_append_only; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_token_usage_rollup_folds_append_only BEFORE DELETE OR UPDATE ON {{SCHEMA}}.token_usage_rollup_folds FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.token_usage_rollup_folds_append_only();

--
-- Name: token_usage trg_token_usage_seal_on_insert; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_token_usage_seal_on_insert BEFORE INSERT ON {{SCHEMA}}.token_usage FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.token_usage_seal_on_insert();

--
-- Name: token_usage trg_token_usage_settled_is_sealed; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_token_usage_settled_is_sealed BEFORE DELETE OR UPDATE ON {{SCHEMA}}.token_usage FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.token_usage_settled_is_sealed();

--
-- Name: token_usage trg_token_usage_settled_rollup_fold; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_token_usage_settled_rollup_fold AFTER INSERT ON {{SCHEMA}}.token_usage FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.token_usage_settled_rollup_fold();

--
-- Name: organization_members trg_trust_plane_org_members_versions; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER trg_trust_plane_org_members_versions AFTER INSERT OR DELETE OR UPDATE ON {{SCHEMA}}.organization_members FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.trust_plane_org_member_version_trigger();

--
-- Name: usage_limit_policies usage_limit_policies_updated_at; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER usage_limit_policies_updated_at BEFORE UPDATE ON {{SCHEMA}}.usage_limit_policies FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.update_updated_at_column();

--
-- Name: users users_updated_at; Type: TRIGGER; Schema: {{SCHEMA}}; Owner: -
--

CREATE TRIGGER users_updated_at BEFORE UPDATE ON {{SCHEMA}}.users FOR EACH ROW EXECUTE FUNCTION {{SCHEMA}}.update_updated_at_column();

--
-- Name: access_policies access_policies_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.access_policies
    ADD CONSTRAINT access_policies_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: access_policies access_policies_target_org_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.access_policies
    ADD CONSTRAINT access_policies_target_org_id_fkey FOREIGN KEY (target_org_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: access_policies access_policies_target_team_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.access_policies
    ADD CONSTRAINT access_policies_target_team_id_fkey FOREIGN KEY (target_team_id) REFERENCES {{SCHEMA}}.teams(id) ON DELETE CASCADE;

--
-- Name: access_policies access_policies_target_user_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.access_policies
    ADD CONSTRAINT access_policies_target_user_id_fkey FOREIGN KEY (target_user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE CASCADE;

--
-- Name: billing_attempt_providers billing_attempt_providers_execution_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_attempt_providers
    ADD CONSTRAINT billing_attempt_providers_execution_id_fkey FOREIGN KEY (execution_id) REFERENCES {{SCHEMA}}.billing_attempts(execution_id) ON DELETE RESTRICT;

--
-- Name: billing_breaker_work billing_breaker_work_execution_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_breaker_work
    ADD CONSTRAINT billing_breaker_work_execution_id_fkey FOREIGN KEY (execution_id) REFERENCES {{SCHEMA}}.billing_attempts(execution_id) ON DELETE RESTRICT;

--
-- Name: billing_charge_outbox billing_charge_outbox_execution_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_charge_outbox
    ADD CONSTRAINT billing_charge_outbox_execution_id_fkey FOREIGN KEY (execution_id) REFERENCES {{SCHEMA}}.billing_attempts(execution_id) ON DELETE RESTRICT;

--
-- Name: billing_settlement_evidence billing_settlement_evidence_execution_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_settlement_evidence
    ADD CONSTRAINT billing_settlement_evidence_execution_id_fkey FOREIGN KEY (execution_id) REFERENCES {{SCHEMA}}.billing_attempts(execution_id) ON DELETE CASCADE;

--
-- Name: billing_settlement_repairs billing_settlement_repairs_execution_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_settlement_repairs
    ADD CONSTRAINT billing_settlement_repairs_execution_id_fkey FOREIGN KEY (execution_id) REFERENCES {{SCHEMA}}.billing_attempts(execution_id) ON DELETE RESTRICT;

--
-- Name: billing_settlement_resolutions billing_settlement_resolutions_execution_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_settlement_resolutions
    ADD CONSTRAINT billing_settlement_resolutions_execution_id_fkey FOREIGN KEY (execution_id) REFERENCES {{SCHEMA}}.billing_attempts(execution_id) ON DELETE RESTRICT;

--
-- Name: billing_shadow_observations billing_shadow_observations_execution_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.billing_shadow_observations
    ADD CONSTRAINT billing_shadow_observations_execution_id_fkey FOREIGN KEY (execution_id) REFERENCES {{SCHEMA}}.billing_attempts(execution_id) ON DELETE RESTRICT;

--
-- Name: budget_events budget_events_policy_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.budget_events
    ADD CONSTRAINT budget_events_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES {{SCHEMA}}.usage_limit_policies(id) ON DELETE CASCADE;

--
-- Name: claude_pool_credentials claude_pool_credentials_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.claude_pool_credentials
    ADD CONSTRAINT claude_pool_credentials_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: claude_pool_org_settings claude_pool_org_settings_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.claude_pool_org_settings
    ADD CONSTRAINT claude_pool_org_settings_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: client_prompt_captures client_prompt_captures_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_prompt_captures
    ADD CONSTRAINT client_prompt_captures_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id);

--
-- Name: client_prompt_captures client_prompt_captures_session_row_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_prompt_captures
    ADD CONSTRAINT client_prompt_captures_session_row_id_fkey FOREIGN KEY (session_row_id) REFERENCES {{SCHEMA}}.client_sessions(id) ON DELETE CASCADE;

--
-- Name: client_prompt_captures client_prompt_captures_user_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_prompt_captures
    ADD CONSTRAINT client_prompt_captures_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id);

--
-- Name: client_session_summaries client_session_summaries_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_session_summaries
    ADD CONSTRAINT client_session_summaries_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id);

--
-- Name: client_session_summaries client_session_summaries_session_row_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_session_summaries
    ADD CONSTRAINT client_session_summaries_session_row_id_fkey FOREIGN KEY (session_row_id) REFERENCES {{SCHEMA}}.client_sessions(id) ON DELETE CASCADE;

--
-- Name: client_session_summaries client_session_summaries_user_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_session_summaries
    ADD CONSTRAINT client_session_summaries_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id);

--
-- Name: client_sessions client_sessions_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_sessions
    ADD CONSTRAINT client_sessions_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id);

--
-- Name: client_sessions client_sessions_user_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_sessions
    ADD CONSTRAINT client_sessions_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id);

--
-- Name: client_telemetry_events client_telemetry_events_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_telemetry_events
    ADD CONSTRAINT client_telemetry_events_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id);

--
-- Name: client_telemetry_events client_telemetry_events_user_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.client_telemetry_events
    ADD CONSTRAINT client_telemetry_events_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id);

--
-- Name: domain_mappings domain_mappings_created_by_user_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.domain_mappings
    ADD CONSTRAINT domain_mappings_created_by_user_id_fkey FOREIGN KEY (created_by_user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL;

--
-- Name: api_keys fk_api_keys_user; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.api_keys
    ADD CONSTRAINT fk_api_keys_user FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE CASCADE;

--
-- Name: organization_members fk_organization_members_disabled_by; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organization_members
    ADD CONSTRAINT fk_organization_members_disabled_by FOREIGN KEY (disabled_by) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL NOT VALID;

--
-- Name: provider_models fk_provider_models_model_catalog; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.provider_models
    ADD CONSTRAINT fk_provider_models_model_catalog FOREIGN KEY (model_catalog_id) REFERENCES {{SCHEMA}}.model_catalogs(id) ON DELETE SET NULL;

--
-- Name: provider_models fk_provider_models_provider; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.provider_models
    ADD CONSTRAINT fk_provider_models_provider FOREIGN KEY (provider_id) REFERENCES {{SCHEMA}}.providers(id) ON DELETE CASCADE;

--
-- Name: response_routes fk_response_routes_org_credential; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.response_routes
    ADD CONSTRAINT fk_response_routes_org_credential FOREIGN KEY (org_credential_id) REFERENCES {{SCHEMA}}.org_provider_credentials(id) ON DELETE CASCADE;

--
-- Name: github_evidence_queue github_evidence_queue_installation_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.github_evidence_queue
    ADD CONSTRAINT github_evidence_queue_installation_id_fkey FOREIGN KEY (installation_id) REFERENCES {{SCHEMA}}.github_installations(id) ON DELETE CASCADE;

--
-- Name: github_pr_evidence github_pr_evidence_installation_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.github_pr_evidence
    ADD CONSTRAINT github_pr_evidence_installation_id_fkey FOREIGN KEY (installation_id) REFERENCES {{SCHEMA}}.github_installations(id) ON DELETE CASCADE;

--
-- Name: github_pr_evidence github_pr_evidence_outcome_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.github_pr_evidence
    ADD CONSTRAINT github_pr_evidence_outcome_id_fkey FOREIGN KEY (outcome_id) REFERENCES {{SCHEMA}}.usage_outcomes(id);

--
-- Name: github_reverts github_reverts_installation_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.github_reverts
    ADD CONSTRAINT github_reverts_installation_id_fkey FOREIGN KEY (installation_id) REFERENCES {{SCHEMA}}.github_installations(id) ON DELETE CASCADE;

--
-- Name: guardrail_key_bindings guardrail_key_bindings_policy_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.guardrail_key_bindings
    ADD CONSTRAINT guardrail_key_bindings_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES {{SCHEMA}}.guardrail_policies(id) ON DELETE CASCADE;

--
-- Name: guardrail_policy_versions guardrail_policy_versions_policy_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.guardrail_policy_versions
    ADD CONSTRAINT guardrail_policy_versions_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES {{SCHEMA}}.guardrail_policies(id) ON DELETE CASCADE;

--
-- Name: insights_day_digests insights_day_digests_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.insights_day_digests
    ADD CONSTRAINT insights_day_digests_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id);

--
-- Name: insights_summary_claims insights_summary_claims_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.insights_summary_claims
    ADD CONSTRAINT insights_summary_claims_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id);

--
-- Name: insights_summary_claims insights_summary_claims_session_row_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.insights_summary_claims
    ADD CONSTRAINT insights_summary_claims_session_row_id_fkey FOREIGN KEY (session_row_id) REFERENCES {{SCHEMA}}.client_sessions(id) ON DELETE CASCADE;

--
-- Name: insights_summary_claims insights_summary_claims_user_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.insights_summary_claims
    ADD CONSTRAINT insights_summary_claims_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id);

--
-- Name: invite_requests invite_requests_created_by_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.invite_requests
    ADD CONSTRAINT invite_requests_created_by_fkey FOREIGN KEY (created_by) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL;

--
-- Name: invite_requests invite_requests_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.invite_requests
    ADD CONSTRAINT invite_requests_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE SET NULL;

--
-- Name: mcp_access_history mcp_access_history_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.mcp_access_history
    ADD CONSTRAINT mcp_access_history_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id);

--
-- Name: media_objects media_objects_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.media_objects
    ADD CONSTRAINT media_objects_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id);

--
-- Name: media_objects media_objects_owner_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.media_objects
    ADD CONSTRAINT media_objects_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES {{SCHEMA}}.users(id);

--
-- Name: model_catalogs model_catalogs_org_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_catalogs
    ADD CONSTRAINT model_catalogs_org_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: model_catalogs model_catalogs_requires_feature_flag_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_catalogs
    ADD CONSTRAINT model_catalogs_requires_feature_flag_fkey FOREIGN KEY (requires_feature_flag) REFERENCES {{SCHEMA}}.feature_flags(key) ON DELETE SET NULL;

--
-- Name: model_router_policies model_router_policies_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_router_policies
    ADD CONSTRAINT model_router_policies_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: model_sell_prices model_sell_prices_created_by_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_sell_prices
    ADD CONSTRAINT model_sell_prices_created_by_fkey FOREIGN KEY (created_by) REFERENCES {{SCHEMA}}.users(id);

--
-- Name: model_sell_prices model_sell_prices_model_catalog_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_sell_prices
    ADD CONSTRAINT model_sell_prices_model_catalog_id_fkey FOREIGN KEY (model_catalog_id) REFERENCES {{SCHEMA}}.model_catalogs(id);

--
-- Name: model_sell_prices model_sell_prices_provider_model_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.model_sell_prices
    ADD CONSTRAINT model_sell_prices_provider_model_id_fkey FOREIGN KEY (provider_model_id) REFERENCES {{SCHEMA}}.provider_models(id);

--
-- Name: notification_deliveries notification_deliveries_outbox_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.notification_deliveries
    ADD CONSTRAINT notification_deliveries_outbox_id_fkey FOREIGN KEY (outbox_id) REFERENCES {{SCHEMA}}.notification_outbox(id) ON DELETE CASCADE;

--
-- Name: notification_outbox notification_outbox_budget_event_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.notification_outbox
    ADD CONSTRAINT notification_outbox_budget_event_id_fkey FOREIGN KEY (budget_event_id) REFERENCES {{SCHEMA}}.budget_events(id) ON DELETE CASCADE;

--
-- Name: notification_webhooks notification_webhooks_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.notification_webhooks
    ADD CONSTRAINT notification_webhooks_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: offering_costs offering_costs_created_by_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.offering_costs
    ADD CONSTRAINT offering_costs_created_by_fkey FOREIGN KEY (created_by) REFERENCES {{SCHEMA}}.users(id);

--
-- Name: offering_costs offering_costs_provider_model_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.offering_costs
    ADD CONSTRAINT offering_costs_provider_model_id_fkey FOREIGN KEY (provider_model_id) REFERENCES {{SCHEMA}}.provider_models(id);

--
-- Name: org_byok_settings org_byok_settings_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_byok_settings
    ADD CONSTRAINT org_byok_settings_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: org_credential_events org_credential_events_credential_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_credential_events
    ADD CONSTRAINT org_credential_events_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES {{SCHEMA}}.org_provider_credentials(id) ON DELETE CASCADE;

--
-- Name: org_credential_models org_credential_models_credential_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_credential_models
    ADD CONSTRAINT org_credential_models_credential_id_fkey FOREIGN KEY (credential_id) REFERENCES {{SCHEMA}}.org_provider_credentials(id) ON DELETE CASCADE;

--
-- Name: org_credential_models org_credential_models_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_credential_models
    ADD CONSTRAINT org_credential_models_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: org_model_prices org_model_prices_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_model_prices
    ADD CONSTRAINT org_model_prices_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: org_provider_credentials org_provider_credentials_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.org_provider_credentials
    ADD CONSTRAINT org_provider_credentials_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: organization_domains organization_domains_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organization_domains
    ADD CONSTRAINT organization_domains_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: organization_members organization_members_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organization_members
    ADD CONSTRAINT organization_members_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: organization_members organization_members_user_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organization_members
    ADD CONSTRAINT organization_members_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE CASCADE;

--
-- Name: organizations organizations_owner_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.organizations
    ADD CONSTRAINT organizations_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL;

--
-- Name: outcome_execution_allocations outcome_execution_allocations_outcome_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.outcome_execution_allocations
    ADD CONSTRAINT outcome_execution_allocations_outcome_id_fkey FOREIGN KEY (outcome_id) REFERENCES {{SCHEMA}}.usage_outcomes(id);

--
-- Name: outcome_projection_queue outcome_projection_queue_outcome_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.outcome_projection_queue
    ADD CONSTRAINT outcome_projection_queue_outcome_id_fkey FOREIGN KEY (outcome_id) REFERENCES {{SCHEMA}}.usage_outcomes(id);

--
-- Name: outcome_revisions outcome_revisions_outcome_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.outcome_revisions
    ADD CONSTRAINT outcome_revisions_outcome_id_fkey FOREIGN KEY (outcome_id) REFERENCES {{SCHEMA}}.usage_outcomes(id);

--
-- Name: outcome_run_allocations outcome_run_allocations_outcome_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.outcome_run_allocations
    ADD CONSTRAINT outcome_run_allocations_outcome_id_fkey FOREIGN KEY (outcome_id) REFERENCES {{SCHEMA}}.usage_outcomes(id);

--
-- Name: outcome_run_allocations outcome_run_allocations_run_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.outcome_run_allocations
    ADD CONSTRAINT outcome_run_allocations_run_id_fkey FOREIGN KEY (run_id) REFERENCES {{SCHEMA}}.workload_runs(id);

--
-- Name: pool_contributions_legacy_2026_09 pool_contributions_org_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.pool_contributions_legacy_2026_09
    ADD CONSTRAINT pool_contributions_org_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: pool_contributions_legacy_2026_09 pool_contributions_user_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.pool_contributions_legacy_2026_09
    ADD CONSTRAINT pool_contributions_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id);

--
-- Name: provider_discovered_models provider_discovered_models_acknowledged_cost_version_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.provider_discovered_models
    ADD CONSTRAINT provider_discovered_models_acknowledged_cost_version_id_fkey FOREIGN KEY (acknowledged_cost_version_id) REFERENCES {{SCHEMA}}.offering_costs(id);

--
-- Name: provider_discovered_models provider_discovered_models_provider_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.provider_discovered_models
    ADD CONSTRAINT provider_discovered_models_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES {{SCHEMA}}.providers(id);

--
-- Name: provider_discovered_models provider_discovered_models_provider_model_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.provider_discovered_models
    ADD CONSTRAINT provider_discovered_models_provider_model_id_fkey FOREIGN KEY (provider_model_id) REFERENCES {{SCHEMA}}.provider_models(id);

--
-- Name: provider_models provider_models_org_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.provider_models
    ADD CONSTRAINT provider_models_org_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: providers providers_org_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.providers
    ADD CONSTRAINT providers_org_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: insights_digests pulse_digests_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.insights_digests
    ADD CONSTRAINT pulse_digests_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id);

--
-- Name: refresh_tokens refresh_tokens_user_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.refresh_tokens
    ADD CONSTRAINT refresh_tokens_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE CASCADE;

--
-- Name: request_prompt_captures request_prompt_captures_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.request_prompt_captures
    ADD CONSTRAINT request_prompt_captures_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id);

--
-- Name: request_prompt_captures request_prompt_captures_user_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.request_prompt_captures
    ADD CONSTRAINT request_prompt_captures_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id);

--
-- Name: response_routes response_routes_provider_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.response_routes
    ADD CONSTRAINT response_routes_provider_id_fkey FOREIGN KEY (provider_id) REFERENCES {{SCHEMA}}.providers(id) ON DELETE CASCADE;

--
-- Name: session_usage_links session_usage_links_session_row_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.session_usage_links
    ADD CONSTRAINT session_usage_links_session_row_id_fkey FOREIGN KEY (session_row_id) REFERENCES {{SCHEMA}}.client_sessions(id) ON DELETE CASCADE;

--
-- Name: team_kinds team_kinds_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.team_kinds
    ADD CONSTRAINT team_kinds_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: team_members team_members_team_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.team_members
    ADD CONSTRAINT team_members_team_id_fkey FOREIGN KEY (team_id) REFERENCES {{SCHEMA}}.teams(id) ON DELETE CASCADE;

--
-- Name: team_members team_members_user_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.team_members
    ADD CONSTRAINT team_members_user_id_fkey FOREIGN KEY (user_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE CASCADE;

--
-- Name: teams teams_created_by_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.teams
    ADD CONSTRAINT teams_created_by_fkey FOREIGN KEY (created_by) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL;

--
-- Name: teams teams_kind_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.teams
    ADD CONSTRAINT teams_kind_id_fkey FOREIGN KEY (kind_id) REFERENCES {{SCHEMA}}.team_kinds(id) ON DELETE RESTRICT;

--
-- Name: teams teams_organization_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.teams
    ADD CONSTRAINT teams_organization_id_fkey FOREIGN KEY (organization_id) REFERENCES {{SCHEMA}}.organizations(id) ON DELETE CASCADE;

--
-- Name: teams teams_owner_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.teams
    ADD CONSTRAINT teams_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES {{SCHEMA}}.users(id) ON DELETE SET NULL;

--
-- Name: teams teams_parent_team_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.teams
    ADD CONSTRAINT teams_parent_team_id_fkey FOREIGN KEY (parent_team_id) REFERENCES {{SCHEMA}}.teams(id) ON DELETE RESTRICT;

--
-- Name: usage_limit_reservations usage_limit_reservations_policy_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_limit_reservations
    ADD CONSTRAINT usage_limit_reservations_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES {{SCHEMA}}.usage_limit_policies(id) ON DELETE CASCADE;

--
-- Name: usage_limit_reservations usage_limit_reservations_window_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_limit_reservations
    ADD CONSTRAINT usage_limit_reservations_window_id_fkey FOREIGN KEY (window_id) REFERENCES {{SCHEMA}}.usage_limit_windows(id) ON DELETE CASCADE;

--
-- Name: usage_limit_window_adjustments usage_limit_window_adjustments_policy_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_limit_window_adjustments
    ADD CONSTRAINT usage_limit_window_adjustments_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES {{SCHEMA}}.usage_limit_policies(id) ON DELETE CASCADE;

--
-- Name: usage_limit_window_adjustments usage_limit_window_adjustments_window_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_limit_window_adjustments
    ADD CONSTRAINT usage_limit_window_adjustments_window_id_fkey FOREIGN KEY (window_id) REFERENCES {{SCHEMA}}.usage_limit_windows(id) ON DELETE CASCADE;

--
-- Name: usage_limit_windows usage_limit_windows_policy_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.usage_limit_windows
    ADD CONSTRAINT usage_limit_windows_policy_id_fkey FOREIGN KEY (policy_id) REFERENCES {{SCHEMA}}.usage_limit_policies(id) ON DELETE CASCADE;

--
-- Name: workload_run_executions workload_run_executions_run_id_fkey; Type: FK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE ONLY {{SCHEMA}}.workload_run_executions
    ADD CONSTRAINT workload_run_executions_run_id_fkey FOREIGN KEY (run_id) REFERENCES {{SCHEMA}}.workload_runs(id);


--
-- Privileges the historical chain removed from PUBLIC
--

REVOKE ALL ON FUNCTION {{SCHEMA}}.merge_legacy_user_usage(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION {{SCHEMA}}.repair_settled_usage_rollups(timestamptz, timestamptz) FROM PUBLIC;
REVOKE ALL ON FUNCTION {{SCHEMA}}.ensure_usage_partition(timestamptz) FROM PUBLIC;
REVOKE ALL ON FUNCTION {{SCHEMA}}.record_usage_batch(jsonb) FROM PUBLIC;
REVOKE ALL ON FUNCTION {{SCHEMA}}.relocate_usage_partition(timestamptz) FROM PUBLIC;
REVOKE ALL ON FUNCTION {{SCHEMA}}.guard_usage_identity() FROM PUBLIC;
REVOKE ALL ON FUNCTION {{SCHEMA}}.backfill_token_usage_team_attribution() FROM PUBLIC;
REVOKE ALL ON FUNCTION {{SCHEMA}}.fold_team_rollup_buckets(bigint) FROM PUBLIC;
REVOKE ALL ON TABLE {{SCHEMA}}.usage_event_identities FROM PUBLIC;
REVOKE ALL ON TABLE {{SCHEMA}}.usage_workload_labels FROM PUBLIC;

--
-- token_usage monthly partitions: the current and the next UTC month
--

DO $partitions$
DECLARE
    m    date := date_trunc('month', now())::date;
    stop date := (date_trunc('month', now()) + interval '2 months')::date;
BEGIN
    WHILE m < stop LOOP
        EXECUTE format(
            'CREATE TABLE {{SCHEMA}}.%I PARTITION OF {{SCHEMA}}.token_usage FOR VALUES FROM (%L) TO (%L)',
            'token_usage_y' || to_char(m, 'YYYY') || 'm' || to_char(m, 'MM'),
            m, (m + interval '1 month')::date);
        m := (m + interval '1 month')::date;
    END LOOP;
END
$partitions$;

--
-- token_usage CHECK constraints added NOT VALID after the partitions exist, so
-- every partition inherits them NOT VALID too (existing rows are not scanned)
--

--
-- Name: token_usage token_usage_agent_shape; Type: CHECK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE {{SCHEMA}}.token_usage
    ADD CONSTRAINT token_usage_agent_shape CHECK ((((agent_id IS NULL) AND (agent_type IS NULL) AND (agent_revision IS NULL)) OR ((agent_id IS NOT NULL) AND (agent_type IS NOT NULL) AND (agent_revision IS NOT NULL) AND (agent_id ~ '^(claude_code|codex|opencode|custom:[0-9a-f]{16})$'::text) AND (agent_type =
CASE
    WHEN (agent_id ~~ 'custom:%'::text) THEN 'custom'::text
    ELSE agent_id
END) AND (agent_revision > 0)))) NOT VALID;


--
-- Name: token_usage token_usage_cost_basis_check; Type: CHECK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE {{SCHEMA}}.token_usage
    ADD CONSTRAINT token_usage_cost_basis_check CHECK ((cost_basis = ANY (ARRAY['unknown'::text, 'per_source_estimate'::text, 'catalog_estimate'::text, 'fallback_estimate'::text, 'committed_charge'::text, 'not_billed_shadow'::text, 'not_billed_bypass'::text, 'byok_internal'::text]))) NOT VALID;


--
-- Name: token_usage token_usage_workload_class_shape; Type: CHECK CONSTRAINT; Schema: {{SCHEMA}}; Owner: -
--

ALTER TABLE {{SCHEMA}}.token_usage
    ADD CONSTRAINT token_usage_workload_class_shape CHECK (((workload_class IS NULL) OR (workload_class ~ '^[a-z0-9][a-z0-9._:/-]{0,63}$'::text))) NOT VALID;


--
-- Seed data a fresh install needs
--

-- Allowed billing-attempt state transitions (the state machine's edge table).
INSERT INTO {{SCHEMA}}.billing_attempt_transitions (from_state, to_state, rule) VALUES
    ('CREATED',           'ADMITTED',          'AT-6'),
    ('CREATED',           'CANCELLED',         'AT-32 K1/K12'),
    ('LIMIT_RESERVED',    'ADMITTED',          'AT-6'),
    ('LIMIT_RESERVED',    'CANCELLED',         'AT-32 K1/K12'),
    ('ADMITTED',          'DISPATCHING',       'AT-7'),
    ('ADMITTED',          'CANCELLED',         'AT-32 K3'),
    ('DISPATCHING',       'PROVIDER_ACCEPTED', 'AT-7'),
    ('DISPATCHING',       'UNCERTAIN',         'AT-8'),
    ('PROVIDER_ACCEPTED', 'SETTLING',          'AT-23'),
    ('PROVIDER_ACCEPTED', 'SETTLED',           'AT-17'),
    ('PROVIDER_ACCEPTED', 'UNCERTAIN',         'AT-9'),
    ('SETTLING',          'SETTLED',           'AT-24'),
    ('SETTLING',          'UNCERTAIN',         'AT-34'),
    ('UNCERTAIN',         'SETTLED',           'AT-34');

-- Singleton reconcile watermark.
INSERT INTO {{SCHEMA}}.billing_reconcile_watermark (id) VALUES (true);

-- Platform team kinds (organization_id NULL).
INSERT INTO {{SCHEMA}}.team_kinds (id, key, label, description, sort_order) VALUES
    (1, 'department',     'Department',     'Top of a structure branch. Usually holds sub-departments or teams, plus its leads as direct members.', 10),
    (2, 'sub_department', 'Sub-department', 'A grouping inside a department. Rolls its teams'' usage up to the department.', 20),
    (3, 'team',           'Team',           'Where people usually sit and where API keys are attributed. Can still have sub-teams.', 30);
SELECT pg_catalog.setval('{{SCHEMA}}.team_kinds_id_seq', 3, true);

-- tokamak-1-preview: Tokamak's own in-house model. The provider has no upstream
-- to sync, so it is seeded inactive; the model row carries the admin-editable
-- rate (micro-USD per 1K tokens: $0.25/1M prompt, $1.25/1M completion).
INSERT INTO {{SCHEMA}}.providers (id, public_id, display_name, kind, category, active)
VALUES (1, 'prov_tokamakinhouse', 'Tokamak (in-house)', 'custom', 'llm', false);
SELECT pg_catalog.setval('{{SCHEMA}}.providers_id_seq', 1, true);

INSERT INTO {{SCHEMA}}.provider_models
    (id, provider_id, public_id, kind, model_public_id, model_display_name,
     provider_original_model_id, category, pricing, active)
VALUES (1, 1, 'pmdl_tokamak1preview', 'custom', 'tokamak-1-preview', 'Tokamak 1 Preview',
        'tokamak-1-preview', 'Chat',
        '{"lines": [{"unit": "per_1k_prompt_tokens", "currency": "USD", "amount_micro_usd": 250}, {"unit": "per_1k_completion_tokens", "currency": "USD", "amount_micro_usd": 1250}]}'::jsonb,
        true);
SELECT pg_catalog.setval('{{SCHEMA}}.provider_models_id_seq', 1, true);
