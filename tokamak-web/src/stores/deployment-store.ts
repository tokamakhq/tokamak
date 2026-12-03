import { useEffect } from "react";
import { create } from "zustand";
import { billingEnabledOf, getAuthConfig } from "@/services/auth-config-service";

// Deployment capabilities the server advertises on GET /v1/auth-config. They
// say what this deployment ships (Tokamak Lite has no billing service), never
// what the caller may do: permission gates (org.billing.*) still apply on top.

interface DeploymentState {
  /**
   * Whether the deployment serves `/v1/billing/*`. Null until the auth config
   * has been read; an older backend without the field resolves to true.
   */
  billingEnabled: boolean | null;
  /** Reads the (cached) auth config once; safe to call from many places. */
  loadCapabilities: () => Promise<void>;
}

let inflight: Promise<void> | null = null;

export const useDeploymentStore = create<DeploymentState>()((set, get) => ({
  billingEnabled: null,
  loadCapabilities: () => {
    if (get().billingEnabled !== null) return Promise.resolve();
    if (inflight) return inflight;
    inflight = getAuthConfig()
      .then((cfg) => set({ billingEnabled: billingEnabledOf(cfg) }))
      // An unreadable config is treated like an older backend: billing on.
      // The billing calls then fail on their own terms, as they always did.
      .catch(() => set({ billingEnabled: true }))
      .finally(() => {
        inflight = null;
      });
    return inflight;
  },
}));

/** True only once the server has said this deployment has no billing. */
export function billingKnownDisabled(): boolean {
  return useDeploymentStore.getState().billingEnabled === false;
}

/**
 * Whether billing exists here: null while unknown, then true or false. Use it
 * where a billing read would fire, so nothing is requested before the answer.
 */
export function useBillingAvailability(): boolean | null {
  const billingEnabled = useDeploymentStore((s) => s.billingEnabled);
  const load = useDeploymentStore((s) => s.loadCapabilities);
  useEffect(() => {
    if (billingEnabled === null) void load();
  }, [billingEnabled, load]);
  return billingEnabled;
}

/** Whether to show billing navigation: true while unknown, false only when the server said so. */
export function useBillingEnabled(): boolean {
  return useBillingAvailability() !== false;
}
