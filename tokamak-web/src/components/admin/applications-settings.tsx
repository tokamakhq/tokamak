import { useState } from "react";
import { Copy, KeyRound } from "lucide-react";
import {
  Badge,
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
  Switch,
  toast,
} from "@tokamak/ui";
import { ErrorBanner, Panel, formatRelative } from "@tokamak/analytics";
import { ConfirmDialog } from "@/components/agents/agent-dialogs";
import { HEADER_CELL, TableShell } from "@/components/people/people-cells";
import { useLoaded } from "@/components/people/people-data";
import {
  DELEGATION_SCOPES,
  applicationsErrorMessage,
  applicationsService,
  type Delegation,
  type DelegationScope,
  type DirectoryToken,
  type OrganizationApplication,
} from "@/services/applications-service";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { useAuth } from "@/stores/auth-store";
import { APPLICATION_SCOPE_CHANGED, useApplicationScope } from "./application-scope";
import { PlatformPermissions, useOrgPermission } from "@/stores/platform-rbac-store";

const SCOPE_LABEL: Record<DelegationScope, string> = {
  "tokamak.usage.read": "Usage and cost",
  "tokamak.insights.read": "Insights",
};
const EXPIRY_OPTIONS = [7, 30, 90, 180, 365];

/**
 * Organization settings → Applications. An admin enables connected
 * applications (example-app) and issues their directory tokens; every member
 * decides whether an enabled application may act for them on the MCP
 * resource. Keyed on the active organization so a switch remounts it.
 */
export function ApplicationsSettings() {
  const organization = useOrganizationStore((state) => resolveActiveOrganization(state.organizations, state.activeOrganizationId));
  const userId = useAuth((s) => s.user?.id);
  const switching = useOrganizationStore((s) => s.isSwitching);
  const canManage = useOrgPermission(PlatformPermissions.OrgAdmin, organization?.id);
  // An admin's enablement change decides what the member panel offers.
  const [revision, setRevision] = useState(0);
  if (!organization || switching) return null;
  return (
    <div className="space-y-6" key={`${userId}:${organization.id}`}>
      {canManage ? <OrganizationApplicationsPanel organizationId={organization.id} onChanged={() => setRevision((n) => n + 1)} /> : null}
      <MyDelegationsPanel key={revision} organizationPublicId={organization.public_id} organizationName={organization.name} />
    </div>
  );
}

/**
 * Account → Connected applications: the signed-in person's own consent in
 * the active organization. Every member reaches it from the account menu,
 * whatever their organization permissions; enabling applications and their
 * directory tokens stay in Organization settings for admins.
 */
export function MyApplicationConsent() {
  const organization = useOrganizationStore((state) => resolveActiveOrganization(state.organizations, state.activeOrganizationId));
  const userId = useAuth((s) => s.user?.id);
  const switching = useOrganizationStore((s) => s.isSwitching);
  if (!organization || switching) return null;
  return <MyDelegationsPanel key={`${userId}:${organization.id}`} organizationPublicId={organization.public_id} organizationName={organization.name} />;
}

function OrganizationApplicationsPanel({ organizationId, onChanged }: { organizationId: number; onChanged: () => void }) {
  const isCurrent = useApplicationScope(organizationId);
  const loaded = useLoaded(() => applicationsService.organization(organizationId), [organizationId], organizationId > 0);
  const [busy, setBusy] = useState<string | null>(null);
  const [issueFor, setIssueFor] = useState<OrganizationApplication | null>(null);
  const [revoke, setRevoke] = useState<DirectoryToken | null>(null);
  async function toggle(app: OrganizationApplication, enabled: boolean) {
    if (!isCurrent() || busy !== null) return;
    setBusy(app.id);
    try {
      await applicationsService.setEnabled(organizationId, app.id, enabled);
      if (!isCurrent()) return;
      toast.success(enabled ? `${app.name} enabled` : `${app.name} turned off; its directory tokens and delegations were revoked`);
    } catch (err) {
      if (!isCurrent()) return;
      toast.error(applicationsErrorMessage(err));
    }
    setBusy(null);
    loaded.reload();
    onChanged();
  }
  const apps = loaded.data?.applications ?? [];
  const tokens = loaded.data?.directory_tokens ?? [];
  return (
    <Panel
      title="Connected applications"
      description="Applications that sign people in with their Tokamak account. A member may enter an application in this organization only while it is enabled here, their membership is active and their account is not suspended."
    >
      {loaded.error ? <ErrorBanner message={loaded.error} onRetry={loaded.reload} /> : null}
      {loaded.loading && !loaded.data ? <p role="status" className="text-sm text-muted-foreground">Loading applications…</p> : null}
      <ul className="divide-y rounded-md border">
        {apps.map((app) => (
          <li key={app.id} className="flex flex-wrap items-center justify-between gap-4 p-4">
            <div className="min-w-0">
              <div className="flex items-center gap-2">
                <span className="font-medium">{app.name}</span>
                <Badge variant={app.enabled ? "default" : "secondary"}>{app.enabled ? "Enabled" : "Off"}</Badge>
              </div>
              <p className="mt-1 text-xs text-muted-foreground">
                Sign-in client <code>{app.client_id}</code>
                {app.enabled && app.enabled_at ? ` · enabled ${formatRelative(app.enabled_at)}` : ""}
              </p>
            </div>
            <div className="flex items-center gap-3">
              {app.enabled ? (
                <Button size="sm" variant="outline" onClick={() => setIssueFor(app)}><KeyRound className="size-4" aria-hidden />Create directory token</Button>
              ) : null}
              <Switch aria-label={`Enable ${app.name}`} checked={app.enabled} disabled={busy !== null} onCheckedChange={(enabled) => void toggle(app, enabled)} />
            </div>
          </li>
        ))}
        {loaded.data && apps.length === 0 ? <li className="p-4 text-sm text-muted-foreground">No applications are registered on this deployment.</li> : null}
      </ul>
      <h3 className="mt-6 text-sm font-medium">Directory tokens</h3>
      <p className="mt-1 text-xs text-muted-foreground">
        An application's server reads this organization's members and its change feed (joins, removals, role changes, suspensions) with a directory token. It reads nothing else and acts for no one. Turning an application off revokes its tokens.
      </p>
      <TableShell caption="Directory tokens this organization has issued">
        <thead className="border-b border-border bg-muted/40">
          <tr>
            <th scope="col" className={HEADER_CELL}>Token</th>
            <th scope="col" className={HEADER_CELL}>Application</th>
            <th scope="col" className={HEADER_CELL}>Last used</th>
            <th scope="col" className={HEADER_CELL}>Expires</th>
            <th scope="col" className={HEADER_CELL}>Status</th>
            <th scope="col" className={HEADER_CELL}><span className="sr-only">Actions</span></th>
          </tr>
        </thead>
        <tbody>
          {tokens.length === 0 ? (
            <tr><td colSpan={6} className="p-6 text-center text-sm text-muted-foreground">No directory tokens yet.</td></tr>
          ) : tokens.map((token) => (
            <tr key={token.id} className="border-b border-border last:border-b-0">
              <td className="p-3">
                <div className="font-medium">{token.name}</div>
                <div className="text-xs text-muted-foreground">Created {new Date(token.created_at).toLocaleDateString()}{token.created_by_name ? ` by ${token.created_by_name}` : ""}</div>
              </td>
              <td className="p-3 text-sm">{apps.find((app) => app.id === token.application_id)?.name ?? token.application_id}</td>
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
      {issueFor ? <CreateDirectoryTokenDialog organizationId={organizationId} app={issueFor} onClose={() => setIssueFor(null)} onCreated={loaded.reload} /> : null}
      {revoke ? (
        <ConfirmDialog
          open
          onOpenChange={(open) => { if (!open) setRevoke(null); }}
          title={`Revoke ${revoke.name}?`}
          description="The application's directory sync is refused from now on."
          confirmLabel="Revoke token"
          destructive
          onConfirm={async () => {
            if (!isCurrent()) return;
            try {
              await applicationsService.revokeDirectoryToken(organizationId, revoke.id);
              if (!isCurrent()) return;
              toast.success(`Revoked ${revoke.name}`);
            } catch (err) {
              if (!isCurrent()) return;
              toast.error(applicationsErrorMessage(err));
            }
            loaded.reload();
          }}
        />
      ) : null}
    </Panel>
  );
}

function CreateDirectoryTokenDialog({ organizationId, app, onClose, onCreated }: { organizationId: number; app: OrganizationApplication; onClose: () => void; onCreated: () => void }) {
  const isCurrent = useApplicationScope(organizationId);
  const [name, setName] = useState(`${app.id}-sync`);
  const [days, setDays] = useState("90");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [secret, setSecret] = useState<string | null>(null);
  async function submit(event: React.FormEvent) {
    event.preventDefault();
    if (busy) return;
    if (!isCurrent()) { setError(APPLICATION_SCOPE_CHANGED); return; }
    setBusy(true);
    setError(null);
    try {
      const created = await applicationsService.createDirectoryToken(organizationId, { application_id: app.id, name: name.trim(), expires_in_days: Number(days) });
      if (!isCurrent()) return;
      setSecret(created.secret);
      onCreated();
    } catch (err) {
      if (isCurrent()) setError(applicationsErrorMessage(err));
    } finally {
      if (isCurrent()) setBusy(false);
    }
  }
  async function copy() {
    if (!secret) return;
    try {
      await navigator.clipboard.writeText(secret);
      toast.success("Token copied");
    } catch {
      toast.error("Clipboard access was denied. Copy the token manually.");
    }
  }
  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{secret ? "Directory token created" : `Directory token for ${app.name}`}</DialogTitle>
          <DialogDescription>{secret ? "Copy it now; you won't see it again." : "It reads this organization's members and change feed only."}</DialogDescription>
        </DialogHeader>
        {secret ? (
          <>
            <div className="flex gap-2">
              <Input aria-label="Directory token" data-private="true" value={secret} readOnly className="min-w-0 flex-1 font-mono" />
              <Button type="button" onClick={() => void copy()}><Copy className="size-4" aria-hidden />Copy</Button>
            </div>
            <p className="rounded-md bg-muted/60 p-3 text-sm">Send it as <code>Authorization: Bearer &lt;token&gt;</code> to <code>/auth/directory/v1/members</code> and <code>/auth/directory/v1/events</code>.</p>
            <DialogFooter><Button onClick={onClose}>I saved the token</Button></DialogFooter>
          </>
        ) : (
          <form className="space-y-4" onSubmit={(e) => void submit(e)}>
            <div className="space-y-2">
              <Label htmlFor="directory-token-name">Token name</Label>
              <Input id="directory-token-name" value={name} onChange={(e) => setName(e.target.value)} maxLength={64} autoFocus />
            </div>
            <div className="space-y-2">
              <Label htmlFor="directory-token-expiry">Expires</Label>
              <Select value={days} onValueChange={setDays}>
                <SelectTrigger id="directory-token-expiry"><SelectValue /></SelectTrigger>
                <SelectContent>{EXPIRY_OPTIONS.map((d) => <SelectItem key={d} value={String(d)}>{d} days</SelectItem>)}</SelectContent>
              </Select>
            </div>
            {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
            <DialogFooter>
              <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
              <Button type="submit" disabled={busy || !name.trim()}>{busy ? "Creating…" : "Create token"}</Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  );
}

function MyDelegationsPanel({ organizationPublicId, organizationName }: { organizationPublicId: string; organizationName: string }) {
  const isCurrent = useApplicationScope(organizationPublicId);
  const loaded = useLoaded(() => applicationsService.delegations(), [organizationPublicId], true);
  const [grantFor, setGrantFor] = useState<{ id: string; name: string } | null>(null);
  const [revoke, setRevoke] = useState<Delegation | null>(null);
  const available = (loaded.data?.available ?? []).filter((entry) => entry.organization_id === organizationPublicId);
  const live = (applicationId: string) =>
    (loaded.data?.delegations ?? []).find((d) => d.organization_id === organizationPublicId && d.application_id === applicationId && d.status === "active");
  return (
    <Panel
      title="Let an application act for you"
      description={`An enabled application can read Tokamak analytics as you in ${organizationName} only if you allow it here. It never gets more than you can read yourself, and you can withdraw at any time.`}
    >
      {loaded.error ? <ErrorBanner message={loaded.error} onRetry={loaded.reload} /> : null}
      {loaded.loading && !loaded.data ? <p role="status" className="text-sm text-muted-foreground">Loading…</p> : null}
      {loaded.data && available.length === 0 ? <p className="text-sm text-muted-foreground">No application is enabled for this organization.</p> : null}
      <ul className="divide-y rounded-md border empty:hidden">
        {available.map((entry) => {
          const current = live(entry.application_id);
          return (
            <li key={entry.application_id} className="flex flex-wrap items-center justify-between gap-4 p-4">
              <div>
                <div className="flex items-center gap-2">
                  <span className="font-medium">{entry.application_name}</span>
                  <Badge variant={current ? "default" : "secondary"}>{current ? "Allowed" : "Not allowed"}</Badge>
                </div>
                <p className="mt-1 text-xs text-muted-foreground">
                  {current
                    ? `${current.scopes.map((s) => SCOPE_LABEL[s]).join(" and ")} · until ${new Date(current.expires_at).toLocaleDateString()}`
                    : "It cannot read anything as you."}
                </p>
              </div>
              <div className="flex gap-2">
                <Button size="sm" variant={current ? "outline" : "default"} onClick={() => setGrantFor({ id: entry.application_id, name: entry.application_name })}>{current ? "Change" : "Allow"}</Button>
                {current ? <Button size="sm" variant="outline" className="text-destructive" onClick={() => setRevoke(current)}>Withdraw</Button> : null}
              </div>
            </li>
          );
        })}
      </ul>
      {grantFor ? (
        <GrantDelegationDialog organizationPublicId={organizationPublicId} app={grantFor} maxDays={loaded.data?.max_days ?? 365}
          onClose={() => setGrantFor(null)} onSaved={loaded.reload} />
      ) : null}
      {revoke ? (
        <ConfirmDialog
          open
          onOpenChange={(open) => { if (!open) setRevoke(null); }}
          title="Withdraw your permission?"
          description="The application can no longer read anything as you. What it already read cannot be recalled."
          confirmLabel="Withdraw"
          destructive
          onConfirm={async () => {
            if (!isCurrent()) return;
            try {
              await applicationsService.revokeDelegation(revoke.id);
              if (!isCurrent()) return;
              toast.success("Permission withdrawn");
            } catch (err) {
              if (!isCurrent()) return;
              toast.error(applicationsErrorMessage(err));
            }
            loaded.reload();
          }}
        />
      ) : null}
    </Panel>
  );
}

function GrantDelegationDialog({ organizationPublicId, app, maxDays, onClose, onSaved }: { organizationPublicId: string; app: { id: string; name: string }; maxDays: number; onClose: () => void; onSaved: () => void }) {
  const isCurrent = useApplicationScope(organizationPublicId);
  const [scopes, setScopes] = useState<DelegationScope[]>(["tokamak.usage.read"]);
  const [days, setDays] = useState("90");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  async function submit(event: React.FormEvent) {
    event.preventDefault();
    if (busy) return;
    if (!isCurrent()) { setError(APPLICATION_SCOPE_CHANGED); return; }
    if (scopes.length === 0) {
      setError("Choose at least one kind of data.");
      return;
    }
    setBusy(true);
    setError(null);
    try {
      await applicationsService.createDelegation({ organization_id: organizationPublicId, application_id: app.id, scopes, expires_in_days: Number(days) });
      if (!isCurrent()) return;
      toast.success(`${app.name} may act for you`);
      onSaved();
      onClose();
    } catch (err) {
      if (isCurrent()) setError(applicationsErrorMessage(err));
    } finally {
      if (isCurrent()) setBusy(false);
    }
  }
  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Allow {app.name} to act for you</DialogTitle>
          <DialogDescription>It reads this data as you, never beyond your own permissions. This replaces any earlier permission.</DialogDescription>
        </DialogHeader>
        <form className="space-y-4" onSubmit={(e) => void submit(e)}>
          <fieldset className="space-y-2">
            <legend className="text-sm font-medium">Data it can read as you</legend>
            {DELEGATION_SCOPES.map((scope) => (
              <label key={scope} className="flex items-center gap-3 text-sm">
                <input type="checkbox" checked={scopes.includes(scope)}
                  onChange={(e) => setScopes((previous) => (e.target.checked ? [...previous, scope] : previous.filter((entry) => entry !== scope)))} />
                {SCOPE_LABEL[scope]}
              </label>
            ))}
          </fieldset>
          <div className="space-y-2">
            <Label htmlFor="delegation-expiry">For</Label>
            <Select value={days} onValueChange={setDays}>
              <SelectTrigger id="delegation-expiry"><SelectValue /></SelectTrigger>
              <SelectContent>{EXPIRY_OPTIONS.filter((d) => d <= maxDays).map((d) => <SelectItem key={d} value={String(d)}>{d} days</SelectItem>)}</SelectContent>
            </Select>
          </div>
          {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
            <Button type="submit" disabled={busy}>{busy ? "Saving…" : "Allow"}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
