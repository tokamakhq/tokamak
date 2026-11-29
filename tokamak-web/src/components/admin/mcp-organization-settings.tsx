import { useEffect, useState } from "react";
import { Badge, Button, Input, Switch } from "@tokamak/ui";
import { X } from "lucide-react";
import { identityDomainsDraft } from "@/services/mcp-service";
import { organizationActiveService } from "@/services/admin-service";
import { ErrorBanner, Panel } from "@tokamak/analytics";
import { useAuth } from "@/stores/auth-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { PlatformPermissions, useOrgPermission } from "@/stores/platform-rbac-store";
import { useMcpOrganizationStore } from "@/stores/mcp-organization-store";
import { sameMcpSelection } from "@/stores/mcp-store";

export function McpOrganizationSettings() {
  const userId = useAuth((state) => state.user?.id);
  const organizationId = useOrganizationStore((state) => resolveActiveOrganization(state.organizations, state.activeOrganizationId)?.id);
  const canManage = useOrgPermission(PlatformPermissions.OrgAdmin, organizationId);
  if (!userId || !organizationId || !canManage) return null;
  return <McpSettingsPanel key={`${userId}:${organizationId}`} userId={userId} organizationId={organizationId} />;
}

function McpSettingsPanel({ userId, organizationId }: { userId: string; organizationId: number }) {
  const state = useMcpOrganizationStore();
  const current = sameMcpSelection(state.selection, userId, organizationId);
  useEffect(() => {
    void useMcpOrganizationStore.getState().load(userId, organizationId);
    return () => useMcpOrganizationStore.getState().reset();
  }, [userId, organizationId]);
  return <Panel title="Insights & usage MCP" description="Choose whether members can connect AI clients to this organization's read-only analytics.">
    {current && state.error && <ErrorBanner message={state.error} onRetry={() => void state.load(userId, organizationId)} />}
    <div className="flex items-center justify-between gap-4">
      <label htmlFor="organization-mcp-enabled" className="text-sm font-medium">Enable MCP for this organization</label>
      <Switch id="organization-mcp-enabled" checked={current && state.settings?.enabled === true}
        disabled={!current || !state.settings || state.loading || state.saving}
        onCheckedChange={(enabled) => void state.save(userId, organizationId, enabled)} />
    </div>
    <p className="mt-3 text-sm text-muted-foreground">Members must authorize their own connections. Their permissions and consent determine what each client can read. Turning MCP off revokes existing connections and blocks new ones. After re-enabling, members must connect again.</p>
    {current && (state.loading || state.saving) && <p role="status" className="mt-2 text-sm text-muted-foreground">{state.saving ? "Saving MCP settings…" : "Loading MCP settings…"}</p>}
    {current && state.settings && <div className="mt-5 flex items-start justify-between gap-4 border-t pt-4">
      <div>
        <label htmlFor="organization-mcp-legacy-email" className="text-sm font-medium">Let tokens act for a member named by email</label>
        <p className="mt-1 text-xs text-muted-foreground">The older way for a server to answer for a person: it sends <code>X-Tokamak-User-Email</code>, and Tokamak trusts the address. Turn this off once your servers send <code>X-Tokamak-Act-For</code>, which needs the member's own permission under Applications.</p>
      </div>
      <Switch id="organization-mcp-legacy-email" checked={state.settings.legacy_email_actor === true} disabled={state.saving}
        onCheckedChange={(on) => void state.saveLegacyEmailActor(userId, organizationId, on)} />
    </div>}
    {current && state.settings && <IdentityDomains key={(state.settings.identity_domains ?? []).join(",")} userId={userId} organizationId={organizationId} saved={state.settings.identity_domains ?? []} />}
  </Panel>;
}

// IdentityDomains edits the domains one directory serves. A service token
// asked to act for an address no member has exactly may then name the member
// with the same name on another of these domains — only if exactly one live
// member matches. Only list domains where a name is one person on every one
// (a Google Workspace alias domain), never a domain people merely may join from.
function IdentityDomains({ userId, organizationId, saved }: { userId: string; organizationId: number; saved: string[] }) {
  const state = useMcpOrganizationStore();
  const [domains, setDomains] = useState<string[]>(saved);
  const [input, setInput] = useState("");
  const [suggestionError, setSuggestionError] = useState<string | null>(null);
  const add = (value: string) => {
    const next = identityDomainsDraft([...domains, value]);
    if (next.length !== domains.length) setDomains(next);
    setInput("");
  };
  const changed = identityDomainsDraft(domains).join(",") !== identityDomainsDraft(saved).join(",");
  const tooFew = domains.length === 1;
  async function applyEnrollmentDomains() {
    setSuggestionError(null);
    try {
      const settings = await organizationActiveService.getSettings();
      setDomains(identityDomainsDraft([...domains, ...settings.allowed_email_domains]));
    } catch (error) {
      setSuggestionError(error instanceof Error ? error.message : "Could not read the enrollment domains.");
    }
  }
  return <div className="mt-5 border-t pt-4">
    <h3 className="text-sm font-medium">Same people on these domains</h3>
    <p className="mt-1 text-xs text-muted-foreground">For agents that answer for a person, such as a Slack assistant. If someone is asked for as <code>name@one-domain</code> and no member has exactly that address, the member with the same name on another of these domains is used, but only if there is exactly one. List only domains where a name is the same person everywhere, such as a Google Workspace alias domain, not every domain people may join from.</p>
    {suggestionError && <p role="alert" className="mt-2 text-xs text-destructive">{suggestionError}</p>}
    <div className="mt-3 flex flex-wrap items-center gap-2 rounded-md border bg-background p-2">
      {domains.map((domain) => <Badge key={domain} variant="secondary" className="gap-1 px-2 py-0.5 text-xs">
        @{domain}
        <button type="button" onClick={() => setDomains(domains.filter((entry) => entry !== domain))} className="ml-1 rounded hover:bg-muted-foreground/20" aria-label={`Remove identity domain ${domain}`}><X className="size-3" /></button>
      </Badge>)}
      <Input aria-label="Add identity domain" value={input} onChange={(event) => setInput(event.target.value)} onBlur={() => input && add(input)}
        onKeyDown={(event) => { if (event.key === "Enter" || event.key === ",") { event.preventDefault(); add(input); } }}
        placeholder={domains.length === 0 ? "example.com" : "Add domain…"} className="h-7 min-w-[140px] flex-1 border-0 p-0 text-xs focus-visible:ring-0" />
    </div>
    {tooFew && <p className="mt-2 text-xs text-muted-foreground">Add at least one more domain, or remove this one.</p>}
    <div className="mt-3 flex flex-wrap gap-2">
      <Button size="sm" disabled={!changed || tooFew || state.saving} onClick={() => void state.saveIdentityDomains(userId, organizationId, domains)}>Save identity domains</Button>
      <Button size="sm" variant="outline" disabled={state.saving} onClick={() => void applyEnrollmentDomains()}>Use enrollment domains</Button>
    </div>
  </div>;
}
