# Customer usage budgets

The customer app's **Budgets & limits** workspace manages the acting organization's usage policies. Budget headroom is not wallet credit. A team shares its organization's wallet; assigning a team budget neither funds it nor moves money.

## Authority and attribution

`org.usage_limits.manage` gates both gateway and core management routes under `/v1/admin/active-org/usage-limits`. Owner, administrator and billing administrator have this permission in the fixed role catalog. Team standing alone does not grant budget management. Ordinary members use their own applicable-limit status endpoint.

Organization policies target the acting organization. New member and team policies carry an immutable `organization_id` anchor. The target must belong to that organization; foreign targets and legacy global member policies cannot be managed through tenant routes. Legacy global member policies remain enforced across organizations and are platform-managed.

Team budgets apply only to requests whose verified credential principal carries that team and organization. Current team membership alone does not attribute requests. A caller cannot nominate a team using a query parameter or an untrusted header. Team and organization budgets use one shared allocation by default, or give each member an individual allowance of the same size (`allocation = per_user`, keyed on the request's user).

The creation forms ask for the team as a cascade after the payer, and only within it: the web dialog loads the payer organization's teams whenever the payer changes, `tokamak auth` offers them after the organization is resolved, and the CLI approval page offers them for the organization being approved. One team is taken as the default without a prompt; several are presented as a choice the form leaves unmade rather than guessed, because the value cannot be edited afterwards; none skips the question. Choosing no team remains available everywhere.

Personal inference keys can select an immutable `default_team_id` at creation, alongside an explicit payer organization. This is attribution on a user-owned key, distinct from service-account ownership's `team_id`. Auth requires a live same-organization membership with `team.view` at creation and on every authentication. Removing membership refuses that key with `default_team_unavailable`; it never drops attribution and escapes a team budget. Rejoining restores eligibility if the key is otherwise active. Personal credentials must not be shared with teammates. Machine-account key issuance is not part of this customer flow.

A personal inference key created **without** a default team is not left unattributed. On every authentication auth derives its team as the owner's lowest-numbered team in the key's own organization, under the same membership and `team.view` predicates an explicit team must satisfy. The derivation is read-side only — `api_keys` is never written, so no existing key is reissued — and it is pinned to the key's organization, never to the owner's active organization, so a member of teams in two organizations cannot have one organization's key attributed to the other's team. Because nothing was promised at creation, the semantics differ from an explicit team in one deliberate way: when the derived team's grant disappears, attribution moves (to the next team, or to unattributed) instead of refusing the key. Only keys that could have carried an explicit team (`ck_api_keys_default_team`) derive one; management keys and service-account keys stay unattributed.

**Derivation is attribution and therefore enforcement.** The team reaches core in the signed delegation claim, and core selects a team rate-limit bucket and any shared team budget from it — so a legacy key whose owner is on a team with a blocking team budget begins consuming that shared allocation, and can be refused with 429, with no change to the key itself. That is the intended effect of reporting team usage at all, but it is a deploy-time behaviour change for live credentials and worth knowing before the first backfill.

**It applies only to keys that predate the question.** Every creation path now asks for a team, and "no team attribution" is one of the answers; deriving one anyway would override an explicit choice — and, per the paragraph above, opt the key into an allocation its owner declined. Auth migration `000030` records the instant each database gained the question in `rbac_meta.team_derivation_cutoff`, and only keys created before it derive. A NULL `default_team_id` therefore means "nobody asked" on an older key and "the owner said no" on a newer one.

**Key listings report both the stored team and the attributed one.** `GET /auth/api-keys` returns `default_team_id` as persisted — the immutable column a re-issue would carry — and, alongside it, `attributed_team_id`: the team the next request will actually carry, computed on every read by the same expression `ValidateAPIKey` puts in the delegation claim (`attributedTeamSQL`). The two are equal for a key whose owner chose a team; a legacy key that derives shows an attributed team with no stored one, and the customer key list names it as derived from current membership rather than fixed; an unattributed key reports neither. The agent views still return only the stored column.

Auth migration `000025_personal_key_default_team` adds the nullable field and immutable constraint. Deploy auth and gateway together: gateway transfers the verified attribution into the signed core principal. Keys without a stored default team are covered by the derivation described above rather than left unattributed; auth migration `000030` records the instant that derivation stops applying, so a key created after the creation forms began asking keeps the answer its owner gave. Downgrade refuses while any attributed key exists, including revoked keys, rather than erasing the binding.

`GET /workspace` returns the server-asserted organization, managed policies, current windows, minimal member/team names and inherited read-only policies. It does not expose member email, role management or contact details to billing administrators. Customer reads and writes carry `expected_organization_id`; a switched context returns 409 instead of applying a stale draft to the new organization.

## Periods and enforcement

- **Fixed duration:** the first matching request opens a window lasting the configured seconds. Thirty days remains exactly thirty days.
- **Calendar month, week, quarter and year:** boundaries are 00:00 on the first day of the month, the Monday, January/April/July/October 1st, or January 1st, **in the budget's time zone**. Month length, leap years and daylight-saving days use calendar arithmetic. The first partial period receives the full configured allowance.
- **Rolling N days** (`rolling`, 1–90 days): the trailing N local days, today included. Usage is kept as one window row per local calendar day (a *bucket*); a check sums the buckets inside the range, and at local midnight the oldest day's settled spend is released. Nothing is recomputed from raw usage. A day with a daylight-saving change is still exactly one bucket.
- **Date range** (`date_range`): one window from `starts_at` to `ends_at`. Outside that range the budget matches no request — it neither counts nor blocks — and it never renews.
- **Time zone.** Every budget stores an IANA zone (`time_zone`), UTC by default, so every budget written before core migration `000123` keeps its exact UTC bounds. The organization's `budget_time_zone` (set through `PUT /v1/admin/active-org/usage-limits/settings`) is only the default the form offers: changing it never moves an existing budget.
- Editing a period does not rewrite an open window. That window retains its original end; the new period applies when the next window opens.
- A policy without a current window is shown separately from an absent policy or a failed read.

Every matching policy participates in admission. A blocking budget refuses a request when its reservation would exceed a configured dimension. Track-only policies record usage and do not send notifications or refuse requests. Different period kinds are independent constraints, and so are the same calendar kind in two zones, two rolling lengths or two date ranges; a calendar month is never converted into an invented number of seconds for rate comparison. A parent clamps a child only when its model set covers the child's (a vendor pattern covers a model-line pattern, which covers an id in it). Explanations keep blocking/tracking and shared/per-member constraints distinct.

Write-time hierarchy checks reject a new or edited child above a comparable parent with a structured 422 error. Tightening a parent warns about existing descendants without rewriting them; runtime enforcement still applies the parent. The editor retains answers, identifies the affected field and previews other applicable policies while excluding the old version of the edited policy. Preview exclusion never changes admission or write-time validation.

## Model sets

A budget may be limited to a set of models: exact catalog public ids (`model_ids`) and prefix patterns with a trailing `*` (`model_patterns`, for example `anthropic/claude-opus-*` or `openai/*`). Both are validated against the catalog when the set is written: an id must be a catalog public id or a published alias — an alias is stored as the model it names — and a pattern must match at least one catalog model. Anything else is refused with 422 `unknown_model` and the offending entries. A model that later leaves the catalog simply stops matching; an edit that does not touch the set does not re-validate it.

Admission matches the request's canonical model: handlers resolve an alias, and `tokamak/auto` resolves to the routed model, before the limit reservation. A request whose model is outside a budget's set is not checked or charged there; it falls through to every other budget that applies. Budgets are never allow-lists; model access belongs to access policies.

Patterns replace the catalog's `family` field for this purpose: `family` is empty for most catalog rows and inconsistent where set, and the provider row is the same router for nearly every model, so neither can say "Opus" or "every OpenAI model". A pattern also covers a model added after the budget was written. The legacy free-text `model` column still works for budgets that do not use a set; a budget may not use both.

## Agent budgets by request tag

An organization can budget one of its **agents** (service accounts, [agents](../reference/agents.md)): `scope_kind = agent`, `scope_id` the agent's backing principal (`principal_user_id` on the agent list) and `organization_id` the organization. Such a budget binds only requests made on that agent's keys, in that organization. Core recognises them from the gateway-signed `tokamak.principal.service_account_id` claim, never from a header.

An agent budget is the one place request tags (`X-Tokamak-Tag`, [tags](../reference/tags.md)) reach admission. It is for a server that holds an agent key on behalf of its own users, such as a public page served through `drive-api`:

| Field | Meaning |
|---|---|
| `tag_match` (≤ 8 tags) | The budget applies only when the request carries every listed tag (`tier:guest`). Empty applies to all of the agent's traffic. |
| `allocation = per_tag`, `tag_key` | Every value of `<tag_key>:` gets its own allowance of the configured size: `tag_key = user` keeps one window per `user:u_1`, `user:g_7`, … (subject key `tag:user:u_1`). |
| `allocation = shared` | One pool for every matching request. `per_user` is refused: an agent is one principal. |

Example: an agent cap of $150 a day, a shared `tier:guest` pool of $5 a day, a per-guest allowance of $0.25 a day on `tier:guest` + `per_tag user`, and a per-client allowance on `tier:client` + `per_tag user`. The caller sends `X-Tokamak-Tag: app:drive,tier:guest,user:g_<stable-id>`.

Rules that keep tags from widening anything:

- **Only narrowing.** Every other budget the request matches — the agent's own broader ones, the organization's and the platform's — still applies, min-wins. A wrong or forged tag moves spend between the agent's own allowances; it never lets the agent spend more. Write-time clamping treats an agent budget with fewer required tags (or the same tags, over a per-tag child) as its parent, and organization and platform budgets clamp every agent budget whatever their allocation.
- **Exactly one value.** A *blocking* per-tag budget that applies to a request must find exactly one well-formed `<tag_key>:<value>` tag. None, two, or a malformed one (for example `user:G C`) is refused with **400 `budget_tag_required`** and a `budget` object naming the policy, `tag_key` and `reason` (`missing`, `ambiguous`, `malformed`), with no `Retry-After`: the request is wrong, waiting will not help. A request that dropped or mangled its tag is never admitted into the shared pools instead. A track-only per-tag budget simply does not count a request it cannot place.
- **No cap on budget tags.** Tags for a budget are read from the raw header without the 16-label cap of the analytics path, so a key that sorts late is never dropped. Only the request's own tags count; data capture default tags never reach admission.
- **Labels everywhere else.** `tag_match`, `tag_key` and `per_tag` are refused on every other scope (validation and database constraints), and a request on a personal key never matches an agent budget whatever tags it sends.

A blocking refusal from an agent budget is the ordinary 429 `usage_limit_exceeded` with its `budget` object; a 402 means the organization's wallet, not an allowance, is exhausted.

**Target check.** Agents have no membership row in core, so the organization and platform write routes check the target against auth's service-principal directory (`GET /api/auth/internal/users/service-principal-names`, which now reports each agent's `organization_id` and `deleted`). An unknown, deleted or foreign agent is out of scope (403 on the organization routes, 400 on the platform routes); an unreachable directory refuses rather than admits. The customer form lists the organization's agents from `GET /auth/service-accounts`.

**Visibility and alerts.** The workspace names budgeted agents among its targets and reports per-tag rows like per-member ones, limited to the 100 heaviest values per budget (admission keeps every value's window). Per-tag budgets never send threshold alerts — an allowance there belongs to one of the agent's own users, of whom there may be thousands — so alerts belong on the agent's shared budgets. A value's window row is created on its first request; plan retention for agents with many end users.

`migration_000148_test.go` covers the constraints, the downgrade refusal and the whole admission shape against PostgreSQL (per-guest isolation, the shared guest pool, clients outside it, missing/ambiguous/malformed refusals, personal-key requests untouched, track-only per-tag, workspace rows). Domain, handler and guard tests cover validation, clamping, containment and the 400 rendering.

## Alerts, headers and member visibility

**Threshold alerts.** Each budget lists the percentages it alerts at (`alert_thresholds`, 50/80/100 by default, empty for none). A budget with several limits is as far along as its furthest dimension. Settlement decides crossings on settled usage, inside the settlement transaction: a crossing writes one `budget_events` row — unique per budget, subject, period and threshold, so however many requests settle past 80 % it is announced once, and a replayed settlement writes nothing — and a `notification_outbox` row. For a rolling budget the period that keys an alert is the local day, so a budget that falls back below a threshold as old days are released and crosses it again alerts again, at most daily. Track-only budgets alert exactly like blocking ones; that is what "track only" is for.

The `budget-alerts` job drains the outbox every `TOKAMAK_NOTIFICATION_DISPATCH_INTERVAL` (30 s). It leases rows with `FOR UPDATE SKIP LOCKED`, so every core pod may run it. Recipients are the organization's owners, administrators and billing administrators, plus the members the budget binds: the member of a personal or per-member allowance, or the members of a team (capped at 50). A whole-organization shared budget is announced to its managers only. Email goes through `TOKAMAK_NOTIFICATION_SMTP_*` (STARTTLS required unless explicitly relaxed; credentials only over TLS). Every attempt is written to `notification_deliveries` — `sent`, `failed` (retried with backoff up to six attempts, only to the addresses not yet reached) or `skipped` when no SMTP host is configured — and `GET /v1/admin/active-org/usage-limits/policies/{policyId}/events` returns each event with its delivery log. The same outbox is meant to carry the other channels of the notification design.

**Response headers.** A request admitted while a blocking USD budget applies carries `X-Tokamak-Budget-Remaining` (the tightest such budget's remaining USD after this request's own reservation, six decimals) and `X-Tokamak-Budget-Reset` (RFC 3339: the period end, or for a rolling budget the next local midnight). They are set at admission, before the first byte, so streamed responses carry them, and the gateway exposes them to browsers. A refusal's 429 body gains a `budget` object naming the refusing budget, its period kind, mode, reset and remaining USD.

**Member view.** `GET /v1/usage/limits/mine` lists every budget that can apply to the caller in the organization: its caps, each team they belong to (with the note that a team budget binds only requests from keys attributed to that team) and their own, with used, reserved, remaining, period and next release, plus the caller's own settled spend in each (`your_spend_usd`). It never shows another member's spend. `GET .../policies/{policyId}/breakdown` gives budget administrators the current period's spend by member and by model. Both come from the budget's own finalized reservations joined to the usage rows that carried them (`token_usage.usage_limit_reservation_group_id`), so they are exactly what the budget counted.

## Reservations, money and reset

With priced credit admission, the budget reservation uses the exact quoted ceiling. The billing-disabled path uses the router's existing cost estimate. Settlement replaces estimates with actual usage in the original window, including settlement after a calendar rollover. Actual cost may exceed an estimate; a budget is an admission control, not a guarantee of an exact final bill. Duplicate settlement and cancellation remain idempotent.

Configured USD policy amounts retain six decimal places and the existing range. Core migration `000092_scoped_calendar_budgets` widens monetary window and reservation counters to twelve decimal places so small quoted and settled costs are retained. Wallet money and credit authorization use their existing typed operations independently.

Reset ends a selected usage window, releases its usage-limit reservations and cancels those reservation records. It does not refund or change wallet credit, undo historical usage, or cancel upstream work. The next matching request receives a fresh allowance; for a calendar policy it still ends at the next boundary in the budget's zone. Resetting any bucket of a rolling budget resets the whole trailing range. The UI requires review because this can permit additional usage during the same period.

**Extend** adds USD to one open window: `usage_limit_windows.extra_cost_usd`. Admission, the remaining-budget header, the 429 body and threshold alerts all compare against `limit_usd + extra_cost_usd` for that window (`usagelimits.WithWindowExtra`); the next window starts from the plain limit, and no other subject's window changes. Only a USD budget with a fixed, calendar or date-range period can be extended — a rolling budget's limit is a sum over day buckets, so "this window" is not a unit and the server answers 409 (reset it instead). Extending a closed or reset window is also 409. An extension takes the same per-policy, per-subject advisory lock admission takes before it reads a window, so a concurrent request sees either the old limit or the new one. The amount must be positive with at most six decimals, and the extended limit must stay below the largest `limit_usd` a policy may hold.

Every extend and every reset made through the organization surface is logged in `usage_limit_window_adjustments` (policy, window, subject, kind, amount, optional note up to 500 characters, author, time) and listed newest first by `GET /v1/admin/active-org/usage-limits/policies/{policyId}/adjustments`. The log is an administrator's audit trail, never billing evidence. Like reset, an extension does not move money: it raises a cap, and every admitted request is still admitted and charged by credit admission on its own terms.

The budget detail page (`tokamak-web` `budget-detail.tsx`, `member-allowances.tsx`) lists, for a per-member budget, every member of the organization — including those with no window yet and former members still holding one — with used, limit (marked when extended), remaining, window opened and resets, and a status (at limit, near, open, not started), sorted with members at the limit first, with **Extend** and **Reset** on each open window and the adjustment log beside the alert log. A shared budget offers the same two actions on its one period.

## Migration and verification

Migration 123 adds the period, zone, name and model-set columns with constant defaults (no table rewrite) and ties each period field to the one kind that uses it with check constraints. Its down migration deletes budgets of the new kinds, which the older schema cannot express. `migration_000123_test.go` covers rolling reservation and release in a zone, date-range inertness, zoned weeks, per-member team allowances, and model-set validation, alias canonicalisation and fall-through.

Migration 92 adds the period discriminator and organization anchor with bounded locks and idempotent DDL. Existing policies remain fixed-duration and legacy member policies remain global. Down migration refuses while calendar or anchored policies exist; it retains widened counters to avoid rounding financial history. Production upgrades are monotone.

`services/core/internal/infra/database/migrationtest/usage_budget_test.go` exercises upgrade/reapply/down-up, invalid periods, downgrade refusal, organization isolation, concurrent shared-team admission, calendar rollover, exact late settlement, duplicate finalization/cancellation, reset and parent clamping using PostgreSQL. Run this harness only against a disposable database: it recreates the core schema. Domain and handler tests cover UTC boundaries, trusted team attribution, null patches and stale-organization rejection. Local browser and permission checks are documented in [customer QA setup](../../../qa/CUSTOMER_UX.md).


### Production precision migration

Core migration92 requires numeric(24,12) for the four reservation/window cost
columns. Its five-second lock timeout bounds lock acquisition. Inline rewriting
is limited to100,000 live rows and64MiB total relation size per table, including
indexes. Bounded row probes and an exclusive lock prevent unbounded counting or
growth between the check and rewrite. Already-widened tables skip the rewrite.

Above either limit the migration **fails and rolls back**, rather than marking
it applied with six-decimal enforcement. Rehearse on a representative copy,
schedule an admission pause/maintenance window, and explicitly set
`tokamak.budget_widen_inline_limit` and `tokamak.budget_widen_inline_bytes` to
reviewed limits for the migration connection (for example through libpq
`options` in that maintenance connection's DSN). Do not raise these defaults
blindly on routine service startup. After a refusal, verify all migration DDL
rolled back before resetting the migration runner's dirty marker to91 and
retrying migration92 with the approved limits. Never mark92 applied without
checking all four columns are numeric(24,12).
