import { fetchJsonWithAuth } from "@/lib/api-client";
import { rbacService, snapshotCan } from "@/services/rbac-service";

declare const TOKAMAK_API_BASE_URL: string;

export interface ConsoleTeam {
  internal_id: number;
  organization_id: number;
  name: string;
  archived: boolean;
  path_names: string[];
}

export interface TeamSpend {
  key: string;
  label: string;
  estimated_cost_usd: string;
  request_count: number;
}

export interface OrganizationTeams {
  teams: ConsoleTeam[];
  spend: TeamSpend[] | null;
  spendTotal: number;
  spendError?: string;
}

export async function loadOrganizationTeams(organizationId: number, signal: AbortSignal): Promise<OrganizationTeams> {
  const [memberships, permissions] = await Promise.all([
    fetchJsonWithAuth<{ data: { id: number; active: boolean }[] }>(`${TOKAMAK_API_BASE_URL}v1/me/organizations`, { signal }),
    rbacService.myPermissions(),
  ]);
  if (!memberships.data.some((org) => org.id === organizationId && org.active)) {
    throw new Error("Select this organization in the customer workspace first. Platform standing does not grant team access.");
  }
  if (!snapshotCan(permissions, "org", organizationId, "org.members.view")) {
    throw new Error("Team visibility requires org.members.view in this organization.");
  }
  const directory = await fetchJsonWithAuth<{ organization_id: number; data: ConsoleTeam[] }>(`${TOKAMAK_API_BASE_URL}v1/admin/active-org/teams?include_archived=true`, { signal });
  if (directory.organization_id !== organizationId || directory.data.some((team) => team.organization_id !== organizationId)) {
    throw new Error("Organization context changed or the server lacks scope confirmation. Refresh before viewing teams.");
  }
  let spend: TeamSpend[] | null = null;
  let spendTotal = 0;
  let spendError: string | undefined;
  if (snapshotCan(permissions, "org", organizationId, "org.usage_limits.manage")) {
    const end = new Date();
    const start = new Date(end.getTime() - 30 * 86400000);
    const query = new URLSearchParams({ by: "team", sort: "cost", limit: "100", start_date: start.toISOString(), end_date: end.toISOString() });
    try {
      const breakdown = await fetchJsonWithAuth<{ organization_id: number; rows: TeamSpend[]; total: number }>(`${TOKAMAK_API_BASE_URL}v1/admin/active-org/usage/analytics/breakdown?${query}`, { signal });
      if (breakdown.organization_id !== organizationId) throw new Error("Organization context changed. Refresh before viewing spend.");
      spend = breakdown.rows;
      spendTotal = breakdown.total;
    } catch {
      signal.throwIfAborted();
      spendError = "Spend unavailable or organization context changed. Refresh teams to retry.";
    }
  }
  return { teams: directory.data, spend, spendTotal, ...(spendError ? { spendError } : {}) };
}
