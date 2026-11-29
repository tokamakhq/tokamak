import { fetchJsonWithAuth } from "@/lib/api-client";

// Bring your own key (BYOK), platform side. Contract:
// tokamak-services/docs/reference/byok.md § "Platform console"
// (admin.workspace.manage). A platform admin sees which organizations route
// through their own provider keys, sets the per-org platform fee, the
// fallback switch and the allowed provider kinds. Keys are key METADATA only:
// the secret is write-only on the customer side and never reaches this
// console; `secret_hint` (e.g. `sk-ant-…4f2a`) is all there is.
//
// The `byok` flag itself is the ordinary organization feature, toggled
// through platformOrganizationsService.updateFeatures.

declare const TOKAMAK_API_BASE_URL: string;

const ADMIN = `${TOKAMAK_API_BASE_URL}v1/admin`;

export type ByokProviderKind = "anthropic" | "openai" | "google";

/** The kinds the console offers as allow-list toggles, in display order. */
export const BYOK_PROVIDER_KINDS: ByokProviderKind[] = ["anthropic", "openai", "google"];

export type ByokPrecedence = "org_first" | "org_only" | "platform_first";

export type ByokCredentialStatus = "active" | "disabled" | "invalid";

export interface ByokSettings {
  byok_enabled: boolean;
  precedence: ByokPrecedence;
  /** Platform fee in basis points of list value on your-key requests (0–10000). */
  fee_bps: number;
  allow_fallback: boolean;
  allowed_kinds: string[];
}

export interface ByokCredential {
  id: string;
  kind: string;
  alias: string;
  secret_hint: string;
  status: ByokCredentialStatus | string;
  invalid_reason?: string | null;
  last_error_code?: string | null;
  last_error_at?: string | null;
  last_used_at?: string | null;
  pinned: boolean;
  sort_order: number;
  template_version?: string;
  account_label?: string | null;
  models_enabled: number;
  models_total: number;
  requests_7d: number;
  created_by_email?: string | null;
  created_at: string;
}

export interface ByokOrganizationDetail {
  settings: ByokSettings;
  credentials: ByokCredential[];
}

export interface ByokOrganizationRow {
  id: number;
  name: string;
  byok_enabled: boolean;
  keys: number;
  invalid_keys: number;
  requests_7d: number;
  /** Decimal string, USD: the org's internal price for key-served requests. */
  internal_value_usd: string;
  fee_bps: number;
  /** Decimal string, USD: charged at list price after an org key failed. */
  fallback_usd: string;
}

export interface ByokOverviewKpis {
  orgs_enabled: number;
  orgs_total: number;
  requests_7d: number;
  fallback_usd: string;
  /**
   * Not in the contract today. Read when the server reports it; until then
   * the overview derives what it can from the per-org fee rates.
   */
  fee_revenue_usd?: string;
}

export interface ByokOverview {
  organizations: ByokOrganizationRow[];
  kpis: ByokOverviewKpis;
}

export interface ByokSettingsPatch {
  fee_bps?: number;
  allow_fallback?: boolean;
  allowed_kinds?: string[];
}

/**
 * The contract draws these responses bare; the rest of /v1/admin wraps its
 * answers in `{ data }`. Accept either so the console does not depend on
 * which one the handler settles on.
 */
export function unwrapData<T>(raw: unknown): T {
  if (raw && typeof raw === "object" && "data" in raw) {
    const inner = (raw as { data: unknown }).data;
    if (inner && typeof inner === "object") return inner as T;
  }
  return raw as T;
}

function num(v: unknown): number {
  const n = typeof v === "number" ? v : Number(v);
  return Number.isFinite(n) ? n : 0;
}

/** Money stays a decimal string; a missing value reads as zero, never NaN. */
function dec(v: unknown): string {
  if (typeof v === "string" && v.trim() !== "") return v;
  if (typeof v === "number" && Number.isFinite(v)) return String(v);
  return "0";
}

function parseSettings(raw: unknown): ByokSettings {
  const s = (raw ?? {}) as Partial<ByokSettings>;
  return {
    byok_enabled: s.byok_enabled === true,
    precedence: s.precedence ?? "org_first",
    fee_bps: num(s.fee_bps),
    // The platform switch defaults on; only an explicit false turns it off.
    allow_fallback: s.allow_fallback !== false,
    allowed_kinds: Array.isArray(s.allowed_kinds) ? s.allowed_kinds.map(String) : [],
  };
}

export function parseOrganizationDetail(raw: unknown): ByokOrganizationDetail {
  const body = unwrapData<Partial<{ settings: unknown; credentials: unknown }>>(raw) ?? {};
  const creds = Array.isArray(body.credentials) ? (body.credentials as Partial<ByokCredential>[]) : [];
  return {
    settings: parseSettings(body.settings),
    credentials: creds.map((c) => ({
      ...(c as ByokCredential),
      id: String(c.id ?? ""),
      kind: String(c.kind ?? ""),
      alias: String(c.alias ?? ""),
      secret_hint: String(c.secret_hint ?? ""),
      status: c.status ?? "active",
      pinned: c.pinned === true,
      sort_order: num(c.sort_order),
      models_enabled: num(c.models_enabled),
      models_total: num(c.models_total),
      requests_7d: num(c.requests_7d),
      created_at: String(c.created_at ?? ""),
    })),
  };
}

export function parseOverview(raw: unknown): ByokOverview {
  const body = unwrapData<Partial<{ organizations: unknown; kpis: unknown }>>(raw) ?? {};
  const rows = Array.isArray(body.organizations) ? (body.organizations as Partial<ByokOrganizationRow>[]) : [];
  const k = (body.kpis ?? {}) as Partial<ByokOverviewKpis>;
  return {
    organizations: rows.map((o) => ({
      id: num(o.id),
      name: String(o.name ?? ""),
      byok_enabled: o.byok_enabled === true,
      keys: num(o.keys),
      invalid_keys: num(o.invalid_keys),
      requests_7d: num(o.requests_7d),
      internal_value_usd: dec(o.internal_value_usd),
      fee_bps: num(o.fee_bps),
      fallback_usd: dec(o.fallback_usd),
    })),
    kpis: {
      orgs_enabled: num(k.orgs_enabled),
      orgs_total: num(k.orgs_total),
      requests_7d: num(k.requests_7d),
      fallback_usd: dec(k.fallback_usd),
      ...(k.fee_revenue_usd !== undefined && k.fee_revenue_usd !== null
        ? { fee_revenue_usd: dec(k.fee_revenue_usd) }
        : {}),
    },
  };
}

// ── fee_bps ↔ percent ────────────────────────────────────────────────────────
// The server stores basis points (an integer, 0–10000); the console edits a
// percentage with at most two decimals (0–100). 1 bp = 0.01 %, so every
// accepted input maps to an exact integer and back.

export const MAX_FEE_BPS = 10_000;

/** 250 → "2.5", 1234 → "12.34", 0 → "0". */
export function bpsToPercentInput(bps: number): string {
  if (!Number.isFinite(bps)) return "0";
  const whole = Math.trunc(bps / 100);
  const frac = Math.abs(Math.round(bps) % 100);
  if (frac === 0) return String(whole);
  return `${whole}.${String(frac).padStart(2, "0").replace(/0$/, "")}`;
}

/** 250 → "2.5%". */
export function formatFeeBps(bps: number): string {
  return `${bpsToPercentInput(bps)}%`;
}

/**
 * "2.5" → 250. Returns null for anything that is not a percentage between 0
 * and 100 with at most two decimals, so a typo is refused rather than rounded.
 */
export function percentInputToBps(input: string): number | null {
  const s = input.trim().replace(/%$/, "").trim();
  const m = /^(\d{1,3})(?:\.(\d{0,2}))?$/.exec(s);
  if (!m) return null;
  const bps = Number(m[1]) * 100 + Number((m[2] ?? "").padEnd(2, "0"));
  return bps > MAX_FEE_BPS ? null : bps;
}

export const byokAdminService = {
  overview: async (): Promise<ByokOverview> =>
    parseOverview(await fetchJsonWithAuth<unknown>(`${ADMIN}/byok/organizations`)),

  /** Settings and key metadata for one org. Never a secret. */
  getOrganization: async (orgId: number): Promise<ByokOrganizationDetail> =>
    parseOrganizationDetail(await fetchJsonWithAuth<unknown>(`${ADMIN}/organizations/${orgId}/byok`)),

  updateOrganization: async (orgId: number, patch: ByokSettingsPatch): Promise<unknown> => {
    if (patch.fee_bps !== undefined) {
      if (!Number.isInteger(patch.fee_bps) || patch.fee_bps < 0 || patch.fee_bps > MAX_FEE_BPS) {
        throw new Error("The platform fee must be between 0% and 100%.");
      }
    }
    return fetchJsonWithAuth<unknown>(`${ADMIN}/organizations/${orgId}/byok`, {
      method: "PUT",
      body: JSON.stringify(patch),
    });
  },

  /** Remove one of the organization's stored keys; works while BYOK is off. */
  deleteCredential: async (orgId: number, credentialId: string): Promise<unknown> =>
    fetchJsonWithAuth<unknown>(`${ADMIN}/organizations/${orgId}/byok/credentials/${encodeURIComponent(credentialId)}`, {
      method: "DELETE",
    }),
};
