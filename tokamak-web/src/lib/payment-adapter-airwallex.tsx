import { useEffect, useRef } from "react";
import type { SDKOptions } from "@airwallex/components-sdk";

import { checkoutRedirectTarget } from "@/services/billing-service";
import type {
  CardFormHandle,
  CardFormProps,
  ConfirmPaymentResult,
  ConfirmSetupResult,
  LaunchResult,
  PaymentAdapter,
} from "./payment-adapter";

// The Airwallex adapter: @airwallex/components-sdk and its drop-in element
// (multi-provider plan §8).
//
// Everything Airwallex-specific lives here. The SDK is initialised ONCE per
// environment with `init({ env, enabledElements: ['payments'] })`; the `env` is
// the ONLY thing the config route publishes for this provider, because the
// credential the drop-in uses is the per-intent / per-customer client secret
// the billing service hands back. A payment mounts the drop-in in `payment`
// mode against the intent; a card setup mounts it in `recurring` mode against
// the CUSTOMER's client secret and resolves the consent id from the SDK's
// `success` event; a hosted purchase is launched by the SDK from the intent id
// and client secret, because Airwallex mints no URL.
//
// The SDK's event payload shapes are pinned in payment-adapter-airwallex.test.ts
// against synthetic fixtures; real sandbox tests verify the provider behavior.

/** AirwallexEnv is what `providers.airwallex.env` may say. */
type AirwallexEnv = "demo" | "prod";

/** SuccessDetail is the slice of the SDK's `success` event this adapter reads. */
export interface SuccessDetail {
  intent?: { id?: string; status?: string };
  consent?: { id?: string; status?: string };
}

/** ErrorDetail is the slice of the SDK's `error` event this adapter reads. */
export interface ErrorDetail {
  error?: { code?: string; message?: string };
}

/**
 * DropInLike is the part of the SDK's drop-in element this adapter drives. It
 * is an interface rather than the SDK's own type so a test can hand the form a
 * fake element and drive its events.
 */
export interface DropInLike {
  mount(domElement: string | HTMLElement): unknown;
  unmount(): void;
  destroy(): void;
  on(event: "ready", handler: () => void): void;
  on(event: "success", handler: (e: { detail?: SuccessDetail }) => void): void;
  on(event: "error", handler: (e: { detail?: ErrorDetail }) => void): void;
  on(event: "cancel", handler: () => void): void;
  confirm?(data?: { client_secret?: string }): Promise<{ id?: string; status?: string } | undefined>;
}

export interface DropInOptions {
  mode: "payment" | "recurring";
  client_secret: string;
  currency: string;
  methods?: ["card"];
  intent_id?: string;
  customer_id?: string;
  showConfirmButton?: boolean;
  savedPaymentMethod?: { displayMode: "never"; saveMode: "disable" };
  recurringOptions?: { next_triggered_by: "merchant" | "customer"; merchant_trigger_reason?: "scheduled" | "unscheduled"; currency: string };
}

/** Sdk is the surface of @airwallex/components-sdk this adapter uses; injectable for tests. */
export interface Sdk {
  init(options: { env: AirwallexEnv; enabledElements: ["payments"] }): Promise<{ payments?: Payments }>;
  createElement(type: "dropIn", options: DropInOptions): Promise<DropInLike>;
}

export interface Payments {
  redirectToCheckout(props: {
    env?: AirwallexEnv;
    intent_id?: string;
    client_secret: string;
    currency: string;
    mode?: "payment" | "recurring";
    successUrl?: string;
    failUrl?: string;
  }): void | string;
}

interface AirwallexHandle extends CardFormHandle {
  readonly adapter: "airwallex";
  readonly element: DropInLike;
  /** The first `success` the element emits, however it was triggered. */
  readonly success: Promise<SuccessDetail>;
}

function isAirwallexHandle(handle: CardFormHandle): handle is AirwallexHandle {
  return handle.adapter === "airwallex";
}

const WRONG_ADAPTER =
  "This card form was not mounted by the Airwallex adapter, so it cannot be " +
  "confirmed. Reload and try again.";

const realSdk: Sdk = {
  // `InitResult.payments` is the SDK's `Payment.Airwallex` surface, whose
  // `redirectToCheckout(HostPaymentPage)` is what `Payments` declares; the two
  // interfaces here are its subset.
  init: async (options) => {
    const { init } = await import("@airwallex/components-sdk");
    return init(options satisfies SDKOptions) as Promise<{ payments?: Payments }>;
  },
  createElement: async (type, options) => {
    const { createElement } = await import("@airwallex/components-sdk");
    return createElement(
      type, options as Parameters<typeof createElement<"dropIn">>[1],
    ) as unknown as Promise<DropInLike>;
  },
};

function parseEnv(clientConfig: Record<string, unknown>): AirwallexEnv | null {
  const env = clientConfig.env;
  return env === "demo" || env === "prod" ? env : null;
}

/**
 * successOf wires a one-shot promise to an element's `success` and `error`
 * events. An `error` that arrives BEFORE any success is the answer: the drop-in
 * reports issuer declines and validation failures through it. Rejections carry
 * the SDK's message so the screen can show the provider's words.
 */
export class CancelledError extends Error {
  constructor(message = "The payment was cancelled before it was confirmed.") {
    super(message);
    this.name = "CancelledError";
  }
}

function successOf(element: DropInLike): Promise<SuccessDetail> {
  return new Promise<SuccessDetail>((resolve, reject) => {
    element.on("success", (e) => resolve(e.detail ?? {}));
    element.on("error", (e) => {
      const err = e.detail?.error;
      reject(new Error(err?.message || (err?.code ? `Airwallex refused the card (${err.code}).` : "Airwallex refused the card.")));
    });
    // A cancelled challenge or consent is an answer too: the wait ends, the
    // caller reports it, and the deposit's own re-read says what is true.
    element.on("cancel", () => reject(new CancelledError()));
  });
}

function dropInOptions(props: Pick<CardFormProps, "mode" | "clientSecret" | "intentId" | "currency" | "customerId">): DropInOptions {
  if (props.mode === "setup") {
    return {
      mode: "recurring",
      client_secret: props.clientSecret,
      currency: props.currency,
      methods: ["card"],
      customer_id: props.customerId,
      // The drop-in carries its own confirm button in recurring mode; the
      // caller waits for `success` (see `providerConfirms` on the handle).
      showConfirmButton: true,
      // The consent-only flow uses recurringOptions. payment_consent selects
      // the newer PaymentIntent-based flow, which requires an intent_id.
      recurringOptions: { next_triggered_by: "merchant", merchant_trigger_reason: "unscheduled", currency: props.currency },
    };
  }
  return {
    mode: "payment",
    client_secret: props.clientSecret,
    currency: props.currency,
    methods: ["card"],
    intent_id: props.intentId,
    // The screen's own Pay button confirms through `element.confirm()`.
    showConfirmButton: false,
    // Card saving is a separate verified-consent setup flow in Tokamak.
    savedPaymentMethod: { displayMode: "never", saveMode: "disable" },
  };
}

/** navigateTo is the top-level navigation launchHosted performs when the SDK hands back a URL instead of going itself. */
function navigateTo(url: string): void {
  window.location.assign(url);
}

/** redirectTargetFor validates a hosted-page URL the SDK hands back against the Airwallex origin allow-list. */
function redirectTargetFor(raw: string): string | null {
  return checkoutRedirectTarget(raw, undefined, "airwallex");
}

export function createAirwallexPaymentAdapter(
  sdk: Sdk = realSdk,
  navigate: (url: string) => void = navigateTo,
  redirectTarget: (raw: string) => string | null = redirectTargetFor,
): PaymentAdapter {
  let initPromise: Promise<{ payments?: Payments }> | null = null;
  let initEnv: AirwallexEnv | null = null;
  let payments: Payments | null = null;

  function ensureInit(env: AirwallexEnv): Promise<{ payments?: Payments }> {
    if (initPromise && initEnv === env) return initPromise;
    initEnv = env;
    const attempt = sdk
      .init({ env, enabledElements: ["payments"] })
      .then((res) => {
        // Only the CURRENT attempt publishes its payments surface and resolves:
        // a slower attempt for another environment, superseded by a later
        // `load`, REJECTS its awaiters rather than letting them proceed against
        // the newer environment's SDK surface with their own intent (the
        // failure path applies the same guard).
        if (initPromise !== attempt) {
          throw new Error("The Airwallex SDK was re-initialised for another environment before this one finished; reload the page.");
        }
        payments = res.payments ?? null;
        return res;
      })
      .catch((err: unknown) => {
        // A failed initialisation is NOT cached: the next ask retries, so a
        // transient SDK or network failure does not disable Airwallex until reload.
        if (initPromise === attempt) {
          initPromise = null;
          initEnv = null;
          payments = null;
        }
        throw err;
      });
    initPromise = attempt;
    return initPromise;
  }

  function AirwallexCardForm(props: CardFormProps) {
    const { onReady, mode, clientSecret, intentId, currency, customerId } = props;
    const container = useRef<HTMLDivElement | null>(null);
    useEffect(() => {
      if (!initPromise) {
        // `load` was not awaited before mounting; the placeholder below says so.
        return;
      }
      let element: DropInLike | null = null;
      let cancelled = false;
      void initPromise
        .then(() => sdk.createElement("dropIn", dropInOptions({ mode, clientSecret, intentId, currency, customerId })))
        .then((el) => {
          if (cancelled || !container.current) {
            el.destroy();
            return;
          }
          element = el;
          // The SDK creates its event target during mount. Listeners registered
          // beforehand are discarded, leaving the form permanently unready.
          el.mount(container.current);
          const success = successOf(el);
          // The rejection is observed by the confirm path; an unobserved one here
          // must not surface as an unhandled rejection.
          success.catch(() => undefined);
          el.on("ready", () => {
            if (!cancelled) {
              const handle: AirwallexHandle = { adapter: "airwallex", element: el, success, providerConfirms: mode === "setup" };
              onReady(handle);
            }
          });
        })
        .catch(() => {
          if (!cancelled) onReady(null);
        });
      return () => {
        cancelled = true;
        onReady(null);
        element?.destroy();
      };
    }, [onReady, mode, clientSecret, intentId, currency, customerId]);
    if (!initPromise) {
      return (
        <p className="text-sm text-muted-foreground">
          The payment form is still loading. If this persists, reload the page.
        </p>
      );
    }
    return <div ref={container} data-testid="airwallex-drop-in" data-mode={mode} className="min-h-[12rem]" />;
  }

  return {
    kind: "airwallex",
    provider: "airwallex",

    async load(clientConfig) {
      const env = parseEnv(clientConfig);
      if (!env) {
        throw new Error(
          "The billing service published no Airwallex environment (expected `demo` or `prod`), " +
            "so the Airwallex drop-in cannot be initialised.",
        );
      }
      await ensureInit(env);
    },

    CardForm: AirwallexCardForm,

    async confirmSetup(_ref, form): Promise<ConfirmSetupResult> {
      if (!isAirwallexHandle(form)) return { error: WRONG_ADAPTER };
      // Recurring mode: the drop-in's own button verifies the consent; the
      // `success` event names it, and the consent id IS the chargeable handle
      // the billing service stores.
      try {
        const detail = await form.success;
        const id = detail.consent?.id;
        if (!id) {
          return {
            error:
              "Airwallex verified the card but did not name the consent. It may still appear " +
              "in your saved cards in a moment.",
          };
        }
        return { payment_method_id: id };
      } catch (err) {
        return { error: err instanceof Error ? err.message : "The card could not be saved." };
      }
    },

    async confirmPayment(_ref, form): Promise<ConfirmPaymentResult> {
      if (!isAirwallexHandle(form)) return { error: WRONG_ADAPTER };
      if (!form.element.confirm) return { error: "The Airwallex drop-in cannot be confirmed from this page." };
      try {
        // `confirm()` resolves when the SDK has confirmed the intent — including
        // a 3DS challenge it ran inside the element — and rejects on a decline.
        const intent = await form.element.confirm({});
        return { status: intent?.status ?? "unknown" };
      } catch (err) {
        return { error: err instanceof Error && err.message ? err.message : "The payment could not be confirmed." };
      }
    },

    async handleNextAction(input): Promise<ConfirmPaymentResult> {
      // A service-confirmed saved-card charge the issuer parked in
      // REQUIRES_CUSTOMER_ACTION: the drop-in is re-mounted for the intent in an
      // overlay so the customer can complete the challenge, and the intent's
      // `success` event is the answer. The overlay is torn down either way.
      if (!initPromise) return { error: "The Airwallex SDK is not loaded." };
      if (!input.intentId || !input.clientSecret) {
        // Validated here, as launchHosted validates its launch: a response with
        // no intent to challenge is the billing service's refusal to report, not
        // an opaque SDK error inside the overlay.
        return { error: "The billing service returned no payment intent to complete the card check for." };
      }
      if (typeof document === "undefined") return { error: "The Airwallex challenge needs a browser document." };
      const overlay = document.createElement("div");
      overlay.setAttribute("data-testid", "airwallex-next-action");
      overlay.style.cssText =
        "position:fixed;inset:0;z-index:1000;display:flex;align-items:center;justify-content:center;background:rgba(0,0,0,.5)";
      const box = document.createElement("div");
      box.style.cssText = "background:#fff;border-radius:8px;padding:16px;min-width:20rem;max-width:32rem";
      // A visible way out: closing the challenge settles the wait as a
      // cancellation, so nothing is left pending behind an overlay.
      const close = document.createElement("button");
      close.type = "button";
      close.textContent = "Cancel";
      close.setAttribute("data-testid", "airwallex-next-action-cancel");
      close.style.cssText = "display:block;margin:0 0 8px auto";
      // The way out is armed BEFORE any SDK work is awaited, and raced against
      // the element's creation as well as the challenge itself: a hung SDK call
      // must not leave the overlay inescapable.
      let cancelChallenge: (() => void) | null = null;
      let wasCancelled = false;
      const cancelled = new Promise<never>((_, reject) => {
        cancelChallenge = () => {
          wasCancelled = true;
          reject(new CancelledError("The card check was closed before it finished."));
        };
      });
      cancelled.catch(() => undefined);
      close.onclick = () => cancelChallenge?.();
      box.appendChild(close);
      overlay.appendChild(box);
      document.body.appendChild(overlay);
      let element: DropInLike | null = null;
      try {
        const creating = sdk.createElement("dropIn", {
          mode: "payment",
          client_secret: input.clientSecret,
          currency: input.currency,
          methods: ["card"],
          intent_id: input.intentId,
          showConfirmButton: true,
          savedPaymentMethod: { displayMode: "never", saveMode: "disable" },
        });
        // An element that arrives after the customer left is torn down on arrival.
        creating.then((late) => { if (wasCancelled) late.destroy(); }, () => undefined);
        element = await Promise.race([creating, cancelled]);
        element.mount(box);
        const success = successOf(element);
        const detail = await Promise.race([success, cancelled]);
        return { status: detail.intent?.status ?? "unknown" };
      } catch (err) {
        return { error: err instanceof Error && err.message ? err.message : "The card issuer declined the check." };
      } finally {
        element?.destroy();
        overlay.remove();
      }
    },

    async launchHosted(launch, urls, currency): Promise<LaunchResult> {
      if (!launch.intent_id || !launch.client_secret) {
        return { error: "The billing service returned no intent to launch the Airwallex hosted page from." };
      }
      if (!initPromise || !initEnv) return { error: "The Airwallex SDK is not loaded." };
      await initPromise;
      if (!payments) return { error: "The Airwallex SDK exposed no payments surface, so the hosted page cannot be launched." };
      // The SDK normally performs the navigation itself; its signature also
      // allows it to hand back the hosted page's URL (`void | string`), in which
      // case the browser is sent there here — "launched" is only ever reported
      // once the navigation has been issued. The return URLs are ours
      // (billingReturnUrl), so the landing is the same code path as every other
      // leg. `failUrl` is deliberately NOT set: Airwallex advises against it and
      // the intent stays payable at the provider until it is cancelled.
      const handed = payments.redirectToCheckout({
        env: initEnv,
        intent_id: launch.intent_id,
        client_secret: launch.client_secret,
        currency,
        mode: "payment",
        successUrl: urls.successUrl,
      });
      if (typeof handed === "string") {
        // VALIDATED like every other hosted URL this app opens (the Stripe and
        // stub adapters route through the same check): parsed, https or a
        // configured loopback, origin on the allow-list. Airwallex's default
        // origins are deliberately empty pending plan §10 Q3, so this fails
        // closed until TOKAMAK_CHECKOUT_ORIGINS names the origin.
        const target = redirectTarget(handed);
        if (!target) {
          return { error: "The Airwallex SDK handed back a hosted-page address this app will not open, so the purchase was not launched." };
        }
        navigate(target);
      }
      return { launched: true };
    },
  };
}
