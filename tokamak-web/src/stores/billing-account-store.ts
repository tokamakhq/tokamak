import { create } from "zustand";

import { billingService, newClientOperationKey } from "@/services/billing-service";
import { useOrganizationStore } from "@/stores/organization-store";

// The self-serve half of the billing screen's state: how this deployment takes
// a card, the saved cards, and the auto top-up rule.
//
// It is a SEPARATE store from billing-store.ts on purpose. That store is the
// purchase path, with two thousand lines of double-charge and cross-tenant
// guards; the state here is small, has no idempotency hazard beyond the setup
// intent's operation key, and does not belong tangled into it. What it SHARES
// is the doctrine: every org-keyed slice belongs to one organization, nothing
// is issued for an organization the gateway is no longer acting as, and a late
// response for a slice that has moved on is dropped.
//
// The config is the exception to org keying: `GET /v1/billing/config` is
// deployment-wide, so it survives a tenant switch and is read once.

/**
 * actingAs mirrors billing-store's rule: the organization store's ACTIVE id is
 * the tenant, and a switch in flight means "nobody" — the server has already
 * moved while every in-memory store still names the old organization.
 */
function actingAs(orgId: number): boolean {
  const org = useOrganizationStore.getState();
  if (org.isSwitching) return false;
  return org.activeOrganizationId === orgId;
}

/**
 * LastCardWithAutoTopup: the store refuses the DELETE before issuing it.
 *
 * The backend enforces the same rule with a 409, and the store still honours
 * that answer when it arrives — this is the early, local copy of the check so a
 * customer is told before a round trip, with the same words either way. It is
 * shaped like the refusal (a `status`) so one presenter explains both.
 */
export class LastCardWithAutoTopup extends Error {
  readonly status = 409;
  readonly code = "last_card_auto_topup";

  constructor() {
    super(
      "Auto top-up is on and this is the only saved card, so it cannot be " +
        "removed. Turn auto top-up off, or add another card first.",
    );
    this.name = "LastCardWithAutoTopup";
  }
}

// The setup intent this browser has open per organization. A retried "Add a
// card" replays it — same operation key, same intent — rather than leaving two
// open at the provider. Cleared once the card appears in the list or the dialog
// is abandoned.
const openSetups = new Map<number, { opKey: string; created?: BillingSetupIntentCreated }>();

// How the cards list is polled after a setup confirms. The provider tells the
// billing service about the new card by webhook, so the row appears a moment
// after the browser's confirm resolves — not at the same instant.
const CARD_POLL_ATTEMPTS = 10;
const CARD_POLL_INTERVAL_MS = 1_000;

interface BillingAccountState {
  // ── Deployment-wide ──
  config: BillingConfig | null;
  configLoaded: boolean;
  configLoading: boolean;
  configError: unknown;

  // ── Organization-keyed ──
  orgId: number | null;
  generation: number;

  cards: BillingPaymentMethod[];
  cardsLoaded: boolean;
  cardsLoading: boolean;
  cardsError: unknown;
  /** The card a write is in flight for, so its row can show a spinner. */
  cardBusyId: string | null;
  /** The failure of the last card write, kept whole. */
  cardActionError: unknown;
  // cardActionKind says WHICH action cardActionError belongs to, so the screen
  // explains a failed "make default" as that and not as a failed removal.
  cardActionKind: "remove" | "default" | null;

  autoTopup: BillingAutoTopup | null;
  autoTopupLoaded: boolean;
  autoTopupLoading: boolean;
  autoTopupError: unknown;
  autoTopupSaving: boolean;
  /** The failure of the last PUT, kept whole (a 422 carries the reason). */
  autoTopupSaveError: unknown;
  // autoTopupSeq is bumped by every save; a rule read that started before a
  // save is discarded when it lands, so it cannot revert the saved rule.
  autoTopupSeq: number;

  fetchConfig: (orgId: number, force?: boolean) => Promise<BillingConfig | null>;
  loadCards: (orgId: number, force?: boolean) => Promise<BillingPaymentMethod[] | null>;
  /**
   * beginSetup creates — or REPLAYS — the setup intent for "Add a card". The
   * operation key is minted once per open dialog and reused across retries.
   */
  beginSetup: (orgId: number) => Promise<BillingSetupIntentCreated>;
  /**
   * awaitCard polls the list until the card the adapter named appears, then
   * closes the open setup. Resolves null if it did not appear in time — which
   * is "not yet", not "failed": the card may still land.
   */
  awaitCard: (orgId: number, provider: BillingPaymentProvider, providerPaymentMethodId: string) => Promise<BillingPaymentMethod | null>;
  /** abandonSetup forgets the open setup so the NEXT "Add a card" is new. */
  abandonSetup: (orgId: number) => void;
  setDefaultCard: (orgId: number, paymentMethodId: string) => Promise<void>;
  /** removeCard refuses locally when it would strand an enabled auto top-up. */
  removeCard: (orgId: number, paymentMethodId: string) => Promise<void>;
  clearCardActionError: () => void;

  loadAutoTopup: (orgId: number, force?: boolean) => Promise<void>;
  saveAutoTopup: (orgId: number, update: BillingAutoTopupUpdate) => Promise<BillingAutoTopup>;
  clearAutoTopupSaveError: () => void;

  reset: () => void;
}

const emptyOrgSlice = (orgId: number, generation: number) => ({
  orgId,
  generation,
  cards: [],
  cardsLoaded: false,
  cardsLoading: false,
  cardsError: null,
  cardBusyId: null,
  cardActionError: null,
  cardActionKind: null,
  autoTopup: null,
  autoTopupLoaded: false,
  autoTopupLoading: false,
  autoTopupError: null,
  autoTopupSaving: false,
  autoTopupSaveError: null,
  autoTopupSeq: 0,
});

function wait(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

export const useBillingAccountStore = create<BillingAccountState>((set, get) => {
  /**
   * adopt makes `orgId` the slice's organization, wiping everything held for a
   * previous one. Returns false — and issues nothing — when the gateway is not
   * acting as that organization.
   */
  function adopt(orgId: number): boolean {
    if (!actingAs(orgId)) return false;
    const state = get();
    if (state.orgId !== orgId) {
      set(emptyOrgSlice(orgId, state.generation + 1));
    }
    return true;
  }

  /** live reports whether a response still belongs to the current slice. */
  function live(orgId: number, generation: number): boolean {
    const state = get();
    return state.orgId === orgId && state.generation === generation && actingAs(orgId);
  }

  return {
    config: null,
    configLoaded: false,
    configLoading: false,
    configError: null,
    ...emptyOrgSlice(0, 0),
    orgId: null,

    async fetchConfig(orgId, force = false) {
      const state = get();
      if (!force && state.configLoaded && state.config) return state.config;
      if (state.configLoading) return state.config;
      if (!actingAs(orgId)) return null;
      set({ configLoading: true, configError: null });
      try {
        const config = await billingService.getConfig(orgId);
        set({ config, configLoaded: true, configLoading: false });
        return config;
      } catch (err) {
        // KEPT WHOLE, and the previous config (if any) kept too: a failed
        // re-read does not make the last answer untrue.
        set({ configLoaded: true, configLoading: false, configError: err });
        return null;
      }
    },

    async loadCards(orgId, force = false) {
      if (!adopt(orgId)) return null;
      const state = get();
      if (!force && state.cardsLoaded && state.cardsError == null) return state.cards;
      if (state.cardsLoading && !force) return null;
      const gen = get().generation;
      set({ cardsLoading: true });
      try {
        const cards = await billingService.listPaymentMethods(orgId);
        if (!live(orgId, gen)) return null;
        set({ cards, cardsLoaded: true, cardsLoading: false, cardsError: null });
        return cards;
      } catch (err) {
        if (!live(orgId, gen)) return null;
        // A LIST THAT COULD NOT BE READ IS NOT "NO CARDS". The error is kept so
        // the screen says so instead of inviting the customer to add a card
        // they already have.
        set({ cardsLoaded: true, cardsLoading: false, cardsError: err });
        return null;
      }
    },

    async beginSetup(orgId) {
      if (!actingAs(orgId)) {
        throw new Error(
          "The active organization changed, so the card was not started. Nothing was saved.",
        );
      }
      let open = openSetups.get(orgId);
      if (open?.created) return open.created;
      if (!open) {
        open = { opKey: newClientOperationKey() };
        openSetups.set(orgId, open);
      }
      const created = await billingService.createSetupIntent(orgId, {
        client_operation_key: open.opKey,
      });
      // The key stays even if the caller abandons: the intent exists at the
      // provider now, and a retry must replay it rather than open another.
      open.created = created;
      return created;
    },

    async awaitCard(orgId, provider, providerPaymentMethodId) {
      for (let attempt = 0; attempt < CARD_POLL_ATTEMPTS; attempt++) {
        const cards = await get().loadCards(orgId, true);
        // By (provider, handle) — a handle is unique only per provider (MP-2). The
        // historical Stripe alias is read only for a Stripe setup, on a row that
        // predates the provider fields.
        const found = cards?.find((c) => {
          if (c.provider) {
            // A row that names its provider matches on (provider, handle) only.
            return c.provider === provider && !!c.provider_payment_method_id &&
              c.provider_payment_method_id === providerPaymentMethodId;
          }
          // A row with NO provider is a legacy Stripe row, and the only field
          // that says so is the historical Stripe alias; its generic handle
          // carries no provenance and is not consulted.
          return provider === "stripe" && !!c.stripe_payment_method_id &&
            c.stripe_payment_method_id === providerPaymentMethodId;
        });
        if (found) {
          openSetups.delete(orgId);
          return found;
        }
        if (!actingAs(orgId)) return null;
        await wait(CARD_POLL_INTERVAL_MS);
      }
      return null;
    },

    abandonSetup(orgId) {
      openSetups.delete(orgId);
    },

    async setDefaultCard(orgId, paymentMethodId) {
      if (!adopt(orgId)) return;
      const gen = get().generation;
      set({ cardBusyId: paymentMethodId, cardActionError: null, cardActionKind: null });
      try {
        await billingService.setDefaultPaymentMethod(orgId, paymentMethodId);
        if (!live(orgId, gen)) return;
        // The list is RE-READ rather than patched: which card is default is the
        // service's fact, and the auto top-up rule names it too.
        await get().loadCards(orgId, true);
        await get().loadAutoTopup(orgId, true);
      } catch (err) {
        if (!live(orgId, gen)) return;
        set({ cardActionError: err, cardActionKind: "default" });
        throw err;
      } finally {
        if (live(orgId, gen)) set({ cardBusyId: null });
      }
    },

    async removeCard(orgId, paymentMethodId) {
      if (!adopt(orgId)) return;
      const state = get();
      // REFUSED LOCALLY when it would strand an enabled auto top-up with
      // nothing to charge. The service answers 409 to the same request; this
      // says so before the round trip, in the same words.
      if (
        state.autoTopup?.enabled &&
        state.cards.length === 1 &&
        state.cards[0]?.payment_method_id === paymentMethodId
      ) {
        const refusal = new LastCardWithAutoTopup();
        set({ cardActionError: refusal, cardActionKind: "remove" });
        throw refusal;
      }
      const gen = get().generation;
      set({ cardBusyId: paymentMethodId, cardActionError: null, cardActionKind: null });
      try {
        await billingService.removePaymentMethod(orgId, paymentMethodId);
        if (!live(orgId, gen)) return;
        await get().loadCards(orgId, true);
        await get().loadAutoTopup(orgId, true);
      } catch (err) {
        if (!live(orgId, gen)) return;
        set({ cardActionError: err, cardActionKind: "remove" });
        throw err;
      } finally {
        if (live(orgId, gen)) set({ cardBusyId: null });
      }
    },

    clearCardActionError() {
      set({ cardActionError: null, cardActionKind: null });
    },

    async loadAutoTopup(orgId, force = false) {
      if (!adopt(orgId)) return;
      const state = get();
      if (!force && state.autoTopupLoaded && state.autoTopupError == null) return;
      if (state.autoTopupLoading && !force) return;
      const gen = get().generation;
      const seq = get().autoTopupSeq;
      set({ autoTopupLoading: true });
      try {
        const rule = await billingService.getAutoTopup(orgId);
        if (!live(orgId, gen)) return;
        if (get().autoTopupSeq !== seq) {
          // A save landed while this read was in flight; its answer is the
          // newer fact and this one is stale. Dropping it is the whole point —
          // see saveAutoTopup.
          set({ autoTopupLoading: false });
          return;
        }
        set({
          autoTopup: rule,
          autoTopupLoaded: true,
          autoTopupLoading: false,
          autoTopupError: null,
        });
      } catch (err) {
        if (!live(orgId, gen)) return;
        set({ autoTopupLoaded: true, autoTopupLoading: false, autoTopupError: err });
      }
    },

    async saveAutoTopup(orgId, update) {
      if (!adopt(orgId)) {
        // THROUGH THE SAME DOOR AS EVERY OTHER SAVE FAILURE. This used to throw
        // before autoTopupSaveError was touched, and the card's catch keeps
        // nothing of its own ("kept whole in the store and rendered below") — so
        // the customer's typed figures vanished with no banner and no state to
        // render one from. The store is what renders; the store gets the error.
        const refused = new Error(
          "The active organization changed, so auto top-up was not changed.",
        );
        set({ autoTopupSaveError: refused });
        throw refused;
      }
      const gen = get().generation;
      // A SAVE SUPERSEDES EVERY READ IN FLIGHT. Removing or promoting a card
      // triggers a trailing GET of the rule; if that GET is still in the air when
      // this PUT resolves, its (pre-save) answer would land afterwards and quietly
      // revert the store to the old rule with both requests "succeeding". The
      // sequence number is bumped here and checked by loadAutoTopup on landing.
      const seq = get().autoTopupSeq + 1;
      set({ autoTopupSaving: true, autoTopupSaveError: null, autoTopupSeq: seq });
      try {
        const rule = await billingService.putAutoTopup(orgId, update);
        if (live(orgId, gen)) {
          // THE SERVICE'S ANSWER IS THE RULE, not the update that was sent: it
          // may have normalised the amounts, and it names the card.
          set({ autoTopup: rule, autoTopupLoaded: true, autoTopupError: null });
        }
        return rule;
      } catch (err) {
        // KEPT WHOLE: the 422 for "no default card" carries the reason.
        if (live(orgId, gen)) set({ autoTopupSaveError: err });
        throw err;
      } finally {
        if (live(orgId, gen)) set({ autoTopupSaving: false });
      }
    },

    clearAutoTopupSaveError() {
      set({ autoTopupSaveError: null });
    },

    reset() {
      openSetups.clear();
      set((state) => ({
        config: null,
        configLoaded: false,
        configLoading: false,
        configError: null,
        ...emptyOrgSlice(0, state.generation + 1),
        orgId: null,
      }));
    },
  };
});
