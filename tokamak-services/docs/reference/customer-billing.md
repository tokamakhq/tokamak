# Customer credit purchases and review

Billing & credits names the active organization and shows its available prepaid
credit. Usage cost in analytics is a separate request-reporting figure; balance
details expose settled wallet charges, reservations, debt and purchased credit.
Budgets do not purchase or move credit.

## Purchase sequence

1. Enter the credit amount and choose a saved card or a new card.
2. Review the server-calculated credit, processing fee, tax and total payment,
   with the organization that receives the credit.
3. Confirm the saved-card payment, enter a new card, or continue to hosted
   checkout, according to the deployment's configured payment surface.
4. The return page reads the authoritative purchase and then refreshes credit.
   Pending payments are checked every five seconds for up to two minutes, with
   manual **Refresh payment status** available afterward. Parked purchases stop
   automatic polling and show their support recovery state.

Changing amount, card selection, save-card preference or organization requires
another review. Reviews and card-entry state are scoped to the billing store's
organization/identity generation. A late quote cannot populate another context.

Purchase history reflows to labeled entries on narrow screens. Tokamak receipts
are downloaded through an authenticated, organization-checked request and saved
as self-contained HTML; no session token is placed in a receipt URL. Provider
receipt links retain their separate external destination.

## API contract

`GET /v1/billing/deposit-quote?amount=25&currency=USD` requires
`org.billing.view`. It creates no deposit or provider object. It returns `quote`
(the existing exact decimal-string/minor-unit representation), `review_id`,
`replayed`, and `deposit_id` when recovering an existing purchase. The payer comes
from verified delegation claims; there is no caller-selected payer parameter.

An optional `client_operation_key` reads the original immutable quote for that
organization's operation before consulting today's fee schedule. A different
principal amount or currency for that operation is a purchase-key conflict.
This permits recovery after a lost creation response without repricing the
original payment.

`POST /v1/billing/deposits` accepts an optional `reviewed_quote_id`. The customer
app supplies the reviewed value. It binds the payer, fee schedule, currency and
exact economic terms, excluding quote time. It is an optimistic comparison,
not an authentication token. On a new purchase claim, a mismatch returns HTTP422
`reviewed_quote_changed` before commit or any provider call; the transaction
rolls back both deposit and claim. An existing operation retains the original
idempotency/replay path and immutable provider request body. Omitting the field
preserves existing clients and unattended auto top-up contracts. This is a
customer-app review guarantee and an opt-in API stale-quote guard, not a universal
consent requirement for every API caller. Existing billing authorization remains
required with or without the field.

## Deployment and verification

Deploy the billing service and customer app together for quote review. No new
migration or external service is required. The existing payment credential,
webhook, fee schedule, card-entry and per-organization activation requirements
still apply; see [billing configuration](billing.md) and the
[activation runbook](billing-activation-runbook.md). UI review does not replace
the backend's organization permissions, ledger invariants or provider evidence.

The quote/replay tests use disposable PostgreSQL schemas and a local fake
provider, including fee changes, saved-card confirmation prevention, rollback,
original-quote recovery and tenant isolation. Reproducible local browser/payment checks are documented in
[customer QA setup](../../../qa/CUSTOMER_UX.md).
