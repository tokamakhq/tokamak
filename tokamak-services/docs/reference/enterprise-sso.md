# Enterprise single sign-on

An organization connects its own identity provider (IdP) — OpenID Connect or
SAML 2.0 — for email domains it has verified by DNS
([verified domains](organization-domains.md)). People on those domains choose
**Continue with single sign-on** at sign-in, enter their work email and land at
their company's IdP. The organization can also **require** single sign-on, so
nothing else signs those domains in.

Source: [auth domain](../../services/auth/internal/domain/sso/sso.go),
[auth service](../../services/auth/internal/application/sso_service.go),
[auth HTTP](../../services/auth/internal/http/sso_handlers.go),
[Keycloak admin calls](../../services/auth/internal/infrastructure/keycloakdir/identity_providers.go),
[core admin routes](../../services/core/internal/handlers/orgsso/handler.go),
auth migration `000045_sso_connections`.

## How it fits together

| Piece | Owner |
|---|---|
| Who may change a connection (`org.admin` on the active organization, not a personal account) and which domains it may claim (only that organization's verified domains) | core, `/v1/admin/active-org/sso` |
| The connection record and the login policy | auth, `sso_connections` / `sso_connection_domains` |
| The brokered provider | the Keycloak realm, alias `tokamak-org-<organization id>`, hidden from Keycloak's own login page |

Saving a connection has auth fetch the provider's OIDC discovery document or
SAML metadata from the URL the admin gives, then uploads it to Keycloak's
importer, and writes the provider with `trustEmail` on,
`syncMode=FORCE`, PKCE and `login_hint` for OIDC, and email-format NameID plus
`email`/`firstName`/`lastName` attribute mappers for SAML. The OIDC client
secret is written to Keycloak only; Tokamak never stores or returns it, and
saving with a blank secret keeps Keycloak's.

Sign-in: the web app posts the email to the public `POST /auth/sso/discover`
(rate-limited, answers `{sso, provider, display_name, enforced}`), then
redirects to the realm's authorize endpoint with `kc_idp_hint=<alias>` and the
email as `login_hint`. The rest is the ordinary brokered-login path through
core's `POST /v1/auth/oidc/token`.

## The two rules (checked on every session credential)

Auth applies `sso.CheckLogin` in the store before an OIDC bearer can create,
rebind or resolve an account, and to the HS256 tokens auth signs itself.
Keycloak names the provider a login came through in the `identity_provider`
access-token claim, which the login client maps from the session note of that
name.

1. **Domain binding.** A login brokered through `tokamak-org-*` must carry an
   email on one of that connection's domains, and the connection must be
   enabled. Otherwise auth refuses it with `403 sso_domain_mismatch`, before
   any account is created or rebound by email. Without this, an organization
   could configure an IdP that asserts a stranger's address and take over or
   enroll that account. This is why Keycloak may trust the IdP's emails.
   Keycloak still creates its own account for such an assertion before auth
   sees the token, and that account could later sign in another way (for
   example with a password set in Keycloak's account console). So each
   provider stamps the accounts it creates with the user attribute
   `tokamak_sso_alias` (a hardcoded-attribute mapper, sync mode `IMPORT`),
   and auth keeps every domain an alias has ever covered in the append-only
   `sso_alias_domains`, recorded before a save touches Keycloak, so a
   provider left behind by an interrupted save is still covered. Whenever Tokamak first meets a Keycloak subject, or
   its email changes, auth reads the account's provider links and that
   attribute, and holds the address to the domain history of every
   organization alias among them (`sso.CheckAccountProvenance`); a password
   or hosted-page login of such an account is refused the same way. The
   history outlives the connection, so deleting or replacing it, or
   unlinking the account, does not lift the restriction. The lookup is
   skipped while no connection has ever existed and refuses the login if
   Keycloak cannot answer.
2. **Enforcement.** When a connection is enabled and enforced, every other way
   in for its domains — password, emailed code, Google, Microsoft, and the
   tokens they produced earlier — is refused with `403 sso_required`.
   `POST /auth/password/login` and `POST /auth/email-code/start` answer that
   early with the provider to use. Enforcement governs sign-in sessions; API
   keys a member already issued keep working until revoked, suspended or
   removed with the membership. Enforcement applies to the organization's
   admins too; recovery from a broken IdP is a platform operator turning the
   connection off.

The web app explains both refusals on the sign-in callback.

## Destinations (server-side requests)

The metadata URL is tenant input, so auth fetches it itself rather than
letting Keycloak do it. The fetch goes only to public addresses: https only,
every resolved address must be globally routable (no loopback, private,
link-local, CGNAT or metadata-service ranges), the check runs on the address
actually dialed, and each redirect (at most three) is checked again. The
provider's back-channel URLs from the document (`tokenUrl`, `userInfoUrl`,
`jwksUrl`) must pass the same check, and the other server-side calls a
provider can ask Keycloak for are switched off: SAML metadata re-fetch,
back-channel logout (logout stays a browser redirect) and SAML artifact
binding.
`TOKAMAK_AUTH_SSO_ALLOWED_PRIVATE_HOSTS` (comma-separated host names, default
empty) exempts identity providers on a private network; the local Keycloak
compose sets it to `keycloak`. The exemption follows the host of each
connection, so a redirect from an exempt host to another one dials public
addresses only, and a redirect to an exempt host may reach it. Keycloak still resolves the back-channel host
names at login, so a name re-pointed to a private address after saving is
not caught here; keep Keycloak's egress restricted.

## Domains and lifecycle

- Saves, deletes, domain removal and revocation take a per-organization
  advisory lock in core, so none of them acts on a domain set another is
  changing.
- A connection covers only domains core reports as verified for the
  organization at save time (`409 domain_not_verified` otherwise), and a domain
  belongs to one connection (`409 sso_domain_taken`).
- Removing a verified domain, or the re-check job returning it to pending,
  first removes it from the connection; if auth cannot be reached the domain is
  not removed (or stays verified and is retried). A connection left with no
  domains is disabled, in Keycloak too.
- Deleting a connection removes the Keycloak provider. Accounts created through
  it keep their Tokamak records and memberships; their Keycloak users remain
  and sign in another way, still held to the domains the connection covered.
- Members are enrolled by the verified-domain auto-join rules, not by SSO
  itself: SSO proves who someone is, auto-join decides whether they join.

## API

| Method | Path | Notes |
|---|---|---|
| GET | `/v1/admin/active-org/sso` | `{connection|null, service_provider}`; `service_provider` lists the redirect URI (OIDC) and entity ID, ACS URL and SP metadata URL (SAML) to register at the IdP |
| PUT | `/v1/admin/active-org/sso` | `{protocol, display_name, metadata_url, client_id, client_secret, domains, enabled, enforced}`; audit-logged without the secret |
| DELETE | `/v1/admin/active-org/sso` | |
| POST | `/auth/sso/discover` `{email}` | public |
| GET / PUT / DELETE | `/api/auth/internal/sso-connections/:orgId` | core's service token only |
| DELETE | `/api/auth/internal/sso-connections/:orgId/domains/:domain` | core's service token only |

## Deployment requirements

- The auth Keycloak service client (`KEYCLOAK_SERVICE_CLIENT_ID`) needs
  realm-management `manage-identity-providers`, `view-identity-providers`,
  `view-clients` and `query-clients`.
- The login client must map the `identity_provider` user-session note into the
  access token. Auth adds the mapper on first save when the service client also
  holds `manage-clients`; otherwise add it to the realm (the local realm in
  [`realm-tokamak.local.json`](../../../infra/docker/tokamak/keycloak/realm-tokamak.local.json)
  carries it). Without the claim, brokered logins cannot be bound to their
  domains.
- The realm user profile must declare the attribute `tokamak_sso_alias` with
  view and edit permission for `admin` only. Keycloak silently drops an
  undeclared attribute, and one its owner can edit proves nothing, so saving
  a connection is refused (`502 sso_provider_failed`) until it is declared.
  Declare it in the admin console (Realm settings, User profile) or the
  realm's `kc.user.profile.config`; the local realm carries it.
- `TOKAMAK_AUTH_SSO_ALLOWED_PRIVATE_HOSTS` only if an identity provider lives
  on a private network; otherwise SSO uses the existing `KEYCLOAK_*` auth
  settings and core's auth service URL and token.

## Local trial

[`compose.keycloak.yml`](../../../infra/docker/tokamak/compose.keycloak.yml)
also imports `acme-idp`, a stand-in corporate IdP with OIDC client
`tokamak-oidc` and a SAML client. Point a connection at
`http://keycloak:8080/realms/acme-idp/.well-known/openid-configuration` (OIDC)
or `http://keycloak:8080/realms/acme-idp/protocol/saml/descriptor` (SAML); its
users are listed in the compose file.

## Not covered

- One connection per organization. IdP-initiated SAML, SCIM provisioning and
  group-to-team mapping are not implemented (directory sync is a separate feature).
- Keycloak itself still lets an IdP create a Keycloak user for a foreign
  address before auth refuses the login; that user can do nothing in Tokamak.
