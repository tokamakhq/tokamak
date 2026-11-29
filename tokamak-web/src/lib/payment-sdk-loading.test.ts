import { describe, expect, it, vi } from "vitest";

const sdk = vi.hoisted(() => ({
  airwallexImported: vi.fn(),
  airwallexInit: vi.fn().mockResolvedValue({}),
  loadStripe: vi.fn().mockResolvedValue({}),
}));

vi.mock("@stripe/stripe-js", () => {
  throw new Error("The eager Stripe entry point must not be imported");
});

vi.mock("@stripe/stripe-js/pure", () => ({
  loadStripe: sdk.loadStripe,
}));

vi.mock("@airwallex/components-sdk", () => {
  sdk.airwallexImported();
  return { init: sdk.airwallexInit, createElement: vi.fn() };
});

import { createAirwallexPaymentAdapter } from "./payment-adapter-airwallex";
import { createStripePaymentAdapter } from "./payment-adapter-stripe";
import { createStubPaymentAdapter } from "./payment-adapter-stub";

describe("payment SDK loading", () => {
  it("keeps real SDKs unloaded while using either stub provider", async () => {
    for (const provider of ["stripe", "airwallex"] as const) {
      await createStubPaymentAdapter(provider, "https://fake.example.test").load({
        publishable_key: "pk_test_fixture",
        env: "demo",
      });
    }
    expect(sdk.loadStripe).not.toHaveBeenCalled();
    expect(sdk.airwallexImported).not.toHaveBeenCalled();
    expect(sdk.airwallexInit).not.toHaveBeenCalled();
  });

  it("loads Stripe on demand with the configured publishable key", async () => {
    const adapter = createStripePaymentAdapter();
    await adapter.load({ publishable_key: "pk_test_lazy" });
    expect(sdk.loadStripe).toHaveBeenCalledWith("pk_test_lazy");
  });

  it("imports and initializes Airwallex on demand only once", async () => {
    const adapter = createAirwallexPaymentAdapter();
    await adapter.load({ env: "demo" });
    await adapter.load({ env: "demo" });
    expect(sdk.airwallexImported).toHaveBeenCalledTimes(1);
    expect(sdk.airwallexInit).toHaveBeenCalledExactlyOnceWith({
      env: "demo",
      enabledElements: ["payments"],
    });
  });
});
