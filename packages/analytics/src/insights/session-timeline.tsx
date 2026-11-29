import { useMemo } from "react";
import { X } from "lucide-react";
import { Button } from "@tokamak/ui";
import { cn } from "../lib/cn";
import { formatCurrency, formatDateTime, formatDuration, formatInt } from "../lib/format";
import { LoadingBlock } from "../components/states";
import { LivePill, SourceBadge, attributionTitle, clientLabel, linkQualityOf, meteredCost, sessionDisplayName } from "./sessions-table";
import type { InsightsTimeline, InsightsTimelineBucket } from "./types";

const MAX_BARS = 240;

/**
 * Collapses per-minute buckets into at most MAX_BARS bars so a two-day session
 * still fits one row; each bar carries the minutes it covers.
 */
export function collapseBuckets(buckets: InsightsTimelineBucket[], start: string, end: string, maxBars = MAX_BARS): { at: number; minutes: number; prompts: number; api_requests: number; api_errors: number; tool_results: number }[] {
  const s = Date.parse(start);
  const e = Math.max(Date.parse(end), s + 60_000);
  const span = e - s;
  const totalMinutes = Math.max(1, Math.ceil(span / 60_000));
  const per = Math.max(1, Math.ceil(totalMinutes / maxBars));
  const bars = Array.from({ length: Math.ceil(totalMinutes / per) }, (_, i) => ({ at: s + i * per * 60_000, minutes: per, prompts: 0, api_requests: 0, api_errors: 0, tool_results: 0 }));
  for (const b of buckets) {
    const t = Date.parse(b.minute);
    const i = Math.min(bars.length - 1, Math.max(0, Math.floor((t - s) / (per * 60_000))));
    if (!bars[i]) continue;
    bars[i].prompts += b.prompts;
    bars[i].api_requests += b.api_requests;
    bars[i].api_errors += b.api_errors;
    bars[i].tool_results += b.tool_results;
  }
  return bars;
}

function Meta({ label, value }: { label: string; value: string }) {
  return (
    <span className="text-xs text-muted-foreground">
      {label} <b className="font-mono font-medium text-foreground">{value}</b>
    </span>
  );
}

export function SessionTimeline({ timeline, loading, error, onClose, className }: {
  timeline: InsightsTimeline | undefined;
  loading?: boolean;
  error?: string | null;
  onClose?: () => void;
  className?: string;
}) {
  const bars = useMemo(() => (timeline ? collapseBuckets(timeline.buckets, timeline.session.started_at, timeline.session.last_seen_at) : []), [timeline]);
  const peak = useMemo(() => Math.max(1, ...bars.map((b) => b.api_requests + b.tool_results)), [bars]);
  if (loading && !timeline) return <LoadingBlock className={className} />;
  if (error) return <p role="alert" className={cn("text-sm text-destructive", className)}>{error}</p>;
  if (!timeline) return null;
  const s = timeline.session;
  const name = sessionDisplayName(s);
  return (
    <section className={cn("rounded-xl border border-border bg-card p-4 text-card-foreground", className)} aria-label={`Timeline for ${name}'s session`} data-testid="insights-session-timeline">
      <header className="flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0">
          <h3 className="text-sm font-semibold">
            {name} · {clientLabel(s.client)}
            {s.models.length ? <span className="font-normal text-muted-foreground"> · {s.models.join(", ")}</span> : null}
            <SourceBadge source={s.source} className="ml-2 align-[1px]" />
            {s.live ? <LivePill className="ml-2" /> : null}
          </h3>
          <p className="mt-0.5 text-xs text-muted-foreground">
            session {s.session_ref}… {s.terminal_type ? `· terminal ${s.terminal_type}` : ""} {s.start_type ? `· started ${s.start_type}` : ""} {s.app_version ? `· v${s.app_version}` : ""} {s.repository ? `· ${s.repository}` : ""}
          </p>
        </div>
        {onClose ? (
          <Button variant="ghost" size="xs" onClick={onClose} aria-label="Close timeline"><X className="size-3.5" aria-hidden /></Button>
        ) : null}
      </header>
      <div className="mt-3 flex flex-wrap gap-x-5 gap-y-1">
        <Meta label="Started" value={formatDateTime(s.started_at)} />
        <Meta label="Last seen" value={formatDateTime(s.last_seen_at)} />
        <Meta label="Duration" value={formatDuration(s.duration_seconds * 1000)} />
        <Meta label="Prompts" value={formatInt(s.prompts)} />
        <Meta label="API calls" value={formatInt(s.api_requests)} />
        <Meta label="Errors" value={formatInt(s.api_errors)} />
        <Meta label="Tool results" value={formatInt(s.tool_results)} />
        <Meta label="Lines" value={`+${formatInt(s.lines_added)} −${formatInt(s.lines_removed)}`} />
        <Meta label="Commits" value={formatInt(s.commits)} />
        <Meta label="PRs" value={formatInt(s.pull_requests)} />
        <Meta label="Client-reported cost" value={formatCurrency(s.reported_cost_usd)} />
        <span title={attributionTitle(s)}>
          <Meta label={linkQualityOf(s) === "window" && s.attribution.overlapping ? "Metered cost (upper bound)" : "Metered cost"} value={linkQualityOf(s) === "none" ? "none linked" : formatCurrency(meteredCost(s))} />
        </span>
      </div>
      <div className="mt-4 grid h-[72px] items-end gap-[2px]" style={{ gridTemplateColumns: `repeat(${Math.max(bars.length, 1)}, minmax(0, 1fr))` }} role="img" aria-label="Per-minute prompts and API calls">
        {bars.map((b) => {
          const height = Math.max(2, Math.round(((b.api_requests + b.tool_results) / peak) * 100));
          const label = `${formatDateTime(new Date(b.at).toISOString())}${b.minutes > 1 ? ` +${b.minutes} min` : ""}: ${b.prompts} prompts, ${b.api_requests} API calls, ${b.tool_results} tool results${b.api_errors ? `, ${b.api_errors} errors` : ""}`;
          return (
            <span key={b.at} title={label} className="flex h-full flex-col justify-end">
              <span className={cn("block w-full rounded-t-[2px]", b.prompts > 0 ? "bg-primary" : b.api_errors > 0 ? "bg-destructive/70" : "bg-primary/35")} style={{ height: `${b.prompts > 0 ? Math.max(height, 60) : height}%` }} />
            </span>
          );
        })}
      </div>
      <div className="mt-1 flex justify-between font-mono text-[10px] text-muted-foreground" aria-hidden>
        <span>{formatDateTime(s.started_at).split(", ").pop()}</span>
        <span>{formatDateTime(s.last_seen_at).split(", ").pop()}</span>
      </div>
      <div className="mt-2 flex flex-wrap items-center gap-4 text-xs text-muted-foreground">
        <span><i className="mr-1.5 inline-block size-2.5 rounded-[2px] bg-primary align-[-1px]" />Prompt minute</span>
        <span><i className="mr-1.5 inline-block size-2.5 rounded-[2px] bg-primary/35 align-[-1px]" />API calls and tool results</span>
        <span><i className="mr-1.5 inline-block size-2.5 rounded-[2px] bg-destructive/70 align-[-1px]" />API errors</span>
        <span className="ml-auto">Per-minute counts only. Prompt text and tool arguments are never sent.</span>
      </div>
    </section>
  );
}
