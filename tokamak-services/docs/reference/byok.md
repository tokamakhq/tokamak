# Bring your own key (BYOK)

An organization can route inference through its **own** Anthropic or OpenAI account. Tokamak still
meters every request, but **does not charge the wallet** for a request the org's key served. The
request is priced at an **internal price the org owner manages**. That price drives analytics,
Insights, budgets and chargeback. If the org key fails, the request falls back to Tokamak capacity
once and is charged at list price, unless the org chose *Your key only*.

Guides: `tokamak-docs/content/docs/getting-started/bring-your-own-key/` (organization owners) and `tokamak-docs/content/docs/admin/bring-your-own-key.mdx` (platform operators).

## Model

| Table (core) | Purpose |
|---|---|
| `org_provider_credentials` | One row per key. The secret is AES-256-GCM encrypted with the Claude Pool cipher (HKDF per key id), with AAD `org_credential:org:{org}:cred:{public_id}`, so a ciphertext cannot be moved to another org or row. It is write-only: only `secret_hint` (e.g. `sk-ant-…4f2a`) is ever returned. `status` is `active`, `disabled` or `invalid`. |
| `org_credential_models` | The **alias template** result per key: a Tokamak catalog id (`anthropic/claude-sonnet-5`) → the upstream id the provider expects (`claude-sonnet-5`), plus `enabled` and the verified `access`. |
| `org_credential_events` | Per-key event feed (created, tested, rotated, disabled, auto-disabled, models updated). |
| `org_model_prices` | Owner-managed internal price per catalog id. Append-only versions; the latest row with `superseded_at IS NULL` wins. `source` is `discount` (an exact per-line discount stored as lines) or `custom`. No row means Tokamak's list price; a model with no list price is then metered at $0 through a key until the owner sets `custom` rates (a discount needs a list price). |
| `org_byok_settings` | `precedence` (`org_first` default, `org_only`, `platform_first`), `fee_bps` (0; see Known limits), `allow_fallback` (platform switch) and `allowed_kinds`. |
| `response_routes` | Migration `000120` adds `org_credential_id` (FK `fk_response_routes_org_credential`, `ON DELETE CASCADE`) and makes `provider_id` nullable; `ck_response_routes_one_owner` requires exactly one of the two. Both constraints are added `NOT VALID` so the file's ACCESS EXCLUSIVE lock never covers a scan, and `000122` validates them in its own transaction. A Responses object an org key minted is routed by its key. |
| `usage_limit_policies` | Migration `000121` adds `exclude_org_key boolean NOT NULL DEFAULT false`: a policy that leaves key-served requests out. |
| `token_usage` | New columns `org_credential_id` and `list_cost_usd`. New `cost_basis` value `byok_internal`. `credential_source` is `org_key` for a key-served row and `org_key_fallback` for a platform-served row after the org key failed. |

**Feature flag:** `byok` (organization feature, default off). A platform admin enables it per org.
Every customer route except delete answers `403 {"code":"byok_disabled"}` while it is off; `GET /v1/me/org-provider-models` answers `200` with `byok_enabled: false`, and `/v1/models` lists no key-served models.

**Permissions:**
- `org.providers.manage` (auth `000031`, granted to owner and admin) gates keys, mappings, routing
  and templates.
- `org.models.manage` gates internal prices.
- Both are management-class only, so an inference API key (`sk_live_…`) can never read or change
  provider keys.

## Templates

Templates are versioned JSON embedded in core (`internal/domain/orgcredential/templates/*.json`).
Each one names the official endpoint, the dialects the kind speaks (Anthropic `messages`, `count_tokens`; OpenAI `chat`, `responses`) and
`models[]`: `{catalog_id, upstream, recommended, claude_tier?, codex_default?}`. The verification probe is per kind in `infra/orgcredential/prober.go`, not in the template: Anthropic `POST /messages/count_tokens`, OpenAI `GET /models/{id}`.

**Rules:**
- Only catalog ids that exist are mapped. A key's detail lists template entries the key does not map
  yet as `new_template_models`, so a template update can be adopted with one `PUT …/models`.
- A custom mapping (a catalog id of the key's kind → any upstream id without whitespace or control
  characters) is sent in the create body or `PUT …/models`, like a template row. Only a row whose upstream id matches the discovered template row carries its verdict; any other is stored `unknown` until the daily reverify or a request's 404 decides it.
- Dated and undated ids are both listed where the catalog has both.
- Ids keep their `anthropic/` / `openai/` prefix, so Claude Code discovery, the messages prefix retry,
  `prefer_native_api`, access policies and router tiers keep working.

**Discovery** (`POST …/discover`):
1. Call the provider's `GET /models` with the pasted key (probe latency, account label).
2. Intersect the result with the template.
3. Mark each model `verified` (listed and a side-effect-free check passed), `denied` (the provider
   answered 403 for it), `unlisted` (not in this key's listing) or `unknown`.

Nothing is written to usage.

**Lookup failures.** A failed feature, key or settings read is returned as an error, never cached as
"BYOK off", and the request path serves the request on Tokamak. The exception is an organization with
BYOK on and keys that must not fall back — `org_only`, the platform switch off, or a pinned key: its
failed lookup answers `503 byok_key_unavailable`, because serving it on Tokamak would be the charged
fallback those settings forbid. Which organizations those are is read from the database
(`StrictOrganizations`) when core starts, every minute after that, and at once after a key or settings
write on the same server; a failed re-read keeps the last set, and each successful lookup adds to it.
A write that makes the organization strict (switching to `org_only`, turning the fallback off,
pinning or adding a pinned key) also adds it to the set before the write returns, so a re-read already
running, which may have read the database first, cannot leave it out; a re-read asked for while
another runs is run again once that one ends, never dropped.
The one window left is a change to strict made through another server, which this one picks up within
a minute. A stored Responses follow-up whose lookup fails answers a retryable `503`, never `404`.

**Endpoint override (dev only):** `TOKAMAK_BYOK_ENDPOINT_OVERRIDES=anthropic=http://byokstub:9877/v1,openai=http://byokstub:9877/v1`
is honoured only when `TOKAMAK_BYOK_ALLOW_ENDPOINT_OVERRIDE=true`. Production always uses the
template's HTTPS endpoint, so a customer key is never sent to an internal address.

## Request path

`/v1/chat/completions`, `/v1/messages`, `/v1/messages/count_tokens` and `/v1/responses` (create) ask
the org route **after** `tokamak/auto` and alias resolution, and **before** platform provider
selection.

1. **Look up a route.** The org has `byok` on, precedence is not `platform_first` (or the model has
   no platform route), and an active key has an enabled mapping for the catalog id whose kind speaks
   the dialect. Keys are ordered by `sort_order`, then id. An organization with BYOK off or no
   stored key is remembered as such for 15 seconds per server (`hasKeys`); a key write clears it on
   the server that made it, so a first key added through another server, or the `byok` feature
   switched on, starts serving here within 15 seconds.
2. **Forward** to the template endpoint with the org secret and the mapped upstream id, through the
   normal passthrough (body unchanged except `model`).
3. **Admission** goes through the credit gate with `ChargeExempt`:
   - no billing attempt, no hold, no wallet debit;
   - the usage-limit reservation is still taken at the **internal-price** quote.
   An org with an empty wallet can therefore use its own key.
4. **Usage row:**
   - `credential_source='org_key'`, `org_credential_id`
   - `estimated_cost_usd` = internal price
   - `list_cost_usd` = Tokamak list value
   - `provider_cost_usd = 0`
   - `cost_basis='byok_internal'`
   - `pricing_version` = `org-v1-<sha>` or `list-v1-<sha>`
   Budgets finalize at the internal price. An auto-routed key-served row records no
   `model_route.baseline_cost_usd`: its cost is the internal price, so a catalog-priced baseline
   would report the organization's discount as a routing saving. The routing report leaves it out
   of both sides of the savings.
5. **Failure handling:**
   - **401**: the key becomes `invalid` (auto-disabled, event recorded).
   - **403**: recorded as the key's last error. The model mapping becomes `denied` only after
     three 403s for it within ten minutes on one server, because a single 403 can be about one
     request (a beta header or tool the account lacks).
   - **404** with the provider's model-not-found error (`not_found_error` / `model_not_found`): the
     mapping becomes `unlisted` and is switched off at once, because the upstream id does not exist for
     this account (a retired snapshot or a mistyped custom mapping). The key keeps serving.
   - **429**: parks the key's account bucket (`inference_capacity_*`). It never disables the key.
   - **5xx / transport:** no state change.
   - **Undecryptable secret** (usually this server's encryption-key configuration): the key is
     skipped on this server and `decrypt_failed` is recorded. It is never disabled in the shared
     database, so one misconfigured replica cannot switch keys off fleet-wide.
6. **Fallback.** `byokroute.Lookup` decides once per request whether it may fall back:
   `Route.MayFallBack` = the org allows it, the model has a platform route, and no key of the
   kind is pinned, whatever that key's status. An unreadable pin fails closed. A rejection happens **before anything is written
   to the client**, so it can be abandoned there:
   - May fall back: every 401/403/404/429/5xx and every transport failure is abandoned. The platform
     path runs with a **fresh full-price admission**, and the row is tagged `org_key_fallback`.
     A request whose client already went away is never re-admitted.
   - May not (`org_only`, a pinned key, the platform switch off, or no platform route): only a 401
     is abandoned, and it answers `503 byok_key_unavailable` (`error.type` on Chat Completions and Messages; `error.code`, with `type` `server_error`, on Responses), because relaying
     it would read as the client's own Tokamak key being rejected. A 403, 404, 429 or 5xx is relayed as
     the provider sent it, `Retry-After` included, except that a 5xx `Retry-After` longer than
     60 s is relayed as 60: Codex 0.158+ sleeps until that deadline at both of its retry layers
     before re-sending a turn (`capRelayedRetryAfter`, every passthrough route). A 429 keeps the
     provider's value; Codex never waits on one.
   - When no key can serve at lookup (every key mapping the model is disabled, invalid or unreadable
     on this server) and fallback is forbidden (`org_only`, the platform switch off, or a pinned key
     of the kind, whatever its status), `Route` returns `ErrNoServableKey` and the request answers the
     same 503. So does a model that has no Tokamak route at all (served only by the org's keys),
     instead of a 404. Under `org_first`, a model Tokamak can serve is served there as an ordinary
     request.
   - Scope: only **enabled** mappings hold a model. A mapping that is off, whether the owner left it
     unchecked, discovery found it `denied`, or repeated 403s denied it, is not served by the org's
     keys, so it is Tokamak's under every precedence. To keep a model off Tokamak entirely, use an
     access policy.

   On Messages, a Claude model not yet discovered is refreshed (`RefreshNativeModels`, at most once a
   minute) **before** the lookup, so `PlatformRoutable` reflects the route the refresh finds.
7. **Budgets.** `creditgate` marks the reservation `OrgKey`, and the policy match skips policies
   with `exclude_org_key`. A breach is the usual `429 usage_limit_exceeded` on every dialect.
8. **Responses follow-ups.** A Responses object created through an org key lives in the org's
   upstream account. Its `response_routes` row names the key, so `GET`/`DELETE /v1/responses/:id`,
   `/cancel` and `/input_items` are forwarded with that key's secret (`RouteForResponse`). A disabled,
   invalid or unreadable key, or BYOK switched off, answers the `503`; a failed lookup answers a retryable `503` with code `service_unavailable`;
   a deleted key is hidden from every read, so the id answers
   `404`. A create with `previous_response_id` puts the minting key first among the candidates
   (`byokroute.PreferCredential`).

## Background upkeep

`jobs.BYOKMaintenanceJob` (`byok-maintenance`, on the core job runner):

- **Rekey, hourly**, 200 keys per batch, until no key is left under a previous encryption key id.
  An undecryptable key is logged and left alone.
- **Reverify, daily**, first run 24 hours after start, paging by key id. For each active key it lists
  the account's models (a 401 auto-disables the key, as on the request path) and re-checks each
  enabled mapping for free: `denied`/`unlisted` switch the mapping off, `verified` sets `verified_at`.

Every change records a key event.

## API

All paths are under the gateway. Every successful body is wrapped as `{"data": …}` (the shapes below are the
`data`); errors are `{"code", "error"}` with codes `byok_disabled` (403), `byok_kind_not_allowed` (403),
`not_found` (404), `invalid_request` (400), `key_rejected` (422) and `byok_encryption_unconfigured` (503).
Money is a decimal string. `per_m` prices are USD per 1M tokens.

### Keys (`org.providers.manage`)

```
GET    /v1/admin/active-org/provider-credentials
  → { settings: Settings, credentials: [Credential], kpis: Kpis }
POST   /v1/admin/active-org/provider-credentials/discover   { kind, api_key }
  → { probe: {ok, latency_ms, reason, account_label, models_listed}, template_version,
      models: [ProposedModel], client_defaults: {opus?, sonnet?, haiku?, one_m_alias?, codex?} }
POST   /v1/admin/active-org/provider-credentials
  { kind, alias, api_key, pinned?, sort_order?, models?: [{model_public_id, upstream_model_id, enabled}] }
  → 201 CredentialDetail          (models omitted ⇒ the template's recommended, verified set)
GET    /v1/admin/active-org/provider-credentials/:credId            → CredentialDetail
PATCH  /v1/admin/active-org/provider-credentials/:credId            { alias?, status?: active|disabled, pinned?, sort_order? }
POST   /v1/admin/active-org/provider-credentials/:credId/rotate     { api_key } → CredentialDetail (an invalid key is re-enabled; a disabled one stays disabled)
POST   /v1/admin/active-org/provider-credentials/:credId/test       → { ok, latency_ms, reason, models_listed }
PUT    /v1/admin/active-org/provider-credentials/:credId/models     { models: [{model_public_id, upstream_model_id, enabled}] }
DELETE /v1/admin/active-org/provider-credentials/:credId            → 204 (works with the flag off; erases the secret)
GET    /v1/admin/active-org/provider-credentials/settings           → Settings
PUT    /v1/admin/active-org/provider-credentials/settings           { precedence }
GET    /v1/admin/active-org/byok-templates                          → { templates: [Template] }
```

```
Settings   = { byok_enabled, precedence, fee_bps, allow_fallback, allowed_kinds: [] }
Credential = { id, kind, alias, secret_hint, status, invalid_reason, last_error_code, last_error_at,
               last_used_at, pinned, sort_order, template_version, account_label,
               models_enabled, models_total, requests_7d, created_by_email, created_at }
CredentialDetail = Credential + { models: [CredentialModel], events: [Event],
                   new_template_models: [{model_public_id, upstream_model_id, recommended}],
                   rotated_at, key_fingerprint }
CredentialModel  = { model_public_id, upstream_model_id, enabled, access, access_detail, verified_at,
                     requests_7d, list_price: Price|null }
ProposedModel    = { model_public_id, upstream_model_id, access, access_detail, recommended,
                     claude_tier?, list_price: Price|null }
Event = { at, kind, detail, actor_email }
Price = { input_per_m, output_per_m, cache_write_per_m, cache_read_per_m }
Kpis  = { window_days, requests_total, requests_via_keys, internal_cost_usd, list_value_usd,
          charged_usd, fallback_requests, fallback_charged_usd }
```

### Internal prices (`org.models.manage`)

```
GET    /v1/admin/active-org/model-prices
  → { models: [{ model_public_id, served_by: [{credential_id, alias, kind}], list: Price|null,
                 price: Price|null, source: list|discount|custom, discount_bps, version,
                 effective_from, updated_by_email }],
      kpis: { models, custom, discounted, internal_cost_usd, list_value_usd } }
GET    /v1/admin/active-org/model-prices/preview?model=&source=&discount_bps=&input_per_m=…
  → { requests_7d, list_value_usd, at_price_usd, price: Price }
PUT    /v1/admin/active-org/model-prices   { model_public_id, source: discount|custom, discount_bps?,
                                             input_per_m?, output_per_m?, cache_write_per_m?, cache_read_per_m? }
DELETE /v1/admin/active-org/model-prices?model=<id>                  → back to list price
POST   /v1/admin/active-org/model-prices/bulk-discount { kind?, discount_bps } → { updated }   (models with no list price are skipped)
```

### Usage split (`org.billing.view`: owner, admin and billing admin; management-class)

```
GET /v1/admin/active-org/byok/usage?days=7
  → { window: {from, to, days},
      totals: { usage_cost_usd, tokamak_usd, via_keys_cost_usd, via_keys_list_value_usd, charged_usd,
                requests_total, requests_via_keys, fallback_requests, fallback_usd },
      by_source: [{ source: tokamak|org_key|org_key_fallback, credential_id?, alias?, requests,
                    usage_cost_usd, charged_usd }],
      daily: [{ date, tokamak_usd, org_key_usd, fallback_usd }],
      top_models: [{ model, served_by: org_key|tokamak|mixed, requests, list_value_usd, usage_cost_usd, charged_usd }],
      by_member: [{ user_id, email, requests, via_key_requests, usage_cost_usd }] }
```

### Budget split (`org.usage_limits.manage`, management-class)

```
GET /v1/admin/active-org/byok/budget-usage
  → { budgets: [{ policy_id, window_start, window_end, used_cost_usd, org_key_cost_usd, tokamak_cost_usd }] }
```

One entry per current shared window of a budget that counts key traffic; the key share is capped at
`used_cost_usd`.

### Members

```
GET /v1/me/org-provider-models   (any member of the active org)
  → { byok_enabled, precedence, models: [{ model_public_id, alias, kind, status, price: Price|null, claude_tier?, codex_default?, falls_back }] }
```

`falls_back` is true only when a request would actually be served on Tokamak after the key failed:
the model has an active platform route, fallback is allowed, precedence is not `org_only` and no key
of the kind is pinned.

### Platform console (`admin.workspace.manage`)

```
GET /v1/admin/byok/organizations
  → { organizations: [{ id, name, byok_enabled, keys, invalid_keys, requests_7d, internal_value_usd,
                        fee_bps, fallback_usd }],
      kpis: { orgs_enabled, orgs_total, requests_7d, fallback_usd, fee_revenue_usd: "0.00" } }
GET /v1/admin/organizations/:id/byok        → { settings: Settings, credentials: [Credential] }   (metadata only)
PUT /v1/admin/organizations/:id/byok        { fee_bps?: 0, allow_fallback?, allowed_kinds? } → { settings }   (allowed_kinds must name at least one kind)
DELETE /v1/admin/organizations/:id/byok/credentials/:credId   → 204 (erases the secret; works with the flag off)
```

The `byok` flag itself is set through the existing `PATCH /v1/admin/organizations/:id/features`.

## Local testing

`compose.byok-dev.yml` adds `byokstub` (`tests/cmd/byokstub`), a fake Anthropic + OpenAI upstream,
and sets the two override variables above. See `tests/e2e/byok/README.md` for its keys:

- `-test-good` keys succeed; `-test-revoked` answers 401, `-test-ratelimited` 429, `-test-5xx` 500.
- `claude-fable-5` answers 403 for organization keys; a model starting `retired-` answers 404
  model-not-found.
- Responses created with `store` on are kept per key, so `GET`/`DELETE /responses/{id}` work.

Two walks run against it:

- `make -C tokamak-services test-e2e-byok` (`walk.sh`) walks the API: add a key → serve → stored
  Responses follow-ups → custom mapping and a 404 → budgets with and without key traffic → price →
  auto-disable → fallback → `org_only` 503. It runs in a fresh organization unless `ORG_ID` is set.
- `tests/e2e/byok/ui-walk.mjs` walks the same path through the customer app and the console and
  captures the customer-guide screenshots.

## Known limits

- **Platform fee.** `org_byok_settings.fee_bps` exists, but nothing charges a fee on key-served
  requests (the plan defers it), so the console shows it read-only and the API accepts only `0`. The
  billing page's fee row always reads 0%.
- **ZDR attestation.** Not built: Tokamak has no zero-data-retention concept to attest against.
- **Providers.** Anthropic and OpenAI only.
