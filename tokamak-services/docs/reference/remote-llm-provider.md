# The remote LLM provider

How self-hosted inference reaches Tokamak as an ordinary provider, and how to run
the stack locally against one.

Our self-hosted vLLM deployments speak **only** the OpenAI wire shape, but Tokamak
serves both `/v1/chat/completions` and `/v1/messages` (`tokamak launch` points
Claude Code's `ANTHROPIC_BASE_URL` at Tokamak, and Claude Code only speaks
Anthropic). So vLLM is fronted by a relay that mounts both shapes over one
OpenAI-only upstream. The relay is a separate project, not part of this repository; this page is the
Tokamak side of that contract.

## How Tokamak sees it: just a provider

There is **no relay-specific code in core.** The relay is registered as an
ordinary provider and flows through the normal
**provider → provider model → model catalog** chain:

```
tokamak launch / API client
        │  (OpenAI or Anthropic shape)
        ▼
tokamak-gateway ──delegation JWT──> tokamak-core
        │
        │  provider_models.model_public_id = "tokamak-1-preview"
        │  provider.base_url               = REMOTE_LLM_PROVIDER_URL
        ▼
relay  ── OpenAI-compatible upstream ──> vLLM /v1  (OpenAI only)
```

- **Provider** — created on startup by `config.BuildProviderEntryFromEnv` from
  `REMOTE_LLM_ENABLED` / `REMOTE_LLM_PROVIDER_URL` / `REMOTE_API_KEY`, as
  `"Remote LLM Provider"` (`kind=custom`). Its API key is stored in the auth
  service, not in core's row.
- **Provider models** — discovered from the provider's `GET /v1/models` by the
  model-sync cron (`MODEL_SYNC_ENABLED`, default `true`). This is what makes
  sync load-bearing: `provider_models` *is* the catalogue that `/v1/models` and
  every inference endpoint resolve against.
- **Model catalogs** — upserted alongside each provider model.

That is legacy sync, the default. With `TOKAMAK_CORE_CATALOG_SYNC_MODE=inbox`
 the cron records the relay's models in the Discovery inbox: a model the
relay lists that has no model in the catalog yet is not served until an admin
creates it (or maps the row to an existing one), activates the offering with a
sell price and takes the model live. Inbox sync never publishes, activates or
prices anything. When a discovered model's normalized key exactly matches an
existing model's public id and the provider has no offering of that key, it
creates an **inactive**, unpriced offering, for an admin to activate.
Separately, a price the relay reports for a mapped offering is appended as a
synced cost version. See
[sync modes](models.md#sync-modes).

All three are editable in the admin UI under **Model Management**:
Overview → Providers → Provider Models → Model Catalogs.

### Model ids are not rewritten

`NormalizeModelKey` used to prefix an unrecognized bare model id with
`unknown/`, so a catalogue synced from the self-hosted relay advertised
`unknown/tokamak-1-preview` while callers could only ask for
`tokamak-1-preview` — a guaranteed 404. Bare ids whose vendor cannot be inferred
are now left alone. Ids that already carry an owner (`minimaxai/minimax-m3`) and
recognized families (`claude-*`, `gpt-*`, `gemini-*`) are unchanged.

### Pricing vs routing

Migration `000055` seeds an **inactive** `Tokamak (in-house)` provider carrying
an active `provider_models` row for `tokamak-1-preview`, purely so
`pricing.DBSource` has an admin-editable rate. It has no `base_url`.

Selection now filters candidates by *provider* activity before ranking
(`filterServableProviderModels`); without that, `selectBestProvider` picked the
pricing stub — it is the only candidate with a price — and inference failed with
`provider has no endpoints configured`. Routing uses the live provider; pricing
still reads the stub's rate. Verified: 2015 prompt + 45 completion tokens billed
`$0.000560` = 2015 × $0.25/1M + 45 × $1.25/1M.

## Byte-for-byte forwarding

Core does not rewrite a request on its way to any provider — no model-id swap
folded into a struct, no inline-system folding, no Anthropic-only field
stripping, no computer-use tool rewriting, no server-tool interception, no
context-window pre-check. There is no per-provider flag for this any more
(`Provider.IsPassthrough()` and its `metadata` key are gone): every provider —
the remote LLM provider included — is forwarded to byte-for-byte,
unconditionally, on `/v1/messages`, `/v1/chat/completions` and `/v1/responses`.

- The **exact request bytes** go upstream, with exactly two edits: the `model`
  value is replaced by the provider's own model id, and a streaming Chat
  Completions body gets `stream_options.include_usage` set. Everything else —
  including fields Tokamak's own request types do not even model — survives
  intact.
- The **exact response bytes** come back, streamed, with the upstream's status
  code and headers mirrored. An upstream 429 arrives as that 429, body
  included, and nothing retries the request against a different provider.
- The caller's own credential (`Authorization`, `X-API-Key`, `Cookie`) is
  stripped and replaced with the provider's; hop-by-hop headers are dropped.
  Everything else — `anthropic-version`, `anthropic-beta`, custom headers — is
  forwarded as sent. Which headers are kept on purpose, and why, is in
  [models.md](./models.md).
- **Token usage is still recorded**, read-only, by tee'ing the response past a
  scanner as it streams. Both wire shapes are understood, including Anthropic's
  split of `input_tokens` (message_start) and `output_tokens` (message_delta).

Honoured on `/v1/messages`, `/v1/chat/completions` and `/v1/responses`.

### What is still recorded

Forwarding byte-for-byte does not mean unmetered. Usage-limit reservations
(spend caps) are taken and discharged the same as for any other producer, and
request archives capture the forwarded request bytes and a bounded slice of
the provider's response for chat, messages and responses alike, when archival
is enabled. Rows land with `source = "proxy"` — the route's own billing
classification, not a bare `"passthrough"` tag, now that this is the only path
every request takes.

### Who can point a provider somewhere

The forward target is the provider's `base_url` / `endpoints` with no
allow-list, so it is worth being explicit about who can set it: only a
**platform admin**. `POST /v1/admin/providers` and
`PATCH /v1/admin/providers/:providerPublicId` are the only routes that write
it, both on the `RequireAdmin`-gated admin group, and the gateway additionally
requires `admin.models.manage` at **platform** scope. There is no self-service
or org-scoped provider-registration path.

### When it does not engage

Forwarding fails **closed**. If the raw body was not captured — no
`CaptureRawBody` on the route, or a body past `MaxRawBodyBytes` (32 MiB) — core
logs a warning and refuses the request rather than forwarding a body it does
not have. There is no other path left to fall back to.

## The `exposed_models` tables are intentionally dormant

`exposed_models` and `exposed_model_targets` still exist in the schema, but **no Go code
reads them** — routing resolves through `provider_models`. They are left in place
rather than dropped because dropping rows is not reversible and the tables cost
nothing dormant. Any doc comment that still describes "exposed_models as the
curation layer" is describing history, not current behaviour.

The `ExposedModelTarget*` Go types are gone; what remains is a migration dropping
the two tables.

## Running the stack locally against a remote provider

```bash
make tokamak-setup       # writes tokamak-services/.env from config/env.dev.example
```

The remote provider is **opt-in**: nothing routes through one until you set, in
`tokamak-services/.env` (not in the committed template):

```ini
REMOTE_LLM_PROVIDER_URL=<the provider's OpenAI-compatible /v1 base URL>
REMOTE_API_KEY=<the bearer that provider expects>
```

A relay attached to this stack's `tokamak_default` Compose network has an
in-network URL.

```bash
make tokamak-up-dev                      # api-db, redis, auth, core; seeds the prerequisites in between
COMPOSE_PROFILES=infra,api make tokamak-up   # then the rest of the API profile (gateway, billing)
make tokamak-health
```

`REMOTE_LLM_PROVIDER_URL` is empty in `config/env.dev.example` on purpose, and
must stay that way: a non-empty value makes core bootstrap a provider at
startup, and a keyed provider on a virgin database cannot be bootstrapped (see
below) — so any environment that boots from the template on a fresh volume,
CI included, would fail to start.

`tokamak-up-dev` exists because a **brand-new database cannot boot the provider
bootstrap**, and the ordering is not obvious:

1. Core stores the provider API key in auth, which needs a service token with
   audience `tokamak-auth` and scope `provider:write`. Without it core exits:
   `FTL install data … 403 {"error":"service token scope denied"}`.
2. The key is stored against organization `model.SystemOrgID` (= 1), and
   `provider_api_keys.organization_id` has an FK to `organizations(id)`. A fresh
   database has zero organizations → `500 failed to store provider API key`.
3. Production mints service tokens through an admin endpoint that requires a
   logged-in platform admin — which you cannot have until the stack is up.

So `tokamak-up-dev` starts infra, runs
`tokamak-services/scripts/seed-dev-service-token.sh`, then starts the rest. That
script is idempotent and **dev-only**; it seeds the system organization, the dev
service token, and (on a re-run after your first login) mirrors the dev account
into core plus an owner membership.

### Getting a bearer for `/v1/*`

Everything goes through the **gateway on 8080** — core (8090) and auth (8092)
are `expose:`-only and have no host binding.

```bash
# 1. Preview login (needs PREVIEW_AUTH_MODE=local; the code default "oauth" 404s it)
TOKEN=$(curl -sX POST http://localhost:8080/api/auth/preview-login \
  -H 'Content-Type: application/json' -d '{}' | jq -r .access_token)

# 2. First login created the account in auth only — mirror it into core
make tokamak-dev-service-token

# 3. Mint an API key ( /v1/* wants an API key, not the session bearer )
KEY=$(curl -sX POST http://localhost:8080/api/auth/api-keys \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"local"}' | jq -r .key)

curl -s http://localhost:8080/v1/models -H "X-API-Key: $KEY"
```

### Local gotchas

- **Host port conflicts.** If another stack owns 5432/6379/8080/3001, remap the
  published ports in `.env` — but pin the *in-network* DSNs to the container-side
  port (`TOKAMAK_CORE_DB_DSN=…@api-db:5432/…`), or every service tries the new
  host port and fails to connect.
- **`TOKAMAK_DELEGATION_JWKS_URL` must track `GATEWAY_HTTP_PORT`.** The gateway
  signs core's delegation tokens with an ephemeral key and publishes it at that
  URL. If core cannot fetch it, every `/v1/*` call returns a bare `401` with an
  empty body and core logs `delegation: unknown signing key`.
- **`JWT_SIGNING_SECRET` must be set** or auth's token service never starts and
  `preview-login` 404s with `auth route not found`.
- **Migration tests need a DSN.** `migrationtest.SkipIfNoDSN` skips every
  migration test unless `TOKAMAK_TEST_DATABASE_URL` is set. Point it at a
  disposable Postgres (the stack uses `postgres:18`), and run
  DB-touching packages with `-p 1` — they share the `llm_api` schema and will
  trip over each other in parallel.

## Verifying it end to end

```bash
# catalogue, OpenAI shape, Anthropic shape
curl -s localhost:8080/v1/models -H "X-API-Key: $KEY"
curl -s localhost:8080/v1/chat/completions -H "X-API-Key: $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"tokamak-1-preview","messages":[{"role":"user","content":"hi"}],"max_tokens":600}'
curl -s localhost:8080/v1/messages -H "X-API-Key: $KEY" \
  -H 'Content-Type: application/json' -H 'anthropic-version: 2023-06-01' \
  -d '{"model":"tokamak-1-preview","max_tokens":600,"messages":[{"role":"user","content":"hi"}]}'
```

`tokamak-1-preview` is a reasoning model: give it a real `max_tokens` (600+) or
the whole budget goes to `thinking` and `content` comes back empty with
`finish_reason: length`.

## Related

- Provider/catalog chain and passthrough internals: [models.md](./models.md)
- Compose topology and profiles: [infra.md](./infra.md)
- `REMOTE_LLM_*` and the rest: [env.md](./env.md)
