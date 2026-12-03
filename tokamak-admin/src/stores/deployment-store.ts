import { useEffect } from "react";
import { create } from "zustand";
import { billingEnabledOf, getAuthConfig } from "@/services/auth-config-service";

// Deployment capabilities the server advertises on GET /v1/auth-config. They
// say what this deployment ships (Tokamak Lite has no billing service), never
// what the operator may do: the backend's platform permissions still apply.

interface DeploymentState {
  /**
   * Whether the deployment ships billing (the ops relay under
   * `/v1/admin/billing/ops` has nothing behind it otherwise). Null until the auth config
   * has been read; an older backend without the field resolves to true.
   */
  billingEnabled: boolean | null;
  /**
   * True when the last config read failed (network, timeout, non-2xx). That
   * is not an answer: billingEnabled stays null, billing pages stay gated and
   * the read is retried. Distinct from a successful read without the field,
   * which is an older backend and resolves billing on.
   */
  billingProbeFailed: boolean;
  /** Failed reads so far; each one schedules the next retry. */
  billingProbeFailures: number;
  /** Reads the auth config until it answers; safe to call from many places. */
  loadCapabilities: () => Promise<void>;
}

let inflight: Promise<void> | null = null;

export const useDeploymentStore = create<DeploymentState>()((set, get) => ({
  billingEnabled: null,
  billingProbeFailed: false,
  billingProbeFailures: 0,
  loadCapabilities: () => {
    if (get().billingEnabled !== null) return Promise.resolve();
    if (inflight) return inflight;
    // getAuthConfig caches only a successful read, so a retry re-requests.
    inflight = getAuthConfig()
      .then((cfg) => set({ billingEnabled: billingEnabledOf(cfg), billingProbeFailed: false }))
      // A failed read says nothing about billing: stay unknown, so no billing
      // page mounts, and let the caller retry.
      .catch(() =>
        set((s) => ({ billingEnabled: null, billingProbeFailed: true, billingProbeFailures: s.billingProbeFailures + 1 })),
      )
      .finally(() => {
        inflight = null;
      });
    return inflight;
  },
}));

/** Delay before re-reading the config after a failed read. */
export const BILLING_PROBE_RETRY_MS = 5_000;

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
  const failed = useDeploymentStore((s) => s.billingProbeFailed);
  const failures = useDeploymentStore((s) => s.billingProbeFailures);
  const load = useDeploymentStore((s) => s.loadCapabilities);
  useEffect(() => {
    if (billingEnabled !== null) return;
    // First read on mount; after a failed read, retry after a short delay
    // (each failure re-arms the timer, so it keeps trying while mounted).
    if (!failed) {
      void load();
      return;
    }
    const timer = setTimeout(() => void load(), BILLING_PROBE_RETRY_MS);
    return () => clearTimeout(timer);
  }, [billingEnabled, failed, failures, load]);
  return billingEnabled;
}

/** Whether the last capability read failed, for a gate's retry state. */
export function useBillingProbeFailed(): boolean {
  return useDeploymentStore((s) => s.billingProbeFailed);
}

/** Whether to show the Billing section: true while unknown, false only when the server said so. */
export function useBillingEnabled(): boolean {
  return useBillingAvailability() !== false;
}
