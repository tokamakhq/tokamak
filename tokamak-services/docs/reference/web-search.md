# Web search and fetch

`POST /v1/web_search` and `POST /v1/web_fetch` are one call each to a web
search provider configured on the platform console: Serper, Exa or DeepSeek.
The customer-facing description is
[web-search.mdx](../../../tokamak-docs/content/docs/developers/api-reference/web-search.mdx);
the design record is [docs/plans/web-search-fetch.md](../../../docs/plans/web-search-fetch.md).

## Why the body is Tokamak's own

Every other inference route forwards the caller's body to the provider with
only the model id replaced. These two do not: the three providers share no
field names, limits, filter syntax or response layout (Serper `q`/`organic[].link`,
Exa `query`/`numResults`/`results[].url` in camelCase, DeepSeek
`query`/`count` with filters as `site:`/`after:` operators inside a 128-character
query). A forward would give callers three APIs behind one URL and break when
the provider changes. So the handler decodes a Tokamak request, an adapter per
provider kind converts it, and the answer is converted back.

This is a documented exception to the forwarding rule, which governs the model
dialects. It does not reintroduce server-side tool execution: model requests are
untouched, Anthropic's `web_search_20250305` / `web_fetch_20250910` server tools
on `/v1/messages` are still forwarded as declared, and there is no tool loop.
A client calls these routes itself.

## Code

| Piece | Path |
|---|---|
| Routes and handler | `services/core/internal/handlers/websearch/` |
| Request/response types, provider selection, URL rules | `services/core/internal/domain/websearch/` |
| Provider settings (metadata keys, parsing, default flags) | `services/core/internal/domain/model/web_search_provider.go` |
| Adapters (Serper, Exa, DeepSeek) and the DNS host guard | `services/core/internal/infra/websearch/` |
| Ceiling dialect | `services/core/internal/domain/billingceiling/webtools.go` |
| Billing producers `web.search`, `web.fetch` | `services/core/internal/domain/billingroute/` |
| Gateway key-class rows | `services/gateway/internal/server/route_policies.go` |
| Console form | `tokamak-admin/src/components/admin/providers-management.tsx`, `web-search-provider.ts` |

## Providers

A web search provider is an ordinary `providers` row: category `web_search`,
kind `serper`, `exa` or `deepseek_search` (vendor strings of the same names),
`base_url`, and the API key stored in auth like any provider key. A web search
kind outside the `web_search` category, or an LLM kind inside it, is refused on
save. No migration was needed: `providers.category` is a plain `varchar(20)`.

Everything else is provider metadata, edited on the console's Providers page
and validated on every save (`ParseWebSearchSettings`):

| Key | Values | Default |
|---|---|---|
| `web_search_supports_search` | `true` / `false` | `true` |
| `web_search_supports_fetch` | `true` / `false` | `true`; `false` for Serper |
| `web_search_mode` | Exa only: `auto`, `lite`, `deep-lite`, `deep` | `auto` for Exa; refused on other kinds |
| `web_search_price_per_1k_searches` | USD per 1,000 searches, at most 3 decimals | required when search is supported |
| `web_search_price_per_1k_fetches` | USD per 1,000 fetches, at most 3 decimals | required when fetch is supported |
| `web_search_default_search` | `true` or absent | absent |
| `web_search_default_fetch` | `true` or absent | absent |
| `web_search_max_results` | 1–50; at most 10 for Exa | 10 |
| `web_search_max_fetch_characters` | 1,000–1,000,000 | 100,000 |

- **Prices are exact.** The per-1,000 price converts to whole micro-USD per call
  (`$0.75` → 750), so more than three decimals is refused, never rounded.
- **One default per capability.** Saving a provider as a default clears that
  flag on every other web search provider (`clearOtherWebSearchDefaults`), so
  an unnamed call's provider, and therefore its price, never depends on row
  order.
- **The vendor-uniqueness check is skipped** for web search kinds, so Exa can be
  added twice with different modes and prices.
- **Model sync and preview are skipped**, as for every non-`llm` category.
  Web search providers have no provider models and never appear in `/v1/models`.
- **Exa is capped at 10 results** because Exa bills each result above ten on top
  of the search price, which one per-search price cannot express.
- **Serper fetch is off by default.** Serper publishes no API reference; the
  scrape shape (`POST https://scrape.serper.dev {"url","includeMarkdown"}`) is
  the one Tokamak's earlier client used. Verify it with a funded key before
  enabling it. A Serper `400 {"message":"Not enough credits"}` is reported as
  `502 upstream_error`, not as the caller's mistake.

Nothing about web search is read from the environment.

## Selecting the provider

`domain/websearch.Service.Select(capability, provider)`:

1. Lists active `web_search` providers whose settings parse and that support the
   capability. A row whose settings do not parse (edited outside the console) is
   logged and never served, because it cannot be priced.
2. No `provider`: the one marked default for the capability; none →
   `503 web_search_unavailable` / `web_fetch_unavailable`.
3. A provider public id: that provider.
4. An engine name (`serper`, `exa`, `deepseek`): the one active provider of that
   kind; more than one → `400 invalid_provider` listing their ids.
5. There is no fallback. A named provider that cannot serve the call is an
   error, never a silent switch.

The response's `provider` is always the answering provider's public id.

## Request handling

- The body is decoded strictly (`DisallowUnknownFields`, 64 KiB). Domains are
  normalised and checked (`NormalizeDomain`), dates accept `YYYY-MM-DD` or RFC 3339.
- `max_results` / `max_characters` above the provider's configured limit are
  refused with 422, not clamped.
- **Fetch URLs** must be absolute `http`/`https`, without credentials, on the
  default port, with a public host. Literal private, loopback, link-local, CGNAT,
  multicast and unspecified addresses and internal names (`localhost`, `.local`,
  `.internal`, `.svc`, `.cluster.local`, …) are refused before any lookup
  (`ValidateFetchURL`); then the host is resolved and refused if any address is
  not public (`infra/websearch.DNSHostGuard`). The provider does the fetching;
  the check stops a fetch from probing internal names through it.
- **Guardrails** screen `{"query": …}` or `{"url": …}` like a prompt (path
  `/web_search` / `/web_fetch`). A block answers there; a mask or cloak edits the
  query.
- **Data capture** records the request and response through `capturehook.Image`.
- Provider call timeouts: 30 s for search, 60 s for fetch; responses above 16 MiB
  are refused.

## Billing and metering

- Each call is admitted, dispatched and settled through the credit gate under
  producer `web.search` or `web.fetch` (`AdmissionCreditOrStatus`,
  `ChargePerSettlementResolution`). The billing conformance test treats an import
  of `domain/websearch` as provider-reaching, like `infra/inference`.
- The catalog is built from the provider's settings, not looked up:
  `per_web_search` for a search, `per_request` for a fetch
  (`WebSearchSettings.PriceLines`). The ceiling dialect `tokamak.web_tools` prices
  exactly those two lines, with no token side (`computeWebTools`); a provider with
  neither line is unboundable (422 for a billed organization).
- **Charge on success only.** A search with at least one result, or a fetched
  page, settles `provider_success` with usage known (one `per_web_search` unit for
  a search). An empty search, a failed fetch, a provider error or a timeout settles
  `provider_rejected_before_work`: released, nothing charged. This matches
  DeepSeek's and Serper's own billing.
- Usage rows: `source` `web_search` / `web_fetch`, `model` `<engine>/web_search` or
  `<engine>/web_fetch` (`exa`, `serper`, `deepseek`), `provider` the provider's
  display name, `routing_target` its public id, and the per-call price as the
  row's cost so an unbilled deployment's analytics still shows it.
- Traffic guard counts both routes by request only (zero tokens, the voice plan).
- `TOKAMAK_BILLING_MAX_WEB_SEARCHES_PER_REQUEST` is not involved: these routes
  declare exactly one search.

## Errors

| Status | `code` | Cause |
|---|---|---|
| 400 | `invalid_request` | Body, field or provider option invalid; a filter the provider cannot apply; DeepSeek's 128-character query limit; a provider `400` |
| 400 | `invalid_provider` | `provider` names nothing usable, or is ambiguous |
| 400 | `url_not_allowed` | Fetch URL not public `http`/`https` |
| 402 | (credit refusal) | The organization cannot afford the call |
| 422 | `max_results_exceeded`, `max_characters_exceeded` | Above the provider's limit |
| 422 | `fetch_failed` | Provider `403`/`404`/`422` on fetch, Exa `statuses[].status = "error"` inside a 200, or no readable content |
| 429 | `rate_limited` | Provider `429` |
| 502 | `upstream_error` | Provider unreachable, timed out, `5xx`, or refused Tokamak's key or balance |
| 503 | `web_search_unavailable`, `web_fetch_unavailable`, `billing_unavailable` | No default provider; billing could not admit |
