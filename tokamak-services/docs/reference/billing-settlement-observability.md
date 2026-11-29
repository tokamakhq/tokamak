# Billing settlement observability (core) — the signals and their alerts

Core's half of the money path: the settle transaction, the three C2 settlement
loops, and the AT-19 charge outbox. Billing's own deposit sweeps are the sibling
document, [billing-deposit-sweep-observability.md](./billing-deposit-sweep-observability.md);
the operator entry point for the whole subsystem is [billing.md](./billing.md).

**Two registries, so every rule must name the service.** Core's series are on
`tokamak-core:9091`, billing's on `tokamak-billing:9094`. One metric name appears
on both with a different label set — see the warning under §3.

> **Why this document exists.** Two real money defects were found in one session
> by driving a browser against a real stack: pay-as-you-go charged nothing
> (`SetResult` consumed the response body, so every non-streaming completion
> looked unevidenced), and saved-card purchases 404'd. **Neither would have paged
> anyone.** That is the finding. Everything below is the instrumentation that
> would have caught the first one, plus the two failure modes the instrumentation
> itself had.

---

## 1. The charge-outbox backlog, and why `-1` is a value

| Metric | Service | Meaning |
|---|---|---|
| `tokamak_billing_charge_outbox_pending` | core | Settlement resolutions committed in core and not yet delivered to billing. Each one is a customer hold still standing. |
| `tokamak_billing_charge_outbox_oldest_seconds` | core | Age of the oldest undelivered resolution. `0` when the outbox is empty. |
| `tokamak_billing_charge_outbox_dead_lettered` | core | Resolutions parked as undeliverable. Above zero needs an audited operator redrive. |

```promql
tokamak_billing_charge_outbox_pending >= 500                for: 10m   # throughput
tokamak_billing_charge_outbox_oldest_seconds >= 900         for: 5m    # one stuck row
tokamak_billing_charge_outbox_dead_lettered >= 1            for: 5m    # needs a human
```

Three series and not one, because they fail differently: ten thousand young rows
is a throughput problem, **one** three-hour-old row is a stuck resolution, and a
dead-letter depth above zero is money nobody is trying to deliver at all. An
alert on the count alone fires on the first and misses the other two.

### 1.1 `-1` means UNKNOWN, and it is never `0`

**A negative reading on any of the three is not a count. It means the query
behind that figure did not answer.**

It is published deliberately. These gauges used to be left at their **zero
value** when the count failed, so a single transient database error *silently
resolved every money-is-outstanding alert on the outbox*. A deployment holding a
thousand undelivered resolutions reported nothing pending, nothing old and
nothing dead-lettered — indistinguishable from a system that had finished its
work. The alarm went quiet at exactly the moment nobody could read the queue.
That is the worst available failure mode for a money gauge, and it was reachable
from one dropped connection.

All three figures are counts or ages, so they are non-negative by construction
and a negative value cannot be confused with a real one. The same convention
already governs `tokamak_billing_reconcile_inconsistent` (`-1` until the first
pass runs).

**Every "how much is outstanding" gauge follows it, not just the outbox
three.** `tokamak_billing_reconcile_undelivered`,
`tokamak_billing_attempts_uncertain` and `tokamak_billing_breaker_work_pending`
are `-1` at boot and `-1` on any pass that could not read them — a finalizer
sweep that fails to list its attempts, a breaker-work drain or depth read that
fails, and a pass that PANICS before it publishes, which the recovery path now
covers as well. Each loop publishes the sentinel from a deferred check rather
than from the error branch alone, so there is no exit from a pass that leaves a
gauge holding the previous pass's figure. Alert on `< 0 for 5m` for each of
them exactly as for the outbox figures below.

> **The repo-wide rule, and why the two services apply it differently.** The
> rule is *unknown is never published as zero*. How a series marks "unknown"
> follows from whether the job that writes it publishes a liveness stamp:
>
> | Process | Marker | Because |
> |---|---|---|
> | core (this document) | the series itself goes to `-1` | Core's settlement loops publish **no per-job liveness stamp**. A skipped write would therefore be indistinguishable from a healthy reading; the sentinel is the only in-band way to say "unmeasured". Every threshold rule carries `>= 0` as a consequence. |
> | billing ([deposit-sweep observability](./billing-deposit-sweep-observability.md) §2, §4) | the gauge **keeps its last value** and `tokamak_billing_job_last_success_timestamp_seconds{job}` stops advancing | Every billing pass stamps liveness on a clean run, so staleness is observable out of band for **all** of that job's gauges at once — including ones (an age, a distinct-wallet count) whose alert rules are `> N and count > 0` and would have to be rewritten around a sentinel. |
>
> This was reviewed and **ratified rather than converged**: switching core to the
> retained-value form would need a liveness stamp on each settlement loop and a
> rewrite of the `>= 0` rules above, and switching billing to `-1` would put a
> negative age into rules that compare ages. Neither buys anything the other
> marker does not already provide. What is forbidden is **mixing the two inside
> one process**: a rule author must be able to tell from the service which marker
> a series uses. A new core gauge whose query can fail uses `-1` and documents the
> `>= 0` guard; a new billing gauge skips the write and relies on its job's stamp.
> If core ever gains a per-loop liveness stamp, that is the moment to converge on
> the retained-value form — and to update both notes together.

**Skipping the write instead would not do.** The gauge would hold its last
*healthy* value with nothing anywhere saying it was stale, so "the outbox is
genuinely empty" and "nobody has been able to read it for an hour" would again
look identical on the dashboard. A sentinel is scrapable; a missing write is not.

The three are also `-1` **before the dispatcher's first pass**, so a scrape during
process start does not report an empty outbox either.

```promql
# Unknown-figure alerts. The backlog is not zero — it is unmeasured.
tokamak_billing_charge_outbox_pending < 0                   for: 5m
tokamak_billing_charge_outbox_oldest_seconds < 0            for: 5m
tokamak_billing_charge_outbox_dead_lettered < 0             for: 5m
```

**Write every threshold rule so a negative value cannot satisfy it.** The `>=`
forms above are safe. A `< N` or `== 0` rule on any of these series must carry
`>= 0` as well, or it fires on the sentinel and gets muted — which would
reintroduce the original defect through the alert file instead of the code.

**What to do when a `< 0` alert fires.** The depth is unknown, not zero: treat
the backlog as *at least* whatever the last good reading was. Grep core for the
event name, which names the figure and carries the driver error:

```
event=billing_charge_outbox_backlog_unreadable
figure=pending | oldest_pending_age | dead_lettered
```

Each figure is a separate query and **each is logged independently** — two
healthy readings alongside one failure is an ordinary result, and the log says
which one failed. Only the pending count used to be logged, so a failure of the
age or dead-letter query published a sentinel with no explanation anywhere. It is
almost always a database or connection-pool problem rather than a billing one;
fix that and the next pass (5s) republishes a real figure.

### 1.2 The dead-letter series has exactly one writer

`tokamak_billing_charge_outbox_dead_lettered` is written by the **dispatcher
only**. The reconciler used to publish it too — one gauge, two writers, on
different cadences (5s versus 60s behind a flag), so the value was whichever loop
ran last, and a reconciler pass whose own count came back stale could overwrite
the dispatcher's reading of a real backlog. The dispatcher owns it, and it is the
loop that is not optional.

The reconciler's own view of the depth is not lost: it rides on the pass log line
as `dead_lettered=`, which is what a cross-check from the other side should be —
not a gauge somebody else is already setting.

---

## 2. Settlement outcomes — is the platform actually charging for anything

This pair catches the failure mode nothing else here can see: a settlement that
is **correct, self-consistent, and wrong about the world**.

Under AT-39 a customer charge requires durable evidence attributable to the
serving provider, so a policy row that says CAPTURE with no rated figure is
*downgraded* to a RELEASE with the ceiling booked as platform exposure. That is
the right answer to missing evidence. It is also what a bug looks like when core
cannot read usage it was in fact sent — and the resolution row, the envelope and
the reconciler all agree with each other, because the record is internally
perfect. The reconciler calls it consistent, and it is.

That is precisely what shipped: resty's `SetResult` consumed the response body,
every successful non-streaming completion settled as
`RELEASE / no_provider_evidence`, and the platform served for free with
`loss_kind = EXPOSURE_ONLY` on every row until somebody drove a browser at a real
stack.

| Metric | Service | Meaning |
|---|---|---|
| `tokamak_billing_settlements_total{resolution,outcome,evidence_kind,downgraded}` | core | One increment per **committed** settlement. `downgraded="true"` is the platform stating it could not prove a charge. |
| `tokamak_billing_settled_charge_usd_total` | core | Sum of `customer_charge` over committed settlements, in USD. |
| `tokamak_billing_settlements_charge_without_usage_total{outcome}` | core | Committed settlements with a **positive** `customer_charge` and **nothing observed** in any priced unit — zero tokens, zero images, zero web searches. Expected to stay at zero. |

Both are written **after the settle transaction commits**, never inside it. A
counter lives in process memory and a transaction does not, so an increment
written inside would survive a rollback and leave a series claiming money moved
that no row supports — and reconciling the metric against the table would then
find a discrepancy that is purely an artefact of the metric. That spends the
credibility of the one number an operator has. The idempotent replay path
(`Stored: true`) emits nothing either: it settled nothing.

`settled_charge_usd_total` is denominated in the deployment's single configured
currency, which is USD. A multi-currency deployment needs a labelled sibling
rather than a re-reading of this series.

### 2.1 Cardinality

All four labels are closed build-time enums:

| Label | Values | Source |
|---|---|---|
| `resolution` | 3 | `billingcontract.AllSettlementResolutions()` |
| `outcome` | 7 | `billingsettle.AllOutcomes()` |
| `evidence_kind` | 4 | `AllEvidenceKinds()` (3) plus `unspecified` |
| `downgraded` | 2 | `true` / `false` |

168 series at most, and a test asserts the bound as arithmetic over the
enumerations themselves so that adding an outcome moves it rather than leaving a
stale number in a comment. Nothing per-request is on a label — subject, route,
provider, model and `release_reason` are on the log line instead.

`evidence_kind` is the kind **recorded on the resolution**, so a CAPTURE reads
`unspecified` (AT-19c: a capture makes no evidence statement) and a downgrade
reads `absent` or `partial`.

### 2.2 Not every downgrade is a defect — scope the alert by `outcome`

**This is the part to get right.** Four of the seven outcomes carry
`Chargeable: true`, so four can downgrade, and they do not mean the same thing:

| Outcome | Downgrade means | Verdict |
|---|---|---|
| `provider_success` | The provider served the **whole** request and reported nothing. | **Suspicious.** Either that provider never reports usage (rare, and flat per route) or core is failing to *read* usage it was sent. This is the shape of the shipped defect. |
| `client_disconnect` | The stream was cancelled or dropped and the provider's final usage frame never arrived. AT-21 settles independently of client delivery. | **Lawful, and routine.** Core settles on disconnect, so this is ordinary production traffic. |
| `provider_error_after_work` | The provider failed after doing work and reported nothing. | **Lawful.** Usage is often unavailable for the same reason the request failed. |
| `safety_kill_after_work` | We stopped the stream; usage was not obtainable. | **Lawful.** |

The other three outcomes (`provider_rejected_before_work`,
`local_policy_rejection`, `evidence_window_expired`) are not chargeable, so they
cannot downgrade at all.

**An alert on the unscoped downgrade ratio fires on every cancelled stream.**
Scope it:

```promql
# THE ANOMALY. A successful completion that cannot be charged.
  sum(rate(tokamak_billing_settlements_total{outcome="provider_success",downgraded="true"}[15m]))
/ sum(rate(tokamak_billing_settlements_total{outcome="provider_success"}[15m]))
  > 0.05                                                                   for: 15m

# THE COLLAPSE, which no ratio can catch. A bug that makes every request settle
# as a well-formed release leaves every ratio flat and the revenue at zero.
  rate(tokamak_billing_settled_charge_usd_total[30m]) == 0
and sum(rate(tokamak_billing_settlements_total{resolution="CAPTURE"}[30m])) == 0
and sum(rate(tokamak_billing_settlements_total[30m])) > 0                   for: 30m

# OPTIONAL, ticket not page. The lawful downgrades, as a trend. A step change on
# one provider is worth knowing about even when each instance is legitimate.
sum by (outcome, evidence_kind) (
  rate(tokamak_billing_settlements_total{downgraded="true",outcome!="provider_success"}[1h])
)

# THE OPPOSITE OF A DOWNGRADE: money moved against a settlement that observed
# nothing. Any increase is a page. Image generation does not reach this series —
# it carries its image count — so a hit is token figures lost between the
# producer and the settlement, or a rating that priced something the settlement
# did not record.
increase(tokamak_billing_settlements_charge_without_usage_total[15m]) > 0
```

The charge-without-usage line is emitted once per hit at Warn under
`event=billing_settlement_charge_without_usage`, carrying `execution_id`,
`billing_subject_id`, `route_producer`, `provider`, `outcome`, `resolution`,
`customer_charge` and `evidence_kind`. Read `route_producer` and `provider`
first: one route on one provider is a parser that lost a field; every route at
once is the settlement request assembly.

Both of the first two are needed. The ratio catches "captures are turning into
releases"; the collapse catches "nothing is being captured at all", including the
case where the downgrade path is not the one that broke.

**Do not** alert on `release_reason = "no_provider_evidence"` in the table
instead. It is not a reliable discriminator: a caller-supplied
`ReleaseReasonHint` wins over it, so a downgrade can carry any reason. The
`downgraded` label is the fact.

### 2.3 The log line

Emitted **once per committed settlement**, under one stable event name at both
levels, so a grep by event finds every downgrade and only the level varies:

```
event=billing_settlement_capture_downgraded   downgrade_expected=false   level=warn
event=billing_settlement_capture_downgraded   downgrade_expected=true    level=info
```

It carries `execution_id`, `billing_subject_id`, `route_producer`, `provider`,
`outcome`, `resolution`, `evidence_kind`, `release_reason`, `loss_kind`,
`authorized_amount` and `exposure_bound`.

`downgrade_expected` mirrors the table in §2.2, and the level follows it. Warn is
reserved for `provider_success` because warning on every cancelled stream is how
the downgrades that matter get buried — this codebase's own rule, stated for the
deposit grace window: *an alert that fires on the normal case is an alert that
gets muted.* Warn and not Error, because a downgrade is the **correct**
resolution of missing evidence and a provider that legitimately reports nothing
would page forever. The rate is the alert; the line is how you find the route.

**A log-based rule must key on the `event` field, not on the message text.**

### 2.4 What to do when the downgrade alert fires

1. Read the log line and take the `provider` and `route_producer`.
2. **One provider, one route, sustained** — core is failing to *read* the usage
   that provider sends, not the provider failing to send it. Compare the
   streaming and non-streaming paths for that provider: they parse usage
   separately and have diverged before, which is exactly how the shipped defect
   survived (the streaming path was correct). Every request on that route is
   being served for free until it is fixed.
3. **Spread across providers, starting at a deploy** — a change to a shared usage
   decoder or to the settlement request assembly. Check what that deploy touched
   under `internal/infra/inference/` and the handler tails.
4. **Low and flat on one provider** — probably real. Some providers return no
   usage on some request shapes. The exposure is recorded, not charged, and
   `loss_kind = EXPOSURE_ONLY` is the honest classification (AT-29 forbids
   aggregating an evidence-free ceiling as realized loss). Note the route and
   move on.
5. **On `client_disconnect` only** — not an incident. See §2.2.

**Do not** "fix" a downgrade by making the settlement capture without evidence.
AT-39's default rule is the whole point: a charge the platform cannot evidence is
a charge it cannot defend to the customer.

---

## 3. Settlement loop health — a loop that is alive and doing nothing

The three C2 settlement loops (charge dispatcher, finalizer, reconciler) plus the
breaker-work drain run **inside the process that serves gateway traffic**. An
unrecovered panic in one of their goroutines takes core down with every in-flight
request — because one settlement row was malformed. So each pass is wrapped: the
panic is recovered, the pass is abandoned, the loop keeps ticking. The work is
durable (the claim expires, the next tick retries), so nothing is lost by
skipping one pass.

What that recovery creates is a second failure mode: a loop that panics on
**every** pass is a total outage of settlement delivery wearing the costume of a
healthy process. `/healthz` is green, the goroutine is alive, and no money moves.
The counter is what makes that a number instead of an exercise in log archaeology.

| Metric | Service | Meaning |
|---|---|---|
| `tokamak_billing_settlement_job_panics_total{loop}` | core | Recovered settlement-loop panics. `loop` is one of `billing_charge_dispatcher`, `billing_settlement_finalizer`, `billing_breaker_work_drain`, `billing_settlement_reconciler`. |

> **Name collision, on purpose distinct.** This is **not**
> `tokamak_billing_job_panics_total{job}`, which is the *billing* service's
> counter for its deposit loops (see the sibling document). Different process,
> different registry, different label. Do not aggregate the two, and name the
> service in every rule.

```promql
# Any panic at all is a bug worth a ticket.
increase(tokamak_billing_settlement_job_panics_total[1h]) > 0

# A loop stuck on one poisoned row: panicking about once per interval, so money
# work has stopped for that loop. Page.
rate(tokamak_billing_settlement_job_panics_total[10m]) > 0.05              for: 10m
```

The breaker-work drain is counted as its own loop even though it shares the
finalizer's goroutine, for the same reason it already has its own deadline: the
settlements behind it are somebody else's held credit and must not queue behind
somebody's unreachable breaker store. A single guard on the sweep would recover
the panic and still skip every abandoned authorization that pass was going to
release.

**What to do.** Grep for the line:

```
PAGE: a billing settlement cycle panicked     loop=<name>   panics_total=<n>
```

It carries the panic value and a full stack that reaches the row-level call that
failed. Expect the cause to be **one** record: these loops are batch sweeps, so a
single malformed row stops the whole pass and the same row is re-read every
interval — which is why the rate is roughly one per interval rather than a burst.

The remedy depends on the loop. `billing_charge_dispatcher` is the only one with
an operator verb: `GET /v1/admin/billing/settlements/{execution_id}` to see why
the row stopped, then `POST .../repair` with
`{"action": "dead_letter", "reason": "..."}` to take the poisoned envelope out of
the pass. The finalizer, the reconciler and the breaker-work drain have **no such
verb** — a row that panics one of those needs the code fixed, and the panic value
plus the stack is what says which field was not what the code assumed. Do not
reach for SQL to clean up the row: a settlement resolution is immutable by trigger
(core migration `000060`), an attempt's fence token is what keeps two writers
apart, and a hand-edit leaves no audit row.

Cross-check with §1: a crash-looping dispatcher shows here as a panic rate **and**
in §1 as a rising `outbox_pending` with a growing `oldest_seconds`. Seeing only
one of the two means the other rule is misconfigured.

### 3.1 Shutdown

`Stop()` cancels the context every pass derives from, so a pass that begins after
shutdown starts aborts at once instead of running out its timeout — up to five
minutes on the finalizer. Before this, the pass contexts were rooted at
`context.Background()` and `Stop()` could not cancel them at all: a shutdown left
them running. If core starts taking minutes to exit, that wiring is the first
thing to check.

---

## 4. Negative catalog margin

For each committed `CAPTURE`, core compares the usage row's known
`provider_cost_usd` with the settlement's actual customer charge, using decimal
arithmetic. If the provider cost is higher, it increments:

| Metric | Meaning |
|---|---|
| `tokamak_billing_negative_margin_total` | Number of captures with negative catalog margin |
| `tokamak_billing_negative_margin_usd_total` | Approximate sum of their positive cost-minus-charge differences in USD |

Both counters have no per-request, model, tenant or provider labels. Comparisons
use the committed charge after ceiling capping, including a zero charge with
positive provider cost. A rollback or an idempotent settlement replay emits
nothing. Shadow observations, free/BYOK traffic, releases and unknown provider
costs are excluded. Missing cost is unknown, not evidence of profitable traffic.

The warning event `billing_settlement_negative_margin` carries `execution_id`,
`route_producer`, `provider`, `model`, `pricing_version`, `customer_charge`,
`provider_cost_usd` and `shortfall_usd`. Money in the log stays decimal text.
Prometheus converts the shortfall to float64 only for operational telemetry.
Neither counter is financial evidence or realized ledger loss: provider cost is
catalog-priced, and a committed resolution may still await delivery to billing.

The [alert rule](../../../infra/docker/tokamak/observability/rules/billing-margin.yml)
fires when the counter increases in a ten-minute window, grouped by cluster and
namespace. It has no additional pending interval, so a single observed event is
actionable. Inspect the warning's execution and pricing version, compare the
catalog's provider/customer prices and the authorization ceiling, then investigate
the settlement records. Do not automatically reprice or debit a customer based on
an alert. Normal release/loss and missing-evidence alerts remain separate.

The Docker monitoring profile loads this rule through `rule_files`. Operators on
other platforms must install the same rule into the deployment's rule manager and
route it through their Alertmanager; this repository's Compose setup provides
the firing alert in Prometheus but does not configure external notifications.
Before activating billing, verify both counter series are scraped and record a
synthetic firing test. Counters are process-local: a crash between commit and
observation/scrape can lose an event, and Prometheus `increase` needs a baseline
sample. Durable financial reconciliation remains the backstop.

Validate firing, expiry, reset and absent-series behavior from the repository root:

```bash
docker run --rm --entrypoint /bin/promtool \
  --mount type=bind,src="$PWD/infra/docker/tokamak/observability",dst=/work,readonly \
  --workdir /work/tests prom/prometheus:v3.13.2 \
  test rules billing-margin.test.yml
```

## 5. Known gaps

- **Closed: a settled row whose token figures were discarded.** Two halves,
  both landed. `commit.go` no longer overwrites the usage row's token columns
  from a report it did not rate — a refused or absent report keeps the figures
  the provider gave, and the usage-limit reservation is finalized at the
  headline pair rather than at zero. And `Observed` carries the image and
  web-search counts, which is what made the charge-without-usage detector in §2
  buildable without paging on every picture.
- **No dedicated gauge for reaper strands.** Unchanged by this work; see
  [billing.md](./billing.md) §3.3.
