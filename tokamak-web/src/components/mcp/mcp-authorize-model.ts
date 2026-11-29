import type { McpConfiguration, McpScope } from "@/services/mcp-service";
import type { UserOrganization } from "@/services/organization-service";

// The consent page's decisions, as plain functions so tests exercise the
// shipped rules (the web app's Vitest renders static markup, no effects).

export const MCP_SCOPE_LABELS: Record<McpScope, string> = {
  "tokamak.usage.read": "Usage analytics — requests, tokens and usage cost",
  "tokamak.insights.read": "Insights — activity and coding sessions",
  "tokamak.insights.summaries.read": "Generated summaries — potentially sensitive content",
};

/**
 * defaultMcpOrganization picks the organization a connection binds to. A
 * client that named one gets exactly that one (or none, when the member does
 * not belong to it). Otherwise: the member's personal organization, then the
 * browser's active one, then the first membership.
 */
export function defaultMcpOrganization(organizations: readonly UserOrganization[], requested: number | null, activeId: number | null | undefined): number | null {
  if (requested !== null) return organizations.some((organization) => organization.id === requested) ? requested : null;
  return organizations.find((organization) => organization.is_personal)?.id
    ?? organizations.find((organization) => organization.id === activeId)?.id
    ?? organizations.find((organization) => organization.active)?.id
    ?? organizations[0]?.id
    ?? null;
}

/** Summaries are opt-in: every requested scope except them starts checked. */
export function initialMcpConsent(scope: string): McpScope[] {
  return scope.split(" ").filter((entry) => entry !== "tokamak.insights.summaries.read") as McpScope[];
}

/** toggleMcpConsent keeps summaries tied to insights. */
export function toggleMcpConsent(consent: readonly McpScope[], scope: McpScope, checked: boolean): McpScope[] {
  if (checked) return consent.includes(scope) ? [...consent] : [...consent, scope];
  return consent.filter((entry) => entry !== scope && !(scope === "tokamak.insights.read" && entry === "tokamak.insights.summaries.read"));
}

export interface McpRedirectTarget {
  /** host[:port] the browser returns to after the decision. */
  host: string;
  /** An app on this computer (http loopback), not a website. */
  loopback: boolean;
}

export function mcpRedirectTarget(redirectUri: string): McpRedirectTarget {
  const url = new URL(redirectUri);
  return { host: url.host, loopback: url.protocol === "http:" && ["127.0.0.1", "localhost", "[::1]"].includes(url.hostname) };
}

export interface McpApproveInput {
  organizationName: string | null;
  configuration: McpConfiguration | null;
  configurationLoading: boolean;
  configurationError: string | null;
  consentValid: boolean;
  /** org.admin at the chosen organization; null while permissions load. */
  canAdminister: boolean | null;
}

export type McpApproveBlocker =
  | { kind: "organization"; message: string }
  | { kind: "loading"; message: string }
  | { kind: "unavailable"; message: string }
  | { kind: "unconfigured"; message: string }
  | { kind: "disabled"; message: string; canEnable: boolean }
  | { kind: "consent"; message: string };

/**
 * mcpApproveBlocker says why Approve is unavailable, or null when it is not.
 * Every blocked state has a sentence the page shows next to the button.
 */
export function mcpApproveBlocker(input: McpApproveInput): McpApproveBlocker | null {
  const name = input.organizationName;
  if (!name) return { kind: "organization", message: "Choose the organization this connection reads from." };
  if (input.configurationError) return { kind: "unavailable", message: `Could not check MCP for ${name}: ${input.configurationError}` };
  if (input.configurationLoading || !input.configuration) return { kind: "loading", message: `Checking whether MCP is on for ${name}…` };
  if (!input.configuration.configured) return { kind: "unconfigured", message: "MCP connections are not configured on this Tokamak deployment. Contact your Tokamak operator." };
  if (!input.configuration.enabled) {
    if (input.canAdminister === null) return { kind: "disabled", canEnable: false, message: `MCP is turned off for ${name}. Checking whether you can turn it on…` };
    return input.canAdminister
      ? { kind: "disabled", canEnable: true, message: `MCP is turned off for ${name}. As an administrator you can turn it on here; members can then connect their own clients.` }
      : { kind: "disabled", canEnable: false, message: `MCP is turned off for ${name}. Ask an organization administrator to turn it on in Organization settings → MCP, or choose another organization.` };
  }
  if (!input.consentValid) return { kind: "consent", message: "Select at least one data category to share." };
  return null;
}

/**
 * mcpDecisionError turns a refused decision into a sentence. Auth answers
 * OAuth-style codes ("invalid_request") that mean nothing to a person.
 */
export function mcpDecisionError(error: unknown): string {
  const message = error instanceof Error ? error.message : "";
  if (message === "invalid_request" || message === "invalid_grant") return "This connection request is no longer valid. Restart the connection from your client.";
  if (message === "access_denied") return "You are not a member of that organization any more. Choose another organization.";
  if (message === "temporarily_unavailable") return "Tokamak could not record your decision right now. Try again in a moment.";
  return message || "Tokamak could not record your decision. Try again.";
}
