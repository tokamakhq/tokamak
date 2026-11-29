# Budget threshold webhooks

Scope: the signed outbound webhook slice of the budget-alert notifications. Email delivery remains
independent. Chat adapters, inbox, CLI channels and quiet hours are not included.

## Configure

`GET` and `PUT /v1/admin/active-org/usage-limits/webhook` require
`org.usage_limits.manage` at the caller's server-asserted active organization.
Use a session or management-class API key; inference keys are refused at both
the gateway policy and core handler, even when their owner manages budgets.
Platform standing alone never grants access. Supply `expected_organization_id`
as a query parameter to reject a tab's stale active organization with HTTP 409.
The response includes `organization_id`; clients must verify it before display.

PUT accepts exactly `url`, `secret` and `enabled`. Each update must supply a
32–256 byte secret (use a cryptographically generated value), and creates a new
endpoint revision. GET and PUT responses never contain the secret or ciphertext.
The endpoint accepts only HTTPS on port 443, without userinfo, query or fragment.
Configuration is API-only in this slice; no settings page is introduced.

Storage uses the existing rotation-aware AES-GCM cipher, with AAD binding the
secret to the organization and endpoint revision. A real
`TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY` must be configured; the disabled-pool
placeholder is never used. With no key, settings answer 503 and webhook dispatch
does not run. Before each webhook sweep, up to 200 secrets (including disabled
endpoints) are re-encrypted under the current key without changing endpoint
revision. Compare-and-swap protects concurrent tenant edits. Keep the previous
key until no rows in `notification_webhooks.secret_key_id` reference it, as well
as completing the existing pool/provider-key rekey sweeps. Rekey failures emit
an operator warning and do not silently overwrite or remove unreadable secrets.

## Delivery contract

The core schema holds one webhook endpoint per organization. A new budget-threshold
outbox insert atomically enqueues a separate webhook row when enabled; existing
historical events are not backfilled. Email and webhook retries are independent.
The payload contains `type=budget.threshold`, event/org/policy IDs as strings,
threshold, dimension, exact decimal-string used/limit, and occurrence/period
timestamps. It contains no member names, addresses, prompts or signing secrets.

Headers:

- `Webhook-Id`: `tokamak-webhook-<outbox_id>`, stable across retries.
- `Webhook-Timestamp`: Unix seconds, refreshed for each attempt.
- `Webhook-Signature`: `v1=<hex HMAC-SHA256>` using the configured secret over
  the exact bytes `Webhook-Id + "." + Webhook-Timestamp + "." + body`.

Receivers must verify HMAC in constant time, reject timestamps outside their
chosen clock-skew window (recommended five minutes), and deduplicate the stable
webhook ID. Delivery is **at least once**, not exactly once: a crash after receipt
and before recording success can resend the same ID/body with a new timestamp.
Use TLS and never log the secret. Rotate the endpoint secret after suspected
exposure; queued old-revision deliveries are skipped, not sent to a new target.

Only 2xx is success. Redirects are not followed. Retries are bounded to six
attempts with 1/2/4/8/16 minute delays. Webhooks run on their own goroutine,
two-minute context and drain loop, independently of email; slow destinations
cannot consume email's timeout/retry budget, and webhook-only backlogs drain
across batches. A batch leases at most ten rows for five
minutes; each HTTP attempt has a ten-second ceiling. Completion and delivery-log
writes are one transaction, fenced by the held lease. A crashed worker can be
retried after lease expiry. Disabling/replacing an endpoint skips unclaimed old
deliveries; a send already claimed can still finish. This is not an instantaneous
network cancellation mechanism.

DNS is resolved on every connection. All answers must be public unicast
addresses; private, loopback, link-local, shared-address, documentation,
benchmark, translation and reserved ranges are refused. The socket connects to
the checked IP, retaining TLS hostname verification. Environment proxies and
connection reuse are disabled. Failed attempts store generic errors, never
receiver bodies, secret-bearing headers or destination URLs.

The existing budget event-log endpoint includes `channel=webhook`, endpoint
revision, status and timestamp. Budget thresholds are usage notifications, not
wallet-debit evidence; dispatch never mutates financial tables.

## Local verification

Tests use a synthetic local TLS receiver (a test-only transport bypasses public
destination dialing), a separate production-transport SSRF test, and disposable
PostgreSQL 18 database. Never configure a local-IP production escape hatch.
Run the core `notifywebhook`, `notificationwebhookrepo`, usage-handler and budget
alert packages with `-race`; set `TOKAMAK_CORE_TEST_DB_DSN` only to a disposable
database. Gateway route-policy tests pin the tenant permission.

These checks are not staging, production delivery or browser acceptance.
