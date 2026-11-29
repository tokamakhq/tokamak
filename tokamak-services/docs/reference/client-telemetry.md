# Client telemetry, tool adoption and governance

Source-reviewed 2026-09-08 against implementation revision `aab0e195062193265c1045d147e38f424bb54631`. Deploy the backend schema before enabling new client signals or the Tools UI. No live deployment, database,
desktop client or inference validation is claimed. See the
[research and implementation plan](../plans/tool-usage-governance.md).

## Three independent measures

Cline and Goose are no longer supported integrations. Their labels and aliases
normalize to `unknown`, including historical inference grouping; their stored
usage, costs and activity are not deleted. Goose-specific event names use the
generic `other` classification. Standard OTLP and inference API compatibility,
authorization and billing behavior are unchanged.

| Measure | Evidence | Interpretation |
|---|---|---|
| Inference usage | Authenticated routed `token_usage`, sources `proxy`, `passthrough`, `image` | Requests, tokens, latency, exact usage cost and settlement status |
| Client adoption | Bounded caller-declared client label on those requests | Share of observed activity and active credential owners |
| Client activity | Authenticated sanitized OTLP in `client_telemetry_events` | Reported logs, metric samples, spans and `execute_tool` spans |

Insights also exposes session-weighted reconciliation gaps, separately from
member coverage and billing. Definitions and missing-data behavior are in the
[Insights calculation reference](insights-data-model.md#session-reconciliation-gaps).

A client label does not attest an executable. A credential owner may represent
several operators. A model requesting a tool call does not prove execution.
Client tool executions exclude unobserved provider-hosted actions. Installs,
launches, seats, successful tasks and developer productivity cannot be inferred.

The old OTLP log importer wrote `source=otlp` into usage/rollups, potentially
counting client reports alongside inference. It did not make another wallet debit
or quota settlement. The new importer never calls pricing, token usage, quota
finalization or billing. Historical rollups are not rewritten: general historical
views may still contain old imports. Tools uses authoritative raw sources only.

## Claude Pool and server-first metering

Claude Pool selects a server-side credential for the normal `/v1/messages`
inference path. The server records response token/cost evidence through the same
admission, settlement and quota machinery as other routed requests. Pool credential
health observations are not additional billable requests. OTLP remains enabled
where the Claude client supports it and supplies authenticated, sanitized activity
for those sessions; it is never a fallback authority for prices or token usage.

Usage intake rejects legacy `source=otlp` events before journal writes, pricing,
usage persistence or reservation finalization. This prevents future callers from
reintroducing the removed dual-source import. The obsolete OTLP-authority selector
has been removed. A local regression records one pooled server inference event,
then rejects OTLP intake, retry, batch and durable replay paths without another
usage row or quota finalization. Existing tests also cover pool credential rotation
and single outcome observation. Database/production ledger reconciliation remains
unverified locally.

Journal files can survive an upgrade. Legacy OTLP entries encountered during replay
are retained without acknowledgment, usage writes or quota finalization and emit
`usage_journal_nonbilling_telemetry_retained` with the journal ID. The journal rotates
past retained entries so valid server evidence continues to settle. Operators must
reconcile those entries against server evidence; do not resend them as inference
usage or blindly clear the journal. This change does not rewrite historical rows.

## Report contract

`GET <analytics-surface>/tools` reuses each existing personal, team, active-org,
org-admin and platform analytics policy and filter parser. The UI's Tools tab
uses the same source identity and active-organization query scope as its parent.
It clears stale scoped data during transitions and neither fetches nor displays unrelated rollup KPIs. Tool groups and overall inference totals use one PostgreSQL snapshot; overall distinct owners/keys and latency percentiles are independently aggregated.
The maximum elapsed reporting window is 92 days; future end times clamp to now.

| Field | Definition |
|---|---|
| `requests`, `request_share` | Recorded routed requests; tool requests / all requests, including unknown |
| `active_owners`, `owner_adoption` | Distinct credential owner IDs; tool owners / all active owners; tool populations overlap |
| `active_keys` | Distinct observed key IDs, not issued keys or seats |
| `requests_per_minute` | Requests / elapsed minutes in the selected window, not average active-minute throughput |
| `tokens`, `token_share` | Recorded tokens and fraction of total; missing usage is disclosed through `known_usage` |
| `usage_cost_usd`, `cost_share`, `cost_per_request` | Exact recorded cost and allocation/unit cost; money is decimal strings |
| `settled_usage_cost_usd` | Usage cost on settled rows, not a wallet ledger sum |
| `known_status`, `failed`, `error_rate`, `throttled` | Status coverage; failed / known-status requests; 429 count. Pre-record admission refusals may be absent |
| `mean_latency_ms`, `p95_latency_ms` | Latency of recorded evidence, missing when unavailable |
| `attribution_coverage` | Known-labelled requests / all requests |

Undefined ratios and absent evidence are null, not zero. Nonzero money below the UI display precision shows `<$0.0001` (or the corresponding negative bound), with exact decimal values on cost cells. Each response contains
`period`, `totals`, `tools`, `activity`, `attribution_coverage`,
`telemetry_available`, and `warnings`. Provider filtering makes activity unavailable
because telemetry does not establish a verified routed provider. Metric samples
are counted as samples; cumulative values are never summed into usage or cost.

## Ingestion and retention

Existing public gateway paths forward raw OTLP to core authentication:

```
POST /v1/telemetry/users/:userId/v1/{logs,metrics,traces}
POST /v1/metrics/:taskId/v1/{logs,metrics,traces}
```

These are HTTP OTLP endpoints, not gRPC listeners. Send standard protobuf
(`application/x-protobuf`) or JSON (`application/json`), optionally gzip.
Core validates `X-API-Key` or bearer credentials, strips them, and derives
organization, owner, team and key from the authenticated principal. URL IDs and
resource attributes never grant scope; the task path is compatibility routing,
not a resurrected PM task service.

Missing credentials and failed credential validation return 401; a missing authentication service or failed persistence returns 503 (persistence includes `Retry-After: 5`). Limits are 10 MiB compressed
and decompressed and 2,000 records. Invalid/unsupported records receive standard
partial-success counts; malformed payloads are rejected. Accepted timestamps are
within the last 92 days and at most five minutes ahead. Stable event fingerprints
and authenticated scope deduplicate retries; trace/span IDs identify spans even
when replayed with enriched attributes. Inserts are atomic across a batch.

Sanitization omits prompt content, tool arguments/results, log bodies, credentials
and arbitrary attributes. It retains bounded client/operation/model metadata,
status, timing and sanitized metric data/temporality. Since core migration
000108 it also retains the client-declared session identity (bounded to 64
label-shaped characters) and an ALLOWLIST of low-cardinality attributes
(`start_type`, `terminal.type`, `app.entrypoint`, `app.version`,
`vcs.repository.name`, `type` / `token_type` / `gen_ai.token.type`,
`tool_name` / `gen_ai.tool.name`, `decision`); since 000110 the canonical
`kind`, the launch id, and the bounded prompt / request references the client
recorded (see the adapter registry below). Every other attribute
is still dropped before persistence, and no identity grants scope. The daily maintenance job
expires activity after 93 days in bounded batches, independently of financial
usage retention. Missing client exports are missing coverage, never zero usage.
Do not direct exporters at infrastructure collectors when tenant usage attribution
is intended; those collectors have a separate operational role.

## Adapter registry and the launch id

Every client's vocabulary is a **table** in
`services/core/internal/domain/clienttelemetry/adapters.go`: the namespaces it
writes, its record names mapped onto one canonical `Kind` (`user_prompt`,
`api_request`, `api_error`, `tool_result`, `tool_decision`, `token_usage`,
`cost`, `lines_of_code`, `commit`, `pull_request`, `active_time`, …), its
session identity chain, its token-type spellings and where it puts prompt
text. The parser classifies every record through the registry
(`AdapterFor(client)`, falling back to the union of all tables for an
undeclared client), stores the client's own name in `name` and the canonical
meaning in `kind`, and every fold, timeline and insight query reads `kind`.
Supporting Claude Code, Cowork, Codex CLI/App, Copilot CLI, Oh My Pi, Pi,
OpenCode and Jan Agent is therefore nine tables and one parser. A table may set
`IgnoreSpanOps` (only Jan Agent does): its spans are stored as kind `span`
whatever their GenAI operation, because its log events already count the same
prompts, requests and tools. A name in a known namespace
that no table maps is kept with `kind = unknown` and folds nothing; the names
each client actually sends are recorded (never values) in
`telemetry_vocabulary_samples`, bounded to 64 per client and signal.

Session identity is read through a chain (`session.id`, `conversation.id`,
`gen_ai.conversation.id`, `thread.id`, …, on the record then the resource). A
client that reports no identity at all (Oh My Pi) folds into
`launch:<launch id>`: `tokamak launch` mints one random launch id per process
and sends it as the `X-Tokamak-Launch-Id` header on **both** the OTLP exports
and the agent's inference requests (plus the `tokamak.launch.id` resource
attribute), and the request side builds its own `launch:<id>` session under the
same name, so the two meet. The full identity, fold, join and rollup rules —
and every formula behind a Insights figure — are in
[insights-data-model.md](insights-data-model.md).

## Client sessions (Insights)

Core migration 000108 adds `client_sessions`, a projection folded AT INGEST from
the accepted telemetry rows of one export: one row per (organization, user,
`session.id`) with first/last report, the client, allowlisted attributes, the
models seen, event counts (prompts, API requests, errors, tool results and
decisions) and the delta-temporality counters the client reported (lines of
code, commits, pull requests, tokens, cost, active time). Cumulative exports are
never summed. Replays fold nothing because only rows the event insert actually
stored (`ON CONFLICT DO NOTHING RETURNING id`) are folded, in the same
transaction. The projection expires with the events (93 days).

The read side (`domain/clientsessions`, `handlers/usage/handler_sessions.go`)
mounts on the organization-admin surface in full, on the caller's own me mount and, aggregates only, on the platform surface:

```
GET <surface>/activity/summary?tz_offset=<minutes>
GET <surface>/activity/heatmap?grain=hour_weekday|member_hour|day&tz_offset=<minutes>
GET <surface>/sessions?live=true|false&limit=&offset=&sort=last_seen|started|prompts|duration|cost
GET <surface>/sessions/:sessionId
GET <surface>/sessions/:sessionId/timeline
GET <surface>/activity/members | /activity/series | /activity/insights        (member surfaces)
GET <surface>/sessions/:sessionId/summary | /activity/digest                   (+ insights_prompt_summaries)
```

Insights mounts in full on the **organization-admin surface** (`/v1/admin/active-org/usage/analytics`)
with every view. The gateway gates its `/activity/*` and `/sessions*` routes on
`org.admin` (owners and admins); the rest of that surface — spend, requests,
tools — keeps `org.usage_limits.manage`, so a billing administrator reads spend
but not who worked on what. It also mounts on the platform
surface (`/v1/admin/analytics`) with the summary and the `hour_weekday` / `day`
heat maps only — no sessions list, detail, timeline or `member_hour` grain
across tenants. The team and organization-member surfaces do not carry
Insights: a member's session timing is an administrator's view, not a
colleague's figure. The one member-facing mount is the caller's own
(`MeInsightsSurface`, since Home v2): `/v1/usage/me/analytics/activity/summary`,
`/activity/heatmap`, `/activity/digest` and `/sessions*`, pinned to the caller in
the gateway-asserted active organization, with `user_id` / `team_id` refused and
no members, series, insights or regenerate route; Home's "Your day so far" and
the page's My sessions read it ([api.md](api.md)). On top of the gateway gate every Insights handler consults the
organization's `insights` feature (`organization.FeatureInsights`, **off by default**,
toggled with `PATCH /v1/admin/organizations/:id/features` from the platform
console) on each request and answers `403 {"code":"insights_disabled"}` while it
is off, so the switch takes effect immediately. The platform operator's
cross-tenant aggregate (no `organization_id`) honours the same switch in its
query: only organizations that opted in contribute, so an organization that
switched Insights off is absent from the platform picture too. The
`organization_id=none` sentinel is admitted and answers an empty picture
(`client_sessions.organization_id` is NOT NULL). A query narrowed to one team
adds that team's roster so coverage and "no telemetry" rows are exact. `provider` and `agent_id` filters
are refused with 400 (telemetry carries neither), windows are at most 92 days,
a future end clamps to now, and a session outside the caller's scope is a 404.

A session is **live** when its last report is under five minutes old; the
launcher's exporter cadence (logs 15 s, metrics 30 s) is the heartbeat, and
there is no server-side sweeper. Heat maps place each session's span into local
hour slots from the projection alone, so a 92-day organization map is one index
range scan; a session's per-minute timeline reads its own events through the
partial `(user_id, session_id, occurred_at)` index.

**Metered figures are a projection of `token_usage`, joined by evidence.**
Beside the client's own `reported_*` figures, a session carries `metered_*`
(requests, the four token classes, total tokens, cost): the sums over the
`token_usage` rows the `insights-link` job (core 000110, every two minutes)
linked to it, recorded in `session_usage_links` with the tier that joined
them — `request` (the request id the client saw on its response and recorded
in its telemetry), `session` (the session id the agent sent in its request
body or headers), `launch` (the launch id from `tokamak launch`), `window`
(owner, key and time window, the old rule, kept as the last resort), or
`none`. `link_quality` and `attribution.method` name the best tier; for a
window-matched session `attribution.overlapping` marks an upper bound when
another session of the same owner and key overlapped. Where a member's tool
sent no telemetry at all but the requests named a known client, the job builds
a **request-derived** session (`source = "api"`) from the requests alone: a
row with metered figures and no prompts, tools or active time, which becomes
`mixed` if telemetry for the same session id arrives later. The read side
never joins `token_usage` itself, and nothing in this path writes to
`token_usage`, pricing, quota finalization or billing.

Missing telemetry is missing coverage, never zero activity: a member whose tool
is not launched through Tokamak, or who opted out, has no session, and every
response carries that warning. Governance below applies unchanged; Insights does
not rank people and must not be used to.

### People, trend and insights

The Insights redesign adds three member-dimension reads to the organization-admin
surface (never the platform surface, which has no member dimension):

```
GET <surface>/activity/members?sort=active|cost|prompts|last_seen|errors|sessions&tz_offset=
GET <surface>/activity/series?tz_offset=
GET <surface>/activity/insights
```

`members` is the People table: one row per member with a session in the
window — sessions, prompts, API calls and errors, client-reported active time
beside the clipped wall time, lines, commits, PRs, the models used, the last
report, whether they are live, a per-local-day active-time sparkline, and the
metered cost of their sessions (`SUM(metered_cost_usd)` over the member's
sessions; `attribution_overlapping` marks an upper bound when one of them was
window-matched and overlapped another on the same key). The
previous window's active time rides along so the UI can show change. The
organization roster is still not read here (usage authority is not directory
authority): the customer app merges the directory itself when the caller holds
`org.members.view`, and shows members with no row as "sent no telemetry".

`series` is active seconds, sessions and prompts per local day for the window
and for the window of equal length before it, both zero-filled; the previous
line is empty when that window would start before retention. `insights`
answers the Advanced depth: team shares (members, sessions, active time,
metered cost), API calls by model and tool calls by tool (from the event
table, joined through the session row so the scope stays on
`client_sessions`), the client's reliability events (api_error,
api_retries_exhausted, api_refusal, compaction, subagent_completed,
skill_activated), and two fixed-edge distributions (sessions by active length,
prompts per session). `activity/summary` now also carries `api_errors`,
`reported_cost_usd`, `attributed_cost_usd`, `reported_tokens` and `previous`
(the same totals over the previous window, or null outside retention).

Active time is apportioned onto days by the share of each session's clipped
span that fell on the day; it is the client's `active_time.total` sum, not
wall time. Metered cost across a scope (`attributed_cost_usd`, kept under its
old JSON name) is `SUM(metered_cost_usd)` over the sessions in scope, an upper
bound only where window-matched sessions of one owner overlapped on one key.

### Prompt summaries (core 000109, organization opt-in)

`insights_prompt_summaries` (`organization.FeatureInsightsPromptSummaries`, **off by
default**, independent of `insights`) lets Insights answer "what was this person
working on". The chain, end to end:

1. `tokamak launch` asks `GET /v1/me/org-features` and sets
   each client's own prompt switch **only** when the switch is on
   (`OTEL_LOG_USER_PROMPTS=1` for Claude Code and Jan Agent, `otel.log_user_prompt=true`
   for Codex CLI/App, Cowork's `otlpContentCapture: ["userPrompts"]` and Copilot's
   `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=true`; the other launchers
   have no such switch and are not asked)
   (any failure reads as off; the launch banner says so). Native launches and
   launches for organizations that did not opt in unset the variable so a
   stale shell value cannot turn it on.
2. The ingest parser carries the prompt text of `user_prompt` records (the `prompt` attribute, else Copilot's `gen_ai.input.messages`, else `gen_ai.prompt`)
   on `Event.PromptText`, bounded to 16 KiB, separately from `Attrs`; it never
   reaches `client_telemetry_events`. The ingest service blanks it unless the
   organization's switch is on at that moment, and the repository writes the
   accepted ones to `client_prompt_captures` in the same transaction as the
   events, keyed by event so a replay writes nothing.
3. A core job (`TOKAMAK_INSIGHTS_SUMMARY_INTERVAL`, default 2 m) summarises each
   session with captures once it has been quiet for three minutes: one
   OpenAI-compatible chat completion on the organization's **internal model**
   — the catalog model a platform administrator picked for it in the platform
   console (Organizations → Internal model, `organizations.internal_model`),
   resolved through the same catalog → provider selection as
   `/v1/chat/completions` and sent through the same upstream forward as the
   public routes (endpoint selection, provider credential, capacity and
   cooldowns). The provider's kind picks the wire shape: Anthropic Messages
   for `anthropic` providers — whose native route may serve from the
   organization's Claude Pool, with the same credential order and rotation
   `/v1/messages` applies to a caller's body — and OpenAI chat completions
   for everything else, which is how the Jan Router serves Claude, GPT/Codex
   and Gemini models alike. The platform pays through the credential the
   provider already holds. Organizations
   without a chosen model use `TOKAMAK_INSIGHTS_SUMMARY_MODEL` when set (routed
   the same way); when `TOKAMAK_INSIGHTS_SUMMARY_BASE_URL`, `_API_KEY` and
   `_MODEL` are all set they go to that external endpoint instead (the
   original shape). With none of these an organization is left out of the
   sweep and its summary routes answer 503 `summaries_unavailable`; the call
   is not metered in `token_usage`. The model gets the prompts in order (each cut to 1,500
   chars, 60,000 per call), the tools that followed each, and the session's
   counters, and must answer JSON: a paragraph, theme tags, one sentence per
   prompt. `client_session_summaries` stores that; the captures it consumed
   are deleted in the same write. Captures older than
   `TOKAMAK_INSIGHTS_SUMMARY_CAPTURE_RETENTION` (72 h) are swept unsummarised.

   Session generation uses durable `insights_summary_claims` ownership (core
   migration 000143), shared by the job and direct summarisation calls. Each
   acquisition has a new UUID token and an increasing per-session fence. A
   one-minute lease renews every 20 seconds, but cannot extend beyond five
   minutes from acquisition. Independent replicas skip live claims; completion,
   renewal and release all reject expired or superseded ownership. No database
   transaction or row lock spans the model call. A model call can repeat after
   expiry; this is fenced persistence, **not** exactly-once model execution.

   Each service instance shares three session-generation slots across its
   sweeps and direct calls; a sweep attempts at most 25 claims, acquired only
   when a slot is available. Eligible, never-attempted sessions precede retries,
   then the oldest last attempt goes first. Failed generation/parsing retains
   captures and retries after one minute, doubling to a 30-minute maximum;
   `no model` discovered during generation defers five minutes. Without a
   deployment default, organizations lacking an internal model are filtered
   before claiming. Completion atomically stores the summary and deletes only
   the consumed IDs inside that session's organization/user scope; new arrivals
   remain pending for a later summary that folds the previous history. The
   retention sweep has its own 15-second budget, independent of generation's
   budget. Claim metadata holds no prompt text and is neither authorization nor
   billing evidence. Prompt, capture and digest limits remain unchanged.
4. Digests are generated on read from the session summaries in scope —
   organization, one member (`user_id`), or one team (`team_id`) — in two
   cached layers, both keyed by the reader's UTC
   offset (`tz_offset`, clamped to ±14 h) so the window and its days follow
   the reader's calendar:
   - **Day texts** (`insights_day_digests`): one headline, up to five bullets
     and themes per local day that has summarised sessions, written from that
     day's summaries only (at most 120). A day that ended more than two hours
     ago (`DaySettle`) is final: it is rewritten only when one of its sessions
     is summarised for the first time, never by `regenerate` or by a rewritten
     summary. The current day is rewritten on `regenerate`, when its
     summarised count moved and its text is ten minutes old (`DayMinAge`), or
     when a summary was rewritten after it and it is 30 minutes old
     (`DigestStaleAfter`). A day with sessions but no summaries costs no call.
     One read writes at most 14 days (newest first, three at a time); the rest
     answer `status: "pending"` and fill on later reads.
   - **Period text** (`insights_digests`): a headline, three to six
     highlights (title, detail, who, days) and themes, written from the day
     texts rather than every session, and served while the day texts it read
     are unchanged (`source_fingerprint`), with a one-minute floor
     (`DigestMinAge`).

   Every day line's counters (sessions, summarised sessions, people, prompts,
   commits, pull requests, lines, active time, most active people, teams) are
   read live on each call; only the text is cached. A failed generation never
   removes text already written: the cached version is served with
   `stale: true`, and with nothing cached the response still carries every
   counter plus an `error` sentence instead of failing the request. The
   response's `fresh` flag says whether the period text was written by this
   call; `summary` repeats `headline` for readers built before highlights.

```
GET  <surface>/sessions/:sessionId/summary
GET  <surface>/activity/digest[?user_id=|team_id=]&tz_offset=
POST <surface>/activity/digest/regenerate[?user_id=|team_id=]
```

Every summary route sits behind the surface gate, the `insights` switch and the
`insights_prompt_summaries` switch (`403 summaries_disabled`), and answers
`503 summaries_unavailable` when no model is configured and
`404 summary_pending` while a session has no summary yet, or
`404 summary_no_prompts` for a request-derived session no prompt will reach (the
Insights MCP summary tool returns the same codes). Summaries never quote
a prompt; the model is instructed to describe, not quote, and to leave out
secrets, personal data and code. Generated text is labelled as generated text
in every response (`warnings`) and in the UI. None of this touches
`token_usage`, pricing, quota or billing.

## Governance and operating decisions

Use existing authenticated organization/team/user/key attribution, usage limits,
rate controls and credit admission to govern consumption. RBAC answers who may
act, limits cap usage, and billing settles money. These remain separate systems.
Client labels must not select an organization, grant privileges, bypass a budget,
or change pricing. No tool surcharge or client-specific enforcement was added.

Compare request/token/cost shares with coverage first. Investigate unexpected
volume, 429s, errors or cost per request within the relevant organization and key.
Do not automatically revoke users or rank productivity from these measures.
Client shell/filesystem/MCP permissions and enterprise egress controls remain
client responsibilities; Tokamak adds no server-side tool execution.

For an added client or version, use the repository integration and telemetry
maintenance skills. Verify supported headers/exporters, native settings
precedence, model roles, secrets, caller scope and error coverage before enabling
new labels or changing metrics. Model compatibility and live metering remain
release validation tasks on an authorized test deployment.

## Validation evidence

Local Go lint/tests/build and focused parser, replay, auth-scope, denominator and exact cost tests passed. PostgreSQL migration/ACL/atomicity/grouping-query tests require
`TOKAMAK_CORE_TEST_DB_DSN` and were skipped locally; no Docker or database was
started. Shared analytics: 56 tests and typecheck passed; customer web: 416 tests; admin: 19 tests; both apps passed production/TypeScript builds. Rust: 262 unit tests, 9 process tests, strict Clippy and formatting passed. The offline Bash launch suite passed 41 checks with 7 live checks skipped; the broader Git Bash suite has
installer/orchestration failures and is not reported as fully passing. See PR
check results for Linux/Windows CI. Repository `make fmt` hits a Windows recursive
gofmt race; changed Go files were formatted directly.

## Primary evidence

[OpenTelemetry GenAI metrics](https://github.com/open-telemetry/semantic-conventions-genai/blob/main/docs/gen-ai/gen-ai-metrics.md)
and [spans](https://github.com/open-telemetry/semantic-conventions-genai/blob/main/docs/gen-ai/gen-ai-spans.md)
are Development conventions: reported execution and sensitive-content handling
inform the supplemental activity design, not a stable billable contract.
[FinOps unit economics](https://www.finops.org/framework/capabilities/unit-economics/)
and [allocation](https://framework.finops.org/framework/capabilities/allocation/)
support explicit cost units, attribution coverage and denominators.
[OWASP authorization](https://cheatsheetseries.owasp.org/cheatsheets/Authorization_Cheat_Sheet.html),
[Excessive Agency](https://genai.owasp.org/llmrisk/llm062025-excessive-agency/) and
[Unbounded Consumption](https://genai.owasp.org/llmrisk/llm102025-unbounded-consumption/)
support server-authoritative scope, least authority and consumption controls.
[NIST AI RMF Core](https://airc.nist.gov/airmf-resources/airmf/5-sec-core/)
supports documented evidence limits and monitoring. The implementation choices
above are our application of these sources, not compliance certification.
