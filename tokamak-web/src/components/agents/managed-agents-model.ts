import type { BreakdownRow, ToolReport } from "@tokamak/analytics";
import { clientLabel, parseNumber } from "@tokamak/analytics";
import { ApiError } from "@/lib/api-client";
import type { AgentCaptureMode, AgentEvent, ListAgentsResponse, ManagedAgent } from "@/services/agent-service";
import type { CaptureMode } from "@/services/capture-service";
import type { OrgTeam } from "@/services/admin-service";

// Pure helpers for the managed Agents page. No React, no fetch,
// so each rule is unit-tested on its own.

/** Managed agents have sa_… ids; anything else on /agents/$id is a personal-key label. */
export function isManagedAgentId(id: string): boolean {
  return /^sa_[0-9a-f]{8,}$/.test(id);
}

export const AGENT_NAME_PATTERN = /^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$/;

/** Client-side mirror of auth's serviceaccount.NormalizeName. Returns an error message or null. */
export function agentNameError(raw: string): string | null {
  const name = raw.trim().toLowerCase();
  if (name.length < 3 || name.length > 40) return "Use 3 to 40 characters.";
  if (!AGENT_NAME_PATTERN.test(name) || name.includes("--")) {
    return "Use lowercase letters, numbers and single dashes, starting and ending with a letter or number.";
  }
  return null;
}

export const KEY_EXPIRY_OPTIONS = [
  { days: 30, label: "In 30 days" },
  { days: 90, label: "In 90 days" },
  { days: 365, label: "In 1 year" },
] as const;

/** Readable message for an agent API refusal. */
export function agentErrorMessage(error: unknown): string {
  if (error instanceof ApiError) {
    switch (error.code) {
      case "name_taken":
        return "An agent with this name already exists in this organization. Pick another name.";
      case "invalid_name":
        return "Use 3 to 40 lowercase letters, numbers or dashes for the name.";
      case "invalid_description":
        return "Keep the purpose to 280 characters or fewer.";
      case "team_not_in_organization":
        return "That team is not in this organization. Pick another team.";
      case "permission_denied":
        return "Only organization owners and admins, or the owning team's owners and admins, can change this agent.";
      case "agent_unavailable":
        return "This agent is disabled. Enable it before creating a key.";
      case "revision_stale":
        return "Someone else changed this agent. Reload to see the latest version, then try again.";
      case "key_limit":
        return "This agent already holds 10 active keys. Revoke one before creating another.";
      case "issuance_rate":
        return "Too many keys were created in the last minute. Wait a moment and try again.";
      case "agent_not_found":
        return "This agent no longer exists in this organization.";
      case "invalid_expiry":
        return "Choose an expiry between 1 day and 1 year.";
      case "invalid_capture_mode":
        return "Choose Follow organization, Metadata only or Off for data capture.";
    }
    if (error.status === 403) return "You do not have access to agents in this organization.";
    if (error.message) return error.message;
  }
  return error instanceof Error && error.message ? error.message : "The request failed. Try again.";
}

/**
 * What the caller may do with agents, as the server reports it on the list.
 * Authority follows the agent's owner: org owners/admins reach the
 * organization and every team; a team's owners/admins reach that team only.
 */
export interface AgentAccess {
  /** Create an agent somewhere. */
  canCreate: boolean;
  /** Create organization-owned agents and manage every agent. */
  canManageOrg: boolean;
  /** Below org standing: the teams whose agents the caller creates and manages. */
  teamIds: number[];
}

export const NO_AGENT_ACCESS: AgentAccess = { canCreate: false, canManageOrg: false, teamIds: [] };

export function agentAccess(list: Pick<ListAgentsResponse, "can_manage" | "can_manage_org_agents" | "manageable_team_ids"> | null | undefined): AgentAccess {
  if (!list) return NO_AGENT_ACCESS;
  return { canCreate: list.can_manage, canManageOrg: list.can_manage_org_agents, teamIds: list.manageable_team_ids ?? [] };
}

/** The owners the New agent form may offer: the organization only to org owners/admins, teams only where the caller reaches. */
export function ownerChoices(teams: OrgTeam[] | null | undefined, access: AgentAccess): { org: boolean; teams: OrgTeam[] } {
  const all = teams ?? [];
  return {
    org: access.canManageOrg,
    teams: access.canManageOrg ? all : all.filter((t) => access.teamIds.includes(t.internal_id)),
  };
}

/**
 * Which usage surface the caller may read for one agent: the organization's
 * (org usage administrators, every agent) or, for a team's owner/admin, that
 * team's (its own agents only). null = no figures.
 */
export function usageReach(agent: Pick<ManagedAgent, "team_id">, orgUsage: boolean, teamIds: number[]): "org" | "team" | null {
  if (orgUsage) return "org";
  if (agent.team_id && teamIds.includes(agent.team_id)) return "team";
  return null;
}

/** Who may change this agent, in words. */
export function managedByLabel(agent: Pick<ManagedAgent, "team_id">, ownerName: string): string {
  return agent.team_id
    ? `${ownerName}'s owners and admins, and organization owners and admins`
    : "Organization owners and admins";
}

export interface AgentFilters {
  q: string;
  owner: string; // "all" | "org" | team internal id
  status: string; // "all" | "active" | "disabled"
  /** "all" | "lowered" | an AgentCaptureMode. Absent = all. */
  capture?: string;
}

export function filterAgents(agents: ManagedAgent[], f: AgentFilters): ManagedAgent[] {
  const q = f.q.trim().toLowerCase();
  const capture = f.capture ?? "all";
  return agents.filter((a) => {
    if (q && !a.name.includes(q) && !a.description.toLowerCase().includes(q)) return false;
    if (f.owner === "org" && a.team_id) return false;
    if (f.owner !== "all" && f.owner !== "org" && String(a.team_id ?? "") !== f.owner) return false;
    if (f.status !== "all" && a.status !== f.status) return false;
    if (capture === "lowered" && agentCaptureMode(a) === "inherit") return false;
    if (capture !== "all" && capture !== "lowered" && agentCaptureMode(a) !== capture) return false;
    return true;
  });
}

// ---- data capture --------------------------------------------------------

/** An agent's capture ceiling; a server without the field means inherit. */
export function agentCaptureMode(agent: Pick<ManagedAgent, "capture_mode">): AgentCaptureMode {
  return agent.capture_mode === "off" || agent.capture_mode === "metadata_only" ? agent.capture_mode : "inherit";
}

export const AGENT_CAPTURE_LABEL: Record<AgentCaptureMode, string> = {
  inherit: "Follow organization",
  metadata_only: "Metadata only",
  off: "Off",
};

export const AGENT_CAPTURE_OPTIONS: { value: AgentCaptureMode; hint: string }[] = [
  { value: "inherit", hint: "Recorded the way the organization's data capture is set." },
  { value: "metadata_only", hint: "Model, tokens, cost, timing, status and tags. No prompts or responses are stored." },
  { value: "off", hint: "Nothing about this agent's requests is recorded. Usage and billing still count." },
];

/**
 * What is actually recorded for an agent's requests: the lower of the
 * organization's mode (off when the feature is off or unknown) and the
 * agent's ceiling. Mirrors core's capture.ApplyAgentCap.
 */
export function effectiveCapture(agentMode: AgentCaptureMode, orgMode: CaptureMode | null): CaptureMode {
  if (!orgMode || orgMode === "off" || agentMode === "off") return "off";
  if (agentMode === "metadata_only") return "metadata_only";
  return orgMode;
}

const CAPTURE_RANK: Record<CaptureMode, number> = { off: 0, metadata_only: 1, full: 2 };

/** Whether the agent's ceiling makes it record less than the organization does. */
export function capturesLessThanOrg(agentMode: AgentCaptureMode, orgMode: CaptureMode): boolean {
  return CAPTURE_RANK[effectiveCapture(agentMode, orgMode)] < CAPTURE_RANK[orgMode];
}

/** Whether a new ceiling records less than the current one (the change that warrants a confirmation). */
export function lowersCapture(from: AgentCaptureMode, to: AgentCaptureMode): boolean {
  const rank: Record<AgentCaptureMode, number> = { inherit: 2, metadata_only: 1, off: 0 };
  return rank[to] < rank[from];
}

export interface AgentFigures {
  requests: number;
  tokens: number;
  cost: number;
  lastActiveAt?: string;
}

/** Usage per agent from an organization user breakdown, keyed by agent id. */
export function usageByAgent(agents: ManagedAgent[], rows: BreakdownRow[] | undefined): Map<string, AgentFigures> {
  const out = new Map<string, AgentFigures>();
  if (!rows) return out;
  const byPrincipal = new Map(rows.map((r) => [r.key, r]));
  for (const a of agents) {
    const row = byPrincipal.get(String(a.principal_user_id));
    out.set(a.id, row
      ? { requests: row.request_count, tokens: row.total_tokens, cost: parseNumber(row.estimated_cost_usd), lastActiveAt: row.last_active_at || undefined }
      : { requests: 0, tokens: 0, cost: 0 });
  }
  return out;
}

/**
 * The organization's agents by backing principal: the key token_usage and
 * every member breakdown carry for an agent's requests. Only a listing for
 * the given organization counts, so a late answer for the previous
 * organization never labels this one's rows.
 */
export function agentsByPrincipal(list: Pick<ListAgentsResponse, "organization_id" | "agents"> | null | undefined, orgId: number | null | undefined): Map<string, ManagedAgent> {
  const out = new Map<string, ManagedAgent>();
  if (!list || !orgId || list.organization_id !== orgId) return out;
  for (const a of list.agents) out.set(String(a.principal_user_id), a);
  return out;
}

export function sumFigures(figures: Iterable<AgentFigures>): AgentFigures {
  const total: AgentFigures = { requests: 0, tokens: 0, cost: 0 };
  for (const f of figures) {
    total.requests += f.requests;
    total.tokens += f.tokens;
    total.cost += f.cost;
  }
  return total;
}

/** "Organization" or the owning team's path, e.g. "Platform / Release". */
export function ownerLabel(agent: Pick<ManagedAgent, "team_id">, teams: OrgTeam[] | null | undefined): string {
  if (!agent.team_id) return "Organization";
  const team = teams?.find((t) => t.internal_id === agent.team_id);
  if (!team) return `Team ${agent.team_id}`;
  return team.path_names?.length ? team.path_names.join(" / ") : team.name;
}

export interface ClientSeen {
  client: string;
  label: string;
  requests: number;
  /** Share of the agent's requests in the period, 0–1. */
  share: number;
}

/**
 * The clients observed on an agent's keys, most requests first, from the
 * tools report pinned to its backing principal. An agent declares no
 * runtime: whichever client calls with its key is what shows here. "unknown"
 * is a request whose client sent no recognised name.
 */
export function clientsSeen(report: Pick<ToolReport, "tools" | "totals"> | null | undefined): ClientSeen[] {
  if (!report) return [];
  const total = report.totals.requests || report.tools.reduce((n, t) => n + t.requests, 0);
  return report.tools
    .filter((t) => t.requests > 0)
    .map((t) => ({ client: t.client, label: clientLabel(t.client), requests: t.requests, share: total > 0 ? t.requests / total : 0 }))
    .sort((a, b) => b.requests - a.requests || a.label.localeCompare(b.label));
}

/** Keys expiring within the window, among active keys. */
export function expiringSoon(expiresAt: string, now = Date.now(), days = 14): boolean {
  const t = new Date(expiresAt).getTime();
  return Number.isFinite(t) && t > now && t - now <= days * 86_400_000;
}

/** One sentence for an audit row. */
export function describeAgentEvent(e: AgentEvent): string {
  const who = e.actor_name || "Someone";
  const d = (e.detail ?? {}) as Record<string, unknown>;
  const keyName = typeof d.key_name === "string" ? d.key_name : "";
  switch (e.action) {
    case "service_account.created":
      return `${who} created the agent${typeof d.first_key === "string" && d.first_key ? ` and key ${d.first_key}` : ""}.`;
    case "service_account.updated":
      return `${who} changed the agent's details.`;
    case "service_account.capture_mode_changed": {
      const label = (v: unknown) => AGENT_CAPTURE_LABEL[agentCaptureMode({ capture_mode: v as AgentCaptureMode })];
      return `${who} changed data capture from ${label(d.from)} to ${label(d.to)}.`;
    }
    case "service_account.disabled":
      return `${who} disabled the agent. Its keys stopped working.`;
    case "service_account.enabled":
      return `${who} enabled the agent.`;
    case "service_account.deleted":
      return `${who} deleted the agent and revoked its keys.`;
    case "service_account.key_created":
      return `${who} created key ${keyName || "(unnamed)"}.`;
    case "service_account.key_revoked":
      return `${who} revoked key ${keyName || "(unnamed)"}.`;
    case "service_account.mcp_token_created":
      return `${who} created MCP token ${typeof d.token_name === "string" && d.token_name ? d.token_name : "(unnamed)"}.`;
    case "service_account.mcp_token_revoked":
      return `${who} revoked MCP token ${typeof d.token_name === "string" && d.token_name ? d.token_name : "(unnamed)"}.`;
    default:
      return `${who}: ${e.action}`;
  }
}
