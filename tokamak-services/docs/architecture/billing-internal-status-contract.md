# The internal subject-status contract (a required billing-side addition)

**Status:** DEFINED BY CORE IN BILLING PR C1, NOT YET IMPLEMENTED BY THE BILLING
SERVICE. This document is the specification the billing service owes the stack,
and the thing core's `infra/billing.StatusClient` is already written against.

**Owner:** whoever lands the next billing-service PR. It is one read-only handler.

---

## Why this exists

Core needs three facts before it may admit a billable request, and it needs them
in **one round trip**, because the billing plan §4.3 budgets the pre-flight at
exactly one billing RTT plus one core INSERT:

1. **The subject's ACTIVATION state**, with the authority-issued `valid_until`
   and the activation epoch of plan §4.8 / r4-1. Without it a partitioned replica
   keeps treating stale `SHADOW` as authoritative after a cutover — which is the
   single hazard two-phase activation exists to close.
2. **An ADR-0001 §10 STATUS LEASE**, so a free model can be admitted as
   `FREE_STATUS_APPROVED` rather than refused 503. AT-5 forbids a free admission
   on an unknown or expired status, so with no lease source the only correct
   behaviour is to fail closed — and every free-model request 503s.
3. **The balance projection**, so that the refusal for a free model under debt can
   be the 402 the plan §4.7 debt row requires rather than an opaque 503.

None of the three is reachable today. Read against the `billing/b2-wallets-ledger`
branch, the billing service publishes exactly one route that reads wallet state —
`GET /v1/billing/credits` — and it is **gateway-facing**: it resolves the subject
from the caller's delegation-JWT claim `tokamak.billing.subject_id`, which core
does not hold when it calls service-to-service. There is no internal
(service-token) status route, no activation route and no lease route.
`billingcontract.StatusLease` exists on both branches with **zero HTTP surface**.

## The contract

```
GET /internal/v1/subjects/{billing_subject_id}/status
Authorization: Bearer <core's scoped service token>
Accept: application/json
```

`{billing_subject_id}` is the A0 BS-1 subject (`^org_[0-9a-f]{16}$`). Core
path-escapes it even though the format is constrained, because the value arrives
from a database column and a client that trusts a format it does not enforce is
one schema change away from building a URL out of arbitrary bytes.

### 200

```json
{
  "billing_subject_id": "org_0123456789abcdef",
  "activation": {
    "mode": "ENFORCED",
    "epoch": 12,
    "valid_until": "2026-08-28T12:00:30Z"
  },
  "status": {
    "lease_id": "lease_01J...",
    "status": "OK",
    "freeze_epoch": 4,
    "issued_at": "2026-08-28T12:00:00Z",
    "not_after": "2026-08-28T12:00:30Z"
  },
  "credits": {
    "ledger_balance":   "12.500000000000",
    "available":        "10.000000000000",
    "reserved":         "2.500000000000",
    "outstanding_debt": "0.000000000000"
  }
}
```

- `activation.mode` ∈ `DISABLED | SHADOW | ENFORCING | ENFORCED | PAUSED_CLOSED`
  (plan §4.8). An unrecognised value is **failed closed** by core, not defaulted:
  defaulting to `DISABLED` on a mode this build has not learned would silently
  un-bill an enrolled org.
- `status.status` ∈ `OK | FROZEN | IN_DEBT` — the admission-relevant projection of
  AZ-32. Anything else core reads as `UNKNOWN`, which refuses the free admission
  rather than granting one on a value nobody agreed on.
- `status` is **OPTIONAL**. A peer that publishes activation but not leases is a
  legitimate intermediate state; it degrades to "free models are refused 503"
  rather than to a failed status read. That is the honest partial implementation,
  and it is worth shipping before the lease machinery if that is quicker.
- Every amount is a **decimal string**, never a JSON number: a JSON number is a
  float64 in most decoders, and a float money value is a rounding error waiting
  for a large enough figure.

### Errors

Core accepts the nested envelope the billing service already uses on every
4xx/5xx, and the flat form ADR-0001's examples show:

```json
{"error": {"code": "billing_unavailable", "message": "...", "retry_after_seconds": 5}}
```

| Condition | HTTP | code |
|---|---|---|
| unprovisioned subject / no lifecycle projection yet | **503** | `billing_unavailable` |
| principal provisioning incomplete (A0 PP-2) | **503** | `principal_provisioning` |
| missing, malformed or unscoped service token | **401** / **403** | `unauthorized` |

**Every non-2xx is `ErrBillingUnavailable` to core, including a 404.** A 404 is
the tempting exception — "the subject has no wallet, so it is not enrolled, so
proceed unbilled" — and that is exactly the reasoning that un-bills an enforced
org during a routing mistake. Enrolment is the *activation state*, and a response
core could not read tells it nothing about that state. The billing service's own
`Authorize` already answers 503 for an unprovisioned subject for the same reason.

## Two properties the billing side MUST honour

These are not decoration; they are the reason the fields exist.

### 1. `activation.valid_until` is issued by the AUTHORITY

Core never computes it. Plan r4-1 requires `effective_at` to be set beyond the
maximum cache lifetime plus a clock-skew allowance, and **only the authority knows
that bound**. A response with no `valid_until` is refused by core rather than
defaulted, because a core-invented expiry is the stale-`SHADOW` hazard with a
plausible timestamp on it. A `valid_until` that arrives already in the past is
refused with that specific reason.

Core also enforces **epoch monotonicity per subject**: once a replica has observed
epoch N it refuses any later answer carrying a lower one. AT-2 freezes the epoch on
every attempt admitted under it, so accepting a superseded epoch stamps a
permanent, wrong value onto financial rows. A lower epoch is either a stale read
from a lagging billing replica or a rollback nobody announced; neither is
something core may act on.

### 2. `status.not_after − status.issued_at` MUST NOT exceed the activation bound

AZ-35. A lease that outlives the activation cache entry reintroduces exactly the
hazard §4.8 closes. Core checks it (`Config.StatusLeaseMaxLifetime`, wired from
`TOKAMAK_BILLING_ACTIVATION_LEASE_TTL`) and refuses a longer lease, so an
over-long lease is a visible refusal rather than a silent stale window.

`freeze_epoch` MUST be bumped on **every** freeze, unfreeze and debt-crossing
transition (AZ-34). That bump is what invalidates every outstanding lease with a
lower epoch **without billing having to reach the replicas holding them** — and it
is the half of the mechanism that is easy to omit and expensive to lose: with only
`not_after`, a freeze takes effect no sooner than the longest lease lifetime, and
a disputed wallet keeps being served free traffic for that whole window.

## One further requirement on an EXISTING endpoint

`POST /internal/v1/authorizations` must include **`currency`** on every grant.

ADR-0001 specifies each operation's request payload and the status/code it must be
answered with, but it does not enumerate the response body — so this is core
declaring what it needs rather than reading something the ADR already said. It was
first stated in PR C0 and the billing service still does not send it.

Core **fails closed** without it, and deliberately: an amount without its currency
is not a money value, and a hold denominated in something other than the attempt's
currency does not bound the request at all — every later comparison against it
(the settlement validation of AT-20, the AT-28d cap) would be arithmetic between
two different units. Until it is sent, an ENFORCED admission is refused 503 with
"the grant states no currency".

Core already accepts the two shapes the billing service does send:
`reserved` as an alias for `authorized_amount`, and the nested `error` envelope.
Both were reconciled in C1 — reading only one spelling of the second would have
degraded every differentiated 402/403/422 into an opaque 503, which is the AZ-31
accuracy failure arriving through the decoder.

## Until it lands

`StatusClient` answers `ErrBillingUnavailable` for every call. The effect is
exactly the C0 behaviour, and it is safe:

- `TOKAMAK_BILLING_MODE=DISABLED` (the default) consults nothing at all, so the
  request path is byte-identical to its pre-billing behaviour.
- `SHADOW` and `AUTHORITY` **refuse to boot** without `TOKAMAK_BILLING_URL` and
  `TOKAMAK_BILLING_SERVICE_TOKEN`, and with them they will 503 every billable
  request until this endpoint exists — an outage rather than free inference, which
  is the correct side to fail on.

## Configuration on the billing side

Core presents a scoped service token as `Authorization: Bearer <token>`, matching
the core→auth client pattern. The billing service's internal-route middleware
already accepts a configured set of core tokens; this route mounts behind the same
middleware and needs no new mechanism — only the route.
