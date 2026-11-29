// people-service.ts — the platform People directory and the person page.
//
// Every endpoint here is platform-admin only; the gateway gates the
// /v1/admin/users, /v1/admin/directory and /v1/admin/audit prefixes on
// admin.users.manage before a request reaches core.
//
// Two things the shapes encode, because getting them wrong would be a lie
// rather than a bug:
//
//   * `keys.known` distinguishes "this person has no API keys" from "auth
//     could not be reached". The console renders the second as a dash.
//   * usage figures are METERED — core's own token_usage, the billing
//     authority. They are never blended with client-reported Insights telemetry,
//     which counts something else.
import { fetchJsonWithAuth } from "@/lib/api-client";
import { notifyAdminWriteOccurred } from "@/stores/admin-store";

declare const TOKAMAK_API_BASE_URL: string;

export type ActivityKind =
  | "login"
  | "request"
  | "admin"
  | "session"
  | "membership";

export interface PersonActivity {
  at?: string;
  kind?: ActivityKind | string;
  client?: string;
}

export interface PersonUsage {
  requests: number;
  tokens: number;
  prompt_tokens: number;
  output_tokens: number;
  cost_usd: number;
  active_days: number;
  last_request_at?: string;
}

export interface PersonErrors {
  total: number;
  failed: number;
  rate: number;
  dominant_class?: string;
  dominant_status?: number;
  window_hours: number;
}

export interface PersonMembership {
  organization_id: number;
  public_id?: string;
  name: string;
  slug?: string;
  role?: string;
  is_personal: boolean;
  is_owner: boolean;
  joined_at?: string;
}

export interface PersonKeys {
  total: number;
  live: number;
  last_used_at?: string;
  first_created_at?: string;
  /** False when auth could not be reached — render as unknown, not zero. */
  known: boolean;
}

/** One row of the directory. A superset of the old admin user DTO. */
export interface Person {
  id: string;
  email?: string;
  username?: string;
  name?: string;
  picture?: string;
  object: string;
  is_admin: boolean;
  enabled: boolean;
  created_at: string;
  updated_at: string;
  last_login_at?: string;

  provider?: string;
  last_activity: PersonActivity;
  login_count: number;
  usage: PersonUsage;
  errors: PersonErrors;
  spark?: number[];
  memberships: PersonMembership[];
  keys: PersonKeys;
  live_sessions: number;
  org_count: number;
  primary_org?: string;
  primary_org_role?: string;
  primary_org_is_personal: boolean;
  /**
   * Direct platform-scope roles from auth. null/absent when auth did not
   * answer (render as unknown), [] when the person holds none.
   */
  platform_roles?: string[] | null;
  /** The person's teams in the filtered organization; only with `org_id`. */
  org_teams?: PersonTeamRef[];
  /**
   * Only with `org_id`: whether the person's membership in that organization
   * is disabled, and since when. Disabled members are listed only with
   * `include_disabled`.
   */
  org_disabled?: boolean;
  org_disabled_at?: string | null;
}

export interface PersonTeamRef {
  id: number;
  public_id: string;
  name: string;
  /** Root-first, "Engineering / Research". */
  path: string;
}

/** One team of an organization, names only (the console's Team filter). */
export interface OrgTeamOption {
  id: number;
  public_id: string;
  name: string;
  parent_id?: number;
  archived: boolean;
  path: string;
  depth: number;
}

/** The fields of an organization the Organization filter needs. */
export interface OrgOption {
  id: number;
  public_id: string;
  name: string;
  slug?: string;
  archived?: boolean;
}

export interface PersonListResponse {
  data: Person[];
  total: number;
  window: { start: string; end: string };
}

export interface DirectoryStats {
  total: number;
  active_today: number;
  idle_14d: number;
  never_requested: number;
  never_logged_in: number;
  errors_24h: number;
  /** Absent when auth could not be reached. */
  disabled?: number;
  enabled?: number;
}

export interface PersonApiKey {
  id: string;
  name: string;
  prefix: string;
  suffix: string;
  source: string;
  kind: string;
  is_system: boolean;
  status: string;
  organization_id?: number;
  default_team_id?: number;
  client_name?: string;
  agent_type?: string;
  agent_label?: string;
  agent_id?: string;
  created_at: string;
  expires_at: string;
  last_used_at?: string;
  revoked_at?: string;
  disabled_at?: string;
}

export interface PersonSession {
  id: string;
  created_at: string;
  expires_at: string;
  revoked_at?: string;
  live: boolean;
}

export interface PersonCliLogin {
  id: string;
  client_name?: string;
  status: string;
  approved_at?: string;
  claimed_at?: string;
  expires_at: string;
  created_at: string;
}

export interface PersonLoginEvent {
  at: string;
  method: string;
  provider?: string;
  client_name?: string;
  ip_hash?: string;
  user_agent?: string;
}

export interface PersonSessionsResponse {
  data: PersonSession[];
  live: number;
  cli_logins: PersonCliLogin[];
  /** CLI device rows are swept; an empty list is "none in flight". */
  cli_ephemeral: boolean;
  login_history: PersonLoginEvent[];
}

export interface DayPoint {
  day: string;
  requests: number;
  tokens: number;
  cost_usd: number;
}

export interface NamedCount {
  name: string;
  requests: number;
  tokens: number;
  cost_usd: number;
}

export interface PersonBreakdown {
  by_model: NamedCount[] | null;
  by_client: NamedCount[] | null;
  by_key: NamedCount[] | null;
  peak_hour?: number;
}

export interface PersonDetailResponse {
  user: Person;
  organizations: PersonMembership[];
  auth_organizations: {
    id: number;
    public_id: string;
    name: string;
    slug: string;
    role: string;
    active: boolean;
    is_personal: boolean;
  }[] | null;
  daily: DayPoint[] | null;
  breakdown: PersonBreakdown;
  window: { start: string; end: string };
  /** When login history started being kept. Absent means never. */
  login_history_from?: string;
}

export interface PersonUsageResponse {
  usage: PersonUsage;
  errors: PersonErrors;
  daily: DayPoint[] | null;
  breakdown: PersonBreakdown;
  basis: "metered";
  window: { start: string; end: string };
}

export interface ActivityEvent {
  at: string;
  kind: ActivityKind | string;
  title: string;
  detail?: string;
  severity?: "info" | "error";
  count?: number;
  ref?: Record<string, string>;
}

export interface ActivityResponse {
  data: ActivityEvent[];
  total: number;
  window: { start: string; end: string };
}

export interface AuditEntry {
  id: string;
  at: string;
  admin_user_id?: string;
  admin_email?: string;
  action: string;
  resource_type?: string;
  resource_id?: string;
  status_code?: number;
  error_message?: string;
  ip_address?: string;
  user_agent?: string;
}

export interface PersonListParams {
  limit?: number;
  offset?: number;
  search?: string;
  enabled?: boolean;
  /** One of the activity filters the backend can answer exactly. */
  activity?: string;
  /** Organization id or public id. */
  orgId?: number | string;
  /** Team id or public id; requires orgId. */
  teamId?: number | string;
  /** With teamId: include sub-teams. */
  includeDescendants?: boolean;
  /** owner, admin, billing_admin, member. */
  orgRoles?: string[];
  /** Platform role names and/or "none". */
  platformRoles?: string[];
  /** With orgId: also list members disabled in that organization. */
  includeDisabled?: boolean;
  personalOnly?: boolean;
  sort?: string;
  /** "7d" | "30d" | "90d" */
  window?: string;
  ids?: number[];
}

function qs(params: Record<string, unknown>): string {
  const query = new URLSearchParams();
  Object.entries(params).forEach(([key, value]) => {
    if (value === undefined || value === null || value === "") return;
    query.append(key, String(value));
  });
  const s = query.toString();
  return s ? `?${s}` : "";
}

export const peopleService = {
  list: async (params: PersonListParams = {}): Promise<PersonListResponse> => {
    const query = qs({
      limit: params.limit,
      offset: params.offset,
      search: params.search,
      enabled: params.enabled,
      activity: params.activity,
      org_id: params.orgId,
      team_id: params.orgId !== undefined ? params.teamId : undefined,
      include_descendants:
        params.orgId !== undefined && params.teamId !== undefined && params.includeDescendants
          ? "true"
          : undefined,
      org_role: params.orgRoles?.length ? params.orgRoles.join(",") : undefined,
      platform_role: params.platformRoles?.length ? params.platformRoles.join(",") : undefined,
      include_disabled: params.orgId !== undefined && params.includeDisabled ? "true" : undefined,
      personal_only: params.personalOnly ? "1" : undefined,
      sort: params.sort,
      window: params.window,
      ids: params.ids?.length ? params.ids.join(",") : undefined,
    });
    return fetchJsonWithAuth<PersonListResponse>(
      `${TOKAMAK_API_BASE_URL}v1/admin/users${query}`,
    );
  },

  /** Organizations for the Organization filter, by name/slug/public id. */
  searchOrganizations: async (search: string, limit = 20): Promise<OrgOption[]> => {
    const res = await fetchJsonWithAuth<{ data: OrgOption[] }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/organizations${qs({ search: search.trim(), limit })}`,
    );
    return res.data ?? [];
  },

  /** An organization's teams (names only) for the Team filter. */
  orgTeams: async (orgRef: string | number): Promise<OrgTeamOption[]> => {
    const res = await fetchJsonWithAuth<{ data: OrgTeamOption[] }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/organizations/${encodeURIComponent(String(orgRef))}/teams`,
    );
    return res.data ?? [];
  },

  /** Platform-scope role names from auth's catalog, for the Platform role filter. */
  platformRoles: async (): Promise<string[]> => {
    const res = await fetchJsonWithAuth<{ data: string[] }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/directory/platform-roles`,
    );
    return res.data ?? [];
  },

  stats: async (): Promise<DirectoryStats> => {
    return fetchJsonWithAuth<DirectoryStats>(
      `${TOKAMAK_API_BASE_URL}v1/admin/directory/stats`,
    );
  },

  detail: async (userId: string, window?: string): Promise<PersonDetailResponse> => {
    return fetchJsonWithAuth<PersonDetailResponse>(
      `${TOKAMAK_API_BASE_URL}v1/admin/users/${userId}${qs({ window })}`,
    );
  },

  apiKeys: async (userId: string): Promise<{ data: PersonApiKey[]; total: number }> => {
    return fetchJsonWithAuth<{ data: PersonApiKey[]; total: number }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/users/${userId}/api-keys`,
    );
  },

  sessions: async (userId: string, window?: string): Promise<PersonSessionsResponse> => {
    return fetchJsonWithAuth<PersonSessionsResponse>(
      `${TOKAMAK_API_BASE_URL}v1/admin/users/${userId}/sessions${qs({ window })}`,
    );
  },

  revokeSessions: async (userId: string): Promise<{ revoked: number }> => {
    const res = await fetchJsonWithAuth<{ revoked: number }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/users/${userId}/sessions/revoke`,
      { method: "POST" },
    );
    notifyAdminWriteOccurred();
    return res;
  },

  usage: async (userId: string, window?: string): Promise<PersonUsageResponse> => {
    return fetchJsonWithAuth<PersonUsageResponse>(
      `${TOKAMAK_API_BASE_URL}v1/admin/users/${userId}/usage${qs({ window })}`,
    );
  },

  activity: async (
    userId: string,
    options: { window?: string; kinds?: string[]; limit?: number } = {},
  ): Promise<ActivityResponse> => {
    return fetchJsonWithAuth<ActivityResponse>(
      `${TOKAMAK_API_BASE_URL}v1/admin/users/${userId}/activity${qs({
        window: options.window,
        kinds: options.kinds?.length ? options.kinds.join(",") : undefined,
        limit: options.limit,
      })}`,
    );
  },

  audit: async (
    params: {
      actor?: string;
      action?: string;
      resourceType?: string;
      resourceId?: string;
      limit?: number;
      offset?: number;
    } = {},
  ): Promise<{ data: AuditEntry[]; total: number }> => {
    return fetchJsonWithAuth<{ data: AuditEntry[]; total: number }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/audit${qs({
        actor: params.actor,
        action: params.action,
        resource_type: params.resourceType,
        resource_id: params.resourceId,
        limit: params.limit,
        offset: params.offset,
      })}`,
    );
  },
};
