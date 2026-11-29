# Usage, metering and reporting consistency audit

Reviewed 2026-09-05. The initial scan used `070a2905624c43bc6df6eed63c15cd0313f0bae8`;
implementation was rebased onto `44c5a31f` and includes core migrations 000093–000094.
This is a source and isolated-test audit. No deployed customer records were read or changed.

## Changes

| Finding | Remediation |
|---|---|
| Missing Responses usage and cached input | Read nested terminal response usage and normalize `input_tokens_details.cached_tokens` as a subset of input. Preserve explicit zero usage. |
| Settlement dropped request dimensions | Carry key, team, stream, duration, TTFT, status, error class and finish reason through credit-gate, settlement and database projections. |
| Volatile capture and failed batches | Core initializes a filesystem journal before serving requests. Non-OTLP `Record` and `Submit` persist normalized identity, timestamp, attribution and price before returning ownership. Replay writes a page in one transaction, bisects failures to isolate bad records, and retains unacknowledged evidence. |
| Timestamp-dependent uniqueness | Migration 000093 adds a transactional identity registry and raw-table trigger. Identical replays across timestamps/partitions insert nothing; different evidence under the same identity fails. Existing identities are backfilled once during a bounded write maintenance window; raw history remains unchanged. |
| Inconsistent report windows | All usage readers use `[start, end)`. Date-only end includes that entire UTC day. Complete buckets use rollups; partial buckets use scoped raw facts. Previous periods are adjacent and equal in duration. Legacy report readers follow the same boundary. |
| Large responses lose usage | A bounded structural JSON projection discards generated content while retaining envelope/usage fields. It handles large terminal Responses events and multiline SSE data without tail-key heuristics. |
| Disconnected streams look successful | Continue bounded upstream reading after client writes fail; persist interruption classification and terminal usage/finish reason. Missing usage creates an explicit `usage_reported=false` request fact, displayed as Unknown in the shared request table without discarding the provider finish reason. |
| OTLP acknowledgements conceal loss | Malformed JSON/oversized payloads receive 400; missing identity receives 401; persistence failures receive retryable 503. Unsupported metrics/traces receive 501. Invalid and unsupported records are counted in OTLP partial-success responses after all valid siblings are persisted. |
| OTLP drops key scope | Carry the auth-validated key organization and team through the validation adapter, middleware and ingest service. Do not guess an unbound key's organization from current membership. |
| Retention destroys evidence | Automatic partition deletion is blocked, including when a retention value is configured. All raw history remains queryable. Migration 000094 provides bounded, transactional DEFAULT-to-month relocation without altering usage totals or seals. |
| Reconciliation never revisits old facts | Add an independent bounded historical sweep with a PostgreSQL cursor shared across replicas and restarts, cycling through settled attempts without moving the live forward watermark. Old missing facts and rollup damage become findings. |
| Cost-to-serve silently truncates after 50 groups | Return the total model/provider count and exact Other models remainder. The UI discloses the grouping and includes every remaining request and cost. Totals and model rows use one repeatable-read snapshot. |

The sources of truth remain distinct: provider reports supply token evidence;
`token_usage` contains request facts; rollups derive aggregates; settlement and
outbox records describe core's money decision; the billing ledger describes wallet
effects. Usage cost must not be equated with wallet debits. OTLP describes work
performed elsewhere and does not receive a fabricated Tokamak execution ID.

## Operation and rollout

- Apply migrations as the deployment's maintenance owner. An installed usage
  maintenance boundary requires its documented migration window; do not grant the
  application ad-hoc DML rights on rollups or financial tables.
- Migration 000093 requires a write maintenance window: pause usage writers and
  run as the maintenance owner with `USAGE_IDENTITY_MAINTENANCE=true` for that
  migration process only. Ordinary auto-migration refuses a populated upgrade
  before taking the write-blocking lock. Empty installations need no opt-in.
  Remove the flag before resuming application writers. It locks the partitioned parent and partitions,
  backfills historical identities once, and attaches the trigger. Locks time out
  after 5 seconds; the backfill statement times out after 15 minutes. Benchmark
  the history scan on a restored database before rollout; failure leaves the
  migration unapplied and requires a longer planned window, never bypassing the
  registry. Identical historical duplicates share one registry entry; conflicting
  historical payloads create a fail-closed marker and retain every raw row.
  Fresh inserts subsequently probe only the registry primary key. This PR's
  unmerged 000093 is revised in place; no applied production migration is reused.
- The daily startup/24-hour partition sweep runs during continuous traffic.
  `ensure_usage_partition` returns existing partitions before table locking. New
  empty partitions use `ATTACH PARTITION` with `SHARE UPDATE EXCLUSIVE` on ONLY
  the parent. DEFAULT locking is NOWAIT; a busy or populated DEFAULT defers
  creation with an explicit warning instead of moving facts or scanning history.
  DEFAULT can contain facts after downtime, failed pre-creation, or late events;
  it is not assumed unreachable. Those facts remain queryable.
  Operators can run `SELECT <schema>.relocate_usage_partition(<month>)` during a
  write maintenance window to move the target range and attach its partition.
  This separate entry point takes an exclusive lock and preserves trigger modes,
  settlement seals and rollups; the installed runtime role cannot execute it.
  The runtime may call only the online creation function. Historical DEFAULT
  facts outside the target month may also require this operator path, since the
  online path deliberately avoids a historical validation scan under lock.
- `USAGE_JOURNAL_DIR` defaults to `data/usage-journal`. Mount persistent storage for
  each core replica. Compose mounts a named volume at `/app/data/usage-journal`.
  Do not share a journal directory between independently active replicas.
  The image creates this mount point for UID 10001. Existing volumes retain their
  old ownership: preserve pending files and correct directory ownership to UID
  10001 before restarting. Startup probes write, fsync, rename and directory sync
  under the actual runtime UID and fails before HTTP intake if storage is unusable.
- `USAGE_WRITER_BATCH` bounds a replay page; `USAGE_WRITER_FLUSH_MS` controls polling.
  Stop leaves unfinished entries durable for restart. The old memory queue is used
  only by callers that construct the service without the production journal.
  Intake holds the writer mutex only for admission, then performs I/O concurrently;
  Stop rejects new submissions and waits for previously admitted writes.
  Replay is a fair retry queue, not FIFO. Events freeze identity, event time,
  attribution and prices; rollups are additive, and quota finalization is
  idempotent by reservation group. Reordered replay cannot change those facts.
  The batch procedure keeps its scalar return/permissions and supplies a
  transaction-local inserted-ID receipt for operational metrics; receipts are
  used only after commit, so a mixed replay/new batch does not count old rows again.
- Monitor `tokamak_usage_journal_pending`, `usage_journal_pending`,
  `usage_journal_intake_failed`, `usage_journal_read_failed`, and
  `tokamak_usage_write_results_total` (inserted/replay/conflict/failed).
  Invalid/conflicting evidence is retained for investigation, never deleted on a
  retry limit. Preserve a copy before repairing a pending journal entry.
- `USAGE_RETENTION_DAYS > 0` now logs `usage_retention_blocked`; it cannot delete raw
  evidence. Storage grows until a separately designed archive/read-through policy
  is available. The current change intentionally favors complete reports.
- Upstream capture after client disconnect is bounded to ten minutes and the HTTP
  client's own timeout. Requests without terminal evidence stay explicitly unknown.

OTLP remains synchronous: acceptance follows persistence, and exporter retries own
recovery of a failed export. Journal acceptance on inference paths means durable
pending capture, not that a dashboard has already refreshed. Financial settlement
continues through its existing atomic typed operations. Both pre-billing and
bypassed inference deliberately retain requests with no reported usage as
`usage_reported=false`, including a bare HTTP 200. The real provider finish
reason is preserved; `usage_not_reported` remains a fallback only when no finish
reason arrived. This records the request, not
fabricated tokens or a charge; the shared request table displays Unknown.

## Verification

A review follow-up adds concurrent intake/shutdown tests, no-ID synthesis
for skipped events, malformed SSE recovery between completions, mixed OTLP
partial-success/retry tests, batch poison isolation, reservation-finalization retry,
and historical identity adoption with committed batch receipts. Restricted-role
migration tests also verify registry/trigger ownership, denial of runtime registry
DML (including column grants), and maintenance uninstall/rollback/reapply/reinstall. Journal tests also
pass in the Dockerfile's runtime stage as UID 10001 with a fresh named volume,
including rejection of an existing unwritable directory. The local full Docker build stalled downloading Go modules; the full Docker image
and all CI integration suites subsequently passed for 7b0db36a. Each follow-up
commit must pass the same required checks before merge.

Regression coverage includes Responses JSON/SSE parity, cache classes, explicit
zero counters, multi-megabyte terminal events, multiline/chunked delivery, client
disconnect, OTLP retry responses, journal restart/rotation, historical reconciliation,
request-dimension propagation and half-open period calculations.

Real PostgreSQL 18 tests apply migrations in an isolated PostgreSQL database and check:

- identical cross-month replay inserts once; conflicting evidence is rejected;
- exact-window totals, series and reliability agree;
- the final microsecond of a selected day appears in both raw and rollup views;
- all 51 model/provider groups contribute to the top 50 plus remainder;
- moving a populated DEFAULT range preserves one fact and one contribution to each rollup;
- real settlement preserves scoped request dimensions and exact decimal cost.

Validation completed locally: all backend module tests and builds; Go vet, route,
header and dependency lints; customer web 382 tests; admin 18 tests; shared analytics
46 tests; and both apps' TypeScript builds. The five shell lints passed under Git
Bash with CRLF stripped from their input, because the native Windows `make lint`
invocation selected WSL and failed on CRLF shell syntax. No scripts were changed.

Run the targeted migration suite with an isolated `TOKAMAK_TEST_DATABASE_URL` and
`TOKAMAK_CORE_DB_SCHEMA`. Its harness drops/recreates that schema. Never point it
at deployed data.

## Historical reconciliation and limits

The read-only [audit SQL](../../scripts/usage-consistency-audit.sql) compares raw
facts against both rollups and settlement evidence. Run with exclusive UTC date
bounds and a maximum 31-day window:

```sh
psql "$AUDIT_DATABASE_URL" -v start_date=2026-09-01 -v end_date=2026-09-06 \
  -v usage_schema=llm_api -f tokamak-services/scripts/usage-consistency-audit.sql
```

It emits aggregate counts and differences, not customer records, and rolls back its
read-only transaction. Historical duplicate rows are reported, not automatically
removed; sealed financial evidence requires an explicit reconciliation decision.

No code audit can certify that every historical provider event arrived. These
changes cannot reconstruct usage lost before capture, recover deleted partitions,
or protect journal files on discarded/failed storage. A process failure before
observed provider evidence reaches durable storage remains a capture boundary.
Finalizer recovery can use only evidence that was persisted. No production
backfill, deployment, wallet mutation or broad historical replay was performed.
FOCUS export and outcomes retain the repository owner's separate review boundary.

The partition follow-up tests hold live parent-writer and DEFAULT-reader locks
while exercising online creation, inspect the actual PostgreSQL lock mode,
verify immediate deferral of busy/populated DEFAULT, and check that only the
maintenance owner can relocate facts. PostgreSQL documents the lock distinction
between CREATE PARTITION and ATTACH in its
[partition maintenance guide](https://www.postgresql.org/docs/current/ddl-partitioning.html#DDL-PARTITIONING-DECLARATIVE-MAINTENANCE).

The historical cursor locks one bounded page with `FOR UPDATE SKIP LOCKED` and
commits progress only after checking the page. Concurrent replicas skip a claimed
page; failures retry it. An empty page resets the historical cursor for the next
complete sweep. Forward cursor fields are unchanged. Legacy daily/hourly/minute
cost trends now emit decimal strings, matching the exact analytics totals; the
chart converts to a number only when rendering.

The next review pass also verifies maintenance opt-in before writer locks, a
separate usage-presence flag through batch and settlement storage, preservation of
real finish reasons, decimal legacy trend JSON and shared historical pagination.
The complete PostgreSQL 18 migration suite passed in 418 seconds, including
upgrade/rollback and deliberately corrupted settlement fixtures. The full core
unit suite and lint checks passed (shell checks used the Git Bash workaround).
Frontend validation passed 382 customer, 18 admin and 49 shared analytics tests,
plus both application and shared package TypeScript checks.
