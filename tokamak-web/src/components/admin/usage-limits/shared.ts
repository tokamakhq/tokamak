import type { ComponentType } from "react";
import { activeMembersOnly } from "@/components/admin/people-model";
import { Bot, Building2, User } from "lucide-react";
import {
  organizationActiveService,
  userManagementService,
} from "@/services/admin-service";
import type { BudgetTarget } from "@/services/usage-limits-service";

// Shared helpers for the usage-limit management surfaces (platform, org).
// Extracted from the original usage-limits-management.tsx so the form,
// table, and windows panel can be composed per surface.

export type ScopeTargetOption = {
  value: string;
  label: string;
  description?: string;
  searchText: string;
};

export type ScopeLabelMap = Map<string, string>;

/** Labels for every subject key a budget workspace can show. Agents are
 * targets as `agent:<id>`, but a per-member budget meters an agent's spend on
 * its principal as `user:<id>`; without the second key those windows read as
 * a former member. A real member's label always wins. */
export function targetLabels(targets: readonly BudgetTarget[]): ScopeLabelMap {
  const labels: ScopeLabelMap = new Map(
    targets.map((t) => [`${t.scope_kind}:${t.id}`, t.name]),
  );
  for (const t of targets) {
    if (t.scope_kind === "agent" && !labels.has(`user:${t.id}`))
      labels.set(`user:${t.id}`, t.name);
  }
  return labels;
}

/** Per-member subject keys that belong to agents, not people. */
export function agentSubjectKeys(targets: readonly BudgetTarget[]): Set<string> {
  const members = new Set(
    targets.filter((t) => t.scope_kind === "user").map((t) => t.id),
  );
  return new Set(
    targets
      .filter((t) => t.scope_kind === "agent" && !members.has(t.id))
      .map((t) => `user:${t.id}`),
  );
}

export type ScopeTargetLoader = (
  scopeKind: UsageLimitScopeKind,
  query: string,
) => Promise<ScopeTargetOption[]>;

export const scopeKindLabels: Record<UsageLimitScopeKind, string> = {
  platform: "Platform",
  organization: "Organization",
  user: "Member",
  team: "Team",
  agent: "Agent",
};

/** The request-tag shape core accepts (usagemeta.NormalizeTag). */
export const TAG_SHAPE = /^[a-z0-9][a-z0-9._:/@-]{0,63}$/;
/** The part of a tag before ":" that a per-tag agent budget keys on. */
export const TAG_KEY_SHAPE = /^[a-z0-9][a-z0-9._/@-]{0,31}$/;

export function splitTags(raw: string): string[] {
  return [
    ...new Set(
      raw
        .split(",")
        .map((t) => t.trim().toLowerCase())
        .filter(Boolean),
    ),
  ].sort();
}

export function normalizeTagKey(raw: string): string {
  return raw.trim().toLowerCase().replace(/:$/, "");
}

/** "Agent · tier:guest · each user:" style summary of an agent budget's tag rule. */
export function tagRuleLabel(policy: UsageLimitPolicy): string {
  if (policy.scope_kind !== "agent") return "";
  const parts: string[] = [];
  if (policy.tag_match?.length) parts.push(`tagged ${policy.tag_match.join(" + ")}`);
  if (policy.allocation === "per_tag" && policy.tag_key)
    parts.push(`each ${policy.tag_key}: value separately`);
  return parts.join(" · ");
}

/** A budget period row's subject: "shared", "user:<id>" or, for an agent's
 * per-tag budget, "tag:<key>:<value>". */
export function subjectLabel(key: string, labels: ScopeLabelMap): string {
  if (key.startsWith("tag:")) return key.slice(4);
  return (
    labels.get(key) ??
    (key.startsWith("user:")
      ? key === "user:0"
        ? "Service accounts"
        : `Former member #${key.slice(5)}`
      : key)
  );
}

export function parseOptionalNumber(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (trimmed === "") return undefined;
  const value = Number(trimmed);
  return Number.isFinite(value) ? value : undefined;
}

export function parseOptionalInteger(raw: string): number | undefined {
  const value = parseOptionalNumber(raw);
  if (value === undefined) return undefined;
  return Math.trunc(value);
}

export function positiveIntegerString(
  value: string | number | null | undefined,
): string | null {
  if (value === null || value === undefined) return null;
  const raw = String(value).trim();
  if (!/^\d+$/.test(raw)) return null;
  const parsed = Number(raw);
  return Number.isSafeInteger(parsed) && parsed > 0 ? String(parsed) : null;
}

export function amountNumber(
  value: string | number | undefined | null,
): number {
  if (value === undefined || value === null) return 0;
  const parsed = typeof value === "number" ? value : Number(value);
  return Number.isFinite(parsed) ? parsed : 0;
}

export function formatCurrency(
  value: string | number | undefined | null,
  precision = 4,
): string {
  const amount = amountNumber(value);
  const minimum = 10 ** -precision;
  if (amount > 0 && amount < minimum) return `<$${minimum.toFixed(precision)}`;
  return new Intl.NumberFormat("en-US", {
    style: "currency",
    currency: "USD",
    maximumFractionDigits: precision,
  }).format(amount);
}

export function formatCount(value: number | undefined | null): string {
  return new Intl.NumberFormat("en-US").format(value ?? 0);
}

export function formatReset(value?: string): string {
  if (!value) return "No active window";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "No active window";
  return new Intl.DateTimeFormat("en-US", {
    hour: "numeric",
    minute: "2-digit",
    month: "short",
    day: "numeric",
  }).format(date);
}

/** A period boundary in the budget's own zone, e.g. "29 Sep, 00:00 (Asia/Ho_Chi_Minh)":
 * a reset is a local midnight there, whatever the reader's browser zone is. */
export function formatInZone(value: string | undefined | null, timeZone?: string): string {
  if (!value) return "—";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "—";
  const zone = timeZone || "UTC";
  const text = new Intl.DateTimeFormat("en-GB", {
    timeZone: zone,
    day: "numeric",
    month: "short",
    hour: "2-digit",
    minute: "2-digit",
    hourCycle: "h23",
  }).format(date);
  return zone === Intl.DateTimeFormat().resolvedOptions().timeZone ? text : `${text} (${zone})`;
}

/** Humanizes a rolling-window length: 18000 -> "5h", 90 -> "90s". */
export function formatWindow(
  seconds: number,
  kind?: UsageLimitWindowKind,
): string {
  // No zone suffix: callers such as the effective-limits preview know the
  // kind but not the budget's time zone, so naming one would be a guess.
  if (kind === "calendar_month") return "calendar month";
  if (kind === "calendar_week") return "calendar week";
  if (kind === "calendar_quarter") return "calendar quarter";
  if (kind === "calendar_year") return "calendar year";
  if (kind === "rolling") return "rolling period";
  if (kind === "date_range") return "date range";
  if (seconds === 86400) return "24 hours";
  if (seconds % 86400 === 0) return `${seconds / 86400} days`;
  if (seconds % 3600 === 0) return `${seconds / 3600} hours`;
  if (seconds % 60 === 0) return `${seconds / 60} minutes`;
  return `${seconds} seconds`;
}

/** A budget's period in words, with its zone: "rolling 7 days
 * (Asia/Ho_Chi_Minh)", "calendar month (UTC)", "1 Oct 2026 – 31 Dec 2026". A
 * date range names its first and last day in the budget's zone; ends_at is the
 * exclusive midnight after the last day. */
export function formatPeriod(policy: {
  window_kind?: UsageLimitWindowKind;
  window_seconds: number;
  rolling_days?: number | null;
  starts_at?: string | null;
  ends_at?: string | null;
  time_zone?: string;
}): string {
  const zone = policy.time_zone || "UTC";
  switch (policy.window_kind) {
    case "rolling":
      return `rolling ${policy.rolling_days ?? 0} days (${zone})`;
    case "calendar_week":
      return `calendar week, Monday start (${zone})`;
    case "calendar_month":
      return `calendar month (${zone})`;
    case "calendar_quarter":
      return `calendar quarter (${zone})`;
    case "calendar_year":
      return `calendar year (${zone})`;
    case "date_range": {
      const day = (v: number | null) =>
        v === null || Number.isNaN(v)
          ? "?"
          : new Intl.DateTimeFormat("en-GB", {
              timeZone: zone,
              day: "numeric",
              month: "short",
              year: "numeric",
            }).format(new Date(v));
      const start = policy.starts_at ? new Date(policy.starts_at).getTime() : null;
      const last = policy.ends_at ? new Date(policy.ends_at).getTime() - 1 : null;
      return `${day(start)} – ${day(last)}`;
    }
    default:
      return formatWindow(policy.window_seconds, policy.window_kind);
  }
}

/** The models a budget counts, for tables and summaries. */
export function modelSetLabel(policy: UsageLimitPolicy): string {
  const set = [...(policy.model_patterns ?? []), ...(policy.model_ids ?? [])];
  if (set.length) return set.join(", ");
  return policy.model ?? "All models";
}

export function formatDimensionLimit(
  dimension: UsageLimitDimension,
  limit: string | number,
): string {
  switch (dimension) {
    case "usd":
      return formatCurrency(limit, 6);
    case "requests":
      return `${formatCount(amountNumber(limit))} req`;
    default:
      return `${formatCount(amountNumber(limit))} tok`;
  }
}

export function scopeLabelKey(
  scopeKind: UsageLimitScopeKind,
  scopeID: string | number | null | undefined,
): string | null {
  const id = positiveIntegerString(scopeID);
  return id ? `${scopeKind}:${id}` : null;
}

export function policyScope(
  policy: UsageLimitPolicy,
  scopeLabels?: ScopeLabelMap,
): string {
  if (policy.scope_kind === "platform") return "Platform";
  const key = scopeLabelKey(policy.scope_kind, policy.scope_id);
  const label = key ? scopeLabels?.get(key) : undefined;
  if (label) return label;
  return `${scopeKindLabels[policy.scope_kind]} ${policy.scope_id ?? ""}`.trim();
}

export function filterLabel(policy: UsageLimitPolicy): string {
  const set = [...(policy.model_patterns ?? []), ...(policy.model_ids ?? [])];
  const parts = [
    policy.provider,
    set.length ? set.join(", ") : policy.model,
    policy.source,
  ].filter(Boolean);
  return parts.length ? parts.join(" / ") : "All traffic";
}

export function limitLabel(policy: UsageLimitPolicy): string {
  const parts = [];
  if (policy.limit_usd !== undefined && policy.limit_usd !== null) {
    parts.push(formatCurrency(policy.limit_usd, 6));
  }
  if (policy.limit_requests !== undefined && policy.limit_requests !== null) {
    parts.push(`${formatCount(policy.limit_requests)} req`);
  }
  if (
    policy.limit_total_tokens !== undefined &&
    policy.limit_total_tokens !== null
  ) {
    parts.push(`${formatCount(policy.limit_total_tokens)} tok`);
  }
  return parts.join(" / ");
}

export function decisionProgress(decision?: UsageLimitDecision): {
  label: string;
  percent: number;
  used: string;
  limit: string;
} {
  if (!decision) {
    return { label: "No window", percent: 0, used: "-", limit: "-" };
  }
  const costLimit = amountNumber(decision.limit.cost_usd);
  if (costLimit > 0) {
    const used =
      amountNumber(decision.used.cost_usd) +
      amountNumber(decision.reserved.cost_usd);
    return {
      label: "Cost",
      percent: Math.min(100, (used / costLimit) * 100),
      used: formatCurrency(used),
      limit: formatCurrency(costLimit),
    };
  }
  const tokenLimit = decision.limit.total_tokens ?? 0;
  if (tokenLimit > 0) {
    const used =
      (decision.used.total_tokens ?? 0) + (decision.reserved.total_tokens ?? 0);
    return {
      label: "Tokens",
      percent: Math.min(100, (used / tokenLimit) * 100),
      used: formatCount(used),
      limit: formatCount(tokenLimit),
    };
  }
  const requestLimit = decision.limit.requests ?? 0;
  if (requestLimit > 0) {
    const used =
      (decision.used.requests ?? 0) + (decision.reserved.requests ?? 0);
    return {
      label: "Requests",
      percent: Math.min(100, (used / requestLimit) * 100),
      used: formatCount(used),
      limit: formatCount(requestLimit),
    };
  }
  return { label: "No limit", percent: 0, used: "-", limit: "-" };
}

// ---------------------------------------------------------------------------
// Scope target options + loaders
// ---------------------------------------------------------------------------

export function scopeTargetPlaceholder(scopeKind: UsageLimitScopeKind): string {
  switch (scopeKind) {
    case "organization":
      return "Search organizations by ID";
    case "user":
      return "Search users by ID, name, email";
    default:
      return "Not needed";
  }
}

function normalizeSearch(value: string): string {
  return value.trim().toLowerCase();
}

export function filterScopeTargetOptions(
  options: ScopeTargetOption[],
  query: string,
): ScopeTargetOption[] {
  const normalized = normalizeSearch(query);
  if (!normalized) return options;
  return options.filter((option) => option.searchText.includes(normalized));
}

function compareScopeTargetOptions(
  a: ScopeTargetOption,
  b: ScopeTargetOption,
): number {
  return a.label.localeCompare(b.label);
}

export function makeScopeTargetOption(
  value: string | number | null | undefined,
  label: string,
  parts: Array<string | number | null | undefined> = [],
): ScopeTargetOption | null {
  const numericValue = positiveIntegerString(value);
  if (!numericValue) return null;
  const description = parts
    .map((part) => (part === null || part === undefined ? "" : String(part)))
    .map((part) => part.trim())
    .filter(Boolean)
    .join(" / ");
  const searchable = [numericValue, label, description]
    .filter(Boolean)
    .join(" ")
    .toLowerCase();
  return {
    value: numericValue,
    label: label || `#${numericValue}`,
    description,
    searchText: searchable,
  };
}

export function userTargetOption(user: UserProfile): ScopeTargetOption | null {
  const nameParts = [user.first_name, user.last_name]
    .map((part) => part?.trim() ?? "")
    .filter(Boolean)
    .join(" ");
  const label =
    user.email?.trim() ||
    user.name?.trim() ||
    nameParts ||
    user.username?.trim() ||
    `User ${user.id}`;
  return makeScopeTargetOption(user.id, label, [
    `ID ${user.id}`,
    user.name,
    nameParts,
    user.email,
    user.username,
  ]);
}

function memberTargetOption(
  member: OrganizationMember,
): ScopeTargetOption | null {
  const label =
    member.email?.trim() || member.name?.trim() || `User ${member.user_id}`;
  return makeScopeTargetOption(member.user_id, label, [
    `ID ${member.user_id}`,
    member.name,
    member.email,
    member.role,
  ]);
}

async function loadUserTargetOptions(
  query: string,
): Promise<ScopeTargetOption[]> {
  const trimmedQuery = query.trim();
  const userPages = await Promise.all([
    userManagementService.listUsers({
      limit: 25,
      offset: 0,
      search: trimmedQuery || undefined,
    }),
    ...(positiveIntegerString(trimmedQuery)
      ? [
          userManagementService.listUsers({
            ids: [Number(trimmedQuery)],
          }),
        ]
      : []),
  ]);
  const usersByID = new Map<string, UserProfile>();
  for (const page of userPages) {
    for (const user of page.data ?? []) {
      usersByID.set(user.id, user);
    }
  }
  return filterScopeTargetOptions(
    Array.from(usersByID.values())
      .map(userTargetOption)
      .filter((option): option is ScopeTargetOption => option != null)
      .sort(compareScopeTargetOptions),
    query,
  );
}

async function loadOrganizationTargetOptions(
  callerOrganizationID: number | undefined,
  query: string,
): Promise<ScopeTargetOption[]> {
  const optionsByID = new Map<string, ScopeTargetOption>();
  const callerID = positiveIntegerString(callerOrganizationID);
  if (callerID) {
    const option = makeScopeTargetOption(callerID, "Current organization", [
      `ID ${callerID}`,
    ]);
    if (option) optionsByID.set(option.value, option);
  }

  try {
    const res = await organizationActiveService.listMembers();
    for (const member of res.data ?? []) {
      const id = positiveIntegerString(member.organization_id);
      if (!id || optionsByID.has(id)) continue;
      const option = makeScopeTargetOption(id, `Organization ${id}`, [
        `ID ${id}`,
      ]);
      if (option) optionsByID.set(option.value, option);
    }
  } catch (error) {
    if (optionsByID.size === 0) {
      throw error;
    }
  }

  return filterScopeTargetOptions(
    Array.from(optionsByID.values()).sort(compareScopeTargetOptions),
    query,
  );
}

async function loadOrgMemberTargetOptions(
  query: string,
): Promise<ScopeTargetOption[]> {
  const res = await organizationActiveService.listMembers();
  // A member disabled in this organization is not offered for a new
  // limit; the owner and admins receive those rows on the roster.
  return filterScopeTargetOptions(
    activeMembersOnly(res.data ?? [])
      .map(memberTargetOption)
      .filter((option): option is ScopeTargetOption => option != null)
      .sort(compareScopeTargetOptions),
    query,
  );
}

/** Platform admins pick any org or any user. */
export function platformScopeTargetLoader(
  callerOrganizationID: number | undefined,
): ScopeTargetLoader {
  return async (scopeKind, query) => {
    switch (scopeKind) {
      case "organization":
        return loadOrganizationTargetOptions(callerOrganizationID, query);
      case "user":
        return loadUserTargetOptions(query);
      default:
        return [];
    }
  };
}

/** Org admins pick their org and its members. */
export function orgScopeTargetLoader(
  callerOrganizationID: number | undefined,
): ScopeTargetLoader {
  return async (scopeKind, query) => {
    switch (scopeKind) {
      case "organization": {
        const option = makeScopeTargetOption(
          positiveIntegerString(callerOrganizationID),
          "Current organization",
          [`ID ${callerOrganizationID ?? ""}`],
        );
        return option ? filterScopeTargetOptions([option], query) : [];
      }
      case "user":
        return loadOrgMemberTargetOptions(query);
      default:
        return [];
    }
  };
}

// ---------------------------------------------------------------------------
// Templates
// ---------------------------------------------------------------------------

export type UsageLimitTemplate = {
  id: string;
  label: string;
  badge: string;
  icon: ComponentType<{ className?: string }>;
  scopeKinds: UsageLimitScopeKind[];
  values: Partial<PolicyFormValuesShape>;
};

/** Mirror of the zod form values; declared here to avoid a cycle with
 * policy-form-schema.ts. */
export type PolicyFormValuesShape = {
  scope_kind: UsageLimitScopeKind;
  scope_id: string;
  allocation: UsageLimitAllocation;
  window_kind: UsageLimitWindowKind;
  window_seconds: string;
  rolling_days: string;
  /** yyyy-mm-dd; the range covers whole days in the budget's zone. */
  starts_on: string;
  ends_on: string;
  time_zone: string;
  model_ids: string[];
  model_patterns: string[];
  alert_thresholds: number[];
  name: string;
  limit_usd: string;
  limit_requests: string;
  limit_total_tokens: string;
  provider: string;
  model: string;
  source: string;
  exclude_org_key: boolean;
  enabled: boolean;
  enforcement_mode: UsageLimitEnforcementMode;
  description: string;
  tag_match: string;
  tag_key: string;
};

export const defaultFormValues: PolicyFormValuesShape = {
  scope_kind: "platform",
  scope_id: "",
  allocation: "shared",
  window_kind: "fixed",
  window_seconds: "86400",
  rolling_days: "7",
  starts_on: "",
  ends_on: "",
  time_zone: "UTC",
  model_ids: [],
  model_patterns: [],
  alert_thresholds: [50, 80, 100],
  name: "",
  limit_usd: "",
  limit_requests: "",
  limit_total_tokens: "",
  provider: "",
  model: "",
  source: "any",
  exclude_org_key: false,
  enabled: true,
  enforcement_mode: "observe",
  description: "",
  tag_match: "",
  tag_key: "",
};

export const usageLimitTemplates: UsageLimitTemplate[] = [
  {
    id: "platform-budget",
    label: "Platform budget",
    badge: "All traffic",
    icon: Building2,
    scopeKinds: ["platform"],
    values: {
      scope_kind: "platform",
      allocation: "shared",
      limit_usd: "250",
      description: "Platform 5-hour shared budget",
    },
  },
  {
    id: "anthropic-session",
    label: "Claude-style session",
    badge: "Anthropic",
    icon: Bot,
    scopeKinds: ["platform", "organization", "user"],
    values: {
      scope_kind: "user",
      allocation: "per_user",
      limit_usd: "25",
      limit_requests: "45",
      provider: "anthropic",
      description: "Anthropic 5-hour per-user session",
    },
  },
  {
    id: "user-override",
    label: "User override",
    badge: "Individual",
    icon: User,
    scopeKinds: ["platform", "organization", "user"],
    values: {
      scope_kind: "user",
      allocation: "per_user",
      limit_usd: "10",
      description: "User 5-hour override",
    },
  },
];

/** Templates whose target scope a surface may create policies for. */
export function templatesForScopes(
  allowedScopes: UsageLimitScopeKind[],
): UsageLimitTemplate[] {
  return usageLimitTemplates.filter((template) =>
    allowedScopes.includes(
      (template.values.scope_kind ?? "platform") as UsageLimitScopeKind,
    ),
  );
}

export function formPreviewPolicy(
  form: PolicyFormValuesShape,
): UsageLimitPolicy {
  return {
    id: 0,
    scope_kind: form.scope_kind,
    scope_id:
      form.scope_kind === "platform"
        ? null
        : (parseOptionalInteger(form.scope_id) ?? null),
    allocation: form.allocation,
    window_kind: form.window_kind,
    window_seconds: windowSecondsFor(form),
    ...periodFields(form),
    time_zone: form.time_zone,
    model_ids: form.model_ids,
    model_patterns: form.model_patterns,
    alert_thresholds: form.alert_thresholds,
    name: form.name.trim() || null,
    limit_usd: form.limit_usd.trim() || null,
    limit_requests: parseOptionalInteger(form.limit_requests) ?? null,
    limit_total_tokens: parseOptionalInteger(form.limit_total_tokens) ?? null,
    provider: form.provider.trim() || null,
    model: form.model.trim() || null,
    source: form.source === "any" ? null : form.source,
    exclude_org_key: form.exclude_org_key,
    enabled: form.enabled,
    enforcement_mode: form.enforcement_mode,
    description: form.description.trim() || null,
    ...tagFields(form),
  };
}

/** Tag fields exist only on agent budgets; every other scope sends none. */
function tagFields(form: PolicyFormValuesShape): Pick<UsageLimitPolicy, "tag_match" | "tag_key" | "alert_thresholds"> {
  if (form.scope_kind !== "agent") return {};
  const perTag = form.allocation === "per_tag";
  return {
    tag_match: splitTags(form.tag_match),
    tag_key: perTag ? normalizeTagKey(form.tag_key) || null : null,
    // A per-tag allowance never alerts (core skips it); do not store
    // thresholds that would read as if it did.
    ...(perTag ? { alert_thresholds: [] } : {}),
  };
}

export function toPayload(
  form: PolicyFormValuesShape,
): UsageLimitPolicyPayload {
  const scopeID =
    form.scope_kind === "platform"
      ? undefined
      : parseOptionalInteger(form.scope_id);
  const limitUsd = form.limit_usd.trim() || undefined;
  return {
    scope_kind: form.scope_kind,
    scope_id: scopeID,
    allocation: form.allocation,
    window_kind: form.window_kind,
    window_seconds: windowSecondsFor(form),
    ...periodFields(form),
    time_zone: form.time_zone,
    model_ids: form.model_ids,
    model_patterns: form.model_patterns,
    alert_thresholds: form.alert_thresholds,
    name: form.name.trim() || null,
    limit_usd: limitUsd,
    limit_requests: parseOptionalInteger(form.limit_requests),
    limit_total_tokens: parseOptionalInteger(form.limit_total_tokens),
    provider: form.provider.trim() || undefined,
    model: form.model.trim() || undefined,
    source: form.source === "any" ? undefined : form.source,
    exclude_org_key: form.exclude_org_key,
    enabled: form.enabled,
    enforcement_mode: form.enforcement_mode,
    description: form.description.trim() || undefined,
    ...tagFields(form),
  };
}

/** Midnight of a yyyy-mm-dd day in an IANA zone, as an RFC 3339 instant. */
export function zonedMidnight(day: string, timeZone: string): string | null {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(day);
  if (!m) return null;
  const utc = Date.UTC(Number(m[1]), Number(m[2]) - 1, Number(m[3]));
  // The zone's offset at that instant, then corrected once for a DST change
  // between the guess and the real local midnight.
  const offset = (at: number) => {
    const parts = new Intl.DateTimeFormat("en-US", {
      timeZone,
      hourCycle: "h23",
      year: "numeric",
      month: "2-digit",
      day: "2-digit",
      hour: "2-digit",
      minute: "2-digit",
      second: "2-digit",
    }).formatToParts(new Date(at));
    const get = (t: string) => Number(parts.find((p) => p.type === t)?.value);
    const local = Date.UTC(get("year"), get("month") - 1, get("day"), get("hour"), get("minute"), get("second"));
    return local - at;
  };
  let at = utc - offset(utc);
  at = utc - offset(at);
  return new Date(at).toISOString();
}

/** The calendar day after a yyyy-mm-dd day ("" for anything else). */
export function nextDay(day: string): string {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(day);
  if (!m) return "";
  const d = new Date(Date.UTC(Number(m[1]), Number(m[2]) - 1, Number(m[3]) + 1));
  return d.toISOString().slice(0, 10);
}

/** yyyy-mm-dd of an instant in an IANA zone. */
export function zonedDay(instant: string | null | undefined, timeZone: string): string {
  if (!instant) return "";
  const d = new Date(instant);
  if (Number.isNaN(d.getTime())) return "";
  return new Intl.DateTimeFormat("en-CA", { timeZone, year: "numeric", month: "2-digit", day: "2-digit" }).format(d);
}

/** The last day of a date range, in its zone: ends_at is the exclusive
 * midnight after that day ("" when ends_at is missing or unparsable). */
export function lastDayOf(endsAt: string | null | undefined, timeZone: string): string {
  if (!endsAt) return "";
  const end = new Date(endsAt).getTime();
  if (Number.isNaN(end)) return "";
  return zonedDay(new Date(end - 1).toISOString(), timeZone);
}

/** MaxWindowSeconds on the server: one year of 366 days. */
export const MAX_WINDOW_SECONDS = 31622400;

/** The window_seconds to send. The server checks it on every kind (positive,
 * at most a year), but only a fixed duration uses it, and only then is the
 * input shown and validated. For any other kind a leftover or cleared value is
 * replaced by the default, so a hidden field can never fail the save. */
export function windowSecondsFor(form: Pick<PolicyFormValuesShape, "window_kind" | "window_seconds">): number {
  const seconds = parseOptionalInteger(form.window_seconds);
  if (seconds === undefined || seconds <= 0 || seconds > MAX_WINDOW_SECONDS) return 18000;
  return seconds;
}

/** The period fields that belong to the chosen kind; the server refuses any
 * other kind's field, so the rest are sent as null. */
export function periodFields(form: PolicyFormValuesShape): {
  rolling_days: number | null;
  starts_at: string | null;
  ends_at: string | null;
} {
  const zone = form.time_zone || "UTC";
  return {
    rolling_days:
      form.window_kind === "rolling"
        ? (parseOptionalInteger(form.rolling_days) ?? null)
        : null,
    starts_at:
      form.window_kind === "date_range" ? zonedMidnight(form.starts_on, zone) : null,
    // The range is half-open on the server, so the last day is included by
    // sending the midnight that ends it, not the one that starts it.
    ends_at:
      form.window_kind === "date_range" ? zonedMidnight(nextDay(form.ends_on), zone) : null,
  };
}

/** Common IANA zones for the budget form; the organization's own default and
 * the browser's zone are added when missing. */
export const commonTimeZones = [
  "UTC",
  "Asia/Ho_Chi_Minh",
  "Asia/Singapore",
  "Asia/Tokyo",
  "Asia/Kolkata",
  "Australia/Sydney",
  "Europe/London",
  "Europe/Berlin",
  "America/New_York",
  "America/Chicago",
  "America/Los_Angeles",
];
