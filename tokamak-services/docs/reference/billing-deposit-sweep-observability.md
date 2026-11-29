# Billing — the deposit sweep's signals and their alerts

> Scope: the four background loops in `services/billing` (`internal/app/deposits`)
> and the gauges they publish. It is the E3/E4/E5 half of the metering-and-billing
> hardening plan §5, and it exists as its own page because the premise of that
> phase is that **the two real money bugs found that session would not have paged
> anyone.** Every metric here is one of those missing pages.
>
> All of these are on **billing's** registry (`tokamak-billing:9094`), not core's
> (`tokamak-core:9091`). Two registries, so an alert has to name which.
>
> `docs/reference/billing.md` remains the operator's entry point for everything
> else billing emits. Two rows there describe behaviour this page changes and
> should be corrected the next time that file is touched — see
> [What billing.md still says](#6-what-billingmd-still-says) at the bottom.

---

## 1. The shape of the problem

Every deposit signal except one is a **gauge**, and a gauge that is not written
**keeps its last value**. That single fact produces three different outages that
all look identical on a dashboard:

1. **A pass that stopped running.** The full sweep used to return at the first
   error and the deposit sweep is first, so a broken deposit query skipped the
   inbox, dispute, freeze and refund passes. Each of those publishes a gauge, so
   four subsystems went on reporting the numbers they had reported while healthy.
   Every alert stayed green during exactly the incident they exist for.
2. **A pass that died.** The loops run in their own goroutines inside the process
   that also serves billing's HTTP surface, and an unrecovered panic in a
   goroutine kills the program. One malformed row stopped all of the money
   machinery, and the only evidence was a restart.
3. **A signal computed from the wrong rows.** The nonterminal count and age came
   from the sweep's `LIMIT`ed page, ordered by backoff deadline. A per-deposit
   exponential backoff makes "oldest" and "next due" opposed orderings — the
   oldest deposit has failed the most times, so it sorts **last** — so a backlog
   pushed the oldest rows off the page and the age gauge reported the age of the
   *newest* deposits. And **parking** a deposit removed it from every gauge and
   alert, while being the one state guaranteed to need a human.

The fixes are, respectively: independent passes with a per-job liveness
timestamp, one panic-recovering wrapper with a counter, and gauges published from
dedicated aggregate queries plus a parked pair of their own.

---

## 2. Job liveness — the signal that survives a stale gauge

| Metric | Type | Meaning |
|---|---|---|
| `tokamak_billing_job_last_success_timestamp_seconds{job}` | gauge | Unix time at which that job last completed a **clean** pass. |
| `tokamak_billing_job_panics_total{job}` | counter | Background cycles that panicked and were recovered. Never expected. |

`job` takes two families:

| Family | Labels | Cadence (default) | Stamps when |
|---|---|---|---|
| The **loops** | `inbox-drain` | 10s | the whole cycle returned no error |
| | `deposit-scan-short` | 60s | " |
| | `deposit-scan-full` | 15m | " (i.e. all four passes below succeeded) |
| | `auto-topup` | 30s | " |
| The **passes** inside the full sweep | `deposit-sweep` | 15m | that query answered and its gauges published |
| | `inbox-sweep` | 15m | " |
| | `dispute-sweep` | 15m | " |
| | `refund-order-sweep` | 15m | " |

Both families exist because, as of the independent-pass fix, "the cycle ran" and
"the dispute gauges are fresh" are different facts — and the second one is what an
operator needs when a gauge is holding a value.

### The alerts

```promql
# STALENESS — the 15-minute jobs.
# `max by (job)` is not optional: the work runs under a ShedLock lease, so on N
# replicas exactly one instance stamps per tick and the others are correctly
# idle. A per-instance rule pages for every replica that lost the race.
(time() - max by (job) (tokamak_billing_job_last_success_timestamp_seconds{job=~"deposit-sweep|inbox-sweep|dispute-sweep|refund-order-sweep|deposit-scan-full"})) > 3600
  for: 10m

# STALENESS — the fast loops (10s to 60s intervals).
(time() - max by (job) (tokamak_billing_job_last_success_timestamp_seconds{job=~"inbox-drain|deposit-scan-short|auto-topup"})) > 600
  for: 10m

# NEVER RAN. The series is ABSENT until the first clean pass, so the rules above
# cannot fire on it — absence has to be its own alert.
absent(tokamak_billing_job_last_success_timestamp_seconds{job="deposit-sweep"})
  for: 30m

# A RECOVERED PANIC. Any increment is a bug in this service.
increase(tokamak_billing_job_panics_total[15m]) > 0
```

The thresholds are deliberately many multiples of each job's interval: a lease
lost to a peer, a slow provider and a rolling restart all skip ticks legitimately.

**Do not** alert on `absent()` for `auto-topup` unless the deployment has the
saved-card ports (billing migrations 000012/000013). The loop is not started at
all when the store does not implement them, and the series is legitimately
missing.

### What to do

| Symptom | Read as | Action |
|---|---|---|
| One pass stale, siblings fresh | one broken query | The billing pod's log carries the reason: the loop logs `billing background job failed` with `job=`, and the full sweep logs a line per failed pass (`the deposit reconcile sweep failed; the remaining passes still ran`, `could not refresh the open-dispute gauges`, …). The other passes' gauges are current, so read them for blast radius. |
| Every job stale at once | the database, or the lease table | Check billing's `/readyz` and the `shedlock` table. Nothing in the deposit machinery is running: payments are not being reconciled and webhooks are not being applied, though nothing is being lost — the inbox and the sweep are both catch-up designs. |
| Stale with nothing in the log | the work is happening elsewhere, or nowhere | Confirm exactly one replica is winning the lease. `reconcile_sweeps_total{outcome="skipped_lock"}` rising on **every** replica with no other outcome anywhere is a lease nobody released. |
| `job_panics_total` rising | a poisoned row | The recovery log line is `PAGE: a billing background cycle panicked` and it carries the stack. The cycle was abandoned and the loop continues, so the row is still there and will be tried again on the next tick — the panic will repeat until the row is dealt with. |

---

## 3. Lock contention — a documented label that finally exists

| Metric | Type | Meaning |
|---|---|---|
| `tokamak_billing_reconcile_sweeps_total{kind,outcome}` | counter | One increment per sweep-cycle outcome. |

`outcome=skipped_lock` was documented from the start as the way to tell a sweep
that never wins its lease from a healthy one, and **nothing ever incremented
it**. It is now incremented by the loop wrapper for every job, so:

- `kind` takes the two sweep kinds (`short`, `full`) and `disputes` as before,
  **plus** `drain` and `auto-topup` — the loops that have no sweep kind of their
  own. Each loop uses one `kind` value for every outcome it records, so
  `sum by (kind)` stays meaningful.
- `outcome=gauge_error` is new: a pass whose gauge aggregate could not be read.
  The gauges then keep their previous values on purpose (§4), and §2's staleness
  signal is what says they are old.

```promql
# Lock contention is NORMAL on N replicas. What is not normal is a job that only
# ever skips: nobody is doing the work, and no other alert here fires on that.
sum by (kind) (increase(tokamak_billing_reconcile_sweeps_total{outcome="skipped_lock"}[1h]))
  > 0
  unless sum by (kind) (increase(tokamak_billing_reconcile_sweeps_total{outcome=~"ok|partial"}[1h])) > 0
```

Prefer §2's staleness rule as the page and treat this one as the explanation:
`skipped_lock` everywhere with no `ok` anywhere means a stale lease row, not a
broken query.

---

## 4. Nonterminal deposits — now an aggregate, and unknown is never zero

| Metric | Type | Meaning |
|---|---|---|
| `tokamak_billing_deposits_nonterminal` | gauge | Deposits the provider has not had its last word on. **No `LIMIT`.** Excludes parked and manually closed rows. |
| `tokamak_billing_deposits_oldest_nonterminal_age_seconds` | gauge | Age of the oldest such deposit, measured from `created_at` — how long a customer has been waiting. |

Both come from one aggregate query (`DepositGauges`), never from the sweep's page.
`RefundGauges` and `DisputeGauges` already answered their signals this way for the
same reason; this was the third and last one to do so.

```promql
# The age is what pages. The count alone cannot: ten young deposits are healthy
# and one three-day-old deposit is not.
tokamak_billing_deposits_oldest_nonterminal_age_seconds > 21600     # TOKAMAK_BILLING_STUCK_ALERT_HOURS
  and tokamak_billing_deposits_nonterminal > 0
  for: 15m
```

**A failed aggregate publishes nothing.** The gauges keep their last values, the
pass returns an error, and its `last_success_timestamp_seconds` therefore does not
advance. Publishing zeroes instead would silently resolve every
money-is-outstanding alert, which is indistinguishable from the problem being
fixed. The staleness signal in §2 is what makes the retained value safe: it is the
"something saying this figure is old" that a skipped write otherwise lacks.

> **Convention note — ratified, not accidental.** Core's outbox gauges answer the
> same question with a `-1` UNKNOWN sentinel (see `billing.md` §3.1 and the
> [settlement observability](./billing-settlement-observability.md) §1.1 table).
> Billing's deposit gauges answer it with a retained value plus the liveness
> timestamp in §2. The repo-wide rule is *unknown is never published as zero*;
> the marker follows from the liveness stamp. Billing stamps every pass, so a
> stale stamp already says "these figures are old" for every gauge the job owns,
> and a sentinel would put a negative age into rules written as `> N and count > 0`.
> Core's loops have no such stamp, so the series itself has to carry the marker.
> The two were reviewed together and deliberately left different; do not add a
> `-1` here or a skipped write there without changing both documents. Converging
> is only worth doing the day core gains a per-loop liveness stamp.

**What to do:** `GET /internal/v1/ops/deposits?min_age_seconds=21600` — the ops
listing is ordered **oldest-first**, which is the opposite of the sweep's backoff
order and is the ordering the symptom lives in. A nonterminal deposit is a payment
whose outcome we do not know yet; the sweep will keep asking, so age is the
signal, not depth.

---

## 5. Parked deposits — the queue nothing else counted

| Metric | Type | Meaning |
|---|---|---|
| `tokamak_billing_deposits_parked` | gauge | Deposits the machine handed to an operator and nobody has closed. No sweep will visit them again, by design. |
| `tokamak_billing_deposits_oldest_parked_age_seconds` | gauge | Seconds since the oldest still-parked deposit was **parked** — how long a payment has been waiting for a person. |

```promql
# Something is in the queue, and has been long enough not to be a blip.
tokamak_billing_deposits_parked > 0
  for: 15m
# Nobody has worked the queue in a day.
tokamak_billing_deposits_oldest_parked_age_seconds > 86400
  for: 15m
```

**Why the pair exists.** Parking takes a deposit out of every automatic sweep, and
that is correct: an alert that re-fires every fifteen minutes about a condition
only a human can change is an alert that gets filtered. But it also took the
deposit out of every *gauge*, so the one row guaranteed to need a person was the
one nothing counted — and `deposits_nonterminal` went **down** when a payment got
stuck. The two pairs (§4 and this one) **partition** the unfinished deposits, so
**both** have to be alerted on to cover the set: `nonterminal` is what the machine
is still working on, `parked` is what it has stopped working on. A manual close
takes a row off the parked gauge, which is what keeps it a queue rather than a
running total of everything that ever needed attention.

The **arrival** is still `tokamak_billing_checkout_redrives_parked_total` plus the
park's own log line; these gauges are the **standing depth**. Nothing logs per pass
about a parked deposit, deliberately.

**What to do:** `GET /internal/v1/ops/deposits` — the ops listing includes parked
rows (parking must not mean hiding) and puts `parked_at` and `park_reason` first.
Every automatic park happens to a deposit with **no recorded session**, so the
recovery is to find the session at Stripe (by customer, amount and time — a
crashed create may have left one whose response we lost) and offer it to
`POST /internal/v1/ops/deposits/{depositId}/reconcile` as `checkout_session_id`.
It is re-read through our own credential and must carry that deposit's product
binding before anything is written; any failure leaves the deposit parked, unbound
and uncredited. A **manual close is not payment recovery** — it credits nothing
and turns a recoverable payment into an abandoned one with paperwork.

### The customer sees it too

The caller-facing deposit view publishes `needs_attention` (always present) and
`needs_attention_since` (the park time). Without them a parked deposit rendered as
`pending` **forever**: a park is deliberately not a payment status — the provider
has said nothing, and what happened is that we stopped asking — so the derived
display status has no value for it. "Pending, and a machine is still working on
it" and "pending, and nothing will ever look at this again" were the same two
words, and the second one is somebody's money.

The park **reason** stays on the ops view. It is machine text about our own
idempotency window and provider bookkeeping, and the caller-facing view does not
publish the sweep's internals.

---

## 6. What `billing.md` still says

Two rows in `docs/reference/billing.md` predate this page and describe the old
behaviour. They are correct about what the metric is *for* and wrong about where
its number comes from; fix them the next time that file is open:

- §3.2's `tokamak_billing_deposits_nonterminal` /
  `..._oldest_nonterminal_age_seconds` rows should say the figures come from a
  dedicated aggregate rather than from the sweep's page, and that **parked
  deposits are excluded** and covered by §5 here.
- §3.4's `tokamak_billing_reconcile_sweeps_total{kind,outcome}` row should say
  that `skipped_lock` is now actually emitted (by the loop wrapper, for every
  job, so `kind` also takes `drain` and `auto-topup`), and that `gauge_error`
  exists.
