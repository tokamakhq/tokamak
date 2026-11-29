import { fetchJsonWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

export const MCP_OUTCOMES = ["success", "denied", "invalid", "not_found", "rate_limited", "cancelled", "timeout", "error", "panic"] as const;
export type McpOutcome = (typeof MCP_OUTCOMES)[number];
export type McpActivityScope = "self" | "organization";
export interface McpActivityFilter { hours: 24 | 168 | 720; outcome: McpOutcome | ""; cursor?: string }
export interface McpActivityRecord {
  id: string; actor_id: string; created_at: string; request_id: string; grant_id: string; trace_id: string;
  http_method: string; http_status: number; mcp_method: string; tool: string; outcome: McpOutcome; duration_ms: number;
}
export interface McpActivityPage {
  organization_id: number; scope: McpActivityScope; since: string; retention_days: number;
  summary: { requests: number; successful: number; denied: number; failed: number; average_duration_ms: number; p95_duration_ms: number };
  records: McpActivityRecord[]; next_cursor?: string;
}

export const mcpActivityService = {
  async read(organizationId: number, scope: McpActivityScope, filter: McpActivityFilter): Promise<McpActivityPage> {
    if (!Number.isSafeInteger(organizationId) || organizationId <= 0) throw new Error("Select an organization first.");
    const query = new URLSearchParams({ organization_id: String(organizationId), hours: String(filter.hours) });
    if (filter.outcome) query.set("outcome", filter.outcome);
    if (filter.cursor) query.set("cursor", filter.cursor);
    const path = scope === "organization" ? "v1/admin/active-org/mcp-activity" : "v1/me/mcp-activity";
    const page = await fetchJsonWithAuth<McpActivityPage>(`${TOKAMAK_API_BASE_URL}${path}?${query}`);
    if (page.organization_id !== organizationId || page.scope !== scope || !Array.isArray(page.records)) {
      throw new Error("MCP activity belongs to a different organization or scope. Refresh before continuing.");
    }
    return page;
  },
};
