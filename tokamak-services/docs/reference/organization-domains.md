# Verified organization domains

An organization proves it controls an email domain before Tokamak trusts that
domain on its behalf. Today the one consumer is **email-domain auto-join**: a
person who signs in with a verified address on a domain an organization has
verified, with auto-join on, becomes a `member` of that organization alongside
their personal account (see [the onboarding plan](../../../docs/plans/personal-and-shared-organization-onboarding.md)).

Source: [domain](../../services/core/internal/domain/orgdomain/),
[repository](../../services/core/internal/infra/database/repository/organizationrepo/domains.go),
[HTTP](../../services/core/internal/handlers/orgdomains/handler.go),
[re-check job](../../services/core/internal/infra/jobs/org_domain_recheck_job.go),
core migration `000147_organization_domains`.

## Lifecycle

| State | Meaning | Auto-join |
|---|---|---|
| `pending` | Added; waiting for the DNS record | never |
| `verified` (`dns_txt`) | The TXT record was found | when the admin turns it on |
| `verified` (`legacy`) | Carried over by `000147` from the pre-verification allow-list | kept on as it was |

1. An `org.admin` adds a domain. Tokamak normalizes it (an address or URL is
   reduced to its domain), refuses IP addresses, single-label names, public
   mailbox providers such as `gmail.com`, personal accounts, archived
   organizations, and a domain another organization has already verified. The
   response carries a random token.
2. The organization publishes a TXT record named
   `_tokamak-verification.<domain>` (the apex also works) with the value
   `tokamak-domain-verification=<token>`.
3. **Verify** looks the record up immediately. A missing record answers
   `422 verification_record_not_found` and stores the failure on the row; a
   resolver failure answers `502 dns_lookup_failed`. Found, the domain becomes
   `verified`.
4. The admin switches **auto-join** on. Only then does sign-in enrollment
   (`POST /v1/me/bootstrap`) or **Enroll existing users now** add people.

A verified domain belongs to one organization at a time (partial unique index
`organization_domains_verified_domain_uq`). Two organizations may hold pending
claims on one domain; the first to verify wins and the other gets
`409 domain_claimed`.

## Re-verification

Every core replica runs the re-check job. A `dns_txt` domain is looked up again
every `ORG_DOMAIN_RECHECK_INTERVAL` (default `24h`; `0` turns the job off). A
missing record starts a grace clock shown as **Record missing**; if it is still
missing after `ORG_DOMAIN_RECHECK_GRACE` (default `72h`), the domain returns to
`pending` and auto-join turns off. Legacy domains are not re-checked; verifying
one by DNS converts it to `dns_txt`.

Removing a domain, losing verification or turning auto-join off never removes a
member. Remove people from the Members page.

## API (`org.admin` on the active organization)

| Method | Path | Result |
|---|---|---|
| GET | `/v1/admin/active-org/domains` | `{"domains": [...]}` |
| POST | `/v1/admin/active-org/domains` `{"domain"}` | `201` pending claim with `record_name` / `record_value` |
| POST | `/v1/admin/active-org/domains/:id/verify` | `200` verified, or `422` / `502` with the recorded row |
| PATCH | `/v1/admin/active-org/domains/:id` `{"auto_join"}` | `409 domain_not_verified` before verification |
| DELETE | `/v1/admin/active-org/domains/:id` | `204`; members stay |

`GET /v1/admin/active-org/settings` still reports `allowed_email_domains`, now
derived as the verified domains with auto-join on, and `PUT` with that field
switches auto-join for verified domains only, refusing an unverified one. The
old `organizations.allowed_email_domains` column is no longer read or written;
`000147` keeps it so a rollback has its pre-upgrade data.

## Settings

| Setting | Default | |
|---|---|---|
| `TOKAMAK_CORE_ORG_DOMAIN_DNS_SERVER` | empty (system resolver) | `host:port` of one resolver for every lookup, for split-horizon networks and local test zones |
| `TOKAMAK_CORE_ORG_DOMAIN_RECHECK_INTERVAL` | `24h` | `0` disables re-checks |
| `TOKAMAK_CORE_ORG_DOMAIN_RECHECK_GRACE` | `72h` | |
| `TOKAMAK_CORE_ORG_DOMAIN_RECHECK_BATCH_SIZE` | `50` | domains per pass |

Every add, verify, auto-join change and removal is written to the admin audit
log with resource `organization_domains`.
