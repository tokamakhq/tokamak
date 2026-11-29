import { useEffect, useRef, useState } from "react";

import { checkoutRedirectTarget } from "@/services/billing-service";
import type {
  CardFormHandle,
  CardFormProps,
  ConfirmPaymentResult,
  ConfirmSetupResult,
  LaunchResult,
  PaymentAdapter,
  PaymentProvider,
} from "./payment-adapter";
import { intentIdFromClientSecret } from "./payment-adapter-stripe";

// The DEV/CI adapter. It is compiled in only when `TOKAMAK_STRIPE_ADAPTER=stub`
// (see getPaymentAdapter) and talks to the fake provider the local stack runs
// for its provider:
//
//   stripe    (tokamak-services/scripts/dev/fakestripe)
//     POST <fake>/v1/payment_methods          form-encoded, `type=card&card[number]=…`
//                                             → {"id": "pm_…"}
//     POST <fake>/_control/confirm?intent=<pi_|seti_>&payment_method=<pm_>
//                                             → succeeds the intent, emits the webhook
//   airwallex (tokamak-services/scripts/dev/fakeairwallex)
//     POST <fake>/_control/pay?intent=<int_>&card=<number>
//                                             → settles the intent, emits the webhook
//     POST <fake>/_control/verify?consent=<cst_>&card=<number>
//                                             → verifies the consent; the consent id
//                                               IS the saved card's provider id
//
// Everything a real card would do in a 3DS modal, the fake does on that call.
// What it produces is the SAME result shapes as the real adapters, so the
// billing screen cannot tell them apart — which is the point.

interface StubCard {
  number: string;
  expMonth: string;
  expYear: string;
  cvc: string;
}

interface StubHandle extends CardFormHandle {
  readonly adapter: "stub";
  readonly provider: PaymentProvider;
  readonly card: () => StubCard;
}

/** isStubHandle: minted by THIS provider's stub — a stale form from the other fake is refused. */
function isStubHandle(handle: CardFormHandle, provider: PaymentProvider): handle is StubHandle {
  return handle.adapter === "stub" && (handle as StubHandle).provider === provider;
}

const WRONG_ADAPTER =
  "This card form was not mounted by the stub adapter, so it cannot be confirmed.";

/**
 * StubCardForm is a plain card form. No iframe, no SDK — three inputs with
 * stable test ids so the browser e2e can type into them.
 */
function StubCardForm({ mode, provider, onReady }: CardFormProps) {
  const [card, setCard] = useState<StubCard>({
    number: "",
    expMonth: "",
    expYear: "",
    cvc: "",
  });
  // The handle reads the LATEST values through a ref, so the caller can keep
  // one handle for the life of the form instead of being handed a new one on
  // every keystroke.
  const latest = useRef(card);
  useEffect(() => {
    latest.current = card;
  }, [card]);

  useEffect(() => {
    const handle: StubHandle = { adapter: "stub", provider, card: () => latest.current };
    onReady(handle);
    return () => onReady(null);
  }, [onReady, provider]);

  const field = (key: keyof StubCard) => (e: React.ChangeEvent<HTMLInputElement>) =>
    setCard((prev) => ({ ...prev, [key]: e.target.value }));

  return (
    <div className="space-y-2" data-testid="stub-card-form" data-intent={mode} data-provider={provider}>
      <p className="text-xs text-amber-700 dark:text-amber-400">
        Test card form — this build talks to a fake payment provider ({provider}). Use{" "}
        <span className="font-mono">4242 4242 4242 4242</span>.
      </p>
      <input
        data-testid="stub-card-number"
        aria-label="Card number"
        inputMode="numeric"
        autoComplete="cc-number"
        placeholder="Card number"
        value={card.number}
        onChange={field("number")}
        className="w-full rounded-md border bg-transparent px-3 py-2 text-sm tabular-nums"
      />
      <div className="flex gap-2">
        <input
          data-testid="stub-card-exp-month"
          aria-label="Expiry month"
          inputMode="numeric"
          placeholder="MM"
          value={card.expMonth}
          onChange={field("expMonth")}
          className="w-16 rounded-md border bg-transparent px-3 py-2 text-sm tabular-nums"
        />
        <input
          data-testid="stub-card-exp-year"
          aria-label="Expiry year"
          inputMode="numeric"
          placeholder="YYYY"
          value={card.expYear}
          onChange={field("expYear")}
          className="w-20 rounded-md border bg-transparent px-3 py-2 text-sm tabular-nums"
        />
        <input
          data-testid="stub-card-cvc"
          aria-label="CVC"
          inputMode="numeric"
          placeholder="CVC"
          value={card.cvc}
          onChange={field("cvc")}
          className="w-20 rounded-md border bg-transparent px-3 py-2 text-sm tabular-nums"
        />
      </div>
    </div>
  );
}

/**
 * createStubPaymentAdapter builds the stub for ONE provider against its fake's
 * base URL.
 *
 * `fetchImpl` is injectable so the contract — which URLs, which encoding, which
 * result shapes — is unit-testable without a server. The default is the
 * browser's fetch.
 */
export function createStubPaymentAdapter(
  provider: PaymentProvider,
  fakeUrl: string,
  fetchImpl: typeof fetch = (...args) => fetch(...args),
): PaymentAdapter {
  const base = fakeUrl.replace(/\/+$/, "");
  const urlVar = provider === "airwallex" ? "TOKAMAK_FAKEAIRWALLEX_URL" : "TOKAMAK_FAKESTRIPE_URL";
  let publishableKey = "";

  async function readJson(response: Response): Promise<Record<string, unknown>> {
    try {
      const body = (await response.json()) as unknown;
      return body && typeof body === "object" ? (body as Record<string, unknown>) : {};
    } catch {
      return {};
    }
  }

  function errorMessage(body: Record<string, unknown>, fallback: string): string {
    const err = body.error;
    if (err && typeof err === "object") {
      const msg = (err as { message?: unknown }).message;
      if (typeof msg === "string" && msg) return msg;
    }
    if (typeof err === "string" && err) return err;
    if (typeof body.message === "string" && body.message) return body.message;
    return fallback;
  }

  async function control(path: string, fallback: string): Promise<{ ok: true } | { error: string }> {
    if (!base) return { error: `${urlVar} is not set, so the stub cannot reach the fake provider.` };
    const response = await fetchImpl(`${base}${path}`, { method: "POST" });
    if (!response.ok) {
      const body = await readJson(response);
      return { error: errorMessage(body, `${fallback} (HTTP ${response.status}).`) };
    }
    return { ok: true };
  }

  // ── Stripe half ────────────────────────────────────────────────────────

  /** createPaymentMethod mints a `pm_…` from the card, Stripe-shaped. */
  async function createPaymentMethod(card: StubCard): Promise<{ id: string } | { error: string }> {
    if (!base) return { error: `${urlVar} is not set, so the stub cannot mint a card.` };
    const form = new URLSearchParams();
    form.set("type", "card");
    form.set("card[number]", card.number.replace(/\s+/g, ""));
    form.set("card[exp_month]", card.expMonth.trim());
    form.set("card[exp_year]", card.expYear.trim());
    form.set("card[cvc]", card.cvc.trim());
    const response = await fetchImpl(`${base}/v1/payment_methods`, {
      method: "POST",
      headers: {
        "Content-Type": "application/x-www-form-urlencoded",
        Authorization: `Bearer ${publishableKey}`,
      },
      body: form.toString(),
    });
    const body = await readJson(response);
    if (!response.ok) return { error: errorMessage(body, `The fake provider refused the card (HTTP ${response.status}).`) };
    const id = body.id;
    if (typeof id !== "string" || !id) return { error: "The fake provider did not return a payment method id." };
    return { id };
  }

  /** stripeConfirm succeeds an intent, optionally naming the card that paid it. */
  async function stripeConfirm(
    clientSecret: string,
    intentId: string,
    paymentMethodId?: string,
  ): Promise<{ ok: true } | { error: string }> {
    const intent = intentId || intentIdFromClientSecret(clientSecret);
    if (!intent) return { error: "The client secret does not name an intent." };
    const query = new URLSearchParams({ intent });
    if (paymentMethodId) query.set("payment_method", paymentMethodId);
    return control(`/_control/confirm?${query.toString()}`, `The fake provider could not confirm ${intent}`);
  }

  // ── Airwallex half ─────────────────────────────────────────────────────

  function cardNumber(card: StubCard): string {
    return card.number.replace(/\s+/g, "") || "4242424242424242";
  }

  if (provider === "airwallex") {
    return {
      kind: "stub",
      provider,
      async load() {},
      CardForm: StubCardForm,

      async confirmSetup(ref, form): Promise<ConfirmSetupResult> {
        if (!isStubHandle(form, provider)) return { error: WRONG_ADAPTER };
        if (!ref.intentId) return { error: "The setup response named no consent to verify." };
        const query = new URLSearchParams({ consent: ref.intentId, card: cardNumber(form.card()) });
        const done = await control(`/_control/verify?${query.toString()}`, `The fake provider could not verify ${ref.intentId}`);
        if ("error" in done) return done;
        // The consent id IS the saved card's provider id (plan §5.8).
        return { payment_method_id: ref.intentId };
      },

      async confirmPayment(ref, form): Promise<ConfirmPaymentResult> {
        if (!isStubHandle(form, provider)) return { error: WRONG_ADAPTER };
        if (!ref.intentId) return { error: "The deposit response named no payment intent to pay." };
        const query = new URLSearchParams({ intent: ref.intentId, card: cardNumber(form.card()) });
        const done = await control(`/_control/pay?${query.toString()}`, `The fake provider could not pay ${ref.intentId}`);
        if ("error" in done) return done;
        return { status: "SUCCEEDED" };
      },

      async handleNextAction(input): Promise<ConfirmPaymentResult> {
        if (!input.intentId) return { error: "The deposit response named no payment intent to finish." };
        const done = await control(`/_control/pay?${new URLSearchParams({ intent: input.intentId }).toString()}`, `The fake provider could not pay ${input.intentId}`);
        if ("error" in done) return done;
        return { status: "SUCCEEDED" };
      },

      async launchHosted(launch): Promise<LaunchResult> {
        // The fake's /pay/<intent> page stands in for Airwallex's hosted page.
        // It is a loopback http origin, so it must be allow-listed verbatim in
        // TOKAMAK_CHECKOUT_ORIGINS exactly as fakestripe's is.
        if (!launch.intent_id) return { error: "The billing service returned no intent to launch the hosted page from." };
        if (!base) return { error: `${urlVar} is not set, so the stub cannot open the fake hosted page.` };
        const target = checkoutRedirectTarget(`${base}/pay/${encodeURIComponent(launch.intent_id)}`, undefined, "airwallex");
        if (!target) return { error: "The fake provider's hosted page is not an origin this app will open." };
        window.location.assign(target);
        return { launched: true };
      },
    };
  }

  return {
    kind: "stub",
    provider,

    async load(clientConfig) {
      publishableKey = typeof clientConfig.publishable_key === "string" ? clientConfig.publishable_key : "";
    },

    CardForm: StubCardForm,

    async confirmSetup(ref, form): Promise<ConfirmSetupResult> {
      if (!isStubHandle(form, provider)) return { error: WRONG_ADAPTER };
      const pm = await createPaymentMethod(form.card());
      if ("error" in pm) return pm;
      const done = await stripeConfirm(ref.clientSecret, ref.intentId, pm.id);
      if ("error" in done) return done;
      return { payment_method_id: pm.id };
    },

    async confirmPayment(ref, form): Promise<ConfirmPaymentResult> {
      if (!isStubHandle(form, provider)) return { error: WRONG_ADAPTER };
      const pm = await createPaymentMethod(form.card());
      if ("error" in pm) return pm;
      const done = await stripeConfirm(ref.clientSecret, ref.intentId, pm.id);
      if ("error" in done) return done;
      return { status: "succeeded" };
    },

    async handleNextAction(input): Promise<ConfirmPaymentResult> {
      const done = await stripeConfirm(input.clientSecret, input.intentId);
      if ("error" in done) return done;
      return { status: "succeeded" };
    },

    async launchHosted(launch): Promise<LaunchResult> {
      const target = checkoutRedirectTarget(launch.url, undefined, provider);
      if (!target) return { error: "The payment provider returned a checkout link this app will not open, so checkout was not opened." };
      window.location.assign(target);
      return { launched: true };
    },
  };
}
