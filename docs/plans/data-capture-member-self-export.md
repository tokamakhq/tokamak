# Data capture: members export their own data (plan)

> **Status: implemented on `feat/capture-member-self-export` (2026-10-12), one PR; locally verified,
> not yet merged or deployed.** Researched against `main` @ `55841880`. Core migration 000140.
> Current behavior is described in
> [tokamak-services/docs/reference/data-capture.md](../../tokamak-services/docs/reference/data-capture.md).
> Local UI mocks (not committed) are in `todos/capture-member-export/index.html` with screenshots
> in `todos/screenshots/capture-member-export/`.

## Problem

Every data-capture route, including exports, is gated on `org.admin` in the gateway
(`route_policies.go`, prefixes `/v1/admin/active-org/capture-` and `/v1/admin/active-org/captures`)
and re-checked in core (`admin_route.go`, `capturePolicy`). Owners and admins both hold
`org.admin`, so the gate is not owner-only, but no member can export anything. Members only see
the recording notice on Account → Preferences (`capture-notice.tsx`).

Goal: every member of an organization with data capture can export **only the requests they sent**,
with the same format, date, tag and quality filters admins have.

## What the current code does that matters

| Fact | Evidence | Consequence for self-export |
|---|---|---|
| An export selects **sessions**, then reads **every record of each session** | `Exporter.run` → `ExportSessions` then `SessionRecords(org, session_key)` in `domain/capture/export.go` | Filtering by `user_ids` is not enough: the record read must also filter by user |
| `session_key = COALESCE(client_session_id, launch_id, execution_id)` and the client chooses the session id | core migration `000128` | Two people can share a session key, so a session can mix users |
| `capture_sessions.user_id` is the **first** record's user | `array_agg(cr.user_id ORDER BY cr.created_at)[1]` in `capturerepo/browse.go` | Session selection by `s.user_id` misses sessions where the member joined second |
| `capture_exports.created_by` exists, but is hidden from JSON and not used for listing | `Export.CreatedBy json:"-"`; `Exports` lists by organization only | Needs a self-list and an admin "Requested by" column |
| One running export per organization | `ClaimExport` advisory lock and `liveOrgExport` | A member export can queue behind the org's; add a per-user cap |
| Annotations are per-session Insights summaries | `SessionAnnotation(org, session_key)` | A summary can describe other people's steps; do not offer it to self-scope |
| Metadata-only records are skipped | `if r.ContentOmitted { continue }` | The UI must explain metadata-only mode and `--capture=metadata` |
| Agent records carry the agent's `principal_user_id` | data-capture reference, "An agent's ceiling" | A member's export excludes agents they manage (v1) |

## Decisions

1. **Self-scope routes, not a new permission.** RBAC stays the fixed role model. Add a caller-self
   family `/v1/me/captures/...` like `/v1/usage/me`: authenticated, org scope pinned static to the
   active organization, **management key class only** (an inference key must never read captured
   prompts). The server derives the subject from the principal; the client never supplies it.
2. **Organization opt-in.** New capture setting `member_self_export` (boolean, default `false`) on
   Settings → Data capture. The data and the destination belong to the organization, so the
   administrator decides. *Open question for product: default on for new organizations?*
3. **Record-level scoping.** A self-scope export selects sessions where the member has at least one
   record (`EXISTS capture_records … user_id = me`) and reads only the member's records from those
   sessions. Another person's requests in a shared session are never selected. A selected
   request still carries whatever history the member's client sent with it, which in a shared
   conversation can include another person's earlier turns; history is not trimmed.
4. **Visibility.** Members list and download **only exports they created with self scope**. Admins
   keep seeing every export, with scope and requester shown. Exports still land in the
   organization's destination, and the member UI says so.
5. **Limits.** At most one queued or running self export per member (409 `export_in_progress`).
   The existing per-organization single-runner and 20,000-session cap stay unchanged.
6. **Personal organizations do not change.** The sole owner already holds `org.admin`.

## Backend (core + gateway)

> **As built.** The design below is the pre-implementation
> plan; where they differ, the code and
> [the reference](../../tokamak-services/docs/reference/data-capture.md#members-own-exports) win:
> - Migration 000140 adds one CHECK tying scope to subject (`org` has no subject, `self` must have
>   one) and **no new index**; the self reads filter the existing `capture_exports_org` index.
> - The repository has a separate `UserSessionRecords(org, key, user)` rather than an optional
>   argument on `SessionRecords`. Members' exports are listed by `subject_user_id` (`SelfExports`),
>   not by a `createdBy` filter on `Exports`. `ForeignSessionKeys` backs the `session_keys` 400.
> - A shared session in a self export drops the title, labels, reward and note, and recomputes its
>   totals from the member's records. The worker re-checks the switch, mode and membership before it
>   runs a queued self export.
> - Core confirms live membership itself and fails closed with 403 `not_a_member`.
> - A request keeps the history the member's client sent, which can include another person's earlier
>   turns (see Decision 3).

**Migration** (core, next free number at implementation time; the tree currently ends at `000138`,
check open branches first): `capture_exports` gains `scope text NOT NULL DEFAULT 'org' CHECK (scope IN
('org','self'))` and `subject_user_id text NULL`, an index on `(organization_id, created_by,
created_at DESC)`, and `org_capture_settings` (core 000127) gains `member_self_export boolean NOT NULL DEFAULT false`.
The columns are nullable or have constant defaults, so adding them does not rewrite the table.

**Domain (`domain/capture`)**
- `Export` gains `Scope`, `SubjectUserID` (server-set, never bound from JSON) and a
  `CreatedByEmail` read field for admins.
- `Service.CreateSelfExport(ctx, org, userID, req)`: requires feature on, mode `full`,
  `member_self_export`; rejects `user_ids`, `session_keys` the member does not own, and
  `annotations: true` (400); enforces the per-user cap; sets `Scope=self`, `SubjectUserID=userID`.
- `PreviewSelfExport`, `SelfExports(org, user)`, `SelfExportWithLinks(org, user, id)` (404, not 403,
  for an export that is not the caller's self export).
- `Exporter.run`: for `scope=self`, `ExportSessions` uses the EXISTS clause and
  `SessionRecords` gets a user filter. The manifest and dataset card record `scope: self` and the
  subject user id.

**Repository (`capturerepo/browse.go`)**: `exportSessionsWhere` adds the per-record EXISTS for
self scope; `SessionRecords` takes an optional user id; `Exports` gets a `createdBy` filter; the
admin list joins `users` for the requester's email.

**Routes** (core `mebootstrap`-style registration plus a gateway row
`{PathPrefix: "/v1/me/captures", ScopeKind: ScopeOrg, ScopeSource: ScopeStatic, KeyClass:
KeyClassManagement}`):

| Method | Path | Returns |
|---|---|---|
| GET | `/v1/me/captures/summary?from&to` | `{enabled, mode, member_export, sessions, records, content_records}` for the caller only |
| GET | `/v1/me/captures/exports/preview` | Same as the admin preview, forced to the caller |
| POST | `/v1/me/captures/exports` | 202 with the export; 400, 403 `member_export_disabled`, 409 `export_in_progress` |
| GET | `/v1/me/captures/exports` | The caller's self exports, newest 50 |
| GET | `/v1/me/captures/exports/:id` | One self export with presigned links (15 min) |

Every call writes the existing admin audit entries (`capture.export.create`, `capture.export.read`)
with `scope: self`. Admin routes stay unchanged apart from the list fields; `PUT capture-settings`
accepts `member_self_export`.

## Web (`tokamak-web`)

- `/account/captured-data` (new route, Account nav) when `data_capture` is on, for every member:
  counts, recording mode, **My exports** and **Export my data…** (disabled with the reason when the
  setting is off or the mode is not `full`). Link it from `CaptureNotice`.
- `ExportDialog` gains `scope: "org" | "self"`. Self scope hides the person picker and annotations,
  shows a locked "only your requests" banner and calls the `/v1/me/captures` service functions.
- Settings → Data capture: "Members can export their own data" toggle.
- Insights → Captured data → Exports: Scope and Requested-by columns plus an All, Organization or
  Members' own filter.
- Key the page on `userId:orgId` like the other capture routes, so an organization or identity
  switch drops state; ignore a late response for a previous organization.

## Tests

- Repository (Postgres): a mixed session (member A first, member B second) exports A's steps only
  for A, B's only for B; B's export includes the session even though `s.user_id` is A.
- Domain: rejects `user_ids` and annotations, enforces the setting, mode and per-user cap; the
  manifest carries the scope.
- Handler and gateway: inference key → 403; another member's export id → 404; a member with no
  `org.admin` still gets 403 on every `/v1/admin/active-org/captures*` route (regression).
- Web: dialog in self scope sends no `user_ids`; the button is disabled with each reason; the
  admin list renders scope.

## Documentation to update on delivery

`tokamak-services/docs/reference/data-capture.md` (switch table, API table, export section),
`ARCHITECT.md` and `INDEX.md` (new page and route), and the customer guide under
`tokamak-docs/content/docs/`.

## Out of scope (v1)

Members browsing their own records and sessions in the UI, exporting agents the member manages,
exporting to the member's own bucket and a member deleting their records.
