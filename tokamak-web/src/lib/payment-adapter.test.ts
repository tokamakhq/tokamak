import { describe, expect, it, vi } from "vitest";

import {
  billingReturnUrl,
  createPaymentAdapterRegistry,
  isPaymentProvider,
  selectPaymentAdapter,
  type CardFormHandle,
  type IntentRef,
  type PaymentAdapter,
} from "./payment-adapter";
import { intentIdFromClientSecret } from "./payment-adapter-stripe";
import { createStubPaymentAdapter } from "./payment-adapter-stub";

const FAKE_STRIPE = "http://localhost:12111";
const FAKE_AWX = "http://localhost:12112";

function jsonResponse(status: number, body: unknown): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => body,
  } as unknown as Response;
}

/** stubHandle is what the stub's card form hands back once mounted, for one provider. */
function stubHandle(
  card = { number: "4242 4242 4242 4242", expMonth: "12", expYear: "2030", cvc: "123" },
  provider: "stripe" | "airwallex" = "stripe",
) {
  return { adapter: "stub", provider, card: () => card } as unknown as CardFormHandle;
}
const awxHandle = (card?: { number: string; expMonth: string; expYear: string; cvc: string }) => stubHandle(card, "airwallex");

const stripeRef = (clientSecret: string, intentId = ""): IntentRef => ({
  provider: "stripe",
  clientSecret,
  intentId,
  currency: "USD",
});

const awxRef = (intentId: string): IntentRef => ({
  provider: "airwallex",
  clientSecret: "opaque-secret",
  intentId,
  currency: "USD",
});

describe("payment adapter selection", () => {
  it("selects the stub ONLY when named, and the provider's real adapter otherwise", () => {
    expect(selectPaymentAdapter("stripe", "stub", { stripe: FAKE_STRIPE }).kind).toBe("stub");
    expect(selectPaymentAdapter("airwallex", "stub", { airwallex: FAKE_AWX }).kind).toBe("stub");
    expect(selectPaymentAdapter("stripe", "real", {}).kind).toBe("stripe");
    expect(selectPaymentAdapter("airwallex", "real", {}).kind).toBe("airwallex");
    expect(selectPaymentAdapter("stripe", undefined, {}).kind).toBe("stripe");
    expect(selectPaymentAdapter("airwallex", "fake", { airwallex: FAKE_AWX }).kind).toBe("airwallex");
  });

  it("gives every implementation the same shape", () => {
    // Three implementations written against one interface; this pins that none
    // grows a method the others lack, which is what would let the billing
    // screen start depending on one of them.
    const keys = (a: PaymentAdapter) => Object.keys(a).sort();
    const stub = keys(selectPaymentAdapter("stripe", "stub", { stripe: FAKE_STRIPE }));
    expect(keys(selectPaymentAdapter("airwallex", "stub", { airwallex: FAKE_AWX }))).toEqual(stub);
    expect(keys(selectPaymentAdapter("stripe", "real", {}))).toEqual(stub);
    expect(keys(selectPaymentAdapter("airwallex", "real", {}))).toEqual(stub);
  });

  it("narrows the wire vocabulary and refuses anything else", () => {
    expect(isPaymentProvider("stripe")).toBe(true);
    expect(isPaymentProvider("airwallex")).toBe(true);
    expect(isPaymentProvider("paypal")).toBe(false);
    expect(isPaymentProvider("")).toBe(false);
    expect(isPaymentProvider(undefined)).toBe(false);
  });
});

describe("intentIdFromClientSecret (Stripe only)", () => {
  it("recovers the intent id and refuses anything else", () => {
    expect(intentIdFromClientSecret("pi_3Abc_secret_XYZ")).toBe("pi_3Abc");
    expect(intentIdFromClientSecret("seti_1Abc_secret_XYZ")).toBe("seti_1Abc");
    expect(intentIdFromClientSecret("cs_test_123")).toBe("");
    expect(intentIdFromClientSecret("_secret_x")).toBe("");
    expect(intentIdFromClientSecret("evil/../_secret_x")).toBe("");
  });
});

describe("billingReturnUrl", () => {
  it("lands on the billing screen with the id as a pointer", () => {
    expect(billingReturnUrl("http://localhost:3001", "deposit", "dep_1")).toBe(
      "http://localhost:3001/settings/billing?deposit=dep_1",
    );
    expect(billingReturnUrl("https://app.example", "setup", "seti_1")).toBe(
      "https://app.example/settings/billing?setup=seti_1",
    );
  });
});

describe("the adapter registry (MP-11)", () => {
  function fakeAdapter(provider: "stripe" | "airwallex", loaded: string[]): PaymentAdapter {
    return {
      kind: provider,
      provider,
      async load(cfg) {
        loaded.push(`${provider}:${JSON.stringify(cfg)}`);
      },
      CardForm: () => null,
      confirmSetup: async () => ({ error: "n/a" }),
      confirmPayment: async () => ({ error: "n/a" }),
      handleNextAction: async () => ({ error: "n/a" }),
      launchHosted: async () => ({ error: "n/a" }),
    };
  }

  it("loads each provider once, from the configuration the service published for it", async () => {
    const loaded: string[] = [];
    const registry = createPaymentAdapterRegistry(
      { stripe: { publishable_key: "pk_test_x" }, airwallex: { env: "demo" } },
      (p) => fakeAdapter(p, loaded),
    );
    expect(registry.providers().sort()).toEqual(["airwallex", "stripe"]);
    expect(registry.loaded("stripe")).toBeNull();
    const a = await registry.get("stripe");
    const b = await registry.get("stripe");
    expect(a).toBe(b);
    expect(registry.loaded("stripe")).toBe(a);
    await registry.get("airwallex");
    expect(loaded).toEqual(['stripe:{"publishable_key":"pk_test_x"}', 'airwallex:{"env":"demo"}']);
  });

  it("refuses a provider the deployment did not publish rather than guessing at a credential", async () => {
    const registry = createPaymentAdapterRegistry({ stripe: { publishable_key: "pk" } }, (p) => fakeAdapter(p, []));
    await expect(registry.get("airwallex")).rejects.toThrow(/no client configuration for the airwallex/);
  });

  it("retries a load that failed rather than caching the failure", async () => {
    let attempts = 0;
    const failing: PaymentAdapter = {
      ...fakeAdapter("stripe", []),
      async load() {
        attempts++;
        if (attempts === 1) throw new Error("js.stripe.com unreachable");
      },
    };
    const registry = createPaymentAdapterRegistry({ stripe: { publishable_key: "pk" } }, () => failing);
    await expect(registry.get("stripe")).rejects.toThrow(/unreachable/);
    await expect(registry.get("stripe")).resolves.toBe(failing);
    expect(attempts).toBe(2);
  });
});

describe("stub adapter against fakestripe", () => {
  it("mints a payment method then confirms the setup intent, naming the card", async () => {
    const fetchImpl = vi.fn<typeof fetch>();
    fetchImpl
      .mockResolvedValueOnce(jsonResponse(200, { id: "pm_abc", object: "payment_method" }))
      .mockResolvedValueOnce(jsonResponse(200, { ok: true }));
    const adapter = createStubPaymentAdapter("stripe", FAKE_STRIPE, fetchImpl);
    await adapter.load({ publishable_key: "pk_test_fake" });

    const result = await adapter.confirmSetup(stripeRef("seti_1_secret_x", "seti_1"), stubHandle(), "http://x/return");
    expect(result).toEqual({ payment_method_id: "pm_abc" });

    // Call 1: POST /v1/payment_methods, form-encoded, card[...] fields.
    const [url1, init1] = fetchImpl.mock.calls[0];
    expect(url1).toBe(`${FAKE_STRIPE}/v1/payment_methods`);
    expect(init1?.method).toBe("POST");
    expect((init1?.headers as Record<string, string>)["Content-Type"]).toBe("application/x-www-form-urlencoded");
    expect((init1?.headers as Record<string, string>).Authorization).toBe("Bearer pk_test_fake");
    const form = new URLSearchParams(String(init1?.body));
    expect(form.get("type")).toBe("card");
    expect(form.get("card[number]")).toBe("4242424242424242");

    // Call 2: POST /_control/confirm?intent=<seti>&payment_method=<pm>.
    const [url2, init2] = fetchImpl.mock.calls[1];
    expect(url2).toBe(`${FAKE_STRIPE}/_control/confirm?intent=seti_1&payment_method=pm_abc`);
    expect(init2?.method).toBe("POST");
  });

  it("recovers the intent id from the client secret when the response carried none", async () => {
    const fetchImpl = vi.fn<typeof fetch>();
    fetchImpl.mockResolvedValueOnce(jsonResponse(200, { id: "pm_pay" })).mockResolvedValueOnce(jsonResponse(200, {}));
    const adapter = createStubPaymentAdapter("stripe", `${FAKE_STRIPE}/`, fetchImpl);
    const result = await adapter.confirmPayment(stripeRef("pi_9_secret_x"), stubHandle(), "http://x");
    expect(result).toEqual({ status: "succeeded" });
    expect(fetchImpl.mock.calls[1][0]).toBe(`${FAKE_STRIPE}/_control/confirm?intent=pi_9&payment_method=pm_pay`);
  });

  it("finishes a requires_action intent with a bare confirm", async () => {
    const fetchImpl = vi.fn<typeof fetch>().mockResolvedValueOnce(jsonResponse(200, {}));
    const adapter = createStubPaymentAdapter("stripe", FAKE_STRIPE, fetchImpl);
    expect(await adapter.handleNextAction(stripeRef("pi_7_secret_x", "pi_7"))).toEqual({ status: "succeeded" });
    expect(fetchImpl.mock.calls[0][0]).toBe(`${FAKE_STRIPE}/_control/confirm?intent=pi_7`);
  });

  it("surfaces the fake provider's refusal as an error result", async () => {
    const fetchImpl = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(jsonResponse(402, { error: { message: "Your card was declined." } }));
    const adapter = createStubPaymentAdapter("stripe", FAKE_STRIPE, fetchImpl);
    expect(await adapter.confirmPayment(stripeRef("pi_1_secret_x"), stubHandle(), "http://x")).toEqual({
      error: "Your card was declined.",
    });
  });

  it("refuses a handle minted by another adapter, and a secret that names no intent", async () => {
    const fetchImpl = vi.fn<typeof fetch>();
    const adapter = createStubPaymentAdapter("stripe", FAKE_STRIPE, fetchImpl);
    const foreign = { adapter: "stripe" } as CardFormHandle;
    expect("error" in (await adapter.confirmSetup(stripeRef("seti_1_secret_x"), foreign, "http://x"))).toBe(true);
    expect(await adapter.handleNextAction(stripeRef("not-a-secret"))).toEqual({
      error: "The client secret does not name an intent.",
    });
    expect(fetchImpl).not.toHaveBeenCalled();
  });

  it("refuses to run without a fake provider URL", async () => {
    const fetchImpl = vi.fn<typeof fetch>();
    const adapter = createStubPaymentAdapter("stripe", "", fetchImpl);
    const result = await adapter.confirmPayment(stripeRef("pi_1_secret_x"), stubHandle(), "http://x");
    expect("error" in result && result.error).toMatch(/TOKAMAK_FAKESTRIPE_URL/);
    expect(fetchImpl).not.toHaveBeenCalled();
  });
});

describe("stub adapter against fakeairwallex", () => {
  it("pays the intent by id with the entered card — the client secret is opaque", async () => {
    const fetchImpl = vi.fn<typeof fetch>().mockResolvedValueOnce(jsonResponse(200, { webhook_status: 200 }));
    const adapter = createStubPaymentAdapter("airwallex", FAKE_AWX, fetchImpl);
    await adapter.load({ env: "demo" });
    expect(await adapter.confirmPayment(awxRef("int_1"), awxHandle(), "http://x")).toEqual({ status: "SUCCEEDED" });
    const [url, init] = fetchImpl.mock.calls[0];
    expect(url).toBe(`${FAKE_AWX}/_control/pay?intent=int_1&card=4242424242424242`);
    expect(init?.method).toBe("POST");
  });

  it("verifies the consent for a setup and answers the consent id as the card's handle", async () => {
    const fetchImpl = vi.fn<typeof fetch>().mockResolvedValueOnce(jsonResponse(200, {}));
    const adapter = createStubPaymentAdapter("airwallex", FAKE_AWX, fetchImpl);
    const card = { number: "5555 5555 5555 4444", expMonth: "12", expYear: "2030", cvc: "123" };
    expect(await adapter.confirmSetup(awxRef("cst_1"), awxHandle(card), "http://x")).toEqual({
      payment_method_id: "cst_1",
    });
    expect(fetchImpl.mock.calls[0][0]).toBe(`${FAKE_AWX}/_control/verify?consent=cst_1&card=5555555555554444`);
  });

  it("finishes a requires_action intent by paying it", async () => {
    const fetchImpl = vi.fn<typeof fetch>().mockResolvedValueOnce(jsonResponse(200, {}));
    const adapter = createStubPaymentAdapter("airwallex", FAKE_AWX, fetchImpl);
    expect(await adapter.handleNextAction(awxRef("int_7"))).toEqual({ status: "SUCCEEDED" });
    expect(fetchImpl.mock.calls[0][0]).toBe(`${FAKE_AWX}/_control/pay?intent=int_7`);
  });

  it("surfaces the fake's refusal, and refuses a response that named no intent", async () => {
    const fetchImpl = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(jsonResponse(400, { code: "invalid_status_for_operation", message: "the payment intent is CANCELLED" }));
    const adapter = createStubPaymentAdapter("airwallex", FAKE_AWX, fetchImpl);
    expect(await adapter.confirmPayment(awxRef("int_9"), awxHandle(), "http://x")).toEqual({
      error: "the payment intent is CANCELLED",
    });
    expect("error" in (await adapter.confirmPayment(awxRef(""), awxHandle(), "http://x"))).toBe(true);
    expect(fetchImpl).toHaveBeenCalledTimes(1);
  });

  it("names its own URL variable when unconfigured", async () => {
    const adapter = createStubPaymentAdapter("airwallex", "", vi.fn<typeof fetch>());
    const result = await adapter.confirmPayment(awxRef("int_1"), awxHandle(), "http://x");
    expect("error" in result && result.error).toMatch(/TOKAMAK_FAKEAIRWALLEX_URL/);
  });

  it("refuses a form the OTHER provider's stub mounted", async () => {
    const fetchImpl = vi.fn<typeof fetch>();
    const adapter = createStubPaymentAdapter("airwallex", FAKE_AWX, fetchImpl);
    expect("error" in (await adapter.confirmPayment(awxRef("int_1"), stubHandle(), "http://x"))).toBe(true);
    expect(fetchImpl).not.toHaveBeenCalled();
  });
});

// @vitest-environment jsdom is not needed here: the Stripe adapter's hosted
// launch is a pure validation followed by a navigation, and the navigation is
// stubbed.
describe("stripe adapter hosted launch", () => {
  it("navigates only to a validated checkout URL and refuses everything else", async () => {
    const { createStripePaymentAdapter } = await import("./payment-adapter-stripe");
    const adapter = createStripePaymentAdapter();
    const assigned: string[] = [];
    const original = globalThis.window;
    // A minimal window: location.assign records, nothing else is touched.
    (globalThis as { window: unknown }).window = { location: { assign: (u: string) => assigned.push(u) } };
    try {
      const urls = { successUrl: "http://x/s", cancelUrl: "http://x/c" };
      expect(await adapter.launchHosted({ url: "https://checkout.stripe.com/c/pay/cs_1" }, urls, "USD")).toEqual({ launched: true });
      expect(assigned).toEqual(["https://checkout.stripe.com/c/pay/cs_1"]);
      for (const bad of ["javascript:alert(1)", "http://evil.example/pay", "https://evil.example/pay", "data:text/html,hi", ""]) {
        const result = await adapter.launchHosted({ url: bad }, urls, "USD");
        expect("error" in result, bad).toBe(true);
      }
      expect("error" in (await adapter.launchHosted({ intent_id: "int_1", client_secret: "s" }, urls, "USD"))).toBe(true);
      expect(assigned).toHaveLength(1);
    } finally {
      (globalThis as { window: unknown }).window = original;
    }
  });

  it("loads without a publishable key so a checkout-only deployment never needs Stripe.js", async () => {
    const { createStripePaymentAdapter } = await import("./payment-adapter-stripe");
    const adapter = createStripePaymentAdapter();
    await expect(adapter.load({})).resolves.toBeUndefined();
    const foreign = { adapter: "stub" } as CardFormHandle;
    expect("error" in (await adapter.confirmPayment(stripeRef("pi_1_secret_x"), foreign, "http://x"))).toBe(true);
  });
});
