import { useEffect, useState } from "react";
import { ChevronRight } from "lucide-react";
import { cn } from "../lib/cn";
import { formatCurrency, formatInt, formatRelative } from "../lib/format";
import { TableSkeleton } from "../components/states";
import { formatActive } from "./format";
import { LivePill, initials } from "./sessions-table";
import { matchesPerson } from "./filter-bar";
import { Sparkline } from "./sparkline";
import type { InsightsMember, InsightsMemberStats, InsightsMembersSort } from "./types";

/** A roster member with no session in the window (from the directory, when the caller can read it). */
export interface SilentMember extends InsightsMember {
  team_name?: string;
}

export interface PeopleTableProps {
  members: InsightsMemberStats[] | undefined;
  /** Roster members who sent nothing; listed under their own tab, never as zero rows. */
  silent?: SilentMember[];
  /**
   * Show the Working on column: each member's latest session summary with
   * their theme chips, from the members response. On when the organization
   * has prompt summaries on; the cell is a dash until something is summarised.
   */
  workingOn?: boolean;
  /** A theme chip was clicked; the workspace turns it into a search. */
  onThemeClick?: (theme: string) => void;
  /** Client-side name/email search; rows that do not match are hidden, never removed from the counts. */
  search?: string;
  /** Client-side theme filter: only members whose themes carry this label. */
  theme?: string;
  depth: "simple" | "advanced";
  sort: InsightsMembersSort;
  onSortChange?: (sort: InsightsMembersSort) => void;
  /** Opens the person's page; silent members open it too, with nothing in range. */
  onSelect?: (member: InsightsMember) => void;
  /** The row's Details button: the person in the side panel, without leaving the page. */
  onDetails?: (member: InsightsMemberStats) => void;
  loading?: boolean;
  className?: string;
}

export type PeopleTab = "telemetry" | "silent";

const SORTS: { value: InsightsMembersSort; label: string }[] = [
  { value: "active", label: "Active time" },
  { value: "cost", label: "Cost" },
  { value: "prompts", label: "Prompts" },
  { value: "errors", label: "Errors" },
  { value: "last_seen", label: "Last seen" },
];

export function memberDisplayName(m: InsightsMember): string {
  return m.name || m.email || `User ${m.user_id}`;
}

export function changeCell(current: number, previous: number): { text: string; tone: "up" | "down" | "flat" | "new" } {
  if (previous <= 0) return current > 0 ? { text: "new", tone: "new" } : { text: "—", tone: "flat" };
  const ratio = (current - previous) / previous;
  if (Math.abs(ratio) < 0.005) return { text: "±0%", tone: "flat" };
  return { text: `${ratio > 0 ? "▲" : "▼"} ${Math.round(Math.abs(ratio) * 100)}%`, tone: ratio > 0 ? "up" : "down" };
}

/** Sort control for the table header; the workspace owns the state. */
export function PeopleSortControl({ sort, onSortChange, depth }: { sort: InsightsMembersSort; onSortChange: (s: InsightsMembersSort) => void; depth: "simple" | "advanced" }) {
  const options = depth === "advanced" ? SORTS : SORTS.filter((s) => s.value === "active" || s.value === "last_seen");
  return (
    <fieldset className="inline-flex overflow-hidden rounded-md border border-border p-0 text-xs">
      <legend className="sr-only">Sort people</legend>
      {options.map((o) => (
        <button key={o.value} type="button" onClick={() => onSortChange(o.value)} aria-pressed={sort === o.value} className={cn("px-2 py-1 border-r border-border last:border-r-0", sort === o.value ? "bg-primary/10 font-semibold text-primary" : "hover:bg-muted/60")}>{o.label}</button>
      ))}
    </fieldset>
  );
}

/** The two-tab switch for the People panel: who sent telemetry, who did not. */
export function PeopleTabs({ tab, onTabChange, counts, className }: { tab: PeopleTab; onTabChange: (t: PeopleTab) => void; counts: { telemetry: number | undefined; silent: number }; className?: string }) {
  const tabs: { value: PeopleTab; label: string; count: number | undefined }[] = [
    { value: "telemetry", label: "With telemetry", count: counts.telemetry },
    { value: "silent", label: "No telemetry", count: counts.silent },
  ];
  return (
    <fieldset className={cn("inline-flex items-center gap-0.5 rounded-lg border-0 bg-muted/60 p-0.5 text-xs", className)}>
      <legend className="sr-only">People</legend>
      {tabs.map((t) => (
        <button
          key={t.value}
          type="button"
          aria-pressed={tab === t.value}
          data-testid={`insights-people-tab-${t.value}`}
          onClick={() => onTabChange(t.value)}
          className={cn("inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 font-medium transition-colors", tab === t.value ? "bg-background text-foreground shadow-sm" : "text-muted-foreground hover:text-foreground")}
        >
          {t.label}
          <span className={cn("rounded-full px-1.5 font-mono text-[10px] tabular-nums", tab === t.value ? "bg-muted text-foreground" : "bg-muted/80 text-muted-foreground")}>{t.count == null ? "…" : formatInt(t.count)}</span>
        </button>
      ))}
    </fieldset>
  );
}

/**
 * The roster members with no session in the range, as a compact grid of
 * person cards. Each opens the person's page, like a table row does; the
 * page then says plainly that nothing arrived in range.
 */
export function SilentMembersGrid({ silent, total, onSelect, className }: { silent: SilentMember[]; total?: number; onSelect?: (member: InsightsMember) => void; className?: string }) {
  const n = total ?? silent.length;
  return (
    <div className={cn("px-4 py-3", className)} data-testid="insights-people-silent">
      <p className="mb-3 text-xs text-muted-foreground">
        <b className="font-semibold text-foreground">{formatInt(n)} {n === 1 ? "member" : "members"} sent no telemetry</b> in this range — not launched with <code className="rounded border border-border px-1 font-mono text-[10px]">tokamak launch</code>, or opted out. Missing telemetry is missing coverage, never zero work.
      </p>
      {silent.length === 0 ? (
        <p className="py-6 text-center text-sm text-muted-foreground">{n > 0 ? "Nobody here matches the search." : "Everyone on the roster sent telemetry."}</p>
      ) : (
        <ul className="grid gap-2 sm:grid-cols-2 lg:grid-cols-3 2xl:grid-cols-4" data-testid="insights-people-silent-grid">
          {silent.map((m) => {
            const name = memberDisplayName(m);
            const sub = [m.email && m.email !== name ? m.email : null, m.team_name ?? null].filter(Boolean).join(" · ");
            const inner = (
              <>
                <span className="grid size-7 shrink-0 place-items-center rounded-full border border-dashed border-border bg-muted/40 font-mono text-[10px] font-semibold text-muted-foreground" aria-hidden>{initials(name)}</span>
                <span className="min-w-0 flex-1">
                  <span className="block truncate text-sm font-medium">{name}</span>
                  <span className="block truncate text-[11px] text-muted-foreground">{sub || "No team"}</span>
                </span>
                {onSelect ? <ChevronRight className="size-4 shrink-0 text-muted-foreground" aria-hidden /> : null}
              </>
            );
            return (
              <li key={m.user_id} data-testid="insights-people-silent-row">
                {onSelect ? (
                  <button type="button" onClick={() => onSelect(m)} className="flex w-full items-center gap-2.5 rounded-lg border border-border bg-card px-3 py-2 text-left hover:bg-muted/60 focus-visible:outline focus-visible:outline-2 focus-visible:outline-foreground">
                    {inner}
                  </button>
                ) : (
                  <div className="flex w-full items-center gap-2.5 rounded-lg border border-border bg-card px-3 py-2">{inner}</div>
                )}
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
}

/**
 * The People table: everyone with telemetry in the window, most active first.
 * Simple shows who, a sparkline, active time and what they are working on;
 * Advanced adds the counters, cost, change against the previous period,
 * models and last seen. Rows are buttons that open the person's page; the
 * Details button opens the person in the side panel instead (every figure,
 * what they are working on, their latest sessions). The roster members who
 * sent nothing sit under their own tab, as a card grid.
 */
export function PeopleTable({ members, silent = [], workingOn, onThemeClick, search, theme, depth, onSelect, onDetails, loading, className, tab: tabProp, onTabChange }: PeopleTableProps & { tab?: PeopleTab; onTabChange?: (t: PeopleTab) => void }) {
  const [tabState, setTabState] = useState<PeopleTab>("telemetry");
  const tab = tabProp ?? tabState;
  const setTab = onTabChange ?? setTabState;
  // A tab with nothing behind it is not offered; fall back to the table.
  useEffect(() => {
    if (tab === "silent" && silent.length === 0 && !loading) setTab("telemetry");
  }, [tab, silent.length, loading, setTab]);
  if (loading && !members) return <TableSkeleton rows={6} className={className} />;
  const rows = (members ?? []).filter((m) => matchesPerson(search, m) && (!theme || (m.themes ?? []).includes(theme)));
  const silentRows = silent.filter((m) => matchesPerson(search, m));
  const advanced = depth === "advanced";
  const showWorkingOn = workingOn === true;
  const searching = Boolean(search?.trim()) || Boolean(theme);
  // Advanced shows the counters a manager scans (sessions, prompts, cost)
  // and gives the freed width to Working on; wall time, API calls, errors,
  // lines, commits, the change against the previous period and the models
  // are in the side panel behind each row's Details button.
  const colSpan = (advanced ? 7 : 4) + (showWorkingOn ? 1 : 0) + (onDetails ? 1 : 0) + 1;
  const showTabs = tabProp === undefined && silent.length > 0;
  if (tab === "silent") {
    return (
      <div className={cn("min-w-0", className)} data-testid="insights-people-table" data-depth={depth} data-tab="silent">
        {showTabs ? <div className="border-b border-border px-4 py-2"><PeopleTabs tab={tab} onTabChange={setTab} counts={{ telemetry: members?.length, silent: silent.length }} /></div> : null}
        <SilentMembersGrid silent={silentRows} total={silent.length} onSelect={onSelect} />
      </div>
    );
  }
  return (
    <div className={cn("min-w-0 overflow-x-auto", className)} data-testid="insights-people-table" data-depth={depth} data-tab="telemetry">
      {showTabs ? <div className="border-b border-border px-4 py-2"><PeopleTabs tab={tab} onTabChange={setTab} counts={{ telemetry: members?.length, silent: silent.length }} /></div> : null}
      <table className="w-full text-sm tabular-nums">
        <thead>
          <tr className="border-b border-border text-left text-[11px] uppercase tracking-wider text-muted-foreground">
            <th className="px-3 py-2 font-semibold">Member</th>
            <th className="px-3 py-2 font-semibold">Daily</th>
            <th className="px-3 py-2 text-right font-semibold">Active</th>
            {advanced && <th className="px-3 py-2 text-right font-semibold">Sessions</th>}
            {advanced && <th className="px-3 py-2 text-right font-semibold">Prompts</th>}
            {advanced && <th className="px-3 py-2 text-right font-semibold">Cost</th>}
            {showWorkingOn && <th className="px-3 py-2 font-semibold">Working on</th>}
            <th className="px-3 py-2 font-semibold">Last seen</th>
            {onDetails && <th className="px-3 py-2" aria-hidden />}
            <th className="px-3 py-2" aria-hidden />
          </tr>
        </thead>
        <tbody>
          {rows.map((m) => {
            const name = memberDisplayName(m);
            const cost = formatCurrency(m.attributed_cost_usd);
            return (
              <tr
                key={m.user_id}
                data-testid="insights-people-row"
                tabIndex={onSelect ? 0 : undefined}
                onClick={onSelect ? () => onSelect(m) : undefined}
                onKeyDown={onSelect ? (e) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); onSelect(m); } } : undefined}
                className={cn("border-b border-border last:border-b-0", onSelect && "cursor-pointer hover:bg-muted/60 focus-visible:bg-muted/60 focus-visible:outline-none")}
              >
                <td className="px-3 py-2.5 align-top">
                  <span className="flex items-center gap-2.5">
                    <span className="relative grid size-7 shrink-0 place-items-center rounded-full bg-muted font-mono text-[10px] font-semibold" aria-hidden>
                      {initials(name)}
                      {m.live && <span className="absolute -bottom-px -right-px size-2.5 rounded-full border-2 border-card bg-[var(--palette-green)]" />}
                    </span>
                    <span className="min-w-0">
                      <span className="block truncate font-medium">{name}</span>
                      <span className="block truncate text-[11px] text-muted-foreground">{m.team_name || (m.team_id == null ? "No team" : "")}{m.live ? <span className="ml-1 font-semibold text-[var(--palette-green)]">· live</span> : null}</span>
                    </span>
                  </span>
                </td>
                <td className="px-3 py-2.5 align-top"><Sparkline values={m.daily_active_seconds} live={m.live} title={`${name}: active time per day`} /></td>
                <td className="px-3 py-2.5 text-right font-medium align-top">{formatActive(m.active_seconds)}</td>
                {advanced && <td className="px-3 py-2.5 text-right align-top">{formatInt(m.sessions)}</td>}
                {advanced && <td className="px-3 py-2.5 text-right align-top">{formatInt(m.prompts)}</td>}
                {advanced && <td className="px-3 py-2.5 text-right whitespace-nowrap align-top" title={m.attribution_overlapping ? "Metered cost, upper bound: some sessions were matched by time window and overlapped on one key" : "Gateway-metered cost of the requests linked to this member's sessions"}>{cost}{m.attribution_overlapping ? <span className="ml-0.5 text-[10px] text-muted-foreground">*</span> : null}</td>}
                {showWorkingOn && (
                  <td className="w-full px-3 py-2.5 text-[13px] leading-relaxed align-top" style={{ minWidth: 360 }} data-testid="insights-working-on">
                    {m.working_on ? <span className="line-clamp-2" title={m.working_on}>{m.working_on}</span> : <span className="text-muted-foreground">{m.sessions > 0 ? "Not summarised yet" : "—"}</span>}
                    {m.themes && m.themes.length > 0 ? (
                      <span className="mt-1.5 flex flex-wrap gap-1">
                        {m.themes.slice(0, 4).map((t) =>
                          onThemeClick ? (
                            <button key={t} type="button" onClick={(e) => { e.stopPropagation(); onThemeClick(t); }} aria-pressed={theme === t} className={cn("rounded-full border border-border px-2 py-px text-[11px] hover:bg-muted", theme === t ? "border-primary/50 bg-primary/10 font-medium text-primary" : "bg-muted/40 text-foreground/80")} title={`Show everyone working on ${t}`}>{t}</button>
                          ) : (
                            <span key={t} className="rounded-full border border-border bg-muted/40 px-2 py-px text-[11px] text-foreground/80">{t}</span>
                          ),
                        )}
                      </span>
                    ) : null}
                  </td>
                )}
                <td className="px-3 py-2.5 text-xs whitespace-nowrap align-top">{m.live ? <LivePill /> : <span className="text-muted-foreground" title={m.last_seen_at}>{formatRelative(m.last_seen_at)}</span>}</td>
                {onDetails && (
                  <td className="px-3 py-2.5 text-right align-top">
                    <button
                      type="button"
                      data-testid="insights-people-details"
                      onClick={(e) => { e.stopPropagation(); onDetails(m); }}
                      onKeyDown={(e) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); e.stopPropagation(); onDetails(m); } }}
                      className="rounded-md border border-border px-2 py-1 text-xs font-medium whitespace-nowrap hover:bg-muted/60 focus-visible:outline focus-visible:outline-2 focus-visible:outline-foreground"
                    >
                      Details
                    </button>
                  </td>
                )}
                <td className="px-3 py-2.5 text-muted-foreground align-top"><ChevronRight className="size-4" aria-hidden /></td>
              </tr>
            );
          })}
          {!loading && rows.length === 0 ? (
            <tr><td colSpan={colSpan} className="px-3 py-8 text-center text-sm text-muted-foreground">{theme ? `Nobody's summarised work in this range is about “${theme}”.` : searching ? `Nobody with telemetry matches “${search?.trim()}”.` : "No sessions in this range."}</td></tr>
          ) : null}
        </tbody>
      </table>
    </div>
  );
}
