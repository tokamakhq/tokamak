import { useMemo } from "react";
import { Link } from "@tanstack/react-router";
import { Button } from "@tokamak/ui";
import { AgentBadge, type BreakdownRow, type Totals, formatCount, formatCurrency, formatInt, parseNumber } from "@tokamak/analytics";
import type { ManagedAgent } from "@/services/agent-service";
import type { SearchRecord } from "@/lib/search-record";
import { organizationRoleLabels } from "@/components/admin/people-model";
import { type AgentEntry, agentEntries, compareMembersByName, figuresFrom, shareOf, usageInsight } from "./people-data";
import { AdvancedUsageCells, HEADER_CELL, InsightCell, ProgressCell, TableShell, UsageCell } from "./people-cells";

// The Members table of People: the complete directory, joined to one bulk
// usage breakdown. Top 10 is an OPTIONAL ranked consumption view inside it —
// it never replaces the directory, it shows the overall scope total, the
// ranking metric and an explicit Other row, and cost is descriptive: nobody is
// ranked by inferred productivity.

export interface MembersTableProps {
  members: OrganizationMember[];
  canViewUsage: boolean;
  usageByUser: Map<string, BreakdownRow>;
  usageLoading: boolean;
  usageError: boolean;
  totals: Totals | undefined;
  top10: boolean;
  onToggleTop10: (next: boolean) => void;
  advanced: boolean;
  linkSearch: SearchRecord;
  selected?: string;
  onSelect?: (key: string) => void;
  /**
   * Team paths per member, from rosters the page has ALREADY loaded (core
   * the schema). Absent for members whose teams were not loaded — the directory
   * never issues one roster read per member to fill this in.
   */
  teamPathsByUser?: Map<number, string[]>;
  /**
   * The organization's agents by backing principal. An agent is not a member,
   * but its usage is the organization's: it is listed as its own row, marked
   * as an agent and linked to its page, never folded into "not in the
   * directory".
   */
  agents?: Map<string, ManagedAgent>;
}

/** One row of the table: a directory member, or an agent with usage. */
type Entry = { kind: "member"; key: string; member: OrganizationMember } | AgentEntry;

export function MembersTable({ members, canViewUsage, usageByUser, usageLoading, usageError, totals, top10, onToggleTop10, advanced, linkSearch, selected, onSelect, teamPathsByUser, agents }: MembersTableProps) {
  const orgCost = totals ? parseNumber(totals.estimated_cost_usd) : null;
  const memberIds = useMemo(() => new Set(members.map((m) => String(m.user_id))), [members]);
  const agentRows = useMemo(() => (canViewUsage ? agentEntries(usageByUser, memberIds, agents) : []), [canViewUsage, usageByUser, memberIds, agents]);
  const sorted = useMemo<Entry[]>(() => {
    const byName: Entry[] = [...members].sort(compareMembersByName).map((member) => ({ kind: "member", key: String(member.user_id), member }));
    // The full directory lists people by name, then the agents that ran.
    if (!top10 || !canViewUsage) return [...byName, ...agentRows];
    return [...byName, ...agentRows]
      .map((entry) => ({ entry, cost: figuresFrom(usageByUser.get(entry.key))?.cost ?? 0 }))
      .sort((a, b) => b.cost - a.cost)
      .slice(0, 10)
      .map((x) => x.entry);
  }, [members, agentRows, top10, canViewUsage, usageByUser]);

  const top10Cost = top10 ? sorted.reduce((sum, e) => sum + (figuresFrom(usageByUser.get(e.key))?.cost ?? 0), 0) : 0;
  const top10Requests = top10 ? sorted.reduce((sum, e) => sum + (figuresFrom(usageByUser.get(e.key))?.requests ?? 0), 0) : 0;
  // Usage recorded for principals who are no longer members of the directory
  // (removed members) is not attributable to any row. Agents have rows.
  const agentKeys = useMemo(() => new Set(agentRows.map((a) => a.key)), [agentRows]);
  let outsideCost = 0;
  let outsideRequests = 0;
  for (const [key, row] of usageByUser) {
    if (!memberIds.has(key) && !agentKeys.has(key)) {
      outsideCost += parseNumber(row.estimated_cost_usd);
      outsideRequests += row.request_count;
    }
  }
  const otherCost = orgCost !== null ? Math.max(0, orgCost - top10Cost - outsideCost) : null;
  const otherRequests = totals ? Math.max(0, totals.request_count - top10Requests - outsideRequests) : null;

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <p className="text-sm text-muted-foreground">
          {formatInt(members.length)} {members.length === 1 ? "member" : "members"} in the directory{agentRows.length ? ` and ${formatCount(agentRows.length, "agent")} with usage` : ""}. Usage is organization-wide for the selected period; a member's team-attributed usage is on the Teams tab.
        </p>
        {canViewUsage ? (
          <Button variant={top10 ? "secondary" : "outline"} size="sm" aria-pressed={top10} onClick={() => onToggleTop10(!top10)}>
            {top10 ? "Show all members" : "Top 10 by usage cost"}
          </Button>
        ) : null}
      </div>
      <TableShell caption={top10 ? "The ten members with the highest usage cost in the selected period" : "Members of the organization with their usage in the selected period"}>
        <thead className="border-b border-border bg-muted/40">
          <tr>
            <th scope="col" className={HEADER_CELL}>Member</th>
            <th scope="col" className={HEADER_CELL}>Progress · current</th>
            <th scope="col" className={HEADER_CELL}>Usage · selected period</th>
            <th scope="col" className={HEADER_CELL}>Insight</th>
            {advanced ? (
              <>
                <th scope="col" className={HEADER_CELL}>Cost / request</th>
                <th scope="col" className={HEADER_CELL}>Tokens</th>
                <th scope="col" className={HEADER_CELL}>Share of org cost</th>
                <th scope="col" className={HEADER_CELL}>Last active</th>
              </>
            ) : null}
            {onSelect ? <th scope="col" className={HEADER_CELL}><span className="sr-only">Details</span></th> : null}
          </tr>
        </thead>
        <tbody>
          {sorted.length === 0 ? (
            <tr><td colSpan={8} className="p-6 text-center text-sm text-muted-foreground">No members yet.</td></tr>
          ) : null}
          {sorted.map((entry, index) => {
            if (entry.kind === "agent") {
              const figures = figuresFrom(entry.row);
              const share = figures && orgCost !== null ? shareOf(figures.cost, orgCost) : null;
              return (
                <tr key={`agent:${entry.key}`} className="border-b border-border last:border-b-0" data-testid="members-agent-row">
                  <td className="p-3">
                    <div className="flex items-start gap-2">
                      {top10 ? <span className="mt-0.5 w-5 text-xs tabular-nums text-muted-foreground">{index + 1}.</span> : null}
                      <div className="min-w-0">
                        <div className="flex items-center gap-1.5">
                          {entry.agentId ? (
                            <Link to="/agents/$agentId" params={{ agentId: entry.agentId }} className="font-medium underline-offset-2 hover:underline">{entry.name}</Link>
                          ) : (
                            <span className="font-medium">{entry.name}</span>
                          )}
                          <AgentBadge />
                        </div>
                        <div className="truncate text-xs text-muted-foreground">{entry.agentId ? "Agent of this organization" : "Agent no longer listed"}</div>
                      </div>
                    </div>
                  </td>
                  <td className="p-3"><ProgressCell compact /></td>
                  <td className="p-3"><UsageCell figures={figures} loading={false} restricted={false} error={usageError} /></td>
                  <td className="p-3"><InsightCell text={usageError ? "Insight unavailable" : usageInsight(figures, share, "organization")} muted /></td>
                  {advanced ? <AdvancedUsageCells figures={figures} share={share} restricted={usageError} /> : null}
                  {onSelect ? <td className="p-3" /> : null}
                </tr>
              );
            }
            const member = entry.member;
            const row = usageByUser.get(String(member.user_id));
            const figures = canViewUsage ? figuresFrom(row) ?? (usageLoading ? null : { requests: 0, tokens: 0, cost: 0 }) : null;
            const share = figures && orgCost !== null ? shareOf(figures.cost, orgCost) : null;
            const key = `member:${member.user_id}`;
            return (
              <tr key={member.user_id} className={`border-b border-border last:border-b-0 ${selected === key ? "bg-muted/40" : ""}`} aria-selected={onSelect ? selected === key : undefined}>
                <td className="p-3">
                  <div className="flex items-start gap-2">
                    {top10 ? <span className="mt-0.5 w-5 text-xs tabular-nums text-muted-foreground">{index + 1}.</span> : null}
                    <div className="min-w-0">
                      <Link to="/people/members/$userId" params={{ userId: String(member.user_id) }} search={linkSearch} className="font-medium underline-offset-2 hover:underline">
                        {member.name || member.email || `User ${member.user_id}`}
                      </Link>
                      <div className="truncate text-xs text-muted-foreground">
                        {member.name && member.email ? `${member.email} · ` : ""}{member.is_owner ? "Owner" : organizationRoleLabels[member.role] ?? member.role}
                      </div>
                      {teamPathsByUser?.get(member.user_id)?.length ? (
                        <div className="mt-0.5 flex flex-wrap gap-x-2 text-xs text-muted-foreground">
                          {teamPathsByUser.get(member.user_id)?.map((p) => <span key={p}>{p}</span>)}
                        </div>
                      ) : null}
                    </div>
                  </div>
                </td>
                <td className="p-3"><ProgressCell compact /></td>
                <td className="p-3"><UsageCell figures={figures} loading={usageLoading} restricted={!canViewUsage} error={usageError} /></td>
                <td className="p-3">
                  <InsightCell text={!canViewUsage ? "Usage authority is separate from directory access" : usageError ? "Insight unavailable" : usageInsight(figures, share, "organization")} muted />
                </td>
                {advanced ? <AdvancedUsageCells figures={figures} share={share} restricted={!canViewUsage || usageError} /> : null}
                {onSelect ? (
                  <td className="p-3 text-right">
                    <Button variant="ghost" size="sm" onClick={() => onSelect(key)} aria-pressed={selected === key}>Details</Button>
                  </td>
                ) : null}
              </tr>
            );
          })}
        </tbody>
        {top10 && canViewUsage ? (
          <tfoot className="border-t border-border bg-muted/30 text-sm">
            <tr>
              <td className="p-3 font-medium">Top 10 subtotal</td>
              <td className="p-3" />
              <td className="p-3 tabular-nums">{formatCurrency(top10Cost)} · {formatCount(top10Requests, "request")}</td>
              <td className="p-3 text-muted-foreground" colSpan={advanced ? 5 : 1}>{orgCost ? `${((top10Cost / orgCost) * 100).toFixed(1)}% of organization cost` : "—"}</td>
              {onSelect ? <td /> : null}
            </tr>
            <tr>
              <td className="p-3 font-medium">Other members{agentRows.length ? " and agents" : ""}</td>
              <td className="p-3" />
              <td className="p-3 tabular-nums">{otherCost === null ? "—" : formatCurrency(otherCost)}{otherRequests === null ? "" : ` · ${formatCount(otherRequests, "request")}`}</td>
              <td className="p-3 text-muted-foreground" colSpan={advanced ? 5 : 1}>{agentRows.length ? "Members and agents outside the top 10" : "Members outside the top 10"}</td>
              {onSelect ? <td /> : null}
            </tr>
            <tr>
              <td className="p-3 font-medium">Not in the directory</td>
              <td className="p-3" />
              <td className="p-3 tabular-nums">{formatCurrency(outsideCost)} · {formatCount(outsideRequests, "request")}</td>
              <td className="p-3 text-muted-foreground" colSpan={advanced ? 5 : 1}>Usage recorded for principals who are no longer members; it stays in the organization total</td>
              {onSelect ? <td /> : null}
            </tr>
            <tr>
              <td className="p-3 font-semibold">Organization total</td>
              <td className="p-3" />
              <td className="p-3 font-semibold tabular-nums">{orgCost === null ? "—" : formatCurrency(orgCost)}{totals ? ` · ${formatCount(totals.request_count, "request")}` : ""}</td>
              <td className="p-3 text-muted-foreground" colSpan={advanced ? 5 : 1}>Ranked by usage cost · descriptive, not a performance rating</td>
              {onSelect ? <td /> : null}
            </tr>
          </tfoot>
        ) : null}
      </TableShell>
    </div>
  );
}
