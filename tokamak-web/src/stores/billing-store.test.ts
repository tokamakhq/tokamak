import { beforeEach, describe, expect, it, vi } from "vitest";

// Mock the SERVICE, not fetch — the store's job is org scoping, idempotency,
// caching and the local deposit record, not URL construction (which
// billing-service.test.ts covers).
const getCredits = vi.fn();
const createDeposit = vi.fn();
const getDeposit = vi.fn();
const listDeposits = vi.fn();
const newClientOperationKey = vi.fn();
//
// EVERY METHOD NOW TAKES THE ORGANIZATION FIRST — the org the caller believes it
// is acting as, which the service checks the gateway's answer against. The stubs
// drop it and forward only what the assertions are about, so the call-shape
// assertions below stay about the payload rather than about the plumbing.
//
// `attributed` drives the third argument of `createDeposit`, the scope observer.
// It defaults to FALSE, which is what an absent `X-Tokamak-Organization-Id`
// produces — so every test that does not set it is also a test that a gateway
// predating D2 behaves exactly as it did.
let attributed = false;
//
// `canonicalAmount` is deliberately NOT stubbed. The store's idempotency
// depends on "25" and "25.00" naming ONE intent, and an identity stub would let
// these tests pass while the shipped code minted two keys and charged twice.
vi.mock("@/services/billing-service", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/services/billing-service")>()),
  billingService: {
    getCredits: (_orgId: number) => getCredits(),
    createDeposit: (
      _orgId: number,
      payload: unknown,
      onScope?: (scope: { attributed: boolean }) => void,
    ) => {
      onScope?.({ attributed });
      return createDeposit(payload);
    },
    getDeposit: (_orgId: number, id: string) => getDeposit(id),
    listDeposits: (_orgId: number, page?: unknown) => listDeposits(page),
  },
  newClientOperationKey: () => newClientOperationKey(),
}));

import { useOrganizationStore } from "./organization-store";
import {
  BillingScopeMismatchError,
  BillingScopeUnreadableError,
} from "@/services/billing-service";
import {
  PurchaseAlreadyOpen,
  PurchaseProtectionUnavailable,
  UnverifiedPurchaseScope,
  useBillingStore,
} from "./billing-store";

const ORG_A = 1;
const ORG_B = 2;

const store = new Map<string, string>();

function credits(over: Partial<BillingCredits> = {}): BillingCredits {
  return {
    ledger_balance: "100",
    available: "90",
    reserved: "10",
    outstanding_debt: "0",
    purchased_principal: "150",
    lifetime_settled_spend: "50",
    version: 7,
    as_of: "2026-08-29T10:00:00Z",
    ...over,
  };
}

let keySeq = 0;

/**
 * actAs sets what the GATEWAY would act as.
 *
 * The billing store's own `orgId` cannot answer that question: a tenant switch
 * calls `set-active` and only THEN reloads, so between the response and the
 * navigation the server has already moved while every in-memory store still
 * names the old organization. Every request the store issues is gated on this.
 */
/**
 * abandonCurrent abandons the record this browser currently holds.
 *
 * The action takes the operation key EXPLICITLY — the caller must name the
 * record the customer was shown — so the helper reads whichever copy exists.
 */
function abandonCurrent(orgId: number) {
  const shown = useBillingStore.getState().pendingPurchase;
  let opKey = shown?.opKey;
  if (!opKey) {
    const raw = store.get(`tokamak-billing-pending:${orgId}`);
    if (raw) opKey = (JSON.parse(raw) as { opKey?: string }).opKey;
  }
  return useBillingStore.getState().forgetPendingPurchase(orgId, opKey ?? "");
}

/** flush lets queued microtasks (and the purchase lock) run. */
async function flush() {
  for (let i = 0; i < 25; i++) await Promise.resolve();
}

function actAs(orgId: number | null, isSwitching = false) {
  useOrganizationStore.setState({ activeOrganizationId: orgId, isSwitching });
}

beforeEach(() => {
  getCredits.mockReset();
  createDeposit.mockReset();
  getDeposit.mockReset();
  listDeposits.mockReset();
  attributed = false;
  keySeq = 0;
  newClientOperationKey.mockReset().mockImplementation(() => `op-${++keySeq}`);
  store.clear();
  vi.stubGlobal("window", {
    localStorage: {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => void store.set(k, v),
      removeItem: (k: string) => void store.delete(k),
    },
  });
  useBillingStore.getState().reset();
  actAs(ORG_A);
});

describe("fetchCredits", () => {
  it("caches within the TTL and refetches on force", async () => {
    getCredits.mockResolvedValue(credits());

    await useBillingStore.getState().fetchCredits(ORG_A);
    await useBillingStore.getState().fetchCredits(ORG_A);
    expect(getCredits).toHaveBeenCalledTimes(1);

    await useBillingStore.getState().fetchCredits(ORG_A, true);
    expect(getCredits).toHaveBeenCalledTimes(2);
  });

  it("keeps the error WHOLE rather than flattening it to a message", async () => {
    // A billing refusal carries the code and the top-up pointer that make it
    // actionable. A store that kept only `err.message` would throw both away
    // before the component that needs them ever saw them.
    const refusal = Object.assign(new Error("no credit"), {
      status: 402,
      code: "insufficient_credit",
      billing: { code: "insufficient_credit", retryable: false, top_up_url: "/x" },
    });
    getCredits.mockRejectedValue(refusal);

    await useBillingStore.getState().fetchCredits(ORG_A);
    const state = useBillingStore.getState();
    expect(state.lastError).toBe(refusal);
    expect(state.creditsLoaded).toBe(true);
  });

  it("SAYS whether the balance it leaves behind is fresh", async () => {
    // The checkout return announces a credit and then points at the balance.
    // A refresh that failed but resolved anyway let it call a pre-credit figure
    // current.
    getCredits.mockResolvedValueOnce(credits());
    expect(await useBillingStore.getState().fetchCredits(ORG_A)).toBe(true);

    getCredits.mockRejectedValueOnce(new Error("gateway down"));
    expect(await useBillingStore.getState().fetchCredits(ORG_A, true)).toBe(false);

    getCredits.mockRejectedValueOnce(
      Object.assign(new Error("frozen"), { status: 403 }),
    );
    expect(await useBillingStore.getState().fetchCredits(ORG_A, true)).toBe(false);
  });

  it("keeps the balance STALE while the retry is in flight", async () => {
    // `lastError` is cleared when the next read starts, so for the duration of
    // a retry the retained figures looked current again and the screen went
    // back to "Billing is active" / "Spendable now" about a balance nobody had
    // managed to re-read.
    getCredits.mockResolvedValueOnce(credits());
    await useBillingStore.getState().fetchCredits(ORG_A);
    expect(useBillingStore.getState().creditsFresh).toBe(true);

    getCredits.mockRejectedValueOnce(new Error("gateway down"));
    await useBillingStore.getState().fetchCredits(ORG_A, true);
    expect(useBillingStore.getState().creditsFresh).toBe(false);

    let resolve: (v: BillingCredits) => void = () => {};
    getCredits.mockReturnValueOnce(new Promise<BillingCredits>((r) => (resolve = r)));
    const retry = useBillingStore.getState().fetchCredits(ORG_A, true);
    expect(useBillingStore.getState().lastError).toBeNull();
    // …and yet the figures held are still the old ones.
    expect(useBillingStore.getState().creditsFresh).toBe(false);

    resolve(credits({ available: "7" }));
    await retry;
    expect(useBillingStore.getState().creditsFresh).toBe(true);
  });

  it("keeps the last known balance when a refresh fails", async () => {
    // A failed refresh does not make the last known balance untrue, and
    // blanking the card would replace a slightly stale figure with none at all.
    getCredits.mockResolvedValueOnce(credits({ available: "90" }));
    await useBillingStore.getState().fetchCredits(ORG_A);

    getCredits.mockRejectedValueOnce(new Error("gateway down"));
    await useBillingStore.getState().fetchCredits(ORG_A, true);

    expect(useBillingStore.getState().credits?.available).toBe("90");
    expect(useBillingStore.getState().lastError).toBeTruthy();
  });

  it("does not DROP a forced read that arrives while one is in flight", async () => {
    // The checkout return forces a refresh because the balance has just moved.
    // Swallowing it because the mount's ordinary read was already running is how
    // "Credit added" ended up beside the balance as it was BEFORE the credit.
    let resolveFirst: (v: BillingCredits) => void = () => {};
    getCredits.mockReturnValueOnce(
      new Promise<BillingCredits>((r) => (resolveFirst = r)),
    );
    const first = useBillingStore.getState().fetchCredits(ORG_A);

    getCredits.mockResolvedValueOnce(credits({ available: "500" }));
    const forced = useBillingStore.getState().fetchCredits(ORG_A, true);

    resolveFirst(credits({ available: "0" }));
    await first;
    await forced;

    expect(getCredits).toHaveBeenCalledTimes(2);
    expect(useBillingStore.getState().credits?.available).toBe("500");
  });

  it("CHAINS the forced read rather than racing it", async () => {
    // Two concurrent reads can answer out of order, and the stale one landing
    // last is the very failure the force exists to prevent.
    let firstStarted = false;
    let secondStartedWhileFirstRan = false;
    let resolveFirst: (v: BillingCredits) => void = () => {};
    getCredits.mockImplementationOnce(() => {
      firstStarted = true;
      return new Promise<BillingCredits>((r) => (resolveFirst = r));
    });
    getCredits.mockImplementationOnce(() => {
      if (firstStarted) secondStartedWhileFirstRan = true;
      return Promise.resolve(credits({ available: "500" }));
    });

    const first = useBillingStore.getState().fetchCredits(ORG_A);
    const forced = useBillingStore.getState().fetchCredits(ORG_A, true);
    expect(secondStartedWhileFirstRan).toBe(false);

    resolveFirst(credits({ available: "0" }));
    await first;
    await forced;
    expect(useBillingStore.getState().credits?.available).toBe("500");
  });

  it("does not stack concurrent reads", async () => {
    let resolve: (v: BillingCredits) => void = () => {};
    getCredits.mockReturnValue(new Promise<BillingCredits>((r) => (resolve = r)));

    const first = useBillingStore.getState().fetchCredits(ORG_A);
    await useBillingStore.getState().fetchCredits(ORG_A);
    resolve(credits());
    await first;

    expect(getCredits).toHaveBeenCalledTimes(1);
  });
});

// ── Organization scoping ────────────────────────────────────────────────────
//
// A balance is the most misleading thing a UI can show for the wrong tenant:
// org A's $500 while the user is acting as org B is worse than showing nothing,
// because it is actionable and wrong.

describe("organization scoping", () => {
  it("drops everything when the active organization changes", async () => {
    getCredits.mockResolvedValueOnce(credits({ available: "90" }));
    await useBillingStore.getState().fetchCredits(ORG_A);
    expect(useBillingStore.getState().credits?.available).toBe("90");

    // Inside the TTL — which must NOT be honoured across a tenant switch.
    getCredits.mockResolvedValueOnce(credits({ available: "5" }));
    actAs(ORG_B);
    await useBillingStore.getState().fetchCredits(ORG_B);

    expect(getCredits).toHaveBeenCalledTimes(2);
    expect(useBillingStore.getState().orgId).toBe(ORG_B);
    expect(useBillingStore.getState().credits?.available).toBe("5");
  });

  it("drops a read that lands after the organization changed", async () => {
    // The switch happens WHILE org A's read is in flight. Applying it on
    // arrival would paint one org's balance onto another's screen.
    let resolveA: (v: BillingCredits) => void = () => {};
    getCredits.mockReturnValueOnce(
      new Promise<BillingCredits>((r) => (resolveA = r)),
    );
    const pendingA = useBillingStore.getState().fetchCredits(ORG_A);

    getCredits.mockResolvedValueOnce(credits({ available: "5" }));
    actAs(ORG_B);
    await useBillingStore.getState().fetchCredits(ORG_B);

    resolveA(credits({ available: "999" }));
    await pendingA;

    expect(useBillingStore.getState().orgId).toBe(ORG_B);
    expect(useBillingStore.getState().credits?.available).toBe("5");
  });

  it("drops a FAILED read that lands after the organization changed", async () => {
    // An error is as tenant-specific as a balance: org A's 402 must not explain
    // a refusal org B never received.
    let rejectA: (e: unknown) => void = () => {};
    getCredits.mockReturnValueOnce(
      new Promise<BillingCredits>((_, rej) => (rejectA = rej)),
    );
    const pendingA = useBillingStore.getState().fetchCredits(ORG_A);

    getCredits.mockResolvedValueOnce(credits());
    actAs(ORG_B);
    await useBillingStore.getState().fetchCredits(ORG_B);

    rejectA(new Error("org A refusal"));
    await pendingA;

    expect(useBillingStore.getState().lastError).toBeNull();
  });

  it("does not let an OLDER read of the same org overwrite a newer one", async () => {
    // A → B → A. The org id alone cannot tell these apart: the first A read and
    // the second both belong to org A, so an id-only guard lets the earlier
    // (slower) one land last and paint a stale balance the user then acts on.
    let resolveFirstA: (v: BillingCredits) => void = () => {};
    getCredits.mockReturnValueOnce(
      new Promise<BillingCredits>((r) => (resolveFirstA = r)),
    );
    const firstA = useBillingStore.getState().fetchCredits(ORG_A);

    getCredits.mockResolvedValueOnce(credits({ available: "0" }));
    actAs(ORG_B);
    await useBillingStore.getState().fetchCredits(ORG_B);

    getCredits.mockResolvedValueOnce(credits({ available: "42" }));
    actAs(ORG_A);
    await useBillingStore.getState().fetchCredits(ORG_A);
    expect(useBillingStore.getState().credits?.available).toBe("42");

    resolveFirstA(credits({ available: "999" }));
    await firstA;

    expect(useBillingStore.getState().credits?.available).toBe("42");
  });

  it("keeps each organization's remembered purchases apart", () => {
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_a");
    expect(store.get("tokamak-billing-deposits:1")).toBe(JSON.stringify(["dep_a"]));

    actAs(ORG_B);
    useBillingStore.setState({ orgId: ORG_B, rememberedDepositIds: [] });
    useBillingStore.getState().rememberDeposit(ORG_B, "dep_b");

    expect(store.get("tokamak-billing-deposits:1")).toBe(JSON.stringify(["dep_a"]));
    expect(store.get("tokamak-billing-deposits:2")).toBe(JSON.stringify(["dep_b"]));
  });

  it("does not let one organization's 404 delete another's record", async () => {
    // The old shared key made org B's contracted 404 permanently forget org A's
    // purchase.
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_a");

    actAs(ORG_B);
    useBillingStore.setState({ orgId: ORG_B, rememberedDepositIds: ["dep_a"] });
    getDeposit.mockRejectedValue(Object.assign(new Error("nope"), { status: 404 }));
    await useBillingStore.getState().loadDeposit(ORG_B, "dep_a");

    expect(store.get("tokamak-billing-deposits:1")).toBe(JSON.stringify(["dep_a"]));
  });
});

// ── Idempotency ─────────────────────────────────────────────────────────────

describe("startDeposit", () => {
  it("REUSES the key when a retry follows a failure", async () => {
    // The backend may have created the deposit and lost the response. Retrying
    // with the same key replays it; a new key would be a second purchase.
    createDeposit.mockRejectedValueOnce(new Error("network"));
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toThrow();

    createDeposit.mockResolvedValueOnce({
      deposit_id: "dep_1",
      checkout_url: "https://checkout",
      replayed: true,
    });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");

    expect(createDeposit.mock.calls[0][0]).toMatchObject({ client_operation_key: "op-1" });
    expect(createDeposit.mock.calls[1][0]).toMatchObject({ client_operation_key: "op-1" });
    expect(newClientOperationKey).toHaveBeenCalledTimes(1);
  });

  it("REPLAYS an open session rather than starting a second payable one", async () => {
    // A checkout page the customer walked away from is still payable until it
    // expires, and the in-memory key map does not survive the navigation to the
    // provider and back. "Cancel, then click again" therefore used to start a
    // SECOND session — and paying the retry, then going back and finishing the
    // first, charged twice.
    createDeposit.mockResolvedValue({ deposit_id: "dep_1", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");

    // Simulate the round trip: the tab reloaded, so nothing is left in memory.
    useBillingStore.getState().reset();
    actAs(ORG_A);
    getCredits.mockResolvedValue(credits());
    await useBillingStore.getState().fetchCredits(ORG_A);

    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");

    const keys = createDeposit.mock.calls.map(
      (c) => (c[0] as { client_operation_key: string }).client_operation_key,
    );
    expect(keys[0]).toBe(keys[1]);
  });

  it("starts a NEW purchase once the open one is terminal", async () => {
    createDeposit.mockResolvedValue({ deposit_id: "dep_1", checkout_url: "https://c" });
    useBillingStore.setState({ orgId: ORG_A });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    expect(useBillingStore.getState().pendingPurchase?.depositId).toBe("dep_1");

    // The backend's own status — never a local guess — closes the session.
    getDeposit.mockResolvedValue({ deposit_id: "dep_1", status: "credited" });
    await useBillingStore.getState().loadDeposit(ORG_A, "dep_1");
    expect(useBillingStore.getState().pendingPurchase).toBeNull();

    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    const keys = createDeposit.mock.calls.map(
      (c) => (c[0] as { client_operation_key: string }).client_operation_key,
    );
    expect(keys[1]).not.toBe(keys[0]);
  });

  it("keeps the session open on a status that is NOT terminal", async () => {
    // `pending` is a session still open at the provider and
    // `paid_pending_credit` is money that has arrived and is being applied.
    // Neither authorises starting a second purchase.
    for (const status of ["pending", "paid_pending_credit"]) {
      useBillingStore.getState().reset();
      actAs(ORG_A);
      useBillingStore.setState({ orgId: ORG_A });
      createDeposit.mockResolvedValue({ deposit_id: "dep_1", checkout_url: "https://c" });
      await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");

      getDeposit.mockResolvedValue({ deposit_id: "dep_1", status });
      await useBillingStore.getState().loadDeposit(ORG_A, "dep_1");
      expect(useBillingStore.getState().pendingPurchase?.depositId).toBe("dep_1");
    }
  });

  it("only an EXPLICIT act starts a separate purchase", async () => {
    createDeposit.mockResolvedValue({ deposit_id: "dep_1", checkout_url: "https://c" });
    useBillingStore.setState({ orgId: ORG_A });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");

    abandonCurrent(ORG_A);
    expect(useBillingStore.getState().pendingPurchase).toBeNull();

    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    const keys = createDeposit.mock.calls.map(
      (c) => (c[0] as { client_operation_key: string }).client_operation_key,
    );
    expect(keys[1]).not.toBe(keys[0]);
  });

  it("mints a new key for a genuinely new intent", async () => {
    // Each attempt is abandoned explicitly first, because an OPEN one blocks a
    // different amount outright — see the test below.
    createDeposit.mockRejectedValue(new Error("network"));
    await expect(useBillingStore.getState().startDeposit(ORG_A, "25", "USD")).rejects.toThrow();
    abandonCurrent(ORG_A);
    await expect(useBillingStore.getState().startDeposit(ORG_A, "50", "USD")).rejects.toThrow();
    abandonCurrent(ORG_A);
    actAs(ORG_B);
    await expect(useBillingStore.getState().startDeposit(ORG_B, "50", "USD")).rejects.toThrow();
    actAs(ORG_A);

    const keys = createDeposit.mock.calls.map((c) => (c[0] as { client_operation_key: string }).client_operation_key);
    expect(new Set(keys).size).toBe(3);
  });

  it("treats equivalent spellings of an amount as ONE intent", async () => {
    // "25" typed by hand and "25.00" from a preset button are the same
    // purchase. Keying the retry on the raw string made the second attempt mint
    // a fresh key — a customer who retried through the other control paid
    // twice.
    createDeposit.mockRejectedValueOnce(new Error("network"));
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toThrow();

    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_1", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, " 25.00 ", "usd");

    const keys = createDeposit.mock.calls.map(
      (c) => (c[0] as { client_operation_key: string }).client_operation_key,
    );
    expect(keys[0]).toBe(keys[1]);
    expect(newClientOperationKey).toHaveBeenCalledTimes(1);
  });

  it("REFUSES a different amount while an attempt is unresolved", async () => {
    // Replaying only on an exact intent match meant editing the amount and
    // pressing the same button opened a SECOND payable session — walking past
    // the "start a separate purchase" decision entirely.
    createDeposit.mockRejectedValue(new Error("network"));
    await expect(useBillingStore.getState().startDeposit(ORG_A, "25", "USD")).rejects.toThrow();
    expect(createDeposit).toHaveBeenCalledTimes(1);

    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "50", "USD"),
    ).rejects.toBeInstanceOf(PurchaseAlreadyOpen);
    expect(createDeposit).toHaveBeenCalledTimes(1);

    // The same amount replays the same key, which is the whole point.
    await expect(useBillingStore.getState().startDeposit(ORG_A, "25", "USD")).rejects.toThrow();
    const keys = createDeposit.mock.calls.map(
      (c) => (c[0] as { client_operation_key: string }).client_operation_key,
    );
    expect(keys[1]).toBe(keys[0]);
  });

  it("recovers the key of an UNCERTAIN attempt across a reload", async () => {
    // The POST was issued and its answer never arrived — a timeout, a closed
    // laptop. The backend may well have created the deposit, so the key is
    // written down BEFORE the request; without that, the next attempt after a
    // reload is a second purchase.
    createDeposit.mockRejectedValueOnce(new Error("network"));
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toThrow();

    // Nothing survives in memory.
    useBillingStore.getState().reset();
    actAs(ORG_A);

    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_1", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");

    const keys = createDeposit.mock.calls.map(
      (c) => (c[0] as { client_operation_key: string }).client_operation_key,
    );
    expect(keys[1]).toBe(keys[0]);
  });

  it("tells the caller when the open purchase could NOT be written down", async () => {
    // That record is the only thing standing between one uncertain attempt and
    // two payable sessions across a reload. A silent failure would leave the
    // customer assuming a protection that is not there.
    vi.stubGlobal("window", {
      localStorage: {
        getItem: () => null,
        setItem: () => {
          throw new Error("quota exceeded");
        },
        removeItem: () => {},
      },
    });
    useBillingStore.setState({ orgId: ORG_A });
    // NOTHING IS SENT. Without that record a retry after a reload would be a
    // second purchase, and the customer would find out by being charged twice.
    // Refusing to sell in a browser that cannot remember the attempt is a worse
    // experience and a much better outcome.
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(PurchaseProtectionUnavailable);
    expect(createDeposit).not.toHaveBeenCalled();
    expect(useBillingStore.getState().pendingPurchaseUnsaved).toBe(true);
  });

  it("refuses to join a DIFFERENT intent onto the request in flight", async () => {
    // Single-flighting by "is something running" handed the second caller the
    // first caller's checkout URL — for a different amount, or a different
    // organization's wallet.
    let resolve: (v: unknown) => void = () => {};
    createDeposit.mockReturnValue(new Promise((r) => (resolve = r)));

    const a = useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    const other = useBillingStore.getState().startDeposit(ORG_A, "50", "USD");

    await expect(other).rejects.toThrow(/already being started/);
    resolve({ deposit_id: "dep_1", checkout_url: "https://c" });
    await a;
    expect(createDeposit).toHaveBeenCalledTimes(1);
  });

  it("gives up on a purchase POST that never settles, KEEPING the key", async () => {
    // A hung POST left `isDepositing` and the single-flight slot set forever:
    // the same intent retried joined a dead promise and every other purchase
    // was refused. The operation key survives, so the retry replays rather than
    // buying a second time.
    vi.useFakeTimers();
    try {
      createDeposit.mockReturnValueOnce(new Promise(() => {}));
      const hung = useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
      const assertion = expect(hung).rejects.toThrow(/did not respond in time/);
      await vi.advanceTimersByTimeAsync(21_000);
      await assertion;
    } finally {
      vi.useRealTimers();
    }

    expect(useBillingStore.getState().isDepositing).toBe(false);

    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_1", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");

    const keys = createDeposit.mock.calls.map(
      (c) => (c[0] as { client_operation_key: string }).client_operation_key,
    );
    expect(keys[1]).toBe(keys[0]);
  });

  it("BLOCKS a purchase whose organization could not be established, across a reload", async () => {
    // The error that explains it lives only in this page's memory. Without a
    // marker on the record, a reload turns it back into an ordinary replayable
    // session — re-opening a checkout for an organization nobody can name.
    let resolve: (v: unknown) => void = () => {};
    createDeposit.mockReturnValue(new Promise((r) => (resolve = r)));
    useBillingStore.setState({ orgId: ORG_A });

    const attempt = useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    actAs(ORG_A, true);
    resolve({ deposit_id: "dep_1", checkout_url: "https://c" });
    await expect(attempt).rejects.toBeInstanceOf(UnverifiedPurchaseScope);

    // The reload — landing in the OTHER organization, which is the whole point:
    // the deposit may belong to either, so a block filed under one of them let
    // the reload buy again under the other.
    useBillingStore.getState().reset();
    actAs(ORG_B);
    createDeposit.mockClear();

    await expect(
      useBillingStore.getState().startDeposit(ORG_B, "25", "USD"),
    ).rejects.toBeInstanceOf(UnverifiedPurchaseScope);
    expect(createDeposit).not.toHaveBeenCalled();

    actAs(ORG_A);
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(UnverifiedPurchaseScope);
    expect(createDeposit).not.toHaveBeenCalled();

    // Abandoning an ordinary session does NOT release it — that block is about
    // a purchase in a possibly different organization, which the customer has
    // not seen. Only its own acknowledgement, naming the id, does.
    await abandonCurrent(ORG_A);
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(UnverifiedPurchaseScope);

    await useBillingStore.getState().acknowledgeUnverifiedPurchase("wrong_id");
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(UnverifiedPurchaseScope);

    await useBillingStore.getState().acknowledgeUnverifiedPurchase("dep_1");
    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_2", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    expect(createDeposit).toHaveBeenCalledTimes(1);
  });

  it("prefers the record in MEMORY when storage holds an older one", async () => {
    // Both are written on every change, so when they disagree memory saw the
    // newer write. Preferring storage handed back exactly the record the newer
    // write was trying to replace — a replayable session where a blocked one
    // was meant to be.
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_1", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    expect(useBillingStore.getState().pendingPurchase?.depositId).toBe("dep_1");

    // Storage now refuses writes; the record already in it is the stale one.
    vi.stubGlobal("window", {
      localStorage: {
        getItem: (k: string) => store.get(k) ?? null,
        setItem: () => {
          throw new Error("quota exceeded");
        },
        removeItem: (k: string) => void store.delete(k),
      },
    });

    // Abandoning it must STICK even though the removal cannot be persisted: the
    // stale copy is still sitting in storage.
    abandonCurrent(ORG_A);
    expect(useBillingStore.getState().pendingPurchase).toBeNull();

    // A different amount is now refused for want of reload protection — NOT as
    // "a purchase is already open", which is what resurrecting the stale record
    // would have produced.
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "50", "USD"),
    ).rejects.toBeInstanceOf(PurchaseProtectionUnavailable);
    expect(createDeposit).toHaveBeenCalledTimes(1);
  });

  it("does not let a TOMBSTONE hide a session another tab wrote", async () => {
    // A bare "this org is cleared" flag outranked storage forever, so after
    // this tab abandoned a session a NEWER one persisted by another tab was
    // invisible here — and a second payable checkout could be created for it.
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_1", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    await abandonCurrent(ORG_A);
    expect(useBillingStore.getState().pendingPurchase).toBeNull();

    // Another tab writes its own session for the same organization.
    store.set(
      "tokamak-billing-pending:1",
      JSON.stringify({
        intent: "1|50|USD",
        opKey: "op-from-other-tab",
        depositId: "dep_other",
        amount: "50",
        currency: "USD",
        startedAt: "2026-08-29T10:00:00Z",
      }),
    );

    // This tab must SEE it — a different record is not the one it removed.
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(PurchaseAlreadyOpen);
    expect(createDeposit).toHaveBeenCalledTimes(1);
  });

  it("serialises the purchase transition through the browser's lock", async () => {
    // The single-store tests would pass just as happily if `withPurchaseLock`
    // were a no-op, so this one asserts the lock is actually taken and that the
    // whole decide-persist-POST sequence runs inside it.
    const held: string[] = [];
    let releaseFirst: () => void = () => {};
    vi.stubGlobal("navigator", {
      locks: {
        request: async (name: string, fn: () => Promise<unknown>) => {
          held.push(name);
          return fn();
        },
      },
    });
    try {
      createDeposit.mockImplementation(
        () =>
          new Promise((r) => {
            releaseFirst = () =>
              r({ deposit_id: "dep_1", checkout_url: "https://c" });
          }),
      );
      useBillingStore.setState({ orgId: ORG_A });
      const first = useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
      releaseFirst();
      await first;
      expect(held).toEqual(["tokamak-billing-purchase"]);

      // Abandoning takes the same lock.
      await abandonCurrent(ORG_A);
      expect(held).toEqual([
        "tokamak-billing-purchase",
        "tokamak-billing-purchase",
      ]);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("prefers ANOTHER TAB'S record over this tab's stale memory", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_1", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");

    // Another tab replaces the shared record with a session of its own.
    store.set(
      "tokamak-billing-pending:1",
      JSON.stringify({
        intent: "1|50|USD",
        opKey: "op-from-other-tab",
        depositId: "dep_other",
        amount: "50",
        currency: "USD",
        startedAt: "2026-08-29T10:00:00Z",
      }),
    );

    // Preferring memory blindly let this tab ignore that session entirely and
    // open a second payable one.
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(PurchaseAlreadyOpen);
    expect(createDeposit).toHaveBeenCalledTimes(1);
  });

  it("does not let a STALE block id delete a newer one", async () => {
    // Another tab acknowledged `dep_1` and recorded `dep_2`. Acknowledging the
    // id this tab still remembers must not delete the entry protecting `dep_2`.
    store.set("tokamak-billing-unverified", JSON.stringify({ depositId: "dep_2" }));
    await useBillingStore.getState().acknowledgeUnverifiedPurchase("dep_1");
    expect(store.get("tokamak-billing-unverified")).toBe(
      JSON.stringify({ depositId: "dep_2" }),
    );

    useBillingStore.setState({ orgId: ORG_A });
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(UnverifiedPurchaseScope);

    await useBillingStore.getState().acknowledgeUnverifiedPurchase("dep_2");
    expect(store.get("tokamak-billing-unverified")).toBeUndefined();
  });

  it("does not let a terminal read ERASE another tab's newer session", async () => {
    // Wiping the shared record on the strength of tab-local state let a stale
    // tab settling `dep_1` erase an OPEN `dep_2` another tab had written — and
    // the next submission would then be a third payable session.
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_1", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");

    const otherTab = JSON.stringify({
      intent: "1|50|USD",
      opKey: "op-from-other-tab",
      depositId: "dep_other",
      amount: "50",
      currency: "USD",
      startedAt: "2026-08-29T10:00:00Z",
    });
    store.set("tokamak-billing-pending:1", otherTab);

    getDeposit.mockResolvedValue({ deposit_id: "dep_1", status: "credited" });
    await useBillingStore.getState().loadDeposit(ORG_A, "dep_1");

    expect(store.get("tokamak-billing-pending:1")).toBe(otherTab);
  });

  it("abandons only the record the customer was SHOWN", async () => {
    // Clearing both copies when memory and storage disagreed discarded a
    // purchase nobody had looked at, and the next submission was then a third
    // payable session.
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_mine", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");

    // Another tab overwrites the shared slot with a session of its own, so the
    // two copies now name different purchases.
    store.set(
      "tokamak-billing-pending:1",
      JSON.stringify({
        intent: "1|50|USD",
        opKey: "op-from-other-tab",
        depositId: "dep_other",
        amount: "50",
        currency: "USD",
        startedAt: "2026-08-29T10:00:00Z",
      }),
    );
    // The SCREEN still shows this tab's own purchase — state is a snapshot, and
    // another tab writing storage does not re-render it.
    expect(useBillingStore.getState().pendingPurchase?.depositId).toBe("dep_mine");

    // So abandoning removes THAT one, named explicitly, and leaves the record
    // another tab wrote — which nobody here has looked at — intact. Re-deriving
    // the target at lock time cleared the unseen one instead.
    await abandonCurrent(ORG_A);
    expect(store.get("tokamak-billing-pending:1")).toContain("op-from-other-tab");
    expect(useBillingStore.getState().pendingPurchase?.depositId).toBe("dep_other");
  });

  it("settles the session UNDER THE LOCK, keyed to the record it closes", async () => {
    // Read-then-clear as two steps let another tab replace the record in
    // between, so a stale tab settling `dep_1` erased the guard for an open
    // `dep_2` — and the next submission was a third payable session.
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_1", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");

    const otherTab = JSON.stringify({
      intent: "1|50|USD",
      opKey: "op-from-other-tab",
      depositId: "dep_other",
      amount: "50",
      currency: "USD",
      startedAt: "2026-08-29T10:00:00Z",
    });
    store.set("tokamak-billing-pending:1", otherTab);

    getDeposit.mockResolvedValue({ deposit_id: "dep_1", status: "credited" });
    await useBillingStore.getState().loadDeposit(ORG_A, "dep_1");
    await flush();

    expect(store.get("tokamak-billing-pending:1")).toBe(otherTab);
  });

  it("takes the LOCK before settling, so an interleaved write is seen", async () => {
    // The terminal path used to run inside a state reducer, where read and
    // clear were two unsynchronised steps. Asserting the lock is taken is what
    // stops that regression: the previous shape passed every other assertion.
    const taken: string[] = [];
    let release: () => void = () => {};
    const gate = new Promise<void>((r) => (release = r));
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_1", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");

    vi.stubGlobal("navigator", {
      locks: {
        request: async (name: string, fn: () => Promise<unknown>) => {
          taken.push(name);
          await gate;
          return fn();
        },
      },
    });
    try {
      getDeposit.mockResolvedValue({ deposit_id: "dep_1", status: "credited" });
      const settling = useBillingStore.getState().loadDeposit(ORG_A, "dep_1");
      await flush();
      expect(taken).toEqual(["tokamak-billing-purchase"]);

      // Another tab writes its own session while the settle waits for the lock.
      const otherTab = JSON.stringify({
        intent: "1|50|USD",
        opKey: "op-from-other-tab",
        depositId: "dep_other",
        amount: "50",
        currency: "USD",
        startedAt: "2026-08-29T10:00:00Z",
      });
      store.set("tokamak-billing-pending:1", otherTab);

      release();
      await settling;
      await flush();
      expect(store.get("tokamak-billing-pending:1")).toBe(otherTab);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("KEEPS the block when its record could not be removed", async () => {
    // Releasing the block over a record still sitting in storage would hand
    // back a replayable key for a purchase nobody can attribute.
    let resolve: (v: unknown) => void = () => {};
    createDeposit.mockReturnValue(new Promise((r) => (resolve = r)));
    useBillingStore.setState({ orgId: ORG_A });
    const attempt = useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    actAs(ORG_A, true);
    resolve({ deposit_id: "dep_1", checkout_url: "https://c" });
    await expect(attempt).rejects.toBeInstanceOf(UnverifiedPurchaseScope);
    actAs(ORG_A);

    // Storage now refuses removals, so the record cannot go.
    vi.stubGlobal("window", {
      localStorage: {
        getItem: (k: string) => store.get(k) ?? null,
        setItem: (k: string, v: string) => void store.set(k, v),
        removeItem: () => {
          throw new Error("read only");
        },
      },
    });

    await useBillingStore.getState().acknowledgeUnverifiedPurchase("dep_1");
    expect(store.get("tokamak-billing-unverified")).toBeTruthy();
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(UnverifiedPurchaseScope);
  });

  it("rechecks the acting organization INSIDE the lock", async () => {
    // The check before acquiring the lock can be arbitrarily stale — another
    // tab may hold it while the organization switches underneath — and the POST
    // would then fund the organization the server had moved to.
    let release: () => void = () => {};
    const gate = new Promise<void>((r) => (release = r));
    vi.stubGlobal("navigator", {
      locks: {
        request: async (_name: string, fn: () => Promise<unknown>) => {
          await gate;
          return fn();
        },
      },
    });
    try {
      useBillingStore.setState({ orgId: ORG_A });
      const pending = useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
      // …the switch happens while the lock is still being waited on.
      actAs(ORG_A, true);
      release();
      await expect(pending).rejects.toThrow(/active organization changed/);
      expect(createDeposit).not.toHaveBeenCalled();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("releases the block from ANY organization, clearing its own record", async () => {
    // The reload after the switch usually lands somewhere else. Clearing only
    // the active slot left the originating one with a blocked record, no
    // control to release it, and every purchase refused.
    let resolve: (v: unknown) => void = () => {};
    createDeposit.mockReturnValue(new Promise((r) => (resolve = r)));
    useBillingStore.setState({ orgId: ORG_A });
    const attempt = useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    actAs(ORG_A, true);
    resolve({ deposit_id: "dep_1", checkout_url: "https://c" });
    await expect(attempt).rejects.toBeInstanceOf(UnverifiedPurchaseScope);
    expect(store.get("tokamak-billing-pending:1")).toBeTruthy();

    // The reload lands in the OTHER organization.
    useBillingStore.getState().reset();
    actAs(ORG_B);
    useBillingStore.setState({ orgId: ORG_B });
    expect(useBillingStore.getState().unverifiedPurchase?.depositId).toBe("dep_1");

    await useBillingStore.getState().acknowledgeUnverifiedPurchase("dep_1");
    expect(store.get("tokamak-billing-unverified")).toBeUndefined();
    // …and org A's blocked record went with it.
    expect(store.get("tokamak-billing-pending:1")).toBeUndefined();

    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_2", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_B, "25", "USD");
  });

  it("does NOT hold a key the backend DEFINITIVELY refused", async () => {
    // A 422 proves nothing was created. Holding the key told the customer their
    // purchase "may exist" and blocked them from correcting the amount.
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockRejectedValueOnce(
      Object.assign(new Error("amount below the minimum"), { status: 422 }),
    );
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "5", "USD"),
    ).rejects.toThrow();
    expect(useBillingStore.getState().pendingPurchase).toBeNull();

    // …and a different amount is accepted rather than refused as "already open".
    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_1", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    expect(createDeposit).toHaveBeenCalledTimes(2);
  });

  it("KEEPS the key when the failure proves nothing", async () => {
    for (const status of [500, 502, 503, 429, 409, undefined]) {
      useBillingStore.getState().reset();
      actAs(ORG_A);
      useBillingStore.setState({ orgId: ORG_A });
      createDeposit.mockRejectedValueOnce(
        Object.assign(new Error("no answer"), status ? { status } : {}),
      );
      await expect(
        useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
      ).rejects.toThrow();
      expect(useBillingStore.getState().pendingPurchase?.intent).toBeTruthy();
      expect(useBillingStore.getState().pendingPurchase?.depositId).toBeUndefined();
    }
  });

  it("does NOT issue a purchase while the tenant is being switched", async () => {
    // `switchOrganization` calls set-active and only THEN reloads the page. In
    // that window the server is already acting as the new organization while
    // every in-memory store still names the old one — so a purchase issued
    // here would fund the wrong wallet.
    actAs(ORG_A, true);
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toThrow(/active organization changed/);
    expect(createDeposit).not.toHaveBeenCalled();
  });

  it("does not read a balance for an organization the gateway has left", async () => {
    actAs(ORG_B);
    await useBillingStore.getState().fetchCredits(ORG_A);
    expect(getCredits).not.toHaveBeenCalled();
  });

  it("does not strand the screen on a spinner when a switch is abandoned", async () => {
    // A read discarded because a switch had begun used to leave `isLoading`
    // set. If the switch then FAILED, nothing re-triggered the effects and
    // nothing was in flight to finish: a spinner forever.
    let resolve: (v: BillingCredits) => void = () => {};
    getCredits.mockReturnValue(new Promise<BillingCredits>((r) => (resolve = r)));

    const pending = useBillingStore.getState().fetchCredits(ORG_A);
    expect(useBillingStore.getState().isLoading).toBe(true);

    actAs(ORG_A, true); // a switch starts…
    resolve(credits());
    expect(await pending).toBe(false);
    expect(useBillingStore.getState().isLoading).toBe(false);

    actAs(ORG_A, false); // …and fails, leaving us where we were
    getCredits.mockResolvedValueOnce(credits({ available: "7" }));
    expect(await useBillingStore.getState().fetchCredits(ORG_A, true)).toBe(true);
    expect(useBillingStore.getState().credits?.available).toBe("7");
  });

  it("records the purchase under ITS OWN organization when the tab moved on", async () => {
    // The billing slice moved to another org while the POST was in flight, but
    // the GATEWAY is still acting as ORG_A — so the purchase's owner is known.
    // The record must not be filed under whichever org the slice happens to
    // hold, and must not be dropped: it is the only pointer this browser has.
    let resolve: (v: unknown) => void = () => {};
    createDeposit.mockReturnValue(new Promise((r) => (resolve = r)));
    useBillingStore.setState({ orgId: ORG_A });

    const pending = useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    useBillingStore.setState({ orgId: ORG_B, rememberedDepositIds: [] });
    resolve({ deposit_id: "dep_1", checkout_url: "https://c" });
    await pending;

    expect(store.get("tokamak-billing-deposits:1")).toBe(JSON.stringify(["dep_1"]));
    expect(store.get("tokamak-billing-deposits:2")).toBeUndefined();
    expect(useBillingStore.getState().rememberedDepositIds).toEqual([]);
  });

  it("refuses to guess the owner when a SWITCH overtook the purchase", async () => {
    // The gateway can process `set-active` before the deposit POST, so the
    // purchase may belong to the organization the server moved to. Filing it
    // under either one would be a guess about whose money this is, and opening
    // its checkout would take payment for a tenant nobody chose.
    let resolve: (v: unknown) => void = () => {};
    createDeposit.mockReturnValue(new Promise((r) => (resolve = r)));
    useBillingStore.setState({ orgId: ORG_A });

    const pending = useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    actAs(ORG_A, true); // switch begins
    resolve({ deposit_id: "dep_1", checkout_url: "https://c" });

    await expect(pending).rejects.toThrow(/dep_1/);
    await expect(pending).rejects.toBeInstanceOf(UnverifiedPurchaseScope);
    expect(store.get("tokamak-billing-deposits:1")).toBeUndefined();
    expect(store.get("tokamak-billing-deposits:2")).toBeUndefined();
    expect(useBillingStore.getState().isDepositing).toBe(false);
  });

  it("single-flights concurrent submissions onto one request", async () => {
    // A double click, two mounted forms, a StrictMode double-invoke: one
    // purchase, not two.
    let resolve: (v: unknown) => void = () => {};
    createDeposit.mockReturnValue(new Promise((r) => (resolve = r)));

    const a = useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    const b = useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    resolve({ deposit_id: "dep_1", checkout_url: "https://c" });

    expect(await a).toBe(await b);
    expect(createDeposit).toHaveBeenCalledTimes(1);
  });

  it("remembers the purchase so it can be read back on return", async () => {
    createDeposit.mockResolvedValue({ deposit_id: "dep_1", checkout_url: "https://c" });
    useBillingStore.setState({ orgId: ORG_A });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");

    expect(useBillingStore.getState().rememberedDepositIds).toEqual(["dep_1"]);
    expect(store.get("tokamak-billing-deposits:1")).toBe(JSON.stringify(["dep_1"]));
  });

  it("does NOT record a deposit row before the customer has paid", async () => {
    // What `createDeposit` answers is the checkout session, not a purchase.
    createDeposit.mockResolvedValue({ deposit_id: "dep_1", checkout_url: "https://c" });
    useBillingStore.setState({ orgId: ORG_A });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    expect(useBillingStore.getState().deposits).toEqual({});
  });

  it("keeps the refusal and rethrows so the caller does not redirect", async () => {
    const refusal = Object.assign(new Error("frozen"), {
      status: 403,
      code: "billing_frozen",
    });
    createDeposit.mockRejectedValue(refusal);
    useBillingStore.setState({ orgId: ORG_A });

    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBe(refusal);
    expect(useBillingStore.getState().depositError).toBe(refusal);
    expect(useBillingStore.getState().isDepositing).toBe(false);
  });
});

// ── The acting-organization assertion (D2 / stack note 10) ──────────────────

describe("the gateway's tenant assertion", () => {
  it("does NOT raise UnverifiedPurchaseScope when the answer names this org", async () => {
    // THIS IS THE GAP CLOSING. The block exists because nothing could confirm a
    // purchase's tenant after the fact: a switch beginning while the POST was in
    // flight meant the deposit might belong to the organization the server had
    // moved to, so it was filed nowhere and the customer was told to call
    // support. When the RESPONSE asserts the tenant, there is nothing left to be
    // unsure about — `actingAs` is only this client's belief about a value it
    // does not own, and the header is the gateway's own word about the request
    // it actually served.
    attributed = true;
    let resolve: (v: unknown) => void = () => {};
    createDeposit.mockReturnValue(new Promise((r) => (resolve = r)));
    useBillingStore.setState({ orgId: ORG_A });

    const attempt = useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    actAs(ORG_A, true); // a switch begins while the POST is in flight
    resolve({ deposit_id: "dep_1", checkout_url: "https://c" });

    await expect(attempt).resolves.toMatchObject({ deposit_id: "dep_1" });
    expect(useBillingStore.getState().unverifiedPurchase).toBeNull();
    expect(store.get("tokamak-billing-unverified")).toBeUndefined();
    // …and it is filed under the organization the gateway named.
    expect(store.get("tokamak-billing-deposits:1")).toBe(JSON.stringify(["dep_1"]));
  });

  it("still blocks when the gateway said NOTHING about the tenant", async () => {
    // FAIL-SOFT ON ABSENCE, and that means the old narrowing has to stay: an
    // older gateway sends no header, so the switch-in-flight case is exactly as
    // uncertain as it was before D2 and gets exactly the same block.
    attributed = false;
    let resolve: (v: unknown) => void = () => {};
    createDeposit.mockReturnValue(new Promise((r) => (resolve = r)));
    useBillingStore.setState({ orgId: ORG_A });

    const attempt = useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    actAs(ORG_A, true);
    resolve({ deposit_id: "dep_1", checkout_url: "https://c" });

    await expect(attempt).rejects.toBeInstanceOf(UnverifiedPurchaseScope);
    expect(store.get("tokamak-billing-unverified")).toBeTruthy();
  });

  it("blocks the browser when the gateway names ANOTHER organization", async () => {
    // The purchase exists, for an organization the customer did not choose. It
    // is the same predicament as the switch above and worse only in that it is
    // now certain — so it takes the same browser-wide block, carrying the id off
    // the response body so support has something to work from.
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockRejectedValueOnce(
      new BillingScopeMismatchError(ORG_A, ORG_B, 201, true, {
        deposit_id: "dep_stray",
      }),
    );

    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(UnverifiedPurchaseScope);
    expect(useBillingStore.getState().unverifiedPurchase?.depositId).toBe(
      "dep_stray",
    );
    // The stray purchase is NOT filed under this organization: it is not this
    // organization's.
    expect(store.get("tokamak-billing-deposits:1")).toBeUndefined();
  });

  it("BLOCKS an indeterminate mismatch even with no id to name", async () => {
    // A 2xx whose body was truncated is the expensive case: a purchase was
    // created for a tenant nobody here can name AND its id was withheld. Filing
    // no block because there was no id to put in the message would leave that
    // purchase with nobody chasing it and this browser free to buy again.
    //
    // The block is filed WITHOUT an id, which reads poorly and is still the
    // right trade.
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockRejectedValueOnce(
      new BillingScopeMismatchError(ORG_A, ORG_B, 201, false, null),
    );

    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(UnverifiedPurchaseScope);
    expect(useBillingStore.getState().unverifiedPurchase?.depositId).toBe("");
    // …and the block is real: the next purchase is refused until it is
    // acknowledged.
    createDeposit.mockClear();
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(UnverifiedPurchaseScope);
    expect(createDeposit).not.toHaveBeenCalled();
  });

  it("blocks on a 5xx mismatch too — nothing about it is settled", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockRejectedValueOnce(
      new BillingScopeMismatchError(ORG_A, ORG_B, 503, true, {}),
    );
    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(UnverifiedPurchaseScope);
    expect(useBillingStore.getState().unverifiedPurchase).not.toBeNull();
  });

  it("does NOT block when the status proves nothing was created", async () => {
    // A 422 is the backend declining outright — under whichever tenant it ran
    // as — so there is no purchase anywhere to attribute and no reason to wedge
    // the browser over one. The mismatch is reported on its own, the pending
    // record is cleared like any other definitive refusal, and a corrected
    // amount can be tried immediately.
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockRejectedValueOnce(
      new BillingScopeMismatchError(ORG_A, ORG_B, 422, true, {
        error: "amount_out_of_range",
      }),
    );

    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(BillingScopeMismatchError);
    expect(useBillingStore.getState().unverifiedPurchase).toBeNull();
    expect(useBillingStore.getState().pendingPurchase).toBeNull();

    // …and a different amount is accepted rather than refused as already open.
    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_2", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "50", "USD");
    expect(createDeposit).toHaveBeenCalledTimes(2);
  });

  it("does not block a definitive refusal even when its body NAMES a deposit", async () => {
    // THE STATUS DECIDES, NEVER THE ID. A refusal body that references a
    // deposit id is a reference, not a creation — a 422 declined the request
    // under whichever tenant processed it, so nothing exists to attribute, and
    // blocking on the id's presence would wedge the whole browser over a
    // purchase that provably was not made.
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockRejectedValueOnce(
      new BillingScopeMismatchError(ORG_A, ORG_B, 422, true, {
        deposit_id: "dep_referenced",
        error: "duplicate_operation_key",
      }),
    );

    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(BillingScopeMismatchError);
    expect(useBillingStore.getState().unverifiedPurchase).toBeNull();
  });

  it("treats an UNREADABLE assertion exactly like a mismatch", async () => {
    // A header that is present and malformed means the channel that names the
    // tenant is broken, which is not evidence that the answer is ours.
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockRejectedValueOnce(
      new BillingScopeUnreadableError(ORG_A, "org_00ff", 201, true, {
        deposit_id: "dep_stray",
      }),
    );

    await expect(
      useBillingStore.getState().startDeposit(ORG_A, "25", "USD"),
    ).rejects.toBeInstanceOf(UnverifiedPurchaseScope);
    expect(useBillingStore.getState().unverifiedPurchase?.depositId).toBe(
      "dep_stray",
    );
  });
});

// ── The account's purchase history (D2 / stack notes 4 and 9) ───────────────

function depositRow(over: Partial<BillingDeposit> = {}): BillingDeposit {
  return {
    deposit_id: "dep_1",
    status: "credited",
    created_at: "2026-08-29T10:00:00Z",
    ...over,
  } as BillingDeposit;
}

describe("loadDeposits", () => {
  it("takes the ACCOUNT'S list as the history, not this browser's record", async () => {
    // The whole point of the endpoint: a purchase made on a phone, by a
    // colleague, or before a cache clear is in the list and was never in the
    // local record.
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_local");
    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_9" }), depositRow({ deposit_id: "dep_8" })],
      page_size: 25,
    });

    await useBillingStore.getState().loadDeposits(ORG_A);

    const state = useBillingStore.getState();
    expect(state.depositOrder).toEqual(["dep_9", "dep_8"]);
    expect(state.depositsListError).toBeNull();
    expect(state.depositsLoaded).toBe(true);
    // The single-deposit read is not used to build the history any more.
    expect(getDeposit).not.toHaveBeenCalled();
  });

  it("keeps the SERVICE'S order, newest first, and does not re-sort it", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    listDeposits.mockResolvedValueOnce({
      deposits: ["dep_c", "dep_a", "dep_b"].map((id) => depositRow({ deposit_id: id })),
      page_size: 25,
    });
    await useBillingStore.getState().loadDeposits(ORG_A);
    expect(useBillingStore.getState().depositOrder).toEqual([
      "dep_c",
      "dep_a",
      "dep_b",
    ]);
  });

  it("does not re-list on every call, but a FORCED read does", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    listDeposits.mockResolvedValue({ deposits: [], page_size: 25 });

    await useBillingStore.getState().loadDeposits(ORG_A);
    await useBillingStore.getState().loadDeposits(ORG_A);
    expect(listDeposits).toHaveBeenCalledTimes(1);

    await useBillingStore.getState().loadDeposits(ORG_A, { force: true });
    expect(listDeposits).toHaveBeenCalledTimes(2);
  });

  it("JOINS an ordinary call onto the list read in flight", async () => {
    // `depositsListed` is still false while the first read is outstanding, so
    // the already-loaded check cannot catch an effect replay — and two reads
    // that both issue let the token discard whichever answered first. A
    // successful list replaced by a transient failure drops the screen to the
    // local-record fallback while a perfectly good answer sits unread.
    useBillingStore.setState({ orgId: ORG_A });
    let resolve: (v: unknown) => void = () => {};
    listDeposits.mockReturnValue(new Promise((r) => (resolve = r)));

    const first = useBillingStore.getState().loadDeposits(ORG_A);
    const second = useBillingStore.getState().loadDeposits(ORG_A);
    expect(listDeposits).toHaveBeenCalledTimes(1);

    resolve({ deposits: [depositRow({ deposit_id: "dep_1" })], page_size: 25 });
    await first;
    await second;
    expect(useBillingStore.getState().depositOrder).toEqual(["dep_1"]);
  });

  it("lets a FORCED list read bypass one that hung", async () => {
    // The same reasoning as loadDeposit's force: an explicit retry that joins a
    // dead promise does nothing, forever.
    useBillingStore.setState({ orgId: ORG_A });
    listDeposits.mockReturnValueOnce(new Promise(() => {}));
    void useBillingStore.getState().loadDeposits(ORG_A);
    expect(listDeposits).toHaveBeenCalledTimes(1);

    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_1" })],
      page_size: 25,
    });
    await useBillingStore.getState().loadDeposits(ORG_A, { force: true });
    expect(listDeposits).toHaveBeenCalledTimes(2);
    expect(useBillingStore.getState().depositOrder).toEqual(["dep_1"]);
  });

  it("retries a FAILED list without needing force", async () => {
    // A slice whose last list read failed is not "already loaded" — the retry
    // button has to be able to try again.
    useBillingStore.setState({ orgId: ORG_A });
    listDeposits.mockRejectedValueOnce(
      Object.assign(new Error("down"), { status: 503 }),
    );
    await useBillingStore.getState().loadDeposits(ORG_A);
    expect(useBillingStore.getState().depositsListError).toBeTruthy();

    listDeposits.mockResolvedValueOnce({ deposits: [], page_size: 25 });
    await useBillingStore.getState().loadDeposits(ORG_A);
    expect(listDeposits).toHaveBeenCalledTimes(2);
    expect(useBillingStore.getState().depositsListError).toBeNull();
  });

  it("falls back to the local record when the list CANNOT be read", async () => {
    // A 503 on the list must not render as "no purchases" — that is the exact
    // claim this endpoint was added to stop this screen from making. What this
    // browser wrote down is still true and still readable.
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_local");
    listDeposits.mockRejectedValueOnce(
      Object.assign(new Error("down"), { status: 503 }),
    );
    getDeposit.mockResolvedValue({ deposit_id: "dep_local", status: "credited" });

    await useBillingStore.getState().loadDeposits(ORG_A);

    const state = useBillingStore.getState();
    expect(state.depositsListError).toBeTruthy();
    // The order stays EMPTY: the account's list is not what is on screen, and
    // pretending the local ids came from it is the blending this refuses.
    expect(state.depositOrder).toEqual([]);
    expect(state.deposits["dep_local"]?.status).toBe("credited");
    expect(getDeposit).toHaveBeenCalledWith("dep_local");
  });

  it("keeps the list error WHOLE so the screen can name the refusal", async () => {
    const refusal = Object.assign(new Error("frozen"), {
      status: 403,
      code: "billing_frozen",
      billing: { code: "billing_frozen", retryable: false },
    });
    useBillingStore.setState({ orgId: ORG_A });
    listDeposits.mockRejectedValueOnce(refusal);
    await useBillingStore.getState().loadDeposits(ORG_A);
    expect(useBillingStore.getState().depositsListError).toBe(refusal);
  });

  it("does not let an older list answer overwrite a NEWER single read", async () => {
    // The checkout landing reads the same deposit by id at the same moment. A
    // page issued first can answer last with the older state, and a stale
    // `pending` replacing a fresh `charged_back` is the direction that reassures
    // wrongly.
    useBillingStore.setState({ orgId: ORG_A });
    let resolveList: (v: unknown) => void = () => {};
    listDeposits.mockReturnValueOnce(new Promise((r) => (resolveList = r)));
    const listing = useBillingStore.getState().loadDeposits(ORG_A);

    getDeposit.mockResolvedValueOnce({
      deposit_id: "dep_1",
      status: "charged_back",
      updated_at: "2026-08-29T11:00:00Z",
    });
    await useBillingStore.getState().loadDeposit(ORG_A, "dep_1");
    expect(useBillingStore.getState().deposits["dep_1"]?.status).toBe("charged_back");

    resolveList({
      deposits: [
        depositRow({
          deposit_id: "dep_1",
          status: "pending",
          updated_at: "2026-08-29T10:00:00Z",
        }),
      ],
      page_size: 25,
    });
    await listing;

    expect(useBillingStore.getState().deposits["dep_1"]?.status).toBe("charged_back");
    // The ORDER still names it: the row is the account's, only the snapshot is
    // this client's newer one.
    expect(useBillingStore.getState().depositOrder).toEqual(["dep_1"]);
  });

  it("clears the unreadable mark for ids the list answered for", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_1");
    getDeposit.mockRejectedValueOnce(Object.assign(new Error("down"), { status: 503 }));
    await useBillingStore.getState().loadRememberedDeposits(ORG_A);
    expect(useBillingStore.getState().unreadableDepositIds).toEqual(["dep_1"]);

    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_1" })],
      page_size: 25,
    });
    await useBillingStore.getState().loadDeposits(ORG_A);
    expect(useBillingStore.getState().unreadableDepositIds).toEqual([]);
  });

  it("closes an open session that the account's list shows as terminal", async () => {
    // The customer paid on another device. Nothing else here would ever re-read
    // that deposit, and the browser would go on guarding a session the provider
    // settled hours ago.
    useBillingStore.setState({ orgId: ORG_A });
    createDeposit.mockResolvedValueOnce({ deposit_id: "dep_1", checkout_url: "https://c" });
    await useBillingStore.getState().startDeposit(ORG_A, "25", "USD");
    expect(useBillingStore.getState().pendingPurchase?.depositId).toBe("dep_1");

    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_1", status: "credited" })],
      page_size: 25,
    });
    await useBillingStore.getState().loadDeposits(ORG_A);
    await flush();
    expect(useBillingStore.getState().pendingPurchase).toBeNull();
  });

  it("does not read a list for an organization the gateway has left", async () => {
    actAs(ORG_B);
    await useBillingStore.getState().loadDeposits(ORG_A);
    expect(listDeposits).not.toHaveBeenCalled();
  });

  it("drops a page that lands after the organization changed", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    let resolve: (v: unknown) => void = () => {};
    listDeposits.mockReturnValueOnce(new Promise((r) => (resolve = r)));
    const pending = useBillingStore.getState().loadDeposits(ORG_A);

    getCredits.mockResolvedValueOnce(credits());
    actAs(ORG_B);
    await useBillingStore.getState().fetchCredits(ORG_B);

    resolve({ deposits: [depositRow({ deposit_id: "dep_a" })], page_size: 25 });
    await pending;

    expect(useBillingStore.getState().depositOrder).toEqual([]);
    expect(useBillingStore.getState().deposits).toEqual({});
  });
});

describe("loadMoreDeposits", () => {
  it("appends the next keyset page and carries the cursor forward", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_9" })],
      page_size: 1,
      next: { before: "2026-08-29T10:00:00Z", before_id: "dep_9" },
    });
    await useBillingStore.getState().loadDeposits(ORG_A);
    expect(useBillingStore.getState().depositsCursor).toEqual({
      before: "2026-08-29T10:00:00Z",
      before_id: "dep_9",
    });

    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_8" })],
      page_size: 1,
    });
    await useBillingStore.getState().loadMoreDeposits(ORG_A);

    // BOTH halves of the cursor travel, together. Half a keyset silently means
    // "start again from the newest", which repeats rows.
    expect(listDeposits.mock.calls[1][0]).toMatchObject({
      before: "2026-08-29T10:00:00Z",
      beforeId: "dep_9",
    });
    expect(useBillingStore.getState().depositOrder).toEqual(["dep_9", "dep_8"]);
    // A short page is the END of the history — the service publishes `next`
    // only for a full one — so there is nothing more to offer.
    expect(useBillingStore.getState().depositsCursor).toBeNull();
  });

  it("asks for nothing when there is no cursor", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    listDeposits.mockResolvedValueOnce({ deposits: [], page_size: 25 });
    await useBillingStore.getState().loadDeposits(ORG_A);

    await useBillingStore.getState().loadMoreDeposits(ORG_A);
    expect(listDeposits).toHaveBeenCalledTimes(1);
  });

  it("KEEPS the pages already loaded when a further one fails", async () => {
    // They were read successfully and are still true; only the attempt to reach
    // further back failed. The cursor survives so it can be pressed again.
    //
    // AND THE FAILURE IS NOT RECORDED AS A LIST FAILURE. That distinction is
    // load-bearing rather than tidy: the screen falls back to this browser's
    // local record when the account's list could not be read, so folding the two
    // together would throw away the pages the customer is looking at and replace
    // the account's history with whatever this browser remembered.
    useBillingStore.setState({ orgId: ORG_A });
    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_9" })],
      page_size: 1,
      next: { before: "2026-08-29T10:00:00Z", before_id: "dep_9" },
    });
    await useBillingStore.getState().loadDeposits(ORG_A);

    listDeposits.mockRejectedValueOnce(
      Object.assign(new Error("down"), { status: 503 }),
    );
    await useBillingStore.getState().loadMoreDeposits(ORG_A);

    const state = useBillingStore.getState();
    expect(state.depositOrder).toEqual(["dep_9"]);
    expect(state.depositsCursor).not.toBeNull();
    expect(state.depositsPaging).toBe(false);
    expect(state.depositsPagingError).toBeTruthy();
    expect(state.depositsListError).toBeNull();
  });

  it("clears the page failure once a page succeeds", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_9" })],
      page_size: 1,
      next: { before: "2026-08-29T10:00:00Z", before_id: "dep_9" },
    });
    await useBillingStore.getState().loadDeposits(ORG_A);

    listDeposits.mockRejectedValueOnce(new Error("down"));
    await useBillingStore.getState().loadMoreDeposits(ORG_A);
    expect(useBillingStore.getState().depositsPagingError).toBeTruthy();

    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_8" })],
      page_size: 1,
    });
    await useBillingStore.getState().loadMoreDeposits(ORG_A);
    expect(useBillingStore.getState().depositsPagingError).toBeNull();
    expect(useBillingStore.getState().depositOrder).toEqual(["dep_9", "dep_8"]);
  });

  it("drops a page-two FAILURE whose cursor is no longer the one held", async () => {
    // The success path already checks cursor freshness; the failure path has to
    // as well, or an old page-two failure lands as "earlier purchases could not
    // be loaded" over a list that was just reloaded successfully — an error
    // about a page nobody asked for.
    useBillingStore.setState({ orgId: ORG_A });
    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_9" })],
      page_size: 1,
      next: { before: "2026-08-29T10:00:00Z", before_id: "dep_9" },
    });
    await useBillingStore.getState().loadDeposits(ORG_A);

    let rejectPage2: (e: unknown) => void = () => {};
    listDeposits.mockReturnValueOnce(
      new Promise((_, rej) => (rejectPage2 = rej)),
    );
    const paging = useBillingStore.getState().loadMoreDeposits(ORG_A);

    // A forced first-page reload replaces the whole list (and its cursor).
    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_7" })],
      page_size: 25,
    });
    await useBillingStore.getState().loadDeposits(ORG_A, { force: true });

    rejectPage2(Object.assign(new Error("down"), { status: 503 }));
    await paging;

    expect(useBillingStore.getState().depositsPagingError).toBeNull();
    expect(useBillingStore.getState().depositOrder).toEqual(["dep_7"]);
  });

  it("does not let a SUPERSEDED page release the flag a newer one holds", async () => {
    // The flag is not request-owned by nature, so ownership has to be imposed:
    // page 2 for cursor A is in flight, a forced reload installs cursor B and
    // clears the flag, a page 2 for B starts and sets it again — and then A
    // settles. "Clear the flag and go" would re-enable the control while B is
    // still running, inviting a duplicate request.
    useBillingStore.setState({ orgId: ORG_A });
    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_9" })],
      page_size: 1,
      next: { before: "2026-08-29T10:00:00Z", before_id: "dep_9" },
    });
    await useBillingStore.getState().loadDeposits(ORG_A);

    // Page 2 for cursor A hangs.
    let rejectA: (e: unknown) => void = () => {};
    listDeposits.mockReturnValueOnce(new Promise((_, rej) => (rejectA = rej)));
    const pageA = useBillingStore.getState().loadMoreDeposits(ORG_A);

    // A forced reload replaces the list and installs cursor B.
    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_8" })],
      page_size: 1,
      next: { before: "2026-08-29T09:00:00Z", before_id: "dep_8" },
    });
    await useBillingStore.getState().loadDeposits(ORG_A, { force: true });
    expect(useBillingStore.getState().depositsPaging).toBe(false);

    // Page 2 for cursor B starts and is still running…
    let resolveB: (v: unknown) => void = () => {};
    listDeposits.mockReturnValueOnce(new Promise((r) => (resolveB = r)));
    const pageB = useBillingStore.getState().loadMoreDeposits(ORG_A);
    expect(useBillingStore.getState().depositsPaging).toBe(true);

    // …when A finally fails. It must touch NOTHING: not the flag B holds, not
    // the error slot.
    rejectA(Object.assign(new Error("down"), { status: 503 }));
    await pageA;
    expect(useBillingStore.getState().depositsPaging).toBe(true);
    expect(useBillingStore.getState().depositsPagingError).toBeNull();

    resolveB({ deposits: [depositRow({ deposit_id: "dep_7" })], page_size: 1 });
    await pageB;
    expect(useBillingStore.getState().depositsPaging).toBe(false);
    expect(useBillingStore.getState().depositOrder).toEqual([
      "dep_8",
      "dep_7",
    ]);
  });

  it("drops a page whose cursor is no longer the one held", async () => {
    // A reload of the first page while page 2 was in flight replaces the whole
    // order; appending the old page 2 underneath the new page 1 would produce a
    // history that never existed.
    useBillingStore.setState({ orgId: ORG_A });
    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_9" })],
      page_size: 1,
      next: { before: "2026-08-29T10:00:00Z", before_id: "dep_9" },
    });
    await useBillingStore.getState().loadDeposits(ORG_A);

    let resolvePage2: (v: unknown) => void = () => {};
    listDeposits.mockReturnValueOnce(new Promise((r) => (resolvePage2 = r)));
    const paging = useBillingStore.getState().loadMoreDeposits(ORG_A);

    listDeposits.mockResolvedValueOnce({
      deposits: [depositRow({ deposit_id: "dep_7" })],
      page_size: 25,
    });
    await useBillingStore.getState().loadDeposits(ORG_A, { force: true });

    resolvePage2({ deposits: [depositRow({ deposit_id: "dep_8" })], page_size: 1 });
    await paging;

    expect(useBillingStore.getState().depositOrder).toEqual(["dep_7"]);
  });
});

describe("loadDeposit", () => {
  it("stores what it read", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    getDeposit.mockResolvedValue({ deposit_id: "dep_1", status: "credited" });
    await useBillingStore.getState().loadDeposit(ORG_A, "dep_1");
    expect(useBillingStore.getState().deposits["dep_1"]?.status).toBe("credited");
  });

  it("drops a remembered id the backend does not have", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_gone");
    getDeposit.mockRejectedValue(Object.assign(new Error("nope"), { status: 404 }));

    await useBillingStore.getState().loadDeposit(ORG_A, "dep_gone");
    expect(useBillingStore.getState().rememberedDepositIds).toEqual([]);
  });

  it("keeps a remembered id when the failure says nothing about existence", async () => {
    // A 403 or a 503 does not mean the purchase is gone, and forgetting it
    // would hide a real purchase from its owner permanently.
    for (const status of [403, 503, 500]) {
      useBillingStore.getState().reset();
      useBillingStore.setState({ orgId: ORG_A });
      useBillingStore.getState().rememberDeposit(ORG_A, "dep_1");
      getDeposit.mockRejectedValue(Object.assign(new Error("no"), { status }));

      await useBillingStore.getState().loadDeposit(ORG_A, "dep_1");
      expect(useBillingStore.getState().rememberedDepositIds).toEqual(["dep_1"]);
    }
  });
});

describe("adoptDeposit", () => {
  it("writes NOTHING when the id cannot be read under this organization", async () => {
    // The return URL is still in the address bar and the user switched tenant.
    // Filing the id first meant another organization's purchase landed in this
    // one's local record — permanently, since only a 404 removes an entry.
    actAs(ORG_B);
    useBillingStore.setState({ orgId: ORG_B });
    getDeposit.mockRejectedValue(Object.assign(new Error("nope"), { status: 403 }));

    const adopted = await useBillingStore.getState().adoptDeposit(ORG_B, "dep_of_org_a");

    expect(adopted).toBeNull();
    expect(useBillingStore.getState().rememberedDepositIds).toEqual([]);
    expect(useBillingStore.getState().unreadableDepositIds).toEqual([]);
    expect(store.get("tokamak-billing-deposits:2")).toBeUndefined();
  });

  it("files the purchase only once the scoped read confirms it", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    getDeposit.mockResolvedValue({ deposit_id: "dep_1", status: "credited" });

    const adopted = await useBillingStore.getState().adoptDeposit(ORG_A, "dep_1");

    // THE ROW IT READ, not a flag: the caller has to render the answer it was
    // given, never whatever a later sweep leaves in the map for the same id.
    expect(adopted?.status).toBe("credited");
    expect(useBillingStore.getState().rememberedDepositIds).toEqual(["dep_1"]);
    expect(useBillingStore.getState().deposits["dep_1"]?.status).toBe("credited");
    expect(store.get("tokamak-billing-deposits:1")).toBe(JSON.stringify(["dep_1"]));
  });

  it("does not file a purchase into an organization the user has left", async () => {
    let resolve: (v: unknown) => void = () => {};
    getDeposit.mockReturnValue(new Promise((r) => (resolve = r)));
    useBillingStore.setState({ orgId: ORG_A });

    const pending = useBillingStore.getState().adoptDeposit(ORG_A, "dep_1");
    getCredits.mockResolvedValueOnce(credits());
    actAs(ORG_B);
    await useBillingStore.getState().fetchCredits(ORG_B);

    resolve({ deposit_id: "dep_1", status: "credited" });
    expect(await pending).toBeNull();
    expect(store.get("tokamak-billing-deposits:1")).toBeUndefined();
  });
});

describe("loadRememberedDeposits", () => {
  it("single-flights concurrent reads of the SAME deposit", async () => {
    // The checkout landing and the history sweep ask for the same id at the
    // same moment. Two requests can answer out of order, and a stale `pending`
    // overwriting a fresh `charged_back` makes the screen describe a moment
    // that has passed — in the direction that reassures.
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_1");

    let resolve: (v: unknown) => void = () => {};
    getDeposit.mockReturnValue(new Promise((r) => (resolve = r)));

    const a = useBillingStore.getState().loadDeposit(ORG_A, "dep_1");
    const b = useBillingStore.getState().adoptDeposit(ORG_A, "dep_1");
    expect(getDeposit).toHaveBeenCalledTimes(1);

    resolve({ deposit_id: "dep_1", status: "charged_back" });
    await a;
    await b;
    expect(useBillingStore.getState().deposits["dep_1"]?.status).toBe("charged_back");
  });

  it("does not let a FORCED retry's older sibling overwrite it", async () => {
    // A retry deliberately bypasses the single-flight entry, so two reads of
    // the same deposit run at once. If the one it bypassed answers last, a
    // stale `pending` replaces a fresh `charged_back` — the direction that
    // reassures wrongly.
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_1");

    let resolveStale: (v: unknown) => void = () => {};
    let resolveRetry: (v: unknown) => void = () => {};
    getDeposit
      .mockReturnValueOnce(new Promise((r) => (resolveStale = r)))
      .mockReturnValueOnce(new Promise((r) => (resolveRetry = r)));

    const stale = useBillingStore.getState().loadDeposit(ORG_A, "dep_1");
    const retry = useBillingStore.getState().loadDeposit(ORG_A, "dep_1", true);
    expect(getDeposit).toHaveBeenCalledTimes(2);

    resolveRetry({ deposit_id: "dep_1", status: "charged_back" });
    await retry;
    expect(useBillingStore.getState().deposits["dep_1"]?.status).toBe("charged_back");

    resolveStale({ deposit_id: "dep_1", status: "pending" });
    await stale;
    expect(useBillingStore.getState().deposits["dep_1"]?.status).toBe("charged_back");
  });

  it("orders snapshots by the BACKEND'S timestamp, not by issue order", async () => {
    // Sequence numbers order issuance, not observation: a forced read issued
    // second can reach the backend first and return the older snapshot. Deciding
    // on sequence alone discarded a `charged_back` in favour of a `pending` the
    // backend had produced earlier.
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_1");

    let resolveFirst: (v: unknown) => void = () => {};
    let resolveSecond: (v: unknown) => void = () => {};
    getDeposit
      .mockReturnValueOnce(new Promise((r) => (resolveFirst = r)))
      .mockReturnValueOnce(new Promise((r) => (resolveSecond = r)));

    const first = useBillingStore.getState().loadDeposit(ORG_A, "dep_1");
    const second = useBillingStore.getState().loadDeposit(ORG_A, "dep_1", true);

    // The LATER-ISSUED read comes back with the EARLIER snapshot.
    resolveSecond({
      deposit_id: "dep_1",
      status: "pending",
      updated_at: "2026-08-29T10:00:00Z",
    });
    await second;

    resolveFirst({
      deposit_id: "dep_1",
      status: "charged_back",
      updated_at: "2026-08-29T11:00:00Z",
    });
    await first;

    expect(useBillingStore.getState().deposits["dep_1"]?.status).toBe("charged_back");
  });

  it("orders snapshots inside the SAME millisecond", async () => {
    // `Date.parse` truncates to whole milliseconds, so two RFC3339 instants in
    // the same millisecond compared equal and the decision fell back to request
    // order — the very fallback the timestamp comparison exists to avoid.
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_1");

    let resolveFirst: (v: unknown) => void = () => {};
    let resolveSecond: (v: unknown) => void = () => {};
    getDeposit
      .mockReturnValueOnce(new Promise((r) => (resolveFirst = r)))
      .mockReturnValueOnce(new Promise((r) => (resolveSecond = r)));

    const first = useBillingStore.getState().loadDeposit(ORG_A, "dep_1");
    const second = useBillingStore.getState().loadDeposit(ORG_A, "dep_1", true);

    resolveSecond({
      deposit_id: "dep_1",
      status: "pending",
      updated_at: "2026-08-29T10:00:00.123001000Z",
    });
    await second;

    resolveFirst({
      deposit_id: "dep_1",
      status: "charged_back",
      updated_at: "2026-08-29T10:00:00.123002000Z",
    });
    await first;

    expect(useBillingStore.getState().deposits["dep_1"]?.status).toBe("charged_back");
  });

  it("keeps a stale mark until THAT id reads successfully", async () => {
    // Wiping every mark at the start of a retry turned known-unreadable rows
    // green again for the duration of the request — the reassuring answer,
    // shown precisely while nobody could confirm it.
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_1");
    getDeposit.mockRejectedValueOnce(Object.assign(new Error("down"), { status: 503 }));
    await useBillingStore.getState().loadRememberedDeposits(ORG_A);
    expect(useBillingStore.getState().unreadableDepositIds).toEqual(["dep_1"]);

    let resolve: (v: unknown) => void = () => {};
    getDeposit.mockReturnValueOnce(new Promise((r) => (resolve = r)));
    const retry = useBillingStore
      .getState()
      .loadRememberedDeposits(ORG_A, { force: true });
    expect(useBillingStore.getState().unreadableDepositIds).toEqual(["dep_1"]);

    resolve({ deposit_id: "dep_1", status: "credited" });
    await retry;
    expect(useBillingStore.getState().unreadableDepositIds).toEqual([]);
  });

  it("lets only the newest batch settle even when the ID LIST IS UNCHANGED", async () => {
    // Identity of the array is not a batch identity: a mount/effect replay
    // starts two sweeps over the SAME array, and the older one then passes an
    // identity check and clears "loading" while the newer is still outstanding
    // — hiding the incomplete-list warning behind a table that looks finished.
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_1");
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_2");
    // The list is newest-first and IDENTICAL for both sweeps.
    const ids = useBillingStore.getState().rememberedDepositIds;
    expect(ids).toEqual(["dep_2", "dep_1"]);

    const resolvers: Record<string, (v: unknown) => void> = {};
    getDeposit.mockImplementation(
      (id: string) => new Promise((r) => (resolvers[id] = r)),
    );

    const firstBatch = useBillingStore.getState().loadRememberedDeposits(ORG_A);
    const secondBatch = useBillingStore.getState().loadRememberedDeposits(ORG_A);
    expect(useBillingStore.getState().rememberedDepositIds).toBe(ids);

    await flush();
    resolvers["dep_2"]({ deposit_id: "dep_2", status: "credited" });
    await firstBatch;
    await flush();
    // The OLDER sweep has finished its own work and must not claim the list is
    // complete: the newer one is still reading dep_1.
    expect(useBillingStore.getState().depositsLoaded).toBe(false);
    expect(useBillingStore.getState().depositsLoading).toBe(true);

    resolvers["dep_1"]({ deposit_id: "dep_1", status: "credited" });
    await secondBatch;
    expect(useBillingStore.getState().depositsLoaded).toBe(true);
    expect(useBillingStore.getState().depositsLoading).toBe(false);
  });

  it("reports loading until every read has settled", async () => {
    // The credits flag is not the deposits flag: once the balance lands, a
    // screen keyed on it says "no purchases" while the reads are outstanding.
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_1");
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_2");

    let resolveFirst: (v: unknown) => void = () => {};
    getDeposit
      .mockReturnValueOnce(new Promise((r) => (resolveFirst = r)))
      .mockResolvedValue({ deposit_id: "dep_1", status: "credited" });

    const pending = useBillingStore.getState().loadRememberedDeposits(ORG_A);
    expect(useBillingStore.getState().depositsLoading).toBe(true);
    expect(useBillingStore.getState().depositsLoaded).toBe(false);

    resolveFirst({ deposit_id: "dep_2", status: "credited" });
    await pending;

    expect(useBillingStore.getState().depositsLoading).toBe(false);
    expect(useBillingStore.getState().depositsLoaded).toBe(true);
  });

  it("does NOT report a complete history when reads failed", async () => {
    // A 503 on every id rendered an empty table announcing "no purchases
    // started" — a claim, and a false one.
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_1");
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_2");
    getDeposit.mockRejectedValue(Object.assign(new Error("down"), { status: 503 }));

    await useBillingStore.getState().loadRememberedDeposits(ORG_A);

    const state = useBillingStore.getState();
    expect(state.depositsLoading).toBe(false);
    expect(state.unreadableDepositIds.sort()).toEqual(["dep_1", "dep_2"]);
    expect(state.rememberedDepositIds.sort()).toEqual(["dep_1", "dep_2"]);
  });

  it("clears the unreadable mark once an id reads successfully", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_1");

    getDeposit.mockRejectedValueOnce(Object.assign(new Error("down"), { status: 503 }));
    await useBillingStore.getState().loadRememberedDeposits(ORG_A);
    expect(useBillingStore.getState().unreadableDepositIds).toEqual(["dep_1"]);

    getDeposit.mockResolvedValueOnce({ deposit_id: "dep_1", status: "credited" });
    await useBillingStore.getState().loadRememberedDeposits(ORG_A);
    expect(useBillingStore.getState().unreadableDepositIds).toEqual([]);
  });

  it("lets only the NEWEST batch settle the loading flags", async () => {
    // An older batch finishing after a newer one started would otherwise clear
    // "loading" while the newer reads are still outstanding, hiding the
    // incomplete-list warning.
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_1");

    let resolveFirst: (v: unknown) => void = () => {};
    getDeposit.mockReturnValueOnce(new Promise((r) => (resolveFirst = r)));
    const firstBatch = useBillingStore.getState().loadRememberedDeposits(ORG_A);

    // A new purchase arrives, so the id list — and therefore the batch — is new.
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_2");
    let resolveSecond: (v: unknown) => void = () => {};
    getDeposit
      .mockReturnValueOnce(new Promise((r) => (resolveSecond = r)))
      .mockResolvedValue({ deposit_id: "dep_1", status: "credited" });
    const secondBatch = useBillingStore.getState().loadRememberedDeposits(ORG_A);

    resolveFirst({ deposit_id: "dep_1", status: "credited" });
    await firstBatch;
    expect(useBillingStore.getState().depositsLoaded).toBe(false);
    expect(useBillingStore.getState().depositsLoading).toBe(true);

    resolveSecond({ deposit_id: "dep_2", status: "credited" });
    await secondBatch;
    expect(useBillingStore.getState().depositsLoaded).toBe(true);
    expect(useBillingStore.getState().depositsLoading).toBe(false);
  });

  it("abandons a batch whose organization is no longer active", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_1");
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_2");

    let resolveFirst: (v: unknown) => void = () => {};
    getDeposit.mockReturnValueOnce(new Promise((r) => (resolveFirst = r)));
    const pending = useBillingStore.getState().loadRememberedDeposits(ORG_A);

    getCredits.mockResolvedValueOnce(credits());
    actAs(ORG_B);
    await useBillingStore.getState().fetchCredits(ORG_B);

    resolveFirst({ deposit_id: "dep_1", status: "credited" });
    await pending;

    expect(useBillingStore.getState().deposits).toEqual({});
    expect(getDeposit).toHaveBeenCalledTimes(1);
  });

  it("settles immediately when there is nothing remembered", async () => {
    useBillingStore.setState({ orgId: ORG_A });
    await useBillingStore.getState().loadRememberedDeposits(ORG_A);
    expect(useBillingStore.getState().depositsLoaded).toBe(true);
    expect(getDeposit).not.toHaveBeenCalled();
  });
});

describe("rememberDeposit", () => {
  it("is newest-first, de-duplicated and bounded", () => {
    useBillingStore.setState({ orgId: ORG_A });
    for (let i = 0; i < 30; i++) {
      useBillingStore.getState().rememberDeposit(ORG_A, `dep_${i}`);
    }
    useBillingStore.getState().rememberDeposit(ORG_A, "dep_5");

    const ids = useBillingStore.getState().rememberedDepositIds;
    expect(ids[0]).toBe("dep_5");
    expect(ids.length).toBeLessThanOrEqual(25);
    expect(new Set(ids).size).toBe(ids.length);
  });

  it("survives an unreadable local record", async () => {
    // Quota, privacy mode, or a value some other build wrote. It is a
    // convenience; the purchases it points at are unaffected.
    store.set("tokamak-billing-deposits:1", "not json");
    getCredits.mockResolvedValue(credits());
    await useBillingStore.getState().fetchCredits(ORG_A);
    expect(useBillingStore.getState().rememberedDepositIds).toEqual([]);
  });
});
