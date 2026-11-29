import { useCallback, useMemo, useState } from "react";
import { Loader2 } from "lucide-react";
import { Button } from "@tokamak/ui";

import { billingService } from "@/services/billing-service";
import {
  billingReturnUrl,
  isPaymentProvider,
  type CardFormHandle,
  type IntentRef,
  type PaymentAdapter,
  type PaymentAdapterRegistry,
} from "@/lib/payment-adapter";
import {
  PurchaseAlreadyOpen,
  PurchaseProtectionUnavailable,
  UnverifiedPurchaseScope,
  useBillingStore,
} from "@/stores/billing-store";
import { useBillingAccountStore } from "@/stores/billing-account-store";
import { useOrganizationStore } from "@/stores/organization-store";
import { cardLabel } from "./billing-account-presenters";
import {
  CANNOT_QUOTE,
  currencySymbol,
  describeScale,
  explainRefusal,
  feeNote,
  formatAmount,
  purchaseBounds,
  validateAmount,
} from "./billing-presenters";
import { BillingBanner } from "./billing-banner";
import { BillingDialog } from "./billing-dialog";

// Amounts worth offering as one click. They are FILTERED against the schedule
// the service published rather than shown unconditionally: a preset button that
// mints an amount the service will refuse is a trap with a large target.
const PRESETS = ["10", "25", "50", "100"];

/** The saved-card picker's value for "enter a new card". */
const NEW_CARD = "new";

interface DepositFormProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  description: string;
  /** The organization the purchase is for. Every call is scoped to it. */
  orgId: number;
  disabled?: boolean;
  disabledReason?: string;
  /**
   * The card-entry adapters, one per provider the deployment published. The
   * DEFAULT provider's is loaded when `adapterReady` is true; the one a purchase
   * actually drives is chosen from the deposit RESPONSE's `provider` (MP-11).
   */
  adapters: PaymentAdapterRegistry;
  adapterReady: boolean;
}

/**
 * ElementsStep is the second half of an Elements-mode purchase: the deposit
 * exists, the intent is open at the provider, and the customer is entering a
 * card against its client secret. It is state of THIS FORM rather than of the
 * store because the store's job ends when the purchase exists — the pending
 * record it wrote is what makes "cancel, then click again" replay the same
 * intent instead of minting a second one.
 */
interface ElementsStep {
  created: BillingDepositCreated;
  /** The intent the form confirms against, on the provider that minted it. */
  ref: IntentRef;
  adapter: PaymentAdapter;
}

export function DepositForm({
  orgId,
  disabled,
  disabledReason,
  adapters,
  adapterReady,
  open,
  onOpenChange,
  description,
}: DepositFormProps) {
  const [amount, setAmount] = useState(
    () => useBillingStore.getState().pendingPurchase?.amount ?? "25",
  );
  const focusReview = useCallback((node: HTMLHeadingElement | null) => {
    node?.focus();
  }, []);
  const orgName = useOrganizationStore(
    (s) =>
      s.organizations.find((o) => o.id === orgId)?.name ?? "this organization",
  );
  const [review, setReview] = useState<{
    key: string;
    result: BillingQuoteReview;
  } | null>(null);
  // Currency and purchase bounds come from the current server response.
  const credits = useBillingStore((s) => s.credits);
  const billingGeneration = useBillingStore((s) => s.generation);
  const bounds = useMemo(() => purchaseBounds(credits), [credits]);
  // The bounds' currency when there are bounds; otherwise whatever the wallet
  // said, which is still the unit its figures are in even when nothing can be
  // sold. Neither exists on a gateway that predates D2, and then the amounts
  // render unlabelled rather than in an invented unit.
  const currency = bounds?.currency ?? credits?.currency;
  const fee = feeNote(bounds);
  const presets = useMemo(
    () => PRESETS.filter((p) => validateAmount(p, bounds) === null),
    [bounds],
  );
  // A refusal this form raised itself, distinct from the store's — an
  // unusable checkout URL is not a billing refusal and must not be rendered as
  // one.
  const [localError, setLocalError] = useState<string | null>(null);
  // True while the active organization is being re-confirmed with the server.
  const [confirming, setConfirming] = useState(false);
  const startDeposit = useBillingStore((s) => s.startDeposit);
  const isDepositing = useBillingStore((s) => s.isDepositing);
  const depositError = useBillingStore((s) => s.depositError);
  // The session this browser started and has not seen finish. It survives the
  // trip to the payment provider, which is the point: without it, "cancel, then
  // click again" started a SECOND payable session for the same money.
  const pending = useBillingStore((s) => s.pendingPurchase);
  // BROWSER-WIDE, and shown whatever organization is active: the reload that
  // follows the switch which caused it usually lands somewhere else, and a
  // customer who can only see "blocked" with no way to acknowledge is stuck.
  const unverified = useBillingStore((s) => s.unverifiedPurchase);
  const forgetPendingPurchase = useBillingStore((s) => s.forgetPendingPurchase);
  const acknowledgeUnverifiedPurchase = useBillingStore(
    (s) => s.acknowledgeUnverifiedPurchase,
  );

  // D2: how this deployment takes a card, and the cards it already has.
  const config = useBillingAccountStore((s) => s.config);
  const cards = useBillingAccountStore((s) => s.cards);
  const elementsMode = config?.card_entry === "elements";
  const canSaveDuringPurchase = config?.default_provider === "stripe";
  const [cardChoice, setCardChoice] = useState<string>(NEW_CARD);
  const [saveCard, setSaveCard] = useState(false);
  const [step, setStep] = useState<ElementsStep | null>(null);
  const [formHandle, setFormHandle] = useState<CardFormHandle | null>(null);
  const [paying, setPaying] = useState(false);
  const onFormReady = useCallback((handle: CardFormHandle | null) => {
    setFormHandle(handle);
  }, []);
  // The picker's value is validated against the list on every render rather
  // than reset by an effect: a card removed while selected falls back to "new".
  const chosenCard =
    cards.find((c) => c.payment_method_id === cardChoice) ?? null;
  const usingSavedCard = elementsMode && chosenCard !== null;

  const reviewKey = JSON.stringify([
    orgId,
    billingGeneration,
    amount,
    currency,
    config?.card_entry,
    credits?.purchase,
    config?.default_provider,
    chosenCard?.payment_method_id,
    saveCard,
    pending?.opKey,
  ]);
  const reviewed = review?.key === reviewKey ? review.result : null;
  const validation = validateAmount(amount, bounds);
  const refusal = explainRefusal(depositError);
  // NO SCHEDULE, NO QUOTE. The form refuses outright rather than falling back to
  // limits this build carries: a UI that validates against numbers the service
  // will reject sends a customer to a payment page to be refused there, and one
  // that rejects amounts the service would have taken loses a sale for a rule
  // nobody enforces. Saying "not right now" is the honest answer to a question
  // this screen genuinely cannot answer.
  const cannotQuote = bounds === null;

  /**
   * finish is the ONE exit from an Elements purchase that did not error: a
   * top-level navigation to the same URL the provider's redirect leg lands on.
   * The landing re-reads the deposit under this organization's scope and says
   * what the SERVICE says happened — never what this browser believes.
   */
  function finish(depositId: string) {
    window.location.assign(
      billingReturnUrl(window.location.origin, "deposit", depositId),
    );
  }

  async function handleSubmit(event: React.FormEvent) {
    event.preventDefault();
    if (validation || isDepositing || confirming || disabled) return;
    // Unreachable while `validation` refuses everything without bounds, and kept
    // anyway: the currency on the wire is the SERVICE'S, read off the schedule
    // this amount was validated against, and there is no other value this form
    // is entitled to send.
    if (!bounds) {
      setLocalError(CANNOT_QUOTE);
      return;
    }
    setLocalError(null);

    // THE ORGANIZATION STORE IS THE SOURCE OF TRUTH FOR "WHICH TENANT AM I".
    // The billing store's `orgId` only catches up when its own fetch runs, so
    // between a switch and that fetch it still names the PREVIOUS org — and a
    // guard reading it would wave through exactly the purchase it exists to
    // stop.
    const org = useOrganizationStore.getState();
    if (org.activeOrganizationId !== orgId || org.isSwitching) {
      setLocalError(
        "The active organization is changing, so this purchase was not " +
          "started. Nothing has been charged. Try again once the switch has " +
          "finished.",
      );
      return;
    }

    // THE SERVER IS ASKED, not this tab's memory of it. Another tab — or
    // another device — can have switched the active organization since this one
    // last looked, and every in-memory flag would still say otherwise. A
    // purchase is worth a round trip to be sure whose wallet it funds.
    //
    // IT STILL ONLY NARROWS THE WINDOW, and it is kept for that. Another tab can
    // move the gateway's active organization after this answer arrives and
    // before the POST is processed, so no amount of asking beforehand can
    // establish which tenant a purchase landed in. What CAN establish it is the
    // gateway's assertion on the response itself (`X-Tokamak-Organization-Id`),
    // which the store now checks and refuses to file or open a purchase against
    // when it disagrees.
    //
    // So the two do different jobs and neither replaces the other: this one
    // catches the common case EARLY, before a purchase exists, which is much
    // cheaper than catching it afterwards with a support ticket; and it remains
    // the only guard at all on a gateway that predates the header.
    setConfirming(true);
    // The organization store records a failure and KEEPS the previous id, so
    // "the id still matches" is not evidence that anything was confirmed. The
    // error slot is cleared first so what is read afterwards belongs to THIS
    // attempt.
    useOrganizationStore.setState({ lastError: null });
    try {
      await useOrganizationStore.getState().fetchOrganizations(true);
    } finally {
      setConfirming(false);
    }
    const confirmed = useOrganizationStore.getState();
    if (confirmed.lastError) {
      setLocalError(
        "This browser could not confirm which organization it is acting for " +
          `(${confirmed.lastError}), so the purchase was not started. Nothing ` +
          "has been charged. Try again in a moment.",
      );
      return;
    }
    if (confirmed.activeOrganizationId !== orgId || confirmed.isSwitching) {
      setLocalError(
        "This browser was acting for a different organization than the screen " +
          "showed — most likely because another tab switched it. Nothing has " +
          "been charged. Reload and try again.",
      );
      return;
    }

    if (!reviewed) {
      setConfirming(true);
      try {
        const result = await billingService.getDepositQuote(
          orgId,
          amount,
          bounds.currency,
          pending?.opKey,
        );
        const active = useOrganizationStore.getState();
        if (
          active.activeOrganizationId === orgId &&
          !active.isSwitching &&
          useBillingStore.getState().generation === billingGeneration
        ) {
          setReview({ key: reviewKey, result });
        }
      } catch (err) {
        setLocalError(
          err instanceof Error
            ? err.message
            : "Could not load the purchase quote. Try again.",
        );
      } finally {
        setConfirming(false);
      }
      return;
    }

    try {
      // THE CARD-ENTRY HALF RIDES ALONG; THE INTENT IS THE MONEY. The store
      // keys idempotency on (org, amount, currency) exactly as before, so every
      // double-charge guard it carries — the pre-POST record, the Web Lock, the
      // tombstones — applies to an Elements purchase unchanged.
      const created = await startDeposit(orgId, amount, bounds.currency, {
        reviewedQuoteId: reviewed.review_id,
        mode: config?.card_entry,
        paymentMethodId: usingSavedCard
          ? chosenCard.payment_method_id
          : undefined,
        savePaymentMethod:
          !usingSavedCard && elementsMode && canSaveDuringPurchase && saveCard
            ? true
            : undefined,
      });

      // THE ORGANIZATION MAY HAVE CHANGED WHILE THIS WAS IN FLIGHT. Navigating
      // now would send the user to a checkout page that funds the organization
      // they just left — a purchase made for the wrong tenant, and one they
      // consented to for a different one. (The store raises
      // `UnverifiedPurchaseScope` for the case where it cannot even say which
      // tenant the purchase landed in; this covers the plain switch.)
      const after = useOrganizationStore.getState();
      if (after.activeOrganizationId !== orgId || after.isSwitching) {
        setLocalError(
          "The active organization changed while this purchase was starting, " +
            "so it was not opened. The purchase is saved as " +
            `${created.deposit_id}; resume it from the organization it belongs ` +
            "to rather than starting another one.",
        );
        return;
      }

      // WHICH PROVIDER AND WHICH LEG ARE DECIDED BY THE RESPONSE, not by this
      // form's belief about the deployment (MP-5, MP-11). The adapter is the
      // response's provider's — the deployment's default for a new card, the
      // card's own provider for a saved one — loaded from the configuration the
      // service published for it.
      if (!isPaymentProvider(created.provider)) {
        setLocalError(
          "The billing service created the purchase but did not name its payment " +
            `provider, so this app cannot pay it. Quote purchase id ${created.deposit_id} to support.`,
        );
        return;
      }
      let providerAdapter: PaymentAdapter;
      try {
        providerAdapter = await adapters.get(created.provider);
      } catch (err) {
        setLocalError(
          `${err instanceof Error ? err.message : "The payment form could not be loaded."} ` +
            `The purchase is saved as ${created.deposit_id}; submitting the same amount retries it.`,
        );
        return;
      }
      // THE LOAD WAS AN AWAIT, and the organization can have changed under it.
      // Nothing below — a hosted launch, a 3DS step, a mounted card form — may run
      // for a purchase that belongs to the organization the user just left.
      const afterLoad = useOrganizationStore.getState();
      if (afterLoad.activeOrganizationId !== orgId || afterLoad.isSwitching) {
        setLocalError(
          "The active organization changed while the payment form was loading, so " +
            `the purchase was not opened. It is saved as ${created.deposit_id}; resume it ` +
            "from the organization it belongs to.",
        );
        return;
      }
      const currency = created.quote?.currency ?? bounds.currency;

      // A hosted purchase: a server-minted URL (Stripe) or a launch the browser
      // performs itself from the intent id and client secret (Airwallex). Either
      // way it is a TOP-LEVEL NAVIGATION away from an authenticated origin, so
      // the adapter validates what it is given before going — "the backend sent
      // it" is provenance rather than an invariant.
      if (created.checkout_url || created.hosted_launch) {
        const launched = await providerAdapter.launchHosted(
          created.hosted_launch ?? { url: created.checkout_url },
          {
            successUrl: billingReturnUrl(
              window.location.origin,
              "deposit",
              created.deposit_id,
            ),
            cancelUrl: billingReturnUrl(
              window.location.origin,
              "deposit",
              created.deposit_id,
            ),
          },
          currency,
        );
        if ("error" in launched) {
          // NOT "nothing has been charged". The same operation key can REPLAY a
          // purchase that already exists and may already have settled, so the
          // create response does not license a claim about the money — only
          // about what this page did.
          setLocalError(
            `${launched.error} Quote purchase id ${created.deposit_id} to support to find out ` +
              "where it stands.",
          );
        }
        return;
      }

      if (!created.client_secret) {
        setLocalError(
          "The billing service created the purchase but returned neither a " +
            "checkout link nor a card form to pay it with. Quote purchase id " +
            `${created.deposit_id} to support.`,
        );
        return;
      }

      const ref: IntentRef = {
        provider: created.provider,
        clientSecret: created.client_secret,
        intentId: created.payment_intent_id ?? "",
        currency,
      };

      if (usingSavedCard) {
        // THE SERVICE CONFIRMED THE SAVED CARD SERVER-SIDE. Either the issuer
        // wants a step from the customer (3DS), which the adapter runs, or it
        // is done. Either way the OUTCOME is read from the deposit on the
        // return leg — "succeeded" from a browser is a hint, not a fact.
        if (created.requires_action) {
          setPaying(true);
          const result = await providerAdapter.handleNextAction(ref);
          setPaying(false);
          if ("error" in result) {
            setLocalError(
              `${result.error} The purchase is saved as ${created.deposit_id}; ` +
                "submitting the same amount retries it rather than starting another.",
            );
            return;
          }
        }
        finish(created.deposit_id);
        return;
      }

      // A NEW CARD. The provider's form mounts against the intent and the
      // customer confirms in place.
      setStep({ created, ref, adapter: providerAdapter });
    } catch (err) {
      // A PURCHASE WHOSE TENANT CANNOT BE ESTABLISHED gets said out loud. The
      // store raises this when a switch overtook the POST: the deposit exists,
      // for an organization this client cannot name, so the only honest thing
      // is the id and an instruction not to buy again.
      if (err instanceof UnverifiedPurchaseScope) {
        setLocalError(err.message);
        return;
      }
      // A DIFFERENT AMOUNT WHILE ONE SESSION IS OPEN. The open one is still
      // payable, so this is a decision to make two purchases — and the store
      // refuses to let it happen by way of editing a field.
      if (err instanceof PurchaseAlreadyOpen) {
        setLocalError(err.message);
        return;
      }
      // THIS BROWSER CANNOT REMEMBER THE ATTEMPT, so it cannot promise that a
      // retry would not charge twice. Nothing was sent.
      if (err instanceof PurchaseProtectionUnavailable) {
        setLocalError(err.message);
        return;
      }
      // Otherwise the store keeps the refusal whole and it is rendered below.
      // Nothing is thrown onward: a failed purchase is a state of this form
      // rather than an error the page should stop for.
    }
  }

  async function handlePay() {
    const acting = useOrganizationStore.getState();
    if (
      !step ||
      !formHandle ||
      paying ||
      disabled ||
      acting.isSwitching ||
      acting.activeOrganizationId !== orgId
    )
      return;
    setLocalError(null);
    setPaying(true);
    const returnUrl = billingReturnUrl(
      window.location.origin,
      "deposit",
      step.created.deposit_id,
    );
    const result = await step.adapter.confirmPayment(
      step.ref,
      formHandle,
      returnUrl,
    );
    setPaying(false);
    const active = useOrganizationStore.getState();
    if (
      active.isSwitching ||
      active.activeOrganizationId !== orgId ||
      useBillingStore.getState().generation !== billingGeneration
    )
      return;
    if ("error" in result) {
      // THE INTENT IS STILL OPEN and the pending record still names it, so the
      // customer can fix the card and try again against the SAME purchase.
      setLocalError(result.error);
      return;
    }
    // Whatever the provider said, the deposit is re-read on the return leg.
    finish(step.created.deposit_id);
  }

  const gross = step?.created.quote?.gross;
  const grossCurrency = step?.created.quote?.currency ?? currency;

  // ── Step two: the card, against an intent that already exists ─────────────
  const content = step ? (
    <div className="space-y-4" data-testid="deposit-pay-step">
      <BillingBanner
        tone="warning"
        title={`Pay ${formatAmount(gross, grossCurrency)} to add ${formatAmount(step.created.quote?.principal, grossCurrency)} of credit`}
        detail={
          `Credit goes to ${orgName}. Purchase ${step.created.deposit_id}. The charge includes a ` +
          `${formatAmount(step.created.quote?.fee, grossCurrency)} processing fee` +
          (step.created.quote?.tax && step.created.quote.tax !== "0"
            ? ` and ${formatAmount(step.created.quote.tax, grossCurrency)} tax`
            : "") +
          ". Your card details go to the payment provider, not to Tokamak."
        }
      />
      <step.adapter.CardForm
        {...step.ref}
        mode="payment"
        onReady={onFormReady}
      />
      {localError && (
        <BillingBanner
          tone="blocked"
          title="The payment was not confirmed"
          detail={localError}
        />
      )}
      <div className="flex flex-wrap items-center gap-2">
        <Button
          type="button"
          onClick={() => void handlePay()}
          disabled={!formHandle || paying || disabled}
          data-testid="deposit-pay"
        >
          {paying && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
          Pay {formatAmount(gross, grossCurrency)}
        </Button>
        <Button
          type="button"
          variant="ghost"
          disabled={paying}
          onClick={() => {
            // Back to the amount. The purchase is NOT forgotten: it is still
            // payable, the pending record says so, and submitting the same
            // amount replays it.
            setStep(null);
            setLocalError(null);
          }}
        >
          Back
        </Button>
      </div>
    </div>
  ) : (
    <form
      onSubmit={handleSubmit}
      className="space-y-4"
      data-testid="deposit-form"
    >
      {/*
        THE SERVICE PUBLISHED NO PRICE LIST, SO THIS FORM DOES NOT PRICE
        ANYTHING. The alternative was to fall back on limits compiled into this
        build, which is how a customer gets told a rule the service does not
        enforce — refused at the payment page for an amount this screen accepted,
        or refused here for one the service would have taken.
      */}
      {cannotQuote && (
        <BillingBanner
          tone="warning"
          title="Credit cannot be purchased right now"
          detail={CANNOT_QUOTE}
        />
      )}

      <div className="space-y-2">
        <label htmlFor="deposit-amount" className="text-sm font-medium">
          Amount to add
        </label>
        <div className="flex flex-wrap items-center gap-2">
          <div className="flex items-center rounded-md border px-3 py-2">
            {/*
              THE SERVICE'S UNIT, not a dollar sign and not a build-time
              setting. The POST carries the fee schedule's currency, so a
              hard-coded "$" described a euro charge as dollars — right beside
              the field the customer types into. When the service named no
              currency, nothing is shown rather than a symbol nobody vouched for.
            */}
            <span className="mr-1 text-muted-foreground">
              {currencySymbol(currency)}
            </span>
            <input
              id="deposit-amount"
              inputMode="decimal"
              value={amount}
              onChange={(e) => {
                setAmount(e.target.value);
                setReview(null);
              }}
              disabled={cannotQuote}
              className="w-28 bg-transparent tabular-nums outline-none disabled:opacity-60"
              aria-describedby="deposit-amount-help"
              aria-invalid={validation !== null}
              data-testid="deposit-amount"
            />
          </div>
          {presets.map((preset) => (
            <button
              key={preset}
              type="button"
              onClick={() => {
                setAmount(preset);
                setReview(null);
              }}
              className="rounded-md border px-3 py-2 text-sm hover:bg-muted"
            >
              {formatAmount(preset, currency, 0)}
            </button>
          ))}
        </div>
        <p id="deposit-amount-help" className="text-xs text-muted-foreground">
          {validation ??
            (bounds
              ? `Between ${formatAmount(bounds.minAmount, currency, 0)} and ` +
                `${formatAmount(bounds.maxAmount, currency, 0)}, ` +
                // THE SCHEDULE'S PRECISION, not two digits. The rule a customer
                // reads before typing has to be the rule the validator applies,
                // or the form contradicts itself on a zero- or three-decimal
                // currency.
                `${describeScale(bounds.minorUnitScale)}. ` +
                // THE FEE IS PUBLISHED, not alluded to. The service sends the
                // rate as an exact rational and the minimum as an amount, so
                // "5.5% (minimum $0.80)" is a statement rather than the old
                // "a processing fee is added" — which told a customer there was
                // a cost without telling them what it was.
                (fee ??
                  "A processing fee is added to the payment and shown before you pay.")
              : CANNOT_QUOTE)}
        </p>
      </div>

      {/*
        WHICH CARD, in Elements mode. A saved card is charged server-side on the
        POST; "new card" mounts the Payment Element after the purchase exists.
        The picker is hidden in Checkout mode, where the hosted page owns the
        card, and when there is nothing saved yet.
      */}
      {elementsMode && cards.length > 0 && (
        <fieldset className="space-y-2" data-testid="deposit-card-picker">
          <legend className="text-sm font-medium">Pay with</legend>
          {cards.map((card) => (
            <label
              key={card.payment_method_id}
              className="flex items-center gap-2 text-sm"
            >
              <input
                type="radio"
                name="deposit-card"
                value={card.payment_method_id}
                aria-label={`${cardLabel(card)}${card.is_default ? ", default card" : ""}`}
                checked={cardChoice === card.payment_method_id}
                onChange={() => {
                  setCardChoice(card.payment_method_id);
                  setReview(null);
                }}
              />
              <span>
                {cardLabel(card)}
                {card.is_default ? (
                  <span className="ml-2 text-xs text-muted-foreground">
                    default
                  </span>
                ) : null}
              </span>
            </label>
          ))}
          <label className="flex items-center gap-2 text-sm">
            <input
              type="radio"
              name="deposit-card"
              value={NEW_CARD}
              checked={cardChoice === NEW_CARD}
              onChange={() => {
                setCardChoice(NEW_CARD);
                setReview(null);
              }}
            />
            <span>A new card</span>
          </label>
        </fieldset>
      )}
      {elementsMode && !usingSavedCard && canSaveDuringPurchase && (
        <label className="flex items-center gap-2 text-sm">
          <input
            type="checkbox"
            checked={saveCard}
            onChange={(e) => {
              setSaveCard(e.target.checked);
              setReview(null);
            }}
            data-testid="deposit-save-card"
          />
          <span>Save this card for later purchases and auto top-up</span>
        </label>
      )}

      {refusal && (
        <BillingBanner
          tone="blocked"
          title={refusal.title}
          detail={refusal.detail}
        />
      )}

      {!refusal && depositError != null && (
        <BillingBanner
          tone="blocked"
          title="The purchase could not be started"
          detail={
            depositError instanceof Error
              ? depositError.message
              : "Something went wrong reaching the billing service. Nothing has been charged."
          }
        />
      )}

      {localError && (
        <BillingBanner
          tone="blocked"
          title={
            elementsMode
              ? "The purchase was not completed"
              : "Checkout was not opened"
          }
          detail={localError}
        />
      )}

      {/*
        A PURCHASE THIS CLIENT CANNOT ATTRIBUTE. The organization changed while
        it was being created, so it exists for a tenant nobody here can name.
        Replaying it would open a checkout for that unknown organization, so the
        only paths out are support or an explicit abandon.
      */}
      {unverified && (
        <div className="space-y-2 rounded-md border border-red-200 bg-red-50 p-3 text-xs text-red-900 dark:border-red-900/50 dark:bg-red-900/20 dark:text-red-200">
          <p>
            A purchase was created while the active organization was changing,
            so this browser cannot say which organization it belongs to (id{" "}
            {unverified.depositId}). It will not be re-opened from here. Quote
            that id to support.
          </p>
          {/*
            ITS OWN ACKNOWLEDGEMENT, tied to the id shown above. Folding it into
            "start a separate purchase" meant abandoning an ordinary session in
            one organization silently released a block about a purchase that may
            belong to another — one the customer never saw.
          */}
          <button
            type="button"
            onClick={() =>
              void acknowledgeUnverifiedPurchase(unverified.depositId)
            }
            className="underline underline-offset-2"
          >
            I have quoted that id to support — unblock purchases
          </button>
        </div>
      )}

      {/*
        AN OPEN SESSION IS STILL PAYABLE. Clicking again replays it rather than
        starting a second one — the button below says so — and starting a
        genuinely separate purchase is a deliberate act rather than the
        accidental consequence of clicking twice.
      */}
      {pending && !pending.scopeUnverified && (
        <div className="space-y-2 rounded-md border border-amber-200 bg-amber-50 p-3 text-xs text-amber-900 dark:border-amber-900/50 dark:bg-amber-900/20 dark:text-amber-200">
          <p>
            {pending.depositId ? (
              <>
                A purchase of{" "}
                {formatAmount(pending.amount, pending.currency || currency)} is
                already open (id {pending.depositId}). Submitting the same
                amount re-opens THAT payment rather than starting another one —
                a payment you walked away from can still be completed until it
                expires.
              </>
            ) : (
              <>
                A purchase of{" "}
                {formatAmount(pending.amount, pending.currency || currency)} was
                started and this browser never saw the answer. It may exist.
                Submitting the same amount asks the billing service to finish
                THAT attempt rather than making a second one.
              </>
            )}
          </p>

          <button
            type="button"
            onClick={() => void forgetPendingPurchase(orgId, pending.opKey)}
            className="underline underline-offset-2"
          >
            Start a separate purchase instead
          </button>
        </div>
      )}

      {disabled && disabledReason && (
        <p className="text-xs text-muted-foreground">{disabledReason}</p>
      )}

      {elementsMode && !adapterReady && (
        <p className="text-xs text-muted-foreground">
          The payment form is still loading…
        </p>
      )}

      {reviewed && (
        <div
          role="status"
          className="rounded-lg border p-4 space-y-2"
          data-testid="purchase-quote-review"
        >
          <h4 ref={focusReview} tabIndex={-1} className="font-medium">
            {reviewed.replayed ? "Resume existing purchase" : "Review purchase"}{" "}
            &middot; {orgName}
          </h4>
          <dl className="grid grid-cols-2 gap-2 text-sm">
            <dt>Credit added</dt>
            <dd>
              {formatAmount(reviewed.quote.principal, reviewed.quote.currency)}
            </dd>
            <dt>Processing fee</dt>
            <dd>{formatAmount(reviewed.quote.fee, reviewed.quote.currency)}</dd>
            <dt>Tax</dt>
            <dd>{formatAmount(reviewed.quote.tax, reviewed.quote.currency)}</dd>
            <dt className="font-medium">Total payment</dt>
            <dd className="font-medium">
              {formatAmount(reviewed.quote.gross, reviewed.quote.currency)}
            </dd>
          </dl>
          <p className="text-xs text-muted-foreground">
            {reviewed.replayed
              ? "This is the original purchase quote. Continuing recovers that purchase; it may already have been paid."
              : "No payment has been submitted. Changing the amount or card requires another review."}
          </p>
        </div>
      )}

      <Button
        type="submit"
        disabled={
          !!validation ||
          isDepositing ||
          confirming ||
          paying ||
          disabled ||
          (elementsMode && !adapterReady)
        }
        data-testid="deposit-submit"
      >
        {(isDepositing || confirming || paying) && (
          <Loader2 className="mr-2 h-4 w-4 animate-spin" />
        )}
        {!reviewed
          ? "Review purchase"
          : reviewed.replayed
            ? "Resume purchase"
            : usingSavedCard
              ? `Pay ${formatAmount(reviewed.quote.gross, reviewed.quote.currency)} with ${cardLabel(chosenCard)}`
              : elementsMode
                ? "Continue to payment"
                : "Continue to checkout"}
      </Button>
    </form>
  );
  return (
    <BillingDialog
      open={open}
      onOpenChange={onOpenChange}
      title={`Add credit · ${orgName}`}
      description={description}
      busy={paying || confirming || isDepositing}
      returnFocusId="add-credit"
    >
      {content}
    </BillingDialog>
  );
}
