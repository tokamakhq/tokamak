import { useLayoutEffect, useMemo, useState } from "react";
import { Link, useLocation, useNavigate, useParams } from "@tanstack/react-router";
import { ArrowLeft, Bot, Building2, KeyRound, Users } from "lucide-react";
import {
  Badge,
  Button,
  Input,
  Label,
  PageHeader,
  Textarea,
  toast,
} from "@tokamak/ui";
import {
  type AnalyticsQuery,
  type AnalyticsSource,
  EmptyState,
  ErrorBanner,
  formatInt,
  formatRelative,
  invalidateAnalytics,
  queryKey,
  useAnalyticsQuery,
} from "@tokamak/analytics";
import { HEADER_CELL, TableShell } from "@/components/people/people-cells";
import { useLoaded, useTeamsDirectory } from "@/components/people/people-data";
import { periodWindow, readPeriod } from "@/components/people/period-bar";
import { UrlAnalyticsWorkspace } from "@/components/workspace/url-analytics-workspace";
import { searchAsStrings, tidySearch, type SearchRecord } from "@/lib/search-record";
import { useOrgUsageAuthority } from "@/lib/usage-authority";
import { agentService, type AgentKey, type ManagedAgent } from "@/services/agent-service";
import { useAuth } from "@/stores/auth-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { useUIPreferences } from "@/stores/ui-preferences-store";
import { DetailModeToggle } from "@/components/workspace/detail-mode-toggle";
import { AgentCaptureCard, AgentCapturePill, AgentCapturedData } from "./agent-capture";
import { ConfirmDialog, CreateAgentKeyDialog } from "./agent-dialogs";
import { agentUsageSource } from "./agent-usage";
import { StatusPill } from "./managed-agents";
import { AGENT_CAPTURE_LABEL, agentCaptureMode, agentErrorMessage, agentNameError, clientsSeen, describeAgentEvent, expiringSoon, managedByLabel, ownerLabel, usageReach } from "./managed-agents-model";

type Section = "overview" | "keys" | "activity" | "settings";

/** /agents/sa_… — one managed agent. */
export function ManagedAgentDetailPage() {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  const params = useParams({ strict: false }) as { agentId?: string };
  return <ScopedAgentDetail key={`${userId}:${orgId}:${params.agentId}`} agentId={String(params.agentId ?? "")} />;
}

function ScopedAgentDetail({ agentId }: { agentId: string }) {
  const location = useLocation();
  const navigate = useNavigate();
  const search = useMemo(() => searchAsStrings(location.search as SearchRecord), [location.search]);
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const org = resolveActiveOrganization(organizations, activeOrganizationId);
  const user = useAuth((s) => s.user);
  const authority = useOrgUsageAuthority(org?.id);
  const depth = useUIPreferences((s) => s.detailMode);
  const identity = useMemo(() => ({ userId: user?.id ?? "anonymous", organizationId: org?.id ?? null }), [user?.id, org?.id]);
  useLayoutEffect(() => {
    invalidateAnalytics();
  }, [identity]);

  const loaded = useLoaded(() => agentService.get(agentId), [agentId, org?.id], Boolean(org?.id && agentId));
  const teams = useTeamsDirectory(org?.id);
  // A write answers with the agent as it now stands; keep that until a fetch
  // returns something at least as new.
  const [written, setAgent] = useState<ManagedAgent | null>(null);
  const fetched = loaded.data?.agent ?? null;
  const agent = written && (!fetched || written.updated_at >= fetched.updated_at) ? written : fetched;
  // The server decides per agent: an organization agent is managed by org
  // owners/admins, a team's agent also by that team's owners/admins.
  const canManage = agent?.can_manage === true;
  const orgUsage = authority.rbacReady && authority.canViewOrgUsage;
  // Below org usage standing, whoever may manage a team's agent is that
  // team's owner/admin, and reads its usage on the team's surface.
  const reach = agent ? usageReach(agent, orgUsage, canManage && agent.team_id ? [agent.team_id] : []) : null;

  const sections: { id: Section; label: string }[] = [
    { id: "overview", label: "Overview" },
    ...(canManage ? [{ id: "keys" as const, label: "Keys" }] : []),
    ...(canManage ? [{ id: "activity" as const, label: "Activity" }, { id: "settings" as const, label: "Settings" }] : []),
  ];
  const requested = (search.section ?? "overview") as Section;
  const section: Section = sections.some((s) => s.id === requested) ? requested : "overview";
  const [keyOpen, setKeyOpen] = useState(false);
  const [disableOpen, setDisableOpen] = useState(false);
  const [keysVersion, setKeysVersion] = useState(0);

  const notFound = loaded.error && /not found|no longer exists/i.test(loaded.error);
  if (notFound) {
    return (
      <div className="space-y-4">
        <BackLink />
        <EmptyState title="Agent not found" description="This agent does not exist in the active organization, or it was deleted." />
      </div>
    );
  }
  if (!agent) {
    return (
      <div className="space-y-4">
        <BackLink />
        {loaded.error ? <ErrorBanner message="The agent could not be loaded." onRetry={loaded.reload} /> : <p role="status" className="text-sm text-muted-foreground">Loading agent…</p>}
      </div>
    );
  }

  async function toggle(disabled: boolean) {
    if (!agent) return;
    const next = await agentService.setDisabled(agent.id, disabled);
    setAgent(next);
    toast.success(disabled ? `Disabled ${next.name}. Its keys stopped working.` : `Enabled ${next.name}`);
  }

  return (
    <div className="min-w-0 space-y-6">
      <BackLink />
      <PageHeader
        as="h1"
        title={agent.name}
        icon={<span aria-hidden className="grid size-10 place-items-center rounded-lg bg-muted"><Bot className="size-5 text-muted-foreground" /></span>}
        description={agent.description || "No purpose written yet."}
        actions={
          <div className="flex flex-wrap items-center gap-2">
            <DetailModeToggle />
            {canManage && agent.status === "active" ? <Button variant="outline" onClick={() => setKeyOpen(true)}><KeyRound className="size-4" aria-hidden />Create key</Button> : null}
            {canManage ? (agent.status === "active"
              ? <Button variant="outline" className="text-destructive" onClick={() => setDisableOpen(true)}>Disable agent</Button>
              : <Button variant="outline" onClick={() => void toggle(false).catch((e) => toast.error(agentErrorMessage(e)))}>Enable agent</Button>) : null}
          </div>
        }
      />
      <div className="flex flex-wrap items-center gap-2 text-sm">
        <span className="inline-flex items-center gap-1.5">
          {agent.team_id ? <Users className="size-3.5 text-muted-foreground" aria-hidden /> : <Building2 className="size-3.5 text-muted-foreground" aria-hidden />}
          {ownerLabel(agent, teams.data)}
        </span>
        <StatusPill agent={agent} />
        <AgentCapturePill agent={agent} hideInherit />
        <code className="text-xs text-muted-foreground">{agent.id}</code>
      </div>

      <nav aria-label="Agent sections" className="flex flex-wrap gap-2 border-b pb-3">
        {sections.map((s) => (
          <Link
            key={s.id}
            to="/agents/$agentId"
            params={{ agentId: agent.id }}
            search={tidySearch({ ...(s.id === "overview" ? {} : { section: s.id }) })}
            aria-current={section === s.id ? "page" : undefined}
            className={`rounded-md px-3 py-1.5 text-sm ${section === s.id ? "bg-muted font-medium" : "text-muted-foreground hover:text-foreground"}`}
          >
            {s.label}{s.id === "keys" ? <span className="ml-1.5 rounded-full border px-1.5 text-xs text-muted-foreground">{agent.active_keys}</span> : null}
          </Link>
        ))}
      </nav>

      {section === "overview" ? (
        <Overview
          agent={agent}
          orgName={org?.name}
          teamsLabel={ownerLabel(agent, teams.data)}
          teamName={agent.team_id ? teams.data?.find((t) => t.internal_id === agent.team_id)?.name : undefined}
          identity={identity}
          reach={reach}
          rbacReady={authority.rbacReady}
          depth={depth}
          search={search}
        />
      ) : null}
      {section === "keys" ? <Keys key={keysVersion} agent={agent} onNewKey={() => setKeyOpen(true)} onChanged={loaded.reload} /> : null}
      {section === "activity" ? <Activity agent={agent} /> : null}
      {section === "settings" ? (
        <Settings
          agent={agent}
          teamLabel={ownerLabel(agent, teams.data)}
          onSaved={setAgent}
          onToggle={(disabled) => (disabled ? setDisableOpen(true) : void toggle(false).catch((e) => toast.error(agentErrorMessage(e))))}
          onDeleted={() => { toast.success(`Deleted ${agent.name}`); void navigate({ to: "/agents" }); }}
        />
      ) : null}

      {keyOpen ? (
        <CreateAgentKeyDialog agentId={agent.id} agentName={agent.name} open onOpenChange={setKeyOpen} onCreated={() => { setKeysVersion((n) => n + 1); loaded.reload(); }} />
      ) : null}
      <ConfirmDialog
        open={disableOpen}
        onOpenChange={setDisableOpen}
        title={`Disable ${agent.name}?`}
        description="Every key this agent holds stops working right away. You can enable it again later."
        confirmLabel="Disable agent"
        destructive
        onConfirm={() => toggle(true)}
      />
    </div>
  );
}

function BackLink() {
  return (
    <Button variant="link" size="sm" asChild className="px-0">
      <Link to="/agents"><ArrowLeft className="size-4" aria-hidden />All agents</Link>
    </Button>
  );
}

function Overview({ agent, orgName, teamsLabel, teamName, identity, reach, rbacReady, depth, search }: {
  agent: ManagedAgent;
  orgName?: string;
  teamsLabel: string;
  teamName?: string;
  identity: { userId: string; organizationId: number | null };
  reach: "org" | "team" | null;
  rbacReady: boolean;
  depth: "simple" | "advanced";
  search: Record<string, string>;
}) {
  const source = useMemo(
    () => agentUsageSource(identity, agent, reach, teamName),
    [identity, agent, reach, teamName],
  );
  return (
    <div className="space-y-6">
      <section aria-label="About this agent" className="grid gap-4 rounded-xl border border-border bg-card p-4 text-sm sm:grid-cols-2 lg:grid-cols-4">
        <Fact label="Owner" value={teamsLabel} />
        <Fact label="Billed to" value={orgName ?? "The organization"} />
        <Fact label="Rate limit" value="Per-key platform default" hint="60 requests a minute and 4 at once, unless the platform sets another." />
        <Fact
          label="Created"
          value={`${new Date(agent.created_at).toLocaleDateString()}${agent.created_by.name ? ` by ${agent.created_by.name}` : ""}`}
          hint={agent.created_by.left_organization ? "The creator has left the organization. The agent and its keys kept working because the organization owns them." : undefined}
        />
        <Fact label="Last call" value={agent.last_used_at ? formatRelative(agent.last_used_at) : "Never"} />
        <Fact label="Active keys" value={String(agent.active_keys)} />
        <Fact label="Managed by" value={managedByLabel(agent, teamsLabel)} />
        <Fact label="Data capture" value={AGENT_CAPTURE_LABEL[agentCaptureMode(agent)]} hint={agentCaptureMode(agent) === "inherit" ? undefined : "Lowered for this agent; no header or tag raises it."} />
      </section>
      {source ? <ClientsSeen source={source} search={search} /> : null}
      {source ? (
        <UrlAnalyticsWorkspace source={source} preserve={["section"]} depth={depth} />
      ) : rbacReady ? (
        <EmptyState title="Usage is restricted" description="Agent usage is available to organization usage administrators and, for a team's agents, to that team's owners and admins." />
      ) : (
        <p role="status" className="text-sm text-muted-foreground">Checking access…</p>
      )}
    </div>
  );
}

/**
 * Which clients called with this agent's keys, in the workspace's period (the
 * same range/start/end URL params). An agent declares no runtime: this is
 * observed per request from the X-Client-Name header or User-Agent.
 */
function ClientsSeen({ source, search }: { source: AnalyticsSource; search: Record<string, string> }) {
  const window = periodWindow(readPeriod(search));
  const query: AnalyticsQuery = useMemo(() => ({ window, filters: {} }), [window]);
  const report = useAnalyticsQuery(source.tools ? queryKey(source.key, "tools", query) : null, async (signal) => {
    if (!source.tools) throw new Error("unavailable");
    return source.tools(query, signal);
  }, { keepPrevious: false });
  const seen = clientsSeen(report.data);
  return (
    <section aria-label="Clients seen" className="rounded-xl border border-border bg-card p-4">
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <h2 className="text-sm font-semibold">Clients seen</h2>
        <p className="text-xs text-muted-foreground">Selected period · detected from each request</p>
      </div>
      {report.error ? <ErrorBanner message="Clients could not be loaded." onRetry={report.refetch} /> : null}
      {!report.data && !report.error ? <p role="status" className="mt-3 text-sm text-muted-foreground">Loading clients…</p> : null}
      {report.data && seen.length === 0 ? <p className="mt-3 text-sm text-muted-foreground">No requests in this period.</p> : null}
      {seen.length > 0 ? (
        <ul className="mt-3 space-y-2">
          {seen.map((c) => (
            <li key={c.client} className="grid grid-cols-[minmax(0,9rem)_minmax(0,1fr)_auto] items-center gap-3 text-sm">
              <span className="truncate">{c.label}</span>
              <span aria-hidden className="h-2 overflow-hidden rounded-full bg-muted">
                <span className="block h-full rounded-full bg-primary" style={{ width: `${Math.max(c.share * 100, 1)}%` }} />
              </span>
              <span className="text-right tabular-nums text-muted-foreground">{Math.round(c.share * 100)}% · {formatInt(c.requests)}</span>
            </li>
          ))}
        </ul>
      ) : null}
      <p className="mt-3 text-xs text-muted-foreground">Read from each request's client name or User-Agent; "Unknown client" sent neither. It labels usage and never grants or limits anything.</p>
    </section>
  );
}

function Fact({ label, value, hint }: { label: string; value: string; hint?: string }) {
  return (
    <div className="min-w-0">
      <p className="text-xs text-muted-foreground">{label}</p>
      <p className="font-medium">{value}</p>
      {hint ? <p className="mt-1 text-xs text-muted-foreground">{hint}</p> : null}
    </div>
  );
}

function Keys({ agent, onNewKey, onChanged }: { agent: ManagedAgent; onNewKey: () => void; onChanged: () => void }) {
  const keys = useLoaded(() => agentService.listKeys(agent.id), [agent.id], true);
  const [revoke, setRevoke] = useState<AgentKey | null>(null);
  const [now] = useState(() => Date.now());
  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p className="max-w-2xl text-sm text-muted-foreground">Agent keys are inference keys. They can call models but cannot manage the organization, create other keys or sign in to the CLI.</p>
        {agent.status === "active" ? <Button onClick={onNewKey}><KeyRound className="size-4" aria-hidden />Create key</Button> : null}
      </div>
      {keys.error ? <ErrorBanner message="Keys could not be loaded." onRetry={keys.reload} /> : null}
      <TableShell caption="Keys this agent holds or has held">
        <thead className="border-b border-border bg-muted/40">
          <tr>
            <th scope="col" className={HEADER_CELL}>Key</th>
            <th scope="col" className={HEADER_CELL}>Created</th>
            <th scope="col" className={HEADER_CELL}>Last used</th>
            <th scope="col" className={HEADER_CELL}>Expires</th>
            <th scope="col" className={HEADER_CELL}>Status</th>
            <th scope="col" className={HEADER_CELL}><span className="sr-only">Actions</span></th>
          </tr>
        </thead>
        <tbody>
          {keys.loading && !keys.data ? (
            <tr><td colSpan={6} className="p-6 text-center text-sm text-muted-foreground">Loading keys…</td></tr>
          ) : (keys.data ?? []).length === 0 ? (
            <tr><td colSpan={6} className="p-6 text-center text-sm text-muted-foreground">{agent.status === "disabled" ? "This agent is disabled. Enable it before creating a key." : "No keys yet. Create one to start sending requests."}</td></tr>
          ) : (keys.data ?? []).map((k) => (
            <tr key={k.id} className="border-b border-border last:border-b-0">
              <td className="p-3">
                <div className="font-medium">{k.name}</div>
                <code className="text-xs text-muted-foreground">{k.prefix}_…{k.suffix}</code>
              </td>
              <td className="p-3 text-sm">{new Date(k.created_at).toLocaleDateString()}</td>
              <td className="p-3 text-sm text-muted-foreground">{k.last_used_at ? formatRelative(k.last_used_at) : "Never"}</td>
              <td className="p-3 text-sm">
                {new Date(k.expires_at).toLocaleDateString()}
                {k.status === "active" && expiringSoon(k.expires_at, now) ? <Badge variant="outline" className="ml-2 border-amber-500/40 text-amber-700 dark:text-amber-300">Expires soon</Badge> : null}
              </td>
              <td className="p-3 text-sm capitalize">{k.status}</td>
              <td className="p-3 text-right">
                {k.status === "active" ? <Button size="sm" variant="outline" className="text-destructive" onClick={() => setRevoke(k)}>Revoke</Button> : null}
              </td>
            </tr>
          ))}
        </tbody>
      </TableShell>
      <p className="text-xs text-muted-foreground">To rotate a key, create the new key, switch the agent over, then revoke the old one. Both work in the meantime.</p>
      {revoke ? (
        <ConfirmDialog
          open
          onOpenChange={(o) => { if (!o) setRevoke(null); }}
          title={`Revoke ${revoke.name}?`}
          description="Requests with this key are refused from now on. This cannot be undone."
          confirmLabel="Revoke key"
          destructive
          onConfirm={async () => {
            await agentService.revokeKey(agent.id, revoke.id);
            toast.success(`Revoked ${revoke.name}`);
            keys.reload();
            onChanged();
          }}
        />
      ) : null}
    </div>
  );
}

function Activity({ agent }: { agent: ManagedAgent }) {
  const events = useLoaded(() => agentService.activity(agent.id), [agent.id, agent.revision, agent.status], true);
  return (
    <section aria-label="Activity" className="rounded-xl border border-border bg-card p-4">
      {events.error ? <ErrorBanner message="Activity could not be loaded." onRetry={events.reload} /> : null}
      {events.loading && !events.data ? <p role="status" className="text-sm text-muted-foreground">Loading activity…</p> : null}
      <ol className="space-y-3">
        {(events.data ?? []).map((e, i) => (
          <li key={`${e.occurred_at}-${i}`} className="grid gap-1 text-sm sm:grid-cols-[11rem_minmax(0,1fr)]">
            <time className="text-xs text-muted-foreground" dateTime={e.occurred_at}>{new Date(e.occurred_at).toLocaleString()}</time>
            <span>{describeAgentEvent(e)}</span>
          </li>
        ))}
      </ol>
      {events.data && events.data.length === 0 ? <p className="text-sm text-muted-foreground">No activity yet.</p> : null}
      <p className="mt-4 text-xs text-muted-foreground">Every change to an agent or its keys is written to the organization audit log.</p>
    </section>
  );
}

function Settings({ agent, teamLabel, onSaved, onToggle, onDeleted }: {
  agent: ManagedAgent;
  teamLabel: string;
  onSaved: (a: ManagedAgent) => void;
  onToggle: (disabled: boolean) => void;
  onDeleted: () => void;
}) {
  const [name, setName] = useState(agent.name);
  const [description, setDescription] = useState(agent.description);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [deleteOpen, setDeleteOpen] = useState(false);
  const [capturedVersion, setCapturedVersion] = useState(0);

  async function save(event: React.FormEvent) {
    event.preventDefault();
    const problem = agentNameError(name);
    if (problem) {
      setError(`Name: ${problem}`);
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const next = await agentService.update(agent.id, {
        expected_revision: agent.revision,
        ...(name.trim().toLowerCase() !== agent.name ? { name: name.trim().toLowerCase() } : {}),
        ...(description.trim() !== agent.description ? { description: description.trim() } : {}),
      });
      onSaved(next);
      toast.success("Saved");
    } catch (err) {
      setError(agentErrorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="grid gap-6 lg:grid-cols-[minmax(0,1.4fr)_minmax(0,1fr)]">
      <div className="space-y-6">
      <form className="space-y-4 rounded-xl border border-border bg-card p-4" onSubmit={(e) => void save(e)}>
        <h2 className="text-sm font-semibold">Details</h2>
        <div className="space-y-1.5">
          <Label htmlFor="agent-settings-name">Name</Label>
          <Input id="agent-settings-name" value={name} onChange={(e) => setName(e.target.value)} />
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="agent-settings-description">Purpose</Label>
          <Textarea id="agent-settings-description" value={description} onChange={(e) => setDescription(e.target.value)} maxLength={280} rows={3} />
        </div>
        {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
        <Button type="submit" disabled={busy}>{busy ? "Saving…" : "Save changes"}</Button>
      </form>
      <AgentCaptureCard key={`${agent.id}:${agent.capture_mode ?? "inherit"}`} agent={agent} onSaved={onSaved} onPurged={() => setCapturedVersion((n) => n + 1)} />
      </div>
      <div className="space-y-6">
      <AgentCapturedData agent={agent} version={capturedVersion} />
      <section className="space-y-4 rounded-xl border border-border bg-card p-4">
        <div>
          <h2 className="text-sm font-semibold">Owner</h2>
          <p className="mt-1 text-sm">{teamLabel}</p>
          <p className="mt-1 text-xs text-muted-foreground">The owner is fixed when the agent is created, so its usage history stays with one owner. To move an agent, create a new one under the other owner and revoke this one's keys.</p>
        </div>
        <div>
          <h2 className="text-sm font-semibold">Disable or delete</h2>
          <p className="mt-1 text-xs text-muted-foreground">Disabling stops every key right away and can be undone. Deleting revokes the keys for good; usage history is kept.</p>
          <div className="mt-3 flex flex-wrap gap-2">
            <Button variant="outline" onClick={() => onToggle(agent.status === "active")}>{agent.status === "active" ? "Disable agent" : "Enable agent"}</Button>
            <Button variant="destructive" onClick={() => setDeleteOpen(true)}>Delete agent</Button>
          </div>
        </div>
      </section>
      </div>
      <ConfirmDialog
        open={deleteOpen}
        onOpenChange={setDeleteOpen}
        title={`Delete ${agent.name}?`}
        description="Every key is revoked and the agent is removed from the list. Its usage history is kept. This cannot be undone."
        confirmLabel="Delete agent"
        destructive
        confirmText={agent.name}
        onConfirm={async () => {
          await agentService.remove(agent.id);
          onDeleted();
        }}
      />
    </div>
  );
}
