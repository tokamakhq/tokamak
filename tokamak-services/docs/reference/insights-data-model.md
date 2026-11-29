# Insights data model and calculations

Source-reviewed against core migration 000110 and the later changes that joined labels onto settled rows and added the `jan-agent` table (2026-09-29). This is the calculation reference for every figure
Insights shows: where it comes from, the exact formula, and what it must never be
confused with. Update this file in the same PR as any change to the parser, the
fold, the reconciler or the read queries.

## Session reconciliation gaps

The summary's `reconciliation` counts use one aggregate snapshot of the filtered
`client_sessions` projection, with the same overlapping-window, scope and platform
opt-in predicates as session totals. `usage_sessions` counts rows with
`metered_requests > 0`; `usage_without_telemetry` is the subset with `events = 0`.
`telemetry_sessions` counts rows with `events > 0`; `telemetry_without_usage` is
the subset with `metered_requests = 0`. The Insights page shows each subset divided
by its own denominator, not by all sessions or the member roster. Empty
denominators and older servers without these fields show unavailable, not 0%.

These are session-weighted, not request-weighted percentages. Whole session
counters are used when a session overlaps the selected window; counters are not
prorated. Accepted telemetry may legitimately have no inference. The background
link job may lag, and unprojected requests are not in these denominators. The
figures are observational, never a second ledger or proof of wallet debits.
Production targets, measured production p95 and redaction sign-off remain open
as open work; adding these metrics does not claim that acceptance.

## The one contract

| Question | Source of truth | Never |
|---|---|---|
| How many requests, how many tokens, how much money | `token_usage` (the metering authority; written by the inference paths only) | Client telemetry |
| What the person did (prompts, tool runs, lines, commits, active time) and what the client *said* it used | Client telemetry (`client_telemetry_events` → `client_sessions.reported_*`) | `token_usage` |
| How the two meet | `session_usage_links` + `client_sessions.metered_*`, both **projections of `token_usage`** maintained by the `insights-link` job | A second ledger |

Insights shows both sides, labelled (**Metered** vs **Client-reported**), and never
blends them into one number. Usage analytics is unchanged: it reads
`token_usage` and its rollups only and never reads telemetry. Nothing in this
document writes to `token_usage`, pricing, quota or billing.

## Data flow

```
 agent process (one `tokamak launch` = one launch id L)
 │
 ├─ inference request ──► gateway ──► core inference path
 │    X-Client-Name: <client>              │ usagemeta.Collect
 │    X-Tokamak-Launch-Id: L               │   client_name        (header, else User-Agent product token)
 │    body: metadata.user_id /             │   launch_id          (X-Tokamak-Launch-Id)
 │          prompt_cache_key / …           │   client_session_id  (body, else session/thread headers)
 │    response: Request-Id ◄───────────────┤   upstream_request_id (the Request-Id the client saw)
 │                                         ▼
 │                                    token_usage row  ──────────────────────────┐
 │                                                                                │
 └─ OTLP export ──► POST /v1/telemetry/users/:id/v1/{logs,metrics,traces}         │
      X-Client-Name, X-Tokamak-Launch-Id headers                                  │
      resource attr tokamak.launch.id=L      │                                    │
                                             ▼                                    │
                                   adapter registry (clienttelemetry)             │
                                   name → kind, type, session id, launch id,      │
                                   prompt id, request_ref, prompt text            │
                                             │                                    │
                                             ▼                                    │
                                   client_telemetry_events                        │
                                   (kind, session_id, launch_id, request_ref)     │
                                             │ fold (same transaction)            │
                                             ▼                                    ▼
                                   client_sessions.reported_*  ◄── insights-link job (every 2 min)
                                   client_sessions.metered_*        session_usage_links
                                   source / link_quality             (tier per request)
                                             │
                                             ▼
                                   Insights API (handlers/usage) reads client_sessions
                                   and client_telemetry_events only
```

## Identity at the edge (the request side)

Three labels are stamped on the request's usage event by `usagemeta.Collect`
(`services/core/internal/handlers/usagemeta/usagemeta.go`), and both
`token_usage` writers carry them onto the row: the bypass writer
(`usagetracking.buildTokenUsage`; billing DISABLED, BYOK and other
`ChargeExempt` requests) and the settlement writer
(`creditgate.Gate.usageRowFrom` → `billingsettle.UsageRow` →
`infra/billing.SettlementUsageWriter`; every admitted request, SHADOW
included). A finalizer replay of durable settlement evidence carries them too,
because the evidence is the whole `SettleRequest`. Two kinds of row carry none:
a row the finalizer writes with no durable evidence
(`source = 'settlement_finalizer'`, outside the link set anyway), and a settled
row written before the settlement writer carried them (see
[Known gaps](#known-gaps-and-next-steps)). They are labels only: bounded,
shape-checked, never authorization, pricing or quota inputs.

| Column | Where it comes from | Bound |
|---|---|---|
| `launch_id` | Request header `X-Tokamak-Launch-Id` | ≤ 64 chars, label shape |
| `client_session_id` | 1. gin key `tokamak.client_session_id` set by `passthrough.Forward` after it walked the body; 2. headers, in order: `X-Tokamak-Session-Id`, `X-Session-Id`, `Session-Id`, `Session_id`, `X-Conversation-Id`, `Conversation-Id`, `Conversation_id`, `X-Thread-Id`, `Thread-Id`, `Thread_id`; 3. the captured raw body (`middlewares.RawBody`) parsed by `ClientSessionFromBody`, when no handler walked it; 4. `X-Claude-Code-Session-Id`, for a Claude Code request whose body carried no session; 5. last, only when none of those and no `launch_id` is present and the client label is known, the derived conversation id `conv:<32 hex>` ([below](#derived-conversation-id-conversationfor)) | ≤ 64 chars, label shape (same bound as `clienttelemetry.MaxSessionIDLength`, so both sides fold to one row) |
| `upstream_request_id` | `usagemeta.UpstreamRequestID(upstream headers, gateway request id)`: the upstream response's `Request-Id`, else `X-Request-Id`, else the gateway's own request id. Stamped by `passthrough.RecordUsage` (`upstreamRequestIDOf`) on both the counted and the failure-only row | ≤ 128 chars, label shape |

Label shape is `^[A-Za-z0-9][A-Za-z0-9._:/@+\[\]-]*$`. A value that fails the
bound or the shape is **dropped, never truncated** (a truncated id would join
to nothing on the other side).

### Body parsing per dialect (`ClientSessionFromBody`)

The body is walked key by key at the top level and never decoded into a
struct; passthrough bodies still go out byte-for-byte.

| Dialect | Key | Rule |
|---|---|---|
| Anthropic Messages | `metadata.user_id` | If the string starts with `{` and parses as JSON, take `session_id`. Otherwise the regex `(?:^|_)session_([A-Za-z0-9][A-Za-z0-9._:@+-]{7,63})$` reads Claude Code's `user_<hash>_account_<uuid>_session_<uuid>` encoding. |
| Any | `metadata.session_id`, `metadata.conversation_id`, `metadata.thread_id` (in that order) | A declared string wins over `user_id` |
| OpenAI Responses / Chat | `prompt_cache_key` | Codex sets it to its conversation id |

Precedence: a metadata-derived id wins over `prompt_cache_key`; a non-object
body, a malformed body, or a value over the bound yields nothing.

### Derived conversation id (`ConversationFor`)

An agent run outside `tokamak launch` (a harness configured by hand, a script
on a member's key) often sends no session id and no launch id. Before 000150
its requests fell to the window tier and a gap session merged every
conversation it ran side by side into one row. Agents resend their whole
history on every turn, so the **opening turn** is constant within one
conversation and differs between conversations:

- `ConversationFromBody` walks `system` / `instructions` and `messages` /
  `input` (Anthropic Messages, Chat, Responses). The digest is SHA-256 over the
  system text (the top-level key plus any `system` / `developer` messages
  before the first user message, as Chat sends it) and the text of the first
  `role: user` message that is not a tool result, length-prefixed. Only text parts count (`text`, `input_text`,
  `output_text`), so a moving cache breakpoint or an image changes nothing.
- The id is `conv:` + the first 32 hex of an HMAC of the digest under the
  session-routing key, purpose `conversation/v1`
  (`sessionrouting.Keyer.Conversation`): keyed, so the stored label cannot be
  used to confirm a guessed prompt.
- It is derived only for a **multi-turn** body (something follows the first
  user message): a one-shot request keeps no derived id, so independent calls
  never become a session each. The opening request of a conversation is
  therefore linked by window, its later turns by `session`.
- Never over a client session id or a launch id (the launch tier must keep
  joining launched telemetry), and never for an `unknown` client.
- It is weaker evidence than an id the client sent, so the reconciler skips it
  in the `session` tier: such a request is first tried against telemetry
  sessions by window (a launched client whose telemetry has no request header
  for the launch id, such as Copilot, keeps that join), and only then does the
  `conv:` id build or extend the conversation's request-derived session.
- It is a usage label only. The routing session key (`sessionroute`) and the
  `tokamak/auto` router keep reading the client's own id; nothing upstream sees it.

Known limits: a compaction that rewrites the opening turn starts a new id, and
a Responses client that chains with `previous_response_id` instead of resending
history gets one id per turn.

### The `Request-Id` response header

`middlewares.RequestID` sets **both** `X-Request-Id` and `Request-Id` on every
response to the gateway request id. A passthrough forward
(`infra/inference/passthrough.go`) deletes `Request-Id` and lets the upstream's
own value through when the upstream sent one (Anthropic does). The usage row
records exactly what the client saw, which is what Claude Code stores as
`api_request.request_id`.

### Client name fallback (`clientidentity.FromUserAgent`)

`client_name` is the normalized `X-Client-Name` header. When the header is
absent or normalizes to `unknown`, the User-Agent's product token is read: the
text before the first `/` or `(`, which may contain a space (`Codex Desktop`),
then its first word as a fallback; a label is never invented. One correction
applies to a declared label (`clientidentity.Reconcile`): Codex CLI and the
Codex app share `~/.codex/config.toml`, so one launcher's `X-Client-Name` can
ride on the other client's requests; when the header and the User-Agent both
name a Codex client and disagree, the User-Agent wins. The accepted
header spellings are one table (`clientidentity.Aliases`), which
`tokenusagerepo.clientExpr` mirrors for historical rows and a test checks in
both directions. `jan-agent` is its own label; a bare `jan` is deliberately
`unknown`, so it never claims a future Jan Desktop label.

| User-Agent product token | client_name |
|---|---|
| `claude-cli` | `claude-cowork` when the comment's entrypoint is `claude-desktop-3p` (Cowork sessions in Claude Desktop's third-party deployment) or `local-agent` (Cowork's background sampler); `claude-code` otherwise (`cli`, `sdk-cli`, …) |
| `omp`, `oh-my-pi` | `oh-my-pi` |
| `opencode` | `opencode` |
| `deepseek-harness`, `dsh` | `deepseek-harness` |
| `pi` | `pi` |
| `codex-tui`, `codex_exec`, `codex_cli_rs`, `codex-cli`, `codex` | `codex-cli` (Codex names the product after its originator: `codex-tui` interactive, `codex_exec` for `codex exec`, `codex_cli_rs` only when none is set) |
| `codex desktop`, `codex_desktop` | `codex-app` (the desktop app's bundled CLI runs with originator `Codex Desktop`) |
| `droid` | `droid` |
| `copilot`, `github-copilot`, `copilot-cli` | `copilot` |
| `jan-agent` (Jan Agent sends `Jan-Agent/<ver> (<os>; <arch>)`) | `jan-agent` (Jan Desktop's `Jan/<ver>` stays `unknown`) |
| anything else (`curl`, `Mozilla`, `OpenAI/Go`, `codex_vscode`, `codex_sdk_ts`, empty) | `unknown` |

## The telemetry side: adapter registry

`services/core/internal/domain/clienttelemetry/{kind.go,adapter.go,adapters.go}`.
Every client is a **table** (`Adapter`): namespaces it writes, its name → kind
rules, short-name expansion, its session identity chain, token-type spellings
and prompt-text attributes. The parser (`ParseExport`) reads every adapter the
same way; adding a client is adding a table. `AdapterFor(client)` returns the
client's table, or the **generic** union of every registered table for a label
no table serves. A name is looked up in the client's table first, then the
union, so a Cowork export carrying `claude_code.*` metrics still classifies.

### Canonical kinds

| Kind | Meaning | Folded into |
|---|---|---|
| `user_prompt` | the person asked something | `prompts` |
| `api_request` | one inference call the client made | `api_requests` |
| `api_error` | an inference call failed (client's view) | `api_errors` |
| `tool_result` | a tool ran and returned | `tool_results` |
| `tool_decision` | the person accepted / rejected a tool use | `tool_decisions` |
| `assistant_response` | the model answered | — (timeline only) |
| `session_start`, `session_end` | client started / ended a session | — |
| `turn` | one agent loop iteration | — (not a prompt) |
| `stream_event` | one SSE / websocket frame logged | — |
| `api_retries_exhausted`, `api_refusal`, `compaction`, `subagent_completed`, `skill_activated` | reliability events | `activity/insights` → `reliability` (API only; no page renders it) |
| `span` | a trace span the operation attribute did not classify | — |
| `token_usage` (metric) | tokens by `Attrs["type"]` | `reported_*_tokens` |
| `cost` (metric) | the client's own USD estimate | `reported_cost_usd` |
| `lines_of_code` (metric) | lines by `Attrs["type"]` added / removed | `lines_added`, `lines_removed` |
| `commit`, `pull_request` (metric) | counts | `commits`, `pull_requests` |
| `active_time` (metric) | seconds active | `active_seconds` |
| `latency` (metric) | a duration distribution | — |
| `unknown` | name inside a known namespace but unmapped | — (kept; sampled) |

Canonical `Attrs["type"]` values: `input`, `output`, `cache_read`,
`cache_creation`, `reasoning`, `total`, `added`, `removed`. Client spellings
(`cacheRead`, `cached_input`, `gen_ai.token.type=input`, …) are folded onto
these by the adapter's `TokenTypes` table, then by the shared
`genericTokenTypes` table; an unlisted spelling is kept as sent.
`clienttelemetry.CanonicalType` applies the same folding at fold time, so rows
written with a client spelling fold like canonical ones.

### Per-client tables (`adapters.go`)

**claude-code** — namespace `claude_code.`; short names (`event.name`) expand
to `claude_code.<name>`.

| Name | Kind | Type attr |
|---|---|---|
| `claude_code.user_prompt` | user_prompt | |
| `claude_code.api_request` | api_request | |
| `claude_code.api_error` | api_error | |
| `claude_code.tool_result` | tool_result | |
| `claude_code.tool_decision` | tool_decision | |
| `claude_code.assistant_response` | assistant_response | |
| `claude_code.api_retries_exhausted` | api_retries_exhausted | |
| `claude_code.api_refusal` | api_refusal | |
| `claude_code.compaction` | compaction | |
| `claude_code.subagent_completed` | subagent_completed | |
| `claude_code.skill_activated` | skill_activated | |
| `claude_code.session.count` | session_start | |
| `claude_code.lines_of_code.count` | lines_of_code | `type` (added / removed) |
| `claude_code.pull_request.count` | pull_request | |
| `claude_code.commit.count` | commit | |
| `claude_code.cost.usage` | cost | |
| `claude_code.token.usage` | token_usage | `type` (input, output, cacheRead → cache_read, cacheCreation → cache_creation) |
| `claude_code.code_edit_tool.decision` | tool_decision (metric; not counted, see fold) | |
| `claude_code.active_time.total` | active_time | |

**claude-cowork** — namespaces `cowork.`, `claude_code.`; the same eleven
short event names expand to `cowork.<name>`; the `claude_code.*` metric table
applies unchanged; Claude token types.

**codex-cli** and **codex-app** — namespace `codex.`; session keys
`conversation.id`, `session.id`, `thread.id`, `conversation_id`; token types
`input`, `cached_input → cache_read`, `cache_write_input → cache_creation`,
`output`, `reasoning` / `reasoning_output → reasoning`, `total`. Names checked
against codex-rs `rust-v0.155.0-alpha.9.2` and `rust-v0.160.0`
(`otel/src/events/session_telemetry.rs`, `otel/src/metrics/names.rs`). Every log
record carries `conversation.id`; most metrics do not.

| Name | Kind |
|---|---|
| `codex.conversation_starts` | session_start |
| `codex.api_request`, `codex.websocket_request` | api_request; **api_error** when the record carries `error.message` (Codex logs a failed call at INFO, so severity never marks it) |
| `codex.sse_event` | stream_event; the `event.kind = response.completed` record also carries the response's token counts (below) |
| `codex.user_prompt` | user_prompt |
| `codex.tool_decision` | tool_decision |
| `codex.tool_result` | tool_result |
| `codex.turn.token_usage` | **token_totals** (type attr `token_type`): stored, never folded — the histogram has no `conversation.id`, so folding it would book every turn to a launch-wide pseudo-session |
| `codex.conversation.turn.count` | turn |
| `codex.turn.e2e_duration_ms`, `codex.api_request.duration_ms` | latency |
| `codex.turn.cost_microusd` | cost, scaled by 1e-6 to USD (carries `conversation.id`; the client's own estimate) |
| `codex.tool.call` | tool_result (metric; not counted) |

Codex's per-conversation tokens come from the `response.completed` stream
event: `input_token_count`, `output_token_count` (strings) and
`cached_token_count`, `cache_write_token_count` (integers). Its input count
includes cache reads, so the adapter (`InputIncludesCacheRead`) subtracts them
and the four classes fold as disjoint `input`, `cache_read`, `cache_creation`
and `output`, the way Anthropic-style clients report them. The counts ride on
`Event.Tokens` to the fold only and are never stored as attributes.

**GenAI semantic conventions** (shared by copilot, oh-my-pi, pi, opencode) —
namespace `gen_ai.`; token types `input`, `output`, `cache_read`,
`cached_input → cache_read`, `cache_creation`.

| Name | Kind |
|---|---|
| `gen_ai.client.token.usage` | token_usage (type attr `gen_ai.token.type`) |
| `gen_ai.client.operation.duration` | latency |
| `gen_ai.client.inference.operation.details` | api_request |
| `gen_ai.user.message`, `gen_ai.content.prompt` | user_prompt |
| `gen_ai.assistant.message`, `gen_ai.content.completion`, `gen_ai.choice` | assistant_response |
| `gen_ai.tool.message` | tool_result |

**copilot** — namespaces `copilot.`, `copilot_chat.`, `gen_ai.`; session keys
`session.id`, `gen_ai.conversation.id`, `conversation.id`, `copilot.session.id`.

| Name | Kind |
|---|---|
| `copilot_chat.session.start`, `copilot.session.start` | session_start |
| `copilot_chat.session.end`, `copilot.session.end` | session_end |
| `copilot_chat.user_prompt`, `copilot.user_prompt` | user_prompt |
| `copilot_chat.turn.start`, `copilot_chat.turn.end` | turn |
| `copilot.api_request` | api_request |
| `copilot.tool_result` | tool_result |

**oh-my-pi** — namespaces `pi.omp.`, `omp.`, `gen_ai.`. OMP reports no session
identity, so its records fold into the launch session. A completed run is one
ask handled, which Insights counts as a prompt.

| Name | Kind |
|---|---|
| `pi.omp.agent.run.started` | turn |
| `pi.omp.agent.run.completed` | user_prompt |
| `pi.omp.agent.run.failed` | api_error |
| `pi.omp.llm.request.completed` | api_request |
| `pi.omp.llm.request.failed` | api_error |
| `pi.omp.tool.call.completed`, `pi.omp.tool.call.failed` | tool_result |
| `pi.omp.session.started` | session_start |
| `pi.omp.session.ended` | session_end |

**pi** — namespaces `pi.`, `gen_ai.`; the GenAI table only.
**opencode** — namespaces `opencode.`, `gen_ai.`; the GenAI table only
(OpenCode exports spans, classified by operation below).

**jan-agent** — namespace `jan_agent.` (janhq/jan
`src-tauri/src/core/agent/otel`); `IgnoreSpanOps`; default session keys; token
types `input`, `output`, `cache_read`, `cache_write → cache_creation`. Every log
record carries its full name three times (OTLP `event_name`, the `event.name`
attribute and the body), so the first candidate always classifies, plus
`session.id` and `prompt.id`. A subagent's records add `agent.run_id` and
`subagent.name` and keep the **parent's** `session.id` (Jan passes the parent's
session to the child run), so they fold into the parent session. Every metric
is a monotonic sum whose points carry `session.id`, `model`, `provider` and,
for tokens, `type`. The names and shapes are read from Jan's source and its
encoder, not yet observed on a live band; confirm them in
`telemetry_vocabulary_samples` once Jan traffic arrives.

| Name | Kind | Jan semantics |
|---|---|---|
| `jan_agent.user_prompt` | user_prompt | one per top-level run started with a prompt (a subagent run emits none; the Jan OTLP-fixes PR stops a continue or resume from re-emitting it); `prompt` attribute only under `OTEL_LOG_USER_PROMPTS` |
| `jan_agent.api_request` | api_request | one per completed inference call, main run or subagent; carries `execution_id`, not a response request id, so it never matches the `request` tier |
| `jan_agent.api_error` | api_error | **every run-terminating error**, including runs with no request in flight, until Jan emits run-level failures as their own event (the optional `jan_agent.run_error` of the Jan OTLP-fixes PR) |
| `jan_agent.tool_result` | tool_result | **includes refused calls** (`decision=reject`, ERROR severity when the result is an error); read `Attrs["decision"]` to separate them |
| `jan_agent.tool_decision` | tool_decision | one per tool call after it finished, **including config auto-accepts** (`decision_source=config`), not only a person's choice |
| `jan_agent.compaction` | compaction | |
| `jan_agent.subagent_result` | subagent_completed | |
| `jan_agent.session.count` | session_start | |
| `jan_agent.token.usage` | token_usage | `type`: disjoint `input` (prompt minus cache), `output`, `cache_read`, `cache_write` (Anthropic-style, so the four add up) |
| `jan_agent.cost.usage` | cost | Jan's estimate from its model catalog's prices; absent when the catalog has none |
| `jan_agent.active_time.total` | active_time | **the agent's top-level run wall time**, not seconds a person was active |
| `jan_agent.turn.count` | turn | |

Jan's other counters (`jan_agent.prompt.count`, `.api_request.count`,
`.tool.count`, `.compaction.count`, `.telemetry.dropped`) restate its log
events and stay unmapped: sampled as `unknown`, never folded. Metrics fold only
under delta temporality and with `session.id` on every point, which the Jan
OTLP-fixes PR adds (capability `otlp-delta`); the launcher exports metrics only
when the probe reports it.

**Spans** (any client): `SpanKind(gen_ai.operation.name)` — `chat`,
`generate_content`, `text_completion`, `embeddings` → api_request;
`execute_tool` → tool_result; `invoke_agent`, `invoke_workflow`, `plan` → turn;
anything else → span. The stored name is always `span`. An adapter with
`IgnoreSpanOps` (only `jan-agent`) gets `span` for every span whatever its
operation: its log events already count that work, so a hand-run Jan with
traces on cannot double count prompts, requests or tools. The span's
`operation` is still stored, so the Tools panel's `reported_tool_executions`
(which reads `operation`, not the kind) does count its `execute_tool` spans:
a per-signal count, not a session double count.

### Name resolution and the `other` rule

Logs are classified from three candidates in order: the OTLP event name, the
`event.name` attribute, the body string (a body is consulted only as a name,
never stored). Metrics use the metric name. For each candidate: exact rule in
the client table or the union → that kind; a short name in the client's `Short`
table, then the union's → its full name; a name inside any registered
namespace → kept verbatim with kind `unknown`; otherwise the next candidate.
Nothing recognised → name `other`, kind `unknown`. `other`/unknown records are
**kept** (with no body and no unlisted attribute) so partial-success counts and
replay identity stay exact; they contribute nothing to any counter.

### Session identity chain (`Adapter.SessionID`)

For the record's attributes, then the resource's, each key of the adapter's
`SessionKeys` (default: `session.id`, `conversation.id`,
`gen_ai.conversation.id`, `thread.id`, `session_id`, `conversation_id`), first
label-shaped value ≤ 64 wins. Else, when the export carried a launch id,
`launch:<launch id>`. Else the resource's `service.instance.id`. Else empty
(the event is stored but folds into no session).

The launch id of an event: the `X-Tokamak-Launch-Id` request header, else the
`tokamak.launch.id` (or `tokamak.launch_id`) attribute on the record, then on
the resource; ≤ 64, label shape.

Other references read from record attributes, first present wins:

| Field | Keys | Bound |
|---|---|---|
| `request_ref` | `request_id`, `request.id`, `api_request.request_id`, `gen_ai.response.id`, `response.id`, `response_id`, `http.response.header.request-id`, `x-request-id` | 128 |
| `prompt_id` | `prompt.id`, `prompt_id`, `turn.id`, `codex.turn.id`, `gen_ai.turn.id` | 128 |

### Prompt text (content capture)

Only a `user_prompt`-kind record carries prompt text, on `Event.PromptText`,
which is excluded from every JSON shape and never written to
`client_telemetry_events`. Sources, in order: the `prompt` attribute
(Claude Code, Cowork, Codex, Jan Agent), `gen_ai.input.messages` (Copilot GenAI capture:
the text parts of the **last** `role: user` message, joined with newlines;
the older `{role, content}` string shape is accepted too), `gen_ai.prompt`.
Trimmed and cut to `MaxPromptLength` = 16 384 bytes on a rune boundary. The
ingest service blanks it unless the organization's `insights_prompt_summaries`
switch is on at that moment (000109 rules unchanged).

**Request prompts.** A session with a derived conversation id has
no telemetry to carry prompts. For an organization with
`insights_prompt_summaries` on (read through a one-minute cache; a failed read is
OFF), `passthrough.Forward` hands `requestprompthook.Observe` the
guardrail-protected body after screening. It keeps the conversation's first
user message and the newest message when it is a person's turn (a user message
with text and no tool result), only for a person's own API key: an assigned
agent key or any non-key principal stages nothing. Turns are staged in
`request_prompt_captures` keyed by `EventID(session row, position, text)`, off
the request path: a replica remembers the event ids it already wrote (two
generations of 65 536), so the opening turn every request resends takes no
write slot; at most 32 writes are in flight and beyond that a prompt is
dropped until a later request carries it again. Each summariser sweep first
adopts staged rows whose session row the reconciler has built into
`client_prompt_captures` (`AdoptRequestPrompts`), marks them adopted and blanks
their text, so the text lives exactly as long as the capture. A staged prompt
sent while a telemetry session of the same owner and key was open (the window
rule above) is retired the same way without becoming a capture: its request
window-joins that session, which summarises the work from its own export. The text-free row
is the replay ledger: the same turn resent on later requests is never
summarised twice. Unadopted text is swept after
`TOKAMAK_INSIGHTS_SUMMARY_CAPTURE_RETENTION` (72 h); a ledger row goes once its
session row has.

### Allowlisted attributes

`AllowedAttributes` keeps only: `start_type`, `terminal.type` → `terminal_type`,
`app.entrypoint` → `entrypoint`, `app.version` / `service.version` → `app_version`
(Cowork sends no `app.version`; its resource `service.version` is the Claude
Desktop build),
`vcs.repository.name` → `repository`, `type` / `token_type` /
`gen_ai.token.type` → `type`, `tool_name` / `gen_ai.tool.name` → `tool_name`,
`decision` (32 characters: Codex sends `approved_for_session`). Each value must
pass the label shape and its per-key bound; the
record's attributes take precedence over the resource's; when a rule names a
type attribute the adapter rewrites `Attrs["type"]` onto the canonical class.

### Metrics: delta only, histogram sum

`Numeric` is the point's value for gauges and sums; for histograms and
exponential histograms it is the point's **sum** (nil when the SDK recorded
none). `Delta` is true only for `AGGREGATION_TEMPORALITY_DELTA`. The fold adds a
metric point only when `Numeric != nil && Delta && Numeric >= 0`: a cumulative
export re-states its running total on every flush and would double count. The
launchers set `OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE=delta` for
every SDK that exports metrics.

### Vocabulary sampler

`ParseExport` collects the distinct `(client, signal, name, kind)` of each
export (≤ 64 per export) and the ingest service records them best-effort
(`SampleRecorder`) into `telemetry_vocabulary_samples`, bounded to
`MaxSamplesPerClientSignal` = 64 names per (client, signal): a new name is
admitted only under the bound, a known one bumps `seen` and `last_seen_at`.
Names only, never values; a sampler failure never fails an export. This is
where to look for what a client actually sends before adding a rule.

## The session fold (`clientsessions.Fold`)

Runs at ingest, in the same transaction as the event insert, over the rows the
insert **actually stored** (`ON CONFLICT DO NOTHING RETURNING id`), so a
replay folds nothing. Events with an empty `session_id` contribute nothing.
Row identity: `RowID = hex(sha256("<org id>|<user id>|<session id>"))`. An event
without `Kind` (written before 000110) is classified from its name on the way
through (`clienttelemetry.KindOf`).

| Column | Formula |
|---|---|
| `started_at` / `last_seen_at` | min / max `occurred_at` (upsert: `LEAST` / `GREATEST`) |
| `client_name` | first event's client; an `unknown` row takes a later known label |
| `launch_id` | first non-empty event launch id (fill once; upsert `COALESCE(existing, new)`) |
| `start_type`, `terminal_type`, `entrypoint`, `app_version`, `repository` | first non-empty allowlisted attribute (fill once) |
| `models` | union of non-empty `model` (sorted, deduplicated) |
| `events` | count of folded events, all signals |
| `prompts` | count of kind `user_prompt` on signals `logs` and `traces` |
| `api_requests` | count of kind `api_request` on logs and traces (a `chat` span counts like a log event) |
| `api_errors` | count of kind `api_error` |
| `tool_results` | count of kind `tool_result` (incl. `execute_tool` spans) |
| `tool_decisions` | count of kind `tool_decision` |
| `lines_added` / `lines_removed` | Σ delta `lines_of_code` points with canonical type `added` / `removed`, rounded to integer |
| `commits` / `pull_requests` | Σ delta `commit` / `pull_request` points |
| `reported_input_tokens` … `reported_cache_creation_tokens` | Σ delta `token_usage` points by canonical type `input`, `output`, `cache_read`, `cache_creation` (`reasoning` and `total` are ignored), plus the per-response counts a log record carries in `Event.Tokens` (Codex `response.completed`); `token_totals` points never fold |
| `reported_cost_usd` | Σ delta `cost` points (float, not rounded) |
| `active_seconds` | Σ delta `active_time` points |

Metric points of an event kind (`claude_code.code_edit_tool.decision`,
the `codex.api_request` counter, `codex.tool.call`) are **not** counted: only log and
trace records feed the event counters, so a client that emits both an event
and a counter for the same fact is counted once.

`source` transitions: a row the fold creates is `otel`; a row the reconciler
created (`api`) that later receives telemetry under the same session id becomes
`mixed` (upsert `CASE WHEN source = 'api' THEN 'mixed'`); the reconciler turns
`otel` into `mixed` when it links requests to it, and `mixed` back to `otel`
when the last link disappears. The telemetry fold never touches `metered_*`.

## The reconciler (`insights-link` job, `domain/insightlink`)

Runs every `TOKAMAK_INSIGHTS_LINK_INTERVAL` (2 m) on every core replica. A
tick is single-owner: it first takes `pg_try_advisory_lock` on a key derived
from `current_schema()` (`insightlinkrepo.Exclusive`), never waiting; a replica
that finds it held skips the tick (`Stats.Skipped`). The lock is a session lock
on one pinned pool connection, and the whole tick runs on that connection; it is
released on the same session when the tick returns (error and panic included),
and the connection is discarded if the release cannot be confirmed. It excludes
overlapping ticks only: replicas on different phases still each tick once per
interval, and a tick right after another finds nothing new and nothing stale.
A panic inside the tick is recovered and returned as the tick's error, so the
lock is released and the loop keeps running. One tick, in order:

1. **Backfill / new rows.** Up to `MaxPasses` = 20 passes of `Batch` = 5000
   rows: `token_usage` rows with `created_at ≥ now − 93 d`, no
   `session_usage_links` row yet, `organization_id` not null, numeric
   `user_id`, `source IN ('proxy','passthrough','image')`, and an organization
   with the `insights` feature on; oldest first. Each pass resolves and applies;
   a short pass ends the loop. Unless a full scan is due, the passes read only
   ids above the scan floor (below), so a quiet tick reads a few index entries
   instead of anti-joining the 93-day window.
2. **Re-evaluation.** Up to 5000 links whose `usage_created_at ≥ now −
   TOKAMAK_INSIGHTS_LINK_LOOKBACK` (48 h) and `linked_at < now − interval`, whose
   tier is `none` or `window` **or** whose target session is `source = 'api'`,
   for organizations with the `insights` feature on (the same opt-in as step 1:
   an organization that switches Insights off keeps its links as they are until
   the sweep ages them out); oldest decision first. Their prior session id and
   tier are remembered so both old and new targets are rolled up, and a
   decision that stands (same tier, same target) is not rewritten: only its
   `linked_at` is refreshed, so the rotation advances.
3. **Sweep.** `DELETE FROM session_usage_links WHERE usage_created_at < now − 93 d`, then the rollup below runs for every session the deleted rows pointed at, so a session whose evidence aged out reads as having none (and a request-derived row left with nothing is deleted) rather than keeping its last figures.

### Scan cursor

`insights_link_cursor` (one row per schema) records how far step 1 got. It is
a cache of work already done: deleting it only makes the next tick a full scan.
Before step 1, one statement reads the cursor, the database clock, `max(id)` of
`token_usage` (one backward probe of each partition's primary key) and an MD5
fingerprint of the opted-in organization ids.

- **Full or incremental.** Step 1 reads every id (a full scan) when there is no
  cursor, the opt-in fingerprint differs from the one stored by the last full
  scan, `max(id)` is below the stored floor (the table was restored or
  truncated), or the last full scan started at least 30 minutes ago
  (`insightlink.DefaultFullRescan`). Otherwise it adds `tu.id > scan_floor`,
  which each partition's primary key `(id, created_at)` serves.
- **Advance.** The cursor is saved only when step 1 drained (its last pass came
  back short). A tick that stops on the 20-pass budget leaves it unchanged, and
  the next tick resumes in the same mode from the same floor. A full scan stores
  the fingerprint and its start time. The `max(id)` read before the scan becomes
  the *pending* floor, and becomes the floor at the first drained scan that
  starts at least 10 minutes later (`DefaultCommitSlack`, measured on the
  database clock). A tick that moves nothing writes nothing.
- **Why the slack.** `token_usage` ids are drawn before their transaction
  commits, so a lower id can become visible after a higher one. The scan that
  promotes a pending floor read every id above the old floor at least the slack
  after that ceiling was observed. A row at or below the floor that it did not
  see was inserted by a transaction that was already open, and stayed open
  longer than the slack.
- **What the floor cannot vouch for** is read by the periodic full rescan,
  never lost. That covers an insert transaction open longer than the slack, and
  a link deleted after its row was examined (the `client_sessions` ON DELETE
  CASCADE). A backdated row (new id, old `created_at`) is above the floor and is
  read by the next incremental tick. An organization switching Insights on or
  off changes the fingerprint, so its whole window is backfilled on the next
  tick.

Steps 2 and 3 are unchanged; step 2 is bounded by the 48-hour lookback, not by
the cursor. `BenchmarkP5LinkRunOnceProfile` measures each phase (`cold`,
`steady` right after a cold tick, `quiet` with the floor promoted, `rescan`,
`reevaluate`). The `TestP5LinkCursor*Postgres` tests prove the no-miss cases
with a real open transaction.

### Tiers (`Service.Resolve`), strongest first

| Tier | Rule |
|---|---|
| `request` | A `client_telemetry_events` row of the **same organization and user** with `session_id` set and `request_ref IN (upstream_request_id, request_id)` (non-empty), `occurred_at` within ±2 h (`RequestRefWindow`) of the request's `created_at`, earliest first; the target is `RowID(org, user, e.session_id)` and must exist in `client_sessions`. |
| `session` | The request carries `client_session_id` (the client's own; a derived `conv:` id is resolved after the `window` tier's telemetry lookup, see above). Target `RowID(org, user, client_session_id)`. If the row exists with source `otel` or `mixed` it is used as is; if it exists with source `api`, or does not exist, a request-derived row with `session_id = client_session_id` is upserted/extended and linked. |
| `launch` | The request carries `launch_id`. First a telemetry session (`source <> 'api'`) of the same **organization and user** with the same `launch_id`, preferring one whose `[started_at − 2 min, last_seen_at + 2 min]` holds `created_at`, then the one with the nearest `started_at`. Otherwise the request-derived row `session_id = "launch:" + launch_id` (the same name the telemetry side uses when a client reports no session id, so both sides meet on one row). |
| `window` | The request carries an `api_key_id`. The most recently started telemetry session (`source <> 'api'`) of the same **organization, user and key** with `started_at ≤ created_at < last_seen_at + 2 min` (`AttributionSlack`). Otherwise, **only when `client_name` is known** (not empty / `unknown`), gap sessionization below; an unlabelled SDK or script is usage, not a session. |
| `none` | Everything else: a link row with no target, so the row is not re-scanned as unlinked. |

**Gap sessionization** (`Sessionize`): requests of one owner (org, user, key)
in time order; a request within `TOKAMAK_INSIGHTS_API_SESSION_GAP` (30 m) of an
existing gap session's `[started_at − gap, last_seen_at + gap]` continues it
(the one with the latest `last_seen_at` when several qualify), otherwise a new
session starts. Existing candidates are the owner's `source = 'api'` rows with
`session_id LIKE 'api:%'` last seen since the earliest leftover minus the gap.
The id is stable: `"api:" + first 24 hex of sha256("<org>|<user>|<key>|<first
request unix seconds>")`, so the same requests always name the same session.

Request-derived rows of one pass are upserted in one statement. An existing
gap session is sent only when the pass widened its window or added a model,
client name, launch id, key or team; the upsert's `DO UPDATE … WHERE` skips any
row it would leave unchanged, so re-evaluating requests a session already holds
writes nothing.

Request-derived rows carry `client_name` (from the request, `unknown` if
absent), `api_key_id`, `team_id`, `launch_id`, the union of `model`s, and a
window equal to min/max `created_at` of their requests (upsert widens, never
narrows). They have no telemetry counters (`prompts`, `active_seconds`, … stay
0). One built for a derived conversation id can be summarised from request
prompts (above). A request-derived session with no summary and no captured or
staged prompt has no prompt source, and its summary read answers
404 `summary_no_prompts` instead of `summary_pending`; a session with telemetry
always reads as pending, because its prompts can arrive with a later export.

### Rollup (`insightlinkrepo.Apply`, one transaction)

For every touched session (new targets and prior targets) the figures below
are recomputed from the ledger; the row is written only when one of them, the
link quality or the source differs from what it holds (so `linked_at` is the
time the rollup last changed):

| Column | Formula over `session_usage_links l JOIN token_usage tu ON tu.id = l.token_usage_id AND tu.created_at = l.usage_created_at` |
|---|---|
| `metered_requests` | `COUNT(*)` |
| `metered_input_tokens` | `SUM(tu.prompt_tokens)` |
| `metered_output_tokens` | `SUM(tu.completion_tokens)` |
| `metered_cache_read_tokens` | `SUM(tu.cache_read_tokens)` |
| `metered_cache_creation_tokens` | `SUM(tu.cache_creation_tokens)` |
| `metered_total_tokens` | `SUM(tu.total_tokens)` |
| `metered_cost_usd` | `SUM(tu.estimated_cost_usd)` |
| `link_quality` | best tier: `MIN(rank)` with request = 1, session = 2, launch = 3, window = 4, none = 5 |
| `source` | `otel → mixed` when the session has links |
| `linked_at` | `now()`, when the row is written |

A touched session left with no links is reset to zeros, `link_quality =
'none'`, and `mixed → otel`; a `source = 'api'` row with no links is deleted.

The **overlap flag** is computed at read time (`Attribute`, `Members`) for
`link_quality = 'window'` sessions with a key only: another non-`api` session
of the same organization, user and key whose `[started_at, last_seen_at]` overlaps this
session's window widened by 2 min on both ends. It marks the share as an upper
bound; it is never applied to request-, session- or launch-tier links.

## Token semantics caveat

The four `token_usage` classes are recorded as the provider reported them.
Under Anthropic's schema they are **disjoint**: `prompt_tokens` excludes cache
reads and cache writes. Under the OpenAI schema `cached_tokens` is a **subset**
of `prompt_tokens`. `total_tokens` is `prompt + completion + cache_read +
cache_creation` for a consistent report (`PassthroughUsage.TotalTokens`), or
`prompt + completion + cache_creation` (each clamped at zero) when the report
contradicts itself (`LimitTokens`). Consequently `metered_input_tokens` and
`reported_input_tokens` are comparable request-for-request on the Anthropic
path and differ by the cached share on OpenAI-style paths; compare per provider,
never across.

## Where each UI number comes from

| Figure | Source and rule |
|---|---|
| Sessions page cost cell | `metered_cost_usd` tagged `metered` (request / session / launch), `window`, or `window*` when overlapping; when `link_quality = 'none'` the client figure `reported_cost_usd` tagged `client-reported`. `attribution.method` = `link_quality`, `attribution.requests` = `metered_requests`, `attribution.tokens` = `metered_total_tokens`, `attribution.usage_cost_usd` = `metered_cost_usd`. Sort `cost` orders by `metered_cost_usd` then `reported_cost_usd`. |
| `request-derived` badge | `source = 'api'` |
| KPI **Metered cost** (`attributed_cost_usd`) | `SUM(metered_cost_usd)` over sessions overlapping the window (`last_seen_at ≥ start AND started_at < end`); hint `reported_cost_usd` = `SUM(reported_cost_usd)`; `previous` = the same over the window of equal length before, only when that window starts inside retention |
| Sessions, prompts, API calls, errors, lines, commits, PRs, active time | `COUNT(*)` and `SUM(column)` over the same session set |
| `reported_tokens` | `SUM(reported_*_tokens)` |
| People table cost | per member `SUM(metered_cost_usd)`; `attribution_overlapping` when any of the member's window-quality sessions overlapped (rule above) |
| People table active vs wall | `SUM(active_seconds)` vs `SUM(LEAST(last_seen_at, end) − GREATEST(started_at, start))` in seconds |
| People sparkline / **series** active seconds | each session's `active_seconds` apportioned over local days by `secs / total`, where `secs` is the seconds of the clipped, tz-shifted span falling on the day and `total = GREATEST(1, span seconds)` |
| **series** sessions and prompts per day | counted on the session's **start** day (`started_at` shifted by `tz_offset`) |
| By-team | per team: distinct members, sessions, `SUM(active_seconds)`, `SUM(prompts)`, `SUM(metered_cost_usd)` |
| Session detail ledgers | **Metered by the gateway**: the six `metered_*` figures plus `metered_cost_usd`; **Client-reported**: the four `reported_*_tokens` and `reported_cost_usd` |
| Timeline buckets | per minute over the session's own events: `prompts`, `api_requests`, `api_errors`, `tool_results` by kind on logs and traces, `events` = all; a pre-000110 row (`kind = 'unknown'`) matches by its name tail (`name LIKE '%.<kind>'`) |
| Insights by model / by tool | events of the sessions in scope, joined through the session row: `api_request`-kind events grouped by `model`; `tool_result`-kind events grouped by `attrs->>'tool_name'`; top 12 |
| Insights reliability (API only) | counts by kind (`api_error`, `api_retries_exhausted`, `api_refusal`, `compaction`, `subagent_completed`, `skill_activated`), with the name-tail fallback for pre-000110 rows |
| Length / prompts distributions (API only) | sessions bucketed by `active_seconds` and `prompts` on the fixed edges in `clientsessions.LengthBuckets` / `PromptBuckets` |
| Heat maps | each session's span, clipped to the window and shifted by `tz_offset`, cut into hour slots; a cell's `active_minutes` is the overlap in minutes, `sessions` the distinct sessions touching it |
| Live | `now − last_seen_at ≤ 5 min` |

**Coverage.** `members_with_telemetry` is `COUNT(DISTINCT user_id)` over
**all** sessions in scope and window, request-derived ones included; a member
whose only session is request-derived therefore counts as covered. `by_client`
likewise counts request-derived sessions under the request's `client_name`.
`telemetry_coverage = members_with_telemetry / roster size`, capped at 1, only
when a roster is known.

## Schema reference

`token_usage`

| Column | Type | Meaning |
|---|---|---|
| `launch_id` | text | `X-Tokamak-Launch-Id` the client sent |
| `client_session_id` | text | session id found in the request body or headers |
| `upstream_request_id` | text | the `Request-Id` the client saw on the response |

Indexes: `token_usage_client_session (client_session_id, created_at) WHERE
client_session_id IS NOT NULL`; `token_usage_launch (launch_id, created_at)
WHERE launch_id IS NOT NULL`. `record_usage_batch(jsonb)` is redefined with the
three columns in both its INSERT list and its `jsonb_to_recordset` record type
(the batch writer's `batchInsertColumns` is pinned by position in
`batch_columns_test.go`).

`client_telemetry_events`

| Column | Type | Meaning |
|---|---|---|
| `kind` | text NOT NULL DEFAULT `'unknown'` | canonical kind (≤ 32) |
| `launch_id` | text | launch id the export carried (≤ 64) |
| `prompt_id` | text | prompt reference the client recorded (≤ 128) |
| `request_ref` | text | request id the client recorded (≤ 128) |

Index: `client_telemetry_request_ref (user_id, request_ref) WHERE request_ref
IS NOT NULL`. CHECK `client_telemetry_refs_shape` (NOT VALID) bounds all four.

`client_sessions`

| Column | Type | Meaning |
|---|---|---|
| `source` | text NOT NULL DEFAULT `'otel'` | `otel` / `api` / `mixed` |
| `launch_id` | text | launch id (≤ 64) |
| `metered_requests` | bigint | see rollup |
| `metered_input_tokens`, `metered_output_tokens`, `metered_cache_read_tokens`, `metered_cache_creation_tokens`, `metered_total_tokens` | bigint | see rollup |
| `metered_cost_usd` | numeric(18,8) | see rollup |
| `link_quality` | text NOT NULL DEFAULT `'none'` | `request` / `session` / `launch` / `window` / `none` |
| `linked_at` | timestamptz | last rollup |

Indexes: `client_sessions_user_launch (user_id, launch_id) WHERE launch_id IS
NOT NULL`; `client_sessions_user_key_started (user_id, api_key_id, started_at)
WHERE api_key_id IS NOT NULL`. CHECK `client_sessions_source_kind`.

`session_usage_links`

| Column | Type | Meaning |
|---|---|---|
| `token_usage_id` | bigint PK | the metered row |
| `usage_created_at` | timestamptz | its partition key, so joins prune |
| `organization_id` | bigint | the row's organization |
| `session_row_id` | text FK → `client_sessions(id)` ON DELETE CASCADE, nullable | target; NULL iff tier `none` |
| `tier` | text | `request` / `session` / `launch` / `window` / `none` |
| `linked_at` | timestamptz | decision time (re-evaluation cadence) |

Indexes: `session_usage_links_session (session_row_id) WHERE session_row_id IS
NOT NULL`; `session_usage_links_stale (usage_created_at, linked_at)`.

`insights_link_cursor` (000146): `id` smallint PK (always 1), `scan_floor`,
`pending_floor` bigint, `pending_at` timestamptz, `optin_fingerprint` text
(MD5 hex), `full_scan_at`, `updated_at`. The runtime role that writes
`session_usage_links` is granted it; never PUBLIC.

`telemetry_vocabulary_samples` — PK `(client_name, signal, name)`, plus `kind`,
`seen`, `first_seen_at`, `last_seen_at`; ≤ 64 rows per (client, signal).

Runtime grants copy the explicit `token_usage` INSERT+SELECT grantees onto the
two new tables (same rule as 000095/000108); never PUBLIC.

## Configuration

| Setting (core) | Compose passthrough | Default | Effect |
|---|---|---|---|
| `TOKAMAK_INSIGHTS_LINK_INTERVAL` | `TOKAMAK_CORE_INSIGHTS_LINK_INTERVAL` | `2m` (values under 30 s fall back to 2 m) | tick cadence; a link is re-evaluated at most once per tick; a tick's context budget is 5 × interval |
| `TOKAMAK_INSIGHTS_LINK_LOOKBACK` | `TOKAMAK_CORE_INSIGHTS_LINK_LOOKBACK` | `48h` | how long after a request late telemetry can still upgrade a weak link |
| `TOKAMAK_INSIGHTS_API_SESSION_GAP` | `TOKAMAK_CORE_INSIGHTS_API_SESSION_GAP` | `30m` | silence that ends a request-derived session |

All three are classified `editable-restart` in the platform settings catalog.
A shorter interval makes metered figures appear sooner after a request
(they lag by at most one tick); a longer lookback keeps re-evaluating more
rows per tick (≤ 5000 per tick regardless). The first tick after deploy
backfills up to 100 000 rows (20 × 5000); a long history of about a million rows
takes about a dozen ticks.

## Launcher matrix (`tokamak-cli`)

One `tokamak launch` mints one launch id (32 hex, UUID v4 shape) and puts it on
both sides. Without a resolved user id no launcher exports telemetry, and every
owned `OTEL_*` key is cleared in the child so a stale shell endpoint cannot
receive it.

| Launcher | Inference header carrier | Telemetry carrier | Signals | Prompt capture | Delta temporality |
|---|---|---|---|---|---|
| claude | `ANTHROPIC_CUSTOM_HEADERS` = `X-Client-Name: claude-code` + `X-Tokamak-Launch-Id: <id>` | env `OTEL_EXPORTER_OTLP_HEADERS=x-api-key=…,X-Client-Name=claude-code,X-Tokamak-Launch-Id=<id>`, `OTEL_RESOURCE_ATTRIBUTES=[operator pairs,]tokamak.launch.id=<id>`, http/json | logs + metrics | `OTEL_LOG_USER_PROMPTS=1` | set |
| codex | TOML `model_providers.tokamak.http_headers` {X-Client-Name=codex-cli, X-Tokamak-Launch-Id} | env headers + resource attrs; `otel.exporter` / `otel.metrics_exporter` otlp-http json per signal | logs + metrics (`otel.trace_exporter="none"`) | `otel.log_user_prompt=<bool>` | set |
| codex-app | private config.toml provider `http_headers` (codex-app + launch id) | config.toml `otel.exporter` / `metrics_exporter` headers {x-api-key, X-Client-Name=codex-app, X-Tokamak-Launch-Id} | logs + metrics, trace none | `otel.log_user_prompt=<bool>` | (Rust SDK reads env; set on the CLI path) |
| claude-cowork | profile `inferenceCustomHeaders` {X-Client-Name=claude-cowork, X-Tokamak-Launch-Id} | profile `otlpEndpoint`, `otlpProtocol=http/protobuf`, `otlpHeaders` {X-Client-Name, X-Tokamak-Launch-Id}, `otlpAuthMode=inference-credential`, `otlpTracesEnabled=false` | logs + metrics | `otlpContentCapture=["userPrompts"]` / `[]` | app-owned |
| copilot | none (Copilot provider env has no custom header slot; client name comes from the User-Agent fallback) | env headers + resource attrs (http/json), `COPILOT_OTEL_ENABLED=true`, `COPILOT_OTEL_EXPORTER_TYPE=otlp-http`, `OTEL_SERVICE_NAME=copilot` | logs + metrics | `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=true/false` | set |
| oh-my-pi | models.yml provider `headers` {X-Client-Name=oh-my-pi, X-Tokamak-Launch-Id} | env `OTEL_EXPORTER_OTLP_ENDPOINT=<base>/v1/telemetry/users/<id>`, http/protobuf, headers, resource attrs, `OTEL_LOGS_EXPORTER=otlp`, metrics/traces `none` | logs | none | n/a |
| opencode | `OPENCODE_CONFIG_CONTENT` `provider.tokamak.options.headers` {X-Client-Name=opencode, X-Tokamak-Launch-Id}; `experimental.openTelemetry=true` | same env block, `OTEL_TRACES_EXPORTER=otlp`, logs/metrics `none`, http/protobuf | traces | none | n/a |
| pi | models.json provider `headers` {X-Client-Name=pi, X-Tokamak-Launch-Id} | env via the Claude-style block (http/json, headers + resource attrs) | logs + metrics | none | set |
| droid | settings.json `customModels[].extraHeaders` {X-Client-Name=droid, X-Tokamak-Launch-Id} | none | none | none | n/a |
| deepseek-harness | settings.yaml `llm-pi-ai.providers.tokamak.headers` {X-Client-Name=deepseek-harness, X-Tokamak-Launch-Id} | none | none | none | n/a |
| jan-agent | env `JAN_CUSTOM_HEADERS` = `X-Client-Name: jan-agent` + `X-Tokamak-Launch-Id: <id>`; Jan itself sends `User-Agent: Jan-Agent/<ver>` and `X-Session-Id` | env block (the Claude-style one, http/protobuf): `OTEL_EXPORTER_OTLP_ENDPOINT=<base>/v1/telemetry/users/<id>`, headers `x-api-key`, `X-Client-Name=jan-agent`, `X-Tokamak-Launch-Id`, resource attr `tokamak.launch.id`, `OTEL_SERVICE_NAME=jan-agent`, `JAN_AGENT_ENABLE_TELEMETRY=1`, traces `none` | logs + metrics (metrics only when Jan's capability probe reports `otlp-delta`) | `OTEL_LOG_USER_PROMPTS=1` | set |

Prompt capture is asked of the server once per launch
(`GET /v1/me/org-features`) for claude, codex, codex-app, cowork, copilot and jan-agent;
any failure reads as off, and the launch prints the Insights notice when it is on.

File-configured launchers without an environment indirection (Codex App, Cowork,
Droid, Pi) persist the id in the configuration file the launcher writes: it
refreshes on every `tokamak launch` and stays constant for any native start of
the app in between, so one launch id can span several native runs (OMP's
registry holds the fixed reference `_TOKAMAK_LAUNCH_ID`, which a native start
sends as a name the server drops, and DeepSeek Harness writes a fresh temporary
directory per launch, so neither carries a stale id); the
request- and session-tier joins still separate them, and only the launch-tier
fallback merges them.

## Known gaps and next steps

- **Settled rows written before the settlement writer carried the join labels
  stay unlinked.** Until `billingsettle.UsageRow` gained `launch_id`,
  `client_session_id` and `upstream_request_id`, every settled row (billing on,
  SHADOW included, in every environment) had all three NULL: it could link at
  the `window` tier or fall into gap sessionization, never at `request`,
  `session` or `launch`. Settled rows are sealed and the labels are request
  facts, so those rows are never back-filled. Durable evidence stored by a
  binary from before the fix also replays without them.
- **Behaviour change on billing bands when the labels reached settled rows.**
  A client without telemetry now gets real client sessions instead of
  30-minute `api:` gap sessions: request-derived rows keyed on its own
  `client_session_id` (`session` tier: Claude Code's `metadata.user_id`, Codex's
  `prompt_cache_key`, an SDK's `X-Session-Id`), or on `launch:<launch_id>`
  (`launch` tier: a launched Droid or DeepSeek Harness). Telemetry sessions that
  were linked by `window` move up to `request`, `session` or `launch`. This is
  the behaviour bypass bands always had; it is intended and more correct, not a
  regression.
- **Cumulative-only SDKs.** A client that exports cumulative sums or
  histograms (the OTel default when the temporality preference is not honoured)
  folds no tokens, cost, lines or active time. Check
  `client_telemetry_events.data->>'temporality'` (2 = cumulative) before
  suspecting the mapping.
- **Droid and DeepSeek Harness** export no telemetry: their sessions are
  request-derived only (`source = 'api'`), with metered figures and no prompts,
  tools or active time.
- **Copilot and OMP names are best knowledge, not observed.** Confirm
  them against `telemetry_vocabulary_samples` on a live band and adjust the
  tables in `adapters.go`; an unmapped name stays kind `unknown` and folds
  nothing, it does not break ingest. Codex's table was re-derived from codex-rs
  source on 2026-10-02 (0.155.0-alpha.9.2 and 0.160.0), not from a live band.
- **Codex rows before 2026-10-02** booked tokens to `launch:<id>` sessions and
  left conversation rows at zero reported tokens; history is not rewritten.
- **Non-passthrough inference paths** get `client_session_id` from headers, or
  from the body only when the route captured the raw body
  (`middlewares.RawBody`); the passthrough path always parses it.
- **`upstream_request_id` is stamped by the passthrough recorder only.** The
  transforming paths carry the gateway request id in `request_id`, which the
  request tier also accepts, but a client records what it saw on the response
  (`Request-Id` = gateway id there).
- **Launch-tier ambiguity.** One launch id can hold several telemetry sessions
  (`/clear` in Claude Code); a request without a session id is placed by window
  containment, then nearest start.
- **Jan Agent traffic recorded before a band knows the `jan-agent` label.**
  Exports are classified at ingest, so they stay name `other`, client
  `unknown`, and fold nothing, for good. Request rows keep `client_name` NULL,
  so the Tools panel (`clientExpr` reads the column) groups them as unknown
  for good; only the Insights reconciler still reads their stored
  `Jan-Agent/<ver>` User-Agent (`insightlink.Request.client`). Every band must
  run this server version before a Jan nightly sends `Jan-Agent/<ver>`.
- **Jan Agent semantics differ from the kind names in four places**
  (`api_error` includes run-level errors, `active_time` is run wall time,
  `tool_result` includes refusals, `tool_decision` includes config
  auto-accepts); see the jan-agent table above. Jan's TUI `/new` keeps the
  process-wide session id, so several conversations of one process share one
  session.
- **Vocabulary drift** is expected: new client versions rename events. The
  sampler bounds what is recorded; a new name needs a table entry, a test in
  `adapter_test.go`, and a line in the tables above.

## Local performance evidence

The reproducible session-list and heat-map benchmark uses synthetic projections
in disposable PostgreSQL, not customer records. The day-grain heat map expands
daily slots directly; hourly grains retain hourly expansion. See the
measurement and remaining capacity gates.
Local latency samples are not production p95 or reconciliation-quality evidence.
