import { useEffect, useState } from "react";
import { Button } from "@tokamak/ui";
import { ErrorBanner, Panel } from "@tokamak/analytics";
import { MCP_OUTCOMES, type McpActivityFilter, type McpActivityScope, type McpOutcome } from "@/services/mcp-activity-service";
import { sameActivitySelection, useMcpActivityStore } from "@/stores/mcp-activity-store";
import { mcpActorLabel, type McpTokenLabels } from "./organization-tokens-model";

/** tokenLabels names the organization's MCP tokens and its MCP principal. */
interface Props { userId: string; organizationId: number; canViewOrganization: boolean; tokenLabels?: McpTokenLabels }

export function McpActivity({ userId, organizationId, canViewOrganization, tokenLabels }: Props) {
  const [scope, setScope] = useState<McpActivityScope>(canViewOrganization ? "organization" : "self");
  const [filter, setFilter] = useState<McpActivityFilter>({ hours: 24, outcome: "" });
  const state = useMcpActivityStore();
  const selectedScope = canViewOrganization ? scope : "self";
  const selection = { userId, organizationId, scope: selectedScope };
  const current = sameActivitySelection(state.selection, selection) && JSON.stringify(state.filter) === JSON.stringify(filter);
  const page = current ? state.page : null;
  useEffect(() => {
    const load = () => void useMcpActivityStore.getState().load({ userId, organizationId, scope: selectedScope }, filter);
    load();
    const timer = window.setInterval(() => { if (document.visibilityState === "visible" && !filter.cursor && !useMcpActivityStore.getState().loading) load(); }, 30_000);
    return () => { window.clearInterval(timer); useMcpActivityStore.getState().reset(); };
  }, [userId, organizationId, selectedScope, filter]);
  const refresh = () => void state.load(selection, filter);
  const label = (value: string) => value.replaceAll("_", " ");
  return <Panel title="MCP activity" description={selectedScope === "organization" ? "Access history for this organization, including its MCP tokens. Only organization administrators can view all members." : "Your MCP access history in this organization."}>
    <div className="mb-4 flex flex-wrap items-end gap-3">
      {canViewOrganization && <label className="space-y-1 text-sm"><span className="block">Activity scope</span><select aria-label="Activity scope" className="rounded-md border bg-background p-2" value={selectedScope} onChange={(event) => { setScope(event.target.value as McpActivityScope); setFilter((value) => ({ ...value, cursor: undefined })); }}><option value="organization">All members</option><option value="self">My calls</option></select></label>}
      <label className="space-y-1 text-sm"><span className="block">Period</span><select aria-label="Activity period" className="rounded-md border bg-background p-2" value={filter.hours} onChange={(event) => setFilter({ ...filter, hours: Number(event.target.value) as 24 | 168 | 720, cursor: undefined })}><option value={24}>Last 24 hours</option><option value={168}>Last 7 days</option><option value={720}>Last 30 days</option></select></label>
      <label className="space-y-1 text-sm"><span className="block">Outcome</span><select aria-label="Activity outcome" className="rounded-md border bg-background p-2" value={filter.outcome} onChange={(event) => setFilter({ ...filter, outcome: event.target.value as McpOutcome | "", cursor: undefined })}><option value="">All outcomes</option>{MCP_OUTCOMES.map((value) => <option key={value} value={value}>{label(value)}</option>)}</select></label>
      <Button variant="outline" size="sm" disabled={current && state.loading} onClick={refresh}>Refresh activity</Button>
      <p className="text-xs text-muted-foreground">{current && state.loading ? "Refreshing…" : current && state.updatedAt ? `Updated ${new Date(state.updatedAt).toLocaleTimeString()}` : "Loading activity…"} · Refreshes every 30 seconds on the latest page.</p>
    </div>
    {current && state.error && <ErrorBanner message={state.error} onRetry={refresh} />}
    {page && <>
      <dl className="mb-5 grid grid-cols-2 gap-4 text-sm sm:grid-cols-5">
        {[["Requests", page.summary.requests], ["Successful", page.summary.successful], ["Denied / limited", page.summary.denied], ["Service failures", page.summary.failed], ["P95 latency", `${Math.round(page.summary.p95_duration_ms)} ms`]].map(([name, value]) => <div key={name}><dt className="text-muted-foreground">{name}</dt><dd className="mt-1 text-lg font-semibold">{value}</dd></div>)}
      </dl>
      {page.records.length ? <div className="overflow-x-auto"><table className="w-full text-left text-sm"><caption className="sr-only">Recent MCP access records</caption><thead className="border-b text-xs text-muted-foreground"><tr>{["Time", "Actor", "Method / tool", "Outcome", "HTTP", "Duration", "Correlation"].map((name) => <th className="px-2 py-2 font-medium" key={name}>{name}</th>)}</tr></thead><tbody>{page.records.map((record) => <tr className="border-b align-top" key={record.id}>
        <td className="whitespace-nowrap px-2 py-3">{new Date(record.created_at).toLocaleString()}</td><td className="px-2 py-3">{mcpActorLabel(record, userId, tokenLabels)}</td><td className="px-2 py-3"><div>{record.mcp_method === "unknown" ? record.http_method : record.mcp_method}</div>{record.tool !== "none" && <code className="text-xs">{record.tool}</code>}</td><td className="whitespace-nowrap px-2 py-3">{label(record.outcome)}</td><td className="px-2 py-3">{record.http_status}</td><td className="whitespace-nowrap px-2 py-3">{record.duration_ms} ms</td><td className="px-2 py-3"><details><summary className="cursor-pointer text-xs">View IDs</summary><dl className="mt-2 max-w-52 break-all text-xs"><dt>Request</dt><dd>{record.request_id || "Unavailable"}</dd><dt className="mt-1">Connection</dt><dd>{record.grant_id || "Unavailable"}</dd>{record.trace_id && <><dt className="mt-1">Trace</dt><dd>{record.trace_id}</dd></>}</dl></details></td>
      </tr>)}</tbody></table></div> : <p className="py-4 text-sm text-muted-foreground">No recorded MCP calls match this period and outcome.</p>}
      <div className="mt-3 flex gap-2">{filter.cursor && <Button size="sm" variant="outline" onClick={() => setFilter({ ...filter, cursor: undefined })}>Latest calls</Button>}{page.next_cursor && <Button size="sm" variant="outline" disabled={state.loading} onClick={() => setFilter({ ...filter, cursor: page.next_cursor })}>Older calls</Button>}</div>
    </>}
    <p className="mt-4 text-xs text-muted-foreground">History covers authenticated MCP requests processed for this organization, for up to 30 days. Earlier access refusals remain in operational logs. HTTP 200 can contain a tool error. History may be incomplete if logging fails; missing records are not proof of no activity. Credentials, arguments and returned content are never shown.</p>
  </Panel>;
}
