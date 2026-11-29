import { create } from "zustand";

import {
  guardrailService,
  type GuardrailBinding,
  type GuardrailMeta,
  type GuardrailOverview,
  type GuardrailPolicy,
  type GuardrailPolicyInput,
  type GuardrailPolicyUpdate,
  type GuardrailSettings,
  type GuardrailSettingsInput,
  type GuardrailSettingsView,
} from "@/services/guardrail-service";
import { useOrganizationStore } from "@/stores/organization-store";

// The active organization's guardrail state: the policies overview, the editor
// catalog, the key bindings and the settings. Every slice belongs to ONE
// organization (`orgId`); scoping to another one empties the store and bumps
// `generation`, so a response that lands after a switch is dropped instead of
// being shown under the wrong account. Writes are refused while the
// organization store is switching or names another organization, because the
// gateway acts for the organization store's active id.
//
// The matches feed and the sandbox are paged / one-shot reads and stay in their
// components (keyed on the organization id); this store holds what several
// tabs share.

/** The gateway acts for the organization store's active id; a switch in flight means nobody. */
function actingAs(orgId: number): boolean {
  const org = useOrganizationStore.getState();
  return !org.isSwitching && org.activeOrganizationId === orgId;
}

export class GuardrailScopeError extends Error {
  constructor() {
    super("The active organization changed. Reload the page and try again.");
    this.name = "GuardrailScopeError";
  }
}

interface Slice<T> {
  data: T | null;
  loading: boolean;
  error: string | null;
}

const empty = <T,>(): Slice<T> => ({ data: null, loading: false, error: null });

type SliceKey = "overview" | "meta" | "bindings" | "settings";

interface GuardrailState {
  orgId: number | null;
  generation: number;
  overview: Slice<GuardrailOverview>;
  meta: Slice<GuardrailMeta>;
  bindings: Slice<GuardrailBinding[]>;
  settings: Slice<GuardrailSettingsView>;

  /** Points the store at an organization; another one than before empties it. */
  scope: (orgId: number | null | undefined) => void;
  loadOverview: (orgId: number, force?: boolean) => Promise<void>;
  loadMeta: (orgId: number, force?: boolean) => Promise<void>;
  loadBindings: (orgId: number, force?: boolean) => Promise<void>;
  loadSettings: (orgId: number, force?: boolean) => Promise<void>;

  createPolicy: (orgId: number, input: GuardrailPolicyInput) => Promise<GuardrailPolicy>;
  updatePolicy: (orgId: number, policyId: string, input: GuardrailPolicyUpdate) => Promise<GuardrailPolicy>;
  revertPolicy: (orgId: number, policyId: string, version: number) => Promise<GuardrailPolicy>;
  deletePolicy: (orgId: number, policyId: string) => Promise<void>;
  makeDefault: (orgId: number, policyId: string) => Promise<void>;
  bindKey: (orgId: number, apiKeyId: string, keyName: string, policyId: string) => Promise<void>;
  unbindKey: (orgId: number, apiKeyId: string) => Promise<void>;
  saveSettings: (orgId: number, input: GuardrailSettingsInput) => Promise<GuardrailSettings>;
  rotateCloakKey: (orgId: number) => Promise<GuardrailSettings>;
  reset: () => void;
}

const errorText = (e: unknown) => (e instanceof Error && e.message ? e.message : String(e));

const initial = {
  orgId: null as number | null,
  overview: empty<GuardrailOverview>(),
  meta: empty<GuardrailMeta>(),
  bindings: empty<GuardrailBinding[]>(),
  settings: empty<GuardrailSettingsView>(),
};

export const useGuardrailStore = create<GuardrailState>()((set, get) => {
  /** Still the same organization and the same generation as when the read started. */
  const current = (orgId: number, gen: number) => get().orgId === orgId && get().generation === gen && actingAs(orgId);

  function loader<K extends SliceKey>(key: K, fetcher: () => Promise<NonNullable<GuardrailState[K]["data"]>>) {
    return async (orgId: number, force = false) => {
      const state = get();
      if (state.orgId !== orgId) return;
      const slice = state[key];
      if (!force && (slice.data || slice.loading)) return;
      const gen = state.generation;
      set((s) => ({ [key]: { ...s[key], loading: true, error: null } }) as Pick<GuardrailState, K>);
      try {
        const data = await fetcher();
        if (!current(orgId, gen)) return;
        set({ [key]: { data, loading: false, error: null } } as Pick<GuardrailState, K>);
      } catch (e) {
        if (!current(orgId, gen)) return;
        set((s) => ({ [key]: { ...s[key], loading: false, error: errorText(e) } }) as Pick<GuardrailState, K>);
      }
    };
  }

  /** Runs a write for the organization, refusing it when the gateway acts for another one. */
  async function write<T>(orgId: number, op: () => Promise<T>): Promise<{ value: T; fresh: boolean }> {
    if (get().orgId !== orgId || !actingAs(orgId)) throw new GuardrailScopeError();
    const gen = get().generation;
    const value = await op();
    return { value, fresh: current(orgId, gen) };
  }

  const reloadOverview = (orgId: number) => void get().loadOverview(orgId, true);

  /** Patches a saved policy into the overview without refetching the counters. */
  const patchPolicy = (p: GuardrailPolicy) =>
    set((s) => {
      const ov = s.overview.data;
      if (!ov) return {};
      const policies = ov.policies.map((x) =>
        x.id === p.id ? { ...x, ...p, rules_count: p.rules.length } : p.is_default ? { ...x, is_default: false } : x,
      );
      return { overview: { ...s.overview, data: { ...ov, policies } } };
    });

  return {
    ...initial,
    generation: 0,

    scope: (orgId) => {
      const next = orgId ?? null;
      if (get().orgId === next) return;
      set((s) => ({ ...initial, orgId: next, generation: s.generation + 1 }));
    },
    loadOverview: loader("overview", () => guardrailService.overview()),
    loadMeta: loader("meta", () => guardrailService.meta()),
    loadBindings: loader("bindings", () => guardrailService.bindings()),
    loadSettings: loader("settings", () => guardrailService.settings()),

    createPolicy: async (orgId, input) => {
      const { value, fresh } = await write(orgId, () => guardrailService.create(input));
      if (fresh) reloadOverview(orgId);
      return value;
    },
    updatePolicy: async (orgId, policyId, input) => {
      const { value, fresh } = await write(orgId, () => guardrailService.update(policyId, input));
      if (fresh) {
        patchPolicy(value);
        reloadOverview(orgId);
      }
      return value;
    },
    revertPolicy: async (orgId, policyId, version) => {
      const { value, fresh } = await write(orgId, () => guardrailService.revert(policyId, version));
      if (fresh) {
        patchPolicy(value);
        reloadOverview(orgId);
      }
      return value;
    },
    deletePolicy: async (orgId, policyId) => {
      const { fresh } = await write(orgId, () => guardrailService.remove(policyId));
      if (!fresh) return;
      set((s) => {
        const ov = s.overview.data;
        const bindings = s.bindings.data;
        return {
          overview: ov ? { ...s.overview, data: { ...ov, policies: ov.policies.filter((p) => p.id !== policyId) } } : s.overview,
          bindings: bindings ? { ...s.bindings, data: bindings.filter((b) => b.policy_id !== policyId) } : s.bindings,
        };
      });
      reloadOverview(orgId);
    },
    makeDefault: async (orgId, policyId) => {
      const { fresh } = await write(orgId, () => guardrailService.makeDefault(policyId));
      if (!fresh) return;
      set((s) => {
        const ov = s.overview.data;
        if (!ov) return {};
        return { overview: { ...s.overview, data: { ...ov, policies: ov.policies.map((p) => ({ ...p, is_default: p.id === policyId })) } } };
      });
      reloadOverview(orgId);
    },
    bindKey: async (orgId, apiKeyId, keyName, policyId) => {
      const { fresh } = await write(orgId, () => guardrailService.bind(apiKeyId, policyId, keyName));
      if (!fresh) return;
      void get().loadBindings(orgId, true);
      reloadOverview(orgId);
    },
    unbindKey: async (orgId, apiKeyId) => {
      const { fresh } = await write(orgId, () => guardrailService.unbind(apiKeyId));
      if (!fresh) return;
      set((s) => (s.bindings.data ? { bindings: { ...s.bindings, data: s.bindings.data.filter((b) => b.api_key_id !== apiKeyId) } } : {}));
      reloadOverview(orgId);
    },
    saveSettings: async (orgId, input) => {
      const { value, fresh } = await write(orgId, () => guardrailService.saveSettings(input));
      if (fresh) set((s) => (s.settings.data ? { settings: { ...s.settings, data: { ...s.settings.data, settings: value } } } : {}));
      return value;
    },
    rotateCloakKey: async (orgId) => {
      const { value, fresh } = await write(orgId, () => guardrailService.rotateCloakKey());
      if (fresh) set((s) => (s.settings.data ? { settings: { ...s.settings, data: { ...s.settings.data, settings: value } } } : {}));
      return value;
    },
    reset: () => set((s) => ({ ...initial, generation: s.generation + 1 })),
  };
});
