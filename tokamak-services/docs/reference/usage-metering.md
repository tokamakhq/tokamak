# Usage Metering, Limits and Analytics

How Tokamak counts tokens, prices them, caps them and reports on them.

The [2026-09-05 consistency audit](usage-consistency-audit-2026-09-05.md) records
verified fixes, rollout requirements, and a read-only database reconciliation
script. Passing rollup checks alone does not prove that all upstream usage arrived.

Paths are relative to `services/core/internal/`.

## The shape of it

```
admitted inference -> creditgate.Settle -> settlement transaction
                                          (usage + resolution + limit + outbox/observation)
bypassed inference -> durable journal -> batched replay -> raw + rollups
OTLP signals ------> clienttelemetry -> client_telemetry_events (nonbilling)
Submit callers ----> durable journal -> batched replay -> raw + rollups
```

Core configures durable intake before starting HTTP intake. Routed `Record` and
`Submit` persist normalized identity, timestamp, attribution and price before
returning ownership; one invalid record cannot roll back other events. Replay pages
use `USAGE_WRITER_BATCH` (default 200), polled every `USAGE_WRITER_FLUSH_MS`
(default 500ms). `USAGE_JOURNAL_MODE` selects the store; any other value fails boot.

### Database journal (`USAGE_JOURNAL_MODE=db`, the default)

Intake is one `INSERT ... ON CONFLICT (entry_key) DO NOTHING` into
`usage_journal_entries` (core migration `000145`, a regular logged table) bounded
by 2s. `entry_key` is the event's execution id, so a redelivered execution is one
entry; an event that writes no usage row (reservation-only) gets a fresh key. The
payload is the normalized `UsageEvent` (money as exact decimal strings); no
prompt, response or credential is stored. If the insert fails or times out, the
event is parked in the file journal under `USAGE_JOURNAL_DIR` (default
`data/usage-journal`) and moved into the table once the database answers: at
startup (bounded to 30s) and on every replay tick, idempotent on the entry key.
That fallback is best effort: on ephemeral container disk it survives an outage,
not the loss of the pod. With neither store available `Submit` returns false and
the caller keeps reservation ownership. Client telemetry (OTLP) is refused at
intake; OTLP records found in a legacy file journal are inserted dead-lettered,
never metered.

Every replica drains the shared table (`usagetracking/durable_claim.go`,
`infra/usagejournal/db.go`):

- **Claim.** `FOR UPDATE SKIP LOCKED` over due, non-dead-lettered entries in
  `(next_attempt_at, id)` order, stamping a per-claim lease token and a 60s
  `lease_until` on the database clock. An unexpired lease is never taken; an
  expired one (a dead or stalled replica) is claimable by any replica.
- **Persist.** One transaction locks the entries the lease still holds, writes
  their `token_usage` rows and rollups (the token-usage repository joins the
  ambient transaction) and, in that same transaction, deletes the entries that
  need nothing else and marks the rest `persisted_at` with the priced event.
- **Settle.** For each persisted entry with a usage-limit reservation, one
  transaction locks it if still held, finalizes the reservation and deletes it.
  Settlement stays per entry, as before, so a batch never holds usage-limit
  window locks (including the shared platform window) across many reservations;
  a persisted entry is only settled on redelivery, never written again.
- **Fencing.** A replica whose lease was taken over finds nothing held and does
  nothing; its release and failure writes match no row. A crash before a commit
  leaves the entry as it was; after it, the next step remains.
- **Failures.** Fresh entries share one transaction with the retry ladder; a
  failed batch is bisected with single attempts. A failing single entry counts
  an attempt, backs off exponentially (2s doubling to 1h), records a bounded
  UTF-8 `last_error` (1024 bytes) and is dead-lettered after 12 attempts (about
  68 minutes of failure); an `usage_identity_conflict` or an undecodable payload
  is dead-lettered at once. An entry that failed before is retried alone, so a
  poison entry cannot fail its neighbours again. A failure caused by the shared
  15s tick deadline is not counted: the entry is released. Dead-lettered entries
  are retained, never deleted automatically; requeue after repair with
  `UPDATE usage_journal_entries SET dead_lettered_at = NULL, attempts = 0,
  next_attempt_at = now() WHERE id = ...`.

Gauges come from the shared table (refreshed at most every 10s per replica, so
every replica reports the same value: aggregate with `max`, not `sum`):
`tokamak_usage_journal_pending`, `tokamak_usage_journal_oldest_pending_age_seconds`
(database clock) and `tokamak_usage_journal_dead_lettered`. Per replica:
`tokamak_usage_journal_intake_total{store="db|file_fallback|failed"}`,
`tokamak_usage_journal_fallback_drained_total` and
`tokamak_usage_write_results_total`. Alert on any `file_fallback` or `failed`
intake, a growing oldest-pending age and a non-zero dead-letter count. The down
migration refuses while the table holds any entry.

Boot in db mode fails when the journal table is missing (apply the schema or choose file
mode). Only db-mode replicas drain the table: before switching a deployment to file
mode or rolling back to an image without it, wait for
`tokamak_usage_journal_pending` to reach 0; anything left stays retained, not lost,
until a db-mode replica runs again.

Billing settlement (`creditgate.Settle`) is unchanged and does not use the journal.

### File journal (`USAGE_JOURNAL_MODE=file`)

Each replica keeps its own journal under `USAGE_JOURNAL_DIR`; mount persistent
storage per replica (Compose provides a named volume). Pending events survive a
restart of that replica only. A service constructed without a journal retains the
legacy batch option; its no-writer fallback is synchronous. Monitor
`tokamak_usage_journal_pending`, `tokamak_usage_journal_oldest_pending_age_seconds`,
`tokamak_usage_journal_replay_suspects{state="suspect|quarantined"}` and
`tokamak_usage_write_results_total`, plus journal error logs. In this mode all
journal gauges are per replica.

A page whose batch insert fails is bisected to isolate the failing records, under
the one `flushTimeout` (15s) deadline per tick. Each replica remembers in memory,
per journal id (bounded to 4096 ids, forgotten after an hour unseen), the
smallest failing batch that held it, so a tick that runs out of time resumes the
bisection on the next tick instead of repeating it. Unsuspected entries replay
first, then suspects, and quarantined entries (failed alone) last on a single
attempt. A quarantined entry is never acknowledged, deleted or rewritten; it
stays in the journal and is retried on every page that holds it until it
persists or an operator repairs it. A restart loses only this hint.

OTLP uses a separate synchronous nonbilling store and returns 503 on failed
persistence so its exporter can retry; see [client telemetry](client-telemetry.md).

Automatic raw partition deletion is blocked, including with `USAGE_RETENTION_DAYS`
set, until an archive/read-through contract can preserve all reports and settlement
evidence. Migration 000094 separates online empty-partition creation
(`ensure_usage_partition`) from operator-only DEFAULT relocation
(`relocate_usage_partition`). The daily job performs catalog-only no-ops for
existing partitions and uses ATTACH with a SHARE UPDATE EXCLUSIVE parent lock for
new ones. Busy or populated DEFAULT defers creation; it never moves rows during
the sweep. The operator path requires a write maintenance window and preserves
rollups, settlement seals and trigger modes. A bounded historical settlement sweep also revisits old
facts independently of the live reconciliation watermark. Its persisted cursor is
shared across replicas and restarts; row locking prevents concurrent page scans.
Migration 000093 refuses populated auto-upgrades unless the maintenance runner
sets `USAGE_IDENTITY_MAINTENANCE=true` after pausing writers. Remove the flag
before resuming normal service.

## Token usage capture

### `UsageEvent` — the normalized payload

`domain/usagetracking/entity.go`. Inference construction and guard sites, all producing a
`UsageEvent` rather than a `TokenUsage` directly:

| Site | Path |
|---|---|
| `handlers/passthrough/passthrough.go` (`RecordUsage`) | Shared by chat completions, messages and responses; gate settlement or synchronous `Record` for evidenced usage, `Submit` for failure-only capture |
| `handlers/image/billing.go` | Gate settlement when configured; legacy analytics fallback otherwise |
| `handlers/usagelimitguard/guard.go` | estimate only — never recorded |

`normalize()` defaults `Source` to `"proxy"`, derives
`TotalTokens = input + output + cacheRead + cacheCreation`, defaults `CreatedAt`
to now, and computes cost unless `HasExplicitCost` is set.

The batch writer (or `Service.Record` on the sync path) then fills in the
organization and persists via `tokenusage.Service.RecordUsageBatch`. The
writer also owns finalizing each event's usage-limit reservation with actual
amounts — on acceptance `Submit` returns true and the handler's deferred
Finalize/Cancel stands down; on a drop it returns false and the deferral
keeps the reservation.

### Presence is per-dialect, and it is observed rather than asserted

`UsageKnown` (AT-28l) is a **separate fact from the counts**. A provider reporting
zero has *evidenced* a free generation and owes a zero-cost capture; one reporting
nothing has evidenced nothing, and AT-39 releases the hold with the whole ceiling
booked as platform exposure. Every dialect's decoded usage is a **value** type, so
an omitted usage object and an all-zero one decode identically — which means
presence can only be read from the **raw response body**, and only at the one point
that body still exists.

Two consequences the code enforces:

- **The body has to outlive the decode.** resty's `SetResult` *consumes* it, so both
  non-streaming clients pass `SetResponseBodyUnlimitedReads(true)` and probe
  `resp.Bytes()` before returning. Without it the probe reads empty bytes and
  answers a confident `false` — which is how every successful non-streaming chat
  completion once settled as `RELEASE / no_provider_evidence`.
- **The probe is dialect-specific.** `chat.UsageReported` asks only whether a
  `usage` object exists, which is the right question for the OpenAI shape.
  `chat.AnthropicUsageReported` additionally requires `input_tokens` and
  `output_tokens` to be **present as pointers**, matching the rule the SSE parser
  applies to `message_start`. That is not belt-and-braces: the messages fallback
  excludes Anthropic (`SelectFallbackProviderModel`), so this client is regularly
  pointed at OpenAI-compatible providers whose bodies *do* carry a `usage`
  object — and a bare object probe would answer true while every Anthropic-named
  count decoded to zero, producing a fully-evidenced, permanently free capture.

The non-streaming messages path therefore threads the transport's answer into
`usageOf(response, usageReported)` rather than hardcoding `Seen` /
`ValidStartSeen`. The server-tool path forces `Stream=false` and comes back through
the same client, so "streaming is safe" was never a mitigation for this: with web
search active a streamed request settles on the same presence fact.

The **cache classes are per-dialect in the same way**, and each producer converts
to the catalog's disjoint shape at the point it settles:

| Producer | Wire relation | Conversion |
|---|---|---|
| `/v1/messages` | disjoint from `input_tokens` | none needed — all four classes carried as reported (`anthropicUsage`) |
| `/v1/chat/completions` | `prompt_tokens_details.cached_tokens` ⊂ `prompt_tokens` | `disjointPromptTokens` subtracts in `handlers/chat/settlement.go`, and **refuses** (`UsageKnown: false`) a negative difference rather than clamping |
| `/v1/responses` | `input_tokens_details.cached_tokens` ⊂ `input_tokens` | `disjointInputTokens` subtracts, and **refuses** an inconsistent pair rather than clamping |
| passthrough | either, depending on the upstream | normalized in `wireUsage.counts()` — see [Passthrough metering](#passthrough-metering) |

The chat row is the one that carried no split at all: the settlement was handed
`PromptTokens` and `CompletionTokens` and never `CacheReadTokens`, so cached input
was charged at the full prompt rate and `token_usage.cache_read_tokens` was `0` on
every billed chat row. On the streaming path the figure had to come from the
tail's own observed frame — the enclosing `response` variable is still nil while
the stream runs, which made the old read a *structurally guaranteed zero* rather
than an occasional miss.

The Responses split was **dead code for as long as it existed**: both projections of
a completion's usage wrote `CachedTokens: 0` as a literal, so cached input was
charged at the full prompt rate on every request and the refusal branch was
unreachable. `usageFromCompletion` now reads
`Usage.PromptTokensDetails.CachedTokens` (nil-guarded — most providers omit the
detail object). The existing tests passed *with* the constant in place, because they
asserted the DTO's shape rather than the figure the settlement rates.

### Reliability

`withRetry` retries each write up to 3 attempts with backoff `{200ms, 1s}`.
After the last failure it emits the log line **`usage_record_dropped`** — Loki
alerts match on that exact string. A dropped record is lost; there is no dead
letter queue.

### Rollups are part of the write statement

There are no per-row AFTER INSERT rollup triggers (they cost two row-locking
upserts inside every usage insert). `tokenusagerepo.CreateBatchWithRollups` writes the
raw rows and both rollups in **one statement**: the raw insert's `RETURNING`
set (which excludes `request_id` duplicates skipped by `ON CONFLICT DO
NOTHING`) feeds a grouped upsert per rollup table, reproducing the trigger
arithmetic exactly (`COALESCE(project_id,'')`, `COALESCE(organization_id,0)`,
5-minute floor buckets, `DATE(created_at)`), with `request_count` adding the
group's count instead of the trigger's `+1`. Parity is pinned by
`migrationtest.TestBatchInsertRollupParity`. There are still no materialized
views and no cron job anywhere in the usage packages.

### Who maintains the aggregates — all three writers, named

`token_usage_5min` and `token_usage_daily` have **exactly three writers**, and the
list is the whole contract. Anything else that touches them is refused: the D2
usage-maintenance boundary (`000080`) takes rollup DML away from the runtime role,
and both remaining guards **RAISE and abort the transaction** — an undeclared
direct INSERT (`token_usage_rollup_insert_is_derived`) and a declared write that
would *shrink* a total (`token_usage_rollup_key_frozen`). Neither is a silent skip.

| Writer | Verb it covers | How it reaches the rollups |
|---|---|---|
| `record_usage_batch(jsonb)` (`000080`, redefined `000081`) | every **unsettled** row — the routed batch writer's flush | SECURITY DEFINER, called by `CreateBatchWithRollups`; folds its own rows in the same statement, under `tokamak.usage_rollup_write = 'on'`, which the caller declares with `SET LOCAL` in the same transaction; migrations also attach it to the function, best-effort (a migration role without `SET ON PARAMETER` gets a `WARNING` and no attachment) |
| `token_usage_settled_rollup_fold()` (`000087`) | the settlement's **own INSERT** — `CreateForSettlement`'s insert branch | `AFTER INSERT` trigger on `token_usage`, fires only for a row that arrives with `settled_at` set |
| `correct_token_usage_rollups()` (`000077`, keyed on all eight columns since `000087`) | the settlement's **adoption UPDATE** of a pre-existing analytics row | `AFTER UPDATE` trigger; applies the cost **delta**, so the bucket ends at the customer charge rather than at charge + estimate |

**The settlement path has its own definer function on purpose.** It cannot go
through `record_usage_batch`: that writer re-rates from the analytics estimate,
while AT-30 makes `token_usage.estimated_cost_usd` *the* customer charge
(`settlement_adapters.go` gives three reasons, this being the chief one). Before
`000087` nothing folded the row it wrote, so **every credit-gated request was in
`token_usage` and in neither aggregate** — the customer's Spend tab showed a figure
per request and a "last 30 days" total that excluded all of them. Nothing refused
the write, because no rollup statement was ever issued: an *absent* write, not a
suppressed one, which is why no guard, log or metric could show it.

The two rollup-writing branches never both fire for one row. The trigger stands
down when `tokamak.usage_rollup_write` is declared — so a declared writer folding
its own rows keeps that job even if it later learns to write sealed rows — and it
covers `INSERT` only, leaving the `UPDATE` to the corrector.

**Both bucket keys are computed in UTC** (`SET "TimeZone" = 'UTC'` on all three
functions, `000087`). `DATE(created_at)` on a `timestamptz` is evaluated in the
*session's* zone, while every reader computes its window in UTC — so on a non-UTC
cluster a 02:00Z row used to land in the previous day's bucket and no reader looked
there.

#### Repairing a database that settled before `000087`

The damage is already recorded in any deployment that has settled a request, and
the boundary leaves the runtime unable to touch a bucket by hand. Two SQL verbs:

- `settled_usage_rollup_shortfall(from, to)` — read-only. Reports key groups
  containing a sealed row whose bucket is **short of its own source rows**.
  Shortfall only: a bucket may legitimately outlive a dropped `token_usage`
  partition, so a negative difference is history rather than damage. The runtime
  keeps `SELECT` on all three tables after the boundary, so this is also the
  invariant `billingsettle`'s reconciler should adopt for its settled-row pass.
- `repair_settled_usage_rollups(from, to)` — adds each shortfall to its bucket,
  creating the bucket when absent, and returns how many it touched. It adds a
  positive delta and never writes a total, so it is **idempotent** (a second pass
  computes zero) and cannot erase a bucket whose facts have been pruned. It is
  `SECURITY INVOKER` and revoked from `PUBLIC`: run it **as the usage-maintenance
  owner** once the boundary is installed — through
  `cmd/repair_settled_usage_rollups`, which lists first and writes only with
  `-apply` (activation runbook §2.5). The reconciler evaluates the shortfall
  invariant over each settled row's own five-minute bucket and reports a hit as a
  `B2` inconsistency, so the damage is a number as well as a query.

#### Re-creating these functions by hand un-pins them

`CREATE OR REPLACE FUNCTION` replaces a function's `SET` options as well as its
body — every option the new definition does not name is **dropped**, not merged.
Re-applying an old definition of the rollup writers or the settled-usage fold
silently removes the UTC pin, and an old corrector restores the six-column key,
which aborts a settle transaction whenever two API keys share a bucket. The
ordered migration runner cannot cause this; the exposure is manual re-application
of an old definition. Always start from the definitions in the current schema.

### Prometheus

The writer emits the repo's first request-grade series (registered on the
explicit per-process registry by `bootstrap/runtime/metrics.go`):
`tokamak_usage_requests_total{source,status_class}`,
`tokamak_usage_tokens_total{kind}` (`prompt`, `completion`, `cache_read`,
`cache_creation`, and `cache_creation_5m` + `cache_creation_1h`, which split
`cache_creation` by TTL and sum to it), `tokamak_usage_cost_usd_total`,
`tokamak_usage_request_duration_ms{stream}`,
`tokamak_usage_time_to_first_token_ms`, `tokamak_usage_writer_queue_depth`,
`tokamak_usage_writer_flush_rows`, and
`tokamak_usage_events_dropped_total{reason}` (`queue_full` | `write_failed`).

The inference path adds five series of its own (`domain/inferencemetrics`). Every label value comes from a fixed allow-list;
anything else is `other`.

| Series | Labels | Counts |
|---|---|---|
| `tokamak_inference_stream_end_total` | `reason` = `complete`, `client_gone`, `upstream_error` | How each streamed passthrough response ended. `idle_timeout` and `max_lifetime` are reserved for the stream-lifetime change; until it lands, a stream the idle watchdog or `STREAM_TIMEOUT` cut is `upstream_error`, and those two series are not created. |
| `tokamak_inference_reject_total` | `stage` = `guard`, `model`, `cooldown`, `credit`; `code` | Requests refused before an upstream answered. `guard` is traffic-guard's scopes, `model` an unknown model or a failed `tokamak/auto` route, `cooldown` the provider capacity step (`upstream_cooldown` or the provider's own `concurrency_limit`/`rate_limit`), `credit` billing admission (the ADR-0001 §9 codes) and `usage_limit_exceeded`. A `model`/`model_not_found` request the model gate proved unservable ran no traffic-guard transaction first ([models.md](models.md#resolution-cache-and-the-model-gate)). |
| `tokamak_inference_cooldown_park_seconds` | `provider_kind` | How long one upstream 429 parked a scope, after every clamp. |
| `tokamak_upstream_conn_reused_total` | `reused` = `true`, `false` | Whether each upstream attempt got an idle pooled connection. |
| `tokamak_inference_repeat_prompt_total` | `client` = `claude`, `codex`, `omp`, `other` | Client resends: a `/v1/chat/completions`, `/v1/messages` or `/v1/responses` request whose hashed session key and prompt id this replica saw within the last 60 s. The prompt id is Claude Code's `X-Claude-Code-Prompt-Id` hint header when sent, else a digest of the last user message. It is fed only the HMAC session key ([models.md](models.md#session-aware-endpoint-choice)), never the raw id. It is counted before traffic-guard, so resends that traffic-guard refused are included. State is a per-replica LRU (10k entries, 60 s), so it undercounts across replicas. A request with no session is not counted. |

#### Request-stage timing

Four histograms say where an inference request spends its time before and
after the upstream dispatch (`domain/inferencemetrics/stages.go`). Their labels
are code-owned enums; no tenant, organization, user, key, session, request or
model id can become a label, and an unknown value is `other`.

| Series | Labels | Observes |
|---|---|---|
| `tokamak_inference_admission_stage_seconds` | `stage`, `outcome` = `ok`, `rejected`, `error`; `route_kind` = `auto`, `direct` on `model_resolution` and `total` only | One admission step on a generation route (`POST` `/v1/chat/completions`, `/v1/messages`, `/v1/responses`, `/v1/images/*`, `/v1/systemone`). `rejected` is a refusal on the request's merits; `error` is an infrastructure failure. Stages are listed below. `route_kind=auto` is a request that named `tokamak/auto` and was handed to the router, whose `model_resolution` includes any classifier wait; every other stage has an empty `route_kind`, which Prometheus stores as no label, so those series are unchanged. Aggregate `without (route_kind)` for the pre-split totals. |
| `tokamak_inference_upstream_headers_seconds` | `endpoint` = `chat`, `messages`, `responses`, `images`, `systemone`, `other`; `stream` | Upstream dispatch to the response headers of the attempt that was relayed. Capacity re-acquires and credential rotations between attempts are included. |
| `tokamak_inference_upstream_first_byte_seconds` | `endpoint`, `stream` | Those response headers to the first response byte relayed to the client. Keep-alives do not count. |
| `tokamak_inference_upstream_first_content_seconds` | `endpoint`, `stream` | Upstream dispatch to the first server-sent event carrying generated content. On `chat`, `messages` and `responses` that is a Messages `content_block_delta`, a Responses `response.*.delta`, or a chat chunk whose `delta` has non-empty `content`, `reasoning_content`, `reasoning` or `refusal`, or any `tool_calls`. On other families it is the first non-empty `data:` event other than `[DONE]`. Only 2xx event-stream answers are observed. |

The admission clock starts at core's first engine middleware after the inbound
server span (`middleware.InferenceAdmissionClock`). The `stage` values are:

| `stage` | Seam |
|---|---|
| `identity` | Clock start to the `/v1` group: the delegation-JWT check, the auth middleware, authorized-request population and the internal/invited email check. |
| `user_load` | The app-user load (`gateway/auth` `ensureAppUser`), including self-heal provisioning and the RBAC snapshot attach. |
| `model_gate` | The pre-traffic-guard model gate. A model proved unservable is `rejected`. |
| `model_resolution` | The dialect handler's `tokamak/auto` routing and provider-model selection. A model missing from the platform catalog is `rejected`, even when the organization's own key then serves it. |
| `traffic_acquire` | Traffic-guard's organization, user, team and key capacity transaction. |
| `byok_route` | The organization-key lookup, for an organization on the principal. |
| `pool_credential` | Claude Pool credential selection on `/v1/messages`. |
| `guardrail_input` | The guardrail request screen. A block or a refusal for an unavailable screen is `rejected`. |
| `provider_capacity` | The provider capacity acquire (cooldowns and the provider's own scopes). |
| `usage_limit_reserve` | The usage-limit reservation when billing does not authorize the request: billing off, the organization not enrolled, or an organization key. |
| `credit_authorize` | Billing admission through the coordinator. With billing enabled the usage-limit reservation is taken in the same transaction, so it is counted here rather than under `usage_limit_reserve`. |
| `billing_dispatch` | The credit gate's pre-dispatch step, which marks the attempt dispatched. It is observed only when a gate is wired in. |
| `total` | Clock start to the upstream dispatch, for dispatched requests only. A BYOK forward that falls back is one admission, measured to its first dispatch. |

The `ok` child of every stage (both route kinds of `model_resolution` and
`total`) and every `endpoint`/`stream` pair exist at zero from boot. The
`rejected` and `error` children are created on first use. The bound is
(13 stages + 2 split stages) × 3 outcomes and 6 × 2 children for each upstream
series.

Two counters cover `tokamak/auto` itself (`domain/inferencemetrics/modelrouter.go`),
for live routed requests only (previews are not counted):

| Series | Labels | Counts |
|---|---|---|
| `tokamak_model_router_classifications_total` | `result` = `cache_hit`, `coalesced`, `called`, `timeout`, `failed`, `backoff`, `skipped` | How a request that needed a classification got it. `coalesced` waited for an identical concurrent request's call; `timeout` gave no answer within the policy's classifier timeout (plus 100 ms router grace); `backoff` was not called after a recent failure; `skipped` is `count_tokens` with no earlier classification. Every result but `cache_hit`, `coalesced` and `called` routes to the fallback tier. |
| `tokamak_model_router_decisions_total` | `reason` = the routing reasons ([models.md](models.md)) plus `unroutable` | Each live decision. `classifier_failed`, `classifier_skipped` and `no_request_text` are fallback-tier decisions; `unroutable` is a request no candidate could serve. |
The success path resolves its child once at init, so an observation is an
array index plus one atomic histogram update with no allocation.

Each upstream attempt also gets an OpenTelemetry client span,
`inference.upstream_attempt`, from the process tracer. It records only when
`OTEL_ENABLED` installed the exporter. Its attributes are
`tokamak.inference.attempt` (1, 2, … within the forward), `.endpoint`, `.stream`,
`.provider_kind` (allow-listed) and `.status_class` (`2xx` … `5xx`, or `none`
when no status line arrived). A rotated or failed attempt ends its own span. The
relayed attempt's span ends when the forward returns. No URL, header,
credential, body or tenant id is attached. The upstream client is not
`otelhttp`-wrapped, so no `traceparent` is sent to a provider and the
forwarded bytes and headers are unchanged.

#### Core job freshness

`domain/jobmetrics` exports three gauges per background job, labelled by `job`
only (`insights_summary`, `insights_link`, `usage_report`; anything else is
`other`): `tokamak_core_job_last_run_timestamp_seconds` (the last run's end,
success or not), `tokamak_core_job_last_success_timestamp_seconds` and
`tokamak_core_job_last_run_duration_seconds`. All three are 0 until the job's
first run in the process. They are per replica, and only the replica that owns
the jobs updates them. A summary run is the generation pass plus the capture
sweep and succeeds when neither failed. A link run is one reconciler
`RunOnce`. Alert on `time() - last_success` exceeding a few intervals while
`last_run` is still moving. The `usage_report` series is pre-registered but not
observed yet: `usagereport.Job.tick` still has to call
`jobmetrics.ObserveRun(jobmetrics.UsageReport, start, err)` once per pass.

A local dashboard for them, and the gateway's per-upstream series, is
provisioned as `infra/docker/tokamak/observability/grafana/provisioning/dashboards/tokamak-inference-path.json`.

## The `token_usage` table

GORM model: `domain/tokenusage/model.go` (`TokenUsage`). There is deliberately
**no `dbschema` struct** — the table is migration-managed. (Nothing is
GORM-auto-migrated in any case: `database.AutoMigrate` runs golang-migrate, and
`database.SchemaRegistry` is consumed only by `cmd/gormgen`.)

Current columns (not exhaustive; `domain/tokenusage/model.go` is authoritative):

| Column | Type | Added by |
|---|---|---|
| `id` | bigint PK | 000021 |
| `user_id` | varchar(255) NOT NULL | 000021 |
| `project_id` | varchar(255) NULL | 000021 — see below |
| `conversation_id` | varchar(255) NULL | 000021 |
| `model` | varchar(255) NOT NULL | 000021 |
| `provider` | varchar(255) NOT NULL | 000021 |
| `prompt_tokens` | integer NOT NULL DEFAULT 0 | 000021 |
| `completion_tokens` | integer NOT NULL DEFAULT 0 | 000021 |
| `total_tokens` | integer NOT NULL DEFAULT 0 | 000021 |
| `estimated_cost_usd` | numeric(10,6) | 000021 |
| `request_id` | varchar(255) | 000021 |
| `stream` | boolean DEFAULT false | 000021 |
| `created_at` | timestamptz DEFAULT now() | 000021 |
| `user_agent` | varchar(512) | 000021 |
| `client_name` | varchar(255) | 000021 |
| `source` | varchar(20) DEFAULT `'proxy'` | 000021 |
| `cache_read_tokens` | integer DEFAULT 0 | 000021 |
| `cache_creation_tokens` | integer DEFAULT 0 | 000021 |
| `routing_target` | varchar(255) | 000036 |
| `organization_id` | bigint | 000037 |
| `usage_limit_reservation_group_id` | uuid | 000037 |
| `api_key_id` | uuid | 000063 |
| `duration_ms` | integer | 000063 |
| `time_to_first_token_ms` | integer | 000063 |
| `status` | smallint | 000063 |
| `upstream_status` | smallint | 000063 |
| `error_class` | varchar(64) | 000063 |
| `finish_reason` | varchar(32) | 000063 |
| `credential_source` | varchar(16) | 000081 |
| `pool_credential_id` | bigint | 000081 |
| `provider_cost_usd` | numeric(24,12) | 000089 |
| `workload_class` | text | 000090 |
| `agent_type` | text | 000101 |
| `agent_id` | text | 000101 |
| `agent_revision` | integer | 000101 |
| `org_credential_id` | bigint | 000119 — the organization's own provider key that served the row (bring your own key); NULL otherwise |
| `list_cost_usd` | numeric(24,12) | 000119 — Tokamak list value of a key-served row, whose `estimated_cost_usd` is the organization's internal price |
| `cache_creation_1h_tokens` | integer NOT NULL DEFAULT 0 | 000125 — the one-hour part of `cache_creation_tokens`; a subset, not added to `total_tokens` ([billing §2.3a](billing.md#23a-core--1h-and-5m-cache-writes-issue-396)) |
| `tags` | text[] | 000126 — caller `X-Tokamak-Tag` labels, normalised; NULL when none; not indexed (000129 drops the GIN index an earlier 000126 revision built on dev) ([tags.md](tags.md)) |

Migration 000093 complements the partitioned indexes with a transactional global
identity registry. An identical replay never contributes twice, even with a different
created-at timestamp; conflicting evidence fails. Historical identities are backfilled once during migration; hot-path writes use only the registry primary key.

OTLP logs, metrics and traces now persist separately from usage; see
[client telemetry](client-telemetry.md) for authentication, retries and partial success.

Responses metering reads nested `response.usage` in streamed events and
`input_tokens_details.cached_tokens` in both JSON and streaming responses. Cached
input is a subset of input tokens: the normalized ordinary-input and cache-read
classes sum to the provider's input total. Reasoning tokens remain included in
output tokens rather than being added again.

Live settlement preserves API key, team, latency, HTTP status, error class, and
finish reason from the producer. Passthrough preserves its request's stream flag
and the admission's organization/credential metadata on failure-only rows too.
These changes do not backfill historical rows or recreate dimensions absent from
a finalizer's durable attempt.

`routing_target` is the upstream/provider model actually executed, which differs
from `model` (the requested public id) whenever routing resolved a different
provider model or a fallback fired. Since 000063 the chat path records the
public id in `model` like the messages path always did — before that it wrote
the lowercased provider-original id, so historical chat rows carry mixed
semantics across the boundary.

### Cost to serve beside the price charged (000089)

`estimated_cost_usd` is the **price charged**: `usagetracking.EstimateCost`
prices it from the `provider_models.pricing` catalog by model id (the first
active priced row). `provider_cost_usd` is the **cost to serve**: what the
provider charged Tokamak for the same tokens, priced on the request path from
the serving provider model's catalog lines
(`provider_models.pricing`, micro-USD per thousand tokens) by
`passthrough.ProviderCostUSD` with integer arithmetic scaled once. It is NULL
when the model carries no price line — "unpriced" and "free" are different
facts — and NULL on the failure-only row, which has no counts to price.

The rollups do not carry it. Their eight-column keys are frozen and their one
writer is mirrored by the settled-row fold trigger, so the column is read from
the fact table, as reliability is:

```
GET /v1/admin/analytics/cost-to-serve
GET /v1/admin/active-org/usage/analytics/cost-to-serve
```

Both are registered only on surfaces with administrative standing (platform,
organization admin); a member's own analytics never carries it. The response
puts the price charged over the **priced** rows beside the provider cost and
derives `margin_usd`, `margin_pct` and `coverage` (priced ÷ all requests); a
low coverage means "we cannot price these", not "we make money on them". The
console renders it as the "Cost to serve" panel under the KPI tiles.

`cmd/backfill_token_usage_cost` is the precedent for pricing history from the
catalog once the column exists; it has not been extended to this column yet.

### Workload class (000090)

`workload_class` is what the caller sent in `X-Tokamak-Workload-Class`,
lower-cased, bounded to 64 characters and shape-checked by
`usagemeta.NormalizeWorkloadClass` (the column carries the same CHECK). A
malformed value is dropped to NULL rather than refused, so a tag can never fail
an inference call or a usage batch. It is a breakdown and split dimension on
every analytics surface, read from the fact table because the rollup keys are
frozen, and not a filter on the rollup-backed totals for the same reason. The
vocabulary is open until the Tokenomics Foundation's Big-T taxonomy names its
tiers; see [workload-class.md](./workload-class.md).

### Agent attribution (000101)

`agent_type`, `agent_id` and `agent_revision` are the API key's agent
assignment as it stood when the request was admitted, copied from the
core-access JWT (`tokamak.principal.agent_*`, api_key principals only) through
`contract.Principal` and `usagemeta.Collect` into the `UsageEvent`, and
persisted by all three writers. All three are nullable; rows predating the
migration or recorded under an unassigned key read as Unassigned. The shape
CHECK (`token_usage_agent_shape`, `NOT VALID`) requires the three together —
a valid identity, the identity's own type and a positive revision — or all
three NULL; every leg names IS [NOT] NULL, since a CHECK accepts NULL. Reassigning a key changes future rows only —
history is never regrouped. `000101` also restates `guard_usage_identity()` so
unassigned rows drop the three agent keys from their evidence (as `000099`
does for `run_id`), letting pre-migration identities replay as duplicates
rather than conflicts. Agent is a breakdown and filter
dimension read from the fact table, like workload class; see
[analytics.md](../architecture/analytics.md#agent-attribution-september-2026).

### Tags (000126)

`tags` is the caller's `X-Tokamak-Tag` labels (repeatable, comma-separated; `Tokamak-Tag` is accepted for one release), normalised by `usagemeta.NormalizeTags`: lower-cased, shape-checked, de-duplicated, sorted, at most 16 of up to 64 characters. A malformed tag is dropped, never refused, and a request with none stores NULL. `tag` is a breakdown and split dimension read from the fact table like workload class; a request with two tags counts under both, so tag rows do not sum to the total. Core strips the header before the upstream hop. See [tags.md](./tags.md).

### Request-grade dimensions (000063, analytics A2)

All seven 000063 columns are nullable; history predating the migration reads
NULL, never a fake zero. Semantics:

- `api_key_id` — the auth-side `api_keys.id`. Populated when the key was
  validated directly against core/auth; **NULL on the gateway-fronted path**
  until analytics A5 consumes billing A2a's `tokamak.principal.api_key_id`
  delegation claim. No FK on purpose: rows must outlive key deletion.
- `duration_ms` — upstream dispatch → last byte (or error). The responses
  path anchors on the response row's `created_at` (end-to-end including tool
  rounds). Historical OTLP usage rows carried exporter duration; new client spans
  retain timing separately from routed inference.
- `time_to_first_token_ms` — streaming only: dispatch → first streamed chunk
  (chat: first upstream data chunk; messages: first SSE line written;
  passthrough: first response byte written). NULL for non-streaming.
- `status` — what the client received. `upstream_status` — what the provider
  returned when the two differ: the chat fallback path masks an upstream
  failure behind a synthetic 200, and the `status=200 / upstream_status=5xx`
  pairing is the honest record of that.
- `error_class` — coarse machine class shared across every path via
  `usagetracking.ClassifyStatus`: `upstream_error`, `upstream_rate_limited`,
  `timeout`, `client_cancelled`, `request_rejected`. NULL on success.
- `credential_source` / `pool_credential_id` — WHICH secret served the request
  (migration 000081, the Claude Pool): `provider_key` or `pool`, and the
  `claude_pool_credentials.id` when pooled. Bring your own key (000119) adds
  `org_key` (the organization's own key served it; `org_credential_id` names the
  key) and `org_key_fallback` (served on Tokamak after that key failed).
  Nullable, no FK, so rows outlive a
  revoked credential; history predating the migration reads NULL. The pool is a
  credential source, not a producer: a pooled row is admitted, minted, priced and
  settled by exactly the same code as a provider-key row, and these two columns
  are the only difference. They are deliberately NOT rollup dimensions — adding a
  key to `token_usage_5min` / `token_usage_daily` rebuilds both unique indexes on
  hot tables — so pooled reporting reads `token_usage` partition-pruned by day
  (`claudepoolrepo.PooledUsageSince`).
- `finish_reason` — provider-reported stop reason (`stop`, `length`,
  `tool_calls`, Anthropic's `end_turn`, ...). Parsed from the final chunk on
  streams.

**Failure rows.** Since 000063 upstream failures produce a zero-token row with
`status`/`error_class` set — previously an errored request wrote no row at all
(the chat fallback returned a synthetic 200 with zero usage, and the messages
error paths returned before recording). Failure rows carry **no usage-limit
reservation group**: the dispatcher's deferred Finalize/Cancel keeps owning
the reservation for failed attempts, so limit accounting is unchanged. On the
messages path a rate-limited first attempt that succeeds on the MiniMax
fallback records one failure row per failed attempt plus the success row —
rows are per-attempt, like OpenRouter generations. A successful response that
reports no usage still writes nothing.

**One exception, on the chat streaming path: an ABANDONED stream writes its
settled row, not a failure row.** A client that disconnects mid-stream fails the
dispatch *and* settles at the stream tail (AT-21: the tokens were generated and
are not free), so that request already has a row carrying its real token counts,
its charge and its reservation group. Submitting the zero-token failure row
alongside it would double-count the request in every aggregate, so it is
suppressed whenever the tail settled. The settlement records the interruption as
AT-39 row 4 (`client_disconnect`) rather than as a success.

`request_id` is now populated on every path (chat/messages/passthrough take
the gateway/middleware request id via `handlers/usagemeta`; responses keeps
the response public id; historical OTLP rows kept the exporter's deduplication key). Two new
partial indexes: `idx_token_usage_api_key_created (api_key_id, created_at)
WHERE api_key_id IS NOT NULL` and `idx_token_usage_errors (created_at) WHERE
error_class IS NOT NULL`.

### `project_id` is dead

`project_id` exists on `token_usage` (and on the rollups, settlement dimensions and request
archive that copy it), but **nothing writes it.** `UsageEvent.ProjectID` is copied to the row, and no
construction site sets it. Every row has `project_id IS NULL`.
It is a free-text column, not a foreign key. **The live billing-attribution dimension is
`organization_id`.**

### Organization attribution

`usagetracking.Service.withOrganization` → `ResolveOrganization` does a
sole-org-membership lookup against `organization_members`. A user who belongs to
exactly one org gets attributed to it; a multi-org user resolves to nil and the
row is written with a null `organization_id`.

Both rollup tables key on `organization_id` (`uk_token_usage_5min` / `uk_token_usage_daily`).

## Passthrough metering

Passthrough forwards bytes without parsing them, so token counts come from a
**stream scanner** that taps the response on its way to the client:
`usageScanner` in `infra/inference/passthrough_usage.go`.

Mechanics are documented in [models.md](./models.md#the-streaming-usage-scanner).
The metering-relevant parts:

- The scanner sits on the tee side of an `io.TeeReader`, so it sees exactly the
  client's bytes and cannot alter them. Its `Write` never errors and never
  short-writes.
- It parses both dialects across **all four priced token classes**, keeping the
  **larger** of each counter across SSE events:

  | | Anthropic | OpenAI |
  |---|---|---|
  | prompt | `input_tokens` (also the nested `message.usage` on `message_start`) | `prompt_tokens` |
  | completion | `output_tokens` | `completion_tokens` |
  | cache read | `cache_read_input_tokens` | `prompt_tokens_details.cached_tokens` |
  | cache write | `cache_creation_input_tokens` | *(no counterpart)* |
  | 1h part of cache write | `cache_creation.ephemeral_1h_input_tokens` | *(no counterpart)* |

  **The two dialects relate cache-read to the prompt figure in OPPOSITE ways, and
  the scanner normalizes both onto the disjoint shape the price catalog charges.**
  Anthropic's cache classes are *disjoint from* `input_tokens`, so they add to the
  prompt total; OpenAI's `cached_tokens` is a *subset of* `prompt_tokens`, so it is
  subtracted out — passing the raw pair through would charge every cached token
  twice, once at `per_1k_prompt_tokens` and again at `per_1k_cache_read_tokens`.
  A cached pair that cannot both be true (more cached than prompt, or a negative
  count) is **refused rather than repaired**: `PassthroughUsage.Inconsistent`
  settles with `UsageKnown: false`, because clamping the negative difference
  prices the whole prompt at the cheaper rate and invents a breakdown the provider
  never reported.

  Neither cache class was decodable at all before this: they had no field on
  `wireUsage`, nowhere to land on `PassthroughUsage`, and nothing in
  `mergeWireUsage` to fold them. A cached Claude Code forward reporting 120k
  cache-read, 8k cache-creation and 4 input was billed for **four prompt tokens** —
  about $0.000012 against a real ~$0.066 — recorded as a fully-evidenced capture
  with `loss_kind = NONE`, and `token_usage.cache_read_tokens` was `0` on every
  passthrough row, so no dashboard could show the gap.
- The row's `total_tokens` and the usage-limit finalize both sum **all four**
  classes (`PassthroughUsage.TotalTokens()`). Summing only prompt+completion let a
  heavily cached caller consume 128k tokens against a limit that recorded 12.
- `Forward` records usage **only when `usage.Found`** — a provider that reports
  nothing produces no row, rather than a zero-token row that would look measured.

The event's `Source` defaults to `"passthrough"` (`passthrough.UsageSource`,
distinct from `"proxy"`) when a caller leaves it unset, and `RoutingTarget` is
set to the caller's model string. In practice every current caller — chat,
messages and responses alike — passes `Source: "proxy"` explicitly (under its
own billing classification, per [models.md](./models.md#api-dialects)), so no
row produced by those three dialects carries the `"passthrough"` label today;
the default remains for a producer that forwards without one.

**Both of the gaps this section used to describe are closed as of billing PR
C1.** A passthrough event now sets `OrganizationID` (resolved through the same
`usagelimitguard.ResolveSubject` the metered paths use), carries a
`UsageLimitReservationGroupID`, and carries `ExecutionID`. Passthrough no longer
skips usage limits, and it no longer skips billing admission: plan §10 classifies
it as a producer and ADR-0002 AT-41 names this branch as one of the two concrete
gaps the route-classification gate exists to close. "A plain proxy" is a statement
about response transformation, not a licence to serve a request nobody paid for.

The gate lives **inside `passthrough.Forward`**, not in its callers, and it
runs **before** `ForwardPassthrough`. Both placements are load-bearing: gating in
each caller would be three copies of one money decision (and the copy that drifts
is the one nobody notices), and `ForwardPassthrough` writes the upstream status
line the moment it has one — after that no refusal envelope is expressible at all.

Passthrough is also the one dialect whose ceiling **cannot inject a limit**: the
forward is byte-for-byte, so its bound comes from a `max_tokens` found in the
caller's own body or from the catalog's `max_completion_tokens`, and a model with
neither is refused `422 not_safely_billable` rather than admitted unbounded. The
core-minted provider request key is deliberately **not** forwarded upstream, for
the same reason: adding an idempotency header would change the request the
customer sent.

`Forward` therefore reads two fields out of the body it otherwise treats as
opaque bytes: the output limit (under all three dialects' spellings — the largest
wins, because the provider honours one and this layer cannot know which) and `n`.
Reading them is not a contradiction of passthrough, which promises the bytes are
**forwarded** unchanged, not that they are never read; the usage scanner already
reads the response for the same reason. What the promise forbids is *mutation*,
which is why `n` above `TOKAMAK_BILLING_MAX_CHOICES_PER_REQUEST` makes the
request **unboundable** rather than clamped — there is no other dialect left to
contrast it with; chat completions, messages and responses all forward
byte-for-byte and none of them can reduce a caller's declared `n` either. For a
credit-authorized org that surfaces as `422 not_safely_billable`; for a SHADOW or
unenrolled org it is served, because an org that is never charged has nothing for
a bound to protect.

One further passthrough-specific obligation: **the usage recorder reports whether
it took ownership of the usage-limit reservation, and `Forward` believes only that
answer.** Writing the row finalizes the reservation and finalizing twice would
double-count, so exactly one of the recorder and `Forward`'s deferred discharge
must release it — `UsageRecorder` therefore returns a `bool`, and `Forward`
suppresses its defer only when the recorder returns `true`. Having been *called*
is not the same claim as owning the group: the void version of this callback
suppressed the defer on the strength of the call alone, and a recorder that then
wrote no row left the reservation outstanding for the whole limit window.
`RecordUsage` answers `true` only on paths where it discharges the group itself,
which includes a lost `token_usage` insert and a deployment with no
usage-tracking service wired in. The other producers carry the same obligation in
their own record goroutines (`responses` records synchronously and reports the
failure so its caller's defer runs instead).

## Image metering

`/v1/images/generations` and `/v1/images/edits` are passthrough forwards
(`handlers/image`, `passthrough.Forward`) and meter like the text dialects,
with one difference: **the cost unit is an image.** `passthrough.Admission.Images`
carries the body's `n` (1 when absent) and the credit gate prices
`billingceiling.DialectImages` — the catalog's `per_image` / `per_request`
lines for that count — because an image model typically has no token line and
an image body has no output bound. A count over
`TOKAMAK_BILLING_MAX_IMAGES_PER_REQUEST` (default 10) is **unboundable rather
than clamped**: the body goes out unchanged, so the gate cannot reduce it, and
a charged organization sees 422 while an uncharged one is served.

At settlement the usage scanner counts the top-level `data[]` of the provider's
answer (`PassthroughUsage.Images`) and the settler rates **what was produced**,
not what was authorized. A response with images is evidence even without a
`usage` block. The token figures on the row are the provider's own
(`usage.input_tokens` / `output_tokens`) or zero; the `source` is `image`.

Under a TPM policy an image body is bounded by `trafficlimit.ImagesTokenReservation`
(text bytes + `n × ImageOutputTokens(quality)`) at both the traffic guard and
the provider capacity reservation, so it is neither refused as unbounded nor
counted at zero.

## Voice metering

`/v1/audio/transcriptions` meters like images with one difference: the unit
is a **second** of audio (`Admission.AudioSeconds` bound, `usage.seconds`
settled, `per_1k_audio_input_seconds` line, `source = transcription`).
Realtime sessions settle **one row per turn** (`source = realtime`, from
`response.done` usage split into text/audio/image and cached classes) and one
per input transcription (`source = realtime_transcribe`), each through its own
credit-gate admission; there is no session-level charge. The row's
`client_session_id` is the session or WebRTC call id, and its `request_id`
the turn's execution id, since all of a session's turns share one HTTP request.
Speech
(`/v1/audio/speech`, `source = speech`) settles one row per sentence attempt
on the Realtime model's token lines; a retried attempt is still billed and
carries `finish_reason = retried_unverified`. Voice paths reserve 0
tokens under a TPM policy (`trafficlimit.IsVoicePath`); requests and spend
limits still apply. See [voice.md](./voice.md).

`/v1/web_search` and `/v1/web_fetch` (`source = web_search` / `web_fetch`,
model `<engine>/web_search` or `<engine>/web_fetch`) settle one row per call,
priced from the answering provider's settings: one `per_web_search` unit for a
search that returned results, one `per_request` for a fetched page. An empty
search or a failed call is released uncharged. Both reserve 0 tokens under a
TPM policy (`trafficlimit.IsWebToolPath`). See [web-search.md](./web-search.md).

## OTLP ingest

Logs, metrics and traces accept standard JSON/protobuf into a sanitized,
nonbilling store introduced by migration 000095. They never create token usage,
settlements or quota consumption. The [client telemetry reference](client-telemetry.md)
defines all routes, authenticated scope, bounds, replay identity, retention,
Tools analytics denominators and historical-rollup limitations.

## Usage limits

`domain/usagelimits/`, enforced from `handlers/usagelimitguard/`.

### Hierarchy: platform, organization, team and user

The current `ScopeKind` values are `platform`, `organization`, `team` and `user`. RBAC uses `org` instead of `organization` and answers authority questions; budget policies answer admission and consumption questions.

Usage recorded before a team could be captured carries no team. A backfill can attribute it retrospectively, applying the same rule the live path applies to a key with no explicit team — the owner's lowest-numbered live team in the row's own organization — and re-keying the matching rollup buckets in place rather than rebuilding them, because partitions of `token_usage` may have been pruned while their aggregates were kept. It is attribution by today's rosters, not by the roster as it stood then, and a row it cannot resolve is left unattributed. It is skipped unless core boots once with `USAGE_IDENTITY_MAINTENANCE=true`; `backfill_token_usage_team_attribution()` runs it afterwards, as the usage-maintenance owner, without re-migrating. A bucket that already has a twin under the destination team (a day split at the moment attribution began) is left for `fold_team_rollup_buckets(org_id)` (core `000107`; `NULL` folds every organization): run as the usage-maintenance owner, it adds each unattributed bucket into its team twin, deletes the source under the fold conservation check, and returns the number folded.

Team and member policies are anchored to an organization; legacy global user policies remain platform-managed. A true shared team budget counts requests attributed to that team. Personal keys can carry an immutable default team; auth checks live membership before inference, so leaving the team does not silently move spending elsewhere. A personal key created without one derives its team at authentication — the owner's lowest-numbered team in the key's own organization — and that attribution moves rather than refusing the key when membership changes; see [usage-budgets.md](../architecture/usage-budgets.md). Creating a team or selecting a team in a report does not attribute every member request to it.

Policies support fixed-duration windows and UTC `calendar_month` windows. Observe mode records without blocking; block mode may return 429. Applicable parents constrain child limits. Settlement resolves the reservation's original window, including across a month boundary. Resetting a counter does not refund wallet charges.

Current persistence, policy validation, decimal precision and the guarded widening migration are documented in [usage-budgets.md](../architecture/usage-budgets.md).

### Tables

Created by the core baseline migration, including organization anchoring, calendar windows, team attribution and 12-decimal usage/reservation cost precision. See the budget contract and the migration files before changing these tables.

**`usage_limit_policies`** — `scope_kind`, `scope_id` (null iff platform),
`allocation` (`shared` | `per_user`), `window_seconds` (default **18000** = 5h),
`limit_usd` numeric(12,6), `limit_requests`, `limit_total_tokens`, optional
`provider` / `model` / `source` filters, `enabled`, `enforcement_mode`
(`observe` | `block`), `description`. Constraints: at least one limit non-null,
all limits ≥ 0.

**`usage_limit_windows`** — `policy_id` (CASCADE), `subject_key`,
`window_start`, `window_end`, `used_{requests,total_tokens,cost_usd}`,
`reserved_{requests,total_tokens,cost_usd}`, `extra_cost_usd` (an administrator's
extension of this window's USD limit; omitted from JSON when zero),
`status` (`active` | `reset`).

**`usage_limit_window_adjustments`** — the extend/reset log: `policy_id`,
`window_id` (both CASCADE), `subject_key`, `kind` (`extend` | `reset`),
`amount_usd`, `note`, `actor_user_id`, `created_at`.

**`usage_limit_reservations`** — uuid PK, `group_id` uuid, `policy_id`,
`window_id`, `status` (`reserved` | `finalized` | `canceled`), estimated and
actual amounts. Unique on `(group_id, window_id)`.

`token_usage.usage_limit_reservation_group_id` joins a usage row back to its
reservation group.

### Subject key

`"user:<id>"` when the policy is user-scoped **or** its allocation is
`per_user`; otherwise the constant `"shared"`.

### Windows are rolling, not calendar-aligned

`currentOrCreateWindow` takes `pg_advisory_xact_lock(hashtext("usage-limit:<policyID>:<subjectKey>"))`,
looks for a row with `status = 'active' AND window_end > now()`, and creates one
with `window_end = now() + window_seconds` if there is none.

So a window resets **lazily**: once `window_end` passes, the next request opens a
fresh window and the stale row is simply never matched again. There is no
sweeper.

Manual reset (`POST …/usage-limits/windows/:id/reset`) locks `FOR UPDATE`, sets
`status = 'reset'` and `window_end = now()`, zeroes the three `reserved_*`
counters (leaving `used_*` as the historical record), and marks every
`reserved` reservation on that window `canceled`. The organization route logs it
in `usage_limit_window_adjustments`.

Extend (`POST /v1/admin/active-org/usage-limits/windows/:id/extend`) takes the
window's advisory lock, then `FOR UPDATE`, refuses a window that is not open now,
and adds `amount_usd` to `extra_cost_usd`; every decision on that window then
uses `limit_usd + extra_cost_usd`. See
[usage budgets](../architecture/usage-budgets.md#reservations-money-and-reset).

### Reserve → finalize / cancel

`CheckAndReserve` builds one decision per matching policy in a single
transaction. If any decision would exceed **and** that policy is
`enforcement_mode = 'block'`, the transaction aborts with `LimitExceededError`.
Otherwise it increments `reserved_*` and inserts one reservation per policy,
all sharing a fresh `group_id`.

`observe` policies produce decisions and metrics but never block.

`usagetracking.Service.Record` calls `FinalizeReservationGroup` with the actual
amount after a successful write; `usagelimitguard.Cancel` releases on the error
path.

`matchingPolicies` selects `platform`, plus `organization` for the subject's org,
plus `user` for the subject — then filters on `provider` / `model` / `source`,
where a NULL filter column matches anything.

### Write-time hierarchy validation

| Check | Effect |
|---|---|
| `ValidateAgainstAncestors` | A child limit may not exceed a comparable ancestor. Compared on **rate** (limit ÷ window) when the windows differ. Violation → `ClampError` → HTTP **422** |
| `ValidateDescendants` | Warn-only. Populates `WriteWarnings.ChildrenExceeding`, capped at 100. Never blocks and never rewrites |
| `ResolveEffective` | Merges to the minimum rate per dimension (`usd`, `requests`, `total_tokens`); ties broken by scope specificity |

Runtime enforcement is min-wins across every matching scope.

Validation caps: `MaxLimitUSDExclusive` = 10^6 (mirrors `numeric(12,6)`),
`MaxWindowSeconds` = 366 days.

### Enforcement point

**There is no usage-limit middleware.** From billing PR C1 the reservation is
taken by the **credit gate** (`handlers/creditgate`), which every inference
producer calls before it contacts a provider:

- `handlers/chat/chat_handler.go`
- `handlers/messages/messages_handler.go`
- `handlers/responses/response_handler.go` (the streaming pre-flight)
- `handlers/responses/stream_handler.go` (the non-streaming path)
- `handlers/passthrough/passthrough.go` (inside `Forward`)
- `handlers/image/handler.go`

**The gate owns the reservation in both modes**, and that is the reason it holds
the usage-limit service at all. When billing is on, the admission coordinator
takes the reservation inside the same transaction as the attempt row (ADR-0002
AT-6); when billing is off, there is no transaction to join and the gate takes it
directly. The alternative — each handler branching on whether billing is enabled
and calling a different pair of functions in each arm — is the shape that leaves
one arm untested, and the untested arm leaks a reservation for the whole window.

`usagelimitguard` therefore grew **group-id forms** of `Cancel`, `Finalize` and
`FinalizeActual`: the coordinator hands back the reservation *group* recorded on
the attempt row rather than a `*CheckResult`, and one accessor on the ticket
(`Ticket.ReservationGroupID`) makes each producer's compensating `defer`
identical in both modes.

The pre-flight estimate always charges `Requests: 1` and estimates cost via
`usagetracking.EstimateCost`. Token estimation is a crude `ceil(runes / 4)`.

### Breach response

`usagelimitguard.WriteLimitExceeded` → **HTTP 429**:

```json
{
  "error": "usage_limit_exceeded",
  "message": "usage limit exceeded for <scope> policy <id>",
  "result": { "...": "full CheckResult" }
}
```

Headers: `X-RateLimit-Reset` (unix), `Retry-After` and
`X-RateLimit-Retry-After` (seconds), `X-RateLimit-Scope`, plus per configured
dimension `X-RateLimit-Limit-Cost-USD` / `-Remaining-Cost-USD`,
`X-RateLimit-Limit-Requests` / `-Remaining-Requests`,
`X-RateLimit-Limit-Tokens` / `-Remaining-Tokens`.

Producers call **`creditgate.WriteAdmissionRefusal`**, which renders whichever
admission refusal the error carries — the billing one below, or this 429 through
the writer above. It is one call rather than two on purpose: a usage limit and a
credit limit arrive at the same call site, they are different facts with different
remedies, and the one thing a handler must not do is render either with the
other's envelope (a customer with plenty of credit told to buy more, or a customer
out of credit handed rate-limit headers with no values in them). One entry point
means a producer cannot wire up one and forget the other.

### Billing admission refusals (C1)

Separate from the 429 above, and **one envelope shape across all four dialects**
(ADR-0001 AZ-30). The reason is operational rather than aesthetic: a customer
whose balance ran out gets the same machine-readable answer whichever surface they
called, so a client library, a dashboard and a support query all read one field.
A frozen route can instead be switched to write this refusal, and the usage-limit
429, in its own error dialect (`TOKAMAK_CORE_INFERENCE_DIALECT_REFUSALS`, B3); the
`billing` and `result` objects are unchanged there. See
[billing.md §4a](billing.md#4a-dialect-bodies-on-the-frozen-routes-az-30-revision-b3).

| Condition | HTTP | `error` / `billing.code` | Retryable |
|---|---|---|---|
| confirmed insufficient credit, or outstanding debt | **402** | `insufficient_credit` | after funding |
| wallet frozen (dispute) | **403** | `billing_frozen` | no |
| billing unreachable, activation state unknown or past its `valid_until`, status lease unusable, tripped overage breaker, per-subject exposure cap | **503** + `Retry-After` | `billing_unavailable` | yes |
| request shape not safely billable | **422** | `not_safely_billable` | no |
| principal's organization not provisioned | **503** + `Retry-After` | `principal_provisioning` | yes |

```json
{
  "error": "insufficient_credit",
  "message": "Insufficient credit for this request. Add funds and retry; ...",
  "billing": {
    "code": "insufficient_credit",
    "retryable": false,
    "balance_url": "/v1/billing/credits",
    "top_up_url": "/v1/billing/deposits"
  }
}
```

Three properties worth stating because they are easy to get wrong:

- **503 is never 402** (AZ-31). Telling a funded customer to buy credits because
  billing was unreachable is a support incident and an accuracy failure, so the
  `billing_unavailable` message says explicitly that it is *not* a statement about
  the balance, and carries no top-up pointer.
- **The balance/top-up pointers appear only on 402.** A "top up here" link on a
  503 caused by an outage is the same accuracy failure in link form, and on a 422
  it points a client at a page that will not fix their request shape.
- **The client message is derived from the CODE, not from the refusal's detail.**
  The detail is written for an operator: it names activation modes, peer statuses,
  lease epochs, breaker triples and internal hosts. The 422 is the one exception,
  and not an exception to the rule — `not_safely_billable` is about the *caller's*
  request, so the detail is what makes the answer actionable, and it names token
  limits and price units rather than infrastructure.

## Pricing and cost

One source: the `provider_models.pricing` catalog. There is no hardcoded price
table and no per-source rate table; and the old `system_settings`
table no longer exists.

### `provider_models.pricing` JSONB — per-model catalog rates

Written by native provider sync for the rows whose price is still `synced`,
and by the catalog admin API (`/v1/admin/models/manage`, the console's
**Models** area), which keeps an offering's row equal to its resolved,
versioned sell price whenever it writes a price. The provider-model PATCH
refuses a price change with 409. **Models → Pricing** shows each row's
current price and changes only an offering linked to no model: its price
through the guarded `PUT /v1/admin/models/manage/offerings/:offeringId/price`
and its activation through `PATCH /v1/admin/models/manage/offerings/:offeringId`,
each with a reason ([offerings with no model](models.md#offerings-with-no-model)). Format:
`{lines: [{unit, amount_micro_usd, currency}]}` with units
`per_1k_prompt_tokens` / `per_1k_completion_tokens` and cache variants —
**micro-USD per 1K tokens**.

Read by `domain/analytics/pricing.DBSource`, cached 5 minutes in-process (a
failed read is not cached), and installed as the process-wide default at boot
(`bootstrap/runtime/data_initializer.go`, instance from
`infra.ProvidePricingDBSource`):

```go
tokenusage.SetDefaultPriceLookup(pricing.AsPriceLookup(d.PricingSource))
```

The same instance is the admission catalog, so an admin edit and its cache
invalidation reach the analytics estimate and the credit ceiling together.
Before that call, and in any process that never makes it (unit tests, offline
tools), `tokenusage` prices nothing.

### Calculation

```
cost = PromptPrice·prompt + CompletionPrice·completion
     + CacheCreationPrice·cacheCreation   (only when the rate is non-zero)
     + CacheReadPrice·cacheRead           (only when the rate is non-zero)
```

All arithmetic uses `shopspring/decimal`. A model the catalog does not price
falls back to $3 / $6 per 1M with a `fallback_pricing_used` warning and
`cost_basis = fallback_estimate`. A billing-enabled deployment never charges at
that rate: boot readiness (`pricing.CheckReadiness`) deactivates unpriced rows
under AUTHORITY, and admission refuses a credit-authorized request for an
unpriced model with 422 `not_safely_billable`.

`RecordUsage` computes cost only when `EstimatedCostUSD.IsZero()` **and**
`shouldSkipAutomaticCostCalculation` is false — that guard returns true for
`Source == "otlp" && Provider == "codex"`, because Codex reports zero cost
explicitly and recomputing would invent charges. This guard remains for legacy rows; the current inference intake rejects OTLP before pricing, and client activity never calls this usage service.

`CacheSavings(model, cacheReadTokens)` = `(PromptPrice − CacheReadPrice) × tokens`,
zero unless the model has an explicit non-zero cache-read rate. Summed per model
onto `TotalUsage.CacheSavingsUSD`.

### Pricing endpoints

Prices are edited through the catalog admin API (`/v1/admin/models/manage`,
the console's **Models** area): a sell-price write
(`POST .../models/:modelId/prices`), an override close
(`DELETE .../offerings/:offeringId/sell-override`) or the price of an offering
with no model (`PUT .../offerings/:offeringId/price`). Each mirrors the
resolved price into `provider_models.pricing` and invalidates the in-process
cache, the offering price resolver's included. The provider-model PATCH
(`PATCH /v1/admin/models/provider-models/:providerModelPublicId`) refuses a
`pricing` change with 409 ([models.md](models.md#offerings-with-no-model)). The per-source
endpoints (`GET /v1/admin/settings`, `GET|PATCH /v1/admin/settings/pricing`,
`GET /v1/usage/pricing` and its `/v1/admin/usage/pricing` redirect) do not exist.

## Analytics

`domain/analytics/` is pure library code — no tables, no jobs.

| Package | Contents |
|---|---|
| `analytics/metrics` | `AvgTokensPerRequest`, `DailyAverage`, `MinMeanMax` |
| `analytics/audience` | `DefaultInternalDomains`, `InternalEmailClause(userAlias, inviteAlias)` → SQL fragment + args, `IsInternal` |
| `analytics/pricing` | `Source` interface, `DBSource` (5-minute cache over `provider_models.pricing`), `FallbackRate` = $3/$6 per 1M |

### Repository queries

`infra/database/repository/tokenusagerepo/`. Which table each read hits matters
for freshness — the rollups are trigger-maintained and therefore current, but
they aggregate at their own grain.

| Reads from | Methods |
|---|---|
| `token_usage` (raw) | `GetUserUsage`, `GetTopUsers`, `GetTotalUsage`, `GetUsageByModel`, `GetUsageByProvider`, `GetAllUsersUsage`, `GetUserUsageDetail`, `GetLeaderboard`, `GetPlatformStats`, `GetUserEnhancedDetails` |
| `token_usage_5min` | `GetActivityBuckets`, sub-day `GetUsageStatisticsWithGranularity`, sub-day `GetPlatformTrendsWithGranularity` |
| `token_usage_daily` | `GetDailyAggregates`, `GetUsageStatistics`, `GetPlatformDailyTrends`, `GetUserDailyUsageForLeaderboard` |

`tokenusage_repository_scoped.go` holds the org-scoped family, all filtering on
`token_usage.organization_id` via `applyScopeFilter`.

`tokenusage_repository_analytics.go` holds the analytics A10 family
(`GetAnalyticsTotals`, `GetAnalyticsBreakdown`, `GetAnalyticsGroupedSeries`,
`GetAnalyticsReliability`, `GetAnalyticsReliabilitySeries`), and the two v2
readers it generalised (`GetActivityPoints`, `ListUserRequests`) now take the
same `AnalyticsScope` predicates. Two builders spell the scope once per table
shape — `applyRollupScope` (sentinels: org 0, team 0, the all-zeros key) and
`applyRawScope` (NULLs) — so a level is never half-applied. Totals, breakdowns
and grouped series read the rollups; `rollupForWindow` picks the daily table
for day-aligned or multi-day windows and the 5-minute table for intra-day
ones. Only the request-grade questions the rollups cannot answer — outcomes,
latency percentiles, cache tokens, the raw listing — touch `token_usage`, each
bounded by the indexed scope columns and the time range.

`applyPlatformFilters` implements the `source` query parameter: empty for all,
`proxy` for proxy-only, `otlp` for historical OTLP-only rows. The Tools endpoint instead always restricts raw sources to `proxy`, `passthrough` and `image`.

### FOCUS export (outside verified product scope)

FOCUS export is deferred from the verified product scope. The following describes source-level wiring, not a verified shipped or deployed capability.

Every analytics surface also serves `GET …/analytics/export/focus`: the
window's daily rollups as a **FOCUS 1.2** dataset (the FinOps Foundation's open
cost-and-usage specification), CSV by default or `?format=json`. It reads
`token_usage_daily` through the same scope resolution as the surface's other
routes, so what a caller may export is exactly what they may view, and it adds
no schema. The console exposes it as **Export FOCUS** on the analytics
toolbar. Column mapping and the deliberate omissions:
[reference/focus-export.md](./focus-export.md).

### Value view

`GET …/analytics/value` on every surface reads the window's metered spend
against the **outcomes** reported inside the same scope — merged pull
requests, closed tickets, completed tasks, reported by the customer's tooling
through `POST /v1/outcomes` with the executions or the usage window that
produced them. It answers spend per outcome, cost per thousand lines changed,
and the share of spend an outcome explains, by kind and by workload class.
Outcomes live in their own table (`usage_outcomes`, 000091), never as a
dimension of `token_usage`. See
[reference/value-outcomes.md](./value-outcomes.md).

## Endpoints

Full paths in [api.md](./api.md). The gate split:

**Caller-facing** (`handlers/usage/route.go`, `RequireAuth` only):
`/v1/usage/me`, `/me/daily`, `/me/activity`, `/me/requests`, `/me/keys`,
`/limits/current`, `/active-org`, `/active-org/trends/daily`,
`/active-org/members`, and `/v1/generation`.

Usage API v2 (analytics A6, `handlers/usage/handler_v2.go`), all owner-scoped:

- `GET /v1/generation?id=<request_id>` — one generation's request-grade
  detail (tokens, cost, `duration_ms`, `time_to_first_token_ms`, status,
  `error_class`, `finish_reason`); another user's row reads as 404.
- `GET /v1/usage/me/activity` — the legacy activity route, superseded
  additively: buckets now carry `estimated_cost_usd`, and
  `granularity=5min|day`, `model`, `provider` filter against the rollups.
  (No api-key filter until the rollups carry the dimension — analytics A5.)
- `GET /v1/usage/me/requests` — recent generations newest-first, keyset
  cursor pagination (`limit` 1..1000 default 50, opaque `cursor`), filters
  `model`, `provider`, `status=success|error`, bounded date range.
- `GET /v1/usage/me/keys` — per-API-key aggregates (requests, tokens, cost,
  error count, last-used); the null key groups session traffic and
  pre-attribution history.

Every v2 range is validated to ≤ 366 days before any query runs (R3).

### Usage analytics (A10)

`handlers/usage/handler_analytics.go` — one handler family mounted at five
scope levels. A level is an `analyticsSurface`: how the scope resolves from the
request, which query filters it honours, which breakdown dimensions it offers,
and whether it exposes the raw request listing. The handlers are closures over
a surface, so every level answers in the same shapes and validates by the same
rules. Filters always narrow *inside* the scope (an org admin's `team_id` is a
conjunct on `organization_id`), and a filter a surface does not honour is a
400, never silently ignored.

| Level | Mount | Gate | Filters | Breakdown dimensions | Requests |
|---|---|---|---|---|---|
| caller | `/v1/usage/me/analytics/*` | `RequireAuth` | `model`, `provider`, `api_key_id` | model, provider, api_key | yes |
| team (member view) | `/v1/usage/teams/:teamId/analytics/*` | `RequireAuth` + team in active org + caller on the roster (404 / 403) | + `user_id` | + user | no |
| org (member view) | `/v1/usage/active-org/analytics/*` | `RequireAuth` + `requireDefaultActiveOrg` | + `user_id`, `team_id` | + user, team | no |
| org (admin) | `/v1/admin/active-org/usage/analytics/*` | gateway `org.usage_limits.manage` at the active org | same as member | same | yes |
| platform | `/v1/admin/analytics/*` | `RequireAdmin` + gateway `admin.workspace.manage` (platform) | `model`, `provider`, `organization_id` | organization, model, provider | no |

Every level also offers the fact-table dimensions `workload_class` and `tag`, and every level but platform offers `agent`; a request with two tags counts under both.

Each mount serves six routes (`/requests` only where the table says yes):

- `GET …/summary` — `AnalyticsSummary`: rollup totals for the window
  (requests, tokens, cost, distinct users/keys/models) plus the same for the
  equal-length window before it.
- `GET …/series?granularity=5min|hour|day[&group_by=<dim>&top=1..8]` —
  `AnalyticsSeries`: the activity time-series, optionally split into the top
  groups of a dimension (the client folds the remainder into "other" from the
  ungrouped totals). Granularity defaults from the window (≤2d → 5min, ≤14d
  → hour, else day); 5-minute buckets are refused beyond 31 days.
- `GET …/breakdown?by=<dim>[&sort=tokens|cost|requests&limit=1..200&offset=]`
  — `BreakdownPage`: one page grouped by a dimension with the distinct-key
  total. Rows carry a `label` where core owns the entity (a member's email, a
  team's or organization's name); API keys are auth's and return unlabelled.
  The unattributed sentinel reads as key `none`, which is also the filter
  value that selects it again.
- `GET …/reliability` — `AnalyticsReliability`: outcomes, latency
  percentiles (p50/p95/p99, TTFT), cache tokens and the error classes seen,
  from the raw table.
- `GET …/reliability/series?granularity=` — the same per bucket.
- `GET …/requests?status=&limit=1..200&cursor=` — the scope's raw
  generations, keyset-paginated newest first.

`GET /v1/usage/me/teams` lists the caller's teams in the active org (with role)
for the member-facing picker; no active org yields an empty list.

Member and team views deliberately omit the raw listing: an aggregate of a
colleague's spend is the transparency the home org opted into
(`handler_scoped.go`'s DATA-EXPOSURE DECISION); their individual requests are
not. The platform level stops at cross-organization AGGREGATES — the
`organization_id` filter is one row of the by-organization directory with a
trend and a model/provider mix — and offers no member dimension and no raw
listing: those are a tenant's internals, which platform standing does not
read under the wall (R7); an operator impersonates the owner and uses the org
surface. The platform mount is the RBAC-gated successor of the internal-email
`/v1/usage` surface below, which stays for the CLI and the deprecated aliases.

Windows use `[start, end)`. A date-only end includes the whole UTC day by moving
the exclusive edge to the following midnight. Previous periods are immediately
adjacent and equal in duration. Complete day/five-minute buckets read rollups;
unaligned windows read scoped raw facts so summaries, breakdowns, series and request
lists cover the same instants. Unaligned analytics windows remain capped at 31 days.

The `reliability` and `reliability/series` endpoints read raw `token_usage`
with `percentile_cont` sorts rather than the pre-summarised rollups, so their
window is bounded independently by `tokenusage.MaxReliabilitySpan` (92 days,
covering the 90-day preset); a wider window is a 400. The aggregate
endpoints (`summary`, `series`, `breakdown`) still answer the full range, and
the frontend checks the same bound so it skips the reliability request and
shows the outcome/latency figures as unavailable with an explanation instead
of an error.

Legacy platform readers follow the same half-open boundaries and use exact raw
facts for partial buckets. Cost-to-serve returns a disclosed Other models remainder
beyond its top 50 groups, from the same database snapshot as its totals.

Local data for the page: `scripts/dev/seed-usage-analytics.sh` builds two
organizations, three teams, members, keys and ~50k requests over 90 days
through the API where RBAC matters and direct SQL where it does not.

The three `active-org` handlers funnel through `requireDefaultActiveOrg`, which
restricts ordinary members to the **platform default org**. Any other org must
go through the gateway-gated `/v1/admin/active-org/usage*` surface.

**Platform** (mounted in `routes/v1/admin/admin_route.go`, not `route.go`):
`/v1/usage`, `/by-organization`, `/organizations/:orgId[/trends/daily|/members]`,
`/stats`, `/statistics`, `/trends/daily`, `/leaderboard`, `/users`,
`/users/:userId[/enhanced]`, `/pricing`.

### The internal-email gate

```go
usageGroup := router.Group("/usage")
usageGroup.Use(
    middleware.EnrichPrincipalEmail(r.emailLookup),
    middleware.RequireInternalEmail(),
    middleware.RateLimitMiddleware(100),
)
```

`RequireAdmin` does **not** apply. This is a domain gate, not an RBAC gate — the
org-wide usage dashboard is meant to be reachable by any internal user, not just
platform admins.

1. **`EnrichPrincipalEmail`** — when `principal.Email` is empty and `Username`
   is not email-shaped, looks the user up by `(issuer, subject)`. Handles
   Keycloak tokens that carry no `email` claim.
2. **`RequireInternalEmail`** — no principal → **401**. Otherwise the email
   (falling back to `Username` if it contains `@`) is suffix-matched against
   `"@" + domain` for each domain in **`INTERNAL_EMAIL`** (empty by
   default: no domain is internal until a deployment sets it). No match → **403**, with a warning log carrying only the
   masked domain, never the address.
   One escape hatch: the literal address `preview@tokamak.local` passes when
   `ENABLE_PREVIEW_BYPASS=true`.
3. Rate limit 100.

Auth mirrors the same logic in `services/auth/internal/http/internal_email.go`.

### Deprecated aliases

`/v1/admin/usage/*` 308-redirects to `/v1/usage/*` with
`Sunset: Tue, 01 Dec 2026 00:00:00 GMT` and
`Link: </v1/usage>; rel="successor-version"`.

## Vestigial

- **`TokenUsageDaily.Date`** is tagged `gorm:"column:date"` but the real column
  is `usage_date`. Latent, not currently exercised: the struct is only used for
  table-name resolution, and `GetDailyAggregates` selects `DATE(created_at)`
  explicitly.


## Related

- Endpoints and auth shapes: [api.md](./api.md)
- Passthrough forwarding and the scanner: [models.md](./models.md)
- `INTERNAL_EMAIL` and friends: [env.md](./env.md)
