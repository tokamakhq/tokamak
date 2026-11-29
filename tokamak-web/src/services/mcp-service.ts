import { fetchJsonWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

export const MCP_SCOPES = ["tokamak.usage.read", "tokamak.insights.read", "tokamak.insights.summaries.read"] as const;
export type McpScope = (typeof MCP_SCOPES)[number];

export interface McpConfiguration {
	organization_id: number;
	configured: boolean;
  enabled: boolean;
  resource: string;
  authorization_endpoint: string;
  /** RFC 7591 dynamic client registration; absent on an older auth. */
  registration_endpoint?: string;
  scopes: McpScope[];
  email_header: string;
}

/**
 * What the consent page shows about the client asking for access. Verified
 * clients are Tokamak's own CLI and operator-configured ones; a client that
 * registered itself (RFC 7591) is never verified. The name is self-declared:
 * render it as text only.
 */
export interface McpClientInfo {
  client_id: string;
  name: string;
  verified: boolean;
}

export interface McpOrganizationSettings {
  organization_id: number;
  enabled: boolean;
  /** Email domains one directory serves: x@ on each is the same person. */
  identity_domains?: string[];
  /**
   * Whether a service token may still act for a member named by email
   * (X-Tokamak-User-Email). Off, it acts for a member only under that
   * member's delegation (X-Tokamak-Act-For).
   */
  legacy_email_actor?: boolean;
}

/**
 * identityDomainsDraft reads typed domains the way auth stores them:
 * lowercased, without a leading "@", deduplicated and sorted. Auth validates
 * the result; this only keeps the editor's chips honest.
 */
export function identityDomainsDraft(values: string[]): string[] {
  return [...new Set(values.flatMap((value) => value.split(/[\s,]+/)).map((value) => value.trim().toLowerCase().replace(/^@/, "")).filter(Boolean))].sort();
}

/** Scopes an MCP service token may hold. Generated summaries are never issuable. */
export type OrganizationMcpScope = "tokamak.usage.read" | "tokamak.insights.read";
export const ORGANIZATION_MCP_SCOPES: readonly OrganizationMcpScope[] = ["tokamak.usage.read", "tokamak.insights.read"];

/**
 * An organization's read-only credential for the insights MCP (organization-owned). It belongs to the organization, not to a
 * person or an agent; every token of one organization acts as the
 * organization's MCP principal (principal_user_id).
 */
export interface OrganizationMcpToken {
  id: string;
  principal_user_id: number;
  organization_id: number;
  name: string;
  scopes: OrganizationMcpScope[];
  created_by_name?: string;
  created_at: string;
  expires_at: string;
  revoked_at?: string;
  last_used_at?: string;
  status: "active" | "expired" | "revoked";
  /** The connected application the token was issued to, if any. */
  application_id?: string;
}

export interface OrganizationMcpTokenList {
  tokens: OrganizationMcpToken[];
  issuable_scopes: OrganizationMcpScope[];
  max_active: number;
}

export interface CreatedOrganizationMcpToken {
  token: OrganizationMcpToken;
  secret: string;
  endpoint: string;
}

export interface McpConnection {
  id: string;
  organization_id: number;
  email: string;
  client_id: string;
  scopes: McpScope[];
  resource: string;
  created_at: string;
  expires_at: string;
  last_used_at: string | null;
  revoked_at: string | null;
}

export interface McpAuthorization {
  client_id: string;
  redirect_uri: string;
  response_type: "code";
  code_challenge: string;
  code_challenge_method: "S256";
  resource: string;
  scope: string;
  state: string;
  /**
   * The organization the client asked for. Standard MCP clients send none:
   * the member chooses one on the consent page.
   */
  organization_id: number | null;
}

const base = `${TOKAMAK_API_BASE_URL}auth/mcp`;

export const mcpService = {
  async configuration(organizationId: number): Promise<McpConfiguration> {
    return checkOrganization(await fetchJsonWithAuth<McpConfiguration>(`${base}/config?organization_id=${validOrganizationId(organizationId)}`), organizationId);
  },
  async organizationSettings(organizationId: number): Promise<McpOrganizationSettings> {
    return checkOrganization(await fetchJsonWithAuth<McpOrganizationSettings>(`${base}/organization-settings?organization_id=${validOrganizationId(organizationId)}`), organizationId);
  },
  async setOrganizationSettings(organizationId: number, enabled: boolean): Promise<McpOrganizationSettings> {
    return checkOrganization(await fetchJsonWithAuth<McpOrganizationSettings>(`${base}/organization-settings`, {
      method: "PUT", body: JSON.stringify({ organization_id: validOrganizationId(organizationId), enabled }),
    }), organizationId);
  },
  async setLegacyEmailActor(organizationId: number, on: boolean): Promise<McpOrganizationSettings> {
    return checkOrganization(await fetchJsonWithAuth<McpOrganizationSettings>(`${base}/organization-settings`, {
      method: "PUT", body: JSON.stringify({ organization_id: validOrganizationId(organizationId), legacy_email_actor: on }),
    }), organizationId);
  },
  async setIdentityDomains(organizationId: number, domains: string[]): Promise<McpOrganizationSettings> {
    return checkOrganization(await fetchJsonWithAuth<McpOrganizationSettings>(`${base}/organization-settings`, {
      method: "PUT", body: JSON.stringify({ organization_id: validOrganizationId(organizationId), identity_domains: identityDomainsDraft(domains) }),
    }), organizationId);
  },
  async connections(organizationId: number): Promise<McpConnection[]> {
    if (!Number.isSafeInteger(organizationId) || organizationId <= 0) throw new Error("Select an organization first.");
    const result = await fetchJsonWithAuth<{ organization_id: number; connections: McpConnection[] }>(`${base}/connections?organization_id=${organizationId}`);
    if (result.organization_id !== organizationId || result.connections.some((connection) => connection.organization_id !== organizationId)) {
      throw new Error("The response belongs to a different organization. Reload before continuing.");
    }
    return result.connections;
  },
  revoke: (grantId: string) => fetchJsonWithAuth<void>(`${base}/connections/${encodeURIComponent(grantId)}`, { method: "DELETE" }),
  /** The organization's MCP service tokens; organization admins only. */
  async serviceTokens(organizationId: number): Promise<OrganizationMcpTokenList> {
    const result = await fetchJsonWithAuth<{ organization_id: number; tokens?: OrganizationMcpToken[]; issuable_scopes?: OrganizationMcpScope[]; max_active?: number }>(`${base}/service-tokens?organization_id=${validOrganizationId(organizationId)}`);
    const tokens = result.tokens ?? [];
    if (result.organization_id !== organizationId || tokens.some((token) => token.organization_id !== organizationId)) {
      throw new Error("The response belongs to a different organization. Reload before continuing.");
    }
    return { tokens, issuable_scopes: result.issuable_scopes ?? [], max_active: result.max_active ?? 0 };
  },
  async createServiceToken(organizationId: number, body: { name: string; scopes: OrganizationMcpScope[]; expires_in_days: number; application_id?: string }): Promise<CreatedOrganizationMcpToken> {
    const created = await fetchJsonWithAuth<CreatedOrganizationMcpToken>(`${base}/service-tokens`, {
      method: "POST", body: JSON.stringify({ organization_id: validOrganizationId(organizationId), ...body }),
    });
    if (created.token.organization_id !== organizationId) {
      throw new Error("The response belongs to a different organization. Reload before continuing.");
    }
    return created;
  },
  async revokeServiceToken(organizationId: number, tokenId: string): Promise<void> {
    await fetchJsonWithAuth<void>(`${base}/service-tokens/${encodeURIComponent(tokenId)}?organization_id=${validOrganizationId(organizationId)}`, { method: "DELETE" });
  },
  /** The client asking for access, for the consent page. */
  async client(clientId: string): Promise<McpClientInfo> {
    const result = await fetchJsonWithAuth<McpClientInfo>(`${base}/clients/${encodeURIComponent(clientId)}`);
    if (result.client_id !== clientId || typeof result.verified !== "boolean") {
      throw new Error("The client response did not match this request. Restart from your client.");
    }
    return { client_id: result.client_id, name: typeof result.name === "string" ? result.name : "", verified: result.verified };
  },
  /**
   * Approves or denies an authorization for the organization the member
   * chose. Approval needs that organization's configuration (MCP on); a
   * denial does not, so a member can always refuse.
   */
  async decide(request: McpAuthorization, organizationId: number | null, approve: boolean, scopes: readonly McpScope[], configuration: McpConfiguration | null): Promise<string> {
    const requested = request.scope.split(" ");
    if (approve && (organizationId === null || !Number.isSafeInteger(organizationId) || organizationId <= 0 || (request.organization_id !== null && request.organization_id !== organizationId)
      || !configuration || configuration.organization_id !== organizationId || configuration.resource !== request.resource
      || !configuration.enabled || !configuration.configured || !validMcpScopes(scopes) || scopes.some((scope) => !requested.includes(scope)))) {
      throw new Error("Invalid consent. Restart the connection from your client.");
    }
    // A denial needs no organization: it sends the request exactly as the
    // client made it (a pinned organization the member cannot access
    // included), so a member can always refuse.
    const body = approve
      ? { ...request, organization_id: organizationId, scope: scopes.join(" "), approve }
      : { ...request, organization_id: request.organization_id ?? undefined, approve };
    const result = await fetchJsonWithAuth<{ redirect_uri: string }>(`${base}/authorize`, { method: "POST", body: JSON.stringify(body) });
    const original = new URL(request.redirect_uri);
    const redirect = new URL(result.redirect_uri);
    const issuer = new URL(request.resource).origin;
    // The registered query comes back first and unchanged; the response
    // parameters follow it.
    const keptQuery = original.search === "" || redirect.search.startsWith(`${original.search}&`);
    if (redirect.origin !== original.origin || redirect.pathname !== original.pathname || redirect.username || redirect.password || redirect.hash || !keptQuery
      || redirect.searchParams.get("state") !== request.state || redirect.searchParams.get("iss") !== issuer
      || (approve ? !redirect.searchParams.get("code")?.startsWith("tmcp_code_") : redirect.searchParams.get("error") !== "access_denied")) {
      throw new Error("The authorization response did not match this connection. Restart from your client.");
    }
    return redirect.href;
  },
};

function validOrganizationId(id: number): number {
  if (!Number.isSafeInteger(id) || id <= 0) throw new Error("Select an organization first.");
  return id;
}

function checkOrganization<T extends McpOrganizationSettings>(response: T, organizationId: number): T {
  if (response.organization_id !== organizationId || typeof response.enabled !== "boolean") {
    throw new Error("The response belongs to a different organization. Reload before continuing.");
  }
  return response;
}

export function validMcpScopes(scopes: readonly string[]): scopes is McpScope[] {
  return scopes.length > 0 && scopes.length <= 3 && new Set(scopes).size === scopes.length
    && scopes.every((scope) => MCP_SCOPES.some((supported) => supported === scope))
    && (!scopes.includes("tokamak.insights.summaries.read") || scopes.includes("tokamak.insights.read"));
}

/** What a client that names no scope asks for: auth's DefaultMCPScope. */
export const DEFAULT_MCP_SCOPE = "tokamak.usage.read tokamak.insights.read";

/** OAuth's state bound, in UTF-8 bytes like auth's (16 to 512). */
export function validMcpState(state: string | undefined): state is string {
  if (!state) return false;
  const bytes = new TextEncoder().encode(state).length;
  return bytes >= 16 && bytes <= 512;
}

/** Names auth adds to the callback; a registered redirect query never uses them. */
const MCP_RESPONSE_PARAMETERS = ["code", "state", "iss", "error", "error_description", "error_uri"];

export function parseMcpAuthorization(search: string): McpAuthorization | null {
  const query = new URLSearchParams(search);
  if (!["client_id", "redirect_uri", "response_type", "code_challenge", "code_challenge_method", "resource", "scope", "state", "organization_id"].some((name) => query.has(name))) return null;
  const values = Object.fromEntries(query);
  // Auth reads organization_id as a base-10 integer (Go's ParseInt), which
  // admits a leading "+": accept the same spelling so a link auth passed on
  // is never refused here.
  const organizationId = query.has("organization_id") ? Number(values.organization_id) : null;
  // A standard client may name no scope; auth then grants the default.
  const scopes = ((values.scope ?? "").trim() || DEFAULT_MCP_SCOPE).split(/\s+/);
  if ([...query.keys()].some((key) => query.getAll(key).length !== 1) || values.response_type !== "code"
    || values.code_challenge_method !== "S256" || !/^[A-Za-z0-9_-]{43}$/.test(values.code_challenge ?? "")
    || !values.client_id || values.client_id.length > 128 || !validMcpState(values.state)
    || (organizationId !== null && (!/^\+?[0-9]+$/.test(values.organization_id) || !Number.isSafeInteger(organizationId) || organizationId <= 0)) || !validMcpScopes(scopes)) {
    throw new Error("Invalid authorization link. Restart the connection from your client.");
  }
  const resource = new URL(values.resource);
  const redirect = new URL(values.redirect_uri);
  for (const address of [resource, redirect]) {
    if ((address.protocol !== "https:" && !(address.protocol === "http:" && ["127.0.0.1", "localhost", "[::1]"].includes(address.hostname)))
      || address.username || address.password || address.hash || values.redirect_uri.includes("#")) throw new Error("Invalid authorization address.");
  }
  // A registered client's redirect URI may carry its own query (auth checks
  // it against the registration); the resource never does.
  if (resource.search || MCP_RESPONSE_PARAMETERS.some((name) => redirect.searchParams.has(name))) throw new Error("Invalid authorization address.");
  return { client_id: values.client_id, redirect_uri: values.redirect_uri, resource: values.resource, response_type: "code", code_challenge: values.code_challenge,
    code_challenge_method: "S256", state: values.state, scope: scopes.join(" "), organization_id: organizationId };
}
