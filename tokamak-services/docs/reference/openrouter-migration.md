# Coming from OpenRouter — the same questions, the Tokamak answers

For a developer who already drives a model gateway and wants to point the same
code at Tokamak. Every row below was checked against a deployed development environment
with an inference key; nothing here is a plan.

The short version: the three inference dialects are byte-for-byte compatible
(`/v1/chat/completions`, `/v1/messages`, `/v1/responses`), every response
carries a generation id in a header, and the read surfaces are split by concern
rather than folded into one `auth/key` call.

---

## 1. Authenticate

| You did | Do this |
|---|---|
| `Authorization: Bearer sk-or-…` | `Authorization: Bearer sk_live_…` — an inference key minted in the console under **API keys**, pinned to the organization it spends for. |
| `HTTP-Referer` / `X-Title` | Not read. Attribution is by key; per-client labelling is `X-Client-Name`, which lands in `token_usage.client_name`. |

A key is bound to one organization. The dialog that mints it shows the API
origin for the deployment you minted it on; use that, not a remembered one.

## 2. Send a request

| You did | Do this |
|---|---|
| `POST /api/v1/chat/completions` | `POST /v1/chat/completions` — same body, forwarded to the provider unchanged. |
| Anthropic shape | `POST /v1/messages`. |
| Responses shape | `POST /v1/responses`. |
| `X-Request-Id` in | Send `X-Client-Request-Id` for your own correlation value; it is stored and searchable. |

The response is the provider's, byte for byte — including `usage`. Two
Tokamak headers ride along:

| Header | What |
|---|---|
| `X-Tokamak-Execution-Id` | The canonical generation id. Every metering and billing record for this request keys on it. |
| `X-Request-Id` | The gateway's request id, for log correlation. |

## 3. Ask what one request cost

| You did | Do this |
|---|---|
| `GET /api/v1/generation?id=…` | `GET /v1/generation?id=<execution_id>` — the id from `X-Tokamak-Execution-Id`. Returns model, provider, native token counts, streamed flag, billing status and the customer charge once billing is enforced. |
| — | `GET /v1/generations?client_request_id=<yours>` — the list of generations you tagged with the same correlation value. A list, because your value need not be unique. |

Detail in [billing-parity-surfaces.md](./billing-parity-surfaces.md).

## 4. Ask about the key you hold

OpenRouter answers this with one call, `GET /api/v1/auth/key`. Tokamak splits
it by concern:

| You wanted | Do this |
|---|---|
| Which key am I, whose money is it | `GET /v1/me/identity` → `api_key_id`, `key_class`, `organization_id`, `billing_subject_id`, the user behind the key. |
| What has this key spent | `GET /v1/usage/me/keys/<api_key_id>` → requests, tokens, errors, estimated cost, last use, for a `start_date`/`end_date` window (default 30 days). `GET /v1/usage/me/keys` lists every key you hold. |
| Am I allowed right now | `GET /v1/usage/limits/current` → `allowed` plus the policy decisions in force. |
| How much credit is left | `GET /v1/billing/credits` → `available`, `ledger_balance`, `reserved`, `outstanding_debt`, the activation state, and the purchase bounds a deposit will be quoted at. |
| Rate limit | Core's traffic limits apply per organization, user, team, API key, provider group and upstream account (`INFERENCE_TRAFFIC_POLICY`; defaults in [cli-credentials-and-capacity.md](../architecture/cli-credentials-and-capacity.md)), and an upstream 429 parks the refused model for every caller for up to `INFERENCE_COOLDOWN_MAX` (60 s). A refusal is a 429 with `Retry-After` and code `rate_limit`, `concurrency_limit` or `upstream_cooldown`. |

## 5. Choose a model

| You did | Do this |
|---|---|
| `GET /api/v1/models` with `pricing`, `context_length` | `GET /v1/models` — the OpenAI shape plus, when the catalog knows them, `pricing` (per token and `per_million_tokens`, decimal strings), `context_length`, `max_completion_tokens`, `capabilities`. Absent keys mean unknown, not free. |

Detail in [models.md](./models.md#public-endpoints).

The list is what the operator publishes, not everything an upstream offers.
A model can be served by several providers (its offerings); its sell price is
the model's, unless the operator sets a price for one offering. Prices and
upstream costs are kept as dated versions. When a deployment runs provider
sync in inbox mode, adding a provider lists nothing new until an admin takes a
model live, and a provider that stops listing a model has that offering paused
while another one serves the model ([sync modes](./models.md#sync-modes)).

## 6. Pay

| You did | Do this |
|---|---|
| Buy credits on a web page | **Organization → Billing & credits** in the console sidebar: choose an amount, pay with a card in the page (Stripe Elements), or save a card and turn on auto top-up below a threshold. A processing fee is quoted before you pay; the schedule that sets it is public in the same response as your balance. |
| Check a charge | `GET /v1/billing/deposits` lists purchases with status, receipt link and card facts; each also appears under Billing → Purchases. |

## 7. What is different, honestly

- **Billing is per organization, not per key.** Credit is shared by everyone
  in the organization the key is pinned to. Per-key spending limits are usage
  policies, set by an organization admin, not a property of the key.
- **Enforcement is staged.** An organization's billing has an activation
  state: `DISABLED` (served, recorded, never charged), `SHADOW` (the charge is
  computed and recorded against the wallet but nothing is refused), `ENFORCING`
  (the announced grace window before refusals begin), `ENFORCED` (an empty
  wallet refuses with 402), and `PAUSED_CLOSED` when an organization's billing
  has been closed. The state moves forward through billing's operator surface,
  never by the customer; `GET /v1/billing/credits` says which state you are in
  and `/v1/generation` reports each generation's `billing_status` accordingly.
  The states and the deployment-wide ceiling above them (`TOKAMAK_BILLING_MODE`)
  are in [billing.md](./billing.md).
- **No `usage.cost` in the chat body.** The provider's `usage` block is
  relayed unchanged for the three text dialects; cost is a follow-up read on
  the execution id. Images do carry `usage.cost`.
- **Error bodies from the provider pass through.** A 5xx from the model
  server reaches you as that server sent it — except where an edge such as
  Cloudflare substitutes its own page for a 5xx, which is deployment
  configuration, not the platform.
