import type { ComponentType } from "react";

import { createStripePaymentAdapter } from "./payment-adapter-stripe";
import { createAirwallexPaymentAdapter } from "./payment-adapter-airwallex";
import { createStubPaymentAdapter } from "./payment-adapter-stub";

// The card-entry seam (decision D2, multi-provider plan §8).
//
// The billing screen never talks to a payment provider's SDK directly. It talks
// to ONE interface, `PaymentAdapter`, which has three implementations:
//
//   stripe    — Stripe.js + react-stripe-js. The Payment Element mounts inside
//               this app; confirmation goes through `stripe.confirmPayment` /
//               `stripe.confirmSetup` with `redirect: "if_required"`.
//   airwallex — @airwallex/components-sdk. The drop-in element mounts inside
//               this app against the intent's (or the customer's) client
//               secret; a hosted purchase is launched by the SDK itself from the
//               intent id and client secret, because Airwallex mints no URL.
//   stub      — dev/CI only. A plain card form whose "confirm" is a call to the
//               fake provider the local stack runs (fakestripe or
//               fakeairwallex), producing the SAME result shapes. It is compiled
//               in ONLY by a build that set `TOKAMAK_STRIPE_ADAPTER=stub`.
//
// WHICH ADAPTER IS CHOSEN BY THE SERVICE'S ANSWER, never by this build's belief
// about the deployment: a purchase's adapter is the deposit response's
// `provider`, a card setup's is the setup response's, and the config route's
// `providers` map supplies each adapter's client configuration (MP-11). The
// types live here, in one place, so the implementations cannot drift apart
// without the compiler noticing.

declare const TOKAMAK_STRIPE_ADAPTER: string;
declare const TOKAMAK_FAKESTRIPE_URL: string;
declare const TOKAMAK_FAKEAIRWALLEX_URL: string;

/** PaymentProvider is the service's vocabulary for `provider` (MP-2). */
export type PaymentProvider = "stripe" | "airwallex";

export type PaymentAdapterKind = "stripe" | "airwallex" | "stub";

/** isPaymentProvider narrows a wire string; anything else is refused by callers. */
export function isPaymentProvider(v: unknown): v is PaymentProvider {
  return v === "stripe" || v === "airwallex";
}

/**
 * IntentRef names the provider object a form confirms against: the intent (or
 * consent) and its client secret, with the provider that minted them and the
 * currency the drop-in needs at mount. Airwallex client secrets are OPAQUE, so
 * the intent id travels beside the secret rather than being recovered from it.
 * `customerId` is set for an Airwallex card setup, whose drop-in mounts in
 * recurring mode against the CUSTOMER's secret.
 */
export interface IntentRef {
  provider: PaymentProvider;
  clientSecret: string;
  intentId: string;
  currency: string;
  customerId?: string;
}

/** NextActionInput is what finishes a service-confirmed intent parked in 3DS. */
export type NextActionInput = IntentRef;

/**
 * CardFormHandle is what a mounted card form hands back once it can be
 * confirmed. It is OPAQUE to callers: each adapter extends it with whatever it
 * needs, and a handle is only meaningful to the adapter that minted it.
 * `adapter` is there so the wrong pairing is refused with a message rather than
 * a TypeError. `providerConfirms` says the provider's own UI carries the confirm
 * button (the Airwallex drop-in in recurring mode), so the caller hides its own
 * and waits for the provider instead.
 */
export interface CardFormHandle {
  readonly adapter: PaymentAdapterKind;
  readonly providerConfirms?: boolean;
}

export interface CardFormProps extends IntentRef {
  /** Which kind of object the form confirms: a payment or a card setup. */
  mode: "payment" | "setup";
  /**
   * Called with a handle once the form can be confirmed, and with null while
   * it is mounting or after it unmounts. Callers gate their confirm button on
   * it being non-null.
   */
  onReady: (handle: CardFormHandle | null) => void;
}

/** ConfirmSetupResult: the card was saved, or why it was not. */
export type ConfirmSetupResult = { payment_method_id: string } | { error: string };

/**
 * ConfirmPaymentResult carries the PROVIDER'S status word, not a verdict.
 *
 * "succeeded" from the browser is a hint, never the fact: the billing service
 * learns the outcome from the provider's webhook, and the screen learns it by
 * re-reading the deposit. Callers navigate to `?deposit=<id>` on any non-error
 * result and let the return leg decide what to say.
 */
export type ConfirmPaymentResult = { status: string } | { error: string };

/**
 * HostedLaunch is the service's `hosted_launch`: either a server-minted URL
 * (Stripe) or the intent id and client secret the browser launches the
 * provider's hosted page from itself (Airwallex).
 */
export interface HostedLaunch {
  url?: string;
  intent_id?: string;
  client_secret?: string;
}

export interface HostedReturnUrls {
  successUrl: string;
  cancelUrl: string;
}

/** LaunchResult: the browser is on its way, or why it was not sent. */
export type LaunchResult = { launched: true } | { error: string };

export interface PaymentAdapter {
  readonly kind: PaymentAdapterKind;
  /** The provider this adapter drives; a stub is built per provider. */
  readonly provider: PaymentProvider;
  /**
   * load makes the adapter ready for `CardForm` to mount, from the client
   * configuration the config route published for its provider (Stripe's
   * `publishable_key`, Airwallex's `env`) — never from this build. Idempotent.
   */
  load(clientConfig: Record<string, unknown>): Promise<void>;
  /** The card-entry UI. Mount it with the intent's reference. */
  CardForm: ComponentType<CardFormProps>;
  /** Confirm a card setup with the card in `form`; answers the provider's card id. */
  confirmSetup(ref: IntentRef, form: CardFormHandle, returnUrl: string): Promise<ConfirmSetupResult>;
  /** Confirm a payment with the card in `form`. */
  confirmPayment(ref: IntentRef, form: CardFormHandle, returnUrl: string): Promise<ConfirmPaymentResult>;
  /**
   * handleNextAction finishes a payment the SERVICE already confirmed with a
   * saved card and the issuer parked in `requires_action` (3DS). The deposit
   * response says so with `requires_action: true`.
   */
  handleNextAction(input: NextActionInput): Promise<ConfirmPaymentResult>;
  /**
   * launchHosted sends the browser to the provider's hosted page for a
   * checkout-mode purchase: Stripe's from a validated server-minted URL,
   * Airwallex's through its SDK from the intent id and client secret.
   */
  launchHosted(launch: HostedLaunch, urls: HostedReturnUrls, currency: string): Promise<LaunchResult>;
}

/**
 * billingReturnUrl is where the provider sends the browser back after a
 * redirect-based confirmation, and where this app navigates itself after an
 * in-place one — the SAME URL either way, so the return leg is one code path.
 *
 * The id is a POINTER the landing re-reads under the active organization's
 * scope (see `checkoutLanding`); nothing about the outcome travels in it.
 */
export function billingReturnUrl(origin: string, kind: "deposit" | "setup", id: string): string {
  const url = new URL("/settings/billing", origin);
  url.searchParams.set(kind, id);
  return url.toString();
}

/** FakeProviderUrls are the stub's targets, one per provider. */
export interface FakeProviderUrls {
  stripe?: string;
  airwallex?: string;
}

/**
 * selectPaymentAdapter is the selection rule, as a pure function.
 *
 * "stub" ONLY when the build named it; anything else — including an unset
 * define, a typo, or an operator who thought "fake" would work — is the real
 * adapter for the provider. Failing towards the real SDK is the safe direction:
 * the worst case is a dev stack that tries to load js.stripe.com, which is
 * visible immediately, where a production build that silently took the stub
 * would confirm purchases against nothing.
 */
export function selectPaymentAdapter(
  provider: PaymentProvider,
  kind: string | undefined,
  fakes: FakeProviderUrls,
): PaymentAdapter {
  if (kind === "stub") return createStubPaymentAdapter(provider, fakes[provider] ?? "");
  if (provider === "airwallex") return createAirwallexPaymentAdapter();
  return createStripePaymentAdapter();
}

const adapters = new Map<PaymentProvider, PaymentAdapter>();

/**
 * getPaymentAdapter is the build's adapter for one provider, created once.
 *
 * The comparison is against a Vite define, which the bundler replaces with a
 * string literal, so in a production build (`TOKAMAK_STRIPE_ADAPTER` unset →
 * "real") the stub branch is `"real" === "stub"` — constant false — and the
 * stub module behind it is unreferenced and dropped. A build made with the stub
 * is a build made deliberately, by setting the variable.
 */
export function getPaymentAdapter(provider: PaymentProvider): PaymentAdapter {
  const existing = adapters.get(provider);
  if (existing) return existing;
  const kind = typeof TOKAMAK_STRIPE_ADAPTER === "string" ? TOKAMAK_STRIPE_ADAPTER : "real";
  const fakes: FakeProviderUrls = {
    stripe: typeof TOKAMAK_FAKESTRIPE_URL === "string" ? TOKAMAK_FAKESTRIPE_URL : "",
    airwallex: typeof TOKAMAK_FAKEAIRWALLEX_URL === "string" ? TOKAMAK_FAKEAIRWALLEX_URL : "",
  };
  const created =
    kind === "stub"
      ? createStubPaymentAdapter(provider, fakes[provider] ?? "")
      : provider === "airwallex"
        ? createAirwallexPaymentAdapter()
        : createStripePaymentAdapter();
  adapters.set(provider, created);
  return created;
}

/**
 * PaymentAdapterRegistry hands the screen a LOADED adapter for whichever
 * provider a service response named, loading each at most once from the config
 * route's `providers` map. A provider the deployment did not publish is
 * refused: the browser cannot drive a provider it has no client configuration
 * for, and inventing one would be guessing at a credential.
 */
export interface PaymentAdapterRegistry {
  /** The adapter for `provider`, loaded. Rejects when the deployment has no such provider. */
  get(provider: PaymentProvider): Promise<PaymentAdapter>;
  /** The adapter for `provider` if it has finished loading; null otherwise. */
  loaded(provider: PaymentProvider): PaymentAdapter | null;
  /** The providers the deployment published. */
  providers(): PaymentProvider[];
}

export function createPaymentAdapterRegistry(
  providers: Record<string, Record<string, unknown>>,
  factory: (provider: PaymentProvider) => PaymentAdapter = getPaymentAdapter,
): PaymentAdapterRegistry {
  const loads = new Map<PaymentProvider, Promise<PaymentAdapter>>();
  const ready = new Map<PaymentProvider, PaymentAdapter>();
  const names = Object.keys(providers).filter(isPaymentProvider);
  return {
    providers: () => names,
    loaded: (provider) => ready.get(provider) ?? null,
    get(provider) {
      const pending = loads.get(provider);
      if (pending) return pending;
      const config = providers[provider];
      if (!config) {
        return Promise.reject(
          new Error(
            `This deployment publishes no client configuration for the ${provider} payment ` +
              "provider, so its card form cannot be shown. Reload the page; if this persists, " +
              "the billing service and this app disagree about which providers are configured.",
          ),
        );
      }
      const adapter = factory(provider);
      const load = adapter
        .load(config)
        .then(() => {
          ready.set(provider, adapter);
          return adapter;
        })
        .catch((err: unknown) => {
          // A failed load is retried on the next ask rather than cached forever.
          loads.delete(provider);
          throw err;
        });
      loads.set(provider, load);
      return load;
    },
  };
}
