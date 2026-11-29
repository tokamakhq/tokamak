import { fetchJsonWithAuth, fetchWithAuth, ApiError } from "@/lib/api-client";

// Guardrails, organization side: the active organization's content policies
// (flag, mask, cloak or block PII and secrets), which API keys carry their own
// policy, the matches feed, the sandbox and the organization's settings. Every
// route sits on the org-admin surface (`/v1/admin/active-org/guardrails*` and
// `…/guardrail-settings*`, gated org.admin) and answers `{ "data": … }`; the
// events list carries `next_cursor` next to it and the settings read carries
// `cloak_available`. Mutating routes answer 403 `feature_disabled` while the
// platform operator has the `guardrails` feature off, 400 `invalid_guardrail`
// with the reason for a policy the engine refuses, and 409 `version_conflict`
// when the policy changed since it was read.
//
// Matched values only ever travel in the sandbox answer and, when the
// organization turned on content logging, an event's redacted `sample`.

declare const TOKAMAK_API_BASE_URL: string;

const ADMIN = `${TOKAMAK_API_BASE_URL}v1/admin/active-org`;
const GUARDRAILS = `${ADMIN}/guardrails`;
const SETTINGS = `${ADMIN}/guardrail-settings`;

export type GuardrailAction = "flag" | "mask" | "cloak" | "block";
export type GuardrailStage = "input" | "output" | "both";
export type GuardrailRuleType = "secrets" | "pii" | "keyword" | "regex" | "max_chars" | "prompt_injection";
export type GuardrailEnforcement = "enforce" | "flag_only" | "off";
export type GuardrailBlockScope = "whole_request" | "latest_turn";
export type GuardrailSegments = "untrusted" | "all";
export type GuardrailTestFormat = "text" | "chat" | "messages" | "responses";

export interface GuardrailCustomEntity {
  name: string;
  pattern: string;
  checksum?: "" | "luhn";
  mask_with?: string;
}

export interface GuardrailRule {
  id: string;
  name?: string;
  type: GuardrailRuleType;
  stage: GuardrailStage;
  action: GuardrailAction;
  enabled: boolean;
  entities?: string[];
  entity_actions?: Record<string, GuardrailAction>;
  custom?: GuardrailCustomEntity[];
  threshold?: number;
  exclude?: string[];
  words?: string[];
  whole_word?: boolean;
  patterns?: string[];
  mask_with?: string;
  limit?: number;
  segments?: GuardrailSegments;
  block_scope?: GuardrailBlockScope;
}

export interface GuardrailPolicy {
  /** grd_… */
  id: string;
  name: string;
  description: string;
  enabled: boolean;
  is_default: boolean;
  rules: GuardrailRule[];
  /** Realtime and file transcription, whose audio cannot be screened, are
   * served to the keys this policy applies to only when true. Absent from
   * servers older than the field: treated as false. */
  allow_unscreened_voice?: boolean;
  version: number;
  created_by: string;
  updated_by: string;
  created_at: string;
  updated_at: string;
}

export interface GuardrailPolicySummary extends GuardrailPolicy {
  bound_keys: number;
  matches_7d: number;
  rules_count: number;
}

export interface GuardrailDayCount {
  day: string;
  block: number;
  mask: number;
  cloak: number;
  flag: number;
}

export interface GuardrailRuleCount {
  policy: string;
  rule_id: string;
  entity: string;
  count: number;
}

export interface GuardrailStats {
  days: number;
  total: number;
  by_action: Record<string, number>;
  by_stage: Record<string, number>;
  daily: GuardrailDayCount[];
  top_rules: GuardrailRuleCount[];
  blocked_requests: number;
  false_positives: number;
  /** Matches per policy public id. */
  per_policy: Record<string, number>;
}

export interface GuardrailOverview {
  /** The platform operator switched `guardrails` on for this organization. */
  feature_enabled: boolean;
  enforcement: GuardrailEnforcement;
  cloak_available: boolean;
  policies: GuardrailPolicySummary[];
  stats?: GuardrailStats;
}

export interface GuardrailRuleTypeMeta {
  type: GuardrailRuleType;
  label: string;
  actions: GuardrailAction[];
  stages: GuardrailStage[];
}

export interface GuardrailEntityMeta {
  key: string;
  label: string;
  check: string;
  cloakable: boolean;
  needs_context: boolean;
  tag: string;
}

export interface GuardrailPreset {
  key: string;
  name: string;
  description: string;
  policy: GuardrailPolicy;
}

export interface GuardrailMeta {
  rule_types: GuardrailRuleTypeMeta[];
  entities: GuardrailEntityMeta[];
  secret_rules: number;
  presets: GuardrailPreset[];
  ruleset_version: string;
  cloak_available: boolean;
  limits: Record<string, number>;
}

export interface GuardrailPolicyInput {
  name: string;
  description: string;
  enabled: boolean;
  is_default: boolean;
  rules: GuardrailRule[];
  allow_unscreened_voice: boolean;
}

export interface GuardrailPolicyUpdate extends GuardrailPolicyInput {
  /** The version the edit started from; a stale one answers 409 version_conflict. */
  version: number;
  note?: string;
}

export interface GuardrailPolicyVersion {
  version: number;
  name: string;
  enabled: boolean;
  rules: GuardrailRule[];
  allow_unscreened_voice?: boolean;
  changed_by: string;
  changed_at: string;
  change_note?: string;
}

export interface GuardrailTestMatch {
  rule_id: string;
  rule_type: GuardrailRuleType;
  entity: string;
  action: GuardrailAction;
  stage: GuardrailStage;
  path: string;
  start: number;
  end: number;
  score: number;
  value: string;
  replacement?: string;
}

export interface GuardrailTestResult {
  action: "none" | GuardrailAction;
  matches: GuardrailTestMatch[];
  output: string;
  /** The refusal body (JSON text) a blocked request answers. */
  refusal?: string;
  truncated: boolean;
  elapsed_us: number;
}

export interface GuardrailTestRequest {
  policy_id?: string;
  policy?: Partial<GuardrailPolicyInput> & { rules: GuardrailRule[] };
  format: GuardrailTestFormat;
  input: string;
}

export interface GuardrailBinding {
  api_key_id: string;
  key_name: string;
  policy_id: string;
  policy_name: string;
  bound_by: string;
  bound_at: string;
}

export interface GuardrailEvent {
  id: string;
  execution_id?: string;
  api_key_id?: string;
  user_id?: string;
  client?: string;
  policy: string;
  policy_version: number;
  ruleset_version: string;
  rule_id: string;
  rule_type: GuardrailRuleType;
  entity: string;
  stage: GuardrailStage;
  action: GuardrailAction;
  match_count: number;
  path?: string;
  route: string;
  model?: string;
  score: number;
  sample?: string;
  false_positive: boolean;
  false_positive_by?: string;
  false_positive_at?: string;
  created_at: string;
}

export interface GuardrailEventQuery {
  days?: number;
  policy_id?: string;
  action?: GuardrailAction | "";
  stage?: GuardrailStage | "";
  api_key_id?: string;
  rule_id?: string;
  /** The cursor a previous page answered. */
  before?: string;
  limit?: number;
}

export interface GuardrailEventPage {
  events: GuardrailEvent[];
  nextCursor: string | null;
}

export type GuardrailFailMode = "open" | "closed";
export type GuardrailOnTruncate = "allow" | "block";

export interface GuardrailSettings {
  fail_mode: GuardrailFailMode;
  log_matched_content: boolean;
  retention_days: number;
  max_scan_bytes: number;
  on_truncate: GuardrailOnTruncate;
  cloak_key_version: number;
  cloak_key_rotated_at: string;
  updated_by: string;
  updated_at: string;
}

export type GuardrailSettingsInput = Pick<GuardrailSettings, "fail_mode" | "log_matched_content" | "retention_days" | "max_scan_bytes" | "on_truncate">;

export interface GuardrailSettingsView {
  settings: GuardrailSettings;
  cloak_available: boolean;
}

/** `?days=7&action=block`, dropping unset and empty values. */
export function eventQuery(q: GuardrailEventQuery): string {
  const out = new URLSearchParams();
  for (const [k, v] of Object.entries(q)) {
    if (v === undefined || v === null || v === "") continue;
    out.set(k, String(v));
  }
  const s = out.toString();
  return s ? `?${s}` : "";
}

/** "guardrail-matches-20261002.csv" from Content-Disposition, else the fallback. */
export function downloadName(disposition: string | null, fallback: string): string {
  const m = disposition ? /filename="?([^";]+)"?/i.exec(disposition) : null;
  return m?.[1] ?? fallback;
}

/** True for the 409 a stale policy edit answers. */
export function isVersionConflict(err: unknown): boolean {
  return err instanceof ApiError && (err.code === "version_conflict" || err.status === 409);
}

/** True for the 403 every write answers while the platform operator has the feature off. */
export function isFeatureDisabled(err: unknown): boolean {
  return err instanceof ApiError && err.code === "feature_disabled";
}

const seg = (s: string) => encodeURIComponent(s);
const json = (method: string, body?: unknown) => ({ method, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) });

async function data<T>(url: string, init?: { method: string; body?: string }): Promise<T> {
  const res = await fetchJsonWithAuth<{ data: T } | undefined>(url, init);
  return res?.data as T;
}

async function none(url: string, init: { method: string; body?: string }): Promise<void> {
  await fetchJsonWithAuth<void>(url, init);
}

export const guardrailService = {
  overview: async (): Promise<GuardrailOverview> => {
    const ov = await data<GuardrailOverview>(GUARDRAILS);
    return { ...ov, policies: ov?.policies ?? [] };
  },
  meta: async (): Promise<GuardrailMeta> => {
    const m = await data<GuardrailMeta>(`${GUARDRAILS}/meta`);
    return { ...m, rule_types: m?.rule_types ?? [], entities: m?.entities ?? [], presets: m?.presets ?? [], limits: m?.limits ?? {} };
  },
  get: (policyId: string) => data<GuardrailPolicy>(`${GUARDRAILS}/${seg(policyId)}`),
  create: (input: GuardrailPolicyInput) => data<GuardrailPolicy>(GUARDRAILS, json("POST", input)),
  update: (policyId: string, input: GuardrailPolicyUpdate) => data<GuardrailPolicy>(`${GUARDRAILS}/${seg(policyId)}`, json("PUT", input)),
  remove: (policyId: string) => none(`${GUARDRAILS}/${seg(policyId)}`, json("DELETE")),
  makeDefault: (policyId: string) => none(`${GUARDRAILS}/${seg(policyId)}/default`, json("POST")),
  history: async (policyId: string): Promise<GuardrailPolicyVersion[]> =>
    (await data<GuardrailPolicyVersion[] | null>(`${GUARDRAILS}/${seg(policyId)}/history`)) ?? [],
  revert: (policyId: string, version: number) => data<GuardrailPolicy>(`${GUARDRAILS}/${seg(policyId)}/revert`, json("POST", { version })),
  test: async (req: GuardrailTestRequest): Promise<GuardrailTestResult> => {
    const res = await data<GuardrailTestResult>(`${GUARDRAILS}/test`, json("POST", req));
    return { ...res, matches: res?.matches ?? [] };
  },

  bindings: async (): Promise<GuardrailBinding[]> => (await data<GuardrailBinding[] | null>(`${GUARDRAILS}/bindings`)) ?? [],
  bind: (apiKeyId: string, policyId: string, keyName: string) =>
    none(`${GUARDRAILS}/bindings/${seg(apiKeyId)}`, json("PUT", { policy_id: policyId, key_name: keyName })),
  unbind: (apiKeyId: string) => none(`${GUARDRAILS}/bindings/${seg(apiKeyId)}`, json("DELETE")),

  events: async (q: GuardrailEventQuery): Promise<GuardrailEventPage> => {
    const res = await fetchJsonWithAuth<{ data: GuardrailEvent[] | null; next_cursor?: string }>(`${GUARDRAILS}/events${eventQuery(q)}`);
    const events = res?.data ?? [];
    // A short page is the last one, whatever cursor came with it.
    const full = q.limit === undefined || events.length >= q.limit;
    return { events, nextCursor: res?.next_cursor && events.length && full ? res.next_cursor : null };
  },
  stats: (days: number) => data<GuardrailStats>(`${GUARDRAILS}/events/stats?days=${days}`),
  /** The CSV export of the filtered matches, as a file. */
  exportEvents: async (q: Omit<GuardrailEventQuery, "before" | "limit">): Promise<{ blob: Blob; filename: string }> => {
    const res = await fetchWithAuth(`${GUARDRAILS}/events/export${eventQuery(q)}`, { headers: { Accept: "text/csv" } });
    if (!res.ok) {
      let message = `Export failed (${res.status})`;
      let code = "";
      try {
        const body = (await res.json()) as { error?: string; message?: string; code?: string };
        message = body.error || body.message || message;
        code = body.code ?? "";
      } catch {
        // keep the status message
      }
      throw new ApiError(res.status, message, code);
    }
    const blob = await res.blob();
    const day = new Date().toISOString().slice(0, 10).replace(/-/g, "");
    return { blob, filename: downloadName(res.headers.get("Content-Disposition"), `guardrail-matches-${day}.csv`) };
  },
  markFalsePositive: (eventId: string) => none(`${GUARDRAILS}/events/${seg(eventId)}/false-positive`, json("POST")),
  unmarkFalsePositive: (eventId: string) => none(`${GUARDRAILS}/events/${seg(eventId)}/false-positive`, json("DELETE")),

  settings: async (): Promise<GuardrailSettingsView> => {
    const res = await fetchJsonWithAuth<{ data: GuardrailSettings; cloak_available?: boolean }>(SETTINGS);
    return { settings: res.data, cloak_available: res.cloak_available === true };
  },
  saveSettings: (input: GuardrailSettingsInput) => data<GuardrailSettings>(SETTINGS, json("PUT", input)),
  rotateCloakKey: () => data<GuardrailSettings>(`${SETTINGS}/rotate-cloak-key`, json("POST")),
};
