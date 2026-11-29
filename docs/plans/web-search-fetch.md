# Web search and web fetch endpoints

> **Status: delivered in one PR (2026-11-16), branch `feat/web-search-fetch`.**
> The current behaviour is documented in
> [web-search.md](../../tokamak-services/docs/reference/web-search.md) (backend) and
> [web-search.mdx](../../tokamak-docs/content/docs/developers/api-reference/web-search.mdx)
> (customers). Section 12 lists where the delivery differs from this proposal;
> the rest is kept as the design record.

Tokamak gains two endpoints, `POST /v1/web_search` and `POST /v1/web_fetch`,
served by third-party search providers (first: DeepSeek, Exa, Serper).
Providers, their search mode, their prices and the defaults are all managed in
the admin console. Nothing is configured through environment files.

## 1. Background

- Until 2026-09-03 core intercepted Anthropic's `web_search` / `web_fetch`
  server tools on `/v1/messages` and ran them against Serper, Exa, Tavily or
  SearXNG. The [faithful-router plan](./faithful-router.md) removed that
  (`37c7fd06`), because Tokamak must not rewrite the requests it routes.
- That rule stays. This plan does **not** bring interception back. Model
  requests are still forwarded untouched; Anthropic's server tools still
  travel to the provider as declared.
- What is new is a standalone API a client calls on purpose, the same way it
  calls `/v1/images/generations` or `/v1/audio/speech`.

## 2. Decisions already taken

| # | Decision | Why |
|---|---|---|
| W1 | Paths are `/v1/web_search` and `/v1/web_fetch` | Matches the tool names clients already use |
| W2 | One Tokamak request and response format; an adapter converts it for each provider | The three providers share no field names, limits, filter style or response layout (§3). Forwarding untouched would give callers three APIs behind one URL |
| W3 | No `model` field. An optional `provider` field picks a configured provider; without it the platform default is used | A search engine is not a model, and no search API has a `model` field |
| W4 | Providers are added in the admin console as a new provider category, with URL and API key, like the existing categories | Same storage, encryption and UI as today |
| W5 | Search mode, prices, defaults and limits are edited in the admin console and stored in the database | Owner request: no env configuration |
| W6 | No silent fallback to another provider | Same reason as D3 in the faithful-router plan; a fallback would also change the price unseen |

W2 is a deliberate, documented exception to "forward the body unchanged".
That rule covers model dialects (chat, messages, responses, images). Search
and fetch have no shared upstream dialect to be faithful to, so Tokamak
defines the format, as it does for `/v1/audio/speech`.

## 3. Provider formats (why an adapter is needed)

| | Serper | Exa | DeepSeek |
|---|---|---|---|
| Search URL | `google.serper.dev/search` | `api.exa.ai/search` | `api.deepseek.com/v1/tools/search` |
| Fetch URL | `scrape.serper.dev` | `api.exa.ai/contents` | `api.deepseek.com/v1/tools/fetch` |
| Auth | `X-API-KEY` | `x-api-key` | `Authorization: Bearer` |
| Query / count | `q` / `num` | `query` / `numResults` (≤100) | `query` (≤128 chars) / `count` (≤50) |
| Domain filter | `site:` in `q` | `includeDomains[]`, `excludeDomains[]` | `site:` / `-site:` in `query` |
| Date filter | `tbs` | `startPublishedDate`, `endPublishedDate` | `after:` / `before:` in `query` |
| Results | `organic[].link` | `results[].url` | `results[].url` |
| Fetch body / output | `{url}` → `text`, `markdown` | `{urls:[…]}` → `results[].text`, `statuses[]` | `{url}` → `title`, `content` (Markdown) |
| Modes | one | `type`: `auto`, `lite`, `deep-lite`, `deep` | one |
| Docs | none public (playground only) | docs.exa.ai/reference/search, /get-contents | api-docs.deepseek.com/api/search, /api/fetch |

Serper's fetch format is known only from the client deleted in `37c7fd06`.
It must be confirmed with one real call before its adapter ships (§10).

## 4. Public API

### `POST /v1/web_search`

```json
{
  "query": "tokamak api router",
  "max_results": 10,
  "include_domains": ["github.com"],
  "exclude_domains": [],
  "published_after": "2026-01-01",
  "published_before": null,
  "include_content": false,
  "provider": "exa-deep",
  "provider_options": {}
}
```

```json
{
  "id": "ws_…",
  "object": "web_search",
  "provider": "exa-deep",
  "results": [
    { "title": "…", "url": "https://…", "snippet": "…", "content": null,
      "published_at": "2026-06-01T00:00:00Z", "site_name": "GitHub" }
  ],
  "usage": { "requests": 1 }
}
```

### `POST /v1/web_fetch`

```json
{ "url": "https://example.com/article", "max_characters": 100000, "provider": null }
```

```json
{ "id": "wf_…", "object": "web_fetch", "provider": "deepseek",
  "url": "https://example.com/article", "title": "…", "content": "# … (Markdown)",
  "usage": { "requests": 1 } }
```

### Rules

- Only `query` (search) and `url` (fetch) are required.
- `provider` is the provider's public id as shown in the console. It must name
  an active web-search provider that supports the capability, else 400
  `invalid_provider`. When absent, the platform default applies; with no
  default set, 503 `web_search_unavailable` (or `web_fetch_unavailable`).
- The response always states the `provider` that answered.
- `provider_options` is passed to that provider's adapter only (for example
  Serper `gl`/`hl`). Unknown keys are refused with 400, so a typo is not
  silently dropped. The provider's configured search mode cannot be
  overridden here, because the mode sets the price.
- A filter the provider cannot honour is refused with 400
  `unsupported_parameter`, never ignored.
- `max_results` above the configured cap is refused with 422, not clamped.
- Errors use the platform's `{"error":{…}}` shape. Provider 429 → 429;
  a page that cannot be fetched → 422 `fetch_failed`; provider failure → 502
  `upstream_error`.
- `X-Tokamak-Execution-Id` is returned as on every billed route.
- No streaming.

## 5. Providers (admin console)

### Data model

- New provider category `web_search` beside `llm`, `ocr`, `embedding`
  (`domain/model/provider.go`).
- New provider kinds `serper`, `exa`, `deepseek_search`. The kind selects the
  adapter and the default base URL.
- `base_url` and the encrypted API key are stored as for any provider.
- Per-provider settings live in provider `metadata`, validated on save:
  `supports_search`, `supports_fetch`, `search_mode` (Exa only).
- Each provider gets one hidden provider-model row per capability it supports
  (`<public_id>/search`, `<public_id>/fetch`). These rows exist only to carry
  price lines and usage attribution through the existing billing path. They
  never appear in `/v1/models` and are refused on every model route.
- Model sync and the model-preview scan are skipped for this category, as
  they already are for `embedding` and `ocr`.

### Console: add / edit provider (`providers-management.tsx`)

| Field | Notes |
|---|---|
| Category | New option "Web search" |
| Type | Serper, Exa, DeepSeek; fills the default base URL |
| Name, ID | The ID is what callers pass as `provider` |
| Base URL, API key | As today |
| Supports | Search and Fetch tick boxes; Serper fetch off until verified |
| Search mode | Shown for Exa: `auto`, `lite`, `deep-lite`, `deep` |
| Price | USD per 1,000 searches and per 1,000 fetches; written as price lines on the hidden rows |
| Active | As today |

The same provider can be added twice with different modes and prices (for
example `exa-fast` and `exa-deep`).

### Console: Platform settings → Web search (`platform-settings.tsx`)

| Setting | Bounds |
|---|---|
| Enabled | on/off; off returns 503 on both endpoints |
| Default search provider | Active providers that support search |
| Default fetch provider | Active providers that support fetch |
| Max results per request | 1–50 |
| Max fetch size (characters) | 1,000–1,000,000 |

Built like the audio settings: keys in `domain/adminconfig`, a typed endpoint
`GET/PUT /v1/admin/web-search-settings` under `admin.settings.manage`, stored
in the database and applied without a restart. Saving a default that is
inactive or lacks the capability is refused. Deactivating or deleting a
provider that is a current default is refused until the default is changed.

## 6. Core design

```
handlers/websearch      route, request validation, guardrail screen, SSRF check
domain/websearch        Provider interface, common request/response types, resolution of `provider`
infra/websearch         adapters: deepseek.go, exa.go, serper.go (+ shared HTTP client, timeouts)
```

```go
type Provider interface {
    Search(ctx context.Context, req SearchRequest) (*SearchResponse, error)
    Fetch(ctx context.Context, req FetchRequest) (*FetchResponse, error)
}
```

- The handler does not use `passthrough.Forward` (the body is not forwarded).
  It follows the speech handler's pattern: `creditgate.Admit` → `Dispatch` →
  `Settle`, with a usage row and usage-limit reservation
  (`handlers/realtime/meter.go` is the reference).
- The deleted stack is a source, not a drop-in. Reusable after review:
  `ssrf.go`, `retry.go`, `circuit_breaker.go`. The Exa adapter must be
  rewritten against the current spec: the old one sent snake_case fields
  (`num_results`); the API takes camelCase (`numResults`).
- Gateway: route policies for `/v1/web_search` and `/v1/web_fetch` in the
  inference key class, and for `/v1/admin/web-search-settings`.
- `billingroute` registry: two producers, `web.search` and `web.fetch`.
- `trafficlimit`: path constants for both; rate limits as for other
  inference routes.

## 7. Billing

- Search is priced on the existing `per_web_search` unit, one unit per call.
  The gate already carries `Units.WebSearches` and the settle outcome already
  records `WebSearches`; today nothing triggers them.
- Fetch is priced on `per_request`.
- Charge on success only. An empty result list, a failed fetch, a timeout or
  a provider error settles as a release with zero charge. This matches
  DeepSeek's and Serper's own billing.
- Usage rows use `source = web_search` / `web_fetch`, so analytics can
  separate them from token traffic.
- Exa bills extra above 10 results. First version: the Exa price is flat and
  `max_results` for an Exa provider is capped at 10 unless a higher price is
  set. A per-result price line is a follow-up.

## 8. Safety

- **SSRF on fetch.** Refuse non-HTTP(S) schemes, URLs with credentials, and
  hosts that resolve to private, loopback, link-local or metadata addresses,
  even though the provider does the fetching. A fetch must not become a way
  to probe internal names.
- **Guardrails.** `query` and `url` are screened like a prompt.
- **Capture and archive.** Same hooks as other billed routes.
- **Returned content is untrusted.** Documented for callers: fetched pages
  may contain instructions aimed at a model.
- **Keys.** Provider API keys are never returned by any endpoint; only the
  hint, as today.

## 9. Delivery

| PR | Content |
|---|---|
| 1 | Category, kinds, hidden price rows, migration; `domain/websearch`; DeepSeek adapter; both endpoints; billing producers; SSRF; gateway policies; admin provider form and Web search settings; swagger; docs |
| 2 | Exa adapter (with search mode) and Serper adapter (search; fetch after verification) |
| 3 | `web_search` and `web_fetch` as tools on `/v1/mcp`; `tokamak launch` registers them for models without native search |

Each PR carries its own tests, docs and swagger regeneration. The migration
number is taken from `origin/main` when the PR is opened (latest today is
`000151`).

### Verification

- Unit tests per adapter against recorded provider responses, including
  empty results, partial failures (Exa `statuses[].status = "error"` inside a
  200) and provider errors.
- Billing tests: success charges one unit; empty, failed and timed-out calls
  charge nothing; cap refusal is 422.
- SSRF table test.
- Local stack: add each provider in the console, set defaults, call both
  endpoints with and without `provider`, check usage rows and
  `GET /v1/generation`.
- QA: one search and one fetch against staging.

## 10. Open questions

1. **Serper fetch.** Confirm the `scrape.serper.dev` request, response and
   credit cost with a real key before enabling it.
2. **`per_request` on a failed fetch.** Confirm a release settles the
   `per_request` line at zero, as assumed in §7.
3. **Provider ID.** Provider public ids are generated today. Confirm the
   console can let an admin choose a readable one (`exa-deep`), or add a
   slug.
4. **Category constraint.** No database CHECK on `providers.category` was
   found; confirm before deciding whether PR 1 needs a schema change beyond
   seed data.
5. **Organisation scope.** First version is platform-wide. Per-organisation
   defaults and bring-your-own search keys build on the same rows and are
   left for later.
6. **DeepSeek native search.** DeepSeek's Anthropic-compatible endpoint runs
   `web_search_20250305` itself. Whether to bill those searches from
   `usage.server_tool_use` is a separate, smaller piece of work.

## 11. Out of scope

- Intercepting `web_search` / `web_fetch` tools inside model requests.
- Image, news and place search; Exa answer and research modes.
- Fetching several URLs in one call.
- Result caching.

## 12. As delivered

- **One PR, not three.** The DeepSeek, Exa and Serper adapters, both
  endpoints, billing, the console form and the docs shipped together. MCP tools
  on `/v1/mcp` and `tokamak launch` registration (old PR 3) are not done.
- **No Platform settings section.** Every setting from §5's "Web search"
  section moved onto the provider form: the default flags
  (`web_search_default_search` / `_fetch`, one per capability, saving one clears
  the other providers'), the result and fetch-size limits, and on/off (the
  provider's Active switch). Nothing is an environment key, so there is no
  configenv catalog entry and no `/v1/admin/web-search-settings` endpoint.
- **No hidden provider-model rows.** The credit gate is given the catalog
  directly from the provider's prices (`WebSearchSettings.PriceLines`), so no
  `provider_models` rows, catalog entries or migration were needed. The open
  questions in §10 on `per_request` and the category constraint are resolved by
  that: a failed call settles `provider_rejected_before_work` (released, zero),
  and `providers.category` is a plain `varchar(20)`.
- **Provider names.** `provider` accepts the public id, or an engine name
  (`serper`, `exa`, `deepseek`) when exactly one such provider is active, which
  answers §10 question 3 without a slug column.
- **Kind names.** The DeepSeek kind is `deepseek_search`, so an LLM provider
  registered with vendor `deepseek` keeps its existing `custom` kind.
- **Serper.** The test key had no credits on 2026-11-16 (`400 Not enough
  credits`), so Serper was tested against recorded answers only, and that
  answer is mapped to `502 upstream_error`. Serper fetch stays off by default
  (§10 question 1 still open).
- **Swagger** is not regenerated in this PR: the committed spec already lacks
  `/v1/audio`, `/v1/realtime` and `/v1/status`, and a local regeneration on
  Windows drops existing fields. The handler carries full swag annotations.
