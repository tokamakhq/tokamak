import { useEffect } from "react";
import type { Stripe, StripeElements } from "@stripe/stripe-js";
import { loadStripe } from "@stripe/stripe-js/pure";
import { Elements, PaymentElement, useElements, useStripe } from "@stripe/react-stripe-js";

import { checkoutRedirectTarget } from "@/services/billing-service";
import type {
  CardFormHandle,
  CardFormProps,
  ConfirmPaymentResult,
  ConfirmSetupResult,
  LaunchResult,
  PaymentAdapter,
} from "./payment-adapter";

// The Stripe adapter: Stripe.js and the Payment Element.
//
// Everything Stripe-specific lives here so the billing screen can be written —
// and tested — against the interface in payment-adapter.ts. `redirect:
// "if_required"` everywhere: a card that needs no redirect settles in place and
// the caller navigates to the return URL itself; one that does redirect comes
// back to the same URL, so the return leg is one code path either way.

interface StripeHandle extends CardFormHandle {
  readonly adapter: "stripe";
  readonly stripe: Stripe;
  readonly elements: StripeElements;
}

function isStripeHandle(handle: CardFormHandle): handle is StripeHandle {
  return handle.adapter === "stripe";
}

const WRONG_ADAPTER =
  "This card form was not mounted by the Stripe adapter, so it cannot be " +
  "confirmed. Reload and try again.";

/**
 * intentIdFromClientSecret recovers `pi_…` / `seti_…` from a Stripe client
 * secret, whose shape is `<intent id>_secret_<random>`. Answers "" for anything
 * else rather than guessing at a prefix. Stripe-specific: an Airwallex client
 * secret is opaque, which is why `IntentRef` carries the id separately.
 */
export function intentIdFromClientSecret(clientSecret: string): string {
  const at = clientSecret.indexOf("_secret_");
  if (at <= 0) return "";
  const id = clientSecret.slice(0, at);
  return /^(pi|seti)_[A-Za-z0-9]+$/.test(id) ? id : "";
}

/**
 * Stripe.js is loaded ONCE, with the deployment's publishable key, and the
 * promise is shared by every form that mounts afterwards. `Elements` accepts
 * the promise directly, so a form can mount before the script has finished
 * arriving.
 */
let stripePromise: Promise<Stripe | null> | null = null;
let loadedKey: string | null = null;

function loadOnce(publishableKey: string): Promise<Stripe | null> {
  if (stripePromise && loadedKey === publishableKey) return stripePromise;
  loadedKey = publishableKey;
  stripePromise = loadStripe(publishableKey);
  return stripePromise;
}

function CardFormInner({ onReady }: Pick<CardFormProps, "onReady">) {
  const stripe = useStripe();
  const elements = useElements();
  useEffect(() => {
    const handle: StripeHandle | null =
      stripe && elements ? { adapter: "stripe", stripe, elements } : null;
    onReady(handle);
    return () => onReady(null);
  }, [stripe, elements, onReady]);
  return <PaymentElement options={{ layout: "tabs" }} />;
}

function StripeCardForm({ clientSecret, onReady }: CardFormProps) {
  if (!stripePromise) {
    // `load` was not awaited before mounting. Saying so beats a blank box.
    return (
      <p className="text-sm text-muted-foreground">
        The payment form is still loading. If this persists, reload the page.
      </p>
    );
  }
  // `options.clientSecret` cannot change after mount, so the group is KEYED on
  // it — a new intent gets a new Elements instance rather than a warning.
  return (
    <Elements key={clientSecret} stripe={stripePromise} options={{ clientSecret }}>
      <CardFormInner onReady={onReady} />
    </Elements>
  );
}

export function createStripePaymentAdapter(): PaymentAdapter {
  return {
    kind: "stripe",
    provider: "stripe",

    async load(clientConfig) {
      const key = typeof clientConfig.publishable_key === "string" ? clientConfig.publishable_key : "";
      if (!key.trim()) {
        // No key, no Stripe.js — and no failure either: a checkout-only deployment
        // launches a server-minted URL and never mounts the Payment Element. The
        // card form says so if it is ever asked to mount, and a confirm refuses.
        stripePromise = null;
        loadedKey = null;
        return;
      }
      const stripe = await loadOnce(key);
      if (!stripe) {
        throw new Error(
          "Stripe.js could not be loaded. Check that js.stripe.com is reachable " +
            "from this browser and that the publishable key is valid.",
        );
      }
    },

    CardForm: StripeCardForm,

    async confirmSetup(_ref, form, returnUrl): Promise<ConfirmSetupResult> {
      if (!isStripeHandle(form)) return { error: WRONG_ADAPTER };
      const { error, setupIntent } = await form.stripe.confirmSetup({
        elements: form.elements,
        confirmParams: { return_url: returnUrl },
        redirect: "if_required",
      });
      if (error) return { error: error.message ?? "The card could not be saved." };
      // The payment method is what the caller waits for in the saved-card list.
      const pm = setupIntent?.payment_method;
      const id = typeof pm === "string" ? pm : pm?.id;
      if (!id) {
        return {
          error:
            "Stripe confirmed the card but did not name it. It may still appear " +
            "in your saved cards in a moment.",
        };
      }
      return { payment_method_id: id };
    },

    async confirmPayment(_ref, form, returnUrl): Promise<ConfirmPaymentResult> {
      if (!isStripeHandle(form)) return { error: WRONG_ADAPTER };
      const { error, paymentIntent } = await form.stripe.confirmPayment({
        elements: form.elements,
        confirmParams: { return_url: returnUrl },
        redirect: "if_required",
      });
      if (error) return { error: error.message ?? "The payment could not be confirmed." };
      return { status: paymentIntent?.status ?? "unknown" };
    },

    async handleNextAction(input): Promise<ConfirmPaymentResult> {
      const stripe = stripePromise ? await stripePromise : null;
      if (!stripe) return { error: "Stripe.js is not loaded." };
      const { error, paymentIntent } = await stripe.handleNextAction({ clientSecret: input.clientSecret });
      if (error) return { error: error.message ?? "The card issuer declined the check." };
      return { status: paymentIntent?.status ?? "unknown" };
    },

    async launchHosted(launch): Promise<LaunchResult> {
      // A REDIRECT, not a fetch: the customer must see Stripe's own origin in
      // the address bar before typing a card number. The URL is VALIDATED first
      // — "the backend sent it" is provenance, not an invariant.
      const target = checkoutRedirectTarget(launch.url, undefined, "stripe");
      if (!target) {
        return {
          error:
            "The payment provider returned a checkout link this app will not open, so " +
            "checkout was not opened.",
        };
      }
      window.location.assign(target);
      return { launched: true };
    },
  };
}
