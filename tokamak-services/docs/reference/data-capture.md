# Data capture

An organization can record every inference request it sends through Tokamak
together with the **fully reassembled response** — every message, tool
definition, tool call, thinking block, stop reason and usage figure — tagged by
the client, stored in the platform bucket or the organization's own
S3-compatible bucket, indexed for search, and exported as training data.

Capture records are **never billing evidence** and never grant scope. Cost
lives on `token_usage`; join on `execution_id`.

## Switching it on

| Who | Where | What |
|---|---|---|
| Platform admin | Console → Organizations → *org* → Features / Data capture | The `data_capture` feature (off by default). Switching on starts in **metadata only**. |
| Organization admin (`org.admin`) | Web → Settings → Data capture | Mode (`off` · `metadata_only` · `full`), images, redaction, raw SSE, default tags, retention, member opt-out, member self-export, require-tag, destination bucket. |
| Member | `tokamak launch` | Sees a recording notice. `--no-capture` (honoured when the org allows opt-out) or `--capture=metadata` (always honoured). |
| Member | Web → Account → Captured data | Their own counts and, when the organization sets `member_self_export` and the mode is `full`, exports of the requests they sent (see [Members' own exports](#members-own-exports)). |
| Agent manager (`org.agents.manage`, or `team.admin` at the agent's team) | Web → Agents → *agent* → Settings / New agent | The agent's own ceiling: `inherit` · `metadata_only` · `off` (auth `service_accounts.capture_mode`, 000033). Lowers only; see below. |

A feature or settings change takes effect within 30 s (`CAPTURE_POLICY_TTL`):
the per-request decision is cached per organization, and the replica that took
the write drops its cache immediately. Every switch, settings, destination,
retry and purge action writes an admin audit entry.

## Tags

`X-Tokamak-Tag` labels a request; see [tags.md](tags.md). The organization's
default tags are merged in (union). `require_tag` captures tagged requests only.

## The decision, per request

```
capture = feature(data_capture) && mode != off
          && !(require_tag && no request tags)
          && !(member_opt_out_allowed && X-Tokamak-Capture: off)
          && agent_cap != off
mode    = X-Tokamak-Capture: metadata  ⇒ metadata_only (content_omitted = true)
          agent_cap = metadata_only     ⇒ metadata_only (content_omitted = true)
```

### An agent's ceiling

`agent_cap` is the calling agent's own setting (auth `service_accounts.capture_mode`,
migration 000033). `ValidateAPIKey` reads it live with an agent key, the gateway
signs it into the delegation JWT as `tokamak.principal.capture_cap` (only beside
`tokamak.principal.service_account_id`; `inherit` is the claim's absence) and core
reads it in `accept_gateway_jwt` into `Principal.CaptureCap`. `capturehook.Begin`
returns early for `off` (no policy lookup) and otherwise applies
`capture.ApplyAgentCap` after `Decide`, so neither a header, a tag nor
`require_tag` can raise it, and it never turns capture on. A claim value core
does not know reads as `off`. Each request mints a fresh delegation token, so a
change applies to the agent's next request. Personal keys and session callers
never carry a ceiling.

Who may set it: whoever manages the agent (`PATCH /api/auth/service-accounts/{id}`
`capture_mode`, or `capture_mode` on create). Each change writes a
`service_account.capture_mode_changed` audit row with `from` and `to`. An agent's
records are those whose `user_id` is its `principal_user_id`: the agent page
counts them with `GET /captures?user_id=` and purges them with
`POST /captures/purge {from, to, user_id}` (both `org.admin`), both served by
`capture_records_org_user_time`.

An organization with capture off costs one cached map lookup per request and
no buffers.

## Pipeline

```
request path ─ Forward ─► response to client ─► usage row ─► Finish(): one non-blocking send
                                                                │
Stage 1 writer (1 goroutine / replica) ◄────────────────────────┘
  reassemble (Anthropic / Chat / Responses folders) → redact → split prompt
  blocks → hoist media → gzip → INSERT capture_outbox (dedicated pool, batches)
Stage 2 capture-uploader (any replica, FOR UPDATE SKIP LOCKED leases)
  put blocks the bucket lacks → put record → INSERT capture_records + blocks,
  DELETE outbox row (one transaction) · per-destination breaker · dead letters
capture-retention: rows + objects + blocks past retention; Purge on demand
```

* **Response head.** A capturing forward keeps up to `CAPTURE_MAX_RESPONSE_BYTES`
  (8 MiB) of the decoded response, weighed against a per-replica budget
  (`CAPTURE_MEMORY_BUDGET_BYTES`, 256 MiB). When the budget is exhausted the
  record keeps a 64 KiB preview and says `response.omitted: true`.
* **Every forward is a record** — upstream errors, transport failures
  (`transport_error`, status 0), cancelled and cut streams (`partial: true`).
* **Reassembly never touches the request.** An event shape the folder does not
  know sets `reassembly_error` and the raw SSE text is kept for that record.
* **Keep-alives** injected by the streaming layer never reach the capture.
* **Prompt blocks.** `tools`, each `system` block and each message are stored
  once per organization as content-addressed blocks (sha256 of canonical JSON,
  **after** redaction). A record references them; the detail view and exports
  rehydrate. Canonical JSON reorders keys: the store is lossless, not byte-exact.
* **Images and documents** inline as base64 become `{"$tokamak_blob": sha, ...}`
  sidecars (`images: sidecar`), are dropped with a marker (`drop`) or kept
  (`inline`).

### Guarantees

Capture is **at most once** per request with a bounded, **counted** loss
window, and it never adds latency, connections or memory pressure to an
inference call beyond one channel send and a capped buffer.

| Failure | Inference | Captured data |
|---|---|---|
| Queue full (burst) | none | dropped, counted per org (`dropped_count`) |
| Postgres slow / capture pool busy | none | dedicated pool, 5 s timeouts, counted drops |
| Bucket unreachable / wrong credentials | none | rows wait; breaker; dead letter after `CAPTURE_MAX_ATTEMPTS` (visible, retryable) |
| Pod crash | none | ≤ 250 ms of events lost; outbox rows safe |
| Rolling deploy | none | writer drains to the outbox until the queue has been empty for 200 ms, at most 5 s; anything still queued then is counted as dropped |
| Outbox over `CAPTURE_OUTBOX_MAX_BYTES` | none | inserts stop, counted drops |
| Org destination row unreadable when the record is built | none | record dropped and counted (never written without the org prefix) |

**Staged** = the row is in `capture_outbox` (durable). **Captured** = the object
is in the bucket and the `capture_records` row exists.

**Deletion is object-first.** Retention and purge delete the object, then the
index row — only for objects that are gone (deleted, or already absent: a 404
/ `NoSuchKey` counts as deleted). A failed object delete keeps its row, is
logged at warn and counted, and the next retention sweep retries it (sweeps
walk a keyset, so kept rows never hide the rows behind them; a destination
that fails three deletes in a row is skipped for the rest of that batch). A
purge that could not delete every object answers **502** `purge_incomplete`
with `data.deleted` and `data.failed`; the kept records are exactly what a
repeated purge retries. The audit entry records both counts.

## Storage layout

```
<prefix>/org=<id>/dt=<YYYY-MM-DD>/hour=<HH>/<execution_id>.json.gz   record envelope
<prefix>/org=<id>/blocks/<sha[0:2]>/<sha>.json.gz                     prompt blocks
<prefix>/org=<id>/blobs/<sha[0:2]>/<sha>                               images / documents
<prefix>/org=<id>/exports/<export_id>/...                              exports (see below)
```

Hive-style partitions read directly in Athena, DuckDB and Spark. The platform
bucket is `ARCHIVE_S3_*` under `CAPTURE_S3_KEY_PREFIX` (default `captures`).

With no platform bucket configured, `TOKAMAK_CORE_CAPTURE_LOCAL_STORAGE_PATH`
makes a directory on core's disk the platform store instead (Tokamak Lite sets
it to `/data/capture`). The unprefixed catalog key `CAPTURE_LOCAL_STORAGE_PATH`
is accepted only as a legacy alias, with a startup warning; use the runtime
name. The key layout is the same; files are written atomically
with mode 0600, and keys that are absolute or escape the directory are
refused. It suits a single core instance only. A local store cannot presign,
so record and export links become API paths that stream the object through
core under the route's own authorization:
`GET /v1/admin/active-org/captures/exports/:exportId/files/*fileName`,
`GET /v1/me/captures/exports/:exportId/files/*fileName` (the export's owner
only) and `GET /v1/admin/active-org/captures/records/:executionId/raw`. Only a
file listed in that finished export is served.

When both are configured, S3 is preferred, subject to a backend-switch guard.
Core records which backend owns the platform capture objects in the one-row
table `capture_platform_backend` (core migration
`000002_capture_platform_backend`; `backend` is `s3` or `local`), and claims
it at startup, before the platform store is handed to anything (reads,
presigns, deletes and writes alike):

- **A row exists:** it is the owner. The platform store starts only if the
  configured backend matches it.
- **No row:** core claims one, atomically (insert if absent, then read back,
  so concurrent starts settle on one owner). If any platform evidence already
  exists (a capture record, export, session or block stored with the
  `platform` provider, or a pending platform upload in the outbox), the owner
  is `s3`, whatever the bucket is called, because the platform store was
  S3-only before Tokamak Lite. Otherwise the configured backend is claimed.
  A local directory is claimed only after it has been initialized
  successfully, so a failed local start leaves no claim behind. A missing row
  is thus claimed, never treated as permission to start either backend.

When the recorded owner differs from the configured backend, core does not
start the platform store: its log names both backends and points to the move
procedure below, and platform rows fail to resolve with a clear error instead
of reaching a store that never held them. Adding an S3 bucket to an install
whose objects live in the local directory therefore stops the platform store
rather than silently repointing existing records, sessions, exports and
blocks.

To keep serving the existing objects, keep the current configuration. To move
between backends, which is a manual operator step:

1. Optionally pre-copy the platform objects to the new backend under the
   same keys (`<prefix>/org=<id>/...`; the local directory and the bucket use
   the same layout) while core still runs, to shorten the outage.
2. Stop every core instance and let it drain, and keep all of them stopped
   until step 6. The recorded backend is checked when a store starts, so it
   does not fence a running core: a core left running keeps writing to the
   old backend after the row changes.
3. Make the final copy of every platform object, now that nothing writes.
4. Verify the copy: the same keys and sizes (or checksums) on both sides.
5. Record the new owner, in core's schema, with an upsert keyed by the
   singleton row id. A database upgraded from before the table existed may
   have no row at all: its `s3` owner is inferred from the existing platform
   rows until core first claims it, and a plain `UPDATE` would then change
   nothing. The upsert works in both cases:

   ```sql
   INSERT INTO capture_platform_backend (id, backend) VALUES (1, 'local')
     ON CONFLICT (id) DO UPDATE SET backend = EXCLUDED.backend, recorded_at = now();
   ```

   Use `'s3'` when moving to a bucket, `'local'` when moving to the local
   directory. Then verify the row:
   `SELECT id, backend, recorded_at FROM capture_platform_backend;` must
   return exactly one row, `id = 1`, with the new backend.
6. Change the configuration (for S3, set the bucket and remove
   `TOKAMAK_CORE_CAPTURE_LOCAL_STORAGE_PATH`), then start core again.

Records, blocks and export parts are gzip bytes stored as `application/gzip`
with `Cache-Control: no-transform` and **no `Content-Encoding`**. Objects
written before 2026-10-01 carried `Content-Encoding: gzip`; a proxy in front
of an S3-compatible origin (Cloudflare, for one) decodes such an object for a
reader that does not accept gzip, which is what the AWS SDK declares on every
GetObject, so core received plain JSON under a `.json.gz` key. `Gunzip`
accepts both forms: bytes without the gzip magic number are taken as the
already-decoded object.

### Organization buckets

Any S3-compatible endpoint (AWS, GCS interop, MinIO, R2). The secret is
encrypted with the Claude Pool cipher (`TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY`,
AAD bound to the organization) and never returned. Saving runs a put / get /
delete probe and records `verified_at` or `last_error`. Add a bucket lifecycle
rule matching the retention as a backstop.

Core connects to the endpoint an organization admin types, so it is held to
public, encrypted hosts:

* **At save** (and again whenever a client is built for a stored row), the
  endpoint must be an `https` URL with no userinfo, query or fragment, and its
  host must not be an IP literal in loopback, private (RFC 1918, `fc00::/7`),
  link-local (`169.254.0.0/16`, `fe80::/10` — cloud metadata), CGNAT
  (`100.64.0.0/10`), multicast, unspecified or other reserved space, nor a
  single-label name (`capture-minio`), `localhost`, a `.local` / `.internal`
  name or a metadata host (`metadata.google.internal`). The bucket must not be
  an IP address and the region must be a plain label. Empty endpoint = AWS.
* **At dial time** the organization-destination client refuses any connection
  whose *resolved* address is in those ranges, so DNS rebinding or a bucket
  label that resolves inside the network fails with `endpoint_blocked`. That
  client dials directly (no `HTTP(S)_PROXY`). The platform bucket
  (`ARCHIVE_S3_*`) is operator configuration and is not guarded.
* **Probe errors are generic.** Verify answers `ok: false`, `error`
  ("destination probe failed at put (AccessDenied): check bucket, region,
  credentials and endpoint") and `error_code` — the S3 error code when the
  endpoint returned one, else `endpoint_blocked`, `timeout`,
  `secret_unavailable`, `invalid_destination` or `network`. The raw error
  (hosts, response bodies) is logged server-side only; `last_error` stores the
  generic text.

`CAPTURE_DESTINATION_ALLOW_PRIVATE_ENDPOINTS=true` (default false, read-only in
the platform console) admits `http` and private hosts and relaxes the dial guard
to refuse link-local addresses only, so the cloud metadata service stays
unreachable (`169.254.0.0/16`, `fe80::/10` and the metadata host names are
refused at save and at dial either way). It exists for a local MinIO such as `http://capture-minio:9000`; never set
it in a shared environment.

## The record (envelope version 1)

```json
{
  "envelope_version": 1, "execution_id": "…", "captured_at": "…",
  "capture_mode": "full", "content_omitted": false,
  "identity": {"organization_id": 1, "user_id": "42", "team_id": 3, "api_key_id": "…"},
  "client": {"client_name": "claude-code", "user_agent": "…", "launch_id": "…", "client_session_id": "…",
             "run_id": null, "workload_class": null, "tags": ["exp-42"], "tags_rejected": 0,
             "request_id": "…", "trace_id": "…"},
  "routing": {"route": "/v1/messages", "dialect": "anthropic_messages", "stream": true,
              "model_requested": "…", "model_upstream": "…", "model_echoed": "…", "provider": "…",
              "credential_source": "provider_key"},
  "request": {"bytes": 41204, "sha256": "…", "headers": {"anthropic-version": "…"},
              "forwarded_diff": {"model_from": "…", "model_to": "…"},
              "body": {"fields": {…}, "tools_ref": "sha", "system_refs": ["sha"], "messages_key": "messages",
                       "message_refs": ["sha", "…"]}},
  "response": {"status": 200, "upstream_status": 200, "terminal_event": "message_stop", "partial": false,
               "truncated": false, "omitted": false, "reassembly_error": null, "final": {…},
               "headers": {…}, "bytes": 18231},
  "usage": {"prompt_tokens": 4, "completion_tokens": 1811, "cache_read_tokens": 39880,
            "cache_creation_tokens": 1102, "cache_creation_1h_tokens": 0, "usage_reported": true},
  "timing": {"started_at": "…", "ended_at": "…", "duration_ms": 8400, "time_to_first_token_ms": 1900},
  "redaction": {"enabled": true, "method": "regex", "version": "v1", "count": 1}
}
```

In `metadata_only` the request body, headers and the response are absent
(`"final": "[OMITTED]"`). Redacted strings read `[REDACTED:<kind>]`.
`request.sha256` is over the request body after redaction when redaction is on
(a digest of the raw bytes would confirm a guessed secret). The redactor skips
only a `thinking` block's `signature` and a `redacted_thinking` block's `data`;
fields with those names anywhere else are redacted.

## Index

`capture_records` (no body bytes): identity, session labels, route/dialect,
models, provider, client, tags (GIN), status/error, partial/truncated flags,
tokens, timing, sizes, object key, `preview` tsvector over the first user turn
and the last assistant text (4 KiB each, `simple` config), `expires_at`.

## What cannot be captured

Token ids and logprobs (no provider API returns them), per-step environment
state, local tool execution (the next request carries the tool result the agent
chose to send), anything a client sends outside Tokamak.

## Configuration

`CAPTURE_ENABLED` (kill switch, default true — the feature is per org),
`CAPTURE_S3_KEY_PREFIX`, `CAPTURE_DB_DSN` (separate Postgres for the outbox; same
migrations), `CAPTURE_DB_MAX_OPEN`, `CAPTURE_QUEUE_SIZE`, `CAPTURE_BATCH_ROWS`,
`CAPTURE_FLUSH_INTERVAL`, `CAPTURE_MAX_RESPONSE_BYTES`,
`CAPTURE_MEMORY_BUDGET_BYTES`, `CAPTURE_OUTBOX_MAX_BYTES`,
`CAPTURE_UPLOAD_WORKERS`, `CAPTURE_UPLOAD_INTERVAL`, `CAPTURE_MAX_ATTEMPTS`,
`CAPTURE_POLICY_TTL` (also how long the writer caches an organization's
destination), `CAPTURE_RETENTION_INTERVAL`, `CAPTURE_PLATFORM_QUOTA_BYTES`,
`CAPTURE_PRESIGN_TTL`, `CAPTURE_DESTINATION_ALLOW_PRIVATE_ENDPOINTS` (local
development only, see [Organization buckets](#organization-buckets)). See
[generated-environment.md](generated-environment.md).

Locally, `infra/docker/tokamak/compose.capture.yml` (`--profile capture`) runs
MinIO with a platform bucket and an organization bucket; set
`CAPTURE_DESTINATION_ALLOW_PRIVATE_ENDPOINTS=true` to point an organization
destination at `http://capture-minio:9000`.

## Sessions, search and labels

A trajectory is a **session**: `session_key` = the client's session id, else
the launch id, else the record itself. A client that sends neither but
continues a conversation gets the derived `conv:` id as its session id
([Insights data model](insights-data-model.md#derived-conversation-id-conversationfor)),
so each conversation is one trajectory rather than one record per request. `capture-manifest` (every 2 min) folds
records into `capture_sessions` and writes
`<prefix>/org=<id>/sessions/<hash>.manifest.json` (record keys, tags, labels,
Insights telemetry counters, governance: consent basis, mode, redaction,
retention). Web → Insights → **Captured data** lists records (tags, person,
model, client, status, time, full-text `q`), opens a record with its
conversation rebuilt from the prompt blocks, and shows sessions as timelines.

**Labels** are post-hoc (`labels[]`, `resolved`, `reward` 0–1, `label_source`
tests · user · llm_judge · heuristic, `note`). They never delete a session;
exports filter on them with flags.

## Exports

`POST /v1/admin/active-org/captures/exports` queues a job (`capture-export`, one
running export per organization). One trajectory per session, written to the
organization's destination under `exports/<id>/`, with `README.md` (a Hugging
Face dataset card: licence placeholder, tags, size, Personal and Sensitive
Information, source data producers, unavailable fields) and `manifest.json`
written **last**. A record the export selected but could not read back from the
bucket is left out and counted: `skipped` on the export row (core migration
000130), in `manifest.json` and on the Exports page, with the first 20 logged at
warn. An export whose every record was unreadable **fails** with the cause
rather than finishing `done` with an empty dataset.

| Format | Files | Shape |
|---|---|---|
| `atif` (default) | `data/part-NNNNN.jsonl.gz` | ATIF v1.8 trajectory per line: `agent.tool_definitions`, a `source: system` step, user steps, agent steps with `reasoning_content`, `tool_calls`, `observation.results`, `metrics`; compaction as a system step with `extra.context_management`; `extra._tokamak` metadata |
| `trl` | `data/part-NNNNN.jsonl.gz` | `{messages, tools, _tokamak}` in the OpenAI convention; `tools` and tool-call `arguments` are JSON strings; per-message `loss` (assistant true); one line per compaction segment |
| `sharegpt` | `data/part-NNNNN.jsonl.gz` | `{conversations:[{from, value}], system, tools}` with `<think>`, `<tool_call>`, `<tool_response>` tags (lossy) |
| `native` | `data/part-NNNNN.jsonl.gz` | the rehydrated envelopes, one per line |
| `lerobot` | `data/chunk-000/file-000.parquet`, `meta/episodes/chunk-000/file-000.parquet`, `meta/tasks.parquet`, `meta/info.json` | episode = session, frame = request; `episode_index, frame_index, index, timestamp, task_index`, `messages`/`response` JSON-string columns, `next.success` = `resolved` |

Filters (flags): `resolved_only`, `max_turns`, `max_tokens`, `drop_limit_exits`,
`one_per_task` (by `task:*` tag), `strip_ephemeral_system`. Media: `ref`
(typed `tokamak-blob:<sha>` references), `inline` (data URIs), `omit`.
`annotations: true` attaches the Insights session summary (machine-generated)
when the organization has prompt summaries on.

The export row carries `scope` (`org` or `self`) and, for `self`,
`subject_user_id` (core migration 000140; a CHECK keeps the two consistent).
The administrator's list shows every export with its scope and the requester's
email (`created_by_email`).

### Members' own exports

When an organization administrator switches **Members can export their own
data** on (`member_self_export`, default `false`) and the
mode is `full`, any member of the organization can export the requests they sent
themselves from Account → Captured data, with the same formats, filters and media
options. It is not an RBAC permission: the routes below are the caller's own,
like `/v1/usage/me`.

- **Subject.** The server sets the subject to the authenticated caller; the
  client never supplies it. A body whose `user_ids` names anyone else, or that
  asks for `annotations` (summaries can describe other people's steps), or
  whose `session_keys` names a session the member sent no request in, is 400.
- **Record-level scoping.** A self export selects sessions in which the member
  has at least one record and writes **only the member's records** from them.
  In a session someone else also worked in, the other person's requests are
  never selected; the session's title, labels, reward and note (which describe
  the whole session) are left out, and its totals are recomputed from the
  member's records. So **Resolved sessions only** keeps only sessions wholly the
  member's, and the preview counts a shared session as unlabelled. A tag filter
  and the date range are judged on the member's own records, never on a shared
  session's combined tags or window, so another person's tag or later activity
  neither selects a session nor shows in a count. A request still carries the full conversation history the
  member's client sent with it, so if that client resent another person's
  earlier turns (for example after picking up a shared conversation), those
  turns appear as context in the member's trajectory. The export does not trim
  history. Metadata-only records carry no content and are left out
  (the preview counts them as `metadata_only`).
- **Who.** A signed-in session or a personal management-class key, in the
  caller's active organization; any other principal type is refused. The
  gateway pins the organization
  (`ScopeStatic`) and admits management keys only; core refuses inference keys,
  agent keys and service principals, and confirms live membership (fails closed
  with 403 `not_a_member`).
- **Limits.** One queued-or-running self export per member (409
  `export_in_progress`); the organization's single export runner and session
  cap still apply. With the switch off, creating or previewing answers 403
  `member_export_disabled`; the member still lists and downloads exports they
  already made. The worker checks the switch, mode and membership again when it
  picks up a queued self export, so switching member exports off, lowering the
  mode or removing the member fails that export before it writes anything.
- **Visibility.** A member lists and reads only their own self exports; any
  other id is 404. Exports land in the organization's destination under
  `exports/<id>/`, where administrators see them too, marked *Member's own*.
  `manifest.json` carries `scope` and `subject_user_id`; the dataset card says it
  holds one member's requests. Create and read (download links) are audit-logged.
- **Rolling deploys.** A self export's request JSON names a placeholder user
  (`member-self-export`), and the subject lives only in `subject_user_id`. So a
  worker from before 000140 that claims the job during a rollout or rollback
  selects nothing and writes an empty dataset rather than an organization-wide
  one. Current code ignores the placeholder and never returns it.

## API

| Method | Path | Gate |
|---|---|---|
| GET/PUT | `/v1/admin/active-org/capture-settings` | `org.admin`, management key |
| PUT/DELETE | `/v1/admin/active-org/capture-destination` | `org.admin`, management key |
| POST | `/v1/admin/active-org/capture-destination/verify` | `org.admin`, management key |
| POST | `/v1/admin/active-org/captures/dead-letters/retry` | `org.admin`, management key |
| POST | `/v1/admin/active-org/captures/purge` `{from,to,user_id?}` (`user_id` narrows to one person or agent principal; 502 `purge_incomplete` on a partial purge) | `org.admin`, management key |
| GET | `/v1/admin/active-org/captures` | `org.admin`, management key (audit-logged) |
| GET | `/v1/admin/active-org/captures/records/:executionId` | `org.admin`, management key (audit-logged) |
| GET | `/v1/admin/active-org/captures/sessions[/:sessionKey]` | `org.admin`, management key |
| POST | `/v1/admin/active-org/captures/sessions/:sessionKey/labels` | `org.admin`, management key |
| POST/GET | `/v1/admin/active-org/captures/exports[/:id]` · `GET …/exports/preview` | `org.admin`, management key |
| GET | `/v1/me/captures/summary` | any member (self), management key; mode, switch and the caller's own counts |
| POST/GET | `/v1/me/captures/exports[/:id]` · `GET …/exports/preview` | any member (self), management key; needs `member_self_export` and mode `full` to create; only the caller's own exports |
| GET | `/v1/admin/organizations/:id/capture` | `admin.workspace.manage` (counts only) |
| PUT | `/v1/admin/organizations/:id/capture-settings` | `admin.workspace.manage` |
