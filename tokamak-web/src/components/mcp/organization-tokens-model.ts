import { ApiError } from "@/lib/api-client";
import { applicationsService } from "@/services/applications-service";
import type { OrganizationMcpScope } from "@/services/mcp-service";

export const MCP_TOKEN_SCOPE_LABEL: Record<OrganizationMcpScope, string> = {
  "tokamak.usage.read": "Usage analytics — the organization's and each member's requests, tokens and usage cost",
  "tokamak.insights.read": "Insights — the organization's and each member's activity and coding sessions",
};

export const MCP_TOKEN_EXPIRY_OPTIONS = [
  { days: 30, label: "In 30 days" },
  { days: 90, label: "In 90 days" },
  { days: 365, label: "In 1 year" },
] as const;

export function mcpTokenScopeSummary(scopes: readonly OrganizationMcpScope[]): string {
  return scopes.map((scope) => (scope === "tokamak.usage.read" ? "Usage" : "Insights")).join(" · ");
}

/** Only the explicit no-registry capability turns a failed load into an empty binding list.
 * Keep this inside useLoaded's request so stale results retain its generation guard.
 * Other application consumers must still receive the original API refusal.
 */
export async function loadMcpApplications(organizationId: number) {
  try {
    const result = await applicationsService.organization(organizationId);
    return result.applications.filter((app) => app.enabled);
  } catch (error) {
    if (error instanceof ApiError && error.status === 404 && error.code === "applications_unavailable") return [];
    throw error;
  }
}

/** Fail closed until applications are known and the issuer chose a binding. */
export function mcpApplicationSelectionError(
  apps: { loading: boolean; error: string | null; data: readonly { id: string }[] | null },
  application: string,
): string | null {
  if (apps.loading || apps.error || apps.data === null) return "Load connected applications successfully before creating a token.";
  if (application === "none") return null;
  if (!application) return "Choose an application or explicitly choose organization-only access.";
  if (!apps.data.some((app) => app.id === application)) return "That application is no longer enabled. Reload and choose again.";
  return null;
}

/** Readable message for an MCP token refusal. */
export function mcpTokenErrorMessage(error: unknown): string {
  if (error instanceof ApiError) {
    switch (error.code) {
      case "mcp_disabled":
        return "MCP is turned off for this organization. Turn it on above before creating a token.";
      case "mcp_unavailable":
        return "This deployment has no MCP endpoint configured.";
      case "token_limit":
        return "This organization already holds the maximum number of active MCP tokens. Revoke one before creating another.";
      case "permission_denied":
        return "Only organization admins manage MCP tokens, and a token can only hold access you hold yourself.";
      case "organization_unavailable":
        return "This organization is archived or no longer exists.";
      case "token_not_found":
        return "That token no longer exists or was already revoked.";
      case "invalid_scopes":
        return "Choose usage, insights or both.";
      case "invalid_expiry":
        return "Choose an expiry between 1 day and 1 year.";
      case "invalid_name":
        return "Give the token a name of up to 64 characters.";
    }
  }
  return error instanceof Error && error.message ? error.message : "The MCP token request failed.";
}

/** Who an MCP access record was made by, for the activity table. */
export interface McpTokenLabels {
  /** The organization's MCP principal: every token's calls made without a member. */
  principalUserId?: string;
  /** Token names by token id (an access record's grant_id). */
  names: Readonly<Record<string, string>>;
}

export function mcpActorLabel(record: { actor_id: string | number; grant_id?: string | null }, userId: string, tokens?: McpTokenLabels): string {
  const actor = String(record.actor_id);
  if (actor === userId) return "You";
  const name = record.grant_id ? tokens?.names[record.grant_id] : undefined;
  if (tokens?.principalUserId && actor === tokens.principalUserId) return name ? `Token ${name}` : "Organization token";
  if (name) return `User ${actor} via token ${name}`;
  return `User ${actor}`;
}
