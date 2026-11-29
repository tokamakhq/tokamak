# Billing parity surfaces — `usage.cost`, `execution_id`, `/v1/generation`

The customer-facing half of billing: what a caller can see about what one
generation cost, and where. Plan §4.6 / §5 row C3a.

Everything here is a READ. No endpoint on this page moves money; the writers are
[ADR-0002](../adr/0002-attempt-admission-settlement.md) (admission and
settlement) and the billing service's own money API
([ADR-0001](../adr/0001-credit-authorization-protocol.md)).

---

## 1. `usage.cost` — the customer charge, now body-only for images

**AT-30** originally read *"Public `usage.cost` = `customer_charge`, in every
dialect, including the final SSE frame."* That merge survives only for
`POST /v1/images/*` now. Chat completions, Anthropic messages and the Responses
dialect are forwarded to the provider byte-for-byte (the faithful-router work —
see [architecture/overview.md, "Request fidelity"](../architecture/overview.md#request-fidelity)):
nothing is merged into their response bodies any more, streaming or not, because
merging a field into a body is exactly the transformation byte-for-byte
forwarding exists not to do. The settled generation id instead rides the
`X-Tokamak-Execution-Id` response header on all three, and the charge is read
back through `GET /v1/generation` (below).

`cost` is **what the customer was debited**, not what the generation cost the
platform. On a capped capture those diverge — AT-28d makes the charge
`min(rated_actual, authorized_amount)` and books the excess as platform loss — so
the rated figure never appears as `cost`. That is still true of every
generation's *settlement*; only its exposure in a response body changed.

### The members (images; and the shape `GET /v1/generation` returns)

```jsonc
"usage": {
  // …the dialect's own token counts, unchanged…
  "cost": 0.001234567891,
  "cost_details": {
    "billing_status": "final",       // final | pending | not_billed
    "currency": "USD",
    "estimated_cost": 0.002          // ONLY under not_billed
  }
}
```

| `billing_status` | Meaning | `cost` |
|---|---|---|
| `final` | A settlement resolved the attempt. The charge is what was debited and will not change (AT-38 makes the resolution immutable). Both `CAPTURE` and `RELEASE` are final — a release is a **decided** charge of zero. | present |
| `pending` | The attempt is billable and unresolved: the synchronous settlement failed, or another worker holds the fence and has not recorded its answer. The charge is **unknown, not zero**. | **absent** |
| `not_billed` | This generation is never debited, at all: a `SHADOW` or `FREE_STATUS_APPROVED` admission (AT-4 forbids converting either into a charge by any later process), or a request served with billing switched off. | `0` |

Two readings this shape exists to prevent:

- **`pending` renders no figure.** A `0` there tells the customer they were
  charged nothing for a generation the fenced finalizer is about to settle.
- **`not_billed` is not `final`.** A `SHADOW_OBSERVATION` also carries
  `customer_charge = 0` (the table CHECK guarantees it), so code that looked only
  at the charge would report an unenrolled org as *billed and charged nothing*.
  The resolution **kind** is what separates them.

Under `not_billed`, `estimated_cost` is the counterfactual — what the usage
costs at the pricing version the request was dispatched on. It travels under its
own name so nothing can read it as a debit. On a **bypassed** request (billing
off, or the org not enrolled) it is the same figure
`usagetracking.EstimateCost` writes to `token_usage.estimated_cost_usd`, so the
response and the analytics row cannot disagree.

### Why the amount is a JSON number with exact digits

The charge is `numeric(24,12)` from the database up. Marshalling through
`float64` rounds it — silently, and differently per value — and this is the
surface a customer reconciles a balance against.

Core renders it as a Go `json.Number`, which `encoding/json` writes verbatim as a
JSON **number** token. That gives wire parity (every OpenRouter-compatible client
parses `usage.cost` as a number) *and* exact digits, with no float anywhere in
our path. What a given client's decoder does with those digits is the client's
choice; ours is not to have thrown them away first.

### Per dialect

| Dialect | Where the charge is exposed |
|---|---|
| `POST /v1/chat/completions` | Not in the body, streaming or not. `X-Tokamak-Execution-Id` header; `GET /v1/generation` carries the charge. |
| `POST /v1/messages` | Not in the body, streaming or not. `X-Tokamak-Execution-Id` header; `GET /v1/generation` carries the charge. |
| `POST /v1/responses` | Not in the body, streaming or not. `X-Tokamak-Execution-Id` header; `GET /v1/generation` carries the charge. |
| `POST /v1/images/*` | `usage.cost`, in the body (images do not stream) |

**None of the three forwarded dialects carries a cost member, deliberately.**
Byte-for-byte forwarding is their entire contract; adding a member would make
them transforming endpoints with a misleading name — the same reasoning that
used to set passthrough apart from the other three is now why all four agree.
The `X-Tokamak-Execution-Id` header carries the generation id, and
`GET /v1/generation` carries the charge.

## 2. `execution_id` — the canonical generation id

A0 EX-1: server-minted, one per attempt, never caller-suppliable (EX-2), and the
join between the metering half and the money half (EX-3).

It is published two ways:

- **`X-Tokamak-Execution-Id`**, a response header, set at **admission** — before
  any byte of any body — so it is present on a stream from the first frame and on
  a byte-for-byte forward. This is the only channel available to chat
  completions, messages and responses, none of which compose a response body
  any more.
- **`execution_id`**, a top-level member on `/v1/images/*`, the one dialect
  whose response body core still composes.

It is a **new** member rather than a reuse of `id`. OpenRouter can return its
generation id *as* the OpenAI `id` because it mints that id itself; here `id` is
the upstream provider's own value (chat), the Anthropic message id (messages), or
the Responses object's public id that `GET /v1/responses/{id}` takes. Collapsing
the two would destroy a fact in order to publish a different one.

---

## 3. `client_request_id` — the caller's own correlation value

A0 EX-5: **optional, non-unique, never a key**, never an idempotency token, never
an input to a money decision.

Send it as **`X-Client-Request-Id`** on any inference request. It is read once,
in the credit gate, so every producer supports it identically.

It is **not** `X-Request-Id`: that header is core's own server-side correlation
id, synthesized by middleware when the caller does not send one, and conflating
the two would make every request carry a "caller-supplied" value the caller never
supplied.

A value longer than 255 bytes (the column width) or containing control characters
is **ignored** — not truncated, and not refused. Truncating would store a value
the caller can never search for; refusing would fail an inference request over a
field that is explicitly optional.

---

## 4. `GET /v1/generation` and `GET /v1/generations`

```
GET /v1/generation?id=<execution_id>
GET /v1/generations?client_request_id=<value>&limit=<n>
```

Both are gateway-routed, require authentication, and are **org-scoped**.

### Two paths, not one

The correlation value is non-unique, so its search must answer a **list** —
including a list of length one, and including an empty one. Serving both from a
single path would make `data` an object for one query parameter and an array for
another, which no typed client can model and which invites exactly the mistake
non-uniqueness exists to prevent: treating the first hit as *the* generation.

### Authorization

`AuthzAuthOnly` at org scope — deliberately **not** `org.billing.view`.

Parity means the credential that *made* the generation can look it up: a client
reads `execution_id` off the response it just received and queries it. An
inference API key's delegation does not carry a billing permission, so gating on
one would make the endpoint unreachable from the only credential with a reason to
call it.

It discloses nothing new. On `/v1/images/*` the charge was already in the
`usage.cost` of the response that same credential received; on chat completions,
messages and responses that credential received the `execution_id` off the
`X-Tokamak-Execution-Id` header instead — this is the lookup that turns it into a
figure, and either way it is the durable, correctable copy of one number, scoped
to the caller's own organization. Wallet balances and org-wide aggregates live on
`/v1/billing/credits`, which **is** `org.billing.view`.

### 404, never 403

The caller's scope is in the query's **WHERE clause**, so the handler cannot tell
"no such generation" from "somebody else's generation" — and that is the design
rather than a limitation. A 403 would confirm the existence of a foreign
execution id to anybody who could guess one.

### Response

```jsonc
{
  "data": {
    "id": "…",                          // the execution id
    "client_request_id": "retry-loop-7",
    "billing_status": "final",          // same vocabulary as usage.cost_details
    "resolution": "CAPTURE",            // CAPTURE | RELEASE | SHADOW_OBSERVATION
    "admission_kind": "CREDIT_AUTHORIZED",
    "billing_mode": "ENFORCED",
    "attempt_state": "SETTLED",

    "total_cost": 0.001234567891,       // the CUSTOMER CHARGE
    "rated_cost": 0.002,                // what it cost at the frozen catalog
    "authorized_amount": 0.001234567891,// the risk ceiling, never an invoice
    "currency": "USD",
    "pricing_version": "pv-1",
    "settlement_policy_version": "bm-v1",

    "model": "vendor/model",
    "upstream_model": "vendor/model-upstream",
    "provider_name": "openai",          // the analytics label
    "serving_provider": "openai-fallback",
    "provider_request_id": "req_upstream_1",
    "streamed": true,

    "native_tokens_prompt": 100,
    "native_tokens_completion": 50,
    "native_tokens_cache_read": 3,
    "native_tokens_cache_write": 4,
    "native_tokens_total": 150,

    "created_at": "…",
    "provider_first_contact_at": "…",
    "settled_at": "…",
    "latency_ms": 1500
  }
}
```

Field names follow OpenRouter's `/api/v1/generation` **where the meaning is the
same**, and diverge visibly where it is not:

| | |
|---|---|
| same meaning, same name | `id` · `model` · `streamed` · `total_cost` · `native_tokens_*` · `provider_name` |
| different meaning, our own name | `latency_ms` |
| no counterpart upstream | `billing_status` · `resolution` · `rated_cost` · `authorized_amount` · `serving_provider` · `client_request_id` |

`latency_ms` is **provider-first-contact to settlement**. It is *not*
OpenRouter's `latency`, which is time to first token: this build records no
first-token timestamp anywhere, and reporting a different span under the familiar
name would be a plausible wrong number. It is absent whenever either end is
missing.

`serving_provider` is the provider whose evidence justified the settlement, which
after a fallback is **not** the one admission started with — it is the AZ-29
breaker's key component, so it is published separately from the analytics label.

The list endpoint answers `{"data": [...], "has_more": bool}`. An empty result is
a successful `200` with `[]`, never `null` and never a `404`: "no generation
carried that correlation value" is a definite answer to a search.

### `corrected` is not emitted

Plan §4.6 lists the status vocabulary as "pending/final/corrected". Core cannot
honestly emit the third: AT-38 forbids revising a resolution, and a correction is
a **new linked effect on the billing side** (AT-37d, ADR-0003 LG-18) that core
holds no record of. When the billing service's late-evidence corrections are
mirrored back into core, `corrected` is the value that carries them — and the
vocabulary is closed precisely so that adding it is a visible change.

---

## 5. Known gaps (stack notes)

> **D2 found an eleventh, and it is the launch blocker.** Nothing mints the
> `tokamak.billing.subject_id` claim, so every customer-facing `/v1/billing/*`
> route answers `503 principal_provisioning` — see
> [the activation runbook §1.1](./billing-activation-runbook.md#11-closed-tokamakbillingsubject_id-is-minted-the-ratification-question-is-recorded).
> It could only be found by running the two chains together, which is what D2's
> integration merge is for: each is internally consistent and the join between
> them is missing. Core does not go through the gateway, so inference billing is
> unaffected; the balance, the purchase and the history are not reachable.
>
> **D2 status.** Five of these are now closed and the entries below are kept
> with what actually shipped, because a gap that was recorded and then silently
> vanished teaches nobody why the shape is what it is. **Closed:** 4 and 9 (the
> caller-facing deposit list), 6 (the live-stack CI scripts), 7 (the currency and
> the fee-schedule bounds), 10 (the acting-organization assertion). **Still
> open:** 1 (the correlation search sees only attempts), 5 (`corrected` is not a
> status core can emit), 8 (the checkout origin allow-list, which is
> configuration by design and not a defect).

1. **The correlation search sees only billing attempts.** `client_request_id`
   lives on `billing_attempts` (plan §4.4), and a fully `DISABLED` deployment
   creates no attempts — so `GET /v1/generations` returns an empty list there.
   `SHADOW` orgs *do* get attempt rows, so the plan §9 rollout (SHADOW first) is
   unaffected. Closing it properly means a `client_request_id` column on
   `token_usage`, which is a schema change with a write-path change behind it.

2. **`GET /v1/billing/credits` is billing-side.** Its response already carries
   the full plan §4.6 field list — `ledger_balance`, `available`, `reserved`,
   `outstanding_debt`, `purchased_principal`, `lifetime_settled_spend`,
   `version`, `as_of` — plus `activation_state`, `frozen`, `frozen_at` and
   `frozen_reason` (B4a). Nothing is missing; no core-side change was needed.

3. **The 402 top-up pointer named a path that does not exist.** Plan §4.6 writes
   the balance read as `/v1/credits`, and C1 took that spelling literally — but
   the billing service mounts its gateway-facing surface under `/v1/billing`, and
   the gateway routes nothing to `/v1/credits`. Fixed here: the pointers are now
   `/v1/billing/credits` and `/v1/billing/deposits`.

4. **CLOSED IN D2 — there was no caller-facing deposit LIST** (billing-side).
   `GET /v1/billing/deposits` now exists: subject-scoped from the verified
   delegation identity, keyset-paginated on `(created_at, deposit_id)`, and
   returning the same support-grade row the single read publishes. It is a NEW
   query rather than the ops one widened — `ListNonterminalDeposits` selects on
   the sweep's eligibility, so a credited purchase is exactly what it excludes,
   and building the customer surface on it would have produced a history that is
   emptiest when everything has worked. The original note follows.

   The billing-side gap as recorded: The billing
   service publishes `POST /v1/billing/deposits` and `GET /v1/billing/deposits/:id`;
   listing exists only on the operator surface (`/internal/v1/ops/deposits`,
   behind its own service token). A customer-facing purchase history therefore
   cannot be complete: D1's screen lists the purchases THAT BROWSER started, from
   a local record, and says so in the UI. Closing it means one gateway-facing
   list endpoint scoped to the caller's subject — the ops query already exists,
   so it is a route and a DTO rather than new machinery.

5. **`corrected` is not a status core can emit.** Plan §4.6 lists
   "pending/final/corrected"; AT-38 makes the resolution immutable and a
   correction is a new linked effect on the BILLING side (AT-37d, ADR-0003
   LG-18), which core holds no record of. Emitting it would mean deriving it from
   a table that does not exist here. The vocabulary is closed so that adding it
   is a visible change; the work is mirroring billing's late-evidence corrections
   back into core.

6. **CLOSED IN D2 — the frozen-API integration scripts needed a live stack.**
   Both were run against the compose stack brought up on D2's branch with the
   billing service in it, and both are green. The original note follows.

   The gap as recorded:
   `scripts/ci/frozen-api-pin.sh` and `scripts/ci/sse-flush-test.sh` probe a
   running gateway (`make up-full`) and cannot run in a worktree without one.
   What they assert — that the three frozen paths are reachable and that the
   gateway→core hop streams rather than buffers — is covered here by
   `verify-frozen-api-handlers.sh` (green), the route-manifest lint (green), the
   in-process path/method pin, and the new response-shape pin. They should be run
   on the branch's first CI pass.

### D1 (web UI) notes

The billing screen sits on the branch stacked above this one. Three gaps it
found and could not close there:

7. **CLOSED IN D2 — `GET /v1/billing/credits` did not publish its currency.**
   It now carries `currency`, and `purchase`: the ACTIVE fee schedule's bounds —
   min/max principal in major and minor units, the minimum fee, the minor-unit
   scale, the rounding mode, and the rate as the exact rational
   (`fee_rate_numerator`/`fee_rate_denominator`) rather than as a lossy decimal.
   `purchase` is OMITTED when no schedule covers the currency, and the web app
   refuses to quote rather than falling back — a client validating against
   numbers the service will reject is worse than one that says it cannot price a
   purchase right now. The build-time `TOKAMAK_BILLING_CURRENCY`,
   `TOKAMAK_BILLING_MIN_AMOUNT` and `TOKAMAK_BILLING_MAX_AMOUNT` are gone.
   `TOKAMAK_CHECKOUT_ORIGINS` stays — see gap 8; it is a security control, not a
   display setting. The original note follows.

   The gap as recorded: Every amount on
   that response is denominated in the billing service's single configured
   `Config.Currency` (default USD) implicitly. The UI therefore takes the unit —
   and the fee schedule's bounds — from build-time configuration
   (`TOKAMAK_BILLING_CURRENCY`, `TOKAMAK_BILLING_MIN_AMOUNT`,
   `TOKAMAK_BILLING_MAX_AMOUNT`), defaulting to the shipped defaults, and prefers
   a currency a response actually carries (`deposit.quote.currency`) over the
   setting. A deployment that sells in another currency must set them or it
   renders the right digits under the wrong symbol. Closing it properly is one
   field on the credits DTO.

8. **The checkout redirect origin is configuration, not contract.** The web app
   refuses to navigate to a checkout URL whose origin is not allow-listed
   (`TOKAMAK_CHECKOUT_ORIGINS`, defaulting to Stripe's hosted checkout). An
   unrestricted `https` target would be an open redirect out of an authenticated
   origin. A deployment that changes payment provider must set that build-time
   value or purchases will refuse to open — deliberately: a provider change is
   made on purpose, an open redirect is not.

9. **CLOSED IN D2 — no caller-facing deposit list meant no complete history**
   (see gap 4). The screen now reads the server list. The "could not read" versus
   "does not exist" distinction is kept: a 403/503 sweep must never render as "no
   purchases". The original note follows.

   The gap as recorded: The
   screen lists the purchases that BROWSER started, from a local record, and says
   so in the UI. It also distinguishes a purchase it could not READ from one that
   does not exist, so a 403/503 sweep never renders as "no purchases".

10. **CLOSED IN D2 — no response echoed the ACTING organization.** The gateway
    now sets `X-Tokamak-Organization-Id` on `/v1/billing/*` responses from the
    same value it mints into the delegation JWT, read after the platform-scope
    zeroing and after `verifyDecisionBinding` — so it is the number the token
    asserts and not a second resolution that could disagree. It is stripped on
    ingress and from every upstream response (ReverseProxy copies headers
    additively, so an upstream that also set it would leave a client choosing),
    and it is in `Access-Control-Expose-Headers` or a cross-origin browser could
    not read it. The web app fails CLOSED on disagreement and SOFT on absence:
    absence means an older gateway, and failing closed on it would break every
    deployment that predates the header. This is the stronger of the two forms
    the note named — it fails the REQUEST rather than the interpretation. The
    original note follows.

    The gap as recorded: The gateway derives the
    caller's organization server-side and no billing response names it, so a
    client cannot verify which tenant a read or a purchase was scoped to. The
    active organization is a per-session server value that another tab (or
    another device) can change, and `switchOrganization` moves it before the
    page reloads. The web app therefore narrows the window rather than closing
    it: it refuses to issue anything while a switch is in progress, re-confirms
    the active organization with the server immediately before creating a
    deposit, and refuses to open a checkout it cannot attribute (raising
    `UnverifiedPurchaseScope` with the deposit id instead of guessing). Closing
    it properly is one field — `organization_id` on the credits and deposit
    responses, or an `X-Tokamak-Organization-Id` assertion the gateway rejects
    on mismatch, which is the stronger form because it fails the REQUEST rather
    than the interpretation.
