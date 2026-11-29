# Gateway traffic controls

The gateway owns transport admission, not usage budgets or wallet admission. Route
classes are independent of permissions, API-key classes and authorization scopes.
Configuration names and startup aliases are listed in the
[generated environment reference](../reference/generated-environment.md#gateway).

## Runtime behavior

| Area | Behavior |
|---|---|
| Listener | Header reads default to 10 seconds, idle connections to 120 seconds and headers to 64 KiB. A 10-minute request-read backstop also covers early-return paths. Response write deadlines remain disabled so long generations and SSE are not truncated. |
| Bodies | Default/control requests allow 10 MiB, inference 32 MiB, uploads 256 MiB and ingest 4 MiB. Declared and chunked oversize requests return 413. Scope peeking is bounded and preserves the forwarded bytes. |
| Body deadlines | Control/public/billing bodies use the control timeout; inference/ingest use the inference timeout; uploads use twice the inference timeout. These are request-read deadlines, not response deadlines. |
| Concurrency | A global 2,000-request ceiling contains a separate 500-request inference ceiling. Saturation returns 503. Health probes remain outside admission control. |
| Rate limits | Off by default; observe records breaches without refusing; enforce returns 429 with `RateLimit-*` and `Retry-After`. Anonymous IP, failed-credential IP, key, session, organization, billing mutations and ingest have distinct rules. Unidentified API keys never fall through to session limits. |
| State | Token buckets and breakers are process-local. Limits are **per replica**, not cluster-wide: distributing requests across replicas can multiply aggregate admission. Shared Redis enforcement is not implemented. Saturated bucket maps honor the configured open/closed fail mode and retain depleted buckets. |
| Upstreams | Core, auth and billing proxies use pooled transports and resilience. Only replayable GET/HEAD/OPTIONS requests may retry; billable POSTs never retry. Half-open breaker probes are serialized and released on cancellation. Client body failures do not count as upstream failures. |
| Errors | Oversize bodies return 413; body-read deadlines return 408; unavailable upstreams and open breakers return 503; upstream timeouts return 504; other transport failures return 502. |
| Readiness | Core and auth `/readyz` are checked concurrently, with short-lived caching and coalesced probes. Billing is excluded by default so its outage does not remove the entire gateway from rotation. Unknown peer names fail startup. |
| Shutdown | SIGTERM/SIGINT first fail readiness, wait five seconds for deregistration, then allow in-flight requests to finish within the configured grace (300 seconds by default). Compose allows 320 seconds; increase its stop grace if increasing the application grace. |
| Security | Trusted proxy CIDRs determine whether forwarded client IPs are accepted. Invalid IP restrictions fail startup. Strict CORS, HSTS and persistent signing-key enforcement require intentional configuration. Rate-limit, acting-organization and execution headers remain browser-readable. |
| Signing keys | Persistent keys are required for stable multi-replica verification. Publish the next key, wait for verifier JWKS caches to refresh, then promote it while retaining the old verification key through token expiry. Incomplete or conflicting rotation inputs fail startup. |

## Runtime settings

Rate limits and the two concurrency ceilings can be retuned from the platform
console without a redeploy. The gateway holds no database, so the delivery is a
pull: core stores the override, and each gateway replica polls
`GET /v1/internal/runtime-config/gateway` (default every 30 seconds, authorized
by a gateway-minted core-access token) and republishes the result into its
traffic plane.

| Aspect | Behavior |
|---|---|
| Scope | The eleven `GATEWAY_RATELIMIT_*` / `GATEWAY_RL_*` keys plus `GATEWAY_MAX_INFLIGHT` and `GATEWAY_MAX_INFLIGHT_INFERENCE`. Timeouts, retries, breakers and every authorization key stay deployment-owned: they are copied into transports at construction, so a runtime label on them would not be true. |
| Application | The published snapshot is swapped whole. A request reads it once and finishes under it, so a refusal always names a limit that was in force for that caller. |
| Reset | Clearing an override in the console removes the key from the delivered set, and the replica returns to the value it was deployed with — the delivered set is applied over the deployed baseline, never merged with the previous delivery. |
| Rejection | A delivered value that will not parse is dropped on its own and logged; the rest of the snapshot still applies and the rejected key keeps its deployed value. An unrecognized rate-limit mode does **not** fall through to `off`. |
| Failure | Any unreachable core, non-200, oversized or malformed response leaves the running settings untouched. No response can clear the gateway's limits. |
| Ceilings | A delivered in-flight ceiling of zero is floored to the deployed default exactly as at boot, because `acquire` reads zero as unbounded. The console refuses zero for those two rows for the same reason. |
| Disabling | `GATEWAY_RUNTIME_CONFIG_ENABLED=false` runs the deployed settings and never polls. That key and the poll interval are deliberately not console-editable — they govern the delivery path itself. |

## Observability

Gateway-owned `tokamak_gateway_*` metrics cover requests, durations, upstream
failures, in-flight requests, identity and authorization, key-class refusals,
delegation minting, rate-limit events and saturation, breaker state, retries,
body refusals, shedding, unmatched routes and ephemeral signing keys, plus
`tokamak_gateway_stream_abort_total{cause}` for proxied responses cut mid-body
(`client_gone` when the caller hung up, `upstream_reset` when the upstream
truncated a response the caller was still reading). Route labels
use policy patterns, and unexpected HTTP methods collapse to `other`; credentials
and tenant identifiers are not metric labels. No identity-cache metric is shipped.

## Rollout

1. Verify core and auth readiness, the browser-origin list and signing-key setup.
2. Enable rate-limit `observe` and size limits from breach/saturation metrics.
3. Enable `enforce` after accounting for replica count and shared-IP callers.
4. Enable strict CORS and persistent-key enforcement with verified configuration.
5. Consider unmatched-route `deny` only after checking all intended route families.

Steps 2 and 3 can be done from the platform console once the gateway is
deployed; per-replica limits still have to be divided by the replica count.

Listener, body, transport and readiness protections are active without enabling
rate limiting. They can change responses for slow, oversized or unavailable
traffic. This document describes source behavior, not a production rollout claim.

## Local verification

From the repository root:

```sh
go -C tokamak-services/services/gateway test ./...
go -C tokamak-services/services/gateway test -race ./...
make -C tokamak-services lint test
python scripts/configuration/catalog.py --check
docker build -f infra/docker/tokamak/services-gateway.Dockerfile -t tokamak-gateway:local .
```

Gateway tests cover authorization boundaries, traffic classes, body limits,
rate/concurrency rules, retries and breaker recovery, readiness, key rotation,
security headers and metrics. Socket-level regressions exercise incomplete chunked
bodies and SSE continuing beyond the request-read deadline. Real provider billing,
cluster load distribution and deployment-specific identity remain separate checks.
