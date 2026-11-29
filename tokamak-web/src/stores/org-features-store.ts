import { create } from "zustand";

import { fetchJsonWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

// The active organization's resolved feature map (GET /v1/me/org-features):
// every known key filled in, so a missing key never has to be guessed at in
// the UI. Read on demand, cached per organization id, refreshed when the
// caller asks; a platform administrator flipping a switch shows up on the
// next load of a gated page rather than requiring a sign-out.
export interface OrgFeatures {
  organizationId: number;
  features: Record<string, boolean>;
}

interface OrgFeaturesState {
  byOrg: Record<string, OrgFeatures | undefined>;
  loading: Record<string, boolean>;
  errors: Record<string, string | undefined>;
  load: (orgId: number | null | undefined, force?: boolean) => Promise<void>;
  /**
   * prefetchActive reads the features of the caller's SERVER-SIDE active
   * organization before the organization list has answered, and files the
   * answer under the organization id the response names (never a guess). A
   * keyed `load` issued while it is in flight waits for it, so the common
   * case costs one request that started a round trip earlier.
   */
  prefetchActive: () => Promise<number | null>;
  reset: () => void;
}

const key = (orgId: number | null | undefined) => String(orgId ?? 0);
const ORG_FEATURES_URL = () => `${TOKAMAK_API_BASE_URL}v1/me/org-features`;

let pendingActive: Promise<number | null> | null = null;
let generation = 0;

export const useOrgFeaturesStore = create<OrgFeaturesState>()((set, get) => ({
  byOrg: {},
  loading: {},
  errors: {},
  load: async (orgId, force = false) => {
    // The endpoint answers for the caller's server-side active organization.
    // Until the client knows which one that is there is nothing to key the
    // answer by, and asking early only duplicates the request made once the
    // organization list resolves.
    if (!orgId) return;
    const k = key(orgId);
    // The boot prefetch usually answers for this very organization.
    if (!force && pendingActive) await pendingActive;
    if (!force && (get().byOrg[k] || get().loading[k])) return;
    set((s) => ({ loading: { ...s.loading, [k]: true } }));
    try {
      const res = await fetchJsonWithAuth<{ organization_id: number; features: Record<string, boolean> }>(
        ORG_FEATURES_URL(),
      );
      set((s) => ({
        byOrg: { ...s.byOrg, [k]: { organizationId: res.organization_id, features: res.features ?? {} } },
        loading: { ...s.loading, [k]: false },
        errors: { ...s.errors, [k]: undefined },
      }));
    } catch (e) {
      set((s) => ({
        loading: { ...s.loading, [k]: false },
        errors: { ...s.errors, [k]: e instanceof Error ? e.message : String(e) },
      }));
    }
  },
  prefetchActive: () => {
    if (pendingActive) return pendingActive;
    const started = generation;
    const request = (async () => {
      try {
        const res = await fetchJsonWithAuth<{ organization_id: number; features: Record<string, boolean> }>(ORG_FEATURES_URL());
        // No active organization yet (a brand-new account): nothing to key by.
        if (started !== generation || !res.organization_id) return null;
        const k = key(res.organization_id);
        if (!get().byOrg[k]) {
          set((s) => ({
            byOrg: { ...s.byOrg, [k]: { organizationId: res.organization_id, features: res.features ?? {} } },
            errors: { ...s.errors, [k]: undefined },
          }));
        }
        return res.organization_id;
      } catch {
        // Not recorded: the keyed load that follows reads (and reports) it.
        return null;
      }
    })();
    pendingActive = request;
    void request.finally(() => {
      if (pendingActive === request) pendingActive = null;
    });
    return request;
  },
  reset: () => {
    generation += 1;
    pendingActive = null;
    set({ byOrg: {}, loading: {}, errors: {} });
  },
}));

/** Resolved features of the active organization; `undefined` while unknown. */
export function useOrgFeatures(orgId: number | null | undefined): {
  features: Record<string, boolean> | undefined;
  loading: boolean;
  error: string | undefined;
  reload: () => void;
} {
  const k = key(orgId);
  const entry = useOrgFeaturesStore((s) => s.byOrg[k]);
  const loading = useOrgFeaturesStore((s) => Boolean(s.loading[k]));
  const error = useOrgFeaturesStore((s) => s.errors[k]);
  const load = useOrgFeaturesStore((s) => s.load);
  return {
    features: entry?.features,
    loading,
    error,
    reload: () => void load(orgId, true),
  };
}

/** True only when the organization has the feature resolved ON; unknown reads as off. */
export function orgFeatureOn(features: Record<string, boolean> | undefined, feature: string): boolean {
  return features?.[feature] === true;
}

export const ORG_FEATURE_INSIGHTS = "insights";
/** Prompt text is captured and summarised for this organization (off by default). */
export const ORG_FEATURE_INSIGHTS_PROMPT_SUMMARIES = "insights_prompt_summaries";
/** Bring your own key: the organization may route inference through its own provider keys (off by default). */
export const ORG_FEATURE_BYOK = "byok";
/** Requests and responses are recorded for search and training (off by default; platform console). */
export const ORG_FEATURE_DATA_CAPTURE = "data_capture";
/** Monthly usage reports under Organization › Settings › Reports (off by default; platform console). */
export const ORG_FEATURE_USAGE_REPORTS = "usage_reports";
/** Content policies that flag, mask, cloak or block PII and secrets (off by default; platform console). */
export const ORG_FEATURE_GUARDRAILS = "guardrails";
