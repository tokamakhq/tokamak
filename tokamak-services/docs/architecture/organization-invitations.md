# Organization invitations

The customer People workspace groups Teams, Members and Invitations. Directory reads require `org.members.view`; invitation management requires `org.admin` in the acting organization. Platform standing does not grant tenant authority. Roles remain fixed: invitations offer Member, Administrator and Billing administrator; ownership uses the existing transfer path.

## Delivery and pending teams

Core validates the organization, existing membership and every selected team's containment before calling auth. Auth migration `000024_org_invite_delivery_and_teams` adds selected team IDs, delivery state/attempts and recipient-bound acceptance markers to the existing invitation record. Team IDs are numeric internal IDs on these APIs, consistent with the team routes.

Creation persists one credential before attempting SMTP delivery. The response distinguishes `not_configured`, `pending`, `delivered` and `failed`. The creation response includes a manual-sharing fallback; listings and retries never reveal the token. A failed email does not invalidate the invitation or require creating another. `POST /v1/admin/active-org/invites/:invite_id/deliver` retries the same unexpired link. An atomic one-minute lease prevents ordinary concurrent sends; attempt fencing prevents a late result overwriting a newer attempt. A crash after SMTP accepted the message can cause a duplicate email on recovery, but never creates a second invitation. `delivered` means SMTP accepted the message, not proof of inbox placement or reading. No bounce tracking is implemented.

`PATCH /v1/admin/active-org/invites/:invite_id/teams` edits or clears teams only before consumption. The recipient preview reads the current selection; an earlier email describes the selection when it was sent. An unavailable team blocks initial acceptance until an administrator edits the selection. After consumption, unavailable teams are omitted with an explicit response warning; temporary read failures remain retryable.

## Acceptance and recovery

Only the invited email account can preview or accept. Auth atomically consumes the link and binds recovery to the accepting user ID. Core grants organization membership first, then selected teams as members, using existing domain services and the auth-sync outbox. It preserves existing roles, including owners. Completion is recorded only after all grant operations succeed. The user can retry an interrupted acceptance; a completed link never grants memberships again, including after an administrator removes access. Historical consumed links are terminal and are not made recoverable by the migration.

An administrator may revoke an outstanding or interrupted invitation to stop further recovery. Revocation does not remove membership already granted: use the Members and Teams controls to remove that access. Completed invitations are retained as history. As with other authorization changes, an already in-flight request may finish while revocation is being processed.

Opening the accepted organization is a separate explicit action. The customer app reports switch failures and supports retry while the membership outbox converges; it does not claim that the account changed before the server confirms it. Organization invitations supply platform admission through the existing approved/used invite gate; they do not replace organization RBAC.

## Configuration

Configure the following on **tokamak-auth**. These are deployment prerequisites, not customer settings:

| Variable | Meaning |
|---|---|
| `INVITATION_SMTP_HOST` | SMTP relay host; unset disables email |
| `INVITATION_SMTP_PORT` | SMTP port, defaults to 587 |
| `INVITATION_SMTP_FROM` | Sender mailbox, optionally with display name |
| `INVITATION_SMTP_USERNAME`, `INVITATION_SMTP_PASSWORD` | Optional paired credentials from secret configuration |
| `INVITATION_SMTP_REQUIRE_TLS` | Defaults to `true`; set literal `false` only for a trusted local relay without credentials |
| `INVITATION_APP_URL` | Public customer-app base URL; HTTPS required except loopback |

The transport supports STARTTLS, not implicit TLS on port 465. Invalid partial configuration refuses startup. SMTP authentication requires TLS. Sender/domain verification, network access, DNS and inbox deliverability must be configured by the deployment operator. Do not place credentials in committed files.

The [isolated local override](../../../infra/docker/tokamak/compose.customer-ux.yml) sends only to Mailpit on the isolated Docker network, with the app URL `http://localhost:33001`. View the sink at `http://localhost:38025`. Do not point disposable QA at a real relay.

## Verification

Auth application tests exercise delivery failure/retry and consumed-token identity binding. Local SMTP transport tests receive a real message on a socket. PostgreSQL tests cover delivery claims, stale attempt fencing, atomic expiration, pending-team immutability, cancellation of interrupted recovery and migration down/up/reapply. Core domain tests cover ordered partial grants, completion retry, existing-role preservation, unavailable teams, recipient checks and cross-organization denials.

Local browser coverage and its limitations are documented in [customer QA setup](../../../qa/CUSTOMER_UX.md). [The invitation check script](../../../qa/scripts/check-customer-ux-invitations.ps1) verifies the disposable recipient/browser fixture and local Mailpit message without exposing its credential. Production inbox delivery is a deployment check.
