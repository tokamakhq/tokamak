import { createFileRoute, redirect } from "@tanstack/react-router";
import { mcpConsentRedirect } from "@/lib/mcp-consent-redirect";

// The MCP page moved to Organization settings → MCP, and the consent screen
// to the standalone /mcp/authorize. This path stays because older auth
// deployments and CLI-printed consent links name it (and /settings saves it
// as the post-login return address): a consent link forwards to
// /mcp/authorize with the authorization query intact, anything else to the
// MCP tab.
export const Route = createFileRoute("/settings/integrations/mcp")({
  beforeLoad: ({ location }) => {
    const consent = mcpConsentRedirect(location.searchStr);
    if (consent) throw redirect({ href: consent, replace: true });
    throw redirect({ to: "/admin/organization/mcp", replace: true });
  },
});
