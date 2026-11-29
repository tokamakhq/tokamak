# Token economics implementation

## Cost evidence and provider selection

Usage facts carry `cost_basis`, `pricing_version` and a request routing decision.
Historical rows remain `unknown`; no migration rewrites sealed historical money.
New settlement records distinguish committed charges from shadow observations.
Bypassed requests retain an estimate labelled `not_billed_bypass`.

The cost-to-serve panel computes estimated contribution only for committed charges
with complete catalog supplier pricing. It also reports estimates, unbilled
amounts, unknown historical bases and supplier estimates separately. Supplier
estimates are not invoices; usage costs are not wallet debits.

Provider selection records complete USD request quotes for the same model.
Request quotes are observation-only until a server-approved workload profile permits
the measured model. Decisions record both the recommended and actual provider.
The input estimate is request JSON length divided by four; expected output defaults
to 1,000 tokens and is configurable with
`TOKAMAK_ROUTING_EXPECTED_OUTPUT_TOKENS` (1–1,000,000). These assumptions are
stored with candidate quotes and the selected provider. Missing dimensions,
non-USD rates, duplicate rates and negative prices cannot win a cost comparison.
When no complete quote is available the configured candidate order is retained.
No cross-model substitution or measured quality improvement is claimed.

Caller workload labels admit at most 200 distinct labels per organization per UTC
day; further labels become `other`. Labels never affect authorization or billing.

## Validation boundary

Local fixture tests cover quote inversion, missing rates, explicit zero rates,
foreign currency, a populated migration upgrade, cost-basis separation and
rollback/reapply. Production configuration and realized cost savings require
separate verification.

## Runs and trustworthy outcomes

Core migration 99 and auth migration 27 add reporter namespaces, immutable workload
definitions and run identity. `POST /v1/workload-runs` takes `external_id`, `workload`
and `acceptance`. Reusing a workload name under the same reporter requires the same
acceptance definition; version the name when changing the rubric. A repeated external
ID returns the same run. `GET /v1/workload-runs/{runId}` returns costs by basis,
normalized metering quantities, coverage and provider children (bounded detail lists).
`POST /v1/workload-runs/{runId}/end` takes `state: completed|failed`.

Send `X-Tokamak-Run-Id` on inference. The server validates ownership and the open run
before upstream work. Headers never authorize another organization. A run expires
for new requests after 31 days; already admitted work may settle after it ends.
Run cost is all linked executions, including failed attempts; provider child amounts
are evidence, not additional customer charges. Original provider usage bodies are
not retained; `tokamak.run.v1` exposes the stored normalized quantities.

Reports require `org.outcomes.report`. The identity key is organization, authenticated
reporter namespace, kind and external ID. Exact replays return the existing report.
Amendments require `expected_revision` and `revision_reason`; they invalidate prior
acceptance verification. Runs and observed executions can belong to only one primary
outcome. Revisions retain prior allocations. A durable reconciliation queue refreshes
cost when late usage arrives. Execution-linked amendments return the cumulative durable
allocation totals immediately, including executions retained from earlier revisions;
run-linked amendments retain the last projection while reconciliation is pending. Time windows remain exploratory and legacy/unlinked
reports are excluded from trusted attribution totals.

`POST /v1/outcomes/{outcomeId}/verify` requires `org.outcomes.verify` and a session or
management credential. Its body includes `expected_revision`, `status` (accepted,
rejected, pending or reverted), `rubric_version` and `reason`. Reporting alone never
verifies acceptance. Verification is append-only evidence at the active organization.

CLI: `tokamak run begin --external-id ci:123 --workload code-v1 --acceptance "CI passes"`,
`tokamak run show --id <uuid>`, `tokamak run end --id <uuid> --state completed`, and
`tokamak outcome record --file report.json`. Orchestration through the Tokamak router
opens a server run, supplies the correlation header and retains the ID in local run
folders. CLI-owned commits include a `Tokamak-Run` trailer. External provider profiles
are outside router metering. Failed end reporting prints the recoverable run ID.

Outcome reports sent from CI (for example the workflow in
[value-outcomes.md](value-outcomes.md#github-action)) must carry an external ID and
explicit execution or run IDs. Retries must not change the report, and a reported
acceptance is not promoted automatically. No reusable GitHub Action is published
from this repository.

## GitHub evidence and comparison policies

The optional [GitHub evidence adapter](../architecture/adr/0004-github-economic-evidence.md)
is a read-only evidence adapter, not a bot. Configure `TOKAMAK_GITHUB_APP_ID`,
`TOKAMAK_GITHUB_PRIVATE_KEY`, `TOKAMAK_GITHUB_WEBHOOK_SECRET` (at least 32 bytes) and
`TOKAMAK_GITHUB_APPROVED_BINDINGS` (JSON mapping installation IDs to organization IDs).
The operator must independently verify installation ownership before adding a binding.
The App needs pull requests, contents metadata and commit statuses read plus checks
write. Subscribe to pull_request, pull_request_review, check_suite, workflow_run,
push and installation events. No credentials are stored in these telemetry tables.

An organization administrator records the second approval under Organization settings,
or `POST /v1/integrations/github`, naming the installation, permitted reporter namespace
and exact required CI check names. Approvals are immutable; uninstall/suspension deletes
the binding and stops ingestion. The exact public webhook is
`POST /v1/integrations/github/webhook`, authenticated with GitHub HMAC SHA-256.
All other integration routes require active-org `org.admin`; platform standing is
insufficient. Read evidence with `GET /v1/integrations/github/evidence`.

The worker refreshes current PR metadata instead of trusting event order. It reads
run IDs from commit trailers and PR markers (`<!-- tokamak-run: UUID -->`), allocates
only the approved reporter's runs, and reconciles one neutral `Tokamak cost` check by
external ID and App ID. Existing primary allocations cannot be stolen. Delivery IDs,
digests and minimal queue metadata support retries; new deliveries during a refresh
remain queued. Installation tokens are memory-only, and redirects never receive them.
PR/commit bodies are parsed in memory and never retained. Metadata responses are
bounded; oversized/paginated responses fail closed and leave acceptance pending rather
than inferring completeness. PRs beyond these bounds need operator investigation.

The default rubric requires merge, every configured check green on the same head,
and 14 elapsed days without an observed default-branch revert trailer. Conventional
`This reverts commit SHA` trailers are recognized. Missing webhooks or nonstandard
reverts remain an observation limitation; this is not proof that no possible revert
occurred. Review-event counts are rework indicators. No business-value score is inferred.
Evidence and costs refresh hourly even without a new webhook; failures retry with backoff.

`/settings/economics` provides workload comparisons. Declare the baseline/candidate
names, cost basis and latency SLO with `POST /v1/workload-experiments` before collecting
runs. A user session can compare its own runs and keys in the active organization.
`GET /v1/workload-experiments/{experimentId}` includes all cohort costs, including failed
attempts; accepted outcomes are distinct primary outcome IDs. Zero acceptance makes
cost per accepted undefined. Unlinked work, absent usage and missing prices block promotion.

Promotion (`POST .../{experimentId}/promote`) requires `org.outcomes.verify`, a user
session, at least 30 distinct outcomes per cohort, identical model sets and acceptance
definitions, complete pricing in the declared basis, no pending/overlapping outcomes,
a conservative 95% quality lower bound above -2 percentage points, at least 10% cost
improvement and the predeclared p95 SLO. Wilson interval endpoint subtraction with
Bonferroni coverage supplies the conservative bound; 30 perfect outcomes are generally
insufficient for a 2-point tolerance. These gates do not establish randomized sampling
or independence of user-supplied outcomes; the pilot protocol must establish those.

The server rechecks the evidence under outcome locks before approving the same-model
quote policy. Approval lasts 30 days, affects only the measured candidate workload's
run headers and model IDs, and is revoked when included acceptance or late cost evidence
changes. Other requests keep the quote in observation mode. The collection window is
90 days and comparisons are bounded to 10,000 runs per cohort. Detail displays are bounded
independently from aggregate totals. Rollback removes adapter/experiment metadata; retained
outcome history remains separate from billing's immutable financial evidence.

The [pilot harness](../../../qa/token-economics/README.md) provides 40 development
cases and 10 holdout cases with no harness response cache. It records failures as work,
keeps reports separate from acceptance verification, and does not claim a completed
pilot, statistical sufficiency, real supplier invoices or measured savings.
## Storage and routing guarantees

Core migration 98 adds cost provenance after settlement recovery in migration 97.
The cost-basis constraint is
`NOT VALID`: new writes are checked immediately without scanning historical
partitions under the initial exclusive table lock. Existing rows default to unknown.

Observation-only requests preserve the legacy minimum-rate selector and Jan tie
preference. Complete request quotes are recorded as recommendations; only an
approved same-model workload applies them. Model-list deduplication retains its
legacy pricing policy, rather than assuming a fixed token mix for presentation.

Routing evidence retains at most 32 candidate quotes per request and explicitly records
the total count and truncation. Selection still considers every eligible candidate.

### Workload label retention

The label dictionary retains up to 200 labels per organization per UTC day for
the lifetime of the corresponding usage history. It has no independent TTL:
removing labels while replayable usage remains could change normalization and
break identity comparison. This intentionally trades growing compact metadata
for stable historical evidence; any future history archival must coordinate
dictionary retention with the usage and replay-identity retention policy.

### GitHub delivery retention operations

Delivery IDs and body digests are replay-protection tombstones, not disposable queue
entries. Retain them while the webhook signing secret that accepted them can still
be used. Operators should review this table's size monthly and provision capacity
for the configured installation's event volume; there is no automatic age-based
pruning job. A backup or archive does not by itself permit deleting live tombstones.

If capacity requires archival, use a planned maintenance window: pause webhook
intake, drain in-flight handlers, archive and verify the pre-cutover tombstones in
restricted storage, and rotate the webhook secret in GitHub and every core replica.
Verify that the old secret is rejected everywhere before removing any archived
pre-cutover rows. Resume intake only after this verification, retain all post-cutover
rows, and reconcile missed notifications from current GitHub state. Never restore the
old signing secret after its tombstones have been removed. Without a verified rotation
and recoverable archive, retain the live rows. This is an operator procedure, not an
implemented archival service or a claim that a rotation has been performed.

An approved installation can attribute the permitted reporter's unallocated runs from
repository metadata. Run UUIDs are identifiers, not secrets or proof of PR authorship;
only map repositories whose metadata writers are trusted for that reporter namespace.
Existing primary allocations and other organizations/reporters remain protected.
