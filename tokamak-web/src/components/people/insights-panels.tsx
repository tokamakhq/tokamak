import { useMemo } from "react";
import { Link } from "@tanstack/react-router";
import { Activity, ArrowUpRight } from "lucide-react";
import { Button } from "@tokamak/ui";
import {
  DayCalendar,
  ErrorBanner,
  LiveNowStrip,
  MemberHourHeatmap,
  Panel,
  type InsightsSource,
  formatInt,
  localTZOffset,
  resolveWindow,
  useAnalyticsQuery,
} from "@tokamak/analytics";

// Compact Insights panels for the People pages. They read the same Insights source
// the /insights page would build for the entity, over a fixed recent window, and
// link out to the full page for filters, the session list and timelines.

const TEAM_RANGE = "30d" as const;
const MEMBER_RANGE = "90d" as const;

/** Team detail: who is live, and the member × hour grid for the last 30 days. */
export function TeamInsightsPanel({ source, teamId }: { source: InsightsSource; teamId: number }) {
  const tz = useMemo(() => localTZOffset(), []);
  const window = useMemo(() => resolveWindow(TEAM_RANGE, undefined, undefined), []);
  const query = useMemo(() => ({ window, filters: {} }), [window]);
  const live = useAnalyticsQuery(
    source.sessions ? `${source.key}|people-live|${JSON.stringify(query)}` : null,
    (signal) => (source.sessions ? source.sessions(query, { live: true, limit: 20 }, signal) : Promise.reject(new Error("unavailable"))),
    { ttlMs: 15_000, scope: source.key },
  );
  const heatmap = useAnalyticsQuery(`${source.key}|people-member-hour|${JSON.stringify([query, tz])}`, (signal) => source.heatmap(query, "member_hour", tz, signal), { scope: source.key });
  const error = live.error ?? heatmap.error;
  return (
    <Panel
      title={<span className="flex items-center gap-2"><Activity className="size-4 text-primary" aria-hidden />Activity</span>}
      description={`Coding-tool sessions launched through Tokamak · last 30 days · ${heatmap.data ? `${formatInt(heatmap.data.total_sessions)} sessions` : "loading"}`}
      actions={
        <Button variant="outline" size="xs" asChild>
          <Link to="/insights" search={{ scope: "team", team: teamId, grain: "member_hour", range: TEAM_RANGE }}>Open in Insights<ArrowUpRight className="size-3" aria-hidden /></Link>
        </Button>
      }
      data-testid="team-insights-panel"
    >
      {error ? <ErrorBanner message="Activity could not be loaded." onRetry={() => { live.refetch(); heatmap.refetch(); }} /> : null}
      <div className="space-y-4">
        <div>
          <p className="mb-2 text-xs font-medium text-muted-foreground">Live now</p>
          <LiveNowStrip sessions={live.data?.sessions ?? []} />
        </div>
        {heatmap.data ? <MemberHourHeatmap heatmap={heatmap.data} /> : <div className="h-32 animate-pulse rounded-md bg-muted" aria-hidden />}
      </div>
    </Panel>
  );
}

/** Member detail: the 90-day contribution calendar with a link to their sessions. */
export function MemberInsightsCalendar({ source, memberId }: { source: InsightsSource; memberId: number }) {
  const tz = useMemo(() => localTZOffset(), []);
  const window = useMemo(() => resolveWindow(MEMBER_RANGE, undefined, undefined), []);
  const query = useMemo(() => ({ window, filters: {} }), [window]);
  const heatmap = useAnalyticsQuery(`${source.key}|people-day|${JSON.stringify([query, tz])}`, (signal) => source.heatmap(query, "day", tz, signal), { scope: source.key });
  const summary = useAnalyticsQuery(`${source.key}|people-summary|${JSON.stringify([query, tz])}`, (signal) => source.summary(query, tz, signal), { scope: source.key });
  return (
    <Panel
      title={<span className="flex items-center gap-2"><Activity className="size-4 text-primary" aria-hidden />Activity</span>}
      description={summary.data ? `${formatInt(summary.data.sessions)} sessions · ${formatInt(summary.data.prompts)} prompts · last 90 days${summary.data.live_now ? " · live now" : ""}` : "Coding-tool sessions launched through Tokamak · last 90 days"}
      actions={
        <Button variant="outline" size="xs" asChild>
          <Link to="/insights" search={{ scope: "org", member: memberId, range: MEMBER_RANGE }}>Sessions in Insights<ArrowUpRight className="size-3" aria-hidden /></Link>
        </Button>
      }
      data-testid="member-insights-calendar"
    >
      {heatmap.error ? <ErrorBanner message="Activity could not be loaded." onRetry={heatmap.refetch} /> : null}
      {heatmap.data ? <DayCalendar heatmap={heatmap.data} /> : <div className="h-28 animate-pulse rounded-md bg-muted" aria-hidden />}
    </Panel>
  );
}
