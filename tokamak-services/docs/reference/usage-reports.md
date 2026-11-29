# Monthly usage reports

An organization's owners and admins generate a **monthly usage report**: one calendar month (UTC) of the organization's
metered usage, frozen as a snapshot and downloadable as a self-contained HTML document (prints to PDF from any browser) or a
zip of CSV files. They do this under **Organization › Settings › Reports** in the customer app. Last month's report can be
generated automatically on the 1st and announced by email.

The report is a usage report, **not an invoice**. Every money figure is the cost recorded on each metered request at catalog
prices (`token_usage.estimated_cost_usd`); it is not a wallet debit and the report has no wallet or credit section.

| Piece | Where |
|---|---|
| Domain (builder, service, schedule, notifier, job) | [`domain/usagereport`](../../services/core/internal/domain/usagereport/) |
| HTML and CSV rendering | [`domain/usagereport/render`](../../services/core/internal/domain/usagereport/render/) |
| Repository (report rows, settings, monthly reads) | [`infra/database/repository/usagereportrepo`](../../services/core/internal/infra/database/repository/usagereportrepo/) |
| HTTP handlers | [`handlers/usagereports`](../../services/core/internal/handlers/usagereports/) |
| Tables | core migrations `000132_org_usage_reports`, `000144_usage_report_delivery_claims` (scheduled slot, announcement lease, delivery set) and `000146_pipeline_attempts_and_link_cursor` (generation attempt counter) |
| Customer page | [`tokamak-web/src/components/admin/usage-reports-page.tsx`](../../../tokamak-web/src/components/admin/usage-reports-page.tsx) |
| Console switch | `usage_reports` in [`tokamak-admin/src/components/admin/organization-admin.tsx`](../../../tokamak-admin/src/components/admin/organization-admin.tsx) |

## Switching it on

The organization feature **`usage_reports`** (`organization.FeatureUsageReports`) is **off by default**. A platform operator
switches it on per organization in the console (Organizations › Features, or
`PATCH /v1/admin/organizations/:id/features {"features":{"usage_reports":true}}`). While it is off the listing answers
`feature_enabled: false` and every other route answers `403 feature_disabled`.

## Authorization

Every route is an **organization-administrator** surface: `org.admin` at the active organization and a **management-class**
key, in `gatewayRoutePolicies` (the `/v1/admin/active-org/usage-report` prefix row) and re-checked in core with
`RequireOrgPermission(org.admin)`. The report names every member's spend and, with Insights on, their coding sessions, so a
billing administrator (`org.usage_limits.manage` without `org.admin`) is refused. Gateway prefix matching is raw `HasPrefix`:
without that row `/usage-reports` would fall under the `/v1/admin/active-org/usage` row and its `org.usage_limits.manage`.

## API

All under `/v1/admin/active-org`. Report ids are UUIDs; another organization's id answers 404.

| Method · path | Answer |
|---|---|
| `GET /usage-reports` | `{feature_enabled, email_configured, settings, reports[]}`, newest month first; no snapshots |
| `POST /usage-reports` `{"month":"2026-09","regenerate":false}` | `202` queued report. `400` for a malformed month, a month that has not started or one before the organization existed; `409 report_exists` when a full-month report exists (pass `regenerate: true`) or is still being generated |
| `GET /usage-reports/:reportId` | `{report, snapshot}`; `snapshot` is null until the report is done |
| `GET /usage-reports/:reportId/report.html` | the HTML document, `Content-Disposition: attachment; filename="tokamak-usage-<org>-<YYYY-MM>.html"`; `409 report_not_ready` before it is done |
| `GET /usage-reports/:reportId/report.zip` | the CSV bundle: `summary.csv`, `daily.csv`, `teams.csv`, `models.csv`, `members.csv`, `sessions.csv` |
| `GET /usage-report-settings` | `{monthly_auto, email_admins}` |
| `PUT /usage-report-settings` | partial update of the same fields |

## Lifecycle

A report row (`org_usage_reports`) is `queued → running → done | failed`. The `usage-reports` background job claims the
oldest queued row with `FOR UPDATE SKIP LOCKED` and a 10-minute lease, builds the snapshot and stores it; `Finish` and `Fail`
are fenced on the lease the worker holds, so a worker whose lease was reclaimed cannot overwrite the row. A partial unique index
admits one queued or running full-month report per organization and month. Every core replica runs the job (there is no leader
election); the claims below are what keep replicas from doing the same work twice.

- **Bounded build.** A build runs under a deadline of nine tenths of the lease and a panic in it is recovered; either way the
  report ends `failed` under the lease it holds, so a build that hangs or panics is not reclaimed and rebuilt on every lease
  expiry.
- **Bounded attempts.** A worker that *dies* mid-build (killed, out of memory, a deploy) leaves the row `running` until its
  lease expires, and the next claim takes it over. Every claim counts one attempt in `generate_attempts` (000146), in the same
  statement that leases the row, so a death mid-build still uses one. After five attempts
  (`usagereport.maxGenerateAttempts`) the next claim does not lease the row: it marks it `failed` with the error "report
  generation abandoned after 5 attempts: no attempt recorded a result before its lease expired", clears the lease and sets
  `finished_at`. Clearing the lease fences out the last holder, so a late `Finish` or `Fail` from it records nothing. The
  failure then follows the usual rules: it frees the one-per-month index, a scheduled report keeps its `schedule_month` slot
  and is not rescheduled, and an admin can generate the month again by hand. Rows that were `running` when 000146 was applied
  start at one attempt.
- **Panics.** Each phase of a job tick (schedule, announce, generate) recovers its own panic, so a panic in one phase does
  not stop the others in that tick, and the loop keeps running. A notifier that panics mid-attempt ends that attempt with an
  error. The attempt is still recorded with the recipients it reached before the panic and its lease is released, so the
  retry is not delayed until the lease expires and does not re-send to those recipients.
- **Stored errors** (`error`, `notify_error`) are cut to 2000 bytes on a UTF-8 rune boundary, with invalid UTF-8 and NUL bytes
  replaced, so PostgreSQL always accepts the failure.

- **Frozen.** HTML and CSV are rendered from the stored snapshot on every download (`schema_version` 1), so they never
  disagree and a late rollup, settlement or session link cannot change an issued report. **Regenerate** adds a new row with
  current figures; the earlier one stays in the list.
- **Month to date.** A month is final once it ended more than six hours ago (`usagereport.SettleLag`: usage batches, rollups and
  the session-link job trail the request). A report generated before that is `partial`, labelled "Month to date" on every
  page, and never deduplicated.
- **Schedule.** Once last month has settled, the job queues a `trigger = 'schedule'` report for every organization with the
  feature on and `monthly_auto` on (the default) that has no scheduled report for that month. A scheduled report takes its
  month's `schedule_month` slot, and the unique index `org_usage_reports_one_scheduled` admits one per organization and month in
  **any** state, so two replicas scheduling the same month queue it once even after the first report finished. A failed
  scheduled report holds the slot and is not retried automatically; an admin generates one by hand. Manual reports never take
  the slot, so **regenerate** is unaffected.
- **Email.** When `email_admins` is on (off by default), a finished scheduled report produces one plain-text email per owner and
  admin (`organization_members.role IN ('owner','admin')`, live users only) through the notification SMTP settings
  (`TOKAMAK_NOTIFICATION_SMTP_*`, the ones budget alerts use) with a link to the Reports page
  (`TOKAMAK_NOTIFICATION_APP_URL` + `/admin/organization/reports`). The email carries no figures. It is sent once
  (`notified_at`), retried up to five times, and only within seven days of the report finishing. With no SMTP host
  configured, reports are still generated and nothing is sent. Manual reports are never emailed.
  A worker sends an announcement only after claiming it (`notify_lease_until`, a lease of the same length as the build lease):
  the claim re-checks every condition on the locked row, refuses while another worker's lease is live, and counts the attempt,
  so the five-try cap holds even for a worker that dies mid-send. The outcome write is fenced on that lease; a worker whose
  lease ran out stops before its next recipient and its write is refused once another worker holds the announcement. Each
  recipient an attempt reaches is recorded in `notify_delivered` as a delivery key (hex SHA-256 of the lower-cased address,
  never the address), and a retry sends only to the recipients no attempt reached. Delivery is at least once: an email that
  was sent but not recorded (the worker died, or the outcome write failed) is sent again on the next try.

## What is in the snapshot

Usage figures are read from the **raw fact table** for the one month — confined to the organization and the half-open month,
which the monthly `token_usage` partitions prune to one partition — so every section sums **exactly** to the summary total.
Reliability (`tokenusage.Service.GetAnalyticsReliability`) and the `tokamak/auto` figures (`routinginsights.Service.Report`)
reuse their services; both read the fact table under the same 92-day bound.

| Section | Figures | Notes |
|---|---|---|
| 01 Summary | usage cost, requests, tokens (input, output, cache read, cache write), active members of the roster, active API keys, models, error rate; each against the previous **calendar** month, with a per-day rate beside the monthly change | A previous-month dimension the database did not record (no `api_key_id`, `team_id` or `duration_ms` on any row that month) is `null` in the snapshot and rendered "Not recorded", never as 0 or −100% |
| Month in brief | bullets written **deterministically** from the figures: cost and per-day change, busiest day, largest model, most-requested model, no-team share (from 10%), coding-session totals | No model call; the same snapshot always gives the same text |
| 02 Daily usage cost | every UTC day of the month, zero days included; previous month's daily average | Server-drawn inline SVG with a native tooltip per bar |
| 03 Teams | per team: roster, members using, requests, tokens, cost, share, previous-month cost when recorded; idle teams; **No team** | Team comes from the API key used (usage attribution), not membership |
| 04 Models | public models: one vendor prefix dropped (`anthropic/claude-opus-5` and `claude-opus-5` are one row, `usagereport.PublicModelName`), top ten by cost, the rest folded | `models.csv` keeps every recorded id and provider |
| 05 Members | top ten by usage cost and top ten by total tokens with the cache-read share; previous month per member | "New" when the previous month was under $1 or absent |
| 06 Reliability and routing | error rate and classes, latency p50/p95, TTFT p95, streaming share; routed requests, tier mix, routed cost, estimated saving against the strongest tier, classifier fallbacks | The saving is an estimate at catalog prices, not a credit |
| 07 Coding sessions | sessions, members, commits, pull requests, lines added, metered cost per tool, sessions rebuilt from metered requests | **Only when the organization's `insights` feature is on**; costs come only from metered requests (`client_sessions.metered_*`) |

The report carries no prompt or response content and no capture data.

## Verification

- Unit: `go test ./internal/domain/usagereport/... ./internal/handlers/usagereports/` (month arithmetic, model merging,
  reconciliation, "Not recorded", top-N folding, brief, request/regenerate/fail, schedule and email paths, rendering, CSV
  formula-injection guard, handler gating); gateway `TestUsageReportRoutesNeedOrgAdmin`.
- Postgres: `TOKAMAK_TEST_DATABASE_URL=… go test ./internal/infra/database/migrationtest/ -run 'Test000132|Test000144|Test000146|TestUsageReport'`
  (migration up/down/up, the 000144 backfill of the scheduled slot, a month read from real rows, lease fence, dedup index,
  schedule candidates, recipients, single email). The `usagereportrepo` `TestP5Report*` fixtures (opt-in,
  `TOKAMAK_TEST_ALLOW_PIPELINE_FIXTURES=1` against a disposable `tokamak_perf531_tests` or `perf_*` database) drive
  overlapping schedulers and notifiers, the announcement lease fence, per-recipient retries, the generation attempt cap
  (`TestP5ReportReclaimIsCappedAtMaxAttempts`, `TestP5ReportAbandonedScheduledReportKeepsItsSlot`) and rune-safe error
  truncation against PostgreSQL; `migrationtest` `Test000146` covers the counter's migration.
