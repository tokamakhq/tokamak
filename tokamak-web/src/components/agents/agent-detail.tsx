import { useLayoutEffect, useMemo, useState } from "react";
import { Link, useLocation, useParams } from "@tanstack/react-router";
import { ArrowLeft, KeyRound } from "lucide-react";
import { Badge, Button, PageHeader } from "@tokamak/ui";
import {
  type AnalyticsQuery,
  type AnalyticsSource,
  EmptyState,
  ErrorBanner,
  formatInt,
  invalidateAnalytics,
  queryKey,
  reliabilityAvailable,
  useAnalyticsQuery,
} from "@tokamak/analytics";
import { HEADER_CELL, TableShell } from "@/components/people/people-cells";
import { periodWindow, readPeriod } from "@/components/people/period-bar";
import { agentTypeLabel } from "@/components/profile/agent-labels";
import { UrlAnalyticsWorkspace } from "@/components/workspace/url-analytics-workspace";
import { searchAsStrings, tidySearch, type SearchRecord } from "@/lib/search-record";
import { useOrgUsageAuthority } from "@/lib/usage-authority";
import { meAnalyticsSource, pinnedOrgAnalyticsSource } from "@/services/analytics-service";
import { useAuth } from "@/stores/auth-store";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { useUIPreferences } from "@/stores/ui-preferences-store";
import { DetailModeToggle } from "@/components/workspace/detail-mode-toggle";
import { agentLabelFrom, inactiveKeyCount, inactiveKeySummary, useAgentAssignments } from "./agents-data";

// One agent: the keys that currently carry it (as far as the caller may see
// them) and the usage recorded under it — two facts kept apart on purpose.
export function AgentDetailPage() {
  const userId = useAuth((s) => s.user?.id);
  const orgId = useOrganizationStore((s) => s.activeOrganizationId);
  const params = useParams({ strict: false }) as { agentId?: string };
  // Keyed by the agent too, so per-page state (the inactive-keys disclosure)
  // starts closed on every agent rather than carrying over between them.
  return <ScopedAgentDetail key={`${userId}:${orgId}:${params.agentId ?? ""}`} />;
}

function ScopedAgentDetail() {
  const params = useParams({ strict: false }) as { agentId?: string };
  const agentId = String(params.agentId ?? "");
  const location = useLocation();
  const search = useMemo(() => searchAsStrings(location.search as SearchRecord), [location.search]);
  const organizations = useOrganizationStore((s) => s.organizations);
  const activeOrganizationId = useOrganizationStore((s) => s.activeOrganizationId);
  const org = resolveActiveOrganization(organizations, activeOrganizationId);
  const user = useAuth((s) => s.user);
  const depth = useUIPreferences((s) => s.detailMode);
  const authority = useOrgUsageAuthority(org?.id);
  const identity = useMemo(() => ({ userId: user?.id ?? "anonymous", organizationId: org?.id ?? null }), [user?.id, org?.id]);
  useLayoutEffect(() => {
    invalidateAnalytics();
  }, [identity]);

  const orgAllowed = authority.rbacReady && authority.canViewOrgUsage;
  const scope: "me" | "org" = search.scope === "org" && orgAllowed ? "org" : search.scope === "me" ? "me" : orgAllowed ? "org" : "me";
  // Inactive keys (expired, disabled, revoked) are fetched only when asked
  // for: a production organization carries thousands of dead CLI keys, and
  // the page is about the assignment that can still call.
  const [showInactive, setShowInactive] = useState(false);
  const assignments = useAgentAssignments(scope, org?.id, authority.rbacReady, showInactive);
  const agentLabel = useMemo(() => agentLabelFrom(assignments.data), [assignments.data]);
  const group = agentId === "none" ? assignments.data?.unassigned : assignments.data?.agents.find((g) => g.agent_id === agentId);
  const inactiveTotal = inactiveKeyCount(group);
  const activeShown = group ? group.keys.filter((k) => k.status === "active").length : 0;
  // Active keys the caller may not see by name (no org.admin): the complete
  // count minus what is listed and what the cap left out.
  const hiddenActive = group ? Math.max(0, group.linked_keys - activeShown - group.keys_omitted) : 0;
  const historical = assignments.data?.historical.find((h) => h.agent_id === agentId);
  const label = agentId === "none" ? "Unassigned" : group?.label ?? historical?.label ?? agentLabel(agentId) ?? agentId;
  const agentType = agentId === "none" ? "" : group?.agent_type ?? historical?.agent_type ?? (agentId.startsWith("custom:") ? "custom" : agentId);
  const backSearch = tidySearch({ ...(search.range ? { range: search.range } : {}), ...(search.start ? { start: search.start } : {}), ...(search.end ? { end: search.end } : {}), scope });

  const source: AnalyticsSource | null = useMemo(() => {
    if (!authority.rbacReady || !org || !agentId) return null;
    return scope === "org"
      ? pinnedOrgAnalyticsSource(identity, { agentId }, { admin: true, title: label, description: `Usage recorded under ${label}.`, agentLabel })
      : meAnalyticsSource(identity, undefined, { pinned: { agentId }, agentLabel });
  }, [authority.rbacReady, org, agentId, scope, identity, label, agentLabel]);
  const window = periodWindow(readPeriod(search));
  const query: AnalyticsQuery = useMemo(() => ({ window, filters: {} }), [window]);
  const relOk = reliabilityAvailable(window);
  const summary = useAnalyticsQuery(source ? queryKey(source.key, "agent-summary", query) : null, (signal) => {
    if (!source) throw new Error("unavailable");
    return source.summary(query, signal);
  }, { enabled: source !== null && relOk });
  const noCalls = summary.data ? summary.data.current.request_count === 0 : false;

  return (
    <div className="min-w-0 space-y-6">
      <Button variant="link" size="sm" asChild className="px-0">
        <Link to="/agents" search={backSearch}><ArrowLeft className="size-4" aria-hidden />Back to agents</Link>
      </Button>
      <PageHeader
        as="h1"
        title={label}
        description={
          agentId === "none"
            ? "Usage recorded from keys that carried no agent assignment when the request was admitted, and keys that currently have none."
            : `${agentTypeLabel(agentType)} · identity ${agentId} · ${scope === "org" ? org?.name ?? "organization" : "your keys"}`
        }
        actions={
          <div className="flex flex-wrap items-center gap-2">
            <DetailModeToggle />
            {group ? <Badge variant="outline">{formatInt(group.linked_keys)} active {group.linked_keys === 1 ? "key" : "keys"}</Badge> : null}
            {group && inactiveTotal > 0 ? <Badge variant="outline">{formatInt(inactiveTotal)} inactive</Badge> : null}
            {!group && historical ? <Badge variant="outline">No linked keys · last assigned {new Date(historical.last_assigned_at).toLocaleDateString()}</Badge> : null}
            <Button variant="outline" size="sm" asChild><Link to="/account/api-keys"><KeyRound className="size-4" aria-hidden />Manage my API keys</Link></Button>
          </div>
        }
      />
      {assignments.error ? <ErrorBanner message="Linked keys could not be loaded." onRetry={assignments.reload} /> : null}
      {group ? (
        <section aria-label="Linked API keys" className="space-y-2">
          <h2 className="font-semibold">Linked API keys · {showInactive ? "active and inactive" : "active"}</h2>
          {group.keys.length === 0 ? (
            <p className="text-sm text-muted-foreground">
              {group.linked_keys === 0
                ? inactiveTotal > 0
                  ? `No active key carries this agent; ${inactiveKeySummary(group, formatInt)} still do.`
                  : "No key currently carries this agent."
                : `${formatInt(group.linked_keys)} active keys across ${formatInt(group.linked_owners)} owners. Key names and owners are visible to organization administrators; your own keys appear here when you have any.`}
            </p>
          ) : (
            <TableShell caption={showInactive ? "API keys assigned to this agent: active first, then expired, disabled and revoked" : "Active API keys currently assigned to this agent"}>
              <thead className="border-b border-border bg-muted/40">
                <tr>
                  <th scope="col" className={HEADER_CELL}>API key</th>
                  <th scope="col" className={HEADER_CELL}>Owner</th>
                  <th scope="col" className={HEADER_CELL}>Status</th>
                  <th scope="col" className={HEADER_CELL}>Assignment revision</th>
                  <th scope="col" className={HEADER_CELL}><span className="sr-only">Actions</span></th>
                </tr>
              </thead>
              <tbody>
                {group.keys.map((k) => (
                  <tr key={k.id} className="border-b border-border last:border-b-0">
                    <td className="p-3 text-sm font-medium">{k.name}{k.is_system ? <Badge variant="secondary" className="ml-2">System</Badge> : null}</td>
                    <td className="p-3 text-sm">{k.own ? "You" : k.owner_name || k.owner_email || `User ${k.owner_user_id ?? "?"}`}</td>
                    <td className="p-3 text-sm capitalize">{k.status}</td>
                    <td className="p-3 text-sm tabular-nums">{k.agent_revision}</td>
                    <td className="p-3 text-right text-sm">
                      {k.own && k.status === "active" ? (
                        <Link to="/account/api-keys" hash={`agent-${k.id}`} className="underline">Edit assignment</Link>
                      ) : (
                        <span className="text-muted-foreground">{k.own ? "Inactive key" : "Managed by the key owner"}</span>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </TableShell>
          )}
          {group.keys_omitted > 0 ? (
            <p className="text-xs text-muted-foreground">Showing the first {formatInt(activeShown)} active keys by name; {formatInt(group.keys_omitted)} more {group.keys_omitted === 1 ? "is" : "are"} not listed here. Each key is managed by its owner from their own Account → API keys.</p>
          ) : null}
          {!assignments.data?.can_view_identities && hiddenActive > 0 ? (
            <p className="text-xs text-muted-foreground">{formatInt(hiddenActive)} more active {hiddenActive === 1 ? "key belongs" : "keys belong"} to other members; their names are visible to organization administrators.</p>
          ) : null}
          {inactiveTotal > 0 ? (
            <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
              <Button variant="outline" size="sm" onClick={() => setShowInactive((v) => !v)} aria-expanded={showInactive}>
                {showInactive ? "Hide inactive keys" : `Show inactive keys (${formatInt(inactiveTotal)})`}
              </Button>
              <span>{inactiveKeySummary(group, formatInt)} — still carrying the assignment, no longer able to call.</span>
              {showInactive && group.inactive_keys_omitted > 0 ? (
                <span>Showing the {formatInt(group.keys.length - activeShown)} most recently inactivated; {formatInt(group.inactive_keys_omitted)} more not listed.</span>
              ) : null}
            </div>
          ) : null}
        </section>
      ) : null}
      {!relOk ? <ErrorBanner message="Agent attribution is read per request and covers windows up to 92 days. Choose a shorter period." /> : null}
      {source && relOk ? (
        noCalls ? (
          <EmptyState title="No calls in this period" description="Usage charts appear after the first request admitted under this agent. Linked keys above are the current assignment, not evidence of traffic." />
        ) : (
          <UrlAnalyticsWorkspace source={source} preserve={["scope"]} depth={depth} />
        )
      ) : authority.rbacReady && !source ? (
        <EmptyState title="Usage is restricted" description="Organization-wide agent usage needs organization usage access." />
      ) : null}
      <p className="text-xs text-muted-foreground">
        Usage here is what was recorded under this agent when each request was admitted. Reassigning a key changes future requests only; current linked keys can therefore differ from the keys that produced this history.
      </p>
    </div>
  );
}
