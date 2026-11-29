import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";

import type { McpConfiguration, McpScope } from "@/services/mcp-service";
import type { UserOrganization } from "@/services/organization-service";
import { legacyMcpConsentForward, loginReturnTarget, mcpConsentRedirect } from "@/lib/mcp-consent-redirect";
import { McpAuthorizeView, type McpReview } from "./mcp-authorize-view";
import { defaultMcpOrganization, initialMcpConsent, mcpApproveBlocker, mcpDecisionError, mcpRedirectTarget, toggleMcpConsent } from "./mcp-authorize-model";
import { mcpAddCommand } from "./mcp-connect";

// Static markup only: the web app's Vitest runs in node, no DOM. The route
// (routes/mcp.authorize.tsx) feeds these states from its effects.

const organizations: UserOrganization[] = [
  { id: 7, public_id: "org_team", name: "Acme", active: true },
  { id: 9, public_id: "org_personal", name: "Ana's workspace", active: false, is_personal: true },
];

const configuration: McpConfiguration = { organization_id: 9, configured: true, enabled: true, resource: "https://api.example.test/v1/mcp", authorization_endpoint: "https://api.example.test/auth/mcp/authorize", scopes: ["tokamak.usage.read"], email_header: "X-Tokamak-User-Email" };

function review(overrides: Partial<McpReview> = {}): McpReview {
  return {
    request: { client_id: "tmcp_client_AAAAAAAAAAAAAAAAAAAAAA", redirect_uri: "http://localhost:61234/callback", response_type: "code", code_challenge: "A".repeat(43), code_challenge_method: "S256", resource: configuration.resource, scope: "tokamak.usage.read tokamak.insights.read tokamak.insights.summaries.read", state: "s".repeat(32), organization_id: null },
    client: { client_id: "tmcp_client_AAAAAAAAAAAAAAAAAAAAAA", name: "Claude Code", verified: false },
    email: "ana@example.test",
    organizations,
    organizationId: 9,
    consent: ["tokamak.usage.read", "tokamak.insights.read"],
    blocker: null,
    pending: false,
    enabling: false,
    error: null,
    ...overrides,
  };
}

const render = (value: McpReview) => renderToStaticMarkup(<McpAuthorizeView state={{ kind: "review", review: value }} />);
const approveButton = (html: string) => html.match(/<button[^>]*>(?:(?!<\/button>).)*Approve<\/button>/)?.[0] ?? "";

describe("McpAuthorizeView", () => {
  it("asks a signed-out visitor to sign in first", () => {
    const html = renderToStaticMarkup(<McpAuthorizeView state={{ kind: "signed-out" }} />);
    expect(html).toContain("Redirecting to sign in");
    expect(html).not.toContain("Approve");
  });

  it("marks a self-registered client unverified and names it as text only", () => {
    const html = render(review({ client: { client_id: "tmcp_client_AAAAAAAAAAAAAAAAAAAAAA", name: "<img src=x onerror=alert(1)>", verified: false } }));
    expect(html).toContain("Unverified client");
    expect(html).not.toContain("Verified client<");
    expect(html).toContain("&lt;img src=x onerror=alert(1)&gt;");
    expect(html).not.toContain("<img src=x");
    expect(html).toContain("registered itself");
  });

  it("shows a verified client and falls back to the client id without a lookup", () => {
    expect(render(review({ client: { client_id: "tokamak-cli", name: "Tokamak CLI", verified: true } }))).toContain("Verified client");
    const unknown = render(review({ client: null }));
    expect(unknown).toContain("tmcp_client_AAAAAAAAAAAAAAAAAAAAAA");
    expect(unknown).toContain("Unverified client");
  });

  it("shows the redirect host prominently and warns when it is not this computer", () => {
    const local = render(review());
    expect(local).toContain("localhost:61234");
    expect(local).toContain("An app on this computer");
    const remote = render(review({ request: { ...review().request, redirect_uri: "https://client.example.test/oauth/callback" } }));
    expect(remote).toContain("client.example.test");
    expect(remote).toContain("not an app on this computer");
  });

  it("shows the signed-in email and an organization picker defaulting to the personal organization", () => {
    const organizationId = defaultMcpOrganization(organizations, null, 7);
    expect(organizationId).toBe(9);
    const html = render(review({ organizationId }));
    expect(html).toContain("ana@example.test");
    expect(html).toContain('id="mcp-organization"');
    expect(html).toMatch(/<option value="9" selected="">Ana&#x27;s workspace \(personal\)<\/option>/);
  });

  it("shows no picker when the client named its organization", () => {
    const html = render(review({ request: { ...review().request, organization_id: 7 }, organizationId: 7 }));
    expect(html).not.toContain("<select");
    expect(html).toContain("Acme");
  });

  it("starts with summaries unchecked", () => {
    const consent = initialMcpConsent(review().request.scope);
    expect(consent).toEqual(["tokamak.usage.read", "tokamak.insights.read"]);
    const html = render(review({ consent }));
    expect(html).toMatch(/<input type="checkbox" class="mt-1"(?![^>]*checked)[^>]*\/>Generated summaries/);
    expect(toggleMcpConsent(["tokamak.insights.read", "tokamak.insights.summaries.read"], "tokamak.insights.read", false)).toEqual([]);
  });

  it("offers an administrator an inline switch when MCP is off", () => {
    const blocker = mcpApproveBlocker({ organizationName: "Acme", configuration: { ...configuration, organization_id: 7, enabled: false }, configurationLoading: false, configurationError: null, consentValid: true, canAdminister: true });
    const html = render(review({ organizationId: 7, blocker }));
    expect(html).toContain("MCP is turned off for Acme");
    expect(html).toContain("Enable MCP for Acme");
    expect(approveButton(html)).toContain('disabled=""');
  });

  it("tells a member to ask an administrator when MCP is off", () => {
    const blocker = mcpApproveBlocker({ organizationName: "Acme", configuration: { ...configuration, organization_id: 7, enabled: false }, configurationLoading: false, configurationError: null, consentValid: true, canAdminister: false });
    const html = render(review({ organizationId: 7, blocker }));
    expect(html).toContain("Ask an organization administrator");
    expect(html).not.toContain("Enable MCP for");
    expect(approveButton(html)).toContain('disabled=""');
  });

  it("does not tell an administrator to ask one while permissions load", () => {
    const blocker = mcpApproveBlocker({ organizationName: "Acme", configuration: { ...configuration, enabled: false }, configurationLoading: false, configurationError: null, consentValid: true, canAdminister: null });
    expect(blocker?.message).toContain("Checking whether you can turn it on");
    expect(blocker?.message).not.toContain("Ask an organization administrator");
  });

  it("gives every disabled Approve a visible reason", () => {
    const base = { organizationName: "Acme", configuration, configurationLoading: false, configurationError: null, consentValid: true, canAdminister: false };
    for (const input of [
      { ...base, organizationName: null },
      { ...base, configurationLoading: true },
      { ...base, configuration: null },
      { ...base, configurationError: "unavailable" },
      { ...base, configuration: { ...configuration, configured: false } },
      { ...base, configuration: { ...configuration, enabled: false } },
      { ...base, consentValid: false },
    ]) {
      const blocker = mcpApproveBlocker(input);
      expect(blocker?.message).toBeTruthy();
      const html = render(review({ blocker }));
      expect(html).toContain('data-testid="mcp-approve-blocker"');
      expect(approveButton(html)).toContain('disabled=""');
    }
    expect(mcpApproveBlocker(base)).toBeNull();
    const ready = render(review());
    expect(approveButton(ready)).not.toContain('disabled=""');
    expect(ready).not.toContain("mcp-approve-blocker");
  });

  it("keeps Approve off with no category selected even before a blocker is computed", () => {
    expect(approveButton(render(review({ consent: [] as McpScope[] })))).toContain('disabled=""');
  });

  it("returns to the client after approval and says the tab can close", () => {
    const host = mcpRedirectTarget("http://localhost:61234/callback?code=tmcp_code_x").host;
    const html = renderToStaticMarkup(<McpAuthorizeView state={{ kind: "done", approved: true, host }} />);
    expect(html).toContain("Connection approved");
    expect(html).toContain("localhost:61234");
    expect(html).toContain("You can close this tab");
  });

  it("returns to the client after a denial and says the tab can close", () => {
    const html = renderToStaticMarkup(<McpAuthorizeView state={{ kind: "done", approved: false, host: "localhost:61234" }} />);
    expect(html).toContain("Connection denied");
    expect(html).toContain("You can close this tab");
  });

  it("keeps Deny when the memberships cannot load, and only then", () => {
    const failed = renderToStaticMarkup(<McpAuthorizeView state={{ kind: "invalid", message: "Your organizations could not be loaded.", deny: { pending: false, error: "Refused." } }} />);
    expect(failed).toContain("Deny");
    expect(failed).toContain('role="alert"');
    expect(failed).not.toContain("Approve");
    expect(renderToStaticMarkup(<McpAuthorizeView state={{ kind: "invalid", message: "x", deny: { pending: true, error: null } }} />)).toContain("Working…");
    expect(renderToStaticMarkup(<McpAuthorizeView state={{ kind: "invalid", message: "Invalid authorization link." }} />)).not.toContain("Deny");
  });

  it("explains a refused decision in words", () => {
    expect(mcpDecisionError(new Error("invalid_request"))).toContain("Restart the connection");
    expect(mcpDecisionError(new Error("Revoke an unused MCP connection before creating another."))).toContain("Revoke");
    expect(render(review({ error: "Restart the connection from your client." }))).toContain('role="alert"');
  });
});

describe("design tokens", () => {
  // The palette guard (tools/design-system) forbids raw palette classes;
  // every state of this page uses semantic tokens instead.
  const palette = /(?:^|[\s"'`:])!?(?:text|bg|border|ring|fill|stroke)-(?:(?:slate|gray|zinc|neutral|stone|red|orange|amber|yellow|lime|green|emerald|teal|cyan|sky|blue|indigo|violet|purple|fuchsia|pink|rose)-\d{2,3}|white|black)(?![\w/-])/;
  it("renders no raw palette classes in any state", () => {
    const disabled = mcpApproveBlocker({ organizationName: "Acme", configuration: { ...configuration, organization_id: 7, enabled: false }, configurationLoading: false, configurationError: null, consentValid: true, canAdminister: true });
    for (const html of [
      renderToStaticMarkup(<McpAuthorizeView state={{ kind: "invalid", message: "x" }} />),
      renderToStaticMarkup(<McpAuthorizeView state={{ kind: "invalid", message: "x", deny: { pending: false, error: "Refused." } }} />),
      renderToStaticMarkup(<McpAuthorizeView state={{ kind: "done", approved: true, host: "localhost:1" }} />),
      render(review()),
      render(review({ client: { client_id: "tokamak-cli", name: "Tokamak CLI", verified: true }, request: { ...review().request, redirect_uri: "https://client.example.test/cb" } })),
      render(review({ organizationId: 7, blocker: disabled, error: "Refused." })),
    ]) {
      for (const match of html.matchAll(/class="([^"]*)"/g)) expect(match[1]).not.toMatch(palette);
    }
  });
});

describe("defaultMcpOrganization", () => {
  it("prefers personal, then active, then the first membership; a named organization is exact", () => {
    expect(defaultMcpOrganization(organizations, null, 7)).toBe(9);
    expect(defaultMcpOrganization([organizations[0]], null, 7)).toBe(7);
    expect(defaultMcpOrganization([{ ...organizations[0], active: false }, { id: 8, public_id: "b", name: "B", active: false }], null, 8)).toBe(8);
    expect(defaultMcpOrganization(organizations, 7, 9)).toBe(7);
    expect(defaultMcpOrganization(organizations, 99, 9)).toBeNull();
    expect(defaultMcpOrganization([], null, null)).toBeNull();
  });
});

describe("old consent links", () => {
  it("forward to /mcp/authorize with the query intact", () => {
    const search = "?client_id=tokamak-cli&redirect_uri=http%3A%2F%2F127.0.0.1%3A31323%2Fcallback&state=00012345678901234567&organization_id=42";
    expect(mcpConsentRedirect(search)).toBe(`/mcp/authorize${search}`);
    expect(mcpConsentRedirect(search.slice(1))).toBe(`/mcp/authorize${search}`);
  });
  it("forward from the old settings path before the settings login gate", () => {
    const search = "?client_id=tokamak-cli&state=00012345678901234567";
    expect(legacyMcpConsentForward("/settings/integrations/mcp", search)).toBe(`/mcp/authorize${search}`);
    expect(legacyMcpConsentForward("/settings/integrations/mcp/", search)).toBe(`/mcp/authorize${search}`);
    expect(legacyMcpConsentForward("/settings/integrations/mcp", "?tab=tokens")).toBeNull();
    expect(legacyMcpConsentForward("/settings/billing", search)).toBeNull();
  });
  it("return a signed-out visitor to the whole consent link, ignoring a redirect key in it", () => {
    const search = "?client_id=tokamak-cli&state=00012345678901234567&redirect=%2Fdashboard";
    expect(loginReturnTarget(`https://app.example.test/mcp/authorize${search}`)).toBe(`/mcp/authorize${search}`);
    expect(loginReturnTarget("https://app.example.test/usage?redirect=%2Fdashboard")).toBe("/dashboard");
    expect(loginReturnTarget("https://app.example.test/usage?redirect=https%3A%2F%2Fevil.test")).toBe("/usage?redirect=https%3A%2F%2Fevil.test");
    expect(loginReturnTarget("https://app.example.test/usage?tab=1")).toBe("/usage?tab=1");
  });
  it("leave a plain visit to the MCP tab alone", () => {
    expect(mcpConsentRedirect("")).toBeNull();
    expect(mcpConsentRedirect(undefined)).toBeNull();
    expect(mcpConsentRedirect("?tab=tokens")).toBeNull();
  });
});

describe("mcpAddCommand", () => {
  it("is the one line Claude Code needs", () => {
    expect(mcpAddCommand("https://api.example.test/v1/mcp")).toBe("claude mcp add --transport http tokamak https://api.example.test/v1/mcp");
  });
});
