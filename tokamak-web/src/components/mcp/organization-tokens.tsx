import { useEffect, useState } from "react";
import { Copy, Eye, EyeOff, PlugZap } from "lucide-react";
import {
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
  Label,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  toast,
} from "@tokamak/ui";
import { ErrorBanner, Panel, formatRelative } from "@tokamak/analytics";
import { ConfirmDialog } from "@/components/agents/agent-dialogs";
import { HEADER_CELL, TableShell } from "@/components/people/people-cells";
import { useLoaded } from "@/components/people/people-data";
import { ORGANIZATION_MCP_SCOPES, mcpService, type CreatedOrganizationMcpToken, type OrganizationMcpScope, type OrganizationMcpToken } from "@/services/mcp-service";
import { useAuth } from "@/stores/auth-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { APPLICATION_SCOPE_CHANGED, useApplicationScope } from "@/components/admin/application-scope";
import { MCP_TOKEN_EXPIRY_OPTIONS, MCP_TOKEN_SCOPE_LABEL, loadMcpApplications, mcpApplicationSelectionError, mcpTokenErrorMessage, mcpTokenScopeSummary, type McpTokenLabels } from "./organization-tokens-model";

/**
 * The organization's MCP service tokens, for its administrators. A token
 * belongs to the organization, not to a person or an agent.
 */
export function OrganizationMcpTokens({ organizationId, onLabels }: { organizationId: number; onLabels?: (labels: McpTokenLabels) => void }) {
  const userId = useAuth((s) => s.user?.id);
  const switching = useOrganizationStore((s) => s.isSwitching);
  const activeId = useOrganizationStore((s) => resolveActiveOrganization(s.organizations, s.activeOrganizationId)?.id);
  if (switching || (activeId !== undefined && activeId !== organizationId)) return null;
  return <OrganizationMcpTokensPanel key={`${userId}:${organizationId}`} organizationId={organizationId} onLabels={onLabels} />;
}

function OrganizationMcpTokensPanel({ organizationId, onLabels }: { organizationId: number; onLabels?: (labels: McpTokenLabels) => void }) {
  const isCurrent = useApplicationScope(organizationId);
  const loaded = useLoaded(() => mcpService.serviceTokens(organizationId), [organizationId], organizationId > 0);
  const [createOpen, setCreateOpen] = useState(false);
  const [revoke, setRevoke] = useState<OrganizationMcpToken | null>(null);
  const tokens = loaded.data?.tokens ?? [];
  const issuable = loaded.data?.issuable_scopes ?? [];
  useEffect(() => {
    if (!onLabels) return;
    const names: Record<string, string> = {};
    let principalUserId: string | undefined;
    for (const token of loaded.data?.tokens ?? []) {
      names[token.id] = token.name;
      if (token.principal_user_id > 0) principalUserId = String(token.principal_user_id);
    }
    onLabels({ principalUserId, names });
  }, [loaded.data, onLabels]);
  return (
    <Panel
      title="MCP tokens"
      description="A server such as a Slack bot connects with an organization MCP token instead of a person's login. The token belongs to this organization, not to a person or an agent. Its access depends on its application binding and the scopes chosen when it was created."
    >
      <div className="space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <p className="max-w-2xl text-sm text-muted-foreground">
            A token issued to a connected application may answer for one member who allowed it (Organization settings → Applications) by sending their account id in <code>X-Tokamak-Act-For</code>: the request then reads as that member, never beyond their own permissions or what they allowed. Where the organization still allows it, a server may instead name a member in <code>X-Tokamak-User-Email</code>, taken from its own sign-in (for example Slack's verified profile), never from a model or a message.
          </p>
          <Button onClick={() => setCreateOpen(true)} disabled={loaded.loading && !loaded.data}><PlugZap className="size-4" aria-hidden />Create MCP token</Button>
        </div>
        {loaded.error ? <ErrorBanner message="MCP tokens could not be loaded." onRetry={loaded.reload} /> : null}
        <TableShell caption="MCP tokens this organization holds or has held">
          <thead className="border-b border-border bg-muted/40">
            <tr>
              <th scope="col" className={HEADER_CELL}>Token</th>
              <th scope="col" className={HEADER_CELL}>Access</th>
              <th scope="col" className={HEADER_CELL}>Last used</th>
              <th scope="col" className={HEADER_CELL}>Expires</th>
              <th scope="col" className={HEADER_CELL}>Status</th>
              <th scope="col" className={HEADER_CELL}><span className="sr-only">Actions</span></th>
            </tr>
          </thead>
          <tbody>
            {loaded.loading && !loaded.data ? (
              <tr><td colSpan={6} className="p-6 text-center text-sm text-muted-foreground">Loading MCP tokens…</td></tr>
            ) : tokens.length === 0 ? (
              <tr><td colSpan={6} className="p-6 text-center text-sm text-muted-foreground">No MCP tokens yet.</td></tr>
            ) : tokens.map((token) => (
              <tr key={token.id} className="border-b border-border last:border-b-0">
                <td className="p-3">
                  <div className="font-medium">{token.name}</div>
                  {token.application_id ? <div className="text-xs text-muted-foreground">Issued to {token.application_id}</div> : null}
                  <div className="text-xs text-muted-foreground">Created {new Date(token.created_at).toLocaleDateString()}{token.created_by_name ? ` by ${token.created_by_name}` : ""}</div>
                </td>
                <td className="p-3 text-sm">{mcpTokenScopeSummary(token.scopes)}</td>
                <td className="p-3 text-sm text-muted-foreground">{token.last_used_at ? formatRelative(token.last_used_at) : "Never"}</td>
                <td className="p-3 text-sm">{new Date(token.expires_at).toLocaleDateString()}</td>
                <td className="p-3 text-sm capitalize">{token.status}</td>
                <td className="p-3 text-right">
                  {token.status === "active" ? <Button size="sm" variant="outline" className="text-destructive" onClick={() => setRevoke(token)}>Revoke</Button> : null}
                </td>
              </tr>
            ))}
          </tbody>
        </TableShell>
        <p className="text-xs text-muted-foreground">
          Turning MCP off for the organization revokes every token at once. To rotate, create the new token, switch the server over, then revoke the old one.{loaded.data?.max_active ? ` An organization holds at most ${loaded.data.max_active} active tokens.` : ""}
        </p>
      </div>
      {createOpen ? <CreateMcpTokenDialog organizationId={organizationId} issuable={issuable} onClose={() => setCreateOpen(false)} onCreated={loaded.reload} /> : null}
      {revoke ? (
        <ConfirmDialog
          open
          onOpenChange={(open) => { if (!open) setRevoke(null); }}
          title={`Revoke ${revoke.name}?`}
          description="Requests with this token are refused from now on. Data it already returned cannot be recalled."
          confirmLabel="Revoke token"
          destructive
          onConfirm={async () => {
            if (!isCurrent()) return;
            try {
              await mcpService.revokeServiceToken(organizationId, revoke.id);
              if (!isCurrent()) return;
              toast.success(`Revoked ${revoke.name}`);
            } catch (err) {
              if (!isCurrent()) return;
              toast.error(mcpTokenErrorMessage(err));
            }
            loaded.reload();
          }}
        />
      ) : null}
    </Panel>
  );
}

export function CreateMcpTokenDialog({ organizationId, issuable, onClose, onCreated }: { organizationId: number; issuable: OrganizationMcpScope[]; onClose: () => void; onCreated: () => void }) {
  const isCurrent = useApplicationScope(organizationId);
  const [name, setName] = useState("");
  const [days, setDays] = useState("90");
  const [scopes, setScopes] = useState<OrganizationMcpScope[]>(() => (issuable.includes("tokamak.usage.read") ? ["tokamak.usage.read"] : []));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [created, setCreated] = useState<CreatedOrganizationMcpToken | null>(null);
  const [application, setApplication] = useState("");
  // Only the explicit no-registry capability permits organization-only selection.
  const apps = useLoaded(() => loadMcpApplications(organizationId), [organizationId], organizationId > 0);
  const applicationError = mcpApplicationSelectionError(apps, application);

  async function submit(event: React.FormEvent) {
    event.preventDefault();
    if (busy) return;
    if (applicationError) { setError(applicationError); return; }
    const trimmed = name.trim();
    if (!trimmed) {
      setError("Give the token a name, for example slack-bot.");
      return;
    }
    if (scopes.length === 0) {
      setError("Choose at least one kind of data.");
      return;
    }
    // A write must act in the organization the dialog was opened in.
    if (!isCurrent()) {
      setError(APPLICATION_SCOPE_CHANGED);
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const out = await mcpService.createServiceToken(organizationId, { name: trimmed, scopes, expires_in_days: Number(days), ...(application !== "none" ? { application_id: application } : {}) });
      if (!isCurrent()) return;
      setCreated(out);
      onCreated();
    } catch (err) {
      if (isCurrent()) setError(mcpTokenErrorMessage(err));
    } finally {
      if (isCurrent()) setBusy(false);
    }
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{created ? `New MCP token ${created.token.name}` : "Create an MCP token"}</DialogTitle>
          <DialogDescription>
            {created ? (created.token.application_id ? "Use it with a verified member who allowed this application." : "The token works right away.") : "Choose application-bound member access or organization-only access. Anyone who can see what the connected server posts sees that data too."}
          </DialogDescription>
        </DialogHeader>
        {created ? (
          <>
            <McpSecret secret={created.secret} />
            <McpEndpoint endpoint={created.endpoint} token={created.token} />
            <DialogFooter><Button onClick={onClose}>I saved the token</Button></DialogFooter>
          </>
        ) : (
          <form className="space-y-4" onSubmit={(e) => void submit(e)}>
            <div className="space-y-2">
              <Label htmlFor="mcp-token-name">Token name</Label>
              <Input id="mcp-token-name" value={name} onChange={(e) => setName(e.target.value)} maxLength={64} placeholder="slack-bot" autoFocus />
            </div>
            <fieldset className="space-y-2">
              <legend className="text-sm font-medium">Data it can read</legend>
              {ORGANIZATION_MCP_SCOPES.map((scope) => (
                <label key={scope} className="flex items-start gap-3 text-sm">
                  <input
                    type="checkbox"
                    className="mt-1"
                    checked={scopes.includes(scope)}
                    disabled={!issuable.includes(scope)}
                    onChange={(e) => setScopes((previous) => (e.target.checked ? [...previous, scope] : previous.filter((entry) => entry !== scope)))}
                  />
                  <span>
                    {MCP_TOKEN_SCOPE_LABEL[scope]}
                    {!issuable.includes(scope) ? <span className="block text-xs text-muted-foreground">{scope === "tokamak.usage.read" ? "Needs usage-limit management in this organization." : "Needs organization admin."}</span> : null}
                  </span>
                </label>
              ))}
              <p className="text-xs text-muted-foreground">Generated summaries are never available to an MCP token.</p>
            </fieldset>
            {apps.loading ? <p role="status" className="text-sm text-muted-foreground">Loading connected applications…</p> : null}
            {apps.error ? <ErrorBanner message="Connected applications could not be loaded. No token can be created until this succeeds." onRetry={apps.reload} /> : null}
            {!apps.loading && !apps.error && apps.data !== null ? (
              <div className="space-y-2">
                <Label htmlFor="mcp-token-application">Issued to</Label>
                <Select value={application} onValueChange={setApplication}>
                  <SelectTrigger id="mcp-token-application"><SelectValue placeholder="Choose application or organization only" /></SelectTrigger>
                  <SelectContent>
                    <SelectItem value="none">No application (organization only)</SelectItem>
                    {(apps.data ?? []).map((app) => <SelectItem key={app.id} value={app.id}>{app.name}</SelectItem>)}
                  </SelectContent>
                </Select>
                <p className="text-xs text-muted-foreground">Only a token issued to an application can act for members who allowed it.</p>
              </div>
            ) : null}
            <div className="space-y-2">
              <Label htmlFor="mcp-token-expiry">Expires</Label>
              <Select value={days} onValueChange={setDays}>
                <SelectTrigger id="mcp-token-expiry"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {MCP_TOKEN_EXPIRY_OPTIONS.map((o) => <SelectItem key={o.days} value={String(o.days)}>{o.label}</SelectItem>)}
                </SelectContent>
              </Select>
            </div>
            {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
            <DialogFooter>
              <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
              <Button type="submit" disabled={busy || issuable.length === 0 || applicationError !== null}>{busy ? "Creating…" : "Create token"}</Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  );
}

/** The one-time secret of a freshly minted MCP token. Never stored client-side. */
function McpSecret({ secret }: { secret: string }) {
  const [revealed, setRevealed] = useState(false);
  const [copyError, setCopyError] = useState<string | null>(null);
  async function copy() {
    try {
      await navigator.clipboard.writeText(secret);
      setCopyError(null);
      toast.success("Token copied");
    } catch {
      setCopyError("Clipboard access was denied. Reveal the token and copy it manually before closing.");
    }
  }
  return (
    <div className="space-y-2">
      <Label htmlFor="mcp-token-secret">MCP token</Label>
      <div className="flex flex-wrap gap-2">
        <Input id="mcp-token-secret" data-private="true" type={revealed ? "text" : "password"} value={secret} readOnly autoComplete="off" className="min-w-0 flex-1 font-mono" />
        <Button type="button" variant="outline" onClick={() => setRevealed((v) => !v)}>
          {revealed ? <EyeOff className="size-4" aria-hidden /> : <Eye className="size-4" aria-hidden />}
          {revealed ? "Hide" : "Reveal"}
        </Button>
        <Button type="button" onClick={() => void copy()}><Copy className="size-4" aria-hidden />Copy</Button>
      </div>
      {copyError ? <p role="alert" className="text-sm text-destructive">{copyError}</p> : null}
    </div>
  );
}

export function McpEndpoint({ endpoint, token }: { endpoint: string; token: OrganizationMcpToken }) {
  async function copy() {
    try {
      await navigator.clipboard.writeText(endpoint);
      toast.success("Endpoint copied");
    } catch {
      toast.error("Clipboard access was denied. Copy the endpoint manually.");
    }
  }
  return (
    <div className="space-y-3 text-sm">
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1">
        <dt className="text-muted-foreground">MCP endpoint</dt>
        <dd className="flex items-center gap-2 break-all font-mono text-xs leading-5">{endpoint}<Button type="button" size="sm" variant="ghost" aria-label="Copy endpoint" onClick={() => void copy()}><Copy className="size-3.5" aria-hidden /></Button></dd>
        <dt className="text-muted-foreground">Access</dt>
        <dd>{mcpTokenScopeSummary(token.scopes)} · read-only</dd>
        <dt className="text-muted-foreground">Expires</dt>
        <dd>{new Date(token.expires_at).toLocaleDateString()}</dd>
      </dl>
      <p className="rounded-md bg-muted/60 p-3">
        Send it as <code>Authorization: Bearer &lt;token&gt;</code> to the endpoint. {token.application_id
          ? <>For member-scoped requests, your server must send the verified member's public account id (<code>usr_…</code>) in <code>X-Tokamak-Act-For</code>. Linking an account is not consent: the member must allow this application in Connected applications, and access is limited by their permissions, their consent scopes and this token's scopes.</>
          : <>Without a member header it reads as the organization. Where legacy email access is allowed, your server may send a member's verified email in <code>X-Tokamak-User-Email</code>; never take that identity from a model or message.</>}
        {" "}Copy the token now; you won't see it again.
      </p>
    </div>
  );
}
