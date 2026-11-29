import { useMemo, useState } from "react";
import {
  Area,
  AreaChart,
  Bar,
  BarChart,
  CartesianGrid,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from "recharts";
import type { BreakdownDimension, DateWindow, Granularity, Metric, Series } from "../types";
import { cn } from "../lib/cn";
import { CHART_CHROME, GROUP_COLORS, OTHER_KEY, SERIES_COLOR } from "../lib/colors";
import { formatCompact, formatCurrency, formatCurrencyCompact, formatInt, parseNumber } from "../lib/format";
import { bucketStart, fillSeries, formatBucketLabel } from "../lib/ranges";
import { ChartTooltipContent } from "./chart-tooltip";
import { EmptyState, LoadingBlock } from "./states";

export interface SeriesChartProps {
  series: Series | undefined;
  window: DateWindow;
  granularity: Granularity;
  metric: Metric;
  /** Set when the series carries groups; names the legend. */
  groupBy?: BreakdownDimension;
  labelFor: (dimension: BreakdownDimension, key: string) => string;
  loading?: boolean;
  height?: number;
  className?: string;
  onBucketSelect?: (start: string, end: string) => void;
}

interface Row {
  time: number;
  label: string;
  [key: string]: number | string;
}

const METRIC_LABEL: Record<Metric, string> = {
  requests: "Requests",
  tokens: "Tokens",
  cost: "Usage cost",
};

function metricValue(metric: Metric, p: { requests: number; totalTokens: number; cost: number }): number {
  switch (metric) {
    case "requests":
      return p.requests;
    case "tokens":
      return p.totalTokens;
    case "cost":
      return p.cost;
  }
}

function formatValue(metric: Metric, v: number): string {
  return metric === "cost" ? formatCurrency(v) : formatInt(v);
}

function formatAxis(metric: Metric, v: number): string {
  return metric === "cost" ? formatCurrencyCompact(v) : formatCompact(v);
}

/**
 * The main activity chart. Ungrouped it shows the metric over time (tokens
 * split into prompt/completion); grouped it stacks the top groups of a
 * dimension with the remainder folded into "Other" so the stack still sums to
 * the true total. Buckets are zero-filled from the window, never from the
 * data, so a quiet hour is a visible gap rather than a missing point.
 */
export function SeriesChart({
  series,
  window,
  granularity,
  metric,
  groupBy,
  labelFor,
  loading,
  height = 300,
  className,
  onBucketSelect,
}: SeriesChartProps) {
  const [hidden, setHidden] = useState<Set<string>>(() => new Set());

  const model = useMemo(() => {
    if (!series) return null;
    const filled = fillSeries(series.points, window, granularity);
    const grouped = Boolean(groupBy && series.groups);
    const keys: string[] = [];
    const rows: Row[] = filled.map((p) => ({
      time: p.time,
      label: formatBucketLabel(p.time, granularity, window),
      total: metricValue(metric, p),
      requests: p.requests,
      promptTokens: p.promptTokens,
      completionTokens: p.completionTokens,
      cost: p.cost,
    }));
    if (grouped && series.groups) {
      // Rank groups by their metric over the whole window; that order is the
      // stack order and the palette assignment.
      const totals = new Map<string, number>();
      for (const g of series.groups) {
        const v = metricValue(metric, {
          requests: g.request_count,
          totalTokens: g.total_tokens,
          cost: parseNumber(g.estimated_cost_usd),
        });
        totals.set(g.key, (totals.get(g.key) ?? 0) + v);
      }
      keys.push(...Array.from(totals.entries()).sort((a, b) => b[1] - a[1]).map(([k]) => k));
      const byBucket = new Map<number, Map<string, number>>();
      for (const g of series.groups) {
        const t = bucketStart(new Date(g.bucket_time), granularity).getTime();
        const bucket = byBucket.get(t) ?? new Map<string, number>();
        const v = metricValue(metric, {
          requests: g.request_count,
          totalTokens: g.total_tokens,
          cost: parseNumber(g.estimated_cost_usd),
        });
        bucket.set(g.key, (bucket.get(g.key) ?? 0) + v);
        byBucket.set(t, bucket);
      }
      // "Other" is whatever the top groups do not account for. Cost arrives
      // as decimal strings summed in floating point, so a residue below a
      // millionth of the bucket is rounding, not a group.
      let anyOther = false;
      for (const row of rows) {
        const bucket = byBucket.get(row.time);
        let sum = 0;
        for (const k of keys) {
          const v = bucket?.get(k) ?? 0;
          row[k] = v;
          sum += v;
        }
        const total = row.total as number;
        const residue = total - sum;
        const other = residue > Math.max(1e-9, Math.abs(total) * 1e-6) ? residue : 0;
        row[OTHER_KEY] = other;
        if (other > 0) anyOther = true;
      }
      if (anyOther) keys.push(OTHER_KEY);
    }
    const isEmpty = rows.every((r) => (r.total as number) === 0);
    return { rows, keys, grouped, isEmpty };
  }, [series, window, granularity, metric, groupBy]);

  if (loading && !series) return <LoadingBlock className={className} />;
  if (!model) return <LoadingBlock className={className} />;
  if (model.isEmpty) {
    return (
      <EmptyState
        className={className}
        title="No activity in this window"
        description="Requests routed through Tokamak show up here within a minute."
      />
    );
  }

  const visible = (k: string) => !hidden.has(k);
  const toggle = (k: string) =>
    setHidden((prev) => {
      const next = new Set(prev);
      if (next.has(k)) next.delete(k);
      else next.add(k);
      return next;
    });

  const legend: { key: string; label: string; color: string }[] = model.grouped
    ? model.keys.map((k, i) => ({
        key: k,
        label: k === OTHER_KEY ? "Other" : groupBy ? labelFor(groupBy, k) : k,
        color: k === OTHER_KEY ? SERIES_COLOR.other : GROUP_COLORS[i % GROUP_COLORS.length],
      }))
    : metric === "tokens"
      ? [
          { key: "promptTokens", label: "Prompt", color: SERIES_COLOR.prompt },
          { key: "completionTokens", label: "Completion", color: SERIES_COLOR.completion },
        ]
      : [];

  const nameFor = (k: string) => legend.find((l) => l.key === k)?.label ?? METRIC_LABEL[metric];

  const tooltip = (
    <Tooltip
      cursor={{ fill: CHART_CHROME.cursor, opacity: 0.4 }}
      content={
        <ChartTooltipContent
          valueFormatter={(v) => formatValue(metric, v)}
          nameFormatter={nameFor}
          showTotal={legend.length > 1}
          hideZero={model.grouped}
        />
      }
    />
  );

  const yAxis = (
    <YAxis
      {...CHART_CHROME.axis}
      tickFormatter={(v: number) => formatAxis(metric, v)}
      width={metric === "cost" ? 64 : 52}
      allowDecimals={metric === "cost"}
    />
  );
  const xAxis = <XAxis dataKey="label" {...CHART_CHROME.axis} minTickGap={28} interval="preserveStartEnd" />;
  const grid = <CartesianGrid strokeDasharray="3 3" stroke={CHART_CHROME.grid} vertical={false} />;

  const useBars = metric === "requests";
  const selectBucket = (time: number) => {
    const step = granularity === "day" ? 86400000 : granularity === "hour" ? 3600000 : 300000;
    onBucketSelect?.(new Date(time).toISOString(), new Date(time + step - 1).toISOString());
  };

  return (
    <div className={cn("space-y-3", className)} data-testid="analytics-series-chart">
      {onBucketSelect && <div className="flex flex-wrap items-center gap-3 text-xs"><span className="text-muted-foreground">Investigate busiest buckets:</span>{[...model.rows].sort((a, b) => Number(b.total) - Number(a.total)).filter((row) => Number(row.total) > 0).slice(0, 3).map((row) => <button key={row.time} type="button" className="rounded border px-3 py-2 hover:bg-muted" onClick={() => selectBucket(row.time)}>{row.label} · {formatValue(metric, Number(row.total))}</button>)}</div>}
      <ResponsiveContainer width="100%" height={height}>
        {useBars ? (
          <BarChart data={model.rows} margin={{ top: 8, right: 8, bottom: 0, left: 0 }} barCategoryGap="20%">
            {grid}
            {xAxis}
            {yAxis}
            {tooltip}
            {model.grouped ? (
              legend.map(
                (l) =>
                  visible(l.key) && (
                    <Bar
                      key={l.key}
                      dataKey={l.key}
                      stackId="g"
                      fill={l.color}
                      isAnimationActive={false}
                      maxBarSize={36}
                    />
                  ),
              )
            ) : (
              <Bar
                dataKey="total"
                fill={SERIES_COLOR.requests}
                radius={[3, 3, 0, 0]}
                isAnimationActive={false}
                maxBarSize={36}
              />
            )}
          </BarChart>
        ) : (
          <AreaChart data={model.rows} margin={{ top: 8, right: 8, bottom: 0, left: 0 }}>
            <defs>
              {(model.grouped ? legend : legend.length ? legend : [{ key: "total", color: SERIES_COLOR.cost, label: "" }]).map(
                (l) => (
                  <linearGradient key={l.key} id={`fill-${sanitize(l.key)}`} x1="0" y1="0" x2="0" y2="1">
                    <stop offset="5%" stopColor={l.color} stopOpacity={0.55} />
                    <stop offset="95%" stopColor={l.color} stopOpacity={0.06} />
                  </linearGradient>
                ),
              )}
            </defs>
            {grid}
            {xAxis}
            {yAxis}
            {tooltip}
            {model.grouped || metric === "tokens" ? (
              legend.map(
                (l) =>
                  visible(l.key) && (
                    <Area
                      key={l.key}
                      type="monotone"
                      dataKey={l.key}
                      stackId="g"
                      stroke={l.color}
                      strokeWidth={1.5}
                      fill={`url(#fill-${sanitize(l.key)})`}
                      isAnimationActive={false}
                      dot={false}
                      activeDot={{ r: 3 }}
                    />
                  ),
              )
            ) : (
              <Area
                type="monotone"
                dataKey="total"
                stroke={SERIES_COLOR.cost}
                strokeWidth={2}
                fill="url(#fill-total)"
                isAnimationActive={false}
                dot={false}
                activeDot={{ r: 3 }}
              />
            )}
          </AreaChart>
        )}
      </ResponsiveContainer>

      {legend.length > 0 && (
        <ul className="flex flex-wrap gap-x-4 gap-y-1.5 px-1 text-xs" aria-label="Series">
          {legend.map((l) => (
            <li key={l.key}>
              <button
                type="button"
                onClick={() => toggle(l.key)}
                className={cn(
                  "inline-flex items-center gap-1.5 rounded px-1 py-0.5 text-muted-foreground hover:text-foreground",
                  !visible(l.key) && "line-through opacity-50",
                )}
                aria-pressed={visible(l.key)}
                title={l.label}
              >
                <span aria-hidden className="inline-block size-2.5 rounded-sm" style={{ background: l.color }} />
                <span className="max-w-[200px] truncate">{l.label}</span>
              </button>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

function sanitize(key: string): string {
  return key.replace(/[^a-zA-Z0-9_-]/g, "_");
}
