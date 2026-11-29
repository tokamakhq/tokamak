# Billing simplification plan

> **Status: delivered.** Implemented 2026-09-09. Kept as the design record; the current behavior is described in [ARCHITECT.md](../../ARCHITECT.md) under *Credits, payment and settlement*. Moved here from the repository root on 2026-09-30.

Status: implemented in this PR; not deployed. Reviewed 2026-09-09 in Chrome's Acme profile at [staging billing](https://stag.example.com/settings/billing). Local source baseline: `8d451ea57ae940d3a3b73216270bf85d8726bd4a`, with pre-existing unrelated working-tree changes. The deployed revision was not established.

## Direction

Make billing answer three questions immediately: **How much credit is available? How do I add more? Where is my payment or receipt?** Keep the current visual language and organization context. Show optional setup and financial explanations when users open the relevant action.

Use one compact overview, one focused Add credit flow, and one expandable Payment history section. Avoid adding several top-level tabs to solve a page-length problem. Keep Usage & spending as its existing linked workspace.

## Observed problems

| Priority | Evidence from the live page | Proposed change |
|---|---|---|
| P1 | The header includes a long billing-versus-budgets explanation. A green active banner repeats the available balance, followed by another balance card and explanation. | One balance card with one Add credit button. Normal active status is a small label; prominent banners are reserved for actionable conditions. Move the conceptual explanation into How billing works. |
| P1 | Amount entry, saved cards, auto top-up fields and purchases all occupy the same long page. Payment history is below the fold at the observed desktop viewport. | Show compact card/auto top-up rows and recent payments on the overview. Open forms only after Add credit, Manage cards or Set up is chosen. |
| P1 | Auto top-up is off with no saved card. It still displays a disabled switch, warning banner, two empty fields and immediate validation text. | Show “Auto top-up · Off” and Set up. Explain the saved-card prerequisite inside setup; validate after field interaction or submission. |
| P1 | Purchase history emphasizes Credited and Notes. The normal row does not show the total payment, and Purchase details currently reveals only the reference ID. | Make payments easy to reconcile: show payment total, credit added, status and receipt. Put fee/tax breakdown and reference inside a useful detail view. |
| P2 | Customer copy includes “The billing service refuses to enable it with nothing to charge” and several explanations of request admission/settlement. | Use task language such as “Add a card to use auto top-up.” Keep essential consequences visible at the relevant decision. |
| P2 | The exact balance has more fractional digits than ordinary card payments. | Show it only once with clearer typography. Preserve exact decimal formatting initially; do not change the shared formatter or silently round spendable credit. |

The current purchase review is worth retaining: it names the organization and separates credit, processing fee, tax and total. The review action was inspected without continuing to payment. Source confirms the quote operation has no provider calls or financial writes.

## Proposed overview

1. **Header:** Billing & credits, short active-account context, and View usage & spending.
2. **Available credit:** one prominent exact amount and Add credit. Small active-status text. Balance details contains wallet funds, pending-request holds, lifetime totals, exact update time and support reference.
3. **Payment setup:** two compact rows: Saved cards with a short summary and Manage/Add card; Auto top-up with Off/On/Needs attention and Set up/Edit. Render these only when supported by deployment configuration.
4. **Recent payments:** up to five recent records, a direct receipt action when available, and View all payments opening the full history in place. Preserve the server cursor and the account-wide source.
5. **How billing works:** collapsed secondary explanation linking to Usage & spending and, where authorized, Budgets & limits. Explain prepaid funds, fees and the distinction between usage cost and settled wallet charges here.

Keep debt, frozen-account conditions, interrupted payments, required payment action and stale/unreadable data visible. A positive balance is not proof that every model/request is available. Do not label it “Ready to use” based only on credit.

## Focused flows

### Add credit

- Add credit opens a focused dialog on desktop and a full-width sheet on mobile, using root shared UI primitives.
- Show the active account, amount presets allowed by the server schedule, custom amount, minimum/maximum and a short fee note. Reuse the existing amount validation and decimal strings.
- Retain Review purchase, then the server-confirmed credit/fee/tax/total breakdown. Distinguish Continue to payment for new-card/hosted checkout from a saved-card action that actually charges the displayed total.
- Keep card saving optional and explicit. Buying credit must not require enabling auto top-up.
- If amounts, account, card, fee schedule or quote validity change, require a fresh review. Preserve the current operation key across retries and resumed purchases.
- Show debt repayment and any resulting reduction in spendable credit when relevant. Do not promise every deposit increases available credit by its face value.
- After provider return, use the server result to show Credit added, Payment processing, Payment failed or Action needed. Do not treat a redirect as payment success.
- Closing/reopening the dialog must preserve recovery for any purchase already started. Do not silently discard pending provider sessions or mint another purchase.

### Auto top-up

- Off state has no live form, warning or disabled toggle. Set up starts the flow.
- Step 1: choose a saved default card or add one using the existing provider component. Return to setup after the card is confirmed by the service; explicitly handle making it default.
- Step 2: enter “When credit falls below” and “Add this much credit.” Offer editable suggestions only if valid under the current server schedule; never save them automatically.
- Step 3: show a plain sentence summarizing trigger, credit added, charged card and per-top-up fee/total, with tax qualification when needed. Require an explicit Enable auto top-up action.
- Once enabled, the overview shows a one-line rule and Edit/Turn off actions. Disabling must continue to work even when stored amounts are invalid under a newer schedule.
- Distinguish user-disabled from service-disabled after a payment failure. The latter needs a visible recovery action; do not flatten both to Off.
- No monthly auto top-up cap is proposed: the current customer contract does not expose one. Usage budgets remain separate from wallet funding.

### Payment history and receipts

- Use the heading Payment history; do not call it a complete transaction ledger, because this is a deposit list rather than all wallet debits.
- Desktop columns: Date, Payment, Credit added, Status, Receipt. Mobile uses labeled stacked rows.
- For completed payments, use the deposit's original quote gross as the payment total and credited principal as credit added. Pending/failed rows must label the quote as a quoted total and must not imply it was charged.
- Detail view: original credit amount, fee, tax, payment total, card when available, debt repayment, refunds/reversals and support reference. Clearly distinguish historical payment from later adjustments.
- Keep needs-attention, pending, failed, refunded and dispute/reversal distinctions. Do not hide a material reduction behind a generic success badge.
- Show only receipts actually available under the configured receipt mode. Preserve existing receipt retrieval, organization verification and safe external-link behavior.
- Empty means the server returned no purchases. Loading, service failure, partial local fallback and paging errors must remain distinct.

## Implementation sequence

| Step | Work | Existing implementation |
|---|---|---|
| 1: Reduce default density | Shorten header; merge normal wallet status into balance; move explanations to disclosure; compact optional setup rows; hide untouched/off-state validation. | [Route](../../tokamak-web/src/routes/settings/billing.tsx), [composition](../../tokamak-web/src/components/billing/billing-tab.tsx), [balance](../../tokamak-web/src/components/billing/balance-card.tsx), [auto top-up](../../tokamak-web/src/components/billing/auto-topup-card.tsx), [copy](../../tokamak-web/src/components/billing/billing-account-presenters.ts) |
| 2: Focus setup | Put existing purchase form in a dialog/sheet; add a guided auto top-up entry that returns from card setup; preserve pending-purchase state and provider modes. | [Deposit form](../../tokamak-web/src/components/billing/deposit-form.tsx), [cards](../../tokamak-web/src/components/billing/cards-card.tsx), [Payment adapters](../../tokamak-web/src/lib/payment-adapter.ts), [billing store](../../tokamak-web/src/stores/billing-store.ts), [account store](../../tokamak-web/src/stores/billing-account-store.ts) |
| 3: Improve information retrieval | Recent payments and full expandable history; show payment versus credit clearly; useful payment details and direct receipts. | [History](../../tokamak-web/src/components/billing/deposit-history.tsx), [presenters](../../tokamak-web/src/components/billing/billing-presenters.ts), [types](../../tokamak-web/src/types/billing.d.ts) |

No backend change or migration is expected for this scope. Keep route/payment-return query parameters, legacy spend redirects, and `#add-credit` / `#saved-cards` links working; an incoming anchor should open and focus the corresponding new flow. Reuse [root UI](../../packages/ui/) and retain current sidebar navigation.

## Service and policy boundaries

The [billing client](../../tokamak-web/src/services/billing-service.ts) reads credits, configuration, deposit quotes/history, cards and auto top-up under `/v1/billing`. The [gateway policies](../../tokamak-services/services/gateway/internal/server/route_policies.go) distinguish billing reads from management mutations and retain key-class restrictions. The [billing router](../../tokamak-services/services/billing/internal/http/server.go) and [self-service handlers](../../tokamak-services/services/billing/internal/http/selfserve.go) call the [deposit application](../../tokamak-services/services/billing/internal/app/deposits/), using typed billing operations and [ledger persistence](../../tokamak-services/services/billing/internal/infrastructure/ledger/). The [quote operation](../../tokamak-services/services/billing/internal/app/deposits/quotereview.go) is a read.

- Preserve active-organization `org.billing.view` / `org.billing.manage` checks and server-asserted organization matching. Platform standing grants no tenant authority.
- Close account-specific dialogs and invalidate their drafts/results on organization or identity changes; never apply a late result to the newly selected account.
- Preserve exact money strings and existing idempotency/recovery. UI simplification changes presentation, not financial truth.
- Personal accounts use the same financial machinery; adjust labels rather than creating a separate payment model.
- Preserve Elements versus Checkout capabilities and unavailable-configuration states. Do not display saved-card/auto top-up setup in an unsupported deployment.
- A billing service outage, credit refusal, missing permission and an empty account require different messages and recovery actions.

## Acceptance and validation

- At 1366 x 768, available credit, Add credit, setup summaries and the payment-history heading are visible without scrolling in the normal state. No empty auto top-up inputs or warning banner appears simply because it is off.
- At 390px and 320px widths, forms and payment rows fit without horizontal overflow. Dialogs support keyboard navigation, Escape, focus return and accessible error announcements.
- Users can open Add credit in one action, identify the account and total before committing, start optional auto top-up from one entry point, and find a recent receipt directly.
- Preserve readable debt/freeze/stale states; test zero versus tiny positive amounts without misleading rounding.
- Exercise personal/shared accounts; manager/view-only/no-access roles; organization switching while quotes/cards/history are loading; pending-payment return; quote changes; retry/reopen; Elements/Checkout; card failure; auto top-up service-disable; receipt absence and history pagination errors using designated fixtures.
- For implementation, run `pnpm --filter @tokamak/web exec tsc -b`, `pnpm --filter @tokamak/web test`, plus focused billing browser checks following [QA guidance](../../qa/README.md) and [customer UX QA](../../qa/CUSTOMER_UX.md). Use shared-component lint/build checks if those components change.
- After implementation, update [architecture](../../ARCHITECT.md) and relevant customer documentation to reflect the final behavior, not this proposal.
- Validate comprehension with a short user test: locate credit, explain credit versus total payment, set up auto top-up, retrieve a receipt. These are proposed success criteria; no participant test has been conducted.

## Review limits

Live review covered the current desktop overview, off/no-card auto top-up state, purchase-history summary and a purchase quote. No purchase was created/submitted, card saved, auto top-up rule changed or receipt downloaded. Alternate roles, mobile staging layout, error states, actual provider checkout and post-payment behavior were not exercised. Current source and the deployed UI have a small copy difference in the balance explanation, so source findings are not claims about the exact deployed build. Sample mockup values are fictional and omit customer/payment identifiers.

Implementation was based on main at `2db6168c`, preserving its newer Stripe/Airwallex adapter registry. The implementation keeps exact balance precision, compact card management and focused purchase/auto top-up dialogs. See the PR verification results and [synthetic browser suite](../../qa/billing/billing-ux.spec.ts). Human comprehension testing and real-provider checkout remain separate verification.
