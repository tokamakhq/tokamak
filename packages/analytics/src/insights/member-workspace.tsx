import { useCallback, useMemo, type ReactNode } from "react";
import type { DateWindow } from "../types";
import { cn } from "../lib/cn";
import { computeDelta, formatCurrency, formatInt, formatPercent } from "../lib/format";
import { useAnalyticsQuery } from "../lib/query";
import { defaultGranularity, granularitiesFor } from "../lib/ranges";
import { ErrorBanner, Panel } from "../components/states";
import { KpiGrid, KpiTile } from "../components/kpi-tiles";
import { RangeToolbar } from "../components/toolbar";
import { BarList, HourOfDayBars } from "./bars";
import { DayCalendar } from "./heatmap";
import { DigestPanel } from "./digest-panel";
import { formatActive, formatLines, hourProfile, hourShare } from "./format";
import { LiveNowStrip, type InsightsDepth, type InsightsViewState, useDigest, useInsightsData } from "./insights-workspace";
import { SessionSheet } from "./session-sheet";
import { SessionsTable, shortModel } from "./sessions-table";
import { localTZOffset } from "./source";
import type { InsightsQuery, InsightsSession, InsightsSource } from "./types";

export interface InsightsMemberWorkspaceProps {
  /** The organization-admin surface pinned to this member. */
  source: InsightsSource;
  /** The organization-wide source, for the member's share of the whole. */
  orgSource?: InsightsSource;
  window: DateWindow;
  state: InsightsViewState;
  onStateChange: (patch: Partial<InsightsViewState>) => void;
  depth?: InsightsDepth;
  summaries?: boolean;
  memberName: string;
  header?: ReactNode;
  className?: string;
}

/**
 * One person: their sessions, what they worked on (when summaries are on),
 * their rhythm, and every session with its timeline and request lines.
 * Simple shows the summary and the sessions; Advanced adds rhythm, tools,
 * models and the comparison against the previous period.
 */
export function InsightsMemberWorkspace({ source, orgSource, window, state, onStateChange, depth = "simple", summaries = false, memberName, header, className }: InsightsMemberWorkspaceProps) {
  const tz = useMemo(() => localTZOffset(), []);
  const query = useMemo<InsightsQuery>(() => ({ window, filters: state.filters }), [window, state.filters]);
  const advanced = depth === "advanced";
  const { summary, live, list, timeline, sessionSummary, offset, setOffset } = useInsightsData(source, query, state, tz, { summaries });
  const orgSummary = useAnalyticsQuery(
    advanced && orgSource ? `${orgSource.key}|insights-summary|${JSON.stringify([{ window, filters: {} }, tz])}` : null,
    (signal) => (orgSource ? orgSource.summary({ window, filters: {} }, tz, signal) : Promise.reject(new Error("unavailable"))),
    { scope: orgSource?.key },
  );
  const calendarWindow = useMemo<DateWindow>(() => {
    // The rhythm calendar always shows the last 13 weeks, whatever the range.
    const end = new Date();
    const start = new Date(end.getTime() - 91 * 24 * 3600 * 1000);
    return { start: start.toISOString().slice(0, 10), end: end.toISOString().slice(0, 10) };
  }, []);
  const calendar = useAnalyticsQuery(
    advanced ? `${source.key}|insights-calendar|${JSON.stringify([calendarWindow, tz])}` : null,
    (signal) => source.heatmap({ window: calendarWindow, filters: {} }, "day", tz, signal),
    { scope: source.key },
  );
  const hours = useAnalyticsQuery(
    advanced ? `${source.key}|insights-hours|${JSON.stringify([query, tz])}` : null,
    (signal) => source.heatmap(query, "member_hour", tz, signal),
    { scope: source.key },
  );
  const insights = useAnalyticsQuery(
    advanced && source.insights ? `${source.key}|insights-insights|${JSON.stringify([query])}` : null,
    (signal) => (source.insights ? source.insights(query, signal) : Promise.reject(new Error("insights unavailable"))),
    { scope: source.key },
  );
  const digest = useDigest(source, query, tz, summaries && Boolean(source.digest));
  const select = useCallback((s: InsightsSession) => onStateChange({ session: s.id === state.session ? undefined : s.id }), [onStateChange, state.session]);
  const openSession = useCallback((id: string | undefined) => onStateChange({ session: id }), [onStateChange]);
  // The panel steps through the list the session was opened from.
  const sessionList = useMemo(() => {
    const id = state.session;
    if (!id) return [];
    for (const l of [list.data?.sessions, live.data?.sessions]) if (l?.some((x) => x.id === id)) return l;
    return [];
  }, [state.session, list.data, live.data]);
  const refresh = useCallback(() => {
    summary.refetch();
    live.refetch();
    list.refetch();
    timeline.refetch();
    if (advanced) {
      calendar.refetch();
      hours.refetch();
      insights.refetch();
      orgSummary.refetch();
    }
  }, [summary.refetch, live.refetch, list.refetch, timeline.refetch, calendar.refetch, hours.refetch, insights.refetch, orgSummary.refetch, advanced]);

  const s = summary.data;
  const prev = s?.previous ?? null;
  const org = orgSummary.data;
  const profile = useMemo(() => hourProfile(hours.data?.members), [hours.data]);
  const evening = hourShare(profile, 17, 2);
  const morning = hourShare(profile, 6, 12);
  const toolTotal = insights.data?.by_tool.reduce((a, b) => a + b.count, 0) ?? 0;
  const modelTotal = insights.data?.by_model.reduce((a, b) => a + b.count, 0) ?? 0;
  const error = summary.error ?? list.error;

  return (
    <div className={cn("min-w-0 space-y-6", className)} data-testid="insights-member-workspace" data-depth={depth}>
      {header}
      <RangeToolbar
        range={state.range}
        start={state.start}
        end={state.end}
        window={window}
        granularity={defaultGranularity(window)}
        granularities={granularitiesFor(window)}
        showGranularity={false}
        isFetching={summary.isFetching || list.isFetching}
        onRangeChange={(range) => onStateChange({ range, start: undefined, end: undefined })}
        onCustomWindow={(start, end) => onStateChange({ range: "custom", start, end })}
        onGranularityChange={() => undefined}
        onRefresh={refresh}
      />
      {error ? <ErrorBanner message={error.message || "Session activity could not be loaded."} onRetry={refresh} /> : null}

      <KpiGrid className={advanced ? "xl:grid-cols-5" : "xl:grid-cols-3"}>
        <KpiTile label="Active time" value={s ? formatActive(s.active_seconds) : "—"} hint={s ? `${formatInt(s.sessions)} ${s.sessions === 1 ? "session" : "sessions"}${advanced && prev ? ` · ${formatActive(prev.active_seconds)} previous` : ""}` : undefined} delta={advanced && s && prev ? computeDelta(s.active_seconds, prev.active_seconds) : undefined} polarity="neutral" loading={summary.isLoading} />
        <KpiTile label="Prompts" value={s ? formatInt(s.prompts) : "—"} hint={s ? `${formatInt(s.api_requests)} API calls${(s.api_errors ?? 0) > 0 ? ` · ${formatInt(s.api_errors ?? 0)} errors` : ""}` : undefined} delta={advanced && s && prev ? computeDelta(s.prompts, prev.prompts) : undefined} polarity="neutral" loading={summary.isLoading} />
        {advanced && <KpiTile label="Shipped" value={s ? `${formatInt(s.commits)} commits` : "—"} hint={s ? `${formatInt(s.pull_requests)} PRs · ${formatLines(s.lines_added, s.lines_removed)} lines` : undefined} delta={s && prev ? computeDelta(s.commits, prev.commits) : undefined} polarity="higher-is-good" loading={summary.isLoading} />}
        <KpiTile label="Metered cost" value={s ? formatCurrency(s.attributed_cost_usd ?? "0") : "—"} hint={s ? `${formatCurrency(s.reported_cost_usd ?? "0")} client-reported` : undefined} delta={advanced && s && prev ? computeDelta(Number(s.attributed_cost_usd ?? 0), Number(prev.attributed_cost_usd)) : undefined} polarity="lower-is-good" loading={summary.isLoading} />
        {advanced && (
          <KpiTile
            label={`Share of ${orgSource?.title ?? "organization"}`}
            value={s && org && org.active_seconds > 0 ? formatPercent(s.active_seconds / org.active_seconds, 0) : "—"}
            hint={s && org ? `of active time · ${org.attributed_cost_usd && Number(org.attributed_cost_usd) > 0 ? formatPercent(Number(s.attributed_cost_usd ?? 0) / Number(org.attributed_cost_usd), 0) : "—"} of cost` : undefined}
            loading={orgSummary.isLoading}
          />
        )}
      </KpiGrid>

      {(live.data?.sessions.length ?? 0) > 0 ? <LiveNowStrip sessions={live.data?.sessions ?? []} onSelect={select} singleMember /> : null}

      {/* Digest on its own row (see InsightsWorkspace): the rhythm and tools
          panels otherwise stretch to the height of whatever the model wrote. */}
      {summaries ? <DigestPanel title={`What ${memberName} worked on`} digest={digest.data} loading={digest.isLoading} fetching={digest.isFetching} error={digest.error} onRegenerate={digest.regenerate} regenerating={digest.regenerating} depth={depth} /> : null}
      {advanced ? (
          <div className="grid gap-4 xl:grid-cols-2">
            <Panel title="Rhythm" description="Last 13 weeks · active minutes per day, then by local hour in this range" data-testid="insights-rhythm">
              {calendar.data ? <DayCalendar heatmap={calendar.data} /> : <div className="h-24 animate-pulse rounded-md bg-muted" aria-hidden />}
              <div className="mt-4">
                <p className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground">Hour of day</p>
                <HourOfDayBars profile={profile} className="mt-2" />
                {evening != null && morning != null ? (
                  <p className="mt-2 text-xs text-muted-foreground">
                    {evening >= 0.5 ? `Evening worker — ${formatPercent(evening, 0)} of active minutes fall between 17:00 and 02:00.` : morning >= 0.5 ? `Morning worker — ${formatPercent(morning, 0)} of active minutes fall between 06:00 and 12:00.` : `Spread across the day — ${formatPercent(evening, 0)} in the evening, ${formatPercent(morning, 0)} in the morning.`}
                  </p>
                ) : null}
              </div>
            </Panel>
            <Panel title="Tools & models" description="Share of calls in this range" data-testid="insights-member-tools">
              {insights.data ? (
                <div className="space-y-3">
                  <BarList rows={insights.data.by_tool.slice(0, 6).map((t) => ({ key: t.key, label: t.key, value: t.count, figures: [toolTotal ? `${Math.round((t.count / toolTotal) * 100)}%` : "—"] }))} emptyText="No tool calls reported." />
                  {insights.data.by_model.length > 0 ? (
                    <div className="flex flex-wrap gap-1.5">
                      {insights.data.by_model.slice(0, 5).map((m) => (
                        <span key={m.key} className="rounded-full border border-border px-2 py-0.5 text-[11px] text-muted-foreground" title={m.key}>{shortModel(m.key)} · {modelTotal ? `${Math.round((m.count / modelTotal) * 100)}%` : "—"}</span>
                      ))}
                    </div>
                  ) : null}
                </div>
              ) : (
                <div className="h-28 animate-pulse rounded-md bg-muted" aria-hidden />
              )}
            </Panel>
          </div>
      ) : null}

      <Panel
        title="Sessions"
        description={list.data ? `${formatInt(list.data.total)} in range · newest first · Details opens the timeline${summaries ? " and prompt-by-prompt summary" : ""}` : undefined}
        bodyClassName="p-0"
        actions={list.data && (offset > 0 || list.data.next_offset != null) ? (
          <div className="flex items-center gap-2 text-xs">
            <button type="button" className="rounded border border-border px-2 py-1 disabled:opacity-40" disabled={offset === 0} onClick={() => setOffset(Math.max(0, offset - 50))}>Newer</button>
            <button type="button" className="rounded border border-border px-2 py-1 disabled:opacity-40" disabled={list.data.next_offset == null} onClick={() => setOffset(list.data?.next_offset ?? offset)}>Older</button>
          </div>
        ) : undefined}
      >
        <SessionsTable sessions={list.data?.sessions} loading={list.isLoading} selectedId={state.session ?? null} onSelect={select} hideMember />
      </Panel>

      <SessionSheet sessionId={state.session} sessions={sessionList} timeline={timeline.data} loading={timeline.isLoading} error={timeline.error ? "This session could not be loaded. It may be outside your scope or expired." : null} summary={summaries ? sessionSummary.data : undefined} summaryError={summaries ? sessionSummary.error : undefined} summaryLoading={summaries && sessionSummary.isLoading} depth={depth} hideMember onSelect={openSession} />
    </div>
  );
}
