import { ApiError, fetchJsonWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

/**
 * Connected applications: an application such as example-app
 * signs people in through the realm with its own client and asks auth
 * whether they may enter it in an organization. An organization admin
 * enables it and issues it directory tokens; each member decides whether it
 * may act for them on the MCP resource (a delegation).
 */
export interface OrganizationApplication {
  id: string;
  name: string;
  client_id: string;
  enabled: boolean;
  enabled_at?: string;
}

export interface DirectoryToken {
  id: string;
  application_id: string;
  name: string;
  created_by_name?: string;
  created_at: string;
  expires_at: string;
  revoked_at?: string;
  last_used_at?: string;
  status: "active" | "expired" | "revoked";
}

export interface OrganizationApplications {
  organization_id: number;
  applications: OrganizationApplication[];
  directory_tokens: DirectoryToken[];
  max_active_directory_tokens: number;
  eligibility_endpoint: string;
  directory_endpoint: string;
}

export type DelegationScope = "tokamak.usage.read" | "tokamak.insights.read";
export const DELEGATION_SCOPES: readonly DelegationScope[] = ["tokamak.usage.read", "tokamak.insights.read"];

export interface Delegation {
  id: string;
  organization_id: string;
  application_id: string;
  scopes: DelegationScope[];
  created_at: string;
  expires_at: string;
  revoked_at?: string;
  status: "active" | "expired" | "revoked";
}

export interface AvailableApplication {
  organization_id: string;
  organization_name: string;
  application_id: string;
  application_name: string;
}

export interface Delegations {
  delegations: Delegation[];
  available: AvailableApplication[];
  scopes: DelegationScope[];
  max_days: number;
  default_days: number;
}

const base = `${TOKAMAK_API_BASE_URL}auth/apps`;
const crossed = "The response belongs to a different organization. Reload before continuing.";

function validOrganizationId(id: number): number {
  if (!Number.isSafeInteger(id) || id <= 0) throw new Error("Select an organization first.");
  return id;
}

/** applicationsErrorMessage turns an auth refusal into a sentence. */
export function applicationsErrorMessage(error: unknown): string {
  if (error instanceof ApiError) {
    switch (error.code) {
      case "applications_unavailable":
        return "No applications are registered on this deployment.";
      case "application_not_enabled":
        return "The application is not enabled for this organization.";
      case "token_limit":
        return "This organization already holds the maximum number of active directory tokens for the application. Revoke one first.";
      case "not_a_member":
        return "You are not an active member of that organization.";
      case "permission_denied":
        return "Only an organization admin can do this.";
      case "not_found":
        return "It no longer exists or was already revoked.";
    }
  }
  return error instanceof Error && error.message ? error.message : "Something went wrong.";
}

export const applicationsService = {
  async organization(organizationId: number): Promise<OrganizationApplications> {
    const result = await fetchJsonWithAuth<OrganizationApplications>(`${base}/organization?organization_id=${validOrganizationId(organizationId)}`);
    if (result.organization_id !== organizationId) throw new Error(crossed);
    return { ...result, applications: result.applications ?? [], directory_tokens: result.directory_tokens ?? [] };
  },
  async setEnabled(organizationId: number, applicationId: string, enabled: boolean): Promise<OrganizationApplications> {
    const result = await fetchJsonWithAuth<OrganizationApplications>(`${base}/organization`, {
      method: "PUT", body: JSON.stringify({ organization_id: validOrganizationId(organizationId), application_id: applicationId, enabled }),
    });
    if (result.organization_id !== organizationId) throw new Error(crossed);
    return { ...result, applications: result.applications ?? [], directory_tokens: result.directory_tokens ?? [] };
  },
  createDirectoryToken: (organizationId: number, body: { application_id: string; name: string; expires_in_days: number }) =>
    fetchJsonWithAuth<{ token: DirectoryToken; secret: string }>(`${base}/directory-tokens`, {
      method: "POST", body: JSON.stringify({ organization_id: validOrganizationId(organizationId), ...body }),
    }),
  revokeDirectoryToken: (organizationId: number, tokenId: string) =>
    fetchJsonWithAuth<void>(`${base}/directory-tokens/${encodeURIComponent(tokenId)}?organization_id=${validOrganizationId(organizationId)}`, { method: "DELETE" }),
  delegations: () => fetchJsonWithAuth<Delegations>(`${base}/delegations`),
  createDelegation: (body: { organization_id: string; application_id: string; scopes: DelegationScope[]; expires_in_days: number }) =>
    fetchJsonWithAuth<{ delegation: Delegation }>(`${base}/delegations`, { method: "POST", body: JSON.stringify(body) }),
  revokeDelegation: (id: string) => fetchJsonWithAuth<void>(`${base}/delegations/${encodeURIComponent(id)}`, { method: "DELETE" }),
};
