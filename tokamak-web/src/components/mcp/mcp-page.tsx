import { useEffect, useState } from "react";
import { Button } from "@tokamak/ui";
import { ErrorBanner, Panel } from "@tokamak/analytics";
import { cliCommandName } from "@/lib/cli-command";
import { quoteMcpShellArgument } from "@/lib/mcp-command";
import { useOrgUsageAuthority } from "@/lib/usage-authority";
import { useAuth } from "@/stores/auth-store";
import { sameMcpSelection, useMcpStore } from "@/stores/mcp-store";
import { mcpAddCommand } from "@/components/mcp/mcp-connect";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { useOrgFeaturesStore } from "@/stores/org-features-store";
import { McpActivity } from "@/components/mcp/mcp-activity";
import { OrganizationMcpTokens } from "@/components/mcp/organization-tokens";
import type { McpTokenLabels } from "@/components/mcp/organization-tokens-model";

// McpPage is the Organization settings → MCP tab: how to connect a client,
// a member's own connections, and for an administrator the organization's
// MCP tokens and its MCP activity. The consent screen is the standalone
// /mcp/authorize (routes/mcp.authorize.tsx). The page header and the tabs
// are the route's (routes/admin/organization/mcp.tsx).

export function McpPage() {
  const user = useAuth((state) => state.user);
  const organizationId = useOrganizationStore((state) => resolveActiveOrganization(state.organizations, state.activeOrganizationId)?.id);
  return <McpConnectionPage key={`${user?.id}:${user?.email}:${organizationId}`} />;
}

function McpConnectionPage() {
  const user = useAuth((state) => state.user);
  const organizations = useOrganizationStore((state) => state.organizations);
  const activeId = useOrganizationStore((state) => state.activeOrganizationId);
  const active = resolveActiveOrganization(organizations, activeId);
  const organizationId = active?.id ?? 0;
  const organization = organizations.find((entry) => entry.id === organizationId);
  const authority = useOrgUsageAuthority(organizationId);
  const state = useMcpStore();
  const featureEntry = useOrgFeaturesStore((store) => store.byOrg[String(organizationId)]);
  const loadFeatures = useOrgFeaturesStore((store) => store.load);
  const features = featureEntry?.organizationId === organizationId ? featureEntry.features : undefined;
  const [tokenLabels, setTokenLabels] = useState<McpTokenLabels>({ names: {} });
  const current = Boolean(user && sameMcpSelection(state.selection, user.id, organizationId));
  const configuration = current ? state.configuration : null;
  const userId = user?.id;
  const memberOrganizationId = organization?.id;

  useEffect(() => {
    if (userId && memberOrganizationId) void useMcpStore.getState().load(userId, memberOrganizationId);
    return () => { useMcpStore.getState().reset(); };
  }, [userId, memberOrganizationId]);

  useEffect(() => {
    if (organizationId) void loadFeatures(organizationId);
  }, [organizationId, loadFeatures]);

  const command = cliCommandName(configuration?.resource);
  const endpoint = configuration?.configured ? configuration.resource : "https://YOUR-TOKAMAK-GATEWAY/v1/mcp";
  const profile = `org-${organizationId}`;
  const login = `${command} mcp login --name ${profile} --api-url ${quoteMcpShellArgument(new URL(endpoint).origin)} --organization-id ${organizationId} --email ${quoteMcpShellArgument(user?.email ?? "YOUR_EMAIL")}`;
  const clientConfiguration = JSON.stringify({ mcpServers: { tokamak: { command, args: ["mcp", "serve", "--name", profile] } } }, null, 2);

  return <div className="space-y-6">
    {current && state.error && <ErrorBanner message={state.error} onRetry={() => user && void state.load(user.id, organizationId)} />}
    {!organization && <ErrorBanner message="Choose an organization to see its MCP connections." />}
    {current && state.loading && <p role="status">Loading connection settings…</p>}
    {configuration && !configuration.enabled && <ErrorBanner message={authority.canAdminister ? "MCP is turned off for this organization. Turn it on above so members can connect their clients." : "MCP is turned off for this organization. Ask an organization administrator to turn it on."} />}
    {configuration && !configuration.configured && <ErrorBanner message="MCP connection endpoints are not configured on this deployment." />}
    <Panel title="Your access" description="Connections stay bound to one organization, even if you switch workspaces.">
      <dl className="grid gap-4 text-sm sm:grid-cols-2">
        <div><dt className="text-muted-foreground">Verified account</dt><dd className="break-all font-medium">{user?.email ?? "Not signed in"}</dd></div>
        <div><dt className="text-muted-foreground">Bound organization</dt><dd className="font-medium">{organization?.name ?? "Unknown"} · {organizationId || "—"}</dd></div>
        <div><dt className="text-muted-foreground">Usage visibility</dt><dd>{!authority.rbacReady ? "Checking permissions…" : authority.canViewOrgUsage ? "Your usage and all members’ usage" : "Your usage only"}</dd></div>
        <div><dt className="text-muted-foreground">Insights visibility</dt><dd>{!authority.rbacReady ? "Checking permissions…" : authority.canViewInsights ? "Your insights and all members’ insights" : "Your insights only"}</dd></div>
      </dl>
      <p className="mt-4 text-xs text-muted-foreground">{features ? `Insights: ${features.insights ? "enabled" : "disabled"}. Generated summaries: ${features.insights_prompt_summaries ? "enabled" : "disabled"}.` : "Feature availability is not yet verified for this organization."} Consent and feature flags further restrict access. Permissions are checked on every request.</p>
      {authority.rbacUnavailable && <ErrorBanner message="Permissions could not be verified. No organization-wide access is assumed." onRetry={authority.retry} />}
    </Panel>
    <McpConnectPanel endpoint={endpoint} login={login} clientConfiguration={clientConfiguration} />
    <Panel title="Your connections" description="Revoke access at any time. Changes apply to subsequent requests; already returned data cannot be recalled.">
      {current && state.connections.length ? <ul className="divide-y divide-border">
        {state.connections.map((connection) => <li key={connection.id} className="flex flex-wrap items-center justify-between gap-3 py-3 text-sm">
          <div className="min-w-0"><p className="font-medium">{connection.client_id}{connection.revoked_at ? " · Revoked" : ""}</p>
            <p className="break-all text-xs text-muted-foreground">{connection.email} · Expires {new Date(connection.expires_at).toLocaleString()}</p>
            <p className="text-xs text-muted-foreground">Last used: {connection.last_used_at ? new Date(connection.last_used_at).toLocaleString() : "Not yet used"}</p>
            <p className="break-all text-xs text-muted-foreground">{connection.scopes.join(" · ")}</p></div>
          <Button size="sm" variant="outline" disabled={Boolean(connection.revoked_at) || state.revoking.includes(connection.id)} onClick={() => user && void state.revoke(user.id, organizationId, connection.id)}>Revoke</Button>
        </li>)}
      </ul> : <p className="text-sm text-muted-foreground">No connections loaded for this account and organization.</p>}
    </Panel>
    {organization && authority.rbacReady && authority.canAdminister && <OrganizationMcpTokens organizationId={organizationId} onLabels={setTokenLabels} />}
    {user && organization && authority.rbacReady && <McpActivity key={`${user.id}:${organizationId}:${authority.canAdminister}`} userId={user.id} organizationId={organizationId} canViewOrganization={authority.canAdminister} tokenLabels={tokenLabels} />}
    <Panel title="How data is provided" description="The same scoped data sources as Analytics and Insights, not a new billing system.">
      <div className="grid gap-4 text-sm sm:grid-cols-3">
        <div><h4 className="font-medium">1. Verify</h4><p className="mt-1 text-muted-foreground">Client → gateway → auth. Check the live grant, membership and permissions on every request.</p></div>
        <div><h4 className="font-medium">2. Read</h4><p className="mt-1 text-muted-foreground">Core pins the organization and permitted member. Usage reads token usage and rollups; insights read client sessions.</p></div>
        <div><h4 className="font-medium">3. Explain</h4><p className="mt-1 text-muted-foreground">Return structured, paginated data with scope, source and freshness. Generated summaries are cached-only and separately consented.</p></div>
      </div>
      <p className="mt-4 text-xs text-muted-foreground">Usage cost is not a wallet debit. Client-reported activity and cost are not billing evidence. Missing data is not zero usage. No model generation is triggered by an MCP read.</p>
    </Panel>
  </div>;
}

// McpConnectPanel leads with the one line a standard MCP client needs: it
// discovers OAuth, registers itself and opens the consent page. The local
// CLI bridge stays as the alternative for clients without OAuth.
function McpConnectPanel({ endpoint, login, clientConfiguration }: { endpoint: string; login: string; clientConfiguration: string }) {
  return <Panel title="Connect your client" description="Your client signs in through your browser. You approve each connection and can revoke it below.">
    <ol className="list-inside list-decimal space-y-4 text-sm">
      <li>Add Tokamak to Claude Code:<pre className="mt-2 overflow-x-auto rounded-lg bg-muted p-3 text-xs">{mcpAddCommand(endpoint)}</pre>
        <p className="mt-2 text-xs text-muted-foreground">Claude Desktop, Cursor and other clients with remote MCP and OAuth support take the same address: <code className="break-all">{endpoint}</code></p></li>
      <li>Your browser opens. Sign in, choose the organization and approve.</li>
      <li>Ask: “Show my Tokamak usage for the last seven days.”</li>
    </ol>
    <details className="mt-5 text-sm">
      <summary className="cursor-pointer font-medium">Alternative: the Tokamak CLI bridge (stdio)</summary>
      <ol className="mt-3 list-inside list-decimal space-y-4">
        <li>Run login in a POSIX shell, then review the organization and consent in your browser.<pre className="mt-2 overflow-x-auto rounded-lg bg-muted p-3 text-xs">{login}</pre></li>
        <li>Add this stdio server to a client supporting this JSON configuration format.<pre className="mt-2 overflow-x-auto rounded-lg bg-muted p-3 text-xs">{clientConfiguration}</pre></li>
      </ol>
    </details>
    <p className="mt-4 text-xs text-muted-foreground">An OAuth client needs no email header or <code>user_email</code> argument: the connection already names your account. If a client does send <code>X-Tokamak-User-Email</code>, it must be your own address.</p>
  </Panel>;
}
