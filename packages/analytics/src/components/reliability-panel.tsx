import { useMemo } from "react";
import {
  Bar,
  CartesianGrid,
  ComposedChart,
  Line,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from "recharts";
import type { DateWindow, Granularity, Reliability, ReliabilitySeries } from "../types";
import { cn } from "../lib/cn";
import { CHART_CHROME, SERIES_COLOR } from "../lib/colors";
import { formatCompact, formatDuration, formatInt, formatPercent, share } from "../lib/format";
import { bucketSequence, bucketStart, formatBucketLabel } from "../lib/ranges";
import { ChartTooltipContent } from "./chart-tooltip";
import { EmptyState, ErrorBanner, LoadingBlock, Panel, TableSkeleton } from "./states";

export interface ReliabilityPanelProps {
  reliability: Reliability | undefined;
  series: ReliabilitySeries | undefined;
  window: DateWindow;
  granularity: Granularity;
  loading?: boolean;
  seriesLoading?: boolean;
  error?: Error | null;
  onRetry?: () => void;
  className?: string;
}

const STAT_PLACEHOLDERS = ["success", "errors", "p50", "p95", "ttft", "stream", "cache-read", "cache-write"];

function Stat({ label, value, hint, tone }: { label: string; value: string; hint?: string; tone?: "good" | "bad" | "warn" }) {
  return (
    <div className="rounded-lg border border-border bg-background/40 px-3 py-2.5">
      <p className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground">{label}</p>
      <p
        className={cn(
          "mt-1 text-lg font-semibold tabular-nums leading-none",
          tone === "good" && "text-success",
          tone === "bad" && "text-destructive",
          tone === "warn" && "text-warning",
        )}
      >
        {value}
      </p>
      {hint && <p className="mt-1 text-[11px] text-muted-foreground">{hint}</p>}
    </div>
  );
}

/** Outcomes, latency percentiles, cache traffic and the error classes seen. */
export function ReliabilityPanel({
  reliability,
  series,
  window,
  granularity,
  loading,
  seriesLoading,
  error,
  onRetry,
  className,
}: ReliabilityPanelProps) {
  const rows = useMemo(() => {
    if (!series) return [];
    const byBucket = new Map<number, ReliabilitySeries["points"][number]>();
    for (const p of series.points) {
      byBucket.set(bucketStart(new Date(p.bucket_time), granularity).getTime(), p);
    }
    return bucketSequence(window, granularity).map((d) => {
      const p = byBucket.get(d.getTime());
      const requests = p?.request_count ?? 0;
      const errors = p?.error_count ?? 0;
      return {
        label: formatBucketLabel(d.getTime(), granularity, window),
        requests,
        errors,
        ok: Math.max(0, requests - errors),
        errorRate: requests > 0 ? errors / requests : null,
        // Latency is measured, not counted: an empty bucket is a gap, not zero.
        avg: p?.avg_duration_ms ?? null,
        p95: p?.p95_duration_ms ?? null,
        ttft: p?.avg_ttft_ms ?? null,
      };
    });
  }, [series, window, granularity]);

  if (error && !reliability) {
    return <ErrorBanner message="Could not load reliability figures." onRetry={onRetry} className={className} />;
  }

  const r = reliability;
  const successRate = r && r.request_count > 0 ? 1 - r.error_rate : null;
  const successTone = successRate == null ? undefined : successRate >= 0.99 ? "good" : successRate >= 0.95 ? "warn" : "bad";
  const promptTotal = r ? r.cache_read_tokens + r.cache_creation_tokens : 0;
  const errorShare = r ? r.errors.map((e) => ({ ...e, share: share(e.count, r.error_count) })) : [];

  return (
    <div className={cn("space-y-4", className)} data-testid="analytics-reliability">
      <div className="grid grid-cols-2 gap-3 md:grid-cols-4 xl:grid-cols-8">
        {loading && !r ? (
          STAT_PLACEHOLDERS.map((id) => <div key={id} className="h-[74px] animate-pulse rounded-lg bg-muted" />)
        ) : r ? (
          <>
            <Stat label="Success rate" value={formatPercent(successRate, 2)} hint={`${formatInt(r.request_count)} requests`} tone={successTone} />
            <Stat label="Errors" value={formatInt(r.error_count)} hint={formatPercent(r.error_rate, 2)} tone={r.error_count > 0 ? "bad" : undefined} />
            <Stat label="p50 latency" value={formatDuration(r.p50_duration_ms)} hint={`avg ${formatDuration(r.avg_duration_ms)}`} />
            <Stat label="p95 latency" value={formatDuration(r.p95_duration_ms)} hint={`p99 ${formatDuration(r.p99_duration_ms)}`} />
            <Stat label="Time to first token" value={formatDuration(r.avg_ttft_ms)} hint={`p95 ${formatDuration(r.p95_ttft_ms)}`} />
            <Stat label="Streaming" value={formatPercent(r.request_count > 0 ? r.stream_count / r.request_count : null)} hint={`${formatInt(r.stream_count)} streamed`} />
            <Stat label="Cache reads" value={formatCompact(r.cache_read_tokens)} hint="tokens served from cache" />
            <Stat label="Cache writes" value={formatCompact(r.cache_creation_tokens)} hint={promptTotal > 0 ? `${formatPercent(share(r.cache_read_tokens, promptTotal))} read share` : "tokens written to cache"} />
          </>
        ) : null}
      </div>

      <div className="grid gap-4 xl:grid-cols-2">
        <Panel title="Outcomes over time" description="Successful and failed requests per bucket, with the error rate.">
          {seriesLoading && !series ? (
            <LoadingBlock className="h-[240px]" />
          ) : rows.every((x) => x.requests === 0) ? (
            <EmptyState className="min-h-[240px]" title="No requests in this window" />
          ) : (
            <ResponsiveContainer width="100%" height={240}>
              <ComposedChart data={rows} margin={{ top: 8, right: 8, bottom: 0, left: 0 }}>
                <CartesianGrid strokeDasharray="3 3" stroke={CHART_CHROME.grid} vertical={false} />
                <XAxis dataKey="label" {...CHART_CHROME.axis} minTickGap={28} interval="preserveStartEnd" />
                <YAxis yAxisId="count" {...CHART_CHROME.axis} tickFormatter={(v: number) => formatCompact(v)} width={48} />
                <YAxis
                  yAxisId="rate"
                  orientation="right"
                  {...CHART_CHROME.axis}
                  tickFormatter={(v: number) => formatPercent(v, 0)}
                  domain={[0, 1]}
                  width={44}
                />
                <Tooltip
                  cursor={{ fill: CHART_CHROME.cursor, opacity: 0.4 }}
                  content={
                    <ChartTooltipContent
                      valueFormatter={(v, key) => (key === "errorRate" ? formatPercent(v, 2) : formatInt(v))}
                      nameFormatter={(k) => (k === "ok" ? "Succeeded" : k === "errors" ? "Failed" : "Error rate")}
                    />
                  }
                />
                <Bar yAxisId="count" dataKey="ok" stackId="o" fill={SERIES_COLOR.requests} fillOpacity={0.45} isAnimationActive={false} maxBarSize={36} />
                <Bar yAxisId="count" dataKey="errors" stackId="o" fill={SERIES_COLOR.errors} isAnimationActive={false} maxBarSize={36} radius={[3, 3, 0, 0]} />
                <Line yAxisId="rate" type="monotone" dataKey="errorRate" stroke={SERIES_COLOR.errors} strokeWidth={1.5} dot={false} connectNulls={false} isAnimationActive={false} />
              </ComposedChart>
            </ResponsiveContainer>
          )}
        </Panel>

        <Panel title="Latency over time" description="Average and 95th-percentile request duration, plus time to first token.">
          {seriesLoading && !series ? (
            <LoadingBlock className="h-[240px]" />
          ) : rows.every((x) => x.avg == null) ? (
            <EmptyState className="min-h-[240px]" title="No latency measured in this window" description="Latency is recorded per request on the proxy paths; OTLP-ingested rows carry none." />
          ) : (
            <ResponsiveContainer width="100%" height={240}>
              <ComposedChart data={rows} margin={{ top: 8, right: 8, bottom: 0, left: 0 }}>
                <CartesianGrid strokeDasharray="3 3" stroke={CHART_CHROME.grid} vertical={false} />
                <XAxis dataKey="label" {...CHART_CHROME.axis} minTickGap={28} interval="preserveStartEnd" />
                <YAxis {...CHART_CHROME.axis} tickFormatter={(v: number) => formatDuration(v)} width={64} />
                <Tooltip
                  cursor={{ stroke: CHART_CHROME.grid }}
                  content={
                    <ChartTooltipContent
                      valueFormatter={(v) => formatDuration(v)}
                      nameFormatter={(k) => (k === "avg" ? "Average" : k === "p95" ? "p95" : "TTFT (avg)")}
                    />
                  }
                />
                <Line type="monotone" dataKey="p95" stroke={SERIES_COLOR.latencyP95} strokeWidth={1.5} dot={false} connectNulls={false} isAnimationActive={false} />
                <Line type="monotone" dataKey="avg" stroke={SERIES_COLOR.latencyAvg} strokeWidth={2} dot={false} connectNulls={false} isAnimationActive={false} />
                <Line type="monotone" dataKey="ttft" stroke={SERIES_COLOR.ttft} strokeWidth={1.5} strokeDasharray="4 3" dot={false} connectNulls={false} isAnimationActive={false} />
              </ComposedChart>
            </ResponsiveContainer>
          )}
        </Panel>
      </div>

      <Panel title="Error classes" description="What failed, by class, across the window.">
        {loading && !r ? (
          <TableSkeleton rows={3} />
        ) : !r || r.errors.length === 0 ? (
          <EmptyState className="min-h-[100px]" title="No errors in this window" />
        ) : (
          <ul className="divide-y divide-border">
            {errorShare.map((e) => (
              <li key={e.error_class} className="flex items-center gap-4 py-2 text-sm">
                <span className="w-56 shrink-0 truncate font-mono text-xs" title={e.error_class}>
                  {e.error_class}
                </span>
                <div className="h-1.5 flex-1 overflow-hidden rounded-full bg-muted" aria-hidden>
                  <div className="h-full rounded-full" style={{ width: `${Math.max(1, e.share * 100)}%`, background: SERIES_COLOR.errors }} />
                </div>
                <span className="w-14 text-right tabular-nums">{formatInt(e.count)}</span>
                <span className="w-14 text-right text-xs tabular-nums text-muted-foreground">{formatPercent(e.share)}</span>
              </li>
            ))}
          </ul>
        )}
      </Panel>
    </div>
  );
}
