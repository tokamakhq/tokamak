import { fetchJsonWithAuth } from "@/lib/api-client";

// Guardrails, platform side: the platform-wide enforcement lever and each
// organization's content-free summary (counts, the default policy's name and
// version, failure mode). The console never receives rule definitions,
// patterns or matched content — those are the organization's owners' and
// admins'. Switching the feature itself goes through the generic
// PATCH /v1/admin/organizations/:id/features path.
//
// Mirrors GET /v1/admin/organizations/:id/guardrails,
// GET /v1/admin/guardrails/organizations and GET|PUT /v1/admin/guardrails/platform.

declare const TOKAMAK_API_BASE_URL: string;

const ADMIN = `${TOKAMAK_API_BASE_URL}v1/admin`;

export type GuardrailEnforcement = "enforce" | "flag_only" | "off";
export type GuardrailAction = "block" | "mask" | "cloak" | "flag";

export const GUARDRAIL_ACTIONS: GuardrailAction[] = ["block", "mask", "cloak", "flag"];

export interface GuardrailOrgSummary {
  organization_id: number;
  name?: string;
  feature_enabled: boolean;
  policies: number;
  disabled_policies: number;
  default_policy: string;
  default_version: number;
  bound_keys: number;
  fail_mode: string;
  /** Matches per action over the last 7 days. */
  by_action: Record<string, number>;
  /** Matches per stage (input/output), then per action. */
  by_stage: Record<string, Record<string, number>>;
  resolve_errors: number;
  last_change_at?: string;
  last_change_by?: string;
}

export interface GuardrailPlatform {
  enforcement: GuardrailEnforcement;
  updated_by?: string;
  updated_at?: string;
}

export interface GuardrailOrgDetail {
  summary: GuardrailOrgSummary;
  enforcement: GuardrailEnforcement;
}

export interface GuardrailPlatformOverview {
  organizations: GuardrailOrgSummary[];
  platform: GuardrailPlatform;
  ruleset_version: string;
  secret_rules: number;
  entities: number;
  cloak_available: boolean;
  resolve_errors: number;
  events_dropped: number;
}

export const ENFORCEMENT_LABEL: Record<GuardrailEnforcement, string> = {
  enforce: "Enforce",
  flag_only: "Flag only",
  off: "Off",
};

const ENFORCEMENTS: GuardrailEnforcement[] = ["enforce", "flag_only", "off"];

function enforcementOf(v: unknown): GuardrailEnforcement {
  return ENFORCEMENTS.includes(v as GuardrailEnforcement) ? (v as GuardrailEnforcement) : "enforce";
}

function summaryOf(raw: Partial<GuardrailOrgSummary> | null | undefined, orgId = 0): GuardrailOrgSummary {
  return {
    organization_id: raw?.organization_id ?? orgId,
    name: raw?.name,
    feature_enabled: raw?.feature_enabled === true,
    policies: raw?.policies ?? 0,
    disabled_policies: raw?.disabled_policies ?? 0,
    default_policy: raw?.default_policy ?? "",
    default_version: raw?.default_version ?? 0,
    bound_keys: raw?.bound_keys ?? 0,
    fail_mode: raw?.fail_mode ?? "",
    by_action: raw?.by_action ?? {},
    by_stage: raw?.by_stage ?? {},
    resolve_errors: raw?.resolve_errors ?? 0,
    last_change_at: raw?.last_change_at,
    last_change_by: raw?.last_change_by,
  };
}

/** Normalizes the overview answer: missing lists and counters read as empty. */
export function parsePlatformOverview(res: {
  data?: Partial<GuardrailOrgSummary>[] | null;
  platform?: Partial<GuardrailPlatform> | null;
  ruleset_version?: string;
  secret_rules?: number;
  entities?: number;
  cloak_available?: boolean;
  resolve_errors?: number;
  events_dropped?: number;
}): GuardrailPlatformOverview {
  return {
    organizations: (res.data ?? []).map((o) => summaryOf(o)),
    platform: { ...res.platform, enforcement: enforcementOf(res.platform?.enforcement) },
    ruleset_version: res.ruleset_version ?? "",
    secret_rules: res.secret_rules ?? 0,
    entities: res.entities ?? 0,
    cloak_available: res.cloak_available === true,
    resolve_errors: res.resolve_errors ?? 0,
    events_dropped: res.events_dropped ?? 0,
  };
}

/** Sum of a 7-day action map. */
export function totalMatches(byAction: Record<string, number>): number {
  return Object.values(byAction).reduce((n, v) => n + (Number.isFinite(v) ? v : 0), 0);
}

/**
 * The overview table's rows: every summary the server reported, named from the
 * organization list when the summary carries no name, plus each live
 * organization whose `guardrails` feature is on but which has nothing to
 * report yet. Feature-on first, then by 7-day matches, then by name.
 */
export function overviewRows(
  summaries: GuardrailOrgSummary[],
  orgs: { id: number; name: string; archived: boolean; enabled_features?: Record<string, boolean> }[],
): (GuardrailOrgSummary & { name: string })[] {
  const names = new Map(orgs.map((o) => [o.id, o.name]));
  const rows = summaries.map((s) => ({ ...s, name: s.name || names.get(s.organization_id) || `Organization ${s.organization_id}` }));
  const seen = new Set(rows.map((r) => r.organization_id));
  for (const o of orgs) {
    if (seen.has(o.id) || o.archived || o.enabled_features?.guardrails !== true) continue;
    rows.push({ ...summaryOf({ organization_id: o.id, feature_enabled: true }), name: o.name });
  }
  return rows.sort(
    (a, b) =>
      Number(b.feature_enabled) - Number(a.feature_enabled) ||
      totalMatches(b.by_action) - totalMatches(a.by_action) ||
      a.name.localeCompare(b.name),
  );
}

export const guardrailAdminService = {
  organization: async (orgId: number): Promise<GuardrailOrgDetail> => {
    const res = await fetchJsonWithAuth<{ data: Partial<GuardrailOrgSummary>; enforcement?: string }>(`${ADMIN}/organizations/${orgId}/guardrails`);
    return { summary: summaryOf(res?.data, orgId), enforcement: enforcementOf(res?.enforcement) };
  },
  overview: async (): Promise<GuardrailPlatformOverview> =>
    parsePlatformOverview(await fetchJsonWithAuth<Parameters<typeof parsePlatformOverview>[0]>(`${ADMIN}/guardrails/organizations`)),
  platform: async (): Promise<GuardrailPlatform> => {
    const res = await fetchJsonWithAuth<{ data: Partial<GuardrailPlatform> }>(`${ADMIN}/guardrails/platform`);
    return { ...res?.data, enforcement: enforcementOf(res?.data?.enforcement) };
  },
  setEnforcement: async (enforcement: GuardrailEnforcement): Promise<GuardrailPlatform> => {
    const res = await fetchJsonWithAuth<{ data: Partial<GuardrailPlatform> }>(`${ADMIN}/guardrails/platform`, {
      method: "PUT",
      body: JSON.stringify({ enforcement }),
    });
    return { ...res?.data, enforcement: enforcementOf(res?.data?.enforcement ?? enforcement) };
  },
};
