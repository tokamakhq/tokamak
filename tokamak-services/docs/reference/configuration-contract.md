# Configuration contract

The runtime convention is `TOKAMAK_<SERVICE>_<SETTING>`, with one shared
`TOKAMAK_ENVIRONMENT=dev|stag|prod` identity. For example,
`TOKAMAK_GATEWAY_HTTP_PORT` produces a `STAG_GATEWAY_HTTP_PORT` diagnostic in
staging. `DEV_`, `STAG_` and `PROD_` prefixes are diagnostic labels, not runtime
inputs. This keeps one application contract across environments.

The [generated catalog](generated-environment.md) lists canonical names,
transitional reader aliases, types, defaults and conditional requirements.
[Policy](../../config/policy.json) records reviewed exceptions.
The generator reads Go configuration readers and explicitly listed SDK inputs;
it is a source inventory, not proof that every optional feature is enabled.
Literal defaults are extracted; computed defaults remain identified as
service-owned. Credentials never have generated defaults.

## What the contract provides

| Area | Result |
|---|---|
| Startup | Each binary resolves its own names before constructing services. Conflicting aliases, misplaced credentials, unknown service-prefixed names, malformed typed values and missing required inputs fail with name-only diagnostics. |
| Local Compose | Explicit service variables replace shared-file injection. Frontend and PostgreSQL containers also stop inheriting backend credentials. Canonical port overrides reach healthchecks, bindings and peer URLs. |
| Obsolete configuration | Retired settings no longer appear in core's config or admin registry. The exact retirement list is [tracked separately](../../config/retired-keys.json). Active `REMOTE_LLM_ENABLED`, `REMOTE_LLM_PROVIDER_URL` and `REMOTE_API_KEY` remain. |
| Admin settings | `GET /v1/admin/config` lists the core settings the catalog makes visible (`domain/adminconfig`): sensitive, retired and security/financial keys are never returned, and boot-structural and observability keys are read-only. Editable writes are validated and audited. Hot keys apply on next use without a restart: image defaults, model sync, OAuth frontend URL, `INFERENCE_TRAFFIC_POLICY`, `INFERENCE_COOLDOWN_MAX`, `STREAM_KEEPALIVE_INTERVAL`, `STREAM_IDLE_TIMEOUT`, `STREAM_EARLY_COMMIT_AFTER` and the gateway rate-limit knobs. Other editable keys apply at the next core boot. Credentials and security/financial policy are deployment-owned. Unknown rows are never returned by the settings API. |
| Stored overrides | Startup deletes only reviewed retired keys and known deployment credentials, in an idempotent transaction with 5-second lock and 30-second statement limits. No credential values are copied into an ordinary audit table. Unknown keys are hidden but retained for review. |
| Encryption | Current/previous decryption supports existing legacy provider records and migrated Claude Pool records. An offline provider rekey command supports dry-run verification, atomic apply and keyring rollback. No key or stored ciphertext is changed automatically. |

The override retirement uses a typed repository operation rather than a numbered
schema migration: it changes only rows in an existing table. This also avoids
reserving a number across concurrent migration PRs. Its successful execution is
required before claiming stored credential copies have been removed. A failed
startup sync is logged and retried on the next startup; API filtering applies
even if cleanup has not yet succeeded. Backups may still contain historical
values and remain subject to the normal retention/access policy.

The old `contract/configloader` package is frozen for compatibility, with no
binary consumer found. It is not an alternative source of defaults. Removing
that exported package requires checking external tooling first.

## Auth browser-session policy

`TOKAMAK_AUTH_REFRESH_COOKIE_SECURE` is a catalog-managed boolean, default `true`.
`TOKAMAK_AUTH_BROWSER_ORIGINS` is an exact origin CSV allowlist validated before
startup. Both are deployment policy, not admin hot settings or request-derived
values. Production deployments supply their customer/admin HTTPS origins;
local Compose supplies explicit loopback frontend origins and keeps Secure true.
A local HTTP opt-out requires explicitly setting Secure false and a nonempty
allowlist containing only HTTP localhost/loopback origins; production forbids it.
Custom frontend origins must be configured with the release, without trailing
slashes or callback paths. Empty origins fail closed for browser cookie use.
See [session security](session-security.md) for credential precedence, Origin,
cache, expiry and POST-only logout behavior. No live configuration or session
mutation is implied by the repository profile changes.

## Validation

```bash
python3 scripts/configuration/catalog.py --check --base-ref origin/main
python3 -m unittest discover -s scripts/configuration -p 'test_*.py'
python3 scripts/configuration/check_compose.py --validator <path to a built contract/cmd/configcheck>
```

`catalog.py` regenerates the catalog and the example env files from the Go readers; CI fails on drift.
Rotating encryption keys is covered by the offline `provider-rekey` command in `services/core/cmd/provider-rekey`.
