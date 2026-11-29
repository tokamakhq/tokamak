import { Fragment, useCallback, useMemo, useState } from "react";
import { Link } from "@tanstack/react-router";
import { Loader2, Minus, MoreHorizontal, Plus } from "lucide-react";
import { Button, DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@tokamak/ui";
import { type AnalyticsQuery, type AnalyticsSource, type BreakdownDimension, BreakdownDonut, type BreakdownRow, formatCurrency, formatInt, queryKey, useAnalyticsQuery } from "@tokamak/analytics";
import type { OrgTeam, OrgTeamKind, OrgTeamMember } from "@/services/admin-service";
import type { SearchRecord } from "@/lib/search-record";
import { type FlatNode, type TeamTree, type UsageRoll, kindOf, pathOf } from "@/lib/team-tree";
import { organizationRoleLabels } from "@/components/admin/people-model";
import { type Loaded, type UsageFigures, figuresFrom, indexBreakdown, shareOf, usageInsight } from "./people-data";
import { AdvancedUsageCells, HEADER_CELL, InsightCell, ProgressCell, SortableHeader, TableShell, UsageCell } from "./people-cells";
import { AddMemberControl, DragHandle, MemberActions } from "./team-member-controls";
import { MEMBER_DRAG_TYPE, type TeamMembership, isTeamOwner, readMemberDrag } from "./team-membership";
import { TeamKindBadge, TeamPath, teamCountsLine } from "./team-structure";
import type { TeamSort, TeamSortKey } from "./teams-sort";

// The Teams table of People: one row per team, and a keyboard-operable + / −
// disclosure that opens the team's COMPLETE roster under it using the same
// columns. Several teams stay open at once; the open set is in the URL, so it
// survives period changes and detail/back navigation.
//
// Two views of the same rows:
//   Structure — teams nested under their parents with indentation, a kind
//     badge, and a TOTAL column that folds every descendant's usage into its
//     ancestors. Opening a node with sub-teams shows the sub-teams first, then
//     the node's own roster.
//   Flat list — every team on one level with Type and Path columns; the
//     previous sortable table.
//
// Membership and usage are loaded independently: a member with no requests
// stays on the roster with a zero, and a caller without usage authority sees
// the full roster with "Usage restricted". Usage under a team is the usage
// ATTRIBUTED to that team, not the person's organization-wide total; a
// total INCLUDING sub-teams is a read-time sum and never moves a row.

export const ROSTER_PAGE = 25;
// Both the roster donut's height and the width of the box it is measured in.
const ROSTER_DONUT_SIZE = 160;
const INDENT = 24;

export type TeamRowAction = "add-child" | "settings" | "move" | "archive" | "delete";

export interface TeamsTableProps {
  /** Structure: the visible rows in reading order. Flat: every team in sort order (depth 0). */
  rows: FlatNode[];
  view: "structure" | "flat";
  tree: TeamTree;
  kinds: OrgTeamKind[];
  canViewUsage: boolean;
  usageByTeam: Map<string, BreakdownRow>;
  /** Own usage plus every descendant's, per team id (structure view). */
  totals: Map<number, UsageRoll>;
  usageLoading: boolean;
  usageError: boolean;
  orgCost: number | null;
  sparkByTeam: Map<string, number[]>;
  expanded: Set<number>;
  onToggle: (teamId: number) => void;
  rosters: Record<number, Loaded<OrgTeamMember[]>>;
  /** The analytics source that answers "usage attributed to this team", or null when restricted. */
  rosterSourceFor: (team: OrgTeam) => AnalyticsSource | null;
  query: AnalyticsQuery;
  visible: Record<number, number>;
  onLoadMore: (teamId: number) => void;
  advanced: boolean;
  linkSearch: SearchRecord;
  selected?: string;
  onSelect?: (key: string) => void;
  /** Present only for an organization administrator; absent makes the table read-only. */
  membership?: TeamMembership;
  /** The order the rows are already in — the table does not sort, it reports. */
  sort: TeamSort;
  /** Absent leaves the headers inert, which is what a caller without a URL to write wants. */
  onSortChange?: (key: TeamSortKey) => void;
  /** The ⋯ menu on a team row; present only for an administrator. */
  onAction?: (team: OrgTeam, action: TeamRowAction) => void;
}

/** Total column figures: the fold for structure, the team's own row for flat. */
function totalFigures(props: TeamsTableProps, team: OrgTeam, own: UsageFigures | null): UsageFigures | null {
  if (props.view !== "structure") return own;
  const t = props.totals.get(team.internal_id);
  if (!t) return own;
  if (!props.canViewUsage) return null;
  if (own === null && props.usageLoading) return null;
  return { requests: t.requests, tokens: t.tokens, cost: t.cost, lastActiveAt: own?.lastActiveAt };
}

export function TeamsTable(props: TeamsTableProps) {
  const { rows, view, tree, kinds, canViewUsage, usageByTeam, usageLoading, usageError, orgCost, sparkByTeam, expanded, onToggle, advanced, linkSearch, selected, onSelect, membership, sort, onSortChange, onAction } = props;
  const manage = membership?.canManage ? membership : undefined;
  const structure = view === "structure";
  const columns = (structure ? 5 : 6) + (advanced ? 4 : 0) + (onSelect ? 1 : 0) + (manage ? 1 : 0);
  // A team row accepts a member dropped from another team's roster. Tracked by
  // id rather than a boolean because dragover fires on the row being entered
  // while dragleave fires on the one being left, often in that order.
  const [dropTarget, setDropTarget] = useState<number | null>(null);
  const teams = useMemo(() => [...tree.byId.values()], [tree]);

  // Rosters open AFTER a node's visible sub-teams: walk the rows and flush a
  // node's roster when the next row is no deeper than the node.
  const items = useMemo(() => {
    const out: ({ kind: "team"; node: FlatNode } | { kind: "roster"; node: FlatNode })[] = [];
    const pending: FlatNode[] = [];
    const flush = (depth: number) => {
      while (pending.length && pending[pending.length - 1].depth >= depth) out.push({ kind: "roster", node: pending.pop() as FlatNode });
    };
    for (const node of rows) {
      flush(node.depth);
      out.push({ kind: "team", node });
      if (expanded.has(node.team.internal_id)) {
        if (structure && node.hasChildren) pending.push(node);
        else out.push({ kind: "roster", node });
      }
    }
    flush(0);
    return out;
  }, [rows, expanded, structure]);

  return (
    <>
      {manage ? (
        <>
          {/* Drag is a pointer shortcut for what "Move to…" already does, so it
              is described rather than required. */}
          <p className="text-xs text-muted-foreground">
            Expand a team to add, re-role or remove its members. Drag a member onto any team — a department included — to move them, or use <span className="font-medium">Move to…</span> for the same result without a pointer.
          </p>
          <p aria-live="polite" role="status" className="sr-only">{manage.announcement}</p>
        </>
      ) : null}
    <TableShell caption={structure ? "Teams of the organization nested by parent, with usage attributed to each team and its sub-teams in the selected period" : "Teams of the organization with usage attributed to each team in the selected period"}>
      <thead className="border-b border-border bg-muted/40">
        <tr>
          <SortableHeader label="Team / member" active={sort.key === "name"} direction={sort.direction} onSort={() => onSortChange?.("name")} />
          {!structure ? (
            <>
              <th scope="col" className={HEADER_CELL}>Type</th>
              <th scope="col" className={HEADER_CELL}>Path</th>
            </>
          ) : null}
          <th scope="col" className={HEADER_CELL}>Progress · current</th>
          {/* Usage columns only sort when the caller may see figures; without
              authority every value is "Restricted" and an order over them would
              be an order over nothing. */}
          {canViewUsage ? (
            <SortableHeader label={structure ? "Total · incl. sub-teams" : "Usage · selected period"} active={sort.key === "usage"} direction={sort.direction} onSort={() => onSortChange?.("usage")} />
          ) : (
            <th scope="col" className={HEADER_CELL}>{structure ? "Total · incl. sub-teams" : "Usage · selected period"}</th>
          )}
          {structure ? <th scope="col" className={HEADER_CELL}>Direct</th> : null}
          <th scope="col" className={HEADER_CELL}>Insight</th>
          {advanced ? (
            <>
              {canViewUsage ? (
                <SortableHeader label="Cost / request" active={sort.key === "unit"} direction={sort.direction} onSort={() => onSortChange?.("unit")} />
              ) : (
                <th scope="col" className={HEADER_CELL}>Cost / request</th>
              )}
              {canViewUsage ? (
                <SortableHeader label="Tokens" active={sort.key === "tokens"} direction={sort.direction} onSort={() => onSortChange?.("tokens")} />
              ) : (
                <th scope="col" className={HEADER_CELL}>Tokens</th>
              )}
              <th scope="col" className={HEADER_CELL}>Share of org cost</th>
              <th scope="col" className={HEADER_CELL}>Last active</th>
            </>
          ) : null}
          {onSelect ? <th scope="col" className={HEADER_CELL}><span className="sr-only">Details</span></th> : null}
          {manage ? <th scope="col" className={`${HEADER_CELL} text-right`}>Manage</th> : null}
        </tr>
      </thead>
      {items.map((item) => {
        const { node } = item;
        const team = node.team;
        const rosterId = `people-roster-${team.internal_id}`;
        if (item.kind === "roster") {
          return (
            <tbody key={`roster-${team.id}`} id={rosterId} className="border-b border-border bg-muted/20">
              <TeamRoster team={team} depth={node.depth} columns={columns} teams={teams} {...props} />
            </tbody>
          );
        }
        const row = usageByTeam.get(String(team.internal_id));
        const own = canViewUsage ? figuresFrom(row) ?? (usageLoading ? null : { requests: 0, tokens: 0, cost: 0 }) : null;
        const total = totalFigures(props, team, own);
        const share = total && orgCost !== null ? shareOf(total.cost, orgCost) : null;
        const open = expanded.has(team.internal_id);
        const key = `team:${team.internal_id}`;
        const kind = kindOf(team, kinds);
        const sameAsTotal = own && total && own.cost === total.cost && own.requests === total.requests;
        return (
          <Fragment key={team.id}>
            <tbody className="border-b border-border">
              <tr
                className={`${selected === key ? "bg-muted/40" : ""} ${
                  dropTarget === team.internal_id ? "outline outline-2 -outline-offset-2 outline-primary bg-primary/5" : ""
                }`.trim() || undefined}
                aria-selected={onSelect ? selected === key : undefined}
                aria-level={structure ? node.depth + 1 : undefined}
                onDragOver={manage ? (e) => {
                  // preventDefault is what marks a row as a valid drop target;
                  // without it the browser refuses the drop silently.
                  if (!e.dataTransfer.types.includes(MEMBER_DRAG_TYPE)) return;
                  // Read through the ref: state is not committed yet on the
                  // first dragover after dragstart.
                  const from = manage.getDragging();
                  if (!from || from.teamId === team.internal_id) return;
                  e.preventDefault();
                  e.dataTransfer.dropEffect = "move";
                  setDropTarget(team.internal_id);
                } : undefined}
                onDragLeave={manage ? (e) => {
                  // dragleave bubbles from the row's own cells, so crossing a
                  // <td> boundary inside the row fires it. Clearing there makes
                  // the highlight flicker as the pointer moves along the row;
                  // only a leave that truly exits the row counts.
                  if (e.relatedTarget instanceof Node && e.currentTarget.contains(e.relatedTarget)) return;
                  setDropTarget((cur) => (cur === team.internal_id ? null : cur));
                } : undefined}
                onDrop={manage ? (e) => {
                  e.preventDefault();
                  setDropTarget(null);
                  const payload = readMemberDrag(e.dataTransfer);
                  manage.setDragging(null);
                  if (!payload || payload.teamId === team.internal_id) return;
                  const source = tree.byId.get(payload.teamId);
                  const member = props.rosters[payload.teamId]?.data?.find((m) => m.user_id === payload.userId);
                  if (!source || !member) return;
                  void manage.moveMember(source, team, member);
                } : undefined}
              >
                <td className="relative p-3" style={structure && node.depth > 0 ? { paddingLeft: 12 + node.depth * INDENT } : undefined}>
                  {structure && node.depth > 0 ? (
                    // The indent guide: one dashed line per level, so a reader
                    // can follow a sub-team back to its parent by eye.
                    <span aria-hidden className="pointer-events-none absolute inset-y-0 border-l border-dashed border-border" style={{ left: 12 + (node.depth - 1) * INDENT + 14 }} />
                  ) : null}
                  <div className="flex items-start gap-2">
                    <button
                      type="button"
                      id={`people-toggle-${team.internal_id}`}
                      className="mt-0.5 inline-flex size-7 shrink-0 items-center justify-center rounded-md border border-border text-muted-foreground hover:bg-muted hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                      aria-expanded={open}
                      aria-controls={rosterId}
                      aria-label={`${open ? "Collapse" : "Expand"} ${team.name}${structure && node.hasChildren ? " sub-teams and members" : " members"}`}
                      onClick={() => onToggle(team.internal_id)}
                    >
                      {open ? <Minus className="size-4" aria-hidden /> : <Plus className="size-4" aria-hidden />}
                    </button>
                    <div className="min-w-0">
                      <div className="flex flex-wrap items-center gap-2">
                        <Link to="/people/teams/$teamId" params={{ teamId: String(team.internal_id) }} search={linkSearch} className="font-medium underline-offset-2 hover:underline">
                          {team.name}
                        </Link>
                        {structure ? <TeamKindBadge kind={kind} /> : null}
                      </div>
                      <div className="text-xs text-muted-foreground">{structure ? teamCountsLine(team) : `${formatInt(team.member_count)} ${team.member_count === 1 ? "member" : "members"}`}</div>
                    </div>
                  </div>
                </td>
                {!structure ? (
                  <>
                    <td className="p-3"><TeamKindBadge kind={kind} /></td>
                    <td className="p-3">
                      {pathOf(tree, team.internal_id).length > 1 ? <TeamPath names={pathOf(tree, team.internal_id).slice(0, -1)} current={false} /> : <span className="text-xs text-muted-foreground">top level</span>}
                    </td>
                  </>
                ) : null}
                <td className="p-3"><ProgressCell compact /></td>
                <td className="p-3">
                  <UsageCell figures={total} loading={usageLoading} restricted={!canViewUsage} error={usageError} spark={sparkByTeam.get(String(team.internal_id))} />
                </td>
                {structure ? (
                  <td className="p-3 text-sm">
                    {!canViewUsage ? (
                      <span className="text-muted-foreground">—</span>
                    ) : usageError || !own ? (
                      <span className="text-muted-foreground">—</span>
                    ) : sameAsTotal ? (
                      <span className="text-xs text-muted-foreground">{node.hasChildren ? "no sub-team usage" : "same as total"}</span>
                    ) : (
                      <div>
                        <div className="tabular-nums">{formatCurrency(own.cost)}</div>
                        <div className="text-xs text-muted-foreground">direct only</div>
                      </div>
                    )}
                  </td>
                ) : null}
                <td className="p-3">
                  <InsightCell text={!canViewUsage ? "Usage authority is separate from directory access" : usageError ? "Insight unavailable" : usageInsight(total, share, "organization")} muted={!canViewUsage || usageError || !total || total.requests === 0} />
                </td>
                {advanced ? <AdvancedUsageCells figures={total} share={share} restricted={!canViewUsage || usageError} /> : null}
                {onSelect ? (
                  <td className="p-3 text-right">
                    <Button variant="ghost" size="sm" onClick={() => onSelect(key)} aria-pressed={selected === key}>Details</Button>
                  </td>
                ) : null}
                {manage ? (
                  <td className="p-3 text-right text-xs text-muted-foreground">
                    <div className="flex items-center justify-end gap-2">
                      {manage.dragging && manage.dragging.teamId !== team.internal_id
                        ? <span className="font-medium text-primary">Drop to move here</span>
                        : <span>{open ? "Editing below" : "Expand to edit"}</span>}
                      {onAction ? (
                        <DropdownMenu>
                          <DropdownMenuTrigger asChild>
                            <Button variant="ghost" size="icon" className="size-7" aria-label={`Actions for ${team.name}`}>
                              <MoreHorizontal className="size-4" />
                            </Button>
                          </DropdownMenuTrigger>
                          <DropdownMenuContent align="end">
                            <DropdownMenuItem onSelect={() => onAction(team, "add-child")}>Add sub-team</DropdownMenuItem>
                            <DropdownMenuItem onSelect={() => onAction(team, "settings")}>Settings</DropdownMenuItem>
                            <DropdownMenuItem onSelect={() => onAction(team, "move")}>Move…</DropdownMenuItem>
                            <DropdownMenuSeparator />
                            <DropdownMenuItem onSelect={() => onAction(team, "archive")}>Archive</DropdownMenuItem>
                            <DropdownMenuItem variant="destructive" onSelect={() => onAction(team, "delete")}>Delete…</DropdownMenuItem>
                          </DropdownMenuContent>
                        </DropdownMenu>
                      ) : null}
                    </div>
                  </td>
                ) : null}
              </tr>
            </tbody>
          </Fragment>
        );
      })}
    </TableShell>
    </>
  );
}

function TeamRoster({ team, depth, columns, teams, rosters, rosterSourceFor, query, visible, onLoadMore, advanced, linkSearch, canViewUsage, usageByTeam, membership, onSelect, view }: TeamsTableProps & { team: OrgTeam; depth: number; columns: number; teams: OrgTeam[] }) {
  const manage = membership?.canManage ? membership : undefined;
  const roster = rosters[team.internal_id];
  const source = rosterSourceFor(team);
  const indent = view === "structure" ? 48 + depth * INDENT : 48;
  const usage = useAnalyticsQuery(
    source ? queryKey(source.key, "roster-usage", query) : null,
    async (signal) => {
      if (!source) throw new Error("restricted");
      return source.breakdown(query, "user", { sort: "cost", limit: 200, offset: 0 }, signal);
    },
    { enabled: source !== null },
  );
  const byUser = useMemo(() => indexBreakdown(usage.data), [usage.data]);
  const teamCost = figuresFrom(usageByTeam.get(String(team.internal_id)))?.cost ?? null;
  const members = useMemo(() => [...(roster?.data ?? [])].sort((a, b) => (a.name || a.email || "").localeCompare(b.name || b.email || "")), [roster?.data]);
  // The breakdown keys members by user id. A key whose owner has left the team
  // still carries its usage here, so an unknown id gets a placeholder rather
  // than being hidden.
  const memberLabelFor = useCallback((_dimension: BreakdownDimension, key: string) => {
    const member = members.find((m) => String(m.user_id) === key);
    return member?.name || member?.email || `User ${key}`;
  }, [members]);
  const shown = Math.min(visible[team.internal_id] ?? ROSTER_PAGE, members.length);

  if (roster?.error) {
    return (
      <tr>
        <td colSpan={columns} className="p-3 text-sm" style={{ paddingLeft: indent }}>
          <span role="alert" className="text-destructive">The roster of {team.name} could not be loaded.</span>{" "}
          <Button variant="link" size="sm" onClick={roster.reload}>Retry</Button>
        </td>
      </tr>
    );
  }
  if (!roster || roster.loading && !roster.data) {
    return (
      <tr>
        <td colSpan={columns} className="p-3 text-sm text-muted-foreground" aria-busy="true" style={{ paddingLeft: indent }}>
          <Loader2 className="mr-2 inline size-4 animate-spin" aria-hidden />Loading the {team.name} roster…
        </td>
      </tr>
    );
  }
  if (members.length === 0) {
    return (
      <tr>
        <td colSpan={columns} className="space-y-3 p-3 text-sm text-muted-foreground" style={{ paddingLeft: indent }}>
          <p>{team.name} has no direct members.{team.children_count > 0 ? " People on its sub-teams are listed under each sub-team." : " Team-attributed usage, if any, came from keys bound to the team before their owners left."}</p>
          {manage ? <AddMemberControl team={team} roster={roster?.data ?? []} membership={manage} /> : null}
        </td>
      </tr>
    );
  }
  return (
    <>
      <tr className="text-xs text-muted-foreground">
        <td colSpan={columns} className="px-3 pt-3 pb-1" style={{ paddingLeft: indent }}>
          {/* The donut leads, before the caption: this cell spans every column,
              and the roster is widest in Advanced mode, so anything pushed to
              the far end of the row sits outside the horizontal scroll and is
              never seen. */}
          <div className="flex flex-wrap items-center gap-4">
            {source && !usage.error ? (
              // The whole breakdown, not just the rows below: a team keeps the
              // usage of keys whose owners have left, and dropping those slices
              // would stop the ring adding up to the team's own cost. The
              // centre is that cost, so each slice reads as the same share the
              // member's row shows. The fixed width is load-bearing: `size` is
              // the donut's height only, and the ring measures this box, which
              // a flex row would otherwise shrink to nothing.
              <div className="shrink-0" style={{ width: ROSTER_DONUT_SIZE }}>
                <BreakdownDonut
                  page={usage.data}
                  metric="cost"
                  dimension="user"
                  labelFor={memberLabelFor}
                  whole={{ requests: 0, tokens: 0, cost: teamCost ?? 0 }}
                  size={ROSTER_DONUT_SIZE}
                />
              </div>
            ) : null}
            <span>
              All {formatInt(members.length)} direct members · {team.name} · usage attributed to this team · Showing {formatInt(shown)} of {formatInt(members.length)}
              {members.length !== team.member_count ? ` (directory count ${formatInt(team.member_count)})` : ""}
            </span>
          </div>
        </td>
      </tr>
      {members.slice(0, shown).map((member) => {
        const row = byUser.get(String(member.user_id));
        const restricted = !source;
        const figures = restricted ? null : figuresFrom(row) ?? (usage.isLoading ? null : { requests: 0, tokens: 0, cost: 0 });
        const share = figures && teamCost !== null ? shareOf(figures.cost, teamCost) : null;
        // The owner cannot be moved out of their own team — the backend
        // refuses the removal half — so their row is not a drag source.
        const owner = isTeamOwner(team, member.user_id);
        const draggable = Boolean(manage) && !owner;
        const dragged = manage?.dragging?.teamId === team.internal_id && manage.dragging.userId === member.user_id;
        return (
          <tr
            key={member.id}
            className={`border-t border-border/60 ${dragged ? "opacity-50" : ""}`.trim()}
            draggable={draggable}
            onDragStart={draggable ? (e) => {
              e.dataTransfer.setData(MEMBER_DRAG_TYPE, JSON.stringify({ teamId: team.internal_id, userId: member.user_id }));
              e.dataTransfer.setData("text/plain", member.name || member.email || `User ${member.user_id}`);
              e.dataTransfer.effectAllowed = "move";
              manage?.setDragging({ teamId: team.internal_id, userId: member.user_id });
            } : undefined}
            onDragEnd={draggable ? () => manage?.setDragging(null) : undefined}
          >
            <td className="p-3" style={{ paddingLeft: indent }}>
              <div className="flex min-w-0 items-start gap-2">
                {manage ? (
                  <DragHandle
                    disabled={!draggable}
                    title={draggable ? `Drag ${member.name || member.email} onto another team to move them` : "The team owner cannot be moved"}
                  />
                ) : null}
                <div className="min-w-0">
                  <Link to="/people/members/$userId" params={{ userId: String(member.user_id) }} search={{ ...linkSearch, team: team.internal_id }} className="font-medium underline-offset-2 hover:underline">
                    {member.name || member.email || `User ${member.user_id}`}
                  </Link>
                  <div className="truncate text-xs text-muted-foreground">
                    {member.name && member.email ? `${member.email} · ` : ""}{organizationRoleLabels[member.role] ?? member.role}
                  </div>
                </div>
              </div>
            </td>
            {view !== "structure" ? <><td className="p-3" /><td className="p-3" /></> : null}
            <td className="p-3"><ProgressCell compact /></td>
            <td className="p-3">
              <UsageCell figures={figures} loading={usage.isLoading} restricted={restricted} error={Boolean(usage.error)} emptyText="No requests attributed to this team" />
            </td>
            {view === "structure" ? <td className="p-3" /> : null}
            <td className="p-3">
              <InsightCell
                text={restricted ? (canViewUsage ? "Team usage unavailable" : "Usage restricted") : usage.error ? "Insight unavailable" : usageInsight(figures, share, "team")}
                muted
              />
            </td>
            {advanced ? <AdvancedUsageCells figures={figures} share={share} restricted={restricted || Boolean(usage.error)} /> : null}
            {onSelect ? <td className="p-3" /> : null}
            {manage ? (
              <td className="p-3">
                <MemberActions team={team} member={member} teams={teams} membership={manage} />
              </td>
            ) : null}
          </tr>
        );
      })}
      {shown < members.length ? (
        <tr>
          <td colSpan={columns} className="px-3 pb-3" style={{ paddingLeft: indent }}>
            <Button variant="outline" size="sm" onClick={() => onLoadMore(team.internal_id)}>
              Load more · {formatInt(members.length - shown)} remaining
            </Button>
          </td>
        </tr>
      ) : null}
      {manage ? (
        <tr>
          <td colSpan={columns} className="px-3 pb-3" style={{ paddingLeft: indent }}>
            <AddMemberControl team={team} roster={roster?.data ?? []} membership={manage} />
          </td>
        </tr>
      ) : null}
    </>
  );
}
