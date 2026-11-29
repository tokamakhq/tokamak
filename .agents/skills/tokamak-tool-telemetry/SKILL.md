---
name: tokamak-tool-telemetry
description: Maintain Tokamak client attribution, tool adoption analytics and nonbilling OTLP telemetry while preserving scope, metering and governance boundaries.
---

# Maintain tool telemetry and governance

Read root and backend AGENTS.md, then
`tokamak-services/docs/reference/client-telemetry.md`. Trace a change through
client headers/exporters, `clientidentity`, `usagemeta`,
`domain/clienttelemetry`, `domain/toolinsights`, repositories, usage
routes/gateway policies and shared `packages/analytics`. The two apps consume
the shared source; do not fork logic.

Determine the evidence before adding a metric. Routed usage sources are proxy,
passthrough and image. OTLP is supplemental activity in client_telemetry_events;
never send it to token usage, pricing, quota finalization or billing. Preserve
the usage intake, batch and durable replay rejection of legacy source=otlp
events. Replay must retain rejected legacy evidence for reconciliation while
valid server entries continue; never acknowledge or settle rejected client
reports. Claude Pool selects a server credential on the normal metered inference
path; its OTLP is activity only. Historical rollups may contain old OTLP
imports. Never claim a new wallet debit existed without ledger evidence, or
silently rewrite historical financial records.

Document numerator, denominator, elapsed window, overlap and unknown/missing
coverage. Calculate overall and per-tool aggregates from one database snapshot;
overall distinct owners, keys and percentiles cannot be summed from groups.
Active owners are credential owners, not people or licensed seats. Requested
tool calls are not executed tools; execute_tool spans are client reports. Do not
sum cumulative metric exports. Money remains decimal strings and backend money
types. Settled usage cost is not a wallet sum. Model/provider attribution from
untrusted client attributes cannot support pricing or provider filtering.

Derive scope only from authenticated principal/key bindings and existing surface
policies. URL IDs and bounded client labels never grant tenant authority.
Preserve the platform/org wall, key restrictions and active-org invalidation.
Use existing limits/credit controls; client labels must not become enforcement
authority. Client-side shell, filesystem and MCP permissions remain outside
router execution.

A new client label goes into `clientidentity.Aliases` and its SQL mirror
`tokenusagerepo.clientExpr` together (a test checks both directions); never
accept a bare vendor name that could claim another product of that vendor
(`jan-agent`, not `jan`). A client whose log events already report its prompts,
requests and tools sets its adapter's `IgnoreSpanOps` so its spans never fold a
second time; keep the zero value for a traces-only client (OpenCode).

For OTLP changes, verify current primary OTel wire/convention docs; GenAI
conventions may be Development. Test JSON/protobuf, compressed/decompressed
bounds, early record caps, partial success, stable scoped replay IDs, atomic
storage, expiry and credential stripping. Default storage excludes bodies,
prompts, tool args/results and arbitrary attributes. Check migration numbers
against the current tree/open work. Use a configured test DB only within the
user's authorized environment; skipped database checks must be reported.

Test exact costs, missing-vs-zero ratios, request-source exclusions, scope
filters, unknown labels and stale frontend data during filter/identity
transitions. Suppress hidden legacy rollup queries in Tools and preserve visible
nonzero costs below display precision. Update the canonical telemetry reference,
usage/API docs, public usage guidance and research evidence when definitions
change. Reassess official OTel, FinOps, OWASP and NIST sources for new
governance decisions; distinguish recommendations from implemented controls and
from deployment validation.

Insights (`domain/clientsessions`, `domain/insightlink`, `domain/insightsummary`, `packages/analytics/src/insights`; formulas in `tokamak-services/docs/reference/insights-data-model.md`)
is a projection over the same telemetry: keep the ingest fold on ACCEPTED rows
only (the insert's RETURNING), never sum cumulative metric exports, keep the
attribute allowlist in `clienttelemetry.AllowedAttributes` short and
low-cardinality, keep `session.id` a grouping key that grants no scope, and
keep the metered figures a projection of `token_usage` that only the `insights-link` job writes (evidence tiers request, session, launch, then owner+key+window), never a read-time join or a second ledger. The
platform surface answers aggregates only: no sessions list, detail, timeline or
member grain there. The caller's me mount (`MeInsightsSurface`) serves only the caller's own sessions and day digest; members, series, insights and regenerate stay on the org-admin surface, which the gateway gates on `org.admin`.
