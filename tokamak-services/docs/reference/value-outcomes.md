# Value — linking AI spend to what it produced

Tokamak meters cost precisely. Until now it had no record of what the spend
*bought*. The Tokenomics Foundation's first roadmap item is to define "value"
and link token spend to business outcomes; this surface is Tokamak's half of
that link.

An **outcome** is a business event your own tooling reports — a merged pull
request, a closed ticket, a completed agent task, a deploy — together with the
generations that produced it (their `execution_id`s) or the window of usage
that did. Tokamak attributes the metered spend to the outcome when it is
reported and stores it. The analytics **Value** view then answers:

- **Spend per outcome** — the window's whole metered spend ÷ outcomes.
- **Cost per KLOC** — spend ÷ thousands of lines changed, when the reports
  carry `loc_added`/`loc_deleted`.
- **Attributed share** — how much of the window's spend a reported outcome
  explains at all.
- The same figures **by kind** and **by workload class**, so "what does a
  merged PR cost" and "what does a tier-3 task cost" are both one row.

```
POST /v1/outcomes                         report one (idempotent on external_id)
GET  /v1/outcomes                         the credential's own reports
GET  {surface}/analytics/value            the value view at every analytics scope
```

The surfaces are the analytics family's: `/v1/usage/me/analytics/value` (your
own spend), `/v1/usage/teams/:teamId/analytics/value`,
`/v1/usage/active-org/analytics/value` (member view of the home org),
`/v1/admin/active-org/usage/analytics/value` (org admin),
`/v1/admin/analytics/value` (platform). Each carries its level's gate; the
value view adds no new permission. The consoles show it as the **Value** tab of
every analytics page.

## Reporting an outcome

```bash
curl -sS -X POST https://gateway.example.com/v1/outcomes \
  -H "Authorization: Bearer $TOKAMAK_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "kind": "pr_merged",
    "source": "github_action",
    "external_id": "github:acme/router#165",
    "repo": "acme/router",
    "ref": "refs/pull/123/merge",
    "title": "feat(core,analytics): FOCUS 1.2 export",
    "url": "#165",
    "metrics": { "loc_added": 1200, "loc_deleted": 80, "files_changed": 23, "tests_added": 9 },
    "execution_ids": ["6c2f9b84-5d31-4e70-bf16-83a4c9e07d52", "0b7d3a15-4e28-49c6-9f03-2d61b8a5e7c4"],
    "occurred_at": "2026-09-05T10:41:00Z"
  }'
```

`201` with `{"data": {…outcome…}, "created": true}`; a repeated report of the
same `(kind, external_id)` answers `200` with `"created": false` and the row
updated in place.

| Field | Meaning |
|---|---|
| `kind` | required; lower snake case up to 32 chars. Documented kinds: `pr_merged`, `commit`, `task_completed`, `ticket_closed`, `review_completed`, `deploy`, `custom`. Any other name matching the shape is accepted and shown as is. |
| `source` | who reported: `github_action`, `gitlab_ci`, `cli`, `api` (default). |
| `external_id` | the idempotency key inside `(organization, kind)`: `github:owner/repo#165`, `jira:PROJ-42`, a task id. Omit it and every report appends. |
| `repo`, `ref`, `title`, `url` | display metadata (≤ 256/256/512/1024 chars; `url` must be http(s)). |
| `workload_class` | optional Big-T alignment tag, same shape as the `X-Tokamak-Workload-Class` request header (`^[a-z0-9][a-z0-9._:/-]{0,63}$`). Lets the value view compare cost per outcome across workload classes. |
| `metrics` | a flat object of numbers, ≤ 32 keys, keys `^[a-z][a-z0-9_]{0,63}$`. See the vocabulary below. |
| `execution_ids` | ≤ 500 UUIDs — the `execution_id` of every inference response (also the `X-Tokamak-Execution-Id` header). **Preferred linkage.** |
| `window` | `{"start": …, "end": …}` RFC 3339, ≤ 31 days: the reporter's own usage in that interval. For tooling that did not keep execution ids. |
| `occurred_at` | defaults to now; may not be in the future. |

**Identity comes from the credential, never the body.** The organization,
team, user and API key stored on the outcome are the signed principal's. A
report can name neither an organization nor a team; `organization_id` and the
like in the body are ignored. The team is the credential's container (a
service-account key's team, a personal key's default team) — the only team
attribution usage metering itself trusts.

### Attribution

| Linkage | What is summed | Bounds |
|---|---|---|
| `execution_ids` | `estimated_cost_usd`, `total_tokens` and the row count of `token_usage` rows with those `execution_id`s **in the reporter's organization** | rows between 31 days before `occurred_at` and one day after it. Executions outside that lookback are not attributed. |
| `window` | the reporter's own rows — by `api_key_id` when the reporter is a key, else by `user_id` — in `[start, end)` | the window, ≤ 31 days |
| none | nothing; the outcome counts but its cost is unknown | — |

The result is stored as `attribution` (`executions` / `window` / `none`),
`attributed_cost_usd`, `attributed_tokens`, `attributed_requests`. It is
computed **once, at report time**; a later re-price of usage does not revise
it (re-report to recompute — the upsert replaces the attribution).

Two reports naming overlapping executions each attribute the full cost of the
overlap. The value view's `attributed_share` can therefore exceed 1 if
reporters double-count; keep one report per unit of work.

### Metrics vocabulary

Any numeric key is stored and summed; these are the ones the console labels:

| Key | Meaning |
|---|---|
| `loc_added`, `loc_deleted` | lines changed; together they are the KLOC divisor |
| `files_changed` | files touched |
| `tests_added` | new test cases |
| `review_comments` | comments the change drew |
| `quality_score` | 0–100, your own gate's verdict (lint/coverage/complexity composite) |
| `story_points`, `tickets` | planning units closed |
| `duration_s` | wall-clock time of the task |

The value view returns the **sum** of every key over the window as `metrics`,
so `cost per test added` or `spend per story point` is one division away.

## The value view

```
GET /v1/admin/active-org/usage/analytics/value?start_date=2026-09-01&end_date=2026-09-30[&team_id=…&user_id=…&api_key_id=…]
```

```json
{
  "period": {"start_date": "2026-09-01T00:00:00Z", "end_date": "2026-09-30T23:59:59Z"},
  "spend":  {"request_count": 4812, "total_tokens": 61230044, "estimated_cost_usd": "184.2201"},
  "outcomes": {
    "count": 23, "attributed": 19,
    "attributed_cost_usd": "121.90", "attributed_tokens": 40120033, "attributed_requests": 3104,
    "attributed_share": "0.661700",
    "spend_per_outcome": "8.009570",
    "lines_changed": 18420, "spend_per_kloc": "10.001091"
  },
  "previous_spend": {…}, "previous_outcomes": {…},
  "by_kind": [
    {"key": "pr_merged", "count": 14, "attributed_cost_usd": "98.10", "lines_changed": 18420, "cost_per_outcome": "7.007143", "cost_per_kloc": "5.325732"},
    {"key": "ticket_closed", "count": 9, "attributed_cost_usd": "23.80", "cost_per_outcome": "2.644444", "cost_per_kloc": null}
  ],
  "by_workload_class": [ {"key": "t3", …} ],
  "metrics": {"loc_added": 15200, "loc_deleted": 3220, "tests_added": 61},
  "recent": [ {…outcome…} ]
}
```

- `spend_per_outcome` and `spend_per_kloc` divide the window's **whole** spend
  (the same figure as the summary tile), not only the attributed part: the
  question is "what did the month buy", and unattributed spend is still part of
  the bill.
- `cost_per_outcome` / `cost_per_kloc` inside `by_kind` divide that kind's
  **attributed** cost, so kinds are comparable with each other.
- A ratio whose divisor is zero is `null`, never `0`.
- `previous_*` are the same figures for the preceding window of equal length,
  for the deltas the console shows.
- Filters: the surface's `team_id`, `user_id`, `api_key_id` and (platform)
  `organization_id` narrow both spend and outcomes. `model` and `provider`
  are **refused (400)**: an outcome is produced by a workflow, not one model.

## GitHub Action

Report every merged pull request with its diff size. Store an inference key
of the team as `TOKAMAK_API_KEY`; the Action runs on the same key the agents
used, so the outcome lands in that team.

```yaml
# .github/workflows/tokamak-outcome.yml
name: Report merged PR to Tokamak
on:
  pull_request:
    types: [closed]
jobs:
  report:
    if: github.event.pull_request.merged == true
    runs-on: ubuntu-latest
    steps:
      - name: Report the outcome
        env:
          TOKAMAK_API_KEY: ${{ secrets.TOKAMAK_API_KEY }}
          TOKAMAK_URL: https://gateway.example.com
          PR: ${{ toJson(github.event.pull_request) }}
        run: |
          body=$(jq -n --argjson pr "$PR" --arg repo "$GITHUB_REPOSITORY" '{
            kind: "pr_merged",
            source: "github_action",
            external_id: ("github:" + $repo + "#" + ($pr.number|tostring)),
            repo: $repo,
            ref: $pr.merge_commit_sha,
            title: $pr.title,
            url: $pr.html_url,
            occurred_at: $pr.merged_at,
            metrics: { loc_added: $pr.additions, loc_deleted: $pr.deletions, files_changed: $pr.changed_files, review_comments: $pr.review_comments },
            window: { start: $pr.created_at, end: $pr.merged_at }
          }')
          curl -sS --fail -X POST "$TOKAMAK_URL/v1/outcomes" \
            -H "Authorization: Bearer $TOKAMAK_API_KEY" \
            -H "Content-Type: application/json" \
            -d "$body"
```

The window linkage attributes the key's usage between the PR's opening and its
merge. When your agent keeps the `execution_id`s it received (the Tokamak CLI
and the OpenAI-compatible SDKs expose them on every response), pass those as
`execution_ids` instead for exact attribution — and drop `window`, since a
report carries one linkage.

## Reading your own reports

```
GET /v1/outcomes?start_date=2026-09-01&end_date=2026-09-30&kind=pr_merged&limit=50&offset=0
```

Lists the outcomes this credential reported — the key's when called with an
API key, the user's when called with a session — newest first, `{"data": [...],
"total": n, "limit": …, "offset": …}`. Org-wide reading is the value view.

## What it deliberately does not do

- **It is not a column on `token_usage`.** The rollups' conflict keys are
  frozen, and a usage row cannot know at write time which future outcome it
  belongs to. `usage_outcomes` is a separate fact with its
  own indexes; the value view joins nothing on the hot path.
- **It does not infer outcomes.** Tokamak will not guess from a `client_name`
  or a header that something was merged; the reporter states it. The GitHub
  Action above is the reference reporter; a `tokamak outcome record` CLI
  command is the planned follow-up.
- **It does not re-attribute.** Attribution is a snapshot at report time.
- **Members see their own value; admins see the organization's.** The same
  scope walls as the rest of the analytics family.

## Schema

`usage_outcomes` (000091): `organization_id`, `team_id`, `user_id`,
`api_key_id`, `kind`, `source`, `external_id`, `repo`, `ref`, `title`, `url`,
`workload_class`, `metrics jsonb`, `execution_ids uuid[]`, `window_start`,
`window_end`, `attribution`, `attributed_cost_usd numeric(24,12)`,
`attributed_tokens`, `attributed_requests`, `occurred_at`, `created_at`,
`updated_at`. Unique partial index on `(organization_id, kind, external_id)
WHERE external_id IS NOT NULL`; CHECK constraints mirror the API's shape rules
so a bypassing writer cannot store what the API refuses.
