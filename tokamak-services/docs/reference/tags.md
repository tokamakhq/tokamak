# Tags — `X-Tokamak-Tag`

A request header a caller sets to **label** requests: an experiment, a task, a
batch, a dataset split. Recorded on the usage fact (`token_usage.tags`,
migration `000126`), available as the `tag` dimension in every analytics
breakdown and activity split, and carried on every data capture record
([data-capture.md](data-capture.md)) so captured traffic can be searched and
exported by tag.

Sibling of [workload-class.md](workload-class.md): workload class says what
*kind* of work a request was (one value); tags are free labels (many values).

## Sending it

```
POST /v1/messages
Authorization: Bearer sk_live_…
X-Tokamak-Tag: exp-42
X-Tokamak-Tag: task:pick-and-place, team:robotics
```

`tokamak launch <agent> --tag exp-42 --tag task:pick-and-place` sets it on every
inference call the launched agent makes (and on its OTLP exports as the
resource attribute `tokamak.tags`). `TOKAMAK_TAG=a,b` and the config field
`default_tags` (`tokamak config set-tag`) are the fallbacks, in that order.

`Tokamak-Tag` (no `X-` prefix) is accepted as an alias for one release.

## Rules

| Rule | Why |
|---|---|
| Repeatable; every occurrence is split on `,` | Clients that can set only one header value still send several tags. |
| Lower-cased and trimmed | `Exp-42` and `exp-42` must not be two tags. |
| `^[a-z0-9][a-z0-9._:/@-]{0,63}$` — at most 64 characters | Bounded, indexable, safe in a URL and a CSV. `key:value` is the convention, not a rule. |
| At most 16 per request, de-duplicated, sorted | Bounded row width; one stored order for the same set. |
| Anything else is **dropped**, not rejected | The request still serves and meters. The count of dropped values is kept on the data capture record (`tags_rejected`, so available only when data capture is on for the organization) so a client can see a tag never landed. |
| Absent → NULL | Shown as "Untagged" in breakdowns. |
| Stripped before the upstream hop | A provider never sees them (nor `X-Tokamak-Launch-Id` or `X-Tokamak-Capture`). |
| Union, never override | A data capture record carries the request's tags ∪ the organization's default capture tags; `token_usage.tags` keeps the request's own tags. Request tags come first; the defaults fill the remaining slots up to 16, so a default never displaces a request tag. |

## Analytics

`by=tag` on any analytics breakdown or grouped series reads the fact table
(like `workload_class`), so it is bounded to the raw-scan window. A request
carrying two tags counts under **both**: tag rows are a lens, they do not sum
to the scope total.

`tag=<tag>` **filters** every analytics read (summary, series, breakdowns,
reliability, cost to serve, requests, export) to the requests carrying that
tag; `tag=none` selects untagged requests. One tag per query.

| Rule | Why |
|---|---|
| Normalised like ingest (`usagemeta.NormalizeTag`); a value that is not a tag is a 400 | `Exp-42` finds the rows stored as `exp-42`; a typo never silently matches nothing. |
| Fact-table read, windows up to 92 days (`MaxReliabilitySpan`), like `agent_id` | No rollup carries tags; the 400 names the bound. The UI skips the reads past it and offers "Use last 90 days". |
| Predicate `tags @> ARRAY[$tag]`, untagged `tags IS NULL` | Containment, so a GIN index could serve it if one is ever built `CONCURRENTLY` (000129); there is none today. |
| Narrows inside the surface's scope, never widens it | Accepted on the me, team, organization (admin and member) and platform surfaces — every surface that offers `by=tag`. |
| `by=tag` under `tag=X` lists X's co-occurring tags | The filter is on the request; the breakdown unnests the matching requests' tags, so X itself is 100%. |
| Refused where the data has no tags | Value (outcomes), client sessions and Insights digests return 400; the Tools report keeps inference rows and marks client activity unavailable. |

Request rows (`/requests`) carry `tags`. Only the request's own tags are
filterable: an organization's data capture **default tags** are added to
capture records, never to `token_usage`, so they are not an analytics filter.

## Governance

Tags are labels. They are never authorization, routing or pricing inputs, and
they never grant scope. A caller can put any value in them; treat them as
caller-declared.

They reach quota in exactly one place: a budget on one of the organization's
agents may require tags and give each value of a tag key its own allowance
([agent budgets by request tag](../architecture/usage-budgets.md#agent-budgets-by-request-tag)).
That applies only to requests on that agent's keys, recognised from the signed
service-account claim, and only narrows: every other budget still applies, so a
tag never lets anyone spend more. On every other key and budget, tags stay
labels. Budget admission reads the raw header without the 16-tag cap, and a
blocking per-tag budget refuses a request without exactly one well-formed value
of its key (400 `budget_tag_required`) instead of dropping the tag.
