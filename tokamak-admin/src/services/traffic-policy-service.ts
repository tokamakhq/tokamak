import { fetchJsonWithAuth } from "@/lib/api-client";
import { notifyAdminWriteOccurred } from "@/stores/admin-store";

// Traffic limits — the typed surface over INFERENCE_TRAFFIC_POLICY at
// /v1/admin/traffic-policy, gated by admin.settings.manage.
//
// The same setting is reachable through the generic /v1/admin/config editor as
// a JSON string. This endpoint exists so the console never has to render or
// parse that: admission limits are a safety control, and a misplaced brace in
// a textarea is how rate limiting silently comes off. Everything here is
// numbers in named fields.
//
// Storage is shared with the generic path, so a save here produces the same
// override row, the same audit record and the same hot-reload publish.

declare const TOKAMAK_API_BASE_URL: string;

const BASE = `${TOKAMAK_API_BASE_URL}v1/admin/traffic-policy`;

/** The six scopes admission control buckets by, in the order the page shows
 * them: broadest containment first. */
export const TRAFFIC_SCOPES = [
  "organization",
  "team",
  "user",
  "key",
  "account",
  "provider",
] as const;

export type TrafficScope = (typeof TRAFFIC_SCOPES)[number];

/** Zero means UNLIMITED on every dimension — that is the backend's meaning,
 * not a UI convention, and the form labels say so. */
export interface TrafficLimit {
  concurrent: number;
  rpm: number;
  tpm: number;
}

/** The per-refusal kill switches.
 *
 * Named as DISABLES on purpose. These are safety controls, so the value that
 * must never arrive by accident is "enforcement off" — and with this spelling
 * a missing field, a default-constructed object or a truncated body all mean
 * "enforce everything". The UI presents them as "Enforce X" switches and
 * inverts; the wire keeps the safe default. */
export interface TrafficEnforcement {
  disable_cooldown: boolean;
  disable_concurrency: boolean;
  disable_rate: boolean;
}

export type TrafficPolicy = Record<TrafficScope, TrafficLimit> & {
  overrides?: Record<string, TrafficLimit>;
  enforce?: TrafficEnforcement;
};

export interface TrafficPolicyBounds {
  max_concurrent: number;
  max_rpm: number;
  max_tpm: number;
  max_overrides: number;
  /** Seconds, matching the field they bound. The minimum is not zero: the
   * router parks a refused scope for at least a second whatever it is told. */
  min_cooldown_seconds: number;
  max_cooldown_seconds: number;
}

export interface TrafficPolicyResponse {
  policy: TrafficPolicy;
  /** What "restore defaults" produces; served by the backend so the console
   * never hard-codes numbers that live in the domain. */
  default: TrafficPolicy;
  /** "admin" when an override is stored, "env" when the deployed value is in
   * force. */
  source: "admin" | "env";
  bounds: TrafficPolicyBounds;
  /** Whether a save applies without restarting core. Read from the config
   * registry, so the page cannot promise more than the classification gives. */
  hot: boolean;
  /** INFERENCE_COOLDOWN_MAX in seconds: the ceiling on how long ONE upstream
   * 429 parks a provider for every caller. Carried here rather than on its own
   * page because an operator shortening a cooldown is almost always doing it
   * while the stale one is holding their traffic down.
   *
   * It only ever shortens — the router clamps at max_cooldown_seconds, so this
   * moves the ceiling DOWN from the shipped value and can never raise it. */
  cooldown_max_seconds: number;
  default_cooldown_max_seconds: number;
}

export const trafficPolicyService = {
  get: (): Promise<TrafficPolicyResponse> =>
    fetchJsonWithAuth<TrafficPolicyResponse>(BASE),

  update: async (
    policy: TrafficPolicy,
    cooldownMaxSeconds: number,
  ): Promise<TrafficPolicyResponse> => {
    const result = await fetchJsonWithAuth<TrafficPolicyResponse>(BASE, {
      method: "PUT",
      body: JSON.stringify({
        ...policy,
        cooldown_max_seconds: cooldownMaxSeconds,
      }),
    });
    notifyAdminWriteOccurred();
    return result;
  },

  /** Drops BOTH admin overrides — the policy and the cooldown ceiling —
   * restoring the deployed environment values. The page presents them as one
   * setting, so clearing half of it would leave a stored value behind under a
   * badge saying "Environment value". */
  reset: async (): Promise<TrafficPolicyResponse> => {
    const result = await fetchJsonWithAuth<TrafficPolicyResponse>(
      `${BASE}/override`,
      { method: "DELETE" },
    );
    notifyAdminWriteOccurred();
    return result;
  },
};
