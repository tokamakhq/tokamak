import { beforeEach, describe, expect, it, vi } from "vitest";

// Mock the SERVICE, not fetch — the store's job is org scoping, the setup
// intent's operation key, and the local last-card rule.
const getConfig = vi.fn();
const listPaymentMethods = vi.fn();
const createSetupIntent = vi.fn();
const setDefaultPaymentMethod = vi.fn();
const removePaymentMethod = vi.fn();
const getAutoTopup = vi.fn();
const putAutoTopup = vi.fn();
let keySeq = 0;

vi.mock("@/services/billing-service", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/services/billing-service")>()),
  billingService: {
    getConfig: (_orgId: number) => getConfig(),
    listPaymentMethods: (_orgId: number) => listPaymentMethods(),
    createSetupIntent: (_orgId: number, payload: unknown) => createSetupIntent(payload),
    setDefaultPaymentMethod: (_orgId: number, id: string) => setDefaultPaymentMethod(id),
    removePaymentMethod: (_orgId: number, id: string) => removePaymentMethod(id),
    getAutoTopup: (_orgId: number) => getAutoTopup(),
    putAutoTopup: (_orgId: number, update: unknown) => putAutoTopup(update),
  },
  newClientOperationKey: () => `op-${++keySeq}`,
}));

import { useOrganizationStore } from "./organization-store";
import { LastCardWithAutoTopup, useBillingAccountStore } from "./billing-account-store";
import { explainAutoTopupRefusal, explainCardRemoval } from "@/components/billing/billing-account-presenters";

const ORG_A = 1;
const ORG_B = 2;

const card = (over: Partial<BillingPaymentMethod> = {}): BillingPaymentMethod => ({
  payment_method_id: "bpm_1",
  provider: "stripe",
  provider_payment_method_id: "pm_1",
  stripe_payment_method_id: "pm_1",
  brand: "visa",
  last4: "4242",
  exp_month: 12,
  exp_year: 2030,
  is_default: true,
  attached_at: "2026-09-01T00:00:00Z",
  ...over,
});

const rule = (over: Partial<BillingAutoTopup> = {}): BillingAutoTopup => ({
  enabled: false,
  threshold: "10",
  amount: "50",
  failures: 0,
  ...over,
});

function actAs(orgId: number | null, isSwitching = false) {
  useOrganizationStore.setState({ activeOrganizationId: orgId, isSwitching });
}

beforeEach(() => {
  for (const fn of [
    getConfig,
    listPaymentMethods,
    createSetupIntent,
    setDefaultPaymentMethod,
    removePaymentMethod,
    getAutoTopup,
    putAutoTopup,
  ]) {
    fn.mockReset();
  }
  keySeq = 0;
  useBillingAccountStore.getState().reset();
  actAs(ORG_A);
});

describe("config", () => {
  it("reads the deployment config once and keeps it across organizations", async () => {
    getConfig.mockResolvedValue({
      card_entry: "elements",
      publishable_key: "pk_test_x",
      currency: "USD",
      receipt_mode: "both",
      default_provider: "stripe",
      providers: { stripe: { publishable_key: "pk_test_x" } },
    });
    await useBillingAccountStore.getState().fetchConfig(ORG_A);
    await useBillingAccountStore.getState().fetchConfig(ORG_A);
    expect(getConfig).toHaveBeenCalledTimes(1);
    expect(useBillingAccountStore.getState().config?.card_entry).toBe("elements");

    actAs(ORG_B);
    await useBillingAccountStore.getState().loadCards(ORG_B);
    // The org-keyed slice moved; the config did not.
    expect(useBillingAccountStore.getState().config?.card_entry).toBe("elements");
  });

  it("keeps a config failure whole", async () => {
    getConfig.mockRejectedValue(new Error("unknown card entry mode"));
    expect(await useBillingAccountStore.getState().fetchConfig(ORG_A)).toBeNull();
    expect(useBillingAccountStore.getState().configError).toBeInstanceOf(Error);
    expect(useBillingAccountStore.getState().configLoaded).toBe(true);
  });
});

describe("cards", () => {
  it("issues nothing for an organization the gateway is not acting as", async () => {
    actAs(ORG_B);
    expect(await useBillingAccountStore.getState().loadCards(ORG_A)).toBeNull();
    expect(listPaymentMethods).not.toHaveBeenCalled();
    actAs(ORG_A, true);
    expect(await useBillingAccountStore.getState().loadCards(ORG_A)).toBeNull();
    expect(listPaymentMethods).not.toHaveBeenCalled();
  });

  it("drops a slice when the organization changes", async () => {
    listPaymentMethods.mockResolvedValueOnce([card()]);
    await useBillingAccountStore.getState().loadCards(ORG_A);
    expect(useBillingAccountStore.getState().cards).toHaveLength(1);

    actAs(ORG_B);
    listPaymentMethods.mockResolvedValueOnce([]);
    await useBillingAccountStore.getState().loadCards(ORG_B);
    expect(useBillingAccountStore.getState().orgId).toBe(ORG_B);
    expect(useBillingAccountStore.getState().cards).toHaveLength(0);
  });

  it("keeps a list failure whole rather than rendering 'no cards'", async () => {
    listPaymentMethods.mockRejectedValueOnce(new Error("503"));
    await useBillingAccountStore.getState().loadCards(ORG_A);
    const s = useBillingAccountStore.getState();
    expect(s.cardsError).toBeInstanceOf(Error);
    expect(s.cardsLoaded).toBe(true);
  });

  it("REFUSES to remove the last card while auto top-up is on, before any request", async () => {
    listPaymentMethods.mockResolvedValue([card()]);
    getAutoTopup.mockResolvedValue(rule({ enabled: true }));
    await useBillingAccountStore.getState().loadCards(ORG_A);
    await useBillingAccountStore.getState().loadAutoTopup(ORG_A);

    await expect(
      useBillingAccountStore.getState().removeCard(ORG_A, "bpm_1"),
    ).rejects.toBeInstanceOf(LastCardWithAutoTopup);
    expect(removePaymentMethod).not.toHaveBeenCalled();
    // The same presenter that explains the backend's 409 explains this.
    const explained = explainCardRemoval(useBillingAccountStore.getState().cardActionError, true);
    expect(explained?.code).toBe("last_card_auto_topup");
  });

  it("honours the backend's 409 when it disagrees with the local view", async () => {
    listPaymentMethods.mockResolvedValue([card(), card({ payment_method_id: "bpm_2", is_default: false })]);
    getAutoTopup.mockResolvedValue(rule({ enabled: true }));
    await useBillingAccountStore.getState().loadCards(ORG_A);
    await useBillingAccountStore.getState().loadAutoTopup(ORG_A);
    const refusal = Object.assign(new Error("last card"), { status: 409 });
    removePaymentMethod.mockRejectedValueOnce(refusal);
    await expect(useBillingAccountStore.getState().removeCard(ORG_A, "bpm_2")).rejects.toBe(refusal);
    expect(useBillingAccountStore.getState().cardActionError).toBe(refusal);
    expect(useBillingAccountStore.getState().cardBusyId).toBeNull();
  });

  it("removes a card when auto top-up is off and re-reads the list and the rule", async () => {
    listPaymentMethods.mockResolvedValueOnce([card()]).mockResolvedValueOnce([]);
    getAutoTopup.mockResolvedValue(rule());
    removePaymentMethod.mockResolvedValueOnce(undefined);
    await useBillingAccountStore.getState().loadCards(ORG_A);
    await useBillingAccountStore.getState().loadAutoTopup(ORG_A);
    await useBillingAccountStore.getState().removeCard(ORG_A, "bpm_1");
    expect(removePaymentMethod).toHaveBeenCalledWith("bpm_1");
    expect(useBillingAccountStore.getState().cards).toHaveLength(0);
    expect(getAutoTopup).toHaveBeenCalledTimes(2);
  });

  it("mints ONE operation key per open setup and replays it", async () => {
    createSetupIntent
      .mockRejectedValueOnce(new Error("timeout"))
      .mockResolvedValueOnce({ setup_intent_id: "seti_1", client_secret: "seti_1_secret_x" });
    await expect(useBillingAccountStore.getState().beginSetup(ORG_A)).rejects.toThrow("timeout");
    const created = await useBillingAccountStore.getState().beginSetup(ORG_A);
    expect(created.setup_intent_id).toBe("seti_1");
    expect(createSetupIntent.mock.calls.map((c) => (c[0] as { client_operation_key: string }).client_operation_key)).toEqual([
      "op-1",
      "op-1",
    ]);
    // Once created, asking again returns the SAME intent without a request.
    expect(await useBillingAccountStore.getState().beginSetup(ORG_A)).toBe(created);
    expect(createSetupIntent).toHaveBeenCalledTimes(2);
    // Abandoning starts fresh.
    useBillingAccountStore.getState().abandonSetup(ORG_A);
    createSetupIntent.mockResolvedValueOnce({ setup_intent_id: "seti_2", client_secret: "s" });
    await useBillingAccountStore.getState().beginSetup(ORG_A);
    expect((createSetupIntent.mock.calls[2][0] as { client_operation_key: string }).client_operation_key).toBe("op-2");
  });
});

describe("auto top-up", () => {
  it("keeps the 422 for enabling without a card WHOLE, so the screen can explain it", async () => {
    getAutoTopup.mockResolvedValue(rule());
    await useBillingAccountStore.getState().loadAutoTopup(ORG_A);
    const refusal = Object.assign(new Error("a default payment method is required"), {
      status: 422,
      code: "no_default_payment_method",
    });
    putAutoTopup.mockRejectedValueOnce(refusal);
    await expect(
      useBillingAccountStore.getState().saveAutoTopup(ORG_A, { enabled: true, threshold: "10", amount: "50" }),
    ).rejects.toBe(refusal);
    const s = useBillingAccountStore.getState();
    expect(s.autoTopupSaveError).toBe(refusal);
    expect(s.autoTopupSaving).toBe(false);
    // The rule held is unchanged: nothing was enabled.
    expect(s.autoTopup?.enabled).toBe(false);
    const explained = explainAutoTopupRefusal(s.autoTopupSaveError, true);
    expect(explained?.action).toBe("add_card");
    expect(explained?.detail).toBe("a default payment method is required");
  });

  it("adopts the SERVICE'S answer as the rule after a save", async () => {
    getAutoTopup.mockResolvedValue(rule());
    await useBillingAccountStore.getState().loadAutoTopup(ORG_A);
    putAutoTopup.mockResolvedValueOnce(
      rule({ enabled: true, threshold: "10.00", amount: "50.00", default_payment_method: { brand: "visa", last4: "4242" } }),
    );
    await useBillingAccountStore.getState().saveAutoTopup(ORG_A, { enabled: true, threshold: "10", amount: "50" });
    expect(putAutoTopup).toHaveBeenCalledWith({ enabled: true, threshold: "10", amount: "50" });
    expect(useBillingAccountStore.getState().autoTopup?.threshold).toBe("10.00");
    expect(useBillingAccountStore.getState().autoTopup?.enabled).toBe(true);
  });

  it("refuses to save for an organization the gateway is not acting as", async () => {
    actAs(ORG_B);
    await expect(
      useBillingAccountStore.getState().saveAutoTopup(ORG_A, { enabled: true, threshold: "1", amount: "5" }),
    ).rejects.toThrow(/active organization changed/);
    expect(putAutoTopup).not.toHaveBeenCalled();
    // AND SAYS SO WHERE THE SCREEN LOOKS. The card's catch keeps nothing of its
    // own, so a refusal that bypassed autoTopupSaveError discarded the customer's
    // typed figures with no banner at all.
    const err = useBillingAccountStore.getState().autoTopupSaveError;
    expect(err).toBeInstanceOf(Error);
    expect((err as Error).message).toMatch(/active organization changed/);
  });

  it("drops a rule read that started before a save, so it cannot revert the save", async () => {
    getAutoTopup.mockResolvedValue(rule());
    await useBillingAccountStore.getState().loadAutoTopup(ORG_A);

    // A trailing GET (the kind removing or promoting a card fires) is in the air…
    let releaseStaleRead: (r: BillingAutoTopup) => void = () => {};
    getAutoTopup.mockImplementationOnce(
      () => new Promise<BillingAutoTopup>((resolve) => (releaseStaleRead = resolve)),
    );
    const stale = useBillingAccountStore.getState().loadAutoTopup(ORG_A, true);

    // …while the customer saves a new rule, and the PUT resolves first.
    putAutoTopup.mockResolvedValueOnce(rule({ enabled: true, threshold: "25.00", amount: "80.00" }));
    await useBillingAccountStore.getState().saveAutoTopup(ORG_A, { enabled: true, threshold: "25", amount: "80" });
    expect(useBillingAccountStore.getState().autoTopup?.threshold).toBe("25.00");

    // The old read lands afterwards with the pre-save rule.
    releaseStaleRead(rule({ enabled: false, threshold: "10", amount: "50" }));
    await stale;

    const s = useBillingAccountStore.getState();
    expect(s.autoTopup?.threshold).toBe("25.00");
    expect(s.autoTopup?.enabled).toBe(true);
    expect(s.autoTopupLoading).toBe(false);
  });
});


describe("awaitCard is provider-qualified", () => {
  const legacyOnly = (over: Partial<BillingPaymentMethod> = {}): BillingPaymentMethod =>
    ({ ...card(), provider: undefined as unknown as BillingPaymentMethod["provider"], provider_payment_method_id: "", ...over });

  it("matches a card by (provider, handle) and never across providers", async () => {
    actAs(ORG_A);
    listPaymentMethods.mockResolvedValue([
      card({ payment_method_id: "bpm_stripe", provider: "stripe", provider_payment_method_id: "handle_1" }),
      card({ payment_method_id: "bpm_awx", provider: "airwallex", provider_payment_method_id: "handle_1" }),
    ]);
    const awx = await useBillingAccountStore.getState().awaitCard(ORG_A, "airwallex", "handle_1");
    expect(awx?.payment_method_id).toBe("bpm_awx");
    const stripe = await useBillingAccountStore.getState().awaitCard(ORG_A, "stripe", "handle_1");
    expect(stripe?.payment_method_id).toBe("bpm_stripe");
  });

  it("reads a providerless legacy row through the Stripe alias only, never its generic handle", async () => {
    actAs(ORG_A);
    // A providerless row whose GENERIC handle collides with an Airwallex consent id
    // must not be taken for the Airwallex card — it has no provenance at all.
    listPaymentMethods.mockResolvedValue([
      legacyOnly({ payment_method_id: "bpm_legacy", provider_payment_method_id: "cst_1", stripe_payment_method_id: "pm_legacy" }),
    ]);
    const store = useBillingAccountStore.getState();
    await expect(Promise.race([store.awaitCard(ORG_A, "airwallex", "cst_1"), new Promise((r) => setTimeout(() => r("timeout"), 50))])).resolves.toBe("timeout");
    expect((await store.awaitCard(ORG_A, "stripe", "pm_legacy"))?.payment_method_id).toBe("bpm_legacy");
  });
});
