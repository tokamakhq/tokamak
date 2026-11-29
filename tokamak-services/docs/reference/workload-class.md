# Workload class — `X-Tokamak-Workload-Class`

A request header a caller sets to say what **kind of work** a request was, so
analytics can compare cost per outcome across classes of work and not only
across models. Recorded on the usage fact (`token_usage.workload_class`,
migration `000090`), grouped in every analytics breakdown and activity split,
and open in vocabulary until the Tokenomics Foundation publishes the Big-T
taxonomy — at which point adopting it is a documentation change and a mapping
on the client, not a migration.

## Sending it

```
POST /v1/chat/completions
Authorization: Bearer sk_live_…
X-Tokamak-Workload-Class: agentic/code-review
```

Any of the three inference dialects (`/v1/chat/completions`, `/v1/messages`,
`/v1/responses`) and the image routes accept it. The body is forwarded to the
provider unchanged; the header is read by Tokamak and not forwarded.

Rules, enforced by the collector and pinned by the column's CHECK:

| Rule | Why |
|---|---|
| Lower-cased and trimmed | `Reasoning` and `reasoning` must not be two classes. |
| `^[a-z0-9][a-z0-9._:/-]{0,63}$` — at most 64 characters | Bounded, indexable, safe in a URL and a CSV. |
| Anything else is **dropped**, not rejected | The request still serves and meters; the class is NULL. A malformed tag must never fail an inference call or a usage batch. |
| Absent → NULL | Shown as "No workload class" in breakdowns. |

## The starter vocabulary

Until the Big-T tiers exist, this set covers most routing decisions and is what
the docs and examples use. It is a suggestion, not a validation list.

| Class | Use it for |
|---|---|
| `simple` | Single-turn lookups, classification, extraction, short rewrites. |
| `standard` | Ordinary chat and completion, moderate context. |
| `complex` | Long-context synthesis, multi-document reasoning. |
| `reasoning` | Requests that deliberately buy thinking tokens (extended reasoning, chain-of-thought). |
| `agentic` | Tool-using loops, multi-step tasks, coding agents. |

Sub-classes are yours: `agentic/code-review`, `standard/support-chat`,
`simple/embeddings-prep`. The breakdown groups on the exact string, so pick a
convention and keep it.

## When Big-T publishes

The Foundation's framework will classify "the token and related AI cost
complexity of workloads ahead of model routing". When its tiers are named,
either send them directly (`big-t:tier-2`) or keep your own classes and map
them in your reporting; the column does not care which. This page will be
updated with the mapping the day the tiers are published.

## Reading it back

- **Analytics** — every surface's *Breakdown* and *Activity → Split by* offer
  "Workload class". Rows read from the fact table for the window (same rule as
  reliability), so the figures are exact rather than rolled up. A class cannot
  be used as a *filter* on the rollup-backed totals, which is why the row is
  not clickable into a chip.
- **API** — `GET …/analytics/breakdown?by=workload_class` and
  `GET …/analytics/series?group_by=workload_class` on any analytics surface.
- **Per request** — `GET /v1/generation?id=<execution_id>` carries the class
  on the metering record (follow-up once the read model is regenerated).
- **FOCUS export** — appears under `Tags.workload_class` once the export and
  this column are both on `main`.

## What it is not

It is not a routing input. Tokamak does not pick a model from the class; the
class records what the caller said the work was, so the cost of that work can
be compared afterwards. Routing on it is exactly what the Big-T framework is
meant to standardise, and is deliberately left until it does.
