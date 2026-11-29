import { fetchJsonWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

// Agents on service accounts.
//
// An agent is a service account the ACTIVE organization owns, optionally
// inside one team. Every call acts in the server-asserted active organization.
// Reads need org.members.view (every member). Writes follow the agent's owner:
// an organization agent needs org owner/admin (org.agents.manage); a team's
// agent needs that or the team's owner/admin (team.admin at that team). The
// server says what the caller may do (can_manage, can_manage_org_agents,
// manageable_team_ids); the UI follows it. Secrets come back exactly once,
// from the two create calls.

export type AgentStatus = "active" | "disabled";

/**
 * An agent's own data-capture ceiling. It can only lower what
 * the organization's data capture records for this agent's keys: the server
 * enforces it on every request, so no client header or tag raises it.
 */
export type AgentCaptureMode = "inherit" | "metadata_only" | "off";

export interface ManagedAgent {
  id: string;
  name: string;
  description: string;
  team_id?: number;
  status: AgentStatus;
  revision: number;
  active_keys: number;
  last_used_at?: string;
  created_at: string;
  updated_at: string;
  disabled_at?: string;
  created_by: { name?: string; left_organization: boolean };
  /** token_usage.user_id for this agent's requests; usage and the clients seen on its keys filter on it. */
  principal_user_id: number;
  /** The caller may change this agent, its keys and its lifecycle. */
  can_manage: boolean;
  /** Data-capture ceiling; absent from an older server means inherit. */
  capture_mode?: AgentCaptureMode;
}

export type AgentKeyStatus = "active" | "disabled" | "expired" | "revoked";

export interface AgentKey {
  id: string;
  name: string;
  prefix: string;
  suffix: string;
  kind: string;
  status: AgentKeyStatus;
  created_at: string;
  expires_at: string;
  last_used_at?: string;
  revoked_at?: string;
}

export interface AgentEvent {
  occurred_at: string;
  action: string;
  actor_id?: number;
  actor_name?: string;
  detail?: Record<string, unknown>;
}

export interface ListAgentsResponse {
  organization_id: number;
  /** The caller may create an agent somewhere in the organization. */
  can_manage: boolean;
  /** The caller may create organization-owned agents and manage every agent (org owner/admin). */
  can_manage_org_agents: boolean;
  /** Below org standing: the teams whose agents the caller creates and manages (their team.admin teams). */
  manageable_team_ids: number[];
  agents: ManagedAgent[];
}

export interface CreateAgentRequest {
  name: string;
  description?: string;
  team_id?: number;
  capture_mode?: AgentCaptureMode;
  first_key?: { name: string; expires_in_days: number };
}

export interface CreatedAgent {
  agent: ManagedAgent;
  key?: AgentKey;
  secret?: string;
}

export interface UpdateAgentRequest {
  expected_revision: number;
  name?: string;
  description?: string;
  capture_mode?: AgentCaptureMode;
}

const BASE = () => `${TOKAMAK_API_BASE_URL}auth/service-accounts`;
const one = (id: string) => `${BASE()}/${encodeURIComponent(id)}`;

export const agentService = {
  list: (): Promise<ListAgentsResponse> => fetchJsonWithAuth<ListAgentsResponse>(BASE()),

  get: (id: string): Promise<{ agent: ManagedAgent; can_manage: boolean }> =>
    fetchJsonWithAuth<{ agent: ManagedAgent; can_manage: boolean }>(one(id)),

  create: (body: CreateAgentRequest): Promise<CreatedAgent> =>
    fetchJsonWithAuth<CreatedAgent>(BASE(), { method: "POST", body: JSON.stringify(body) }),

  update: async (id: string, body: UpdateAgentRequest): Promise<ManagedAgent> =>
    (await fetchJsonWithAuth<{ agent: ManagedAgent }>(one(id), { method: "PATCH", body: JSON.stringify(body) })).agent,

  setDisabled: async (id: string, disabled: boolean): Promise<ManagedAgent> =>
    (await fetchJsonWithAuth<{ agent: ManagedAgent }>(`${one(id)}/${disabled ? "disable" : "enable"}`, { method: "POST" })).agent,

  remove: async (id: string): Promise<void> => {
    await fetchJsonWithAuth<void>(one(id), { method: "DELETE" });
  },

  listKeys: async (id: string): Promise<AgentKey[]> =>
    (await fetchJsonWithAuth<{ keys: AgentKey[] }>(`${one(id)}/keys`)).keys ?? [],

  createKey: (id: string, body: { name: string; expires_in_days: number }): Promise<{ key: AgentKey; secret: string }> =>
    fetchJsonWithAuth<{ key: AgentKey; secret: string }>(`${one(id)}/keys`, { method: "POST", body: JSON.stringify(body) }),

  revokeKey: async (id: string, keyId: string): Promise<void> => {
    await fetchJsonWithAuth<void>(`${one(id)}/keys/${encodeURIComponent(keyId)}`, { method: "DELETE" });
  },

  activity: async (id: string): Promise<AgentEvent[]> =>
    (await fetchJsonWithAuth<{ events: AgentEvent[] }>(`${one(id)}/activity`)).events ?? [],
};
