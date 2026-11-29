# Deployment status

One view of every optional feature and integration in a deployment. For each one it answers three questions: is it **enabled**, is it **configured**, and does it **work**? It also tells you whether the four services report, run the same image and agree with each other.

| Surface | Who | What |
|---|---|---|
| Console `/status` | Platform admins with `admin.settings.manage` | Every feature with its evidence, plus a card per service |
| `GET /v1/admin/status` | Same permission (gateway row and core middleware) | The full snapshot, sent with `Cache-Control: no-store`. `?refresh=true` asks for a snapshot at most 2 s old; the default allows 15 s |
| `GET /v1/status` | Anyone, no credential | A redacted component summary for a status site. Cached for 30 s, rate-limited, and always `200` |

The page does not authorize anything, admit traffic or count as billing evidence. It reads evidence that already exists and has no switches of its own.

## Where the evidence comes from

Core collects all of this in one pass (`infra/platformstatus.Collector`) and caches the result. That way anonymous `/v1/status` traffic cannot be turned into probe traffic.

| Evidence | Source |
|---|---|
| Settings per service | The environment reports that core, auth, billing and gateway publish about once a minute: state (`set` / `default` / `missing` / `optional-unset` / …) and non-secret values. Secrets only ever appear as a state |
| Peer secret agreement | The fingerprint comparisons adminconfig already runs: the billing service and ops tokens, and the provider, Claude Pool and gateway key rotations |
| Live probes (2 s each) | The core database ping, auth `/readyz`, billing `/readyz` (if `TOKAMAK_BILLING_URL` is set), the gateway delegation JWKS (`TOKAMAK_DELEGATION_JWKS_URL`) and the identity provider's JWKS when single sign-on is on in core |
| Sign-in methods | Auth's live sign-in state: effective switches including console overrides, and what the deployment can serve |
| Stored state | Active providers and provider models; open AZ-29 overage breakers |

A report counts as configuration evidence for an hour (adminconfig's staleness rule). It counts as liveness evidence for three minutes. That way a pod replaced by a restart stops counting as up, but its last configuration is still visible.

## Status rules

`domain/platformstatus.Evaluate` is a pure function of that evidence. Each feature rule returns `enabled` and records checks. A check is either `config` (a setting is present or valid) or `live` (a probe, a peer comparison or stored state).

| Status | Meaning |
|---|---|
| `disabled` | Switched off in this deployment. Its checks do not apply |
| `misconfigured` | Enabled, but a config check fails (for example, Stripe is the provider but there is no webhook secret) |
| `failing` | Configured, but a live check fails (for example, billing `/readyz` is down or the token fingerprints disagree) |
| `degraded` | Works, with a warning worth reading (for example, an ephemeral gateway signing key, or Redis missing for Claude Pool affinity) |
| `unknown` | Not enough evidence: no fresh report, a probe was skipped, or auth's sign-in state was unreadable. This is not a failure |
| `operational` | Enabled, configured and every check passes |

`configured` is `no` when any config check fails, and `correct` is `no` when any check fails. A missing report reads as `unknown`, never as "unset". Unsafe switches fail in `stag` and `prod` but only warn in `dev`. These are the admin bypasses, preview login, permissive revocation, private capture endpoints and BYOK endpoint overrides.

Each service card shows how many pods reported recently and their image versions. If the live pods run different images or report different values for a setting, the card is `degraded` and names the settings. A pod that has stopped reporting (for example, one a rolling deploy replaced) counts as stale and is left out of the comparison. If the stored reports cannot be read at all, the snapshot carries a notice and the console shows it, so a failed read is not mistaken for silent services. The **Release alignment** feature does the same across services, so you can see whether a deploy finished everywhere.

## Public summary (`/v1/status`)

```json
{
  "status": "operational",
  "environment": "prod",
  "generated_at": "2026-10-23T12:00:00Z",
  "components": [
    { "id": "api", "name": "Model API", "status": "operational" },
    { "id": "auth", "name": "Sign-in and API keys", "status": "operational" },
    { "id": "billing", "name": "Billing", "status": "operational" }
  ]
}
```

| Component | Built from |
|---|---|
| `api` | The gateway and core services, and the `gateway`, `core-api` and `model-catalog` features |
| `auth` | The auth service, and the `auth-service` and `oidc` features |
| `billing` | The billing service, and the `billing-ledger` and `payments` features. Omitted when the billing ledger is disabled |

Statuses use status-page vocabulary: `operational`, `degraded`, `partial_outage` (some feature is misconfigured), `major_outage` (a live check fails) and `unknown`. The top-level `status` is the worst of the components. Only features on the request path feed a component, so a misconfigured optional integration such as the archive bucket never shows up as a public outage. The body never carries settings, versions, pods, hosts or check details (`TestPublicSummaryCarriesNoDetail`).

### Building a status page

The endpoint is designed so a separate status site can poll every band:

- Poll `https://gateway.example.com/v1/status`, `https://api-stag.example.com/v1/status` and so on, at most every 30 s; a faster poll gets the cached snapshot. Treat a network error or a non-`200` as `major_outage` for that band. For example, if the gateway or core is down, nothing answers.
- Read from a server or an edge worker where you can. A browser read from another origin depends on the gateway's CORS: with `GATEWAY_CORS_STRICT` on, add the status site's origin to `CORS_ALLOWED_ORIGINS`. Core cannot set CORS headers itself, because the gateway strips upstream CORS headers.
- The summary says nothing about one customer's requests. It is the deployment's own judgement of its components.

When auth is down, the console cannot load (every signed-in request needs auth), but `/v1/status` still answers and reports `auth` as `major_outage`.

## Adding or changing a feature

1. Add a `definition` to `definitions` in `services/core/internal/domain/platformstatus/features.go`, in its group's section. Read settings through the `evalCtx` helpers (`flag`, `value`, `set`, `require`, `want`, `unsafe`, `probe`, `pair`) using **runtime names** (`TOKAMAK_<SVC>_…`). Return `No` early when the feature is off, so its required settings do not show as failures.
2. `TestEverySettingIsInTheCatalog` fails if a quoted setting name is not in `contract/configenv/catalog.json`. A typo would otherwise read as "unset" and report a false outage.
3. Add a scenario to `status_test.go` for the misconfiguration the rule exists to catch.
4. A feature joins the public summary only when it is on the request path. Edit `publicComponents` in `evaluate.go`.

New live probes belong in the collector, with a 2 s bound. Name them in `domain/platformstatus/status.go`.

## Limits

- Coverage is observed pods only. A replica that never reported is invisible, as on the Environment view.
- Billing's settings are visible only when core holds `TOKAMAK_BILLING_SERVICE_TOKEN`, because that token is how core collects billing's report. Without it the billing card says "answers its probe but has sent no report".
- Background jobs have no registry, so the page cannot say whether a particular job loop is running. It reports the switches that start them.
- S3 buckets, SMTP servers and Redis are checked as configuration only. Nothing connects to them.
