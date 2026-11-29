import { ArrowUpRight, ChevronRight } from "lucide-react";
import { Button } from "@tokamak/ui";
import { cn } from "../lib/cn";
import { formatCurrency, formatInt, formatRelative, shortModelName } from "../lib/format";
import { useAnalyticsQuery } from "../lib/query";
import { formatActive, formatLines } from "./format";
import { InsightsSheet } from "./insights-sheet";
import { changeCell, memberDisplayName } from "./people-table";
import { LivePill, clientLabel } from "./sessions-table";
import { Sparkline } from "./sparkline";
import type { InsightsMemberStats, InsightsQuery, InsightsSession, InsightsSource } from "./types";

/** How many of the person's sessions the panel lists. */
const RECENT_SESSIONS = 10;

function Fact({ label, value, hint, mono, tone }: { label: string; value: string; hint?: string; mono?: boolean; tone?: "good" | "bad" }) {
  return (
    <div className="min-w-0" title={hint}>
      <dt className="text-[11px] text-muted-foreground">{label}</dt>
      <dd className={cn("truncate text-sm font-medium tabular-nums", mono && "font-mono text-xs", tone === "good" && "text-[var(--success,#006300)]", tone === "bad" && "text-destructive")}>{value}</dd>
    </div>
  );
}

/**
 * One person at a glance, in the side panel: their figures for the range,
 * what they are working on, and their latest sessions — each of which opens
 * in the same panel. The full page stays one click away.
 */
export function PersonSheet({ member, source, query, onClose, onOpenPage, onOpenSession }: {
  member: InsightsMemberStats | undefined;
  source: InsightsSource;
  /** The page's query; the person's sessions are read with it plus their id. */
  query: InsightsQuery;
  onClose: () => void;
  onOpenPage?: () => void;
  onOpenSession?: (s: InsightsSession) => void;
}) {
  const listSessions = source.sessions;
  const personQuery: InsightsQuery | null = member ? { window: query.window, filters: { ...query.filters, userId: String(member.user_id) } } : null;
  const recent = useAnalyticsQuery(
    listSessions && personQuery ? `${source.key}|insights-person-sessions|${JSON.stringify(personQuery)}` : null,
    (signal) => (listSessions && personQuery ? listSessions(personQuery, { limit: RECENT_SESSIONS }, signal) : Promise.reject(new Error("sessions unavailable"))),
    { scope: source.key },
  );
  const m = member;
  const name = m ? memberDisplayName(m) : "";
  const change = m ? changeCell(m.active_seconds, m.previous_active_seconds) : null;
  return (
    <InsightsSheet
      open={Boolean(m)}
      onClose={onClose}
      title={name}
      description={m ? <>{m.team_name || (m.team_id == null ? "No team" : "")}{m.email && m.email !== name ? ` · ${m.email}` : ""} · {m.live ? "live now" : `last seen ${formatRelative(m.last_seen_at)}`}</> : undefined}
      data-testid="insights-person-sheet"
      actions={onOpenPage ? <Button variant="outline" size="xs" onClick={onOpenPage} data-testid="insights-person-open-page">Open full page<ArrowUpRight className="size-3.5" aria-hidden /></Button> : undefined}
    >
      {m ? (
        <div className="space-y-5">
          <div className="flex items-end justify-between gap-4">
            <div>
              <p className="text-[11px] text-muted-foreground">Active time</p>
              <p className="text-2xl font-semibold tabular-nums">{formatActive(m.active_seconds)}</p>
            </div>
            <Sparkline values={m.daily_active_seconds} live={m.live} title={`${name}: active time per day`} width={200} height={40} />
          </div>
          <dl className="grid grid-cols-3 gap-x-4 gap-y-3" data-testid="insights-person-facts">
            <Fact label="Sessions" value={formatInt(m.sessions)} />
            <Fact label="Prompts" value={formatInt(m.prompts)} />
            <Fact label="vs previous period" value={change?.text ?? "—"} tone={change?.tone === "up" ? "good" : change?.tone === "down" ? "bad" : undefined} hint="Active time against the previous period of the same length" />
            <Fact label="Wall" value={formatActive(m.wall_seconds)} hint="Session spans clipped to the window; the gap to Active is idle time" />
            <Fact label="API calls" value={formatInt(m.api_requests)} />
            <Fact label="Errors" value={m.api_errors > 0 ? formatInt(m.api_errors) : "—"} tone={m.api_errors > 0 ? "bad" : undefined} />
            <Fact label="Lines" value={formatLines(m.lines_added, m.lines_removed)} mono />
            <Fact label="Commits" value={formatInt(m.commits)} />
            <Fact label="PRs" value={formatInt(m.pull_requests)} />
            <Fact label={m.attribution_overlapping ? "Metered cost (upper bound)" : "Metered cost"} value={formatCurrency(m.attributed_cost_usd)} />
            <Fact label="Client-reported cost" value={formatCurrency(m.reported_cost_usd)} />
            <Fact label="Models" value={m.models.length === 0 ? "—" : m.models.map((x) => shortModelName(x, 20)).join(", ")} mono hint={m.models.join(", ")} />
          </dl>
          {m.working_on || (m.themes ?? []).length > 0 ? (
            <section>
              <h4 className="text-xs font-semibold uppercase tracking-wide text-muted-foreground">Working on</h4>
              {m.working_on ? <p className="mt-1.5 text-sm leading-relaxed">{m.working_on}</p> : null}
              {(m.themes ?? []).length > 0 ? (
                <div className="mt-2 flex flex-wrap gap-1">
                  {(m.themes ?? []).map((t) => <span key={t} className="rounded-full border border-border bg-muted/40 px-2 py-px text-[11px] text-foreground/80">{t}</span>)}
                </div>
              ) : null}
            </section>
          ) : null}
          {listSessions ? (
            <section>
              <h4 className="text-xs font-semibold uppercase tracking-wide text-muted-foreground">Latest sessions</h4>
              {recent.isLoading && !recent.data ? (
                <div className="mt-2 space-y-2" aria-hidden>{[0, 1, 2].map((i) => <div key={i} className="h-9 animate-pulse rounded-md bg-muted" />)}</div>
              ) : (recent.data?.sessions ?? []).length === 0 ? (
                <p className="mt-2 text-sm text-muted-foreground">No sessions in this range.</p>
              ) : (
                <ul className="mt-1.5 divide-y divide-border" data-testid="insights-person-sessions">
                  {(recent.data?.sessions ?? []).map((s) => (
                    <li key={s.id}>
                      <button type="button" onClick={() => onOpenSession?.(s)} disabled={!onOpenSession} className="grid w-full grid-cols-[1fr_auto_auto] items-center gap-3 rounded-md px-1 py-2 text-left hover:bg-muted/50 disabled:hover:bg-transparent">
                        <span className="min-w-0">
                          <span className="block truncate text-sm">{clientLabel(s.client)}{s.repository ? <span className="text-muted-foreground"> · {s.repository}</span> : null}</span>
                          <span className="block text-[11px] text-muted-foreground">{formatRelative(s.last_seen_at)} · {formatInt(s.prompts)} prompts{s.commits ? ` · ${formatInt(s.commits)} commits` : ""}</span>
                        </span>
                        <span className="font-mono text-xs text-muted-foreground">{s.live ? <LivePill /> : formatActive(s.active_seconds)}</span>
                        {onOpenSession ? <ChevronRight className="size-4 text-muted-foreground" aria-hidden /> : <span />}
                      </button>
                    </li>
                  ))}
                </ul>
              )}
              {recent.data && recent.data.total > RECENT_SESSIONS && onOpenPage ? (
                <button type="button" onClick={onOpenPage} className="mt-2 text-xs font-medium text-primary hover:underline">All {formatInt(recent.data.total)} sessions on {name}'s page</button>
              ) : null}
            </section>
          ) : null}
        </div>
      ) : null}
    </InsightsSheet>
  );
}
