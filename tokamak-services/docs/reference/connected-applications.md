# Connected applications

An application such as example-app can use Tokamak as its identity and
organization authority. It signs people in through the Keycloak realm with its
own client, then asks Tokamak whether each person may enter it in an
organization. It reads an organization's members and their changes with a
directory token. It acts for a person on the MCP resource only under that
person's delegation. The design record is
docs/plans/example-app-identity.md.

Code:
- [domain/appaccess](../../services/auth/internal/domain/appaccess/)
- [AppAccessService](../../services/auth/internal/application/app_access_service.go)
- [HTTP handlers](../../services/auth/internal/http/app_access_handlers.go)
- [store](../../services/auth/internal/repository/postgres/app_access.go)
- auth migration `000046_application_access`

## Registering an application

| Setting | Meaning |
|---|---|
| `TOKAMAK_AUTH_APPLICATIONS` | Comma-separated `id=realm_client[=Display name]`, for example `example-app=example-app=Example app`. Empty (the default) registers none, and every `/auth/apps/*` and `/auth/directory/*` route answers `404 applications_unavailable`. A malformed value is a boot failure. |
| `TOKAMAK_AUTH_APP_ELIGIBILITY_TTL` | Upper bound of an allow, default `5m`. An allow never outlives the token it was made for. |
| `TOKAMAK_AUTH_IDENTITY_EVENT_RETENTION` | How long the change feed keeps events, default `720h` (30 days). |

In the realm, give the application a **confidential** client with:
- the standard flow;
- PKCE `S256` required;
- exact redirect URIs, no wildcards;
- no direct access grants;
- an **audience mapper** that puts the client id in the access token's `aud`.

Keycloak puts the client in `azp` but not in `aud`, so without the mapper every token is refused. The local realm (`infra/docker/tokamak/keycloak/realm-tokamak.local.json`) carries a `example-app` client set up this way, with redirect URI `http://localhost:5199/callback`.

## Eligibility

`POST /auth/apps/eligibility` (also `GET`), `Authorization: Bearer <access token the application received>`, optional body `{"organization_id":"org_…"}`.

The token is accepted only when all of the following hold:
- it is signed by the realm, from the configured issuer, and not expired;
- its `aud` names exactly one registered application's client;
- its `azp` is that same client. One does not stand in for the other.

Tokamak's own session tokens (`azp=jan-client`) are refused. A refused token is `401 invalid_token`: the application must not trust that login.

The person then goes through the same resolution as a Tokamak session (`Store.IdentityFromOIDCClaims`): create or refresh the account, re-key only from listed issuers (below), and reject suspended, deleted or missing accounts. A first sign-in through an application creates the Tokamak account, as a first sign-in through Tokamak would.

```json
{
  "schema_version": "1",
  "application": {"id": "example-app", "name": "Example app", "client_id": "example-app"},
  "account": {"id": "usr_…", "status": "active", "email": "ana@acme.test", "name": "Ana"},
  "decision": {"result": "allow", "revision": "3712.0", "evaluated_at": "…", "valid_until": "…"},
  "organizations": [
    {
      "organization": {"id": "org_…", "name": "Acme", "personal": false, "status": "active"},
      "membership": {"id": 41, "status": "active", "role": "member", "roles": ["org_member"]},
      "decision": {"result": "allow", "revision": "3712.0", "evaluated_at": "…", "valid_until": "…"}
    }
  ]
}
```

- `application.id` is the registry application identifier authenticated by the realm token's validated `aud` and `azp`; `application.client_id` is its realm client identifier, which can differ. Consumers must require `application.id` to match their configured expected application before accepting any decision. Missing or mismatched application metadata is a denial, never a default to the requested application.
- `organizations` lists every organization the person is an active member of. With `organization_id`, only that one is listed.
- An organization the person is not in is answered `deny not_a_member` with status `unknown`. That is the same answer as for an organization that does not exist, so the endpoint reveals nothing.
- Per organization, the result is `allow` only for an active membership in a live organization that has the application enabled. Otherwise it is `deny` with reason `not_a_member`, `organization_archived` or `application_not_enabled`.
- A suspended or deleted account answers the top-level `decision` as `deny account_suspended`, with no organizations. `account.status` distinguishes `suspended` from `deleted`; the existing denial reason is retained for compatibility.
- `valid_until` is `min(now + TTL, token expiry)`. A consumer must not use an allow past it, and may use a shorter limit.
- `revision` is a feed-delivery watermark captured before the eligibility read, not an entity version or a claim that the answer reflects exactly that transaction. Neither a larger revision nor an event after it proves newer permission facts. Invalidate cached allows and refresh authoritative eligibility.
- `503 eligibility_unavailable` carries `"decision": {"result": "unknown"}`. Unknown is never an allow: deny until an answer arrives.

An allow means "may enter the application in this organization". It does not grant access to any Slack, GitHub or Tokamak resource. Org admin does not mean all-source access.

## Organization administration

All of these require an account session holding `org.admin` at the organization:

| Method | Path | Notes |
|---|---|---|
| GET | `/auth/apps/organization?organization_id=<id>` | Registered applications with this organization's enablement, its directory tokens, and the endpoints |
| PUT | `/auth/apps/organization` | `{organization_id, application_id, enabled}`. Turning an application off revokes its directory tokens, application-bound MCP service tokens and every member's delegation to it **in the same transaction**. Turning it on again resurrects nothing. |
| POST | `/auth/apps/directory-tokens` | `{organization_id, application_id, name, expires_in_days}` (1–365, default 90). Requires the application enabled; at most 5 live per organization and application. The secret (`tkdir_…`) is returned once; only its SHA-256 is stored. |
| DELETE | `/auth/apps/directory-tokens/{id}?organization_id=<id>` | Revoke |

Each change is written to the auth audit log (`application.enabled`, `application.disabled`, `application.directory_token_created`, `application.directory_token_revoked`) and to the change feed.

## Directory

`Authorization: Bearer tkdir_…`. A token reads its own organization only, and only while it is live, its application is enabled and the organization is live. Otherwise the answer is `401 invalid_token`.

Every successful snapshot and change-feed page, **including empty pages**, carries top-level `organization_id` and `application_id`. They come from the verified directory credential, not a request label. `application_id` is the registry application identifier (for example `example-app`), not necessarily the realm client id. Consumers must check both fields on **every** page against their configured expected organization and application before accepting data, advancing a cursor, or renewing a session. An enabled second application in the same organization is not evidence that example-app remains enabled. Missing/mismatched metadata must fail closed; request query labels do not select or relabel credential authority.

**Members snapshot**: `GET /auth/directory/v1/members?limit=&page_token=`
- Returns active members who are people (not service principals), paged by membership id. Each member carries `membership_id`, `user_id` (`usr_…`), `email`, `email_verified`, `name`, `role`, `roles` (live role codes at org or team scope), `account_state` (`active`, `suspended` or `deleted`) and `joined_at`.
- `watermark` is the feed position taken when the snapshot started; every page carries the same one.
- `complete` is true only on the last page. A missing page is never "everyone left".
- Read notifications from `watermark` after the last page. They invalidate the snapshot; they must not be replayed as permission deltas. On a notification, refresh authoritative membership/account state and eligibility before granting access. A page may already reflect changes whose notifications have not yet been delivered.

## Change feed

`GET /auth/directory/v1/events?cursor=&limit=` (limit ≤ 500, default 100).

**Event kinds:**
- `membership.added`, `membership.removed`, `membership.role_changed`;
- `role.granted`, `role.revoked`: an assignment at organization or team scope created, removed, renewed (its expiry moved, including re-granting one that had lapsed) or moved into the past. `data.expires_at` is the assignment's expiry; a role that lapses on its own at that time is not reported again;
- `user.suspended`, `user.restored`, `user.deleted`, `user.identity_rebound`;
- `organization.archived`, `organization.restored`;
- `application.enabled`, `application.disabled`;
- `delegation.granted`, `delegation.revoked`;
- `credential.issued`, `credential.revoked` (directory and MCP service tokens).

**Event fields:**
- `cursor`, `id`, `kind`, `organization_id`, `occurred_at`;
- `user_id` (`usr_…`) when the event concerns a person;
- `data` with ids only: no names, secrets or other organizations.

**How events are written.** Triggers write them (`identity_events`) in the same transaction as the change, whatever wrote it: the API, core's membership sync, the IdP lifecycle sync or an operator in `psql`. A change and its event commit together or not at all. Account events are written once per organization the person belongs to, so an organization's feed shows only what concerns it.

**Ordering and the cursor.**
- Events are ordered by the writing transaction's id, then by event id.
- An event is served only once every older transaction has finished (`txid < pg_snapshot_xmin(pg_current_snapshot())`). So no event can later appear behind a cursor a consumer has already passed.
- A long-running transaction anywhere in the database delays delivery. Transaction allocation order is **not mutation or commit order**: an older transaction can suspend a user after a newer restore commits, yet the feed delivers `user.suspended` then `user.restored`.
- The cursor is opaque. An empty cursor is the start of retained history.

**Invalidation contract (not an ordered delta log).** Events are transaction-ordered notifications that something changed. `kind`, `data`, event `id`, `occurred_at`, and the cursor are not current authorization facts or entity versions. No consumer may replay `restored`, `added`, `enabled`, or `granted` as authority to restore access. Invalidate affected cached allows and re-read current eligibility/membership/account state; deny while a refresh is missing, fails, or is incomplete. Duplicate or historically late notifications may cause another refresh, never resurrect a revoked grant. Consumers must serialize refreshes or fence late responses so an old refresh cannot overwrite newer denial.

Keep the transaction horizon: simply ordering by event id can skip a lower-id event whose transaction commits after a consumer advances. The existing horizon guarantees delivery without such lost commits, not chronological replay. True ordered-delta consumers would require a separately designed entity-revision or committed-publication protocol; this feed does not provide one.

Directory authentication independently checks live application enablement and organization archival/deletion on every request. A delayed feed is not permission to keep serving a cached allow after a directory credential is refused.

**Retention.** An hourly job prunes events older than the retention window and raises a floor. A cursor at or below the floor answers `410 cursor_expired`: take a new snapshot. The floor and the page are read in one statement, so from one snapshot: a page never carries the cursor past events that a prune committing during the read deleted. The feed carries no secrets, and processing it must be idempotent: the same event can be read twice.

## Delegation and the MCP resource

A member decides whether an enabled application may read Tokamak analytics as them. These routes are the member's own session; nobody else can see or change their delegations.

| Method | Path | Notes |
|---|---|---|
| GET | `/auth/apps/delegations` | The caller's delegations, and the `available` applications (enabled in an organization they are an active member of) |
| POST | `/auth/apps/delegations` | `{organization_id: "org_…", application_id, scopes, expires_in_days}`. Scopes are `tokamak.usage.read` and `tokamak.insights.read`; lifetime 1–365 days, default 90. Requires an active membership and the application enabled. Replaces the caller's live delegation for that organization and application. |
| DELETE | `/auth/apps/delegations/{id}` | Revoke one's own |

Leaving the organization ends the member's delegations in it, in the same transaction as the removal and whichever path removed them (the API, core's membership sync, an operator). Being added back later needs fresh consent. A delegation requested while the member is being removed, or while the application is being turned off, waits for that change and is then refused; the same holds for a directory token requested during a disable.

An organization's MCP service token can be issued to an enabled application (`POST /auth/mcp/service-tokens` with `application_id`). Such a token is **delegation-only**: it must send the member's account id in `X-Tokamak-Act-For: usr_…`. Missing actor and legacy email are refused, even when the organization enables the legacy email path. Auth then requires all of the following:
- a live delegation from that member to the token's application, in the token's organization;
- the application still enabled;
- the member live: verified email, active membership, account not suspended.

**What the request reads.** The grant reads as the member with the narrowest of:
- the token's scopes;
- the delegation's scopes;
- the member's own live permissions.

It names `acting_for`, `delegation_id` and `application_id`. The gateway checks the answer matches the header, and core checks it again on every message. Core's tool results report the person, the application and the consent (`actor.account_id`, `actor.via.application_id`, `actor.via.delegation_id`), so the person who asked and the service that executed are both recorded.

**Refusals:**
- `403 delegation_required`: no live delegation, an application-bound token omitted `X-Tokamak-Act-For` (including email-only requests), or an unbound token tried to act by account id.
- `401 invalid_token`: an application-bound token is revoked, its application is disabled, or its organization is unavailable.
- `403 delegation_scope`: the delegation shares no scope with the token.
- `400 actor_conflict`: both actor headers were sent.

**Intentional tightening and migration.** Application-bound tokens no longer fall back to organization-wide authority when actor headers are omitted. Update those callers to send `X-Tokamak-Act-For` and obtain the member's consent before deploying; email-only app callers must migrate too. Disabling the application revokes these tokens permanently; re-enabling requires a newly issued token and fresh consent. Explicit organization/service tokens with no `application_id` retain organization mode and the existing opt-in legacy email behavior. Do not remove `application_id` from a delegated integration to evade consent.

**The legacy email path.** For unbound service tokens only, naming a member in `X-Tokamak-User-Email` is now a per-organization switch, `legacy_email_actor` (`PUT /auth/mcp/organization-settings`, org.admin):
- It is **on** for every organization that already held MCP service tokens when the switch was introduced, so existing integrations keep working.
- Every other organization starts with it **off**, and a token's email request answers `403 email_actor_disabled`.
- Turn it off once callers send delegations. The identity-domain alias fallback applies only on this path.

## Re-keying an account by email

When a sign-in arrives under a new issuer and subject, auth may move an existing account to it by verified email. That is how realm switches and pre-Keycloak accounts converge on one account. It now happens only when both hold:
- exactly one live account has that verified email;
- that account's issuer is listed in `TOKAMAK_AUTH_REBIND_FROM_ISSUERS`.

An entry ending in `*` matches by prefix. The default (`postgres.DefaultRebindIssuers`) is the set of legacy issuers an existing deployment may have accounts under:
- `jan_legacy`;
- `https://github.com`;
- `pending://*`;
- two legacy Keycloak realm issuers (the exact strings are in `postgres.DefaultRebindIssuers`).

An account under any other issuer is never taken over by an email match; the sign-in becomes a new account. A re-key is written to the feed as `user.identity_rebound`. Narrow the list as those legacy accounts sign in.

## Local trial

`compose.keycloak.yml` registers `example-app` (secret `local-dev-only-example-app`). Two redirects are allowed:

- `http://localhost:5199/callback`, for the plan's stand-in client;
- `http://localhost:8099/v1/auth/tokamak/callback`, for an example-app server running locally in Tokamak identity mode.

Point that server at the realm, at `http://localhost:8080` and at an organization's `org_…` id, with a directory token issued under Settings → Applications.
