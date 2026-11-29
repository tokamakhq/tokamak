import type { ComponentType } from "react";
import { Bot, Building2, User } from "lucide-react";
import {
  organizationActiveService,
  userManagementService,
} from "@/services/admin-service";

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

export type ScopeTargetLoader = (
  scopeKind: UsageLimitScopeKind,
  query: string,
) => Promise<ScopeTargetOption[]>;

export const scopeKindLabels: Record<UsageLimitScopeKind, string> = {
  platform: "Platform",
  organization: "Organization",
  user: "User",
  team: "Team",
};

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
): string {
  return new Intl.NumberFormat("en-US", {
    style: "currency",
    currency: "USD",
    maximumFractionDigits: 4,
  }).format(amountNumber(value));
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

/** Humanizes a rolling-window length: 18000 -> "5h", 90 -> "90s". */
export function formatWindow(
  seconds: number,
  kind?: "fixed" | "calendar_month",
): string {
  if (kind === "calendar_month") return "calendar month (UTC)";
  if (seconds % 3600 === 0) return `${seconds / 3600}h`;
  if (seconds % 60 === 0) return `${seconds / 60}m`;
  return `${seconds}s`;
}

export function formatDimensionLimit(
  dimension: UsageLimitDimension,
  limit: string | number,
): string {
  switch (dimension) {
    case "usd":
      return formatCurrency(limit);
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
  // The platform list also carries scopes this console does not edit (an
  // organization's agent budgets); name them by their kind.
  const kind = (scopeKindLabels as Record<string, string>)[policy.scope_kind] ?? policy.scope_kind;
  return `${kind} ${policy.scope_id ?? ""}`.trim();
}

export function filterLabel(policy: UsageLimitPolicy): string {
  const parts = [policy.provider, policy.model, policy.source].filter(Boolean);
  return parts.length ? parts.join(" / ") : "All traffic";
}

export function limitLabel(policy: UsageLimitPolicy): string {
  const parts = [];
  if (policy.limit_usd !== undefined && policy.limit_usd !== null) {
    parts.push(formatCurrency(policy.limit_usd));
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
  return filterScopeTargetOptions(
    (res.data ?? [])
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
  window_seconds: string;
  limit_usd: string;
  limit_requests: string;
  limit_total_tokens: string;
  provider: string;
  model: string;
  source: "any" | "proxy" | "otlp";
  enabled: boolean;
  enforcement_mode: UsageLimitEnforcementMode;
  description: string;
};

export const defaultFormValues: PolicyFormValuesShape = {
  scope_kind: "platform",
  scope_id: "",
  allocation: "shared",
  window_seconds: "18000",
  limit_usd: "",
  limit_requests: "",
  limit_total_tokens: "",
  provider: "",
  model: "",
  source: "any",
  enabled: true,
  enforcement_mode: "observe",
  description: "",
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
    window_seconds: parseOptionalInteger(form.window_seconds) ?? 18000,
    limit_usd: form.limit_usd.trim() || null,
    limit_requests: parseOptionalInteger(form.limit_requests) ?? null,
    limit_total_tokens: parseOptionalInteger(form.limit_total_tokens) ?? null,
    provider: form.provider.trim() || null,
    model: form.model.trim() || null,
    source: form.source === "any" ? null : form.source,
    enabled: form.enabled,
    enforcement_mode: form.enforcement_mode,
    description: form.description.trim() || null,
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
    window_seconds: parseOptionalInteger(form.window_seconds) ?? 18000,
    limit_usd: limitUsd,
    limit_requests: parseOptionalInteger(form.limit_requests),
    limit_total_tokens: parseOptionalInteger(form.limit_total_tokens),
    provider: form.provider.trim() || undefined,
    model: form.model.trim() || undefined,
    source: form.source === "any" ? undefined : form.source,
    enabled: form.enabled,
    enforcement_mode: form.enforcement_mode,
    description: form.description.trim() || undefined,
  };
}
