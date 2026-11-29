# Billing activation runbook

The procedure for turning billing on: the flags-off deploy, the
per-org rollout, the canary, the rollback, and the disaster drill that has to
pass before real money moves.

This is plan §9 made executable. Read [billing.md](./billing.md) for the knobs
and the alert vocabulary; this page assumes them.

Before activation, install the
[negative catalog-margin alert](./billing-settlement-observability.md#4-negative-catalog-margin)
in the deployment's rule manager, verify core's two margin counters are scraped,
and attach a synthetic firing test to the activation record. The local Docker
monitoring profile loads the rule; production rule installation and notification
routing are separate deployment steps. This alert does not resolve the
usage-maintenance boundary or payment-provider activation gates below.

> **Two prerequisites gate everything below.** The DB restore/replay drill
> (§9) must have been rehearsed **before real funds**, and the ENFORCED canary
> (§7) must have passed **before any customer activation**. Neither is a
> formality: the first is the only rehearsal of the worst day, and the second is
> the only test of the production topology.

---

## 1. What ships, and in what state

Billing is two halves that meet at the contract package and at the wire.

**The money half (`services/billing`):** the wallets / grants / ledger / authorizations schema and domain, the internal money API and `GET /v1/billing/credits`, Stripe deposits with the inbox, purchase operations and the ops surface, disputes with the freeze and the explicit debt account, and full-only unused refunds.

**The metering half (core + web):** the billing-subject and billability contract, key classes, mandatory org binding, org lifecycle facts, the core foundation (precision, `execution_id`, attempts, route conformance), live admission (CreditGate, the truth table, ceilings, the breaker), the internal status contract, settlement with the resolution outbox and reconciler, `usage.cost` / `/v1/generation` / the credits surfaces, and the web UI.

A fresh install gets the whole schema from each service's `000001_baseline` migration, including the usage-maintenance boundary installer of section 2. The migration numbers cited below (`000064`, `000077`, `000079`, `000080`, `000081`, `000087`, …) are the historical names of that boundary and rollup work; they matter when you read an older database's history, and are not files in the current tree.

**Everything lands flags-off.** `TOKAMAK_BILLING_MODE=DISABLED` is the default
and no deployment sets otherwise until §5.

### 1.1 CLOSED: `tokamak.billing.subject_id` is minted; the ratification question is recorded

**Status: CLOSED as a blocker (verified on the live stack 2026-09-02).** An earlier
revision of this section reported that nothing minted the payer claim and that
every customer-facing `/v1/billing/*` route answered `503 principal_provisioning`.
That was true when the two chains were first run together and is no longer true
on `main`. What changed, where it lives, and what was observed:

- **The gateway mints the claim.** `delegation.MintRequest.BillingSubjectID`
  becomes the `tokamak.billing.subject_id` claim in
  `gateway/internal/delegation/minter.go`. The gateway fills it from auth's
  identity response (`identityResponse.BillingSubjectID` in
  `gateway/internal/server/server.go`), with **no fallback** to the numeric
  `tokamak.principal.organization_id` — BS-3 / PB-8 still hold: an absent
  subject means "unbound", never "guess the org".
- **Auth sources the value from its `organizations.public_id`.** For a session
  credential it is `sessionBillingSubject`
  (`auth/internal/repository/postgres/store.go`): the active org's `public_id`,
  and only while the caller still holds an ACTIVE membership in a non-archived,
  non-deleted org — a former member cannot keep charging an org they left. For an
  API key it is the key's immutable `billing_subject_id` (PB-2), with the bound
  org's `public_id` as the read for keys bound before the column existed.
- **Observed:** `GET /v1/billing/credits` → `200` through the gateway with a
  session bearer; `/v1/billing/ping` → `200`. The deposit routes answer `404`
  only when billing has no Stripe key configured (presence gates mounting — R12),
  which is a configuration fact, not this defect.

**The ratification question, answered honestly rather than assumed.** The
earlier text asked: *whose `public_id` is the billing subject — core's or auth's?*
A0 D1 makes it the CORE organization's `public_id` (BS-1, minted once, immutable).
What the gateway actually mints is **auth's copy** of that value. The two are
equal by construction of the outbox mirror, not by a shared table:

- core mints `public_id` exactly once on INSERT and never rewrites it;
- every org write enqueues an `org.upsert` event whose payload carries `public_id`,
  and auth's `SyncOrganizationMirror` (`auth/internal/repository/postgres/org_sync.go`)
  upserts it with `public_id = EXCLUDED.public_id` — so a mirror row that ever
  disagreed is overwritten by the next sync of that org;
- core's own admission path does not consult auth at all: it resolves numeric org
  id → `public_id` from its own table (`core/internal/infra/billing/subject_resolver.go`).

**What would break if they diverged.** The gateway-borne customer surface
(balance, deposits, history, receipts) would read and fund the wallet auth
names, while admission and settlement — which go core → billing directly with
a service token — would authorize and debit the wallet core names. A customer
would top up a wallet their inference never draws from, and their inference
would be refused for insufficient credit against a wallet nobody can see. No
money would be lost, but every dollar would be in the wrong place. The
personal-org handshake has a check at exactly one moment — auth's PP-3
activation read-back refuses `subject_divergence` if the driver-reported
subject disagrees with the mirror — and ordinary organizations have no
continuous check at all.

How divergence could arise, given the mechanism above: a hand-edit of either
table, or an `org.upsert` for a renamed/archived org that never delivered
(the outbox is retrying and records permanent rejections in
`auth_sync_outbox.last_error`, so a stuck row is visible). It cannot arise from
normal operation, because the value is written once and mirrored verbatim.

**What remains open (not a launch blocker):** a periodic reconciliation that
compares `public_id` across core's and auth's `organizations` tables and pages
on any mismatch. Until it exists, the check is manual:

```sql
-- core (llm_api) vs auth (tokamak_auth) on the same instance
SELECT c.id, c.public_id AS core_public_id, a.public_id AS auth_public_id
FROM llm_api.organizations c
FULL OUTER JOIN tokamak_auth.organizations a ON a.id = c.id
WHERE c.public_id IS DISTINCT FROM a.public_id;
```

An empty result is the ratification holding in practice. **Owner of the
reconciliation job:** A0 follow-up. **Gate:** none — §4 (funding UI live)
is unblocked by this section.

---

## 2. The usage-maintenance role boundary

**Do this before the metering half serves production traffic.** `token_usage` and
its two rollups are a financial record guarded by triggers that open on a
transaction-local declaration (`tokamak.usage_rollup_write`) — and the declaration
alone is a bearer flag. Any session with the runtime role could set it, and
the guards, their conservation log and the tables were all owned by that same role.

**The declaration guard is a hard error, not a silent skip.** Both halves —
`token_usage_rollup_insert_is_derived()` on `INSERT` and
`token_usage_rollup_key_frozen()` on `UPDATE` — `RAISE EXCEPTION` when a rollup
write is undeclared or reduces a total, which aborts the caller's transaction. So
an aggregate that is missing rows is **never** explained by that guard quietly
dropping them: either the write was refused loudly, or the write was never
attempted. (A settlement's own row missing both aggregates — plan finding B2 — is the
second case: `CreateForSettlement` writes `token_usage` and touches no rollup
itself, so no guard fires. The `token_usage_settled_rollup_fold` trigger closes
it.)

The schema ships the half a
migration can ship: a `SECURITY DEFINER` merge procedure, a declaration that is only
honoured inside its owner's execution context, the installer/uninstaller and the
report — and, in the same file, the conversion of `record_usage_batch(jsonb)` to
`SECURITY DEFINER` with a function-scoped `SET tokamak.usage_rollup_write = 'on'` (attached best-effort: a migration role without `SET ON PARAMETER` completes with a `WARNING` and no attachment, and the runtime writer's own `SET LOCAL` carries the declaration).
That conversion is the precondition for the revoke: once the hot-path writer runs as
the owner, the boundary can take **all** rollup DML away from the runtime role and the
request path still records usage. **The role does not exist until a DBA creates
it**, and a migration running as the application role cannot create a role it is not
allowed to become.

### 2.1 Check where you are

```sql
SELECT * FROM llm_api.usage_maintenance_boundary('<runtime role>');
SELECT llm_api.usage_maintenance_boundary_installed('<runtime role>');
```

`false` means the boundary is not installed. That is the expected state of a
fresh deployment and it is **not** a reason to delay the C-chain — but it is a
reason not to call the settlement migration released.

**Gate on the predicate, never on a migration number.** `SELECT
llm_api.usage_maintenance_boundary_installed('<runtime role>')` asks the live
catalog whether the boundary is actually there; a ledger check ("the boundary
migration has applied") answers a different question and answers it wrongly in
both directions — the schema applies on every database and leaves the boundary
*uninstalled* (the DBA step is what installs it), and §2.3's migration window
deliberately uninstalls it while the ledger still shows it applied.

### 2.2 Install it

Run as a role that is a member of the new owner and can `ALTER` the four usage
tables — a superuser, or `rds_superuser` on RDS.

```sql
-- 1. The owner. NOLOGIN: nothing ever connects as it; it exists to be a
--    privilege boundary, and a role that can log in is one more credential.
--    It needs CREATE on the schema, because ALTER … OWNER TO requires the
--    incoming owner to be able to create there.
CREATE ROLE tokamak_usage_maintenance NOLOGIN;
GRANT USAGE, CREATE ON SCHEMA llm_api TO tokamak_usage_maintenance;
-- The runtime needs USAGE on the schema it no longer owns, or every table grant
-- below is unreachable. The installer grants it too; stating it here means the
-- ordering is visible rather than implied.
GRANT USAGE ON SCHEMA llm_api TO <runtime role>;

-- 2. TAKE SCHEMA DDL AWAY FROM THE RUNTIME. This is the step that is easy to
--    skip and that the rest depends on. A schema's OWNER may DROP anything in
--    it whoever owns the object, so leaving the schema with the runtime makes
--    the table transfers below decoration. And CREATE on the schema lets the
--    runtime shadow an unqualified reference inside a SECURITY DEFINER guard,
--    or pre-create an OVERLOAD of one that the installer would then hand to the
--    maintenance owner and mark SECURITY DEFINER.
--
--    This is what makes the migration role a SEPARATE role from the runtime —
--    see §2.3. The installer refuses rather than doing it for you, because
--    taking DDL away from a service that migrates itself on boot is a
--    deployment decision with a blast radius far outside this boundary.
ALTER SCHEMA llm_api OWNER TO <ddl role>;
REVOKE CREATE ON SCHEMA llm_api FROM <runtime role>;

-- 3. The runtime must NOT be able to BECOME the owner, be a superuser, or be
--    able to create roles. Verify rather than assume — the installer refuses on
--    each of these, and each would make every check below vacuous:
SELECT rolname, rolsuper, rolcreaterole,
       pg_has_role(rolname, 'tokamak_usage_maintenance', 'MEMBER') AS can_set_role
  FROM pg_roles WHERE rolname = '<runtime role>';
--    All three must be false. `MEMBER`, not `USAGE`: a NOINHERIT membership —
--    or PostgreSQL 16's `GRANT … WITH INHERIT FALSE, SET TRUE` — reads as
--    no-USAGE while still permitting SET ROLE.

--    And no role the runtime can BECOME may be maintenance-capable either. Ask
--    the boundary rather than eyeballing it — this catches the predefined roles
--    a DBA grants without thinking about this feature at all, `pg_write_all_data`
--    most of all: it writes every table in the cluster, so a runtime holding it
--    walks around the whole boundary.
SELECT r.rolname, llm_api.usage_maintenance_capability(r.rolname)
  FROM pg_roles r
 WHERE r.rolname <> '<runtime role>'
   AND pg_has_role('<runtime role>', r.oid, 'MEMBER')
   AND llm_api.usage_maintenance_capability(r.rolname) IS NOT NULL;
--    Must return no rows. The installer refuses while it does, and names them.

-- 4. One call.
SELECT llm_api.install_usage_maintenance_boundary(
    'tokamak_usage_maintenance', '<runtime role>');

-- 5. It verifies itself and names the failing check if it cannot, but check
--    anyway; this is what a deploy gate reads.
SELECT llm_api.usage_maintenance_boundary_installed('<runtime role>');  -- true
SELECT * FROM llm_api.usage_maintenance_boundary('<runtime role>');     -- all true
```

The installer moves the four tables and every guard function to the owner, makes
the aggregate-writing trigger functions `SECURITY DEFINER` under it with
`search_path = pg_catalog, pg_temp` and no PUBLIC execute, and revokes: `DELETE`
and `TRUNCATE` on `token_usage`, and **all** DML — table-level *and*
column-level — on `token_usage_5min`, `token_usage_daily` and
`token_usage_rollup_folds`. The runtime keeps `SELECT`/`INSERT`/`UPDATE` on
`token_usage` (the hot path inserts, and the settlement seals in the same
statement that writes the charge), `SELECT` on the aggregates and the fold log,
`EXECUTE` on the merge procedure, and `EXECUTE` on `record_usage_batch(jsonb)`.

**How many functions the installer converts, and don't count from memory.** The
inventory is in the database:

```sql
SELECT unnest(llm_api.usage_maintenance_definer_functions());
```

`000080` shipped four entries — `merge_legacy_user_usage(text,text)` plus the three
trigger writers `update_token_usage_5min()`, `update_token_usage_daily()` and
`correct_token_usage_rollups()`. `000087` added a fifth,
`token_usage_settled_rollup_fold()`. (`update_token_usage_5min()` and
`update_token_usage_daily()` have no trigger attached any more: `000064` dropped
their triggers and their bodies, `000076` re-created the bodies, and they stay in
the inventory so a re-attached trigger cannot arrive as a `SECURITY INVOKER` one.)

`record_usage_batch(jsonb)` is owner-executed too, but is deliberately **not** in
that inventory: it is declared `SECURITY DEFINER` in `000080`/`000081` itself, and
the runtime calls it directly, so it must keep an `EXECUTE` grant that the
inventory's `REVOKE … FROM PUBLIC` pass exists to remove. It is instead covered by
`usage_maintenance_guard_functions()` — ownership, the pinned `search_path`, and the
no-unexpected-overload gate.

> **Gap worth knowing before you read the report as a green light.** Since `000080`,
> `record_usage_batch(jsonb)` is the only writer of `token_usage` on the request
> path — but `hot_path_intact` checks the runtime's `EXECUTE` on
> **`merge_legacy_user_usage`**, not on `record_usage_batch`. The installer grants
> the latter, and nothing in the report re-checks it. So a later `REVOKE EXECUTE ON
> FUNCTION llm_api.record_usage_batch(jsonb)` leaves every check green while every
> usage write fails. Add it to whatever you monitor:
>
> ```sql
> SELECT has_function_privilege(
>     '<runtime role>', 'llm_api.record_usage_batch(jsonb)', 'EXECUTE');  -- true
> ```

**What the report checks, and why each one is there.** Read it once, so that when
it goes false you know what it is telling you.

| Check | Fails when |
|---|---|
| `merge_procedure_installed` | the merge procedure is missing (the boundary schema is not applied) |
| `runtime_holds_no_maintenance` | the runtime can still perform a maintenance verb — including as a superuser, which bypasses every privilege check and would make the rest of the report vacuous |
| `runtime_cannot_assume_owner` | the runtime can reach the owner's context — by membership, or by holding `CREATEROLE` and granting itself the owner |
| `runtime_is_not_the_owner` · `runtime_cannot_assume_owner` | the runtime can execute in the owner's context |
| `no_assumable_role_holds_maintenance` | some *third* role the runtime can `SET ROLE` into is itself maintenance-capable — a superuser, a `CREATEROLE` holder, a schema owner, a role holding DML on any of the four tables, or one that may set `session_replication_role`. `GRANT escalator TO runtime WITH INHERIT FALSE, SET TRUE` inherits nothing and can still `SET ROLE`, which is why this is asked with `MEMBER` and not `USAGE` |
| `usage_tables_owned_by_boundary` | §2.2 step 2 was skipped, so the tables are not owned by the boundary role |
| `runtime_holds_no_maintenance` | a maintenance verb came back — **including at column level**, which `has_table_privilege` cannot see, so this is the check that catches a well-meaning `GRANT UPDATE (user_id) …` added months later |
| `usage_tables_owned_by_boundary` · `usage_guards_present_and_owned` | ownership drifted, or a guard was dropped |
| `no_unexpected_guard_overloads` | somebody created a function wearing a guard's name |
| `owner_executed_functions_are_pathsafe` | one of the entries in `usage_maintenance_definer_functions()` — **five** after `000087`: the four trigger writers and the merge procedure — lost `SECURITY DEFINER`, lost its pinned `search_path`, or gained a PUBLIC execute grant. The check compares a catalog count against `array_length(…)`, so it also fails when a listed function is *absent* |
| `usage_guard_triggers_intact` | a guard trigger was dropped, disabled, re-enabled as ORDINARY rather than `ALWAYS` (an ordinary trigger stops firing under `session_replication_role = 'replica'`), rebound to a different event, or given a `WHEN` clause — an enabled `AFTER INSERT WHEN (false)` trigger of the right name and function satisfies "it exists" completely while never running on the verb it guards |
| `no_unexpected_usage_triggers` | something else is attached to a protected table. A trigger needs only the table's `TRIGGER` privilege plus `EXECUTE` — **not** schema `CREATE` — and PostgreSQL runs it with the privileges of whoever MODIFIES the table, so it executes inside the maintenance owner's context every time a definer writer touches the aggregate |
| `runtime_holds_no_maintenance` · `guard_signatures_are_distinct` · `merge_declares_the_window` | the single capability predicate disagrees with the granular checks; the guard list repeats a signature; the merge procedure lost its window declaration |
| `hot_path_intact` | the boundary was drawn one verb too wide and the request path is broken — including a lost `EXECUTE` on `record_usage_batch(jsonb)`, the hot-path writer, which the report only started checking in `000088` |

### 2.3 The cost, and the migration window

**Once installed, core's `AUTO_MIGRATE` can no longer `ALTER` those four
tables.** A migration that touches them fails as the runtime role. Two ways out;
pick one and write it down:

- **Preferred:** run migrations as a dedicated DDL role that *is* a member of
  `tokamak_usage_maintenance`, while the runtime role is not. The boundary is
  never off.
- **Otherwise**, bracket the window:

  ```sql
  -- The uninstaller GRANTS CREATE on the schema back to the runtime. It has to:
  -- `ALTER TABLE … OWNER TO r` and `ALTER FUNCTION … OWNER TO r` both require r
  -- to hold CREATE there, so without it a non-superuser DBA fails on the first
  -- statement — against exactly the arrangement step 2 sets up.
  SELECT llm_api.uninstall_usage_maintenance_boundary(
      'tokamak_usage_maintenance', '<runtime role>');   -- raises a WARNING, on purpose

  -- deploy; core migrates on boot

  -- Closing the window means taking CREATE away again. The installer refuses
  -- while it is held, and names this command.
  REVOKE CREATE ON SCHEMA llm_api FROM <runtime role>;
  SELECT llm_api.install_usage_maintenance_boundary(
      'tokamak_usage_maintenance', '<runtime role>');
  SELECT llm_api.usage_maintenance_boundary_installed('<runtime role>');  -- true
  ```

  The uninstall raises a `WARNING` naming what is off. A boundary that is quietly
  absent is worse than one that was never installed, because the report still
  exists and nobody re-reads it.

**A migration that touches the four tables should tell you this itself.** Open it
with a preflight that reads `token_usage`'s owner and, if the boundary is
installed, raises with the uninstall/re-install sequence above rather than failing
on `must be owner of function correct_token_usage_rollups`; the two bare PostgreSQL
errors describe the symptom and not the cure.

> ### Do not recreate `record_usage_batch` from an old definition
>
> `CREATE OR REPLACE FUNCTION` replaces the **whole** definition — body and
> function-level `SET` options together. The current `record_usage_batch(jsonb)`
> must (a) list `credential_source` and `pool_credential_id` in its `INSERT` column
> list and `jsonb_to_recordset` row type — `jsonb_to_recordset` silently drops keys
> it was not told about, so an older body writes those columns as `NULL` with no
> error — and (b) carry `SET "TimeZone" = 'UTC'`, so the daily bucket key does not
> follow the session's time zone (on a non-UTC cluster a 02:00Z row would land in
> the previous day's bucket, where UTC-window readers never look). Any
> replacement must restate both. Check after touching it:
>
> ```sql
> -- must list credential_source and pool_credential_id, and end with a
> -- `SET TimeZone TO 'UTC'` in proconfig
> SELECT pg_get_functiondef('llm_api.record_usage_batch(jsonb)'::regprocedure);
> SELECT proconfig FROM pg_proc
>  WHERE oid = 'llm_api.record_usage_batch(jsonb)'::regprocedure;
> ```

### 2.4 Handoff

Owner: **DBA / infra**. Not shippable in a migration; see
[microservices.md § the usage-maintenance window](../architecture/microservices.md#the-usage-maintenance-window--a-release-dependency).

---

### 2.5 Repairing the usage rollups as the maintenance owner

A database that settled requests under older code can carry five-minute and
daily buckets that are **short of their own sealed source rows** — the
settlement's row never folded, so the customer saw each charge in the request
list and never in the Spend total. The reconciler reports that condition as a
`B2` inconsistency, and the schema carries the two SQL verbs for it:
`settled_usage_rollup_shortfall(from, to)` (read-only) and
`repair_settled_usage_rollups(from, to)` (adds the shortfall back; idempotent;
never shrinks a bucket).

**Once the boundary is installed the runtime cannot run the repair**, and neither
verb is a route. The tool is `cmd/repair_settled_usage_rollups`, and it must run
**as the usage-maintenance owner**: either connect as that role, or connect as
the DDL role that is a member of it and pass `-set-role`, which issues `SET ROLE`
before anything runs. Dry run first — it is the default:

```bash
# list the shortfall in the window; writes nothing
go run ./services/core/cmd/repair_settled_usage_rollups \
    -dsn "$DDL_DSN" -schema llm_api \
    -from 2026-01-01T00:00:00Z -to 2026-09-01T00:00:00Z \
    -set-role tokamak_usage_maintenance

# repair, then re-read the window; the second list must be empty
go run ./services/core/cmd/repair_settled_usage_rollups \
    -dsn "$DDL_DSN" -schema llm_api \
    -from 2026-01-01T00:00:00Z -to 2026-09-01T00:00:00Z \
    -set-role tokamak_usage_maintenance -apply
```

Before the boundary is installed the single deployment role can run it without
`-set-role`. A run that reports a remaining shortfall after `-apply` is a run to
read, not to repeat: the verb adds a positive delta, so a second pass over the
same window computes zero.

## 3. The flags-off deploy

Deploy all four services with billing consulted by nothing.

```
# core
TOKAMAK_BILLING_MODE=DISABLED
TOKAMAK_BILLING_URL=http://tokamak-billing:8093
TOKAMAK_BILLING_SERVICE_TOKEN=<minted>
TOKAMAK_BILLING_RECONCILE_ENABLED=false

# billing
TOKAMAK_BILLING_DB_DSN=...
TOKAMAK_BILLING_INTERNAL_TOKENS=<the same secret core holds>
TOKAMAK_BILLING_OPS_TOKENS=<separate>
TOKAMAK_BILLING_STRIPE_SECRET_KEY=          # EMPTY. No deposit surface yet.
TOKAMAK_BILLING_DEPLOYMENT_BAND=test

# gateway
TOKAMAK_BILLING_URL=http://tokamak-billing:8093
```

**With `MODE=DISABLED` the admission gate performs one predicate call and one
execution-id mint, writes no attempt row, contacts no peer, and the request path
behaves exactly as it did before billing existed.** That is the whole safety
story of this step.

Verify:

- [ ] All four services report `/readyz` healthy. Billing's `/readyz` fails on an
      unreachable DSN **and** on a schema whose migration ledger is missing or
      empty — a replica that cannot serve money traffic must not receive it.
- [ ] `GET /v1/billing/ping` through the gateway returns 200 with a valid token
      and 401 without. This isolates the gateway→billing auth chain from every
      money concern; a failure here is a JWKS or audience problem, not a wallet
      one.
- [ ] `GET /v1/billing/credits` provisions a wallet and returns zeros.
- [ ] The three core loops are running and inert. Their log lines appear; the
      gauges read zero (`tokamak_billing_reconcile_inconsistent` reads `-1`,
      which is correct: no pass has run).
- [ ] No inference request changed shape. Run the frozen-API pin and the SSE
      flush check against the live gateway:
      ```
      GATEWAY_URL=https://<gateway> bash tokamak-services/scripts/ci/frozen-api-pin.sh
      GATEWAY_URL=https://<gateway> bash tokamak-services/scripts/ci/sse-flush-test.sh
      ```
- [ ] Dashboards and alert rules are live **now**, while everything reads zero.
      An alert first seen on activation day is an alert nobody has calibrated.

> **Why these two checks are staging-only, and what has actually been run.**
> Both scripts drive a *live gateway*, so neither can be satisfied from a
> developer checkout — they are listed here rather than in CI for that reason.
> What has been verified in-repo, and what it does and does not cover:
>
> | Verified in-repo | Still owed to this checklist |
> |---|---|
> | Every handler's response shape, via the frozen-API handler lint and the golden shape tests (stream and non-stream, per dialect) | That the *deployed* gateway serves those shapes — proxy buffering, header rewriting and TLS termination are outside the Go tests |
> | SSE framing: one final usage frame, `[DONE]` preserved, CRLF and whitespace boundaries, no sentinel mid-event | That flushing survives the real reverse-proxy chain end to end |
>
> A local compose bring-up was attempted for this branch and abandoned
> deliberately: on a host already running another stack, `api-db` resolved to
> two containers on the shared network, and forcing the point risked the
> unrelated stack. Run these two scripts on staging, where the gateway is the
> only one, before ticking the boxes above.

---

## 4. Funding UI live

Now, and only now, give billing a payment credential.

```
TOKAMAK_BILLING_STRIPE_SECRET_KEY=sk_test_...     # test band first
TOKAMAK_BILLING_DEPLOYMENT_BAND=test
TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET=whsec_...
TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS=<≥32 chars>
TOKAMAK_BILLING_CHECKOUT_RETURN_BASE_URL=https://<gateway>
TOKAMAK_BILLING_CHECKOUT_APP_RETURN_URL=https://<web>/settings/billing
```

The band is verified against the key prefix at boot and a mismatch is fatal in
both directions.

Seed a fee schedule before the first purchase — a currency with no covering
schedule is a **refusal**, never a default, so a missing row is a 503 on every
purchase rather than a mispriced one.

**§4.7 permits funding ahead of enforcement**, and that is the point of doing it
here: an org may deposit while `DISABLED` or `SHADOW`, so nobody is enrolled into
enforcement with an empty wallet.

Verify:

- [ ] `GET /v1/billing/credits` carries `currency` and a `purchase` object. If
      `purchase` is absent, the fee schedule is missing and the web form will
      correctly refuse to quote.
- [ ] A test-mode purchase completes end to end: create → hosted checkout →
      return leg → webhook → credited exactly once. Then **replay the webhook**
      and confirm it is still credited exactly once.
- [ ] `GET /v1/billing/deposits` lists it.
- [ ] An unpaid/abandoned session credits nothing, and the scanner reaches a
      terminal state on it without crediting.
- [ ] An **authenticated** `/v1/billing/*` response carries
      `X-Tokamak-Organization-Id`, and it names the org the caller believes it is
      acting as. It is deliberately **absent** on three shapes and none of them
      is a fault: the public checkout callbacks and the Stripe webhook (there is
      no acting organization — the credential is a capability or a signature),
      an error raised before the delegation token is minted (nothing has been
      resolved yet), and a platform-scoped route (which mints with no org
      attribution at all, and "0" would be a value a client had to interpret).

**No real card funds before B4a is deployed** — dispute ingestion, freeze and
the debt account. Taking money you cannot correctly reverse is the one
irreversible mistake on this page.

---

## 5. Per-org SHADOW, from a declared cutoff

```
TOKAMAK_BILLING_MODE=SHADOW          # the CEILING. An org billing calls
                                     # ENFORCED is observed, never charged.
TOKAMAK_BILLING_RECONCILE_ENABLED=true
```

Then move the chosen orgs to `SHADOW` in billing, each **from a declared
cutoff**. Pre-enrolment usage is never charged; attempts admitted before the
boundary stay SHADOW.

`MODE=SHADOW` is a ceiling and not an assertion: it caps whatever billing says
per org. It is what makes the soak safe to run with real activation states
underneath.

Verify:

- [ ] Attempt rows appear for enrolled orgs, with `admission_kind=SHADOW`.
- [ ] `billing_shadow_observations` fills with counterfactual charges — what the
      org *would* have been charged. That table is the soak's whole output.
- [ ] **No** `billing_charge_outbox` rows are produced for SHADOW attempts.
      SHADOW resolves to an observation and is never debited later; a CAPTURE
      envelope from a SHADOW attempt is a bug, not a backlog.
- [ ] Latency: the admission RTT is on the request path. Measure p99 against the
      pre-billing baseline. This is the number that decides whether spending
      buckets (phase 2) are needed.

---

## 6. ≥1 week of green reconciliation at the watermark

This is a **gate**, not an observation window.

- [ ] `tokamak_billing_reconcile_inconsistent` has been `0` — not `-1` — for
      **seven consecutive days**.
- [ ] The watermark **advanced** across that window. Record its value at the
      start and the end. The reconciler only advances past rows it proved
      consistent, so a pinned watermark with a flat inconsistency count is
      "stuck on the same row", not "stable". A green gauge with a frozen cursor
      is a failed gate.
- [ ] `tokamak_billing_charge_outbox_dead_lettered` is `0`, and
      `tokamak_billing_charge_outbox_oldest_seconds` never sustained a value
      beyond the dispatch backoff.
- [ ] `tokamak_billing_attempts_uncertain` returned to `0` after any spike, and
      each spike has an explanation.
- [ ] `tokamak_billing_breaker_work_pending` is `0`. Every row in it is a route
      that may be mispriced and is still serving; enrolling customers over an
      undrained breaker backlog enforces prices nobody has checked.
- [ ] Compare the shadow observations against the pre-billing cost figures for
      the same orgs and period. A systematic gap is a pricing bug that
      enforcement would turn into money.

**Record the numbers.** "It looked fine" is not the artefact this gate produces.

---

## 7. The internal ENFORCED canary

**Production topology. An org you own. Before any customer.**

```
TOKAMAK_BILLING_MODE=AUTHORITY      # billing's per-org answer is used verbatim
```

Move **one internal org** to `ENFORCED` via the two-phase transition in §8. Every
other org stays `DISABLED` or `SHADOW`, and `AUTHORITY` is what makes that
per-org distinction real rather than capped.

Then run the four cases deliberately. Not by waiting for them.

### 7.1 Insufficient balance

Spend the canary wallet to near zero and issue a request that cannot be
authorized.

- [ ] `402 insufficient_credit`, with `balance_url` and `top_up_url`.
- [ ] Free models still served while `ledger_balance ≥ 0`, no debt, not frozen.
- [ ] Deposit → the same request succeeds, with no restart and no cache flush.
- [ ] Force debt (a test-mode chargeback): free models now refuse **402** too, and
      a deposit repays the debt **before** it becomes spendable grant.

### 7.2 Outbox delay

Make billing unreachable from core's dispatcher — a network policy, not a
shutdown; the admission path must keep working so you are testing delivery and
not availability.

- [ ] Requests keep being authorized and settled. Settlement is a core
      transaction and does not depend on delivery.
- [ ] `charge_outbox_pending` and `charge_outbox_oldest_seconds` rise and page.
- [ ] Restore connectivity: the backlog drains, and each resolution is applied
      **exactly once** despite redelivery.
- [ ] Drive one row to the DLQ. Then repair it through the audited route:
      `GET /v1/admin/billing/settlements/{execution_id}` then
      `POST .../repair {"action":"redrive","reason":"canary drill"}`. Confirm the
      audit row names the operator, and that a **delivered** resolution refuses
      repair.

### 7.3 Billing restarts

- [ ] Restart billing mid-request. The in-flight request either completes or
      fails **closed** with `503 billing_unavailable, retryable` — never served
      unbilled.
- [ ] Restart billing between authorize and settle. The hold survives; the
      settlement finds it; no double capture.
- [ ] Kill core mid-settlement. The finalizer resolves the attempt once, from the
      child record, recorded as `PARTIAL` evidence (no provider in this build is
      queryable).
- [ ] Restart both at once. Reconciliation is green afterwards.

### 7.4 Concurrency

- [ ] Many concurrent requests on one wallet: `Σ signed ledger_effects =
      Σ grant_remaining − outstanding_debt` holds throughout, and `reserved ≤
      Σ grant_remaining`.
- [ ] A deposit concurrent with heavy spend: no lost update, no negative
      available.
- [ ] Two settlements racing the same `charge_event_id`: exactly one capture.
- [ ] `MAX_IN_FLIGHT_PER_SUBJECT` and `MAX_EXPOSURE_PER_SUBJECT` refuse at the
      bound rather than at the balance.

### 7.5 Exit criteria

- [ ] All four case groups pass.
- [ ] Reconciliation green over the canary period, watermark advancing.
- [ ] Every alert that should have fired **did**, and reached a human.
- [ ] The restore/replay drill (§9) has been rehearsed.

---

## 8. Two-phase cutover: `ENFORCING(effective_at)` → `ENFORCED`

Core caches activation state, so flipping a wallet is not a cutover. A partitioned
replica must never treat a stale `SHADOW` as authoritative after the boundary.

```
DISABLED → SHADOW → ENFORCING(effective_at, epoch) → ENFORCED
                                                   → PAUSED_CLOSED
                                                        → ENFORCED | SHADOW | DISABLED
```

**Phase 1 — announce.** Set `ENFORCING` with an `effective_at` **beyond the
maximum cache lifetime plus the clock-skew allowance**:

```
effective_at ≥ now + TOKAMAK_BILLING_ACTIVATION_LEASE_TTL
                   + TOKAMAK_BILLING_CLOCK_SKEW
                   + a margin you can defend
```

Every cache entry carries an authority-issued `valid_until` (AZ r4-1). Past it, a
replica **synchronously verifies or fails closed**.

**Phase 2 — enter.** `ENFORCED` is entered only after replicas have **acked the
epoch**, or after all prior state leases have expired. If neither can be proven,
stay fail-closed and do not proceed — do not "wait a bit longer and assume".

Invariants through the transition:

- Attempts admitted **before** the boundary stay SHADOW. Attempts after it require
  an authorization.
- Every attempt captures `billing_mode` and `activation_epoch` **immutably at
  admission**. Dispatch-time state never reclassifies an attempt.
- Pre-enrolment usage is never charged.

Per org:

- [ ] `ENFORCING` set with a defensible `effective_at`.
- [ ] Epoch ack observed, or every prior lease expired.
- [ ] `ENFORCED`.
- [ ] Watch for one full billing cycle before the next org.

---

## 9. The DB restore / replay drill

**Rehearse this before real funds. It is the only rehearsal of the worst day.**

The scenario: the billing database is lost or corrupted and must be restored to a
point in time. Everything after that point has to be reconstructed from sources
outside it — Stripe's ledger, and core's resolution outbox.

### 9.1 Freeze the wallets first

Before any recovery step, freeze every affected wallet.

**Recovery is a window in which balances are wrong.** A wallet restored to
yesterday shows credit that was spent today, and authorizing against it spends
money twice. Freezing refuses inference while keeping balances visible and
deposits accepted — which is exactly the §4.7 freeze semantics, reused.

- [ ] Freeze, with a reason naming the incident.
- [ ] Set `TOKAMAK_BILLING_MODE=PAUSED_CLOSED` semantics for affected orgs (see
      §10): no new paid admission; authorized attempts drain.

### 9.2 PITR into an ISOLATED instance

- [ ] Restore to a point **before** the corruption, into a **separate** instance.
      Never over the live one: if the replay is wrong you need the corrupt
      original to compare against, and a restore in place destroys the evidence.
- [ ] Record the restore point precisely. It is the replay's lower bound.
- [ ] Verify the restored database's own invariants before replaying anything:
      ```sql
      -- The ledger identity, per wallet.
      -- Σ signed ledger_effects = Σ grant_remaining − outstanding_debt
      ```
      A restore that does not balance is not a base to replay onto.

### 9.3 Replay the Stripe economic effects

Every provider economic effect maps to **one source key**, and the ledger refuses
a duplicate effect on it. That is what makes replay safe rather than merely
idempotent-looking.

- [ ] Enumerate Stripe events from the restore point forward (Stripe's own event
      list is authoritative; our inbox is the thing being rebuilt).
- [ ] Re-ingest through the **normal webhook path** — signature verification, band
      guard, inbox, drain. Not a bespoke script: the whole point is that the
      production path is idempotent, and a bespoke path proves nothing about it.
- [ ] Confirm each deposit is credited **exactly once**, checking
      `credited_principal` and the effect count, not the display status.
- [ ] Confirm disputes and refunds replay with their provenance intact — a won
      dispute must reverse the original revocation **and** any debt-repayment
      allocations, which requires the provenance to have survived.

### 9.4 Replay the resolution outbox

Core's `billing_charge_outbox` is the other authority, and it is undamaged
(different database).

- [ ] Envelopes are stored whole and immutable, so every replay sends the
      **identical bytes**. Nothing re-derives a resolution at delivery time.
- [ ] Requeue every envelope whose `dispatched_at` is after the restore point.
- [ ] Billing answers a redelivery with its **stored result** rather than applying
      a second capture. Confirm on a sample by hand before trusting the count.
- [ ] Reconcile end to end: every settled attempt ↔ exactly one resolution ↔ one
      capture-or-release effect.

### 9.5 Cut over and unfreeze

- [ ] Compare the replayed instance against the corrupt original **and** against
      Stripe's balance report. Three sources; two agreeing is not enough when the
      third is the customer's money.
- [ ] Reconciliation green on the replayed instance, watermark advancing.
- [ ] Point billing at it.
- [ ] Unfreeze, one org at a time, checking balances.
- [ ] Return affected orgs from `PAUSED_CLOSED` to `ENFORCED`.

### 9.6 What the drill must produce

Not "we did it". A written record of: the restore point, the replay window, the
number of Stripe events and outbox envelopes replayed, the number of duplicates
correctly refused, the wall-clock duration of each phase, and every discrepancy
found with its resolution. **The duration is the number that matters** — it is
how long customers cannot infer, and it is the input to whether the freeze
semantics are good enough.

---

## 10. Rollback = `PAUSED_CLOSED`

Rollback **drains; it never reclassifies.** An attempt admitted as
`CREDIT_AUTHORIZED` stays that way and settles that way, because reclassifying it
would either charge someone who was never authorized or release a hold that was.

| State | Paid model | Free model | Billing UI |
|---|---|---|---|
| `PAUSED_CLOSED` | **503** — no new paid admission | allowed, per last-known non-frozen status | allowed; balances visible; **refunds allowed** |

- Authorized-but-unsettled attempts **drain to completion**.
- The charge dispatcher **keeps running**. Its gate is "is a peer configured",
  not "is billing switched on" — gating it on activation would let a rollback
  strand every outstanding authorization for the duration of the rollback. This
  is the single most important thing to get right about a billing rollback.
- Recovery: `PAUSED_CLOSED → ENFORCED` (resume), `→ SHADOW` (observe again), or
  `→ DISABLED` (give up). Re-entering `ENFORCED` uses the two-phase transition in
  §8 from the beginning.

Do **not** roll back by setting `TOKAMAK_BILLING_MODE=DISABLED` globally as a
first move. It is the blunt instrument and it costs the per-org distinction;
`PAUSED_CLOSED` per org is the designed path.

---

## 11. The OFF-period lifecycle-loss prerequisite

**C0's note, and a genuine pre-activation step.**

Core emits org lifecycle facts (create, rename, delete, membership) to billing on
its own outbox. While billing is `DISABLED`, those facts are **not produced** —
the outbox is fed by the org write path under the billing wiring. So an org
created, renamed or deleted during the OFF period leaves billing with no record
of it.

Activating over that gap means billing's view of an org is whatever it last heard,
which for an org that never existed to it is nothing. `ProvisionWallet` will
create a wallet on first read, so the failure is not loud: it is a wallet with no
lifecycle provenance, and a deleted org that still bills.

**Activation must therefore either snapshot org state, or fail closed.**

### 11.1 The pre-activation snapshot

Not implemented as a verb, and specified here rather than guessed at, because it
is one command and its correct shape depends on the deployment's org population.
Run it **after** the flags-off deploy (§3) and **before** any org moves to SHADOW
(§5).

**Step 1 — what core has:**

```sql
-- Against the CORE database.
SELECT public_id, id, name, deleted_at, created_at, updated_at
  FROM llm_api.organizations
 WHERE deleted_at IS NULL
 ORDER BY public_id;
```

**Step 2 — what billing has:**

```sql
-- Against the BILLING database.
SELECT org_public_id, activation_state, created_at
  FROM tokamak_billing.wallets
 ORDER BY org_public_id;
```

**Step 3 — the difference is the gap.** Two directions, and they mean different
things:

- **In core, not in billing** → an org billing has never heard of. Provision a
  wallet for it before enrolment, so the wallet's creation is a deliberate act
  with a record rather than a side effect of the first balance read.
- **In billing, not in core (or `deleted_at` set in core)** → an org that was
  deleted during the OFF period. **Do not delete the wallet.** A wallet is never
  cascade-deleted; the lifecycle is tombstone / freeze / manual transfer, audited.
  Freeze it with a reason naming this reconciliation, and resolve each one by
  hand — a wallet with a balance belonging to a deleted org is a finance
  question, not a cleanup.

**Step 4 — record the reconciliation.** The list of orgs in each direction, and
what was done with each. This is the artefact that lets a later "why does this
org have a wallet" question be answered.

**Step 5 — fail closed if you skip it.** If the snapshot has not been taken, do
not proceed to §5. There is no safe default here: enrolling an org whose
lifecycle billing never saw means enforcing against a wallet whose provenance
nobody can reconstruct.

### 11.2 After activation

Once `TOKAMAK_BILLING_MODE` is above `DISABLED`, the lifecycle outbox produces
normally and the gap does not reopen. It reopens on any subsequent OFF period —
so a rollback all the way to `DISABLED` (§10) puts this step back on the path to
re-activation.

---

## 12. Staged enrollment

After the canary:

1. **Pilot** — a handful of consenting orgs. Two-phase per org (§8). One full
   billing cycle before widening.
2. **Cohorts** — by size, ascending. A pricing bug on a small org is a refund; on
   the largest it is an incident.
3. **General** — remaining orgs, in batches, with the §6 gate re-checked between
   batches. A gate passed once is not passed forever: each cohort brings usage
   shapes the last did not.

Between every batch:

- [ ] Reconciliation green, watermark advancing.
- [ ] `breaker_work_pending` at `0`.
- [ ] No unexplained 402/503 rate change.
- [ ] Support has seen no "I was charged wrong" ticket that turned out to be true.

Note: **clamped limits change request semantics** (`max_tokens`, image `n`,
choices). Release-note it, and keep it opt-in per org until that org is
`ENFORCED`.

---

## 13. Deployment handoff

The repository ships Docker Compose wiring only (no Kubernetes chart). This section is the
precise list that any other deployment tooling needs.

### 13.1 A fourth service

Deployment tooling must model four backends (gateway, auth, core, billing).

| | |
|---|---|
| Name | `tokamak-billing` |
| Image | built from `infra/docker/tokamak/services-billing.Dockerfile`, build context = repo root |
| HTTP port | `8093` (`HTTP_PORT`) — **cluster-private**. Not published; the gateway is the only ingress. |
| Metrics port | `9094` (`METRICS_PORT`) — scraped |
| Liveness | `GET /healthz` — unconditional; the process is up, do not restart it |
| Readiness | `GET /readyz` — fails on an unreachable DSN and on a schema whose migration ledger is missing or empty. **Gate traffic on this**: a replica that cannot serve money traffic must not receive it. |
| Migrations | Billing applies its own migrations on boot, under a cluster-wide advisory lock (deliberately not configurable). `cmd/billing-migrate` runs the same migrations out of band. |
| Database | its own schema, `tokamak_billing`, in the shared Postgres. Separate credentials from core's are preferred and are what §2's boundary assumes for core. |

### 13.2 Environment

Every variable in [billing.md §2](./billing.md#2-every-knob). The ones that must
be **secrets**, not config:

```
TOKAMAK_BILLING_DB_DSN
TOKAMAK_BILLING_INTERNAL_TOKENS          # shared with core's TOKAMAK_BILLING_SERVICE_TOKEN
TOKAMAK_BILLING_OPS_TOKENS
TOKAMAK_BILLING_STRIPE_SECRET_KEY
TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET
TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS
```

And on **core**: `TOKAMAK_BILLING_SERVICE_TOKEN`. And on **gateway**:
`TOKAMAK_BILLING_URL` — its presence is what mounts `/v1/billing/*`.

`TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION` must be **absent** in production. It is
a dev/CI opt-in and setting it disables a fail-closed check.

### 13.3 Jobs

| Job | Where | Note |
|---|---|---|
| `billing-migrate` | billing | Optional: runs the same migrations ahead of a rollout |
| the inbox drain, the short scan, the full sweep, the dispute sweep, the refund sweep | **in-process** in billing | Not CronJobs. They hold leases and coordinate through the database; running them as separate pods would need the same leases and buy nothing. |
| `billing-charge-dispatcher`, `billing-settlement-finalizer`, `billing-settlement-reconciler` | **in-process** in core | Likewise. They start in every deployment, including billing-disabled ones. |

Both services are therefore safe to run with multiple replicas: every loop claims
work with an expiring, fenced claim.

### 13.4 Ingress

- `/v1/billing/*` → **gateway only**. Billing is never directly reachable.
- `POST /v1/billing/webhooks/stripe` must be reachable from Stripe, through the
  gateway, **without** authentication — it is authenticated by the Stripe
  signature over the raw body plus a livemode/band guard. The ingress must not
  strip or normalize the request body before it reaches billing, or every
  signature fails.
- `GET /v1/billing/checkout/*` must be reachable by a browser top-level
  navigation, unauthenticated — Stripe's redirect carries no `Authorization`
  header. The credential is a capability in the query string.

### 13.5 Alert rules

Alert on **age** as well as **depth**; a count alone will not fire on one stuck
row.

| Alert | Expression | Severity |
|---|---|---|
| Outbox stuck | `tokamak_billing_charge_outbox_oldest_seconds > 900` | page |
| Outbox backlog | `tokamak_billing_charge_outbox_pending > 100` for 10m | warn |
| Money owed | `tokamak_billing_charge_outbox_dead_lettered > 0` | page |
| Reconciliation drift | `tokamak_billing_reconcile_inconsistent > 0` | page |
| Reconciler never ran | `tokamak_billing_reconcile_inconsistent == -1` for 1h *after* enabling it | warn |
| Stranded / uncertain | `tokamak_billing_attempts_uncertain > 0` for 1h | page |
| Breaker owed | `tokamak_billing_breaker_work_pending > 0` for 15m | page |
| Inbox stuck | `tokamak_billing_inbox_stuck_events > 0` | page |
| Deposit ageing | `tokamak_billing_deposits_oldest_nonterminal_age_seconds > 21600` | warn |
| Refund ageing | `tokamak_billing_refund_oldest_in_flight_seconds > 3600` | warn |
| Dispute open | `tokamak_billing_disputes_open > 0` | warn (deadline-driven) |
| Wallets frozen | `tokamak_billing_wallets_frozen_by_dispute > 0` | warn |
| Realized platform loss | `increase(tokamak_billing_reversal_platform_loss_total[1h]) > 0` | warn |
| Verification refused | `increase(tokamak_billing_payment_verification_refused_total[1h]) > 0` | page |

**Never build an alert that sums `..._platform_loss_total` with
`..._platform_loss_exposure_total`.** They are distinct tagged meanings — realized
loss and an exposure bound — and adding them produces a number that is true of
nothing.

### 13.6 Dashboard

One board, four rows: **money in** (deposits, credited, disputes, refunds),
**money out** (captures, releases, platform loss realized vs exposure, breaker),
**plumbing** (outbox depth and age, inbox, reconciliation, watermark), and
**admission** (402/403/422/503 rates by code, admission p99).

---

## 14. Launch checklist

**In-repo and done:**

- [x] Both halves built and migrations in place (one baseline per service; billing and core apply theirs on boot)
- [x] The usage-maintenance boundary installer, with permission tests (`Test000080_*`) that run as the runtime role. The
      migration having applied is **not** the boundary being installed: that is the
      DBA row below, and the only correct check for it is
      `llm_api.usage_maintenance_boundary_installed('<runtime role>')`
- [x] The caller-facing deposit list
- [x] `currency` and the fee-schedule bounds on the credits DTO
- [x] The acting-organization assertion
- [x] This runbook and [billing.md](./billing.md)

**Blocking, and owned by another phase:**

- [x] **A2b + A0:** mint `tokamak.billing.subject_id` (§1.1) — CLOSED. The
      gateway mints it from auth's `organizations.public_id`, `GET
      /v1/billing/credits` answers 200 on a live stack (2026-09-02). Still open
      from that section, not blocking: the core↔auth `public_id` reconciliation
      job.

**Owner / DBA / deployment / finance — not shippable from this repository:**

- [ ] **DBA:** create `tokamak_usage_maintenance` and run the installer (§2)
- [ ] **DBA:** decide the migration-role arrangement (§2.3) and write it down
- [ ] **Owner:** ratify A0 and the three ADRs (plan §7 risk 1)
- [ ] **Finance:** ratify the fee schedule, the rounding, and the fee/tax refund
      treatment (plan D4)
- [ ] **Finance:** ratify the refund-after-debt rule — a deposit that repaid any
      debt is not eligible for the 24h unused refund (plan §3, r4-4)
- [ ] **Deployment:** the billing service, its env, its jobs, its alert rules
      (§13)
- [ ] **Ops:** the restore/replay drill, rehearsed, with its written record (§9)
- [ ] **Ops:** the ENFORCED canary, all four case groups (§7)
- [ ] **Ops:** the OFF-period lifecycle snapshot (§11)
- [ ] **Ops:** ≥1 week of green reconciliation with an advancing watermark (§6)
