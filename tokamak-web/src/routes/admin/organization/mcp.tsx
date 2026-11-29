import { createFileRoute, redirect } from "@tanstack/react-router";
import { PageHeader } from "@tokamak/ui";
import { McpOrganizationSettings } from "@/components/admin/mcp-organization-settings";
import { McpPage } from "@/components/mcp/mcp-page";
import { OrganizationSettingsTabs } from "@/components/workspace/organization-settings-tabs";
import { mcpConsentRedirect } from "@/lib/mcp-consent-redirect";

// Organization settings → MCP: the organization's MCP switch (org.admin), a
// member's own connections, organization tokens and activity. Open to every
// member — each connects their own client and the page shows them only what
// their permissions allow. The consent screen is the standalone
// /mcp/authorize; an old consent link to this tab forwards there.
function McpSettingsRoute() {
  return (
    <div className="space-y-6">
      <PageHeader as="h1" title="Organization settings" description="Connect AI clients to this organization's read-only Tokamak analytics. Each person's verified identity determines what their client can read." />
      <OrganizationSettingsTabs active="mcp" />
      <McpOrganizationSettings />
      <McpPage />
    </div>
  );
}

export const Route = createFileRoute("/admin/organization/mcp")({
  beforeLoad: ({ location }) => {
    const consent = mcpConsentRedirect(location.searchStr);
    if (consent) throw redirect({ href: consent, replace: true });
  },
  component: McpSettingsRoute,
});
