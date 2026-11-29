# MCP monitoring and access logs

The organization MCP page includes scoped monitoring and access history. MCP
also emits unsampled operational metrics and structured INFO access records.
Use **Grafana → Tokamak MCP Access** with the Prometheus datasource and search
the gateway, auth and core JSON logs for the event names below. Keep INFO logging
enabled and ship stdout through the deployment's existing log collector.

History and operational visibility are separate from MCP's organization opt-in
and from billing. They do not grant platform users tenant permissions or make
history available through MCP tools.

## Organization MCP page

Open **Organization → MCP connections** and use the **MCP activity** panel.
Organization administrators (`org.admin` at the active organization) can see all
members or switch to their own calls. Other members, including billing admins,
see only their own calls. Platform standing alone does not widen this scope.
History remains readable when MCP is disabled; disabling still revokes grants.

The panel shows request/success/denial/failure counts and p95 duration, with a
paginated table of timestamps, actor IDs, method/tool, outcome, HTTP status,
duration, and expandable correlation IDs. Filters cover 24 hours, 7 days or
30 days and one outcome. The latest page refreshes every 30 seconds while visible;
older pages use stable ID cursors and refresh manually. Failed refreshes retain
the last successful snapshot with an error and its original update time.

Only requests reaching the MCP handler with verified actor/organization claims
enter tenant history. Earlier gateway or unauthenticated refusals remain in
operational logs, where no unverified organization is inferred. OAuth and
connection-management HTTP operations also remain operational events. History
starts after this revision is deployed; old stdout records are not backfilled.

Core migration `000142_mcp_access_history` persists normalized metadata only.
Records use auth-owned actor IDs, avoiding an incorrect foreign key into core's
separate user table. Responses omit stored organization IDs per row and assert
the acting organization at the page level. No tokens, email addresses, tool
arguments, response content or summary text are stored.

- `GET /v1/me/mcp-activity`: authenticated human's own records in the active org.
- `GET /v1/admin/active-org/mcp-activity`: `org.admin` at that organization,
  checked by gateway policy and core; inference/management keys and MCP tokens
  cannot read either history endpoint.
- Query: `organization_id` is an expected-context check, never an override;
  `hours=24|168|720`, optional `outcome`, optional positive decimal `cursor`.
  Unknown/duplicate parameters are rejected. Pages contain at most 25 records.

Reads are limited to 30 days. A lifecycle-bound worker removes expired records
at startup and every minute in batches of 10,000 per replica; large backlogs can
take multiple passes. The timestamp index and `SKIP LOCKED` bound cleanup work.
History uses one best-effort write with a two-second timeout after each call;
failure does not change the protocol result. Logging failures can leave gaps, so
missing records must not be interpreted as proof of no calls. Inspect
`mcp_history_write_failed`, `mcp_history_cleanup_failed`, and
`tokamak_mcp_history_writes_total{outcome="error"}` when investigating gaps.

## Coverage

| Event | Source | Coverage |
|---|---|---|
| `mcp_http_access` | gateway | Every HTTP request reaching the gateway MCP middleware, including CORS/IP/auth refusals, limits, cancellation and recovered panics |
| `mcp_http_access` | auth | OAuth discovery, authorization, exchange, identity, configuration, organization settings, connection listing and revocation |
| `mcp_http_access` | core | Requests reaching the core MCP resource, including transport and delegation refusals |
| `mcp_protocol_access` | core | One record per POST reaching the MCP handler, including initialization, notifications, tool listing/calls, SDK/schema rejection, unknown methods/tools and malformed bodies |
| `insights_mcp_read` | core | Additional handler execution metadata and result row count for tools that execute |

Gateway HTTP records measure client attempts. Auth and core records are separate
hops; do not sum them with gateway counts. Requests rejected before HTTP parsing
or before reaching the process belong to ingress/network monitoring. Logging is
not a durable financial/audit ledger; process loss and collector retention still
apply. No request/response data capture is enabled by this instrumentation.

## Fields and correlation

HTTP records contain `service`, `operation`, `http_method`, `http_status`,
`outcome`, `duration` and `request_id`. Core records also include `mcp_method`,
`tool` and `protocol_outcome` when known. Duration follows Zerolog's configured
duration unit, milliseconds by default; Prometheus durations are always seconds.

`actor_id`, `organization_id` and `grant_id` come only from verified identity or
delegation. Unverified attempts remain unattributed; an email header, query
parameter or tool argument never supplies a logged identity. OAuth events gain
identity only after a successful exchange/approval, and organization settings
events only after membership/permission checks succeed.

Correlate records with `request_id` and, when tracing is active, `trace_id`.
UUID request/grant IDs retain their normalized form. Other identifier strings
are SHA-256 digests truncated to 128 bits with a `sha256:` prefix, so a caller
cannot place arbitrary credential text in an access record through an ID header.

Records never contain bearer tokens, cookies, OAuth codes/refresh tokens, email
headers, tool arguments, result bodies, summary text, raw unknown method/tool
names or arbitrary SDK error messages. Unknown names become `unknown`; absent
tools become `none`. Error details remain on the protocol response, not in these
access records. Metrics have bounded labels and never use user/org/grant/request
IDs as labels.

## Outcomes and metrics

HTTP status is separate from protocol outcome: a successful HTTP 200 can carry a
tool error. Protocol outcomes are `success`, `denied`, `invalid`, `not_found`,
`rate_limited`, `cancelled`, `timeout`, `error` and `panic`. Expected missing cached
summaries use `not_found`, not a service-failure alert. A pre-dispatch refusal may
have `mcp_method=unknown` because its body was deliberately not read.

| Metric | Labels |
|---|---|
| `tokamak_mcp_http_requests_total` | `component`, `operation`, `method`, `status`, `outcome` |
| `tokamak_mcp_http_duration_seconds` | `component`, `operation` |
| `tokamak_mcp_http_inflight` | `component`, `operation` |
| `tokamak_mcp_protocol_calls_total` | `method`, `tool`, `outcome` |
| `tokamak_mcp_protocol_duration_seconds` | `method`, `tool` |
| `tokamak_mcp_history_writes_total` | `outcome` (`ok` / `error`) |

`component` is `gateway`, `auth` or `core`, independent of a scrape target's
`service` label. Use `component="gateway"` for total client requests. Protocol
metrics are emitted by core only; aggregate replicas with `sum`. Series appear
when a label combination is first observed. Existing metrics listeners remain
gateway `9092`, auth `9093`, core `9091`; existing scrape targets cover them.

The provisioned dashboard includes request/tool rates, refusal status, p95
latency, in-flight requests and OAuth activity. Alerts require at least 20
requests in five minutes and a failure ratio above 5% sustained for five minutes:
`TokamakMCPGatewayErrors` counts HTTP 5xx; `TokamakMCPToolFailures` counts tool
`error|timeout|panic`, including errors returned with HTTP 200. Permission/input
refusals, missing cached summaries and caller cancellation are excluded.

## Deployment and validation

The local Compose monitoring setup automatically loads
[`tokamak-mcp.json`](../../../infra/docker/tokamak/observability/grafana/provisioning/dashboards/tokamak-mcp.json)
and [`mcp.yml`](../../../infra/docker/tokamak/observability/rules/mcp.yml). External
deployments must import these into their existing monitoring configuration.
Alertmanager routing and log storage/retention remain deployment-owned; adding
rules does not configure notification recipients or a log datastore.

Alert tests are in
[`mcp.test.yml`](../../../infra/docker/tokamak/observability/tests/mcp.test.yml).
From that directory, run `promtool test rules mcp.test.yml`.
Service tests exercise protocol success/errors and ensure access fields omit
sensitive content. No live Grafana instance or deployment was changed.
