import { beforeEach, expect, it, vi } from "vitest";

const fetchJsonWithAuth = vi.hoisted(() => vi.fn());
vi.mock("@/lib/api-client", () => ({ fetchJsonWithAuth }));
import { DEFAULT_MCP_SCOPE, mcpService, parseMcpAuthorization, validMcpScopes, validMcpState, type McpConfiguration } from "./mcp-service";

const configuration: McpConfiguration = { organization_id: 42, configured: true, enabled: true, resource: "https://api.example.test/v1/mcp", authorization_endpoint: "https://api.example.test/auth/mcp/authorize", scopes: ["tokamak.usage.read"], email_header: "X-Tokamak-User-Email" };
const query = () => new URLSearchParams({ client_id: "tokamak-cli", redirect_uri: "http://127.0.0.1:31323/callback", response_type: "code", code_challenge: "A".repeat(43), code_challenge_method: "S256", state: "s".repeat(32), resource: configuration.resource, scope: "tokamak.usage.read tokamak.insights.read", organization_id: "42" });

beforeEach(() => fetchJsonWithAuth.mockReset());

it("pins settings and configuration responses to the requested organization", async () => {
  fetchJsonWithAuth.mockResolvedValue({ ...configuration, organization_id: 43 });
  await expect(mcpService.configuration(42)).rejects.toThrow("different organization");
  await expect(mcpService.organizationSettings(42)).rejects.toThrow("different organization");
  await expect(mcpService.setOrganizationSettings(42, true)).rejects.toThrow("different organization");
  fetchJsonWithAuth.mockResolvedValue({ organization_id: 42, enabled: false });
  expect(await mcpService.setOrganizationSettings(42, false)).toEqual({ organization_id: 42, enabled: false });
  expect(fetchJsonWithAuth).toHaveBeenLastCalledWith("/auth/mcp/organization-settings", { method: "PUT", body: '{"organization_id":42,"enabled":false}' });
});

it("refuses approval while the organization has disabled MCP", async () => {
  const request = parseMcpAuthorization(query().toString())!;
  await expect(mcpService.decide(request, 42, true, ["tokamak.usage.read"], { ...configuration, enabled: false })).rejects.toThrow("Invalid consent");
  expect(fetchJsonWithAuth).not.toHaveBeenCalled();
});

it("parses a request without organization_id: the member picks one on the consent page", () => {
  const standard = query(); standard.delete("organization_id");
  expect(parseMcpAuthorization(standard.toString())?.organization_id).toBeNull();
  const registered = query(); registered.delete("organization_id"); registered.set("client_id", "tmcp_client_AAAAAAAAAAAAAAAAAAAAAA"); registered.set("redirect_uri", "http://localhost:61234/callback");
  expect(parseMcpAuthorization(registered.toString())).toMatchObject({ client_id: "tmcp_client_AAAAAAAAAAAAAAAAAAAAAA", organization_id: null });
});

it("binds approval to the chosen organization", async () => {
  const standard = query(); standard.delete("organization_id");
  const request = parseMcpAuthorization(standard.toString())!;
  const callback = new URL(request.redirect_uri);
  callback.search = new URLSearchParams({ code: "tmcp_code_test", state: request.state, iss: "https://api.example.test" }).toString();
  fetchJsonWithAuth.mockResolvedValue({ redirect_uri: callback.href });
  expect(await mcpService.decide(request, 42, true, ["tokamak.usage.read"], configuration)).toBe(callback.href);
  expect(JSON.parse((fetchJsonWithAuth.mock.calls[0] as [string, RequestInit])[1].body as string)).toMatchObject({ organization_id: 42, approve: true });
  // The configuration must be the chosen organization's.
  await expect(mcpService.decide(request, 43, true, ["tokamak.usage.read"], configuration)).rejects.toThrow("Invalid consent");
  // A client that named an organization cannot be approved for another.
  const pinned = parseMcpAuthorization(query().toString())!;
  await expect(mcpService.decide(pinned, 43, true, ["tokamak.usage.read"], { ...configuration, organization_id: 43 })).rejects.toThrow("Invalid consent");
  expect(fetchJsonWithAuth).toHaveBeenCalledTimes(1);
});

it("denies without a configuration and returns the client's access_denied callback", async () => {
  const standard = query(); standard.delete("organization_id");
  const request = parseMcpAuthorization(standard.toString())!;
  const callback = new URL(request.redirect_uri);
  callback.search = new URLSearchParams({ error: "access_denied", state: request.state, iss: "https://api.example.test" }).toString();
  fetchJsonWithAuth.mockResolvedValue({ redirect_uri: callback.href });
  expect(await mcpService.decide(request, null, false, [], null)).toBe(callback.href);
  const denial = JSON.parse((fetchJsonWithAuth.mock.calls[0] as [string, RequestInit])[1].body as string);
  expect(denial).toMatchObject({ approve: false, client_id: request.client_id, state: request.state, scope: request.scope });
  expect(denial).not.toHaveProperty("organization_id");
  await expect(mcpService.decide(request, 42, true, ["tokamak.usage.read"], null)).rejects.toThrow("Invalid consent");
  await expect(mcpService.decide(request, null, true, ["tokamak.usage.read"], configuration)).rejects.toThrow("Invalid consent");
});

it("denies a request pinned to an organization the member cannot access, as the client sent it", async () => {
  const pinned = parseMcpAuthorization(query().toString())!;
  const callback = new URL(pinned.redirect_uri);
  callback.search = new URLSearchParams({ error: "access_denied", state: pinned.state, iss: "https://api.example.test" }).toString();
  fetchJsonWithAuth.mockResolvedValue({ redirect_uri: callback.href });
  expect(await mcpService.decide(pinned, null, false, [], null)).toBe(callback.href);
  expect(JSON.parse((fetchJsonWithAuth.mock.calls[0] as [string, RequestInit])[1].body as string)).toMatchObject({ approve: false, organization_id: 42 });
});

it("defaults an absent or blank scope and still refuses an invalid one", () => {
  for (const scope of [null, "", "   "]) {
    const standard = query();
    if (scope === null) standard.delete("scope"); else standard.set("scope", scope);
    expect(parseMcpAuthorization(standard.toString())?.scope).toBe(DEFAULT_MCP_SCOPE);
  }
  expect(DEFAULT_MCP_SCOPE).not.toContain("summaries");
  const invalid = query(); invalid.set("scope", "tokamak.admin");
  expect(() => parseMcpAuthorization(invalid.toString())).toThrow();
});

it("bounds state in UTF-8 bytes like auth (16 to 512)", () => {
  for (const [state, valid] of [["s".repeat(300), true], ["s".repeat(512), true], ["s".repeat(513), false], ["é".repeat(256), true], ["é".repeat(257), false], ["s".repeat(15), false], ["é".repeat(8), true]] as const) {
    expect(validMcpState(state)).toBe(valid);
    const link = query(); link.set("state", state);
    if (valid) expect(parseMcpAuthorization(link.toString())?.state).toBe(state);
    else expect(() => parseMcpAuthorization(link.toString())).toThrow();
  }
});

it("keeps a registered redirect query and checks it comes back first", async () => {
  const registered = query(); registered.delete("organization_id");
  registered.set("client_id", "tmcp_client_AAAAAAAAAAAAAAAAAAAAAA"); registered.set("redirect_uri", "https://client.example.test/callback?integration=tokamak");
  const request = parseMcpAuthorization(registered.toString())!;
  expect(request.redirect_uri).toBe("https://client.example.test/callback?integration=tokamak");
  const callback = `${request.redirect_uri}&${new URLSearchParams({ code: "tmcp_code_test", state: request.state, iss: "https://api.example.test" })}`;
  fetchJsonWithAuth.mockResolvedValue({ redirect_uri: callback });
  expect(await mcpService.decide(request, 42, true, ["tokamak.usage.read"], configuration)).toBe(new URL(callback).href);
  const dropped = `https://client.example.test/callback?${new URLSearchParams({ code: "tmcp_code_test", state: request.state, iss: "https://api.example.test" })}`;
  fetchJsonWithAuth.mockResolvedValue({ redirect_uri: dropped });
  await expect(mcpService.decide(request, 42, true, ["tokamak.usage.read"], configuration)).rejects.toThrow("did not match");
  for (const reserved of ["https://client.example.test/callback?state=x", "https://client.example.test/callback?code=x", "https://client.example.test/callback?iss=x"]) {
    const invalid = query(); invalid.set("redirect_uri", reserved);
    expect(() => parseMcpAuthorization(invalid.toString())).toThrow();
  }
});

it("reads the client asking for access and pins it to the request", async () => {
  fetchJsonWithAuth.mockResolvedValue({ client_id: "tmcp_client_x", name: "Claude Code", verified: false });
  expect(await mcpService.client("tmcp_client_x")).toEqual({ client_id: "tmcp_client_x", name: "Claude Code", verified: false });
  expect(fetchJsonWithAuth).toHaveBeenLastCalledWith("/auth/mcp/clients/tmcp_client_x");
  fetchJsonWithAuth.mockResolvedValue({ client_id: "other", name: "Other", verified: true });
  await expect(mcpService.client("tmcp_client_x")).rejects.toThrow("did not match");
});

it("parses a pinned organization without using the browser active organization", () => {
  expect(parseMcpAuthorization(query().toString())?.organization_id).toBe(42);
  expect(parseMcpAuthorization("")).toBeNull();
  expect(validMcpScopes(["tokamak.insights.summaries.read"])).toBe(false);
});

it.each([
  ["organization_id", "0"], ["organization_id", "1.5"], ["organization_id", ""], ["organization_id", "-4"], ["organization_id", "9007199254740992"], ["response_type", "token"],
  ["code_challenge_method", "plain"], ["redirect_uri", "javascript:alert(1)"], ["redirect_uri", "http://attacker.example.test/callback"],
  ["redirect_uri", "https://user@client.example.test/callback"], ["scope", "org.admin"], ["state", "short"],
])("rejects invalid %s=%s", (field, value) => {
  const invalid = query(); invalid.set(field, value);
  expect(() => parseMcpAuthorization(invalid.toString())).toThrow();
});

it("accepts the organization_id spellings auth accepts: a leading + or zeros", () => {
  for (const spelling of ["+42", "042"]) {
    const signed = query(); signed.set("organization_id", spelling);
    expect(parseMcpAuthorization(signed.toString())?.organization_id).toBe(42);
  }
  expect(parseMcpAuthorization("?" + query().toString().replace("organization_id=42", "organization_id=%2B42"))?.organization_id).toBe(42);
  for (const spelling of ["+", "++42", "+-42", "+0", " 42"]) {
    const invalid = query(); invalid.set("organization_id", spelling);
    expect(() => parseMcpAuthorization(invalid.toString())).toThrow();
  }
});

it("rejects duplicate OAuth parameters", () => {
  const invalid = query(); invalid.append("organization_id", "43");
  expect(() => parseMcpAuthorization(invalid.toString())).toThrow();
});

it("rejects foreign organization responses", async () => {
  fetchJsonWithAuth.mockResolvedValue({ organization_id: 43, connections: [] });
  await expect(mcpService.connections(42)).rejects.toThrow("different organization");
  fetchJsonWithAuth.mockResolvedValue({ organization_id: 42, connections: [{ organization_id: 43 }] });
  await expect(mcpService.connections(42)).rejects.toThrow("different organization");
});

it("sends reduced consent and validates the OAuth callback", async () => {
  const request = parseMcpAuthorization(query().toString())!;
  const callback = new URL(request.redirect_uri);
  callback.search = new URLSearchParams({ code: "tmcp_code_test", state: request.state, iss: "https://api.example.test" }).toString();
  fetchJsonWithAuth.mockResolvedValue({ redirect_uri: callback.href });
  expect(await mcpService.decide(request, 42, true, ["tokamak.usage.read"], configuration)).toBe(callback.href);
  const [url, init] = fetchJsonWithAuth.mock.calls[0] as [string, RequestInit];
  expect(url).toBe("/auth/mcp/authorize");
  expect(JSON.parse(init.body as string)).toMatchObject({ approve: true, organization_id: 42, scope: "tokamak.usage.read" });
  callback.hostname = "attacker.example.test";
  fetchJsonWithAuth.mockResolvedValue({ redirect_uri: callback.href });
  await expect(mcpService.decide(request, 42, true, ["tokamak.usage.read"], configuration)).rejects.toThrow("did not match");
});

it("never widens the requested consent", async () => {
  const request = parseMcpAuthorization(query().toString())!;
  await expect(mcpService.decide(request, 42, true, ["tokamak.insights.read", "tokamak.insights.summaries.read"], configuration)).rejects.toThrow("Invalid consent");
  expect(fetchJsonWithAuth).not.toHaveBeenCalled();
});

it("pins organization MCP tokens to the requested organization", async () => {
  const token = { id: "t", principal_user_id: 88, organization_id: 42, name: "bot", scopes: ["tokamak.usage.read"], created_at: "", expires_at: "", status: "active" };
  fetchJsonWithAuth.mockResolvedValue({ organization_id: 42, tokens: [token], issuable_scopes: ["tokamak.usage.read"], max_active: 10 });
  expect(await mcpService.serviceTokens(42)).toEqual({ tokens: [token], issuable_scopes: ["tokamak.usage.read"], max_active: 10 });
  expect(fetchJsonWithAuth).toHaveBeenLastCalledWith("/auth/mcp/service-tokens?organization_id=42");
  fetchJsonWithAuth.mockResolvedValue({ organization_id: 42, tokens: [{ ...token, organization_id: 43 }] });
  await expect(mcpService.serviceTokens(42)).rejects.toThrow("different organization");
  fetchJsonWithAuth.mockResolvedValue({ organization_id: 43, tokens: [] });
  await expect(mcpService.serviceTokens(42)).rejects.toThrow("different organization");
  await expect(mcpService.serviceTokens(0)).rejects.toThrow("Select an organization");
});

it("creates and revokes organization MCP tokens in the named organization", async () => {
  const token = { id: "t", principal_user_id: 88, organization_id: 42, name: "bot", scopes: ["tokamak.usage.read"], created_at: "", expires_at: "", status: "active" };
  fetchJsonWithAuth.mockResolvedValue({ token, secret: "tmcp_sa_x", endpoint: "https://api.example.test/v1/mcp" });
  const created = await mcpService.createServiceToken(42, { name: "bot", scopes: ["tokamak.usage.read"], expires_in_days: 30 });
  expect(created.secret).toBe("tmcp_sa_x");
  const [url, init] = fetchJsonWithAuth.mock.calls.at(-1) as [string, RequestInit];
  expect(url).toBe("/auth/mcp/service-tokens");
  expect(init.method).toBe("POST");
  expect(JSON.parse(init.body as string)).toEqual({ organization_id: 42, name: "bot", scopes: ["tokamak.usage.read"], expires_in_days: 30 });
  fetchJsonWithAuth.mockResolvedValue({ token: { ...token, organization_id: 43 }, secret: "tmcp_sa_y", endpoint: "" });
  await expect(mcpService.createServiceToken(42, { name: "bot", scopes: ["tokamak.usage.read"], expires_in_days: 30 })).rejects.toThrow("different organization");
  fetchJsonWithAuth.mockResolvedValue(undefined);
  await mcpService.revokeServiceToken(42, "a b");
  expect(fetchJsonWithAuth).toHaveBeenLastCalledWith("/auth/mcp/service-tokens/a%20b?organization_id=42", { method: "DELETE" });
  await expect(mcpService.revokeServiceToken(0, "t")).rejects.toThrow("Select an organization");
});
