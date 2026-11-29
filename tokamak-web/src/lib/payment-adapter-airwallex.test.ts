// @vitest-environment jsdom
import { checkoutRedirectTarget } from "@/services/billing-service";
import { describe, expect, it, vi } from "vitest";
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";

import type { CardFormHandle } from "./payment-adapter";
import {
  createAirwallexPaymentAdapter,
  type DropInLike,
  type DropInOptions,
  type Sdk,
  type SuccessDetail,
} from "./payment-adapter-airwallex";

// The Airwallex adapter against a scripted SDK. The synthetic payloads model
// @airwallex/components-sdk 1.35.1's `success` and `error`
// events (`SuccessEvent = { detail: { intent?, consent? } }`,
// `error: { detail: { error: { code, message } } }`); the adapter reads only
// what they carry. Real sandbox validation is still required to check the
// provider's lifecycle and behavior beyond these scripted fixtures.

const SUCCESS_INTENT: { detail: SuccessDetail } = {
  detail: {
    intent: {
      id: "int_hkdm7hhj4h",
      status: "SUCCEEDED",
    },
  },
};

const SUCCESS_CONSENT: { detail: SuccessDetail } = {
  detail: {
    consent: { id: "cst_hkdm7hhj4h", status: "VERIFIED" },
  },
};

const ERROR_DECLINED = {
  detail: { error: { code: "card_declined", message: "The card was declined by the issuer." } },
};

/** scriptedElement is a drop-in whose events the test fires. */
function scriptedElement(confirm?: DropInLike["confirm"], requireMount = false) {
  const handlers: Record<string, ((e?: unknown) => void)[]> = {};
  const element = {
    mounted: null,
    destroyed: false,
    mount(dom: string | HTMLElement) {
      element.mounted = dom;
      return null;
    },
    unmount() {},
    destroy() {
      element.destroyed = true;
    },
    on(event: string, handler: unknown) {
      // The real SDK has no event target before mount and drops these listeners.
      if (requireMount && !element.mounted) return;
      (handlers[event] ??= []).push(handler as (e?: unknown) => void);
    },
    confirm,
    fire(event: string, payload?: unknown) {
      for (const h of handlers[event] ?? []) h(payload);
    },
  } as unknown as DropInLike & { fire: (event: string, payload?: unknown) => void; mounted: unknown; destroyed: boolean };
  return element;
}

function sdkWith(elements: DropInLike[], payments = { redirectToCheckout: vi.fn() }) {
  const created: DropInOptions[] = [];
  const init = vi.fn(async () => ({ payments }));
  const sdk: Sdk = {
    init: init as unknown as Sdk["init"],
    createElement: vi.fn(async (_type: "dropIn", options: DropInOptions) => {
      created.push(options);
      const next = elements.shift();
      if (!next) throw new Error("no scripted element left");
      return next;
    }),
  };
  return { sdk, created, init, payments };
}

function handleFor(element: DropInLike, providerConfirms = false): CardFormHandle {
  // What AirwallexCardForm hands back once the element is ready (see the form).
  const success = new Promise<SuccessDetail>((resolve, reject) => {
    element.on("success", (e) => resolve(e.detail ?? {}));
    element.on("error", (e) => reject(new Error(e.detail?.error?.message ?? "refused")));
  });
  success.catch(() => undefined);
  return { adapter: "airwallex", element, success, providerConfirms } as unknown as CardFormHandle;
}

describe("airwallex adapter", () => {
  it.each(["payment", "setup"] as const)("mounts before subscribing so a real %s form becomes ready", async (mode) => {
    vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
    const element = scriptedElement(undefined, true);
    const { sdk, created } = sdkWith([element]);
    const adapter = createAirwallexPaymentAdapter(sdk);
    await adapter.load({ env: "demo" });
    const container = document.createElement("div");
    document.body.append(container);
    const root = createRoot(container);
    const onReady = vi.fn();
    try {
      await act(async () => root.render(createElement(adapter.CardForm, {
        mode, provider: "airwallex", clientSecret: "test-secret", intentId: "int_test",
        customerId: "cus_test", currency: "USD", onReady,
      })));
      await act(async () => element.fire("ready"));
      expect(onReady).toHaveBeenCalledWith(expect.objectContaining({ adapter: "airwallex" }));
      if (mode === "payment") {
        expect(created[0].savedPaymentMethod).toEqual({ displayMode: "never", saveMode: "disable" });
      } else {
        expect(created[0].recurringOptions).toEqual({ next_triggered_by: "merchant", merchant_trigger_reason: "unscheduled", currency: "USD" });
        expect(created[0].methods).toEqual(["card"]);
        const result = adapter.confirmSetup({ provider: "airwallex", clientSecret: "test-secret", intentId: "cus_test", currency: "USD" }, onReady.mock.calls[0][0], "http://localhost/return");
        element.fire("success", SUCCESS_CONSENT);
        expect(await result).toEqual({ payment_method_id: "cst_hkdm7hhj4h" });
      }
    } finally {
      await act(async () => root.unmount());
      container.remove();
      vi.unstubAllGlobals();
    }
  });
  it("initialises the SDK once per environment from the config route's env, and refuses an unknown one", async () => {
    const { sdk, init } = sdkWith([]);
    const adapter = createAirwallexPaymentAdapter(sdk);
    await expect(adapter.load({})).rejects.toThrow(/environment/);
    await expect(adapter.load({ env: "staging" })).rejects.toThrow(/environment/);
    await adapter.load({ env: "demo" });
    await adapter.load({ env: "demo" });
    expect(init).toHaveBeenCalledTimes(1);
    expect(init).toHaveBeenCalledWith({ env: "demo", enabledElements: ["payments"] });
  });

  it("confirms a payment through the element and answers the intent's status", async () => {
    const element = scriptedElement(async () => ({ id: "int_1", status: "SUCCEEDED" }));
    const { sdk } = sdkWith([element]);
    const adapter = createAirwallexPaymentAdapter(sdk);
    await adapter.load({ env: "demo" });
    const result = await adapter.confirmPayment(
      { provider: "airwallex", clientSecret: "sec", intentId: "int_1", currency: "USD" },
      handleFor(element),
      "http://x/return",
    );
    expect(result).toEqual({ status: "SUCCEEDED" });
  });

  it("answers a declined confirm as an error result, in the provider's words", async () => {
    const element = scriptedElement(async () => {
      throw new Error("The card was declined by the issuer.");
    });
    const { sdk } = sdkWith([element]);
    const adapter = createAirwallexPaymentAdapter(sdk);
    await adapter.load({ env: "demo" });
    expect(
      await adapter.confirmPayment(
        { provider: "airwallex", clientSecret: "sec", intentId: "int_1", currency: "USD" },
        handleFor(element),
        "http://x",
      ),
    ).toEqual({ error: "The card was declined by the issuer." });
  });

  it("resolves a card setup from the drop-in's success event: the consent id is the card's handle", async () => {
    const element = scriptedElement();
    const { sdk } = sdkWith([element]);
    const adapter = createAirwallexPaymentAdapter(sdk);
    await adapter.load({ env: "demo" });
    const handle = handleFor(element, true);
    const pending = adapter.confirmSetup(
      { provider: "airwallex", clientSecret: "customer-secret", intentId: "cst_hkdm7hhj4h", currency: "USD", customerId: "cus_1" },
      handle,
      "http://x",
    );
    element.fire("success", SUCCESS_CONSENT);
    expect(await pending).toEqual({ payment_method_id: "cst_hkdm7hhj4h" });
    expect(handle.providerConfirms).toBe(true);
  });

  it("reports a setup the drop-in refused, and one it verified without naming", async () => {
    const refused = scriptedElement();
    const nameless = scriptedElement();
    const { sdk } = sdkWith([refused, nameless]);
    const adapter = createAirwallexPaymentAdapter(sdk);
    await adapter.load({ env: "demo" });
    const ref = { provider: "airwallex" as const, clientSecret: "s", intentId: "cst_1", currency: "USD" };
    const a = adapter.confirmSetup(ref, handleFor(refused), "http://x");
    refused.fire("error", ERROR_DECLINED);
    expect(await a).toEqual({ error: "The card was declined by the issuer." });
    const b = adapter.confirmSetup(ref, handleFor(nameless), "http://x");
    nameless.fire("success", { detail: {} });
    expect("error" in (await b)).toBe(true);
  });

  it("refuses a handle minted by another adapter", async () => {
    const { sdk } = sdkWith([]);
    const adapter = createAirwallexPaymentAdapter(sdk);
    const foreign = { adapter: "stripe" } as CardFormHandle;
    const ref = { provider: "airwallex" as const, clientSecret: "s", intentId: "int_1", currency: "USD" };
    expect("error" in (await adapter.confirmPayment(ref, foreign, "http://x"))).toBe(true);
    expect("error" in (await adapter.confirmSetup(ref, foreign, "http://x"))).toBe(true);
  });

  it("re-mounts the drop-in for a requires_action intent and resolves on its success event", async () => {
    const element = scriptedElement(undefined, true);
    const { sdk, created } = sdkWith([element]);
    const adapter = createAirwallexPaymentAdapter(sdk);
    await adapter.load({ env: "demo" });
    const pending = adapter.handleNextAction({ provider: "airwallex", clientSecret: "sec", intentId: "int_hkdm7hhj4h", currency: "USD" });
    // The element is mounted into an overlay on the page before the customer acts.
    await vi.waitFor(() => expect(element.mounted).not.toBeNull());
    expect(document.querySelector('[data-testid="airwallex-next-action"]')).not.toBeNull();
    expect(created[0]).toMatchObject({ mode: "payment", intent_id: "int_hkdm7hhj4h", client_secret: "sec", currency: "USD" });
    element.fire("success", SUCCESS_INTENT);
    expect(await pending).toEqual({ status: "SUCCEEDED" });
    expect(element.destroyed).toBe(true);
    expect(document.querySelector('[data-testid="airwallex-next-action"]')).toBeNull();
  });

  it("refuses a next action with no intent to challenge, before touching the SDK", async () => {
    const { sdk } = sdkWith([]);
    const adapter = createAirwallexPaymentAdapter(sdk);
    await adapter.load({ env: "demo" });
    const result = await adapter.handleNextAction({ provider: "airwallex", clientSecret: "sec", intentId: "", currency: "USD" });
    expect(result).toEqual({ error: expect.stringMatching(/no payment intent/) });
    expect(sdk.createElement).not.toHaveBeenCalled();
    expect(document.querySelector('[data-testid="airwallex-next-action"]')).toBeNull();
  });

  it("lets the customer leave a challenge whose element is still being created", async () => {
    const element = scriptedElement();
    const { sdk } = sdkWith([element]);
    let release: (() => void) | null = null;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    const slow = sdk.createElement as unknown as ReturnType<typeof vi.fn>;
    slow.mockImplementationOnce(async () => { await gate; return element; });
    const adapter = createAirwallexPaymentAdapter(sdk);
    await adapter.load({ env: "demo" });
    const pending = adapter.handleNextAction({ provider: "airwallex", clientSecret: "sec", intentId: "int_1", currency: "USD" });
    const cancel = await vi.waitFor(() => {
      const button = document.querySelector<HTMLButtonElement>('[data-testid="airwallex-next-action-cancel"]');
      expect(button).not.toBeNull();
      return button!;
    });
    cancel.click();
    expect(await pending).toEqual({ error: "The card check was closed before it finished." });
    expect(document.querySelector('[data-testid="airwallex-next-action"]')).toBeNull();
    // The element that arrives afterwards is torn down, never mounted.
    release!();
    await vi.waitFor(() => expect(element.destroyed).toBe(true));
    expect(element.mounted).toBeNull();
  });

  it("opens a hosted-page URL the SDK hands back only when its origin is on the Airwallex allow-list", async () => {
    const payments = { redirectToCheckout: vi.fn(() => "https://checkout.airwallex.com/pay/int_1") };
    const { sdk } = sdkWith([], payments);
    const launch = { intent_id: "int_1", client_secret: "s" };
    const urls = { successUrl: "http://x/s", cancelUrl: "http://x/c" };
    // Nothing configured: Airwallex's default origins are empty (plan §10 Q3), so
    // a handed-back URL is REFUSED and nothing navigates.
    const refusedNavigate = vi.fn();
    const closed = createAirwallexPaymentAdapter(sdk, refusedNavigate);
    await closed.load({ env: "demo" });
    expect(await closed.launchHosted(launch, urls, "USD")).toEqual({ error: expect.stringMatching(/will not open/) });
    expect(refusedNavigate).not.toHaveBeenCalled();
    // The origin configured: parsed and opened; a malformed or non-https string
    // is refused by the same check.
    const navigate = vi.fn();
    const open = createAirwallexPaymentAdapter(sdk, navigate, (raw) =>
      checkoutRedirectTarget(raw, "airwallex=https://checkout.airwallex.com", "airwallex"),
    );
    await open.load({ env: "demo" });
    expect(await open.launchHosted(launch, urls, "USD")).toEqual({ launched: true });
    expect(navigate).toHaveBeenCalledWith("https://checkout.airwallex.com/pay/int_1");
    payments.redirectToCheckout.mockReturnValueOnce("javascript:alert(1)");
    expect(await open.launchHosted(launch, urls, "USD")).toEqual({ error: expect.stringMatching(/will not open/) });
    payments.redirectToCheckout.mockReturnValueOnce("https://evil.example/pay");
    expect(await open.launchHosted(launch, urls, "USD")).toEqual({ error: expect.stringMatching(/will not open/) });
    expect(navigate).toHaveBeenCalledTimes(1);
  });

  it("launches the hosted page through the SDK from the intent id and client secret, never a URL", async () => {
    const { sdk, payments } = sdkWith([]);
    const adapter = createAirwallexPaymentAdapter(sdk);
    expect("error" in (await adapter.launchHosted({ intent_id: "int_1", client_secret: "s" }, { successUrl: "http://x/s", cancelUrl: "http://x/c" }, "USD"))).toBe(true);
    await adapter.load({ env: "prod" });
    expect(
      await adapter.launchHosted({ url: "https://evil.example/pay" }, { successUrl: "http://x/s", cancelUrl: "http://x/c" }, "USD"),
    ).toEqual({ error: expect.stringMatching(/no intent/) });
    expect(
      await adapter.launchHosted({ intent_id: "int_1", client_secret: "s" }, { successUrl: "http://x/s", cancelUrl: "http://x/c" }, "USD"),
    ).toEqual({ launched: true });
    expect(payments.redirectToCheckout).toHaveBeenCalledWith({
      env: "prod",
      intent_id: "int_1",
      client_secret: "s",
      currency: "USD",
      mode: "payment",
      successUrl: "http://x/s",
    });
  });
});
